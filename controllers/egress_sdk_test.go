package controllers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/ai/embedding"
	"hanzo.ai/ai/model"
	"hanzo.ai/ai/object"
	"hanzo.ai/ai/upstream"
)

// sdkUpstreams are the upstreams whose provider sends through an SDK, with the address a row gives where the upstream has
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
	{model.Nvidia, "meta/llama", "", "Nvidia"},
	{model.OpenAI, "gpt-4o-mini", "", "OpenAI"},
	{model.Anthropic, "claude-sonnet-4-5", "", "Anthropic"},
	{model.Gemini, "gemini-2.0-flash", "", "Gemini"},
	{model.Cohere, "command-r", "", "Cohere"},
	{model.HuggingFace, "meta-llama/Llama-3-8b", "", ""},
	{model.VolcanoEngine, "doubao-pro-4k", "", ""},
	{model.AlibabaCloud, "qwen-turbo", "", ""},
	{model.AmazonBedrock, "claude-v2", "", ""},
	{model.ChatGLM, "glm-4", "", ""},
	{model.Mistral, "mistral-small-latest", "", ""},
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
	// Bedrock signs with the machine's credentials before it sends.
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "stand-in")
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
		// Retired adapters reject locally before an SDK can reach egress.
		switch u.upstream {
		case model.VolcanoEngine, model.AlibabaCloud, model.ChatGLM:
			want := strings.ToLower(string(u.upstream)) + " model provider removed"
			if err == nil || err.Error() != want || len(egress.all) != before {
				t.Errorf("%s: want local retirement error, got %v (egress was sent %d)", u.upstream, err, len(egress.all)-before)
			}
			continue
		}
		if u.egress == "" {
			if len(egress.all) != before || err == nil || !strings.Contains(err.Error(), upstream.ErrKeyOutside.Error()) {
				t.Errorf("%s: not refused by name: %v (egress was sent %d)", u.upstream, err, len(egress.all)-before)
			}
			continue
		}
		// An SDK chooses its vendor's path, and may ask more than once.
		if len(egress.all) == before {
			t.Errorf("%s: egress was sent nothing: %v", u.upstream, err)
		}
		for _, got := range egress.all[before:] {
			if got.Header.Get(upstream.HeaderEgressProvider) != u.egress || !strings.HasPrefix(got.Header.Get(upstream.HeaderEgressPath), "/") {
				t.Errorf("%s: egress was told %q %q", u.upstream, got.Header.Get(upstream.HeaderEgressProvider), got.Header.Get(upstream.HeaderEgressPath))
			}
		}
	}
	if egress.carries(rawKey) {
		t.Fatal("the raw key was handed to egress")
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
	client := model.Relay(direct, "", rawKey)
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

// A DigitalOcean row holds a KMS reference and names inference.do-ai.run: under
// enforce its chat is served through egress, whether or not the reference has
// been resolved.
func TestADigitalOceanRowIsServedThroughEgress(t *testing.T) {
	_, _, egress := underEgress(t)
	direct := &bypass{}
	was := http.DefaultTransport
	http.DefaultTransport = direct
	t.Cleanup(func() { http.DefaultTransport = was })
	for _, secret := range []string{"kms://DO_INFERENCE_KEY", rawKey} {
		row := &object.Provider{Name: "do-ai", Type: "DigitalOcean", SubType: "llama3.3-70b-instruct", ProviderUrl: "https://inference.do-ai.run/v1", ClientSecret: secret}
		mp, err := row.GetModelProvider("en")
		if err != nil {
			t.Fatal(err)
		}
		before := len(egress.all)
		_, err = mp.QueryText("Say hi", httptest.NewRecorder(), nil, "", nil, nil, "en")
		if len(egress.all) != before+1 {
			t.Fatalf("egress was sent %d requests: %v", len(egress.all)-before, err)
		}
		got := egress.all[before]
		if got.Header.Get(upstream.HeaderEgressProvider) != "DigitalOcean" || got.Header.Get(upstream.HeaderEgressPath) != "/v1/chat/completions" || got.Header.Get("Authorization") != "Bearer egress-jwt" {
			t.Fatalf("egress was sent %v", got.Header)
		}
		if len(direct.take()) != 0 {
			t.Fatal("a request went round egress")
		}
	}
}

// Embedding and speech hold the same rule: a vendor egress serves is reached
// through it, one it does not serve is refused by name.
func TestNoEmbeddingOrSpeechClientSendsAKeyOutside(t *testing.T) {
	_, _, egress := underEgress(t)
	// Where a request goes is the question, not what an answer is made of.
	egress.status = http.StatusPaymentRequired
	direct := &bypass{}
	was := http.DefaultTransport
	http.DefaultTransport = direct
	t.Cleanup(func() { http.DefaultTransport = was })
	for _, c := range []struct {
		typ, sub, url, egress string
	}{
		{"OpenAI", "text-embedding-3-small", "", "OpenAI"},
		{"Cohere", "embed-english-v3.0", "", "Cohere"},
		{"Gemini", "text-embedding-004", "", "Gemini"},
		{"Jina", "jina-embeddings-v3", "", "Jina"},
		{"Hugging Face", "sentence-transformers/all-MiniLM-L6-v2", "", ""},
		{"MiniMax", "embo-01", "https://api.minimax.chat/v1/embeddings", ""},
	} {
		p, err := embedding.Open(embedding.Spec{Upstream: model.Upstream(c.typ), Model: c.sub, ClientID: "id", Secret: rawKey, URL: c.url, Lang: "en"})
		if err != nil || p == nil {
			t.Fatalf("%s: no provider: %v", c.typ, err)
		}
		before := len(egress.all)
		_, _, err = p.QueryVector("hi", context.Background(), "en")
		for _, r := range direct.take() {
			t.Errorf("%s: %s %s left the deployment's egress", c.typ, r.Method, r.URL)
		}
		switch {
		case c.egress == "" && (len(egress.all) != before || err == nil || !strings.Contains(err.Error(), upstream.ErrKeyOutside.Error())):
			t.Errorf("%s: not refused by name: %v (egress was sent %d)", c.typ, err, len(egress.all)-before)
		case c.egress != "" && (len(egress.all) == before || egress.all[before].Header.Get(upstream.HeaderEgressProvider) != c.egress):
			t.Errorf("%s: not sent through egress: %v", c.typ, err)
		}
	}
}

// The rows as they are configured, by shape. The host a row names decides
// where its request goes: egress relays only to a vendor's own host, one of our
// own is reached directly with the row's credential (or by the route egress
// declares for it), and any other is not sent. Both paths send egress the same
// label: the configured one, or else the row's name.
func TestTheHostOfARowDecidesWhereItsRequestGoes(t *testing.T) {
	_, _, egress := underEgress(t)
	egressAt, err := url.Parse(os.Getenv("HANZO_EGRESS_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EGRESS_LABELS_OPENAI", "main,second")
	upstream.ResetEgressFromEnv()

	for _, c := range []struct {
		name, typ, address, key string
		provider, label, path   string // what egress is told; no provider: not the relay
	}{
		{"do-ai", "DigitalOcean", "https://inference.do-ai.run/v1", rawKey, "DigitalOcean", "do-ai", "/v1/chat/completions"},
		{"fireworks", "Fireworks", "https://api.fireworks.ai/inference/v1", rawKey, "Fireworks", "default", "/inference/v1/chat/completions"},
		{"openai-direct", "OpenAI", "https://api.openai.com/v1", rawKey, "OpenAI", "main", "/v1/chat/completions"},
		{"spark-video", "DigitalOcean", "https://spark-video.hanzo.ai/v1", rawKey, "", "", ""},
		{"default-embed", "OpenAI", "https://api.hanzo.ai/v1", rawKey, "", "", ""},
		{"speech", "OpenAI", "http://speech.hanzo.svc/v1", "", "", "", ""},
	} {
		req, err := http.NewRequest(http.MethodPost, c.address+"/chat/completions", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		host := req.URL.Host
		upstream.Authorize(req, &object.Provider{Name: c.name, Type: c.typ, ProviderUrl: c.address, ClientSecret: c.key})
		got := []string{req.Header.Get(upstream.HeaderEgressProvider), req.Header.Get(upstream.HeaderEgressLabel), req.Header.Get(upstream.HeaderEgressPath)}
		if want := []string{c.provider, c.label, c.path}; !slices.Equal(got, want) {
			t.Errorf("%s: egress is told %q, want %q", c.name, got, want)
		}
		switch {
		case c.provider != "":
			if req.URL.Host != egressAt.Host || req.Header.Get("Authorization") != "Bearer egress-jwt" {
				t.Errorf("%s: goes to %s with %q", c.name, req.URL, req.Header.Get("Authorization"))
			}
		case c.name == "spark-video":
			if req.URL.Host != egressAt.Host || req.URL.Path != "/v1/route/spark-video/v1/chat/completions" {
				t.Errorf("%s: goes to %s", c.name, req.URL)
			}
		default:
			want := ""
			if c.key != "" {
				want = "Bearer " + c.key
			}
			if req.URL.Host != host || req.Header.Get("Authorization") != want {
				t.Errorf("%s: goes to %s with %q", c.name, req.URL, req.Header.Get("Authorization"))
			}
		}
	}

	// The SDK path, from the row.
	direct := &bypass{}
	was := http.DefaultTransport
	http.DefaultTransport = direct
	t.Cleanup(func() { http.DefaultTransport = was })
	for _, c := range []struct{ name, typ, address, label string }{
		{"do-ai", "DigitalOcean", "https://inference.do-ai.run/v1", "do-ai"},
		{"openai-direct", "OpenAI", "https://api.openai.com/v1", "main"},
	} {
		row := &object.Provider{Name: c.name, Type: c.typ, SubType: "gpt-4o-mini", ProviderUrl: c.address, ClientSecret: rawKey}
		mp, err := row.GetModelProvider("en")
		if err != nil {
			t.Fatal(err)
		}
		before := len(egress.all)
		_, err = mp.QueryText("Say hi", httptest.NewRecorder(), nil, "", nil, nil, "en")
		if len(egress.all) == before || egress.all[before].Header.Get(upstream.HeaderEgressLabel) != c.label {
			t.Errorf("%s: the SDK path did not send egress the label %q: %v", c.name, c.label, err)
		}
	}
	if sent := direct.take(); len(sent) != 0 {
		t.Errorf("%s left the deployment's egress", sent[0].URL)
	}

	// A host that is neither is refused by name, on the relay path too.
	req, err := http.NewRequest(http.MethodPost, "https://models.example.com/v1/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+rawKey)
	upstream.Authorize(req, &object.Provider{Name: "elsewhere", Type: "OpenAI", ClientSecret: rawKey})
	sentBefore := len(egress.all)
	if _, err := (&http.Client{Transport: &http.Transport{}}).Do(req); !errors.Is(err, upstream.ErrKeyOutside) {
		t.Errorf("a foreign host: %v", err)
	}
	if req.Header.Get("Authorization") != "" || len(egress.all) != sentBefore {
		t.Errorf("a foreign host was given %q, egress %d requests", req.Header.Get("Authorization"), len(egress.all)-sentBefore)
	}
}
