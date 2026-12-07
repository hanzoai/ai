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

// placement.go — where an organization's calls may run (package placement), held
// on every path a call leaves by.
//
// A call is decided twice and held at every send:
//
//	Placing   (routers.PlacementFilter, ahead of every reader of the model) reads the
//	          org's policy and the request's own X-Hanzo-Placement / X-Hanzo-Data-Class,
//	          and refuses a header it cannot read or a policy it cannot load. It runs
//	          whether or not billing is configured: a standalone aid is where a
//	          sovereign deployment runs.
//	Placed    (routers.PlacementCheckFilter, after the balance gate, so after every
//	          rewrite of the model the gate makes) resolves EVERY place the model's
//	          data could reach — the family service, each arm of its route, each row
//	          and fallback of a route table entry, the maker a resale SKU is asked of
//	          first — and admits the call only if the policy admits all of them. The
//	          engine walks its own rungs, so a route is admitted whole or not at all:
//	          that is what makes a local outage a refusal instead of a fallback.
//	at send   each family dispatch and each attempt of a route-row cascade re-reads
//	          the policy (a revoked grant stops the next attempt), and no stand-in
//	          model is asked in another's place outside cloud.
//
// Every decision outside cloud is a receipt (object.PlacementReceipt): mode, policy
// digest, workload, data class, model, each target with its verdict, and — once the
// call settles — the arm that answered and what it cost. No prompt, no content.
// A receipt that cannot be filed is a refusal.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"hanzo.ai/ai/log"
	"hanzo.ai/ai/object"
	"hanzo.ai/ai/placement"
	"hanzo.ai/ai/retrieval"
	"zap-proto.io/zip"
)

const (
	// PlacementHeader tightens a request's mode past its org's (never widens it);
	// the response carries the mode decided.
	PlacementHeader = "X-Hanzo-Placement"
	// DataClassHeader names how sensitive a request's data is (placement.Classes).
	DataClassHeader = "X-Hanzo-Data-Class"
	// PlacementDigestHeader is the digest of the policy the call was decided under.
	PlacementDigestHeader = "X-Hanzo-Placement-Digest"
	// PlacementReceiptHeader is the receipt's id, which GET /v1/ai/placement/receipts
	// reads back.
	PlacementReceiptHeader = "X-Hanzo-Placement-Receipt"
)

// placing is what the first filter resolved: the org whose policy holds the call
// and what the request asked of it. The policy itself is re-read at each check, so
// a revocation reaches a call already in flight.
type placing struct {
	org      string
	asked    placement.Mode
	class    placement.Class
	workload placement.Workload
	// retrieval: the call embeds the org's documents or its query (a retrieval path,
	// or a chat that asks for retrieval), so the embedder and the index are its places too.
	retrieval bool
	// memory: a memory door, which embeds through the org's store embedder.
	memory  bool
	also    string // a second org the call is held to: the principal's own
	receipt string // the receipt Placed filed, once it has
}

type placingKey struct{}

func placingOf(ctx context.Context) (*placing, bool) {
	if ctx == nil {
		return nil, false
	}
	p, ok := ctx.Value(placingKey{}).(*placing)
	return p, ok && p != nil
}

// policies returns every org policy the call is held to, each tightened by what
// the request asked: the acting org, plus the principal's own when they differ.
// A target is admitted only when every policy in the set admits it.
func (p *placing) policies() ([]placement.Policy, error) {
	pol, err := object.PlacementOf(p.org)
	if err != nil {
		return nil, err
	}
	pol.Mode = placement.Stricter(pol.Mode, p.asked)
	out := []placement.Policy{pol}
	if p.also != "" && p.also != p.org {
		other, err := object.PlacementOf(p.also)
		if err != nil {
			return nil, err
		}
		other.Mode = placement.Stricter(other.Mode, p.asked)
		out = append(out, other)
	}
	return out, nil
}

// strictMode returns the narrowest mode across pols.
func strictMode(pols []placement.Policy) placement.Mode {
	m := placement.Cloud
	for _, pol := range pols {
		m = placement.Stricter(m, pol.Mode)
	}
	return m
}

// effectivePolicy returns the strictest policy in pols (for receipt metadata).
func effectivePolicy(pols []placement.Policy) placement.Policy {
	if len(pols) == 0 {
		return placement.Policy{Mode: placement.Cloud}
	}
	best := pols[0]
	for _, pol := range pols[1:] {
		if placement.Stricter(best.Mode, pol.Mode) != best.Mode {
			best = pol
		}
	}
	return best
}

// effectiveClass returns the most sensitive class produced by applying every
// policy's floor to stated.
func effectiveClass(pols []placement.Policy, stated placement.Class) placement.Class {
	out := stated
	for _, pol := range pols {
		c := pol.ClassFor(stated)
		if slices.Index(placement.Classes, c) > slices.Index(placement.Classes, out) {
			out = c
		}
	}
	return out
}

// placementOrgs resolves every org whose placement policy holds this request:
// the acting org (GetOrg), the authenticated principal's own org, and — for a
// vendor/provider API key — the owner of its provider row (matching billingOrg).
func (c *ApiController) placementOrgs() (org, also string, err error) {
	org = c.GetOrg()
	u := c.principalUser()
	if u != nil && u.Owner != "" && u.Owner != org {
		if org == "" {
			org = u.Owner
		} else {
			also = u.Owner
		}
	}
	token := bearerToken(c.Header("Authorization"), c.Fiber().Cookies(iamTokenCookieName))
	if token != "" && !isJwtToken(token) && !isRunKey(token) && !isPublishableKey(token) {
		owner, perr := object.ProviderOwnerByKey(token)
		if perr != nil {
			return "", "", perr
		}
		if owner != "" {
			if u == nil {
				// Provider-key bearer: GetOrg fell back to IAM_ORG with no
				// principal; the provider row's owner is this request's org.
				org = owner
			} else if owner != org && owner != also {
				if org == "" {
					org = owner
				} else {
					also = owner
				}
			}
		}
	}
	return org, also, nil
}

// ask is the call as a policy admits it: its workload, and its data class read
// against the policy's floor (a caller may label its data more sensitive than the
// floor, never less).
func (p *placing) ask(pol placement.Policy) placement.Ask {
	return placement.Ask{Workload: p.workload, Class: pol.ClassFor(p.class)}
}

// retrievalPaths embed an org's documents or its query: the index's write and read
// doors. (/v1/ai/rag/delete and /v1/ai/rag/context embed nothing.)
var retrievalPaths = map[string]bool{
	"/v1/search":                true,
	"/v1/index":                 true,
	"/v1/scrape":                true,
	"/v1/embed":                 true,
	"/v1/ai/rag/ingest":         true,
	"/v1/ai/rag/embed":          true,
	"/v1/ai/rag/query":          true,
	"/v1/ai/rag/query-multiple": true,
}

// chatAliases are ChatCompletions' other addresses (routers/router.go), which the
// usage policy does not name as chat paths but which generate all the same.
var chatAliases = map[string]bool{"/v1/chat": true, "/v1/completions": true}

// memoryPaths embed the text a memory is written or searched with, through the
// org's store embedder (object.embedMemoryText) — on a read as well as a write.
var memoryPaths = map[string]bool{
	"/v1/ai/memory/remember": true,
	"/v1/ai/memory/search":   true,
	"/v1/ai/memory/recall":   true, // with ?q=, a search
	"/v1/ai/memory/update":   true,
}

// PlacedPath reports whether path's calls are held to placement: every priced
// endpoint (Entitled), ChatCompletions' aliases, and every door that embeds.
// TestEveryInferenceRouteIsPlaced (routers) holds it to the route table.
func PlacedPath(path string) bool {
	p := strings.ToLower(strings.TrimRight(path, "/"))
	return Entitled(p) || chatAliases[p] || retrievalPaths[p] || memoryPaths[p]
}

// PlacedMethod reports whether a request of method at path is held: anything but
// a read, and a read that embeds (a memory search).
func PlacedMethod(method, path string) bool {
	return !isRead(method) || memoryPaths[strings.ToLower(strings.TrimRight(path, "/"))]
}

// workloadOf is the workload a path's calls are.
func workloadOf(path string) placement.Workload {
	p := strings.ToLower(strings.TrimRight(path, "/"))
	switch {
	case retrievalPaths[p], memoryPaths[p]:
		return placement.Embeddings
	case chatAliases[p]:
		return placement.Chat
	case ChatPath(p):
		return placement.Chat
	case DecisionPath(p):
		return placement.Decision
	case p == "/v1/embeddings":
		return placement.Embeddings
	case p == "/v1/rerank":
		return placement.Rerank
	case p == "/v1/images/generations", p == "/v1/3d/generations":
		return placement.Image
	case p == "/v1/videos/generations":
		return placement.Video
	}
	return placement.Audio
}

// placementRefusal writes a placement refusal in the OpenAI error shape.
func placementRefusal(c *zip.Ctx, status int, code, msg string) {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"message": msg, "type": "placement_error", "code": code}})
	c.SetHeader("Content-Type", "application/json")
	_ = c.Bytes(status, b)
}

// Placing is the first placement filter. It answers false when it wrote a refusal.
func Placing(c *zip.Ctx) bool {
	path := c.Path()
	if !PlacedPath(path) || !PlacedMethod(c.Method(), path) {
		return true
	}
	asked, ok := placement.ParseMode(c.Header(PlacementHeader))
	if !ok {
		placementRefusal(c, http.StatusBadRequest, "invalid_placement", PlacementHeader+" is one of cloud, hybrid, private, sovereign")
		return false
	}
	class, ok := placement.ParseClass(c.Header(DataClassHeader))
	if !ok {
		placementRefusal(c, http.StatusBadRequest, "invalid_placement", DataClassHeader+" is one of public, internal, confidential, restricted")
		return false
	}
	ctl := &ApiController{Ctx: c}
	org, also, err := ctl.placementOrgs()
	if err != nil {
		log.Error("placement: %v", err)
		placementRefusal(c, http.StatusServiceUnavailable, "placement_unavailable", "this organization's placement policy cannot be read right now; nothing is sent until it can")
		return false
	}
	p := &placing{org: org, also: also, asked: asked, class: class, workload: workloadOf(path)}
	lp := strings.ToLower(strings.TrimRight(path, "/"))
	p.retrieval = retrievalPaths[lp]
	p.memory = memoryPaths[lp]
	if _, err := p.policies(); err != nil {
		log.Error("placement: %v", err)
		placementRefusal(c, http.StatusServiceUnavailable, "placement_unavailable", "this organization's placement policy cannot be read right now; nothing is sent until it can")
		return false
	}
	c.Locals(placingKey{}, p)
	c.SetContext(context.WithValue(c.Context(), placingKey{}, p))
	return true
}

func isRead(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// targetView is one target as a receipt records it.
type targetView struct {
	Provider string `json:"provider"`
	Endpoint string `json:"endpoint,omitempty"`
	Hop      bool   `json:"hop,omitempty"`
	Reason   string `json:"reason"`
	Grant    string `json:"grant,omitempty"`
}

// errUncheckable is a route whose places cannot all be named.
var errUncheckable = errors.New("its route cannot be checked")

// targetsOf is every place a call of model could reach: the hop it passes through
// and every arm that could answer it, in the order they would be asked.
func targetsOf(ctx context.Context, org, model string) ([]placement.Target, error) {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return nil, errUncheckable
	}
	// A router id is no SKU: it may resolve to any tier its row names, so each is held.
	if row := depthRow(m); routerRow(row) {
		var out []placement.Target
		seen := map[string]bool{}
		for _, sku := range row {
			if seen[sku] || strings.EqualFold(sku, m) {
				continue
			}
			seen[sku] = true
			ts, err := targetsOf(ctx, org, sku)
			if err != nil {
				return nil, err
			}
			out = append(out, ts...)
		}
		if len(out) == 0 {
			return nil, errUncheckable
		}
		return out, nil
	}
	if decisionRoute(m) || m == "kai" || kaiVersion(m) {
		return decisionTargets(m), nil
	}
	if f, ok := familyServing(m); ok {
		return familyTargets(ctx, f, m)
	}
	route := resolveModelRouteForOrg(m, org)
	if route == nil {
		return nil, errUncheckable
	}
	asked := []candidate{{route.providerName, route.upstreamModel}}
	for _, fb := range route.fallbacks {
		asked = append(asked, candidate{fb.providerName, fb.upstreamModel})
	}
	asked = append(asked, openrouterTail(route, false)...)
	var out []placement.Target
	for _, a := range asked {
		if f := familyNamed(a.provider); f != nil {
			ts, err := familyTargets(ctx, f, a.upstream)
			if err != nil {
				return nil, err
			}
			out = append(out, ts...)
			continue
		}
		out = append(out, rowTarget(org, a.provider))
	}
	return out, nil
}

// rowTarget is a provider row as a target: its name and its address. A row with no
// address states none, which outside cloud is a refusal.
func rowTarget(org, name string) placement.Target {
	t := placement.Target{Provider: name}
	if row, err := object.GetModelProviderByNameForOrg(org, name); err == nil && row != nil {
		t.Endpoint = strings.TrimSpace(row.ProviderUrl)
	}
	return t
}

// decisionTargets is a decision's places: Kai answers its own models at its own
// address; anything else the decision service forwards (Jev to OpenRouter, a Zen
// decision to Hanzo's router) passes through it as a hop to an arm it does not name
// here, which outside cloud is not sent.
func decisionTargets(model string) []placement.Target {
	kai := kaiFor(model)
	at := ""
	if kai != nil {
		at = kai.ProviderUrl
	}
	if model == "kai" || kaiVersion(model) {
		return []placement.Target{{Provider: object.KaiName, Endpoint: at}}
	}
	arm := placement.Target{Provider: "zen"}
	if jevNamed(model) {
		arm = placement.Target{Provider: "openrouter", Endpoint: "https://openrouter.ai"}
	}
	return []placement.Target{{Provider: object.KaiName, Endpoint: at, Hop: true}, arm}
}

// retrievalTargets are the places a retrieval call's text reaches: owner's embedder
// (the platform's, "admin", for the document index; the org's own for memory), which
// embeds what is written and what is asked, and the index itself, Hanzo Search and
// Hanzo Vector, as hops.
func retrievalTargets(owner string) []placement.Target {
	emb := placement.Target{Provider: "embedder"}
	if row, _, err := object.GetEmbeddingProviderFromContext(owner, "", "en"); err == nil && row != nil {
		emb = placement.Target{Provider: row.Name, Endpoint: strings.TrimSpace(row.ProviderUrl)}
	}
	search, vector := object.IndexEndpoints()
	return []placement.Target{
		emb,
		{Provider: "search", Endpoint: search, Hop: true},
		{Provider: "vector", Endpoint: vector, Hop: true},
	}
}

// familyTargets is a family model's places: the family service it is sent to, then
// each arm of its route as the family's catalog states it. Enso's route is read
// from the engine's admin catalog, the one the price guard reads. The resale family
// is itself the arm (OpenRouter), after the maker it asks first. A family whose
// route cannot be read here (Zen) is not sent outside cloud.
func familyTargets(ctx context.Context, f *modelFamily, model string) ([]placement.Target, error) {
	base := f.baseURL()
	if strings.HasPrefix(base, "plugin://") {
		base = placement.InProcess
	}
	if f == openrouterFam {
		var out []placement.Target
		for _, n := range f.makers {
			if n.base() != "" && strings.HasPrefix(model, n.prefix) {
				out = append(out, placement.Target{Provider: n.name, Endpoint: n.base()})
			}
		}
		return append(out, placement.Target{Provider: f.name, Endpoint: base}), nil
	}
	if f != ensoFam {
		return nil, errUncheckable
	}
	rs, err := f.route(ctx)
	if err != nil {
		return nil, errUncheckable
	}
	id := model
	if zm, ok := f.lookup(model); ok {
		id = zm.ID
	}
	rungs := rs[strings.ToLower(id)]
	if len(rungs) == 0 {
		return nil, errUncheckable
	}
	out := []placement.Target{{Provider: f.name, Endpoint: base, Hop: true}}
	for _, r := range rungs {
		out = append(out, placement.Target{Provider: r.provider, Endpoint: r.base})
	}
	return out, nil
}

// admit holds every target to a single policy pol.
func admit(pol placement.Policy, ask placement.Ask, ts []placement.Target) ([]targetView, placement.Verdict) {
	return admitAll([]placement.Policy{pol}, &placing{workload: ask.Workload, class: ask.Class}, ts)
}

// admitAll holds every target to every policy in pols: a target is admitted only
// when every policy admits it.
func admitAll(pols []placement.Policy, p *placing, ts []placement.Target) ([]targetView, placement.Verdict) {
	views := make([]targetView, 0, len(ts))
	first := placement.Verdict{Allowed: true, Reason: "admitted"}
	for _, t := range ts {
		v := placement.Verdict{Allowed: true, Reason: "cloud"}
		for _, pol := range pols {
			cur := pol.Admit(p.ask(pol), t)
			if !cur.Allowed {
				v = cur
				break
			}
			// Preserve the more specific non-cloud reason (endpoint/grant/hop)
			// when one policy is cloud and the other is placed.
			if v.Reason == "cloud" && cur.Reason != "cloud" {
				v = cur
			}
		}
		tv := targetView{Provider: t.Provider, Hop: t.Hop, Reason: v.Reason, Grant: v.Grant}
		if t.Endpoint == placement.InProcess {
			tv.Endpoint = placement.InProcess
		} else if o, err := placement.Origin(t.Endpoint); err == nil {
			tv.Endpoint = o
		}
		views = append(views, tv)
		if !v.Allowed && first.Allowed {
			first = v
		}
	}
	return views, first
}

// Placed is the second placement filter: the call of the model named is admitted
// only if every place it could reach is. It answers false when it wrote a refusal.
// The body is read (named) only for a call outside cloud: a request nothing places
// is never decoded here, ahead of its credential.
func Placed(c *zip.Ctx, named func() string) bool {
	p, ok := placingOf(c.Context())
	if !ok {
		return true
	}
	pols, err := p.policies()
	if err != nil {
		log.Error("placement: %v", err)
		placementRefusal(c, http.StatusServiceUnavailable, "placement_unavailable", "this organization's placement policy cannot be read right now; nothing is sent until it can")
		return false
	}
	pol := effectivePolicy(pols)
	if pol.Mode == placement.Cloud {
		return true
	}
	model := named()
	if ChatPath(c.Path()) && retrieval.Asked(c.Header, c.Body()) {
		p.retrieval = true
	}
	effClass := effectiveClass(pols, p.class)
	var ts []placement.Target
	var terr error
	if !p.retrieval && !p.memory {
		ts, terr = targetsOf(c.Context(), p.org, model)
	}
	if p.retrieval {
		ts = append(ts, retrievalTargets("admin")...)
	}
	if p.memory {
		ts = retrievalTargets(p.org)
		terr = nil
	}
	views, v := admitAll(pols, p, ts)
	if terr != nil {
		v = placement.Verdict{Reason: "uncheckable"}
	}
	r := &object.PlacementReceipt{
		Owner: p.org, RequestId: RequestID(c.Header("X-Request-Id")), Mode: string(pol.Mode), Digest: pol.Digest(),
		Workload: string(p.workload), DataClass: string(effClass), Model: model, Decision: "allowed", Reason: v.Reason,
	}
	if !v.Allowed {
		r.Decision = "refused"
	}
	if model == "" {
		r.Model = string(p.workload)
	}
	b, _ := json.Marshal(views)
	r.Targets = string(b)
	if err := object.AddPlacementReceipt(r); err != nil {
		log.Error("placement: receipt for %s: %v", p.org, err)
		placementRefusal(c, http.StatusServiceUnavailable, "placement_unavailable", "this call's placement receipt cannot be filed; nothing is sent without one")
		return false
	}
	c.SetHeader(PlacementHeader, string(pol.Mode))
	c.SetHeader(PlacementDigestHeader, r.Digest)
	c.SetHeader(PlacementReceiptHeader, r.Id)
	if !v.Allowed {
		msg := fmt.Sprintf("%s is not served under this organization's %s placement: ", model, pol.Mode)
		switch {
		case terr != nil:
			msg += terr.Error()
		case v.Reason == "no-grant":
			msg += "a provider on its route has no grant for " + string(p.workload) + " on " + string(p.class) + " data"
		default:
			msg += "its route reaches an endpoint outside the organization's own"
		}
		placementRefusal(c, http.StatusForbidden, "placement_refused", msg)
		return false
	}
	p.receipt = r.Id
	return true
}

// errPlaced is a send the policy no longer admits.
type errPlaced struct{ msg string }

func (e errPlaced) Error() string { return e.msg }

// placedSend re-holds a send of model to the policy as it reads now: a grant revoked
// while the call was in flight refuses the next attempt. nil in cloud and for a
// request no placement filter saw.
func placedSend(ctx context.Context, model string, places func() []placement.Target) error {
	p, ok := placingOf(ctx)
	if !ok {
		return nil
	}
	pols, err := p.policies()
	if err != nil {
		return errPlaced{"this organization's placement policy cannot be read right now"}
	}
	mode := strictMode(pols)
	if mode == placement.Cloud {
		return nil
	}
	ts := places() // resolved only outside cloud: a cloud call pays for no route read
	if _, v := admitAll(pols, p, ts); !v.Allowed || len(ts) == 0 {
		log.Warn("placement: %s refused at send for %s (%s)", model, p.org, v.Reason)
		return errPlaced{model + " is no longer admitted by this organization's " + string(mode) + " placement"}
	}
	return nil
}

// placed is placedSend for a family dispatch of model.
func (f *modelFamily) placed(ctx context.Context, model string) error {
	if _, ok := placingOf(ctx); !ok {
		return nil
	}
	return placedSend(ctx, model, func() []placement.Target {
		ts, err := familyTargets(ctx, f, model)
		if err != nil {
			return nil
		}
		return ts
	})
}

// placedRow is placedSend for one attempt of a route-row cascade at candidate c.
func placedRow(ctx context.Context, org string, c candidate) error {
	if _, ok := placingOf(ctx); !ok {
		return nil
	}
	if f := familyNamed(c.provider); f != nil {
		// A family a cascade dials itself (the OpenRouter tail) is held at its own
		// places, as its dispatch would hold it.
		return placedSend(ctx, c.provider, func() []placement.Target {
			ts, err := familyTargets(ctx, f, c.upstream)
			if err != nil {
				return nil
			}
			return ts
		})
	}
	return placedSend(ctx, c.provider, func() []placement.Target { return []placement.Target{rowTarget(org, c.provider)} })
}

// standInsPlaced reports whether a model may be asked in another's place: in cloud only.
// Outside it, the receipt names the model that was admitted, and a stand-in would be
// a second model nobody checked.
func standInsPlaced(ctx context.Context) bool {
	p, ok := placingOf(ctx)
	if !ok {
		return true
	}
	pols, err := p.policies()
	return err == nil && strictMode(pols) == placement.Cloud
}

// hopPlaced reports whether the request's data may be shown to a service between
// this module and the model (the decision service the Enso router asks) under its
// placement. A request no filter saw, or one in cloud, may.
func hopPlaced(ctx context.Context, t placement.Target) bool {
	p, ok := placingOf(ctx)
	if !ok {
		return true
	}
	pols, err := p.policies()
	if err != nil {
		return false
	}
	t.Hop = true
	for _, pol := range pols {
		if !pol.Admit(placement.Ask{Workload: placement.Decision, Class: pol.ClassFor(p.class)}, t).Allowed {
			return false
		}
	}
	return true
}

// servedPlaced checks after the fact that the arm a family answered on is one the
// policy admits. The family walks its own route, which the policy admitted as read;
// an arm the route as read did not hold is a violation: it is said in the log and as
// its own receipt, and the route is read again on the next request.
func servedPlaced(ctx context.Context, f *modelFamily, model string, sv serving) {
	p, ok := placingOf(ctx)
	if !ok || sv.arm == "" || f != ensoFam {
		// Only Enso's route is read arm by arm; any other family was admitted at
		// its own address as a whole.
		return
	}
	pols, err := p.policies()
	if err != nil || strictMode(pols) == placement.Cloud {
		return
	}
	pol := effectivePolicy(pols)
	var base string
	held := false
	for _, r := range f.ladder.last()[strings.ToLower(model)] {
		if r.upstream == sv.arm && r.provider == sv.vendor {
			base, held = r.base, true
			break
		}
	}
	t := placement.Target{Provider: sv.vendor, Endpoint: base}
	views, v := admitAll(pols, p, []placement.Target{t})
	if held && v.Allowed {
		return
	}
	log.Error("placement: VIOLATION %s for %s answered on %s (%s), which its %s placement does not admit", model, p.org, sv.arm, sv.vendor, pol.Mode)
	f.ladder.stale()
	b, _ := json.Marshal(views)
	if err := object.AddPlacementReceipt(&object.PlacementReceipt{
		Owner: p.org, Mode: string(pol.Mode), Digest: pol.Digest(), Workload: string(p.workload), DataClass: string(effectiveClass(pols, p.class)),
		Model: model, Decision: "violation", Reason: "served-off-route", Targets: string(b), Served: sv.arm, Vendor: sv.vendor,
	}); err != nil {
		log.Error("placement: violation receipt for %s: %v", p.org, err)
	}
}

// receiptOf is the receipt a call was admitted under, "" outside placement.
func receiptOf(ctx context.Context) string {
	if p, ok := placingOf(ctx); ok {
		return p.receipt
	}
	return ""
}

// settlePlacement writes what an admitted call cost onto its receipt.
func settlePlacement(record *usageRecord) {
	if record == nil || record.receipt == "" {
		return
	}
	m := usageMargin(record)
	if err := object.SettlePlacement(record.receipt, m.CostNano, m.BilledNano, record.Served, record.Vendor); err != nil {
		log.Warn("placement: settle receipt %s: %v", record.receipt, err)
	}
}

// ── The policy surface: GET/PUT /v1/ai/placement, GET /v1/ai/placement/receipts ──

// placementView is an org's placement as the surface answers it.
type placementView struct {
	Org    string           `json:"org"`
	Policy placement.Policy `json:"policy"`
	Digest string           `json:"digest"`
}

// GetPlacement answers the org's placement policy: its mode, its own endpoints and
// its grants. Every member may read it.
// @Title GetPlacement
// @Tag Placement API
// @Description read the organization's placement policy (cloud, hybrid, private or sovereign)
// @Success 200 {object} controllers.placementView The Response object
// @router /ai/placement [get]
func (c *ApiController) GetPlacement() {
	org, ok := c.requireConnectionOrg()
	if !ok {
		return
	}
	pol, err := object.PlacementOf(org)
	if err != nil {
		c.ResponseErrorWithStatus(http.StatusServiceUnavailable, err.Error())
		return
	}
	c.ResponseOk(placementView{Org: org, Policy: pol, Digest: pol.Digest()})
}

// SetPlacement replaces the org's placement policy. An org admin's alone: it decides
// where every call made in the org may send its data. Removing a grant revokes it:
// the next send of a call already in flight is refused.
// @Title SetPlacement
// @Tag Placement API
// @Description set the organization's placement policy; an org admin's
// @Param body body placement.Policy true "{mode, endpoints, grants}"
// @Success 200 {object} controllers.placementView The Response object
// @router /ai/placement [put]
func (c *ApiController) SetPlacement() {
	org, ok := c.requireConnectionAdmin()
	if !ok {
		return
	}
	in, err := placement.Parse(c.Body())
	if err != nil {
		c.ResponseErrorWithStatus(http.StatusBadRequest, err.Error())
		return
	}
	by := ""
	if u := c.principalUser(); u != nil {
		by = u.Owner + "/" + u.Name
	}
	out, err := object.SetPlacement(org, by, in)
	if err != nil {
		c.ResponseErrorWithStatus(http.StatusInternalServerError, err.Error())
		return
	}
	log.Info("placement: %s set %s to %s (%s)", by, org, out.Mode, out.Digest())
	c.ResponseOk(placementView{Org: org, Policy: out, Digest: out.Digest()})
}

// GetPlacementReceipts answers the org's placement receipts, newest first: each
// decision's mode, policy digest, workload, data class, model, targets and verdict,
// and what the call cost once it settled. ?request= narrows to one receipt id or
// request id; ?limit= takes at most 1000. An org admin's.
// @Title GetPlacementReceipts
// @Tag Placement API
// @Description read the organization's placement receipts; an org admin's
// @Success 200 {array} object.PlacementReceipt The Response object
// @router /ai/placement/receipts [get]
func (c *ApiController) GetPlacementReceipts() {
	org, ok := c.requireConnectionAdmin()
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	rs, err := object.PlacementReceipts(org, strings.TrimSpace(c.Query("request")), limit)
	if err != nil {
		c.ResponseErrorWithStatus(http.StatusInternalServerError, err.Error())
		return
	}
	c.ResponseOk(rs)
}

// refusedOffPlacement answers the legacy answer doors (GetMessageAnswer, GetAnswer),
// which name a provider row of the chat rather than a model a route resolves:
// outside cloud they are not served, and the caller is pointed at the door that is.
// It answers true when it wrote the refusal.
func (c *ApiController) refusedOffPlacement() bool {
	asked, known := placement.ParseMode(c.Header(PlacementHeader))
	org, also, err := c.placementOrgs()
	if err == nil && known {
		p := &placing{org: org, also: also, asked: asked}
		var pols []placement.Policy
		pols, err = p.policies()
		if err == nil && strictMode(pols) == placement.Cloud {
			return false
		}
	}
	msg := "this answer path is not served under this organization's placement; call /v1/chat/completions"
	if err != nil {
		msg = "this organization's placement policy cannot be read right now; nothing is sent until it can"
	}
	c.ResponseErrorWithStatus(http.StatusForbidden, msg)
	return true
}

// zapPlacedRefusal is what a ZAP door answers a placed call it cannot hold.
const zapPlacedRefusal = "this organization's placement is held on HTTP; this ZAP door does not serve its calls"

// zapPlaced reports whether a ZAP request may be one placement holds: it asks for a
// mode past cloud, or any org it could act in — the one it selects, the caller's own,
// any its signed set opens, or the owner of a vendor/provider key — is outside cloud,
// or one of their policies cannot be read. Generous on purpose: an answer of true
// only sends the call by the router, which decides it exactly.
func zapPlaced(ctx context.Context, auth string) bool {
	if m, ok := placement.ParseMode(gatewayHeader(ctx, PlacementHeader)); !ok || m != placement.Cloud {
		return true
	}
	orgs := []string{gatewayHeader(ctx, "X-Org-Id")}
	if u := zapPrincipal(ctx, auth); u != nil {
		orgs = append(orgs, u.Owner)
	}
	if token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")); token != "" {
		if isJwtToken(token) {
			if claims, err := object.ParseAndValidateJWT(token); err == nil {
				for _, o := range claims.Orgs {
					orgs = append(orgs, o.Org)
				}
			}
		} else if !isRunKey(token) && !isPublishableKey(token) {
			owner, err := object.ProviderOwnerByKey(token)
			if err != nil {
				return true
			}
			if owner != "" {
				orgs = append(orgs, owner)
			}
		}
	}
	for _, org := range orgs {
		if org == "" {
			continue
		}
		if pol, err := object.PlacementOf(org); err != nil || pol.Mode != placement.Cloud {
			return true
		}
	}
	return false
}

// orgCloud reports whether org's placement is cloud: what a platform side path that
// sees a call's content (the training judge, the learned router engine) asks before
// it does. A policy that cannot be read is not cloud.
func orgCloud(org string) bool {
	pol, err := object.PlacementOf(org)
	return err == nil && pol.Mode == placement.Cloud
}

// sideCloud is orgCloud for a request: its org and anything the request asked.
func sideCloud(ctx context.Context, org string) bool {
	if p, ok := placingOf(ctx); ok {
		if pols, err := p.policies(); err != nil || strictMode(pols) != placement.Cloud {
			return false
		}
	}
	return orgCloud(org)
}
