// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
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

package placement

import (
	"strings"
	"testing"
)

func mustParse(t *testing.T, raw string) Policy {
	t.Helper()
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse(%s): %v", raw, err)
	}
	return p
}

func TestAnEmptyPolicyIsCloud(t *testing.T) {
	p := mustParse(t, "")
	if p.Mode != Cloud {
		t.Fatalf("mode = %q, want cloud", p.Mode)
	}
	if v := p.Admit(Ask{Chat, Confidential}, Target{Provider: "openrouter", Endpoint: "https://openrouter.ai/api/v1"}); !v.Allowed || v.Reason != "cloud" {
		t.Fatalf("cloud refused a vendor: %+v", v)
	}
}

func TestARequestTightensNeverWidens(t *testing.T) {
	for _, c := range []struct{ org, req, want Mode }{
		{Cloud, Private, Private},
		{Private, Cloud, Private},
		{Hybrid, Sovereign, Sovereign},
		{Sovereign, Hybrid, Sovereign},
		{Private, Private, Private},
	} {
		if got := Stricter(c.org, c.req); got != c.want {
			t.Errorf("Stricter(%s, %s) = %s, want %s", c.org, c.req, got, c.want)
		}
	}
}

func TestPrivateAdmitsOnlyListedEndpointsAndNoGrant(t *testing.T) {
	p := mustParse(t, `{"mode":"private","endpoints":["http://127.0.0.1:8080","http://engine.hanzo.svc:3690/"]}`)
	ask := Ask{Chat, Confidential}
	for _, ok := range []string{"http://127.0.0.1:8080/v1", "http://ENGINE.hanzo.svc:3690/v1/chat"} {
		if v := p.Admit(ask, Target{Provider: "local", Endpoint: ok}); !v.Allowed || v.Reason != "endpoint" {
			t.Errorf("%s refused: %+v", ok, v)
		}
	}
	for _, no := range []string{"http://127.0.0.1:8081", "https://openrouter.ai/api/v1", "https://127.0.0.1:8080"} {
		if v := p.Admit(ask, Target{Provider: "openrouter", Endpoint: no}); v.Allowed {
			t.Errorf("%s admitted: %+v", no, v)
		}
	}
	if v := p.Admit(ask, Target{Provider: "x"}); v.Allowed || v.Reason != "unstated" {
		t.Errorf("an unstated endpoint was admitted: %+v", v)
	}
	if _, err := Parse([]byte(`{"mode":"private","grants":[{"id":"g","provider":"openrouter","workloads":["chat"],"classes":["public"]}]}`)); err == nil {
		t.Fatal("a private policy took a grant")
	}
}

func TestHybridAdmitsARemoteProviderOnlyForItsGrant(t *testing.T) {
	p := mustParse(t, `{"mode":"hybrid","endpoints":["http://10.0.0.5:8000"],
		"grants":[{"id":"or-public-chat","provider":"OpenRouter","workloads":["chat"],"classes":["public","internal"]}]}`)
	vendor := Target{Provider: "openrouter", Endpoint: "https://openrouter.ai/api/v1"}
	if v := p.Admit(Ask{Chat, Public}, vendor); !v.Allowed || v.Grant != "or-public-chat" {
		t.Fatalf("the grant did not admit its own call: %+v", v)
	}
	for _, a := range []Ask{{Chat, Confidential}, {Chat, Restricted}, {Embeddings, Public}, {Rerank, Internal}} {
		if v := p.Admit(a, vendor); v.Allowed {
			t.Errorf("%+v admitted outside its grant: %+v", a, v)
		}
	}
	if v := p.Admit(Ask{Chat, Public}, Target{Provider: "anthropic", Endpoint: "https://api.anthropic.com"}); v.Allowed {
		t.Errorf("a provider no grant names was admitted: %+v", v)
	}
	if v := p.Admit(Ask{Embeddings, Restricted}, Target{Provider: "local", Endpoint: "http://10.0.0.5:8000/v1"}); !v.Allowed {
		t.Errorf("a listed endpoint was refused in hybrid: %+v", v)
	}
}

func TestSovereignHoldsHopsToo(t *testing.T) {
	hop := Target{Provider: "enso", Endpoint: "http://enso.hanzo.svc:8080", Hop: true}
	ask := Ask{Chat, Confidential}
	if v := mustParse(t, `{"mode":"private"}`).Admit(ask, hop); !v.Allowed || v.Reason != "hop" {
		t.Fatalf("private refused a platform hop: %+v", v)
	}
	if v := mustParse(t, `{"mode":"sovereign"}`).Admit(ask, hop); v.Allowed {
		t.Fatalf("sovereign admitted an unlisted hop: %+v", v)
	}
	if v := mustParse(t, `{"mode":"sovereign","endpoints":["http://enso.hanzo.svc:8080"]}`).Admit(ask, hop); !v.Allowed {
		t.Fatalf("sovereign refused a listed hop: %+v", v)
	}
	if v := mustParse(t, `{"mode":"sovereign"}`).Admit(ask, Target{Provider: "enso", Endpoint: InProcess, Hop: true}); !v.Allowed {
		t.Fatalf("sovereign refused this process: %+v", v)
	}
}

func TestAPublicAddressIsNeverLocal(t *testing.T) {
	for _, e := range []string{"https://openrouter.ai", "http://8.8.8.8:80", "http://[2001:4860::8888]:80", "https://api.anthropic.com"} {
		if _, err := Parse([]byte(`{"mode":"private","endpoints":["` + e + `"]}`)); err == nil {
			t.Errorf("%s was accepted as a local endpoint", e)
		}
	}
	for _, e := range []string{"http://localhost:11434", "http://192.168.1.4:8000", "http://[fd00::1]:80", "http://gpu-box:8000", "http://spark.lan:80", "http://engine.default.svc.cluster.local:80"} {
		if _, err := Parse([]byte(`{"mode":"private","endpoints":["` + e + `"]}`)); err != nil {
			t.Errorf("%s was refused: %v", e, err)
		}
	}
	for _, e := range []string{"ftp://10.0.0.1", "http://user:pw@10.0.0.1", "10.0.0.1:80", "http://"} {
		if _, err := Parse([]byte(`{"mode":"private","endpoints":["` + e + `"]}`)); err == nil {
			t.Errorf("%q was accepted", e)
		}
	}
}

func TestTheDigestIsDeterministic(t *testing.T) {
	a := mustParse(t, `{"mode":"HYBRID","endpoints":["http://b.lan","http://a.lan:80","http://a.lan"],
		"grants":[{"id":"z","provider":"x","workloads":["rerank","chat","chat"],"classes":["public"]},{"id":"a","provider":"y","workloads":["chat"],"classes":["internal","public"]}]}`)
	b := mustParse(t, `{"grants":[{"id":"a","provider":"Y","workloads":["chat"],"classes":["public","internal"]},{"id":"z","provider":"x","workloads":["chat","rerank"],"classes":["public"]}],
		"endpoints":["http://a.lan:80","http://b.lan:80"],"mode":"hybrid"}`)
	ca, _ := a.Canonical()
	cb, _ := b.Canonical()
	if string(ca) != string(cb) || a.Digest() != b.Digest() || len(a.Digest()) != 64 {
		t.Fatalf("one policy, two forms:\n%s\n%s", ca, cb)
	}
	want := `{"mode":"hybrid","endpoints":["http://a.lan:80","http://b.lan:80"],"grants":[{"id":"a","provider":"y","workloads":["chat"],"classes":["internal","public"]},{"id":"z","provider":"x","workloads":["chat","rerank"],"classes":["public"]}]}`
	if string(ca) != want {
		t.Fatalf("canonical form:\n got %s\nwant %s", ca, want)
	}
	if c := mustParse(t, `{"mode":"private"}`); c.Digest() == a.Digest() {
		t.Fatal("two policies share a digest")
	}
}

func TestTheParseRefusesWhatItDoesNotKnow(t *testing.T) {
	for _, raw := range []string{
		`{"mode":"local"}`,
		`{"mode":"private","fallback":true}`,
		`{"mode":"hybrid","grants":[{"id":"g","provider":"p","workloads":["chat"],"classes":["secret"]}]}`,
		`{"mode":"hybrid","grants":[{"id":"g","provider":"p","workloads":["mine"],"classes":["public"]}]}`,
		`{"mode":"hybrid","grants":[{"id":"g","provider":"p"}]}`,
		`{"mode":"hybrid","grants":[{"id":"g","provider":"p","workloads":["chat"],"classes":["public"]},{"id":"g","provider":"q","workloads":["chat"],"classes":["public"]}]}`,
		`{"mode":"hybrid","grants":[{"provider":"p","workloads":["chat"],"classes":["public"]}]}`,
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		} else if !strings.HasPrefix(err.Error(), "placement: ") {
			t.Errorf("unprefixed error %v", err)
		}
	}
	if c, ok := ParseClass(""); !ok || c != Confidential {
		t.Fatalf("an unstated class is %q, want confidential", c)
	}
	if _, ok := ParseClass("secret"); ok {
		t.Fatal("ParseClass took an unknown class")
	}
}
