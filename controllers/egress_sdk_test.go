package controllers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/ai/model"
	"hanzo.ai/ai/upstream"
)

// sdkUpstreams are the upstreams whose provider is built on
// model.LocalModelProvider, with the address a row gives where the upstream has
// none of its own. egress names the type egress serves the vendor as, or "" for
// one it does not serve.
var sdkUpstreams = []struct {
	upstream   model.Upstream
	model, url string
	egress     string
}{
	{model.OpenRouter, "openai/gpt-4o", "", "OpenRouter"},
	{model.DeepSeek, "deepseek-chat", "", "DeepSeek"},
	{model.Fireworks, "accounts/fireworks/models/llama", "", "Fireworks"},
	{model.Grok, "grok-2", "", "Grok"},
	{model.Moonshot, "moonshot-v1-8k", "", "Moonshot"},
	{model.DigitalOcean, "gpt-4o", "https://inference.do-ai.run/v1", "DigitalOcean"},
	{model.Local, "custom-model", "https://models.example.com/v1", ""},
	{model.Zen, "zen", "https://zen.example.com/v1", ""},
	{model.Enso, "enso", "https://enso.example.com/v1", ""},
	{model.Hanzo, "hanzo", "https://models.example.net/v1", ""},
	{model.Azure, "gpt-4o", "https://acme.openai.azure.com", ""},
	{model.GitHub, "gpt-4o", "", ""},
	{model.BaiduCloud, "ernie", "", ""},
	{model.IFlytek, "spark", "", ""},
	{model.MiniMax, "abab6", "", ""},
	{model.Baichuan, "Baichuan4", "", ""},
	{model.StepFun, "step-1-8k", "", ""},
	{model.TencentCloud, "hunyuan", "https://hunyuan.tencentcloudapi.com/v1", ""},
	{model.Yi, "yi-large", "", ""},
	{model.SiliconFlow, "deepseek-ai/DeepSeek-V3", "", ""},
	{model.Writer, "palmyra-x-004", "", ""},
}

// bypass records what an SDK client sends anywhere but to egress.
type bypass struct {
	mu   sync.Mutex
	sent []*http.Request
}

func (o *bypass) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost {
		o.mu.Lock()
		o.sent = append(o.sent, r.Clone(context.Background()))
		o.mu.Unlock()
	}
	return &http.Response{StatusCode: http.StatusPaymentRequired, Request: r, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"error":{"message":"stand-in","code":402}}`))}, nil
}

func (o *bypass) take() []*http.Request {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.sent
	o.sent = nil
	return s
}

func askSDK(t *testing.T, u model.Upstream, name, url string) error {
	t.Helper()
	p, err := model.Open(model.Spec{Upstream: u, Model: name, Secret: rawKey, ClientID: "id", URL: url, APIVersion: "2024-02-01"})
	if err != nil || p == nil {
		t.Fatalf("%s: no provider: %v", u, err)
	}
	_, err = p.QueryText("Say hi", httptest.NewRecorder(), nil, "", nil, nil, "en")
	return err
}

// Under enforce no SDK client sends a provider's key outside: a vendor egress
// serves is reached through it, and any other request is refused by name.
func TestNoSDKClientSendsAKeyOutside(t *testing.T) {
	_, _, egress := underEgress(t)
	direct := &bypass{}
	was := http.DefaultTransport
	http.DefaultTransport = direct
	t.Cleanup(func() { http.DefaultTransport = was })
	for _, u := range sdkUpstreams {
		before := len(egress.all)
		err := askSDK(t, u.upstream, u.model, u.url)
		for _, r := range direct.take() {
			t.Errorf("%s: %s %s left the deployment's egress", u.upstream, r.Method, r.URL)
		}
		if u.egress == "" {
			if len(egress.all) != before || err == nil || !strings.Contains(err.Error(), upstream.ErrKeyOutside.Error()) {
				t.Errorf("%s: not refused by name: %v (egress was sent %d)", u.upstream, err, len(egress.all)-before)
			}
			continue
		}
		if len(egress.all) != before+1 {
			t.Errorf("%s: egress was sent %d requests, want 1: %v", u.upstream, len(egress.all)-before, err)
			continue
		}
		got := egress.all[before]
		if got.Header.Get(upstream.HeaderEgressProvider) != u.egress || !strings.Contains(got.Header.Get(upstream.HeaderEgressPath), "chat/completions") {
			t.Errorf("%s: egress was told %q %q", u.upstream, got.Header.Get(upstream.HeaderEgressProvider), got.Header.Get(upstream.HeaderEgressPath))
		}
	}
	if egress.carries(rawKey) {
		t.Fatal("the raw key was handed to egress")
	}
	// An Nvidia row is built on the SDK provider, which has no client for it, so
	// it sends nothing at all.
	before := len(egress.all)
	if err := askSDK(t, model.Nvidia, "meta/llama", ""); err == nil || len(egress.all) != before || len(direct.take()) != 0 {
		t.Errorf("Nvidia: %v", err)
	}
}

// Without enforce a row's own key goes to its vendor as built, the caller's
// cancellation still ends the request, and a request inside the deployment is
// not held to the rule.
func TestTheSDKRuleLeavesOtherRequestsAsBuilt(t *testing.T) {
	_, _, egress := underEgress(t)
	t.Setenv("HANZO_EGRESS_ENFORCE", "false")
	upstream.ResetEgressFromEnv()
	direct := &bypass{}
	client := model.Relay(direct, rawKey)
	send := func(address string) *http.Request {
		r, err := http.NewRequest(http.MethodPost, address, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+rawKey)
		resp, err := client.RoundTrip(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		sent := direct.take()
		if len(sent) != 1 {
			t.Fatalf("%s: %d requests", address, len(sent))
		}
		return sent[0]
	}
	if got := send("https://openrouter.ai/api/v1/chat/completions"); got.URL.Host != "openrouter.ai" || got.Header.Get("Authorization") != "Bearer "+rawKey {
		t.Fatalf("a row's own key: %s %q", got.URL, got.Header.Get("Authorization"))
	}
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	upstream.ResetEgressFromEnv()
	for _, inside := range []string{"http://127.0.0.1:9/v1/x", "http://10.0.0.7/v1/x", "http://zen.hanzo.svc/v1/x", "https://api.hanzo.ai/v1/x", "http://engine/v1/x"} {
		if got := send(inside); got.Header.Get("Authorization") != "Bearer "+rawKey {
			t.Fatalf("%s was not sent as built", inside)
		}
	}
	for _, outside := range []string{"https://hanzo.ai.example.com/v1/x", "https://evilhanzo.ai/v1/x", "http://203.0.113.9/v1/x"} {
		r, _ := http.NewRequest(http.MethodPost, outside, nil)
		r.Header.Set("Authorization", "Bearer "+rawKey)
		if _, err := client.RoundTrip(r); !errors.Is(err, upstream.ErrKeyOutside) {
			t.Fatalf("%s: %v", outside, err)
		}
	}
	if len(egress.all) != 0 {
		t.Fatalf("egress was sent %d requests", len(egress.all))
	}
}
