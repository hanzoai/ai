// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/ai/model"
	"hanzo.ai/ai/object"
	"hanzo.ai/ai/upstream"
)

// TestAllUpstreamHTTPClientsWrappedInEgressTransport ensures every HTTP client
// used after upstream.Authorize is wrapped in upstream.EgressTransport so
// PQ TLS 1.3 client certificates to hanzo-egress apply uniformly across all AI
// endpoints.
func TestAllUpstreamHTTPClientsWrappedInEgressTransport(t *testing.T) {
	clients := map[string]*http.Client{
		"zenPipeClient":          zenPipeClient,
		"zenDiscoveryClient":     zenDiscoveryClient,
		"nativeStreams":          nativeStreams,
		"idleUpstreamClient":     idleUpstreamClient,
		"anthropicCompatClient":  anthropicCompatClient,
		"embeddingsClient":       embeddingsClient,
		"rerankEmbeddingsClient": rerankEmbeddingsClient,
		"transcriptClient":       transcriptClient,
		"decisionsClient":        decisionsClient,
		"videoClient":            videoClient,
	}
	if hc, ok := providerUsageHTTP.(*http.Client); ok {
		clients["providerUsageHTTP"] = hc
	}
	for name, hc := range clients {
		if hc == nil {
			t.Fatalf("%s is nil", name)
		}
		if !upstream.IsEgressTransport(hc.Transport) {
			t.Errorf("%s.Transport (%T) is not wrapped with upstream.EgressTransport", name, hc.Transport)
		}
	}
}

// rawKey is an account key that must never leave the process under egress.
const rawKey = "sk-or-raw-0123456789"

// wiretap is a server that keeps what it was sent.
type wiretap struct {
	mu   sync.Mutex
	all  []*http.Request
	body []string
	// status, when set, is what every request is refused with.
	status int
}

// serve answers every request with an empty list and keeps it.
func (g *wiretap) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.all, g.body = append(g.all, r.Clone(context.Background())), append(g.body, string(b))
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if g.status != 0 {
			w.WriteHeader(g.status)
			_, _ = w.Write([]byte(`{"error":{"message":"stand-in"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// carries reports whether any request held secret, in its address, a header or its body.
func (g *wiretap) carries(secret string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, r := range g.all {
		if strings.Contains(r.URL.String(), secret) || strings.Contains(g.body[i], secret) {
			return true
		}
		for _, vs := range r.Header {
			for _, v := range vs {
				if strings.Contains(v, secret) {
					return true
				}
			}
		}
	}
	return false
}

// underEgress enforces egress, with a key in the environment and on the
// OpenRouter row, and answers the row, the vendor's server and egress.
func underEgress(t *testing.T) (p *object.Provider, vendor, egress *wiretap) {
	t.Helper()
	vendor, egress = &wiretap{}, &wiretap{}
	at := vendor.serve(t)
	t.Cleanup(func() { upstream.ResetEgressFromEnv() })
	t.Setenv("HANZO_EGRESS_URL", egress.serve(t).URL)
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "egress-jwt")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	t.Setenv("OPENROUTER_API_KEY", rawKey)
	upstream.ResetEgressFromEnv()
	return &object.Provider{Name: "openrouter", Type: "OpenRouter", ProviderUrl: at.URL + "/api", ClientSecret: rawKey}, vendor, egress
}

// OpenRouter's model lists are public and the relay takes no GET, so they are
// read from OpenRouter itself, with no credential even when the row holds a key.
func TestOpenRouterPublicListsGoDirectWithoutACredential(t *testing.T) {
	p, vendor, egress := underEgress(t)
	if _, err := openrouterFam.list(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if len(egress.all) != 0 || len(vendor.all) != len(openrouterFam.lists) {
		t.Fatalf("egress was sent %d requests and OpenRouter %d, want 0 and %d", len(egress.all), len(vendor.all), len(openrouterFam.lists))
	}
	for _, r := range vendor.all {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/models") {
			t.Errorf("%s %s is not a model list", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
			t.Errorf("%s carries a credential", r.URL)
		}
	}
	if vendor.carries(rawKey) {
		t.Fatal("the raw key left the process")
	}
}

// Every request the family pipe and the relay make with a credential goes to
// egress, and none carries the raw key.
func TestOpenRouterCredentialedRequestsGoThroughEgress(t *testing.T) {
	p, vendor, egress := underEgress(t)
	// Egress relays to OpenRouter itself, so the row names that host.
	p.ProviderUrl = "https://openrouter.ai/api"
	post := func() *http.Request {
		r, err := http.NewRequest(http.MethodPost, p.ProviderUrl+"/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-4o"}`))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	sends := map[string]func() error{
		"the family's chat": func() error {
			resp, err := openrouterFam.send(post(), p, false, false)
			if err == nil {
				resp.Body.Close()
			}
			return err
		},
		"a tenant's own key": func() error {
			resp, err := openrouterFam.sendDirect(post(), p, false)
			if err == nil {
				resp.Body.Close()
			}
			return err
		},
		"a credit read": func() error {
			// The stand-in states no balance, so only what was sent is judged.
			_, _ = openrouterFam.creditFor(p, rawKey)
			return nil
		},
		"the relay's chat": func() error {
			r, err := http.NewRequest(http.MethodPost, upstream.Endpoint(p, "chat/completions"), strings.NewReader(`{}`))
			if err != nil {
				return err
			}
			upstream.Authorize(r, p)
			resp, err := zenPipeClient.Do(r)
			if err == nil {
				resp.Body.Close()
			}
			return err
		},
	}
	for name, send := range sends {
		before := len(egress.all)
		if err := send(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(egress.all) != before+1 {
			t.Fatalf("%s: egress was sent %d requests, want 1", name, len(egress.all)-before)
		}
		got := egress.all[before]
		if got.Header.Get(upstream.HeaderEgressProvider) != "OpenRouter" || got.Header.Get(upstream.HeaderEgressPath) == "" {
			t.Errorf("%s: egress was not told whom to call: %v", name, got.Header)
		}
		if got.Header.Get("Authorization") != "Bearer egress-jwt" {
			t.Errorf("%s: Authorization is not the egress token", name)
		}
	}
	// The balances of a ring are egress's to watch.
	before := len(egress.all)
	openrouterFam.readCredits(p, []string{rawKey})
	if len(egress.all) != before || len(vendor.all) != 0 {
		t.Fatalf("reading balances sent %d requests to egress and %d to OpenRouter", len(egress.all)-before, len(vendor.all))
	}
	if egress.carries(rawKey) {
		t.Fatal("the raw key was handed to egress")
	}
}

// TestConnectionsUsageDegradesCleanlyUnderEgressEnforce verifies that when
// HANZO_EGRESS_ENFORCE=true and no raw key exists, usage importers degrade
// cleanly to Available=false without crashing or making unauthorized outbound calls.
func TestConnectionsUsageDegradesCleanlyUnderEgressEnforce(t *testing.T) {
	t.Cleanup(func() { upstream.ResetEgressFromEnv() })
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	upstream.ResetEgressFromEnv()

	called := false
	withFakeUsageHTTP(t, fakeUsageDoerFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		return nil, context.Canceled
	}))

	from := time.Now().AddDate(0, 0, -7)
	to := time.Now()
	importers := []struct {
		name string
		imp  providerUsageImporter
		typ  string
	}{
		{"openai", openaiUsageImporter{base: "https://api.openai.com/v1"}, "OpenAI"},
		{"anthropic", anthropicUsageImporter{base: "https://api.anthropic.com"}, "Anthropic"},
		{"openrouter", openrouterUsageImporter{base: "https://openrouter.ai/api/v1"}, "OpenRouter"},
	}
	for _, tc := range importers {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.imp.importUsage(context.Background(), &object.Provider{
				Name: tc.name,
				Type: tc.typ,
			}, from, to)
			if err != nil {
				t.Fatalf("expected clean degradation under HANZO_EGRESS_ENFORCE=true, got err: %v", err)
			}
			if out.Available {
				t.Fatalf("expected Available=false, got true")
			}
			if out.Note == "" {
				t.Fatalf("expected explanatory Note")
			}
		})
	}
	if called {
		t.Fatal("outbound HTTP call should not be attempted when no raw key exists")
	}
}

type fakeUsageDoerFunc func(*http.Request) (*http.Response, error)

func (f fakeUsageDoerFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

// TestFamilyKeysRotateThroughEgressLabelsOn402 verifies that under
// HANZO_EGRESS_ENFORCE=true, openrouterFam rotates through EGRESS_LABELS_OPENROUTER
// via X-Egress-Label and fails over past a drained 402 rung to the funded rung.
func TestFamilyKeysRotateThroughEgressLabelsOn402(t *testing.T) {
	forgetKeys()
	t.Cleanup(forgetKeys)

	var seenLabels []string
	egressSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lbl := r.Header.Get(upstream.HeaderEgressLabel)
		seenLabels = append(seenLabels, lbl)
		if lbl == "default" {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":"insufficient credits"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","choices":[{"message":{"content":"EGRESS_OK"}}]}`))
	}))
	defer egressSrv.Close()

	t.Cleanup(func() { upstream.ResetEgressFromEnv() })
	t.Setenv("HANZO_EGRESS_URL", egressSrv.URL)
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "egress-jwt-ring")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	t.Setenv("EGRESS_LABELS_OPENROUTER", "default,key-2,key-3")
	upstream.ResetEgressFromEnv()

	keys := openrouterFam.keys()
	if len(keys) != 3 || keys[0] != "default" || keys[1] != "key-2" {
		t.Fatalf("openrouterFam.keys() = %v, want [default key-2 key-3]", keys)
	}

	p := &object.Provider{Name: "openrouter", Type: "OpenRouter", ProviderUrl: "https://openrouter.ai/api"}
	req, _ := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", nil)
	resp, err := openrouterFam.send(req, p, false, false)
	if err != nil {
		t.Fatalf("openrouterFam.send: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (seen labels=%v)", resp.StatusCode, seenLabels)
	}
	if len(seenLabels) != 2 || seenLabels[0] != "default" || seenLabels[1] != "key-2" {
		t.Fatalf("seenLabels = %v, want [default key-2]", seenLabels)
	}
}

// TestSparkVideoRoutesViaEgressWithoutRawKey verifies that create, poll, and
// download for spark-video route cleanly through hanzo-egress /v1/route/spark-video
// with zero local SPARK_VIDEO_API_KEY.
func TestSparkVideoRoutesViaEgressWithoutRawKey(t *testing.T) {
	var seen []string
	egressSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer egress-jwt-video" {
			t.Errorf("Authorization = %q, want Bearer egress-jwt-video", got)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/route/spark-video/v1/videos":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"vid_egress_1","object":"video","status":"queued"}`))
		case "GET /v1/route/spark-video/v1/videos/vid_egress_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"vid_egress_1","object":"video","status":"completed"}`))
		case "GET /v1/route/spark-video/v1/videos/vid_egress_1/content":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("FAKE_MP4_BYTES"))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer egressSrv.Close()

	t.Cleanup(func() { upstream.ResetEgressFromEnv() })
	t.Setenv("HANZO_EGRESS_URL", egressSrv.URL)
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "egress-jwt-video")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	upstream.ResetEgressFromEnv()

	prov := &object.Provider{
		Name:        "spark-video",
		Type:        "DigitalOcean",
		ProviderUrl: "https://spark-video.hanzo.ai/v1",
	}
	opts := videoCallOptions(prov)

	id, status, err := model.CreateVideoDOAIWithOptions(context.Background(), prov.ProviderUrl, "", model.VideoGenRequest{
		UpstreamModel: "wan2-2-t2v-a14b",
		Prompt:        "a hummingbird in golden light",
	}, opts)
	if err != nil {
		t.Fatalf("CreateVideoDOAIWithOptions: %v", err)
	}
	if id != "vid_egress_1" || status != "queued" {
		t.Fatalf("create got (%q, %q), want (vid_egress_1, queued)", id, status)
	}

	st, _, err := model.RetrieveVideoDOAIWithOptions(context.Background(), prov.ProviderUrl, "", id, opts)
	if err != nil {
		t.Fatalf("RetrieveVideoDOAIWithOptions: %v", err)
	}
	if st != "completed" {
		t.Fatalf("retrieve status = %q, want completed", st)
	}

	data, mime, err := model.DownloadVideoBytesDOAIWithOptions(context.Background(), prov.ProviderUrl, "", id, opts)
	if err != nil {
		t.Fatalf("DownloadVideoBytesDOAIWithOptions: %v", err)
	}
	if string(data) != "FAKE_MP4_BYTES" || mime != "video/mp4" {
		t.Fatalf("download got (%q, %q), want (FAKE_MP4_BYTES, video/mp4)", string(data), mime)
	}
	if len(seen) != 3 {
		t.Fatalf("seen = %v, want 3 egress route calls", seen)
	}
}

// The usage import is the one request that keeps its key under enforce: it reads
// a connected account's own usage with that account's own key.
func TestAConnectedAccountsUsageIsReadWithItsOwnKey(t *testing.T) {
	p, _, _ := underEgress(t)
	var keys []string
	withFakeUsageHTTP(t, fakeUsageDoerFunc(func(r *http.Request) (*http.Response, error) {
		keys = append(keys, r.URL.Host+" "+r.Header.Get("Authorization"))
		return nil, context.Canceled
	}))
	_, _ = openrouterUsageImporter{base: "https://openrouter.ai/api/v1"}.importUsage(context.Background(), p, time.Now().AddDate(0, 0, -1), time.Now())
	if len(keys) == 0 {
		t.Fatal("the usage was not asked for")
	}
	for _, k := range keys {
		if k != "openrouter.ai Bearer "+rawKey {
			t.Errorf("asked as %q", k)
		}
	}
}
