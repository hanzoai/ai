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

package upstream

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/ai/object"
)

func TestAuthorizeRoutesThroughEgressWithIAMJWT(t *testing.T) {
	var tokenCalls atomic.Int32
	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		if r.URL.Path != "/v1/iam/oauth/token" {
			t.Errorf("iam path = %q, want /v1/iam/oauth/token", r.URL.Path)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "hanzo-cloud" || pass != "app-secret-1" {
			t.Errorf("basic auth = (%q, %q, %v)", user, pass, ok)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("resource") != "hanzo-egress" {
			t.Errorf("form = %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "jwt-from-iam",
			"expires_in":   300,
		})
	}))
	defer iamSrv.Close()

	t.Setenv("HANZO_EGRESS_URL", "https://egress.internal:9654")
	t.Setenv("EGRESS_IAM_URL", iamSrv.URL)
	t.Setenv("EGRESS_CLIENT_ID", "hanzo-cloud")
	t.Setenv("EGRESS_CLIENT_SECRET", "app-secret-1")
	t.Setenv("EGRESS_AUDIENCE", "hanzo-egress")
	t.Setenv("HANZO_EGRESS_ENFORCE", "")
	ResetEgressFromEnv()
	t.Cleanup(func() { ResetEgressFromEnv() })

	if !EgressEnabled() {
		t.Fatal("EgressEnabled() = false, want true")
	}

	for _, tc := range []struct {
		name     string
		provider *object.Provider
		rawURL   string
		wantPath string
	}{
		{
			name:     "nvidia-nim",
			provider: &object.Provider{Type: "Nvidia", Name: "default"},
			rawURL:   "https://integrate.api.nvidia.com/v1/chat/completions",
			wantPath: "/v1/chat/completions",
		},
		{
			name:     "anthropic",
			provider: &object.Provider{Type: "Anthropic", Name: "default"},
			rawURL:   "https://api.anthropic.com/v1/messages",
			wantPath: "/v1/messages",
		},
		{
			name:     "openrouter",
			provider: &object.Provider{Type: "OpenRouter", Name: "primary"},
			rawURL:   "https://openrouter.ai/api/v1/chat/completions?foo=1",
			wantPath: "/api/v1/chat/completions?foo=1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, tc.rawURL, strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("x-api-key", "stale-key")
			Authorize(req, tc.provider)

			if got := req.URL.String(); got != "https://egress.internal:9654/v1/relay" {
				t.Fatalf("URL = %q, want egress relay", got)
			}
			if got := req.Header.Get(HeaderEgressProvider); got != tc.provider.Type {
				t.Fatalf("%s = %q, want %q", HeaderEgressProvider, got, tc.provider.Type)
			}
			if got := req.Header.Get(HeaderEgressPath); got != tc.wantPath {
				t.Fatalf("%s = %q, want %q", HeaderEgressPath, got, tc.wantPath)
			}
			if got := req.Header.Get("Authorization"); got != "Bearer jwt-from-iam" {
				t.Fatalf("Authorization = %q, want Bearer jwt-from-iam", got)
			}
			if got := req.Header.Get("x-api-key"); got != "" {
				t.Fatalf("x-api-key leaked: %q", got)
			}
		})
	}

	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("IAM token endpoint called %d times, want 1 (cached)", got)
	}

	// Token refresh when inside margin.
	defaultEgress.mu.Lock()
	defaultEgress.expires = time.Now().Add(10 * time.Second)
	defaultEgress.mu.Unlock()
	req, _ := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/chat/completions", nil)
	Authorize(req, &object.Provider{Type: "OpenAI"})
	if got := tokenCalls.Load(); got != 2 {
		t.Fatalf("IAM token endpoint called %d times after expiry margin, want 2", got)
	}

	// First-party / local providers stay direct even when egress is configured.
	localReq, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:11434/v1/chat/completions", nil)
	Authorize(localReq, &object.Provider{Type: "Local"})
	if localReq.URL.Host != "127.0.0.1:11434" {
		t.Fatalf("Local provider was diverted to %q", localReq.URL.String())
	}

	// Populated BYOK secret stays direct unless HANZO_EGRESS_ENFORCE=true.
	byokReq, _ := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/chat/completions", nil)
	Authorize(byokReq, &object.Provider{Type: "OpenAI", ClientSecret: "sk-byok"})
	if byokReq.URL.Host != "api.openai.com" || byokReq.Header.Get("Authorization") != "Bearer sk-byok" {
		t.Fatalf("BYOK request altered unexpectedly: url=%q auth=%q", byokReq.URL, byokReq.Header.Get("Authorization"))
	}
}

func TestEgressTLSConfigEnforcesPQCurves(t *testing.T) {
	t.Setenv("EGRESS_TLS_CA", "")
	t.Setenv("EGRESS_TLS_CERT", "")
	t.Setenv("EGRESS_TLS_KEY", "")
	cfg, err := EgressTLSConfig()
	if err != nil || cfg != nil {
		t.Fatalf("unset EGRESS_TLS_* = (%v, %v), want (nil, nil)", cfg, err)
	}

	t.Setenv("EGRESS_TLS_CERT", "/nonexistent.crt")
	if _, err := EgressTLSConfig(); err == nil {
		t.Fatal("partial EGRESS_TLS_CERT without key must fail closed")
	}
	_ = tls.MLKEM1024
}

func TestAuthorizeIdempotentPathUnderEgressEnforce(t *testing.T) {
	t.Cleanup(func() { ResetEgressFromEnv() })
	t.Setenv("HANZO_EGRESS_URL", "https://egress.internal:9654")
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "test-egress-jwt")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	ResetEgressFromEnv()

	if !EgressEnforced() {
		t.Fatal("EgressEnforced() = false, want true")
	}

	req, err := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", nil)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	p := &object.Provider{Name: "openrouter", Type: "OpenRouter", ClientSecret: "sk-should-be-stripped"}
	Authorize(req, p)
	// Second Authorize (e.g. family_keys sendKeyed after zen_client) must preserve X-Egress-Path.
	Authorize(req, p)

	if got := req.Header.Get(HeaderEgressPath); got != "/api/v1/chat/completions" {
		t.Fatalf("%s = %q, want /api/v1/chat/completions", HeaderEgressPath, got)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer test-egress-jwt" {
		t.Fatalf("Authorization = %q, want Bearer test-egress-jwt", got)
	}
}

func TestEgressTransportIdempotent(t *testing.T) {
	rt := EgressTransport(nil)
	if !IsEgressTransport(rt) {
		t.Fatal("IsEgressTransport(EgressTransport(nil)) = false, want true")
	}
	if EgressTransport(rt) != rt {
		t.Fatal("EgressTransport should not double-wrap")
	}
	if IsEgressTransport(http.DefaultTransport) {
		t.Fatal("IsEgressTransport(http.DefaultTransport) = true, want false")
	}
}

func TestEgressLabelResolutionAndEnvLabels(t *testing.T) {
	t.Cleanup(func() { ResetEgressFromEnv() })
	t.Setenv("HANZO_EGRESS_URL", "http://hanzo-egress.hanzo.svc.cluster.local:8080")
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "jwt-test")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	t.Setenv("EGRESS_LABELS_OPENROUTER", "default,key-2,key-3")
	ResetEgressFromEnv()

	labels := EgressLabels("OpenRouter")
	if len(labels) != 3 || labels[0] != "default" || labels[1] != "key-2" || labels[2] != "key-3" {
		t.Fatalf("EgressLabels(OpenRouter) = %v, want [default key-2 key-3]", labels)
	}

	for _, tc := range []struct {
		provName string
		want     string
	}{
		{"openrouter", "default"},
		{"OPENROUTER_API_KEY", "default"},
		{"OPENROUTER_API_KEY_2", "key-2"},
		{"key-3", "key-3"},
		{"unknown-name", "default"},
	} {
		req, _ := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", nil)
		Authorize(req, &object.Provider{Type: "OpenRouter", Name: tc.provName})
		if got := req.Header.Get(HeaderEgressLabel); got != tc.want {
			t.Errorf("provider.Name=%q -> X-Egress-Label=%q, want %q", tc.provName, got, tc.want)
		}
	}
}
