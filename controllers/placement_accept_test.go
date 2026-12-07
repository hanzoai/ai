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

package controllers

// The acceptance tests of hanzoai/ai#195: placement holds every place a call's data
// could reach, a local outage is a refusal rather than a fallback, a revoked grant
// stops a call in flight, an organization's own endpoints are the only ones private
// admits, a child agent's call is held to its org's policy, and every decision is a
// receipt that holds no content.
//
// "Packet capture" here is every upstream on httptest counting what it was sent:
// the engine (which would forward to the arms) and a vendor standing for any remote
// provider. A refused call is one those counters never move for.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/ai/internal/authtest"
	iam "hanzo.ai/ai/internal/iam"
	"hanzo.ai/ai/object"
	"hanzo.ai/ai/placement"
	"github.com/luxfi/zap"
)

var placementSeq atomic.Int64

// counter is an upstream that counts every request it is sent, answering 200 or,
// once down, 503.
type counter struct {
	*httptest.Server
	hits atomic.Int64
	down atomic.Bool
}

func counting(t *testing.T) *counter {
	t.Helper()
	c := &counter{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if c.down.Load() {
			http.Error(w, `{"error":{"message":"down"}}`, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1]}]}`)
	}))
	t.Cleanup(c.Close)
	return c
}

// placementStore is a fresh store holding the placement tables and provider rows.
func placementStore(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:placement_%d?mode=memory&cache=shared", placementSeq.Add(1))
	restore, err := object.UseMemoryDB(dsn, &object.PlacementPolicy{}, &object.PlacementReceipt{}, &object.Provider{}, &object.ModelRoute{}, &object.Store{})
	if err != nil {
		t.Fatalf("UseMemoryDB: %v", err)
	}
	t.Cleanup(restore)
}

func setPlacement(t *testing.T, org, raw string) {
	t.Helper()
	p, err := placement.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("policy %s: %v", raw, err)
	}
	if _, err := object.SetPlacement(org, "acme/admin", p); err != nil {
		t.Fatalf("SetPlacement: %v", err)
	}
	// Put org back in cloud before the store goes (cleanups run last first), which
	// flushes the process-wide policy cache: the next test's acme is not this one's.
	t.Cleanup(func() { _, _ = object.SetPlacement(org, "", placement.Policy{Mode: placement.Cloud}) })
}

// localRoute is an engine catalog whose enso-flash runs on the org's own GPU only,
// and whose enso-pro runs on that GPU then OpenRouter.
func localRoute(gpu string) string {
	return `{"providers":{"gpu":{"base":"` + gpu + `/v1"},"openrouter":{"base":"https://openrouter.ai/api/v1"}},
"models":{
 "enso-flash":{"route":[{"provider":"gpu","upstream":"qwen-local","cost":{"in":"0","out":"0"}}]},
 "enso-pro":{"route":[{"provider":"gpu","upstream":"qwen-local","cost":{"in":"0","out":"0"}},{"provider":"openrouter","upstream":"openai/gpt-6.1-sol","cost":{"in":"2.20","out":"11.00","cache_read":"0.11","cache_write":"2.75"}}]},
 "enso-max":{"route":[{"provider":"gpu","upstream":"qwen-local","cost":{"in":"0","out":"0"}}]},
 "enso-ultra":{"route":[{"provider":"gpu","upstream":"qwen-local","cost":{"in":"0","out":"0"}}]}}}`
}

var alice = iam.User{Owner: "acme", Name: "alice"}

// placedChat sends model through both placement filters and then to the family, as
// a request arriving with headers would be: the status and body it is answered.
func placedChat(t *testing.T, u iam.User, model string, headers map[string]string, prompt string) (int, string, *ApiController) {
	t.Helper()
	body := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"` + prompt + `"}]}`)
	c := presenting(visit(http.MethodPost, "/v1/chat/completions"), authtest.Bearer(t, u))
	c.Fiber().Request().SetBody(body)
	for k, v := range headers {
		c.Fiber().Request().Header.Set(k, v)
	}
	if !Placing(c.Ctx) || !Placed(c.Ctx, func() string { return model }) {
		return c.Fiber().Response().StatusCode(), string(c.Fiber().Response().Body()), c
	}
	if out := c.pipeToFamily(ensoFam, "chat/completions", "openai", model, body, false, 0, u.Owner, &u, true, nil, time.Now()); out != nil {
		return http.StatusBadGateway, "handed on", c
	}
	return c.Fiber().Response().StatusCode(), drain(t, c), c
}

func receipts(t *testing.T, org string) []*object.PlacementReceipt {
	t.Helper()
	rs, err := object.PlacementReceipts(org, "", 100)
	if err != nil {
		t.Fatalf("receipts: %v", err)
	}
	return rs
}

// Private sends a model only when every arm of its route is the org's own; a route
// that also reaches a vendor is refused before anything is sent, and each decision
// is a receipt.
func TestPrivateSendsOnlyWhatRunsOnTheOrgsOwnEndpoints(t *testing.T) {
	orFees(t)
	placementStore(t)
	gpu := counting(t)
	e := ensoServiceAt(t)
	e.route = localRoute(gpu.URL)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["`+gpu.URL+`"]}`)

	status, body, c := placedChat(t, alice, "enso-flash", nil, "secret-prompt")
	if status != http.StatusOK || e.asked.Load() != 1 {
		t.Fatalf("enso-flash, all on the org's GPU, answered %d (%s) after %d sends", status, body, e.asked.Load())
	}
	if got := string(c.Fiber().Response().Header.Peek(PlacementHeader)); got != "private" {
		t.Errorf("%s = %q, want private", PlacementHeader, got)
	}
	status, body, _ = placedChat(t, alice, "enso-pro", nil, "secret-prompt")
	if status != http.StatusForbidden || !strings.Contains(body, "placement_refused") || strings.Contains(body, "openrouter") {
		t.Fatalf("enso-pro, which reaches OpenRouter, answered %d %s, want 403 naming no upstream", status, body)
	}
	if e.asked.Load() != 1 {
		t.Fatalf("the engine was sent %d requests; the refused one reached it", e.asked.Load())
	}

	// The fake engine says every answer came from OpenRouter, an arm the admitted
	// route did not hold: the after-the-fact check files that as a violation.
	rs := receipts(t, "acme")
	if len(rs) != 3 {
		t.Fatalf("%d receipts, want one a decision and one violation", len(rs))
	}
	pol, _ := object.PlacementOf("acme")
	byModel := map[string]*object.PlacementReceipt{}
	for _, r := range rs {
		if r.Decision == "violation" {
			if r.Model != "enso-flash" || r.Vendor != "openrouter" || r.Reason != "served-off-route" {
				t.Errorf("violation receipt %+v", r)
			}
			continue
		}
		byModel[r.Model] = r
		if r.Digest != pol.Digest() || r.Mode != "private" || r.Workload != "chat" || r.DataClass != "confidential" {
			t.Errorf("receipt %+v does not name the policy it was decided under", r)
		}
		raw, _ := json.Marshal(r)
		if strings.Contains(string(raw), "secret-prompt") {
			t.Fatalf("a receipt holds the prompt: %s", raw)
		}
	}
	if r := byModel["enso-flash"]; r == nil || r.Decision != "allowed" || !strings.Contains(r.Targets, `"reason":"endpoint"`) {
		t.Errorf("enso-flash's receipt: %+v", r)
	}
	if r := byModel["enso-pro"]; r == nil || r.Decision != "refused" || r.Reason != "not-local" || !strings.Contains(r.Targets, "https://openrouter.ai:443") {
		t.Errorf("enso-pro's receipt: %+v", r)
	}
}

// A local outage is a refusal: the engine is asked once, answers 503, and no model
// stands in for the one asked — nothing reaches anywhere else.
func TestALocalOutageIsARefusalNeverAFallback(t *testing.T) {
	orFees(t)
	placementStore(t)
	gpu := counting(t)
	e := ensoServiceAt(t)
	e.route = localRoute(gpu.URL)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["`+gpu.URL+`"]}`)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			e.asked.Add(1)
			http.Error(w, `{"error":{"message":"local GPU is down"}}`, http.StatusServiceUnavailable)
			return
		}
		e.serve(w, r)
	}))
	t.Cleanup(down.Close)
	t.Setenv("ENSO_URL", down.URL)

	ctx := context.WithValue(context.Background(), placingKey{}, &placing{org: "acme", class: placement.Confidential, workload: placement.Chat})
	if standInsPlaced(ctx) {
		t.Fatal("a private request may be answered by a stand-in")
	}
	if !standInsPlaced(context.Background()) {
		t.Fatal("a request no placement saw lost its stand-ins")
	}
	status, body, _ := placedChat(t, alice, "enso-flash", nil, "hi")
	if status < 500 || status == http.StatusOK {
		t.Fatalf("an outage answered %d %s", status, body)
	}
	if n := e.asked.Load(); n < 1 {
		t.Fatalf("the engine was never asked")
	}
}

// A grant revoked while a call is in flight stops its next send, and the engine is
// not asked.
func TestARevokedGrantStopsACallInFlight(t *testing.T) {
	orFees(t)
	placementStore(t)
	gpu := counting(t)
	e := ensoServiceAt(t)
	e.route = localRoute(gpu.URL)
	setPlacement(t, "acme", `{"mode":"hybrid","floor":"public","endpoints":["`+gpu.URL+`"],"grants":[{"id":"or-chat-public","provider":"openrouter","workloads":["chat"],"classes":["public"]}]}`)

	body := []byte(`{"model":"enso-pro","messages":[{"role":"user","content":"hi"}]}`)
	c := presenting(visit(http.MethodPost, "/v1/chat/completions"), authtest.Bearer(t, alice))
	c.Fiber().Request().SetBody(body)
	c.Fiber().Request().Header.Set(DataClassHeader, "public")
	if !Placing(c.Ctx) || !Placed(c.Ctx, func() string { return "enso-pro" }) {
		t.Fatalf("the grant did not admit its call: %d %s", answered(c), sent(c))
	}
	if r := receipts(t, "acme"); len(r) != 1 || !strings.Contains(r[0].Targets, `"grant":"or-chat-public"`) {
		t.Fatalf("the receipt does not name its grant: %+v", r)
	}
	// Revoked between admission and send.
	setPlacement(t, "acme", `{"mode":"hybrid","floor":"public","endpoints":["`+gpu.URL+`"]}`)
	if out := c.pipeToFamily(ensoFam, "chat/completions", "openai", "enso-pro", body, false, 0, "acme", &alice, true, nil, time.Now()); out != nil {
		t.Fatalf("handed on: %+v", out)
	}
	if answered(c) != http.StatusForbidden || e.asked.Load() != 0 {
		t.Fatalf("a revoked call answered %d after %d sends", answered(c), e.asked.Load())
	}
	// And a route-row cascade's next attempt is refused before it is dialled.
	if err := placedRow(c.Context(), "acme", candidate{"vendor", "m"}); err == nil {
		t.Fatal("a cascade attempt to a row with no address was admitted")
	}

	// A data class its grant does not name is refused from the start.
	status, out, _ := placedChat(t, alice, "enso-pro", map[string]string{DataClassHeader: "restricted"}, "hi")
	if status != http.StatusForbidden || !strings.Contains(out, "no grant") {
		t.Fatalf("restricted data answered %d %s", status, out)
	}
}

// A route-table model is held whole too: its primary and every fallback, each at
// its provider row's address. An embedding or rerank route with a remote row is not
// served in private, and a row that states no address is not either.
func TestNoRemoteEmbedderOrRerankerInPrivate(t *testing.T) {
	placementStore(t)
	gpu := counting(t)
	vendor := counting(t)
	for _, p := range []object.Provider{
		{Owner: "admin", Name: "gpu-embed", Category: "Model", Type: "Local", ProviderUrl: gpu.URL + "/v1", State: "Active"},
		{Owner: "admin", Name: "vendor-embed", Category: "Model", Type: "Local", ProviderUrl: vendor.URL + "/v1", State: "Active"},
	} {
		p := p
		if _, err := object.AddProvider(&p); err != nil {
			t.Fatalf("AddProvider: %v", err)
		}
	}
	for _, r := range []object.ModelRoute{
		{Owner: "built-in", ModelName: "local-embed", Provider: "gpu-embed", Upstream: "bge", Enabled: true},
		{Owner: "built-in", ModelName: "split-embed", Provider: "gpu-embed", Upstream: "bge", Fallback1: "vendor-embed", Fallback1Up: "bge", Enabled: true},
		{Owner: "built-in", ModelName: "vendor-rerank", Provider: "vendor-embed", Upstream: "rr", Enabled: true},
	} {
		r := r
		if _, err := object.AddModelRoute(&r); err != nil {
			t.Fatalf("AddModelRoute: %v", err)
		}
	}
	setPlacement(t, "acme", `{"mode":"private","endpoints":["`+gpu.URL+`"]}`)
	ask := func(path, model string) int {
		c := presenting(visit(http.MethodPost, path), authtest.Bearer(t, alice))
		c.Fiber().Request().SetBody([]byte(`{"model":"` + model + `","input":"x","query":"q","documents":["d"]}`))
		if !Placing(c.Ctx) || !Placed(c.Ctx, func() string { return model }) {
			return answered(c)
		}
		return http.StatusOK
	}
	if s := ask("/v1/embeddings", "local-embed"); s != http.StatusOK {
		t.Errorf("an embedder on the org's GPU answered %d: %+v", s, receipts(t, "acme")[0])
	}
	if s := ask("/v1/embeddings", "split-embed"); s != http.StatusForbidden {
		t.Errorf("an embedder whose fallback is a vendor answered %d, want 403", s)
	}
	if s := ask("/v1/rerank", "vendor-rerank"); s != http.StatusForbidden {
		t.Errorf("a vendor reranker answered %d, want 403", s)
	}
	if s := ask("/v1/embeddings", "nobody-routes-this"); s != http.StatusForbidden {
		t.Errorf("an unroutable model answered %d, want 403", s)
	}
	// Retrieval embeds through the platform's embedder, which no store here names:
	// unstated, so it is not sent.
	if s := ask("/v1/ai/rag/query", ""); s != http.StatusForbidden {
		t.Errorf("retrieval through an unstated embedder answered %d, want 403", s)
	}
	// Memory embeds through the org's own store embedder, read or write: none is
	// stated here, so a search is refused rather than sent somewhere unnamed.
	mem := presenting(visit(http.MethodGet, "/v1/ai/memory/search"), authtest.Bearer(t, alice))
	if Placing(mem.Ctx) && Placed(mem.Ctx, func() string { return "" }) {
		t.Errorf("a memory search was admitted through an unstated embedder: %+v", receipts(t, "acme")[0])
	}
}

// A child agent calls on its own credential: a program's token, or a member's key.
// Either acts in the org, so the org's policy holds it; and a request may tighten its
// org's mode but never widen it.
func TestAChildAgentIsHeldToItsOrgsPolicy(t *testing.T) {
	orFees(t)
	placementStore(t)
	gpu := counting(t)
	e := ensoServiceAt(t)
	e.route = localRoute(gpu.URL)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["`+gpu.URL+`"]}`)

	agent := iam.User{Owner: "acme", Name: "sub-agent", Type: "application"}
	if status, body, _ := placedChat(t, agent, "enso-pro", nil, "hi"); status != http.StatusForbidden {
		t.Fatalf("a child agent's call reached a vendor: %d %s", status, body)
	}
	if status, body, _ := placedChat(t, agent, "enso-pro", map[string]string{PlacementHeader: "cloud"}, "hi"); status != http.StatusForbidden {
		t.Fatalf("asking for cloud widened a private org: %d %s", status, body)
	}
	if status, _, _ := placedChat(t, agent, "enso-flash", nil, "hi"); status != http.StatusOK {
		t.Fatalf("a child agent's local call answered %d", status)
	}

	// An org in cloud whose parent run asked for private passes that on: the child's
	// request carries the header, and is held to it.
	bob := iam.User{Owner: "globex", Name: "bob"}
	if status, body, _ := placedChat(t, bob, "enso-flash", map[string]string{PlacementHeader: "private"}, "hi"); status != http.StatusForbidden {
		t.Fatalf("a request asking for private in a cloud org was not held to it: %d %s", status, body)
	}
	if status, _, _ := placedChat(t, bob, "enso-flash", map[string]string{PlacementHeader: "regional"}, "hi"); status != http.StatusBadRequest {
		t.Fatalf("an unknown placement answered %d, want 400", status)
	}
	if e.asked.Load() != 1 {
		t.Fatalf("the engine was sent %d requests, want only the admitted one", e.asked.Load())
	}
}

// Sovereign holds hops too: the family service and the decision service the router
// shows the request to. A hop the org did not list is refused; one in this process
// is no hop.
func TestSovereignHoldsTheHops(t *testing.T) {
	orFees(t)
	placementStore(t)
	gpu := counting(t)
	kai := counting(t)
	e := ensoServiceAt(t)
	e.route = localRoute(gpu.URL)
	t.Setenv("KAI_URL", kai.URL)
	setPlacement(t, "acme", `{"mode":"sovereign","endpoints":["`+gpu.URL+`"]}`)
	if status, body, _ := placedChat(t, alice, "enso-flash", nil, "hi"); status != http.StatusForbidden {
		t.Fatalf("sovereign sent through an unlisted family service: %d %s", status, body)
	}
	setPlacement(t, "acme", `{"mode":"sovereign","endpoints":["`+gpu.URL+`","`+e.URL+`"]}`)
	if status, body, _ := placedChat(t, alice, "enso-flash", nil, "hi"); status != http.StatusOK {
		t.Fatalf("sovereign refused a route all of whose hops and arms it lists: %d %s", status, body)
	}
	ctx := context.WithValue(context.Background(), placingKey{}, &placing{org: "acme", class: placement.Confidential, workload: placement.Chat})
	a := routerAsk([]byte(`{"messages":[{"role":"user","content":"prove the theorem"}]}`))
	if _, ok := kaiEffort(ctx, "acme", "r1", a, "math"); ok || kai.hits.Load() != 0 {
		t.Fatalf("the router showed a sovereign request to an unlisted Kai (%d hits)", kai.hits.Load())
	}
	// Private trusts the platform's own hops.
	setPlacement(t, "acme", `{"mode":"private","endpoints":["`+gpu.URL+`"]}`)
	if !hopPlaced(ctx, placement.Target{Provider: object.KaiName, Endpoint: kai.URL}) {
		t.Fatal("private refused the platform's decision hop")
	}
	// Text generation is never asked of Kai: a Zen decision passes through Kai to an
	// arm nobody names here, so outside cloud it is not sent.
	if _, v := admit(mustPolicy(t, "acme"), placement.Ask{Workload: placement.Decision, Class: placement.Confidential}, decisionTargets("zenlm/zen6")); v.Allowed {
		t.Fatal("a Zen decision was admitted in private")
	}
}

func mustPolicy(t *testing.T, org string) placement.Policy {
	t.Helper()
	p, err := object.PlacementOf(org)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The surface: every member reads the policy; only an org admin writes it; a public
// address is never accepted as the org's own; receipts are an admin's to read.
func TestThePolicySurface(t *testing.T) {
	placementStore(t)
	admin := iam.User{Owner: "acme", Name: "root", IsAdmin: true}
	do := func(u iam.User, method, target, body string) (int, string) {
		c := presenting(visit(method, target), authtest.Bearer(t, u))
		if body != "" {
			c.Fiber().Request().SetBody([]byte(body))
		}
		switch {
		case method == http.MethodPut:
			c.SetPlacement()
		case strings.HasSuffix(target, "/receipts"):
			c.GetPlacementReceipts()
		default:
			c.GetPlacement()
		}
		return answered(c), sent(c)
	}
	if s, b := do(alice, http.MethodPut, "/v1/ai/placement", `{"mode":"cloud"}`); s != http.StatusForbidden {
		t.Fatalf("a member wrote the policy: %d %s", s, b)
	}
	if s, b := do(admin, http.MethodPut, "/v1/ai/placement", `{"mode":"private","endpoints":["https://openrouter.ai"]}`); s != http.StatusBadRequest {
		t.Fatalf("a vendor's address was taken as the org's own: %d %s", s, b)
	}
	if s, b := do(admin, http.MethodPut, "/v1/ai/placement", `{"mode":"private","endpoints":["http://10.1.2.3:8000"]}`); s != http.StatusOK || !strings.Contains(b, `"digest"`) {
		t.Fatalf("an admin could not write: %d %s", s, b)
	}
	if s, b := do(alice, http.MethodGet, "/v1/ai/placement", ""); s != http.StatusOK || !strings.Contains(b, `"mode":"private"`) || !strings.Contains(b, "http://10.1.2.3:8000") {
		t.Fatalf("a member could not read: %d %s", s, b)
	}
	if s, _ := do(alice, http.MethodGet, "/v1/ai/placement/receipts", ""); s != http.StatusForbidden {
		t.Fatalf("a member read receipts: %d", s)
	}
	if s, b := do(admin, http.MethodGet, "/v1/ai/placement/receipts", ""); s != http.StatusOK {
		t.Fatalf("an admin could not read receipts: %d %s", s, b)
	}
}

// What a call settled for is written onto the receipt it was admitted under.
func TestAReceiptCarriesWhatItsCallCost(t *testing.T) {
	placementStore(t)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["http://10.1.2.3:8000"]}`)
	r := &object.PlacementReceipt{Owner: "acme", Mode: "private", Model: "enso-flash", Decision: "allowed", Targets: "[]"}
	if err := object.AddPlacementReceipt(r); err != nil {
		t.Fatal(err)
	}
	cost := int64(1234)
	if err := object.SettlePlacement(r.Id, &cost, 5678, "qwen-local", "gpu"); err != nil {
		t.Fatal(err)
	}
	got, err := object.PlacementReceipts("acme", r.Id, 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("receipt by id: %v %v", got, err)
	}
	if g := got[0]; !g.Settled || !g.Costed || g.CostNano != 1234 || g.BilledNano != 5678 || g.Served != "qwen-local" || g.Vendor != "gpu" {
		t.Fatalf("settled receipt %+v", g)
	}
	if other, _ := object.PlacementReceipts("globex", r.Id, 1); len(other) != 0 {
		t.Fatal("another org read the receipt")
	}
}

// Outside cloud a policy that cannot be read admits nothing: a store without the
// placement table answers every read with an error, and the call is refused.
func TestAnUnreadablePolicyAdmitsNothing(t *testing.T) {
	dsn := fmt.Sprintf("file:placement_broken_%d?mode=memory&cache=shared", placementSeq.Add(1))
	restore, err := object.UseMemoryDB(dsn, &object.Provider{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	initech := iam.User{Owner: "initech", Name: "peter"}
	c := presenting(visit(http.MethodPost, "/v1/chat/completions"), authtest.Bearer(t, initech))
	c.Fiber().Request().SetBody([]byte(`{"model":"enso-flash"}`))
	if Placing(c.Ctx) || answered(c) != http.StatusServiceUnavailable || !strings.Contains(sent(c), "placement_unavailable") {
		t.Fatalf("an unreadable policy answered %d %s", answered(c), sent(c))
	}
}

// zapRequest is a MsgType 200 request carrying headers and a body.
func zapRequest(t *testing.T, method, path string, headers map[string]string, body string) *zap.Message {
	t.Helper()
	h, _ := json.Marshal(headers)
	b := zap.NewBuilder(1024)
	obj := b.StartObject(40)
	obj.SetText(0, method)
	obj.SetText(8, path)
	obj.SetBytes(16, h)
	obj.SetBytes(24, []byte(body))
	obj.SetText(32, "")
	obj.FinishAsRoot()
	msg, err := zap.Parse(b.FinishWithFlags(object.MsgTypeHTTPRequest << 8))
	if err != nil {
		t.Fatalf("build gateway request: %v", err)
	}
	return msg
}

// No ZAP door serves a placed org's call by a fast handler that holds no placement:
// the gateway sends it through the router, carrying the headers placement and the
// acting org are read from, and the native wire refuses it.
func TestAPlacedOrgsZapCallGoesThroughTheRouter(t *testing.T) {
	placementStore(t)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["http://10.1.2.3:8000"]}`)
	var seen *http.Request
	router := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r
		w.WriteHeader(http.StatusForbidden)
	})
	auth := authtest.Bearer(t, alice)
	msg, err := gateway(router)(context.Background(), "gw", zapRequest(t, "POST", "/v1/chat/completions",
		map[string]string{"Authorization": auth, "X-Org-Id": "acme", DataClassHeader: "public"}, `{"model":"enso-pro"}`))
	if err != nil {
		t.Fatal(err)
	}
	if seen == nil {
		t.Fatal("a private org's chat was served by the fast handler, past every filter")
	}
	if seen.Header.Get("X-Org-Id") != "acme" || seen.Header.Get(DataClassHeader) != "public" || seen.Header.Get("Authorization") != auth {
		t.Errorf("the router was not handed what placement reads: %v", seen.Header)
	}
	if got := msg.Root().Uint32(0); got != http.StatusForbidden {
		t.Errorf("status %d, want the router's", got)
	}

	// A cloud org's call keeps its fast path.
	seen = nil
	bob := iam.User{Owner: "globex", Name: "bob"}
	if zapPlaced(context.WithValue(context.Background(), gatewayHeaders{}, []byte(`{}`)), authtest.Bearer(t, bob)) {
		t.Error("a cloud org's ZAP call was taken off its fast path")
	}
	// Asking for private over ZAP is placement too.
	if !zapPlaced(context.WithValue(context.Background(), gatewayHeaders{}, []byte(`{"`+PlacementHeader+`":"private"}`)), authtest.Bearer(t, bob)) {
		t.Error("a request asking for private over ZAP kept the fast path")
	}

	// The native wire has no router: it refuses the placed org's calls.
	b := zap.NewBuilder(512)
	obj := b.StartObject(24)
	obj.SetText(object.CloudReqMethod, "embeddings")
	obj.SetText(object.CloudReqAuth, auth)
	obj.SetBytes(object.CloudReqBody, []byte(`{"model":"x","input":"y"}`))
	obj.FinishAsRoot()
	req, err := zap.Parse(b.FinishWithFlags(object.MsgTypeCloud << 8))
	if err != nil {
		t.Fatal(err)
	}
	out, err := handleCloudService(context.Background(), "peer", req)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.Root().Uint32(object.CloudRespStatus); got != http.StatusForbidden {
		t.Errorf("the native wire answered a placed org's embeddings %d, want 403", got)
	}
}

// A caller's label cannot open a grant: a policy with no floor reads "public" as
// confidential, so a grant written for public data opens only where the org said it
// trusts its callers' labels.
func TestALabelCannotWidenAGrant(t *testing.T) {
	orFees(t)
	placementStore(t)
	gpu := counting(t)
	e := ensoServiceAt(t)
	e.route = localRoute(gpu.URL)
	setPlacement(t, "acme", `{"mode":"hybrid","endpoints":["`+gpu.URL+`"],"grants":[{"id":"or-chat-public","provider":"openrouter","workloads":["chat"],"classes":["public"]}]}`)
	status, body, _ := placedChat(t, alice, "enso-pro", map[string]string{DataClassHeader: "public"}, "hi")
	if status != http.StatusForbidden {
		t.Fatalf("a caller's public label opened a public grant with no floor: %d %s", status, body)
	}
	if r := receipts(t, "acme"); len(r) != 1 || r[0].DataClass != "confidential" {
		t.Fatalf("the receipt does not hold the class the call was held at: %+v", r)
	}
	if e.asked.Load() != 0 {
		t.Fatal("the engine was sent the refused call")
	}
}

// The side paths that see a call's content — the training judge and the learned
// router engine — are shown nothing outside cloud.
func TestNoSidePathSeesAPlacedOrgsContent(t *testing.T) {
	placementStore(t)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["http://10.1.2.3:8000"]}`)
	if orgCloud("acme") {
		t.Fatal("a private org reads as cloud to the judge and the router engine")
	}
	if !orgCloud("globex") {
		t.Fatal("a cloud org lost its judge and router engine")
	}
	ctx := context.WithValue(context.Background(), placingKey{}, &placing{org: "globex", asked: placement.Private, class: placement.Confidential, workload: placement.Chat})
	if sideCloud(ctx, "globex") {
		t.Fatal("a request that asked for private was shown to the judge")
	}
}

// A store that fails after an org was read keeps what was read: a cloud org is not
// refused by a blip, and a placed org is not opened by one.
func TestAStoreBlipKeepsThePolicyLastRead(t *testing.T) {
	placementStore(t)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["http://10.1.2.3:8000"]}`)
	if p, err := object.PlacementOf("acme"); err != nil || p.Mode != placement.Private {
		t.Fatalf("first read: %v %v", p, err)
	}
	if p, err := object.PlacementOf("globex"); err != nil || p.Mode != placement.Cloud {
		t.Fatalf("first read: %v %v", p, err)
	}
	// The store loses its table.
	dsn := fmt.Sprintf("file:placement_blip_%d?mode=memory&cache=shared", placementSeq.Add(1))
	restore, err := object.UseMemoryDB(dsn, &object.Provider{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	time.Sleep(6 * time.Second) // past the cache's TTL, so the next read asks the store
	if p, err := object.PlacementOf("acme"); err != nil || p.Mode != placement.Private {
		t.Fatalf("a blip opened a private org: %v %v", p, err)
	}
	if p, err := object.PlacementOf("globex"); err != nil || p.Mode != placement.Cloud {
		t.Fatalf("a blip refused a cloud org: %v %v", p, err)
	}
}

// The ZAP registry matches by prefix, so a placed org's write at any path below a
// fast handler's prefix goes through the router too.
func TestAPlacedOrgsZapWriteAtAnyPathGoesThroughTheRouter(t *testing.T) {
	placementStore(t)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["http://10.1.2.3:8000"]}`)
	auth := authtest.Bearer(t, alice)
	for _, method := range []string{"POST", "GET", "HEAD", "OPTIONS", "PUT"} {
		for _, path := range []string{"/v1/chat/completions", "/v1/embeddings", "/v1/embeddings/x", "/v1/rerank", "/v1/rerank/x", "/v1/images/generations", "/v1/images/edits", "/v1/audio/speech/x", "/v1/videos/generations/x", "/v1/completions", "/v1/chat"} {
			var seen *http.Request
			router := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r; w.WriteHeader(http.StatusForbidden) })
			if _, err := gateway(router)(context.Background(), "gw", zapRequest(t, method, path, map[string]string{"Authorization": auth}, `{"model":"x"}`)); err != nil {
				t.Fatal(err)
			}
			if seen == nil {
				t.Errorf("%s %s from a private org was served by a fast handler", method, path)
			}
		}
	}
}

// A vendor/provider API key stored in the provider table is billed to its row's
// owner, so HTTP placement, legacy answer refusal, and ZAP routing must all hold
// it to that owning org's placement — even when IAM_ORG defaults to a cloud org.
func TestAProviderKeyIsHeldToItsOwningOrgsPlacement(t *testing.T) {
	orFees(t)
	placementStore(t)
	t.Setenv("IAM_ORG", "hanzo")
	gpu := counting(t)
	e := ensoServiceAt(t)
	e.route = localRoute(gpu.URL)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["`+gpu.URL+`"]}`)

	const pkey = "sk-provider-acme-placement-test"
	if _, err := object.AddProvider(&object.Provider{
		Owner:       "acme",
		Name:        "acme-vendor",
		Category:    "Model",
		Type:        "OpenAI",
		ProviderKey: pkey,
		ProviderUrl: "https://api.openai.com/v1",
	}); err != nil {
		t.Fatalf("AddProvider: %v", err)
	}

	// HTTP: enso-pro (which reaches OpenRouter) is refused 403 and receipted under acme.
	body := []byte(`{"model":"enso-pro","messages":[{"role":"user","content":"secret"}]}`)
	c := presenting(visit(http.MethodPost, "/v1/chat/completions"), "Bearer "+pkey)
	c.Fiber().Request().SetBody(body)
	if !Placing(c.Ctx) {
		t.Fatalf("Placing refused provider key unexpectedly: %d %s", answered(c), sent(c))
	}
	if Placed(c.Ctx, func() string { return "enso-pro" }) {
		t.Fatal("a private org's provider key bypassed HTTP placement for enso-pro")
	}
	if answered(c) != http.StatusForbidden {
		t.Fatalf("status %d, want 403", answered(c))
	}
	if rs := receipts(t, "acme"); len(rs) != 1 || rs[0].Decision != "refused" || rs[0].Owner != "acme" {
		t.Fatalf("expected refusal receipt under acme, got %+v", rs)
	}

	// Legacy answer door: refusedOffPlacement uses the same org resolution.
	legacy := presenting(visit(http.MethodGet, "/v1/ai/get-answer"), "Bearer "+pkey)
	if !legacy.refusedOffPlacement() {
		t.Fatal("refusedOffPlacement admitted a private org's provider key")
	}

	// ZAP gateway: provider key of a private org must go through the router, not fast handlers.
	var seen *http.Request
	router := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r
		w.WriteHeader(http.StatusForbidden)
	})
	if _, err := gateway(router)(context.Background(), "gw", zapRequest(t, "POST", "/v1/chat/completions",
		map[string]string{"Authorization": "Bearer " + pkey}, `{"model":"enso-pro"}`)); err != nil {
		t.Fatal(err)
	}
	if seen == nil {
		t.Fatal("a private org's provider key bypassed ZAP placement and hit a fast handler")
	}
}

// When the acting org and the principal's home org both have placement policies,
// a target is admitted only when BOTH policies admit it — not merely the one whose
// mode happens to be compared first.
func TestTwoPlacedOrgsBothMustAdmit(t *testing.T) {
	orFees(t)
	placementStore(t)
	gpuA := counting(t)
	gpuB := counting(t)
	e := ensoServiceAt(t)
	e.route = localRoute(gpuA.URL)
	setPlacement(t, "globex", `{"mode":"private","endpoints":["`+gpuA.URL+`"]}`)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["`+gpuB.URL+`"]}`)

	// Alice (home org acme, private on gpuB) acts in globex (private on gpuA).
	// enso-flash runs on gpuA — admitted by globex, NOT admitted by acme.
	p := &placing{org: "globex", also: "acme", class: placement.Confidential, workload: placement.Chat}
	c := visit(http.MethodPost, "/v1/chat/completions")
	c.Locals(placingKey{}, p)
	c.SetContext(context.WithValue(c.Context(), placingKey{}, p))
	if Placed(c.Ctx, func() string { return "enso-flash" }) {
		t.Fatal("enso-flash on gpuA was admitted even though acme only permits gpuB")
	}
	if answered(c) != http.StatusForbidden {
		t.Fatalf("status %d, want 403", answered(c))
	}
}

// Updating one org's placement policy invalidates only that org's cache entry so
// unrelated orgs keep their cached policies across a subsequent store blip.
func TestOneOrgsPlacementUpdateDoesNotEvictAnotherOrgsCache(t *testing.T) {
	placementStore(t)
	setPlacement(t, "acme", `{"mode":"private","endpoints":["http://10.1.2.3:8000"]}`)
	if p, err := object.PlacementOf("globex"); err != nil || p.Mode != placement.Cloud {
		t.Fatalf("initial globex read: %v %v", p, err)
	}
	// Update acme's policy: must not evict globex from cache.
	setPlacement(t, "acme", `{"mode":"sovereign","endpoints":["http://10.1.2.3:8000"]}`)

	// Simulate store losing placement_policy immediately after acme's update.
	dsn := fmt.Sprintf("file:placement_evict_%d?mode=memory&cache=shared", placementSeq.Add(1))
	restore, err := object.UseMemoryDB(dsn, &object.Provider{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)

	// globex was already cached and was not evicted by acme's PUT -> still readable as cloud.
	if p, err := object.PlacementOf("globex"); err != nil || p.Mode != placement.Cloud {
		t.Fatalf("acme's update evicted globex's cache entry: got %v, err %v", p, err)
	}
	// acme was evicted by its own PUT -> must fail closed during store outage.
	if _, err := object.PlacementOf("acme"); err == nil {
		t.Fatal("acme should have been evicted by its own update and failed closed on store outage")
	}
}
