// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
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

package routers

import (
	stdcontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/ai/conf"
	"hanzo.ai/ai/controllers"
	"hanzo.ai/ai/log"
	"hanzo.ai/ai/object"
	"zap-proto.io/zip"
)

// ── Balance gate configuration ──────────────────────────────────────────────
//
// There is NO exemption of any kind: no exempt keys, no exempt users, no
// fail-open override. Every priced request is gated on a positive prepaid
// balance, and a balance that cannot be read denies the request (fail-closed).
// AI is prepaid — nothing runs on credit it has not been funded for.

const (
	// balanceCacheTTL controls how long a cached balance result is considered
	// fresh. Stale entries are served immediately while an async refresh runs
	// in the background, so requests are never blocked on Commerce latency.
	balanceCacheTTL = 30 * time.Second

	// balanceCacheCleanupInterval is how often stale cache entries are evicted.
	balanceCacheCleanupInterval = 5 * time.Minute

	// balanceHTTPTimeout is the per-request timeout for Commerce balance lookups.
	balanceHTTPTimeout = 5 * time.Second

	// userKeyCacheTTL controls how long a resolved apiKey->userKey mapping is
	// cached. IAM key lookups are expensive (HTTP call); JWTs are cheap to
	// parse but we cache them too for consistency.
	userKeyCacheTTL = 5 * time.Minute

	// keyRetryAfter is how many seconds a key that could not be checked asks its
	// caller to wait.
	keyRetryAfter = "5"

	// keyUnansweredLocal holds, on a request, the lookup IAM did not answer.
	keyUnansweredLocal = "keyUnanswered"
)

// ── Balance cache ───────────────────────────────────────────────────────────

// BalanceGate enforces a positive spendable balance before paid requests. The
// balance itself lives in the shared object.BalanceLedger — the ONE source of
// truth also used by the controller debit path to reserve (before a request) and
// settle (after). Reading the ledger here makes the gate reservation-aware and
// reflects local settles immediately, so the cache window can never serve a
// stale-positive balance after the funds are spent. The gate adds only its own
// freshness scheduling (async refresh from Commerce) and identity resolution.
type BalanceGate struct {
	// ledger is the shared balance+reservation store (defaults to
	// object.GlobalBalanceLedger; injectable for tests).
	ledger *object.BalanceLedger

	// userKeyCache maps Bearer token -> org slug (billing key) to avoid
	// re-parsing JWTs or re-calling IAM on every request for the same token.
	userKeyMu    sync.RWMutex
	userKeyCache map[string]*userKeyCacheEntry

	// inflight tracks what is being refreshed in the background — a subject's
	// balance, or a token's identity (recheckUserKey) — so concurrent stale reads
	// start one fetch.
	inflightMu sync.Mutex
	inflight   map[string]struct{}

	endpoint string       // Commerce base URL (e.g. "http://commerce:8001")
	token    string       // Bearer token for Commerce API
	client   *http.Client // shared HTTP client
}

// userKeyCacheEntry maps an API token to the resolved billing identity: the
// per-user subject (?user=), the org namespace (X-Org-Id), and the exact
// "owner/name" userKey used for per-user exemption matching.
type userKeyCacheEntry struct {
	subject   string
	namespace string
	userKey   string
	fetchedAt time.Time
}

// balanceGate is the package-level singleton, initialized by InitBalanceGate.
var balanceGate *BalanceGate

// InitBalanceGate reads Commerce connection parameters from app config and
// creates the balance gate. Must be called once during startup. If Commerce
// is not configured, the gate is not created and BalanceGateFilter is a no-op.
// IAM connection parameters are NOT read here: key resolution goes through the
// one resolver (controllers.GetUserByAccessKey), which owns that config.
func InitBalanceGate() {
	endpoint := conf.GetConfigString("commerceEndpoint")
	if endpoint == "" {
		log.Info("balance_gate: commerceEndpoint not configured, balance enforcement disabled")
		return
	}
	endpoint = strings.TrimRight(endpoint, "/")
	token := conf.GetConfigString("commerceToken")

	bg := &BalanceGate{
		ledger:       object.GlobalBalanceLedger,
		userKeyCache: make(map[string]*userKeyCacheEntry),
		inflight:     make(map[string]struct{}),
		endpoint:     endpoint,
		token:        token,
		client:       &http.Client{Timeout: balanceHTTPTimeout},
	}

	go bg.cleanupLoop()

	balanceGate = bg
	log.Info("balance_gate: initialized (endpoint=%s, ttl=%v)", endpoint, balanceCacheTTL)
}

// ── Filter function ─────────────────────────────────────────────────────────

// BalanceGateFilter is a BeforeRouter filter that checks whether the
// requesting user has a positive Commerce balance before allowing paid API
// requests to proceed. It runs after AutoSigninFilter (which sets session
// users for legacy auth paths) and handles its own user resolution for
// JWT and IAM API key auth paths.
//
// Posture: fail-CLOSED on balance, never on money. When billing is unconfigured
// (no gate) or the billing subject cannot be identified, the request passes to the
// downstream auth/controller layer, which re-checks (identity is that layer's job).
// When the subject IS identified, a positive spendable balance is REQUIRED: a
// known-insufficient balance is denied 402 (add credits), and a balance that cannot
// be verified is denied 503 (retry) — both deny. AI is prepaid; a billing-backend
// outage becomes a retryable 503, never free inference.
func BalanceGateFilter(c *zip.Ctx) error {
	if balanceGate == nil {
		return c.Continue()
	}

	path := c.Path()

	if isBalanceExempt(path, c.Method()) {
		return c.Continue()
	}

	// Reads never spend — so a read is NEVER balance-gated; only mutating / metered
	// methods are. Every priced action (chat/completions, completions, messages,
	// embeddings, images/audio/video generations, crawl/scrape/ingest) is a POST, and
	// each keeps its OWN in-controller balance backstop (openai_api.resolveProviderForUser,
	// crawl/scraper/docs_ingest getUserBalance); a GET/HEAD/OPTIONS only lists or fetches
	// a resource. Gating reads on a positive balance 402s a $0-balance org merely trying
	// to VIEW its own account — its models, chats, usage, router stats, keys, buckets,
	// deployments — which is the "can't see my own resources when broke" outage a new
	// signup / expired trial hits on every product overview. Exempting reads can NEVER
	// free a metered call, because no metered call is a read.
	if isReadMethod(c.Method()) {
		return c.Continue()
	}

	// Only enforce on API and v1 routes. Folded: the router matches case-blind, so
	// a lowercase-literal test reads /V1/ as "not an API route".
	if !strings.HasPrefix(strings.ToLower(path), "/v1/") {
		return c.Continue()
	}

	// A secret key the host could not check is not asked about again, by this gate
	// or by the controller behind it.
	given := extractAPIKey(c)
	refused := strings.HasPrefix(given, "sk-") && object.Unchecked(c) && !controllers.HeldLocally(given)
	subject, namespace, userKey, err := resolveBillingKey(c)
	if refused {
		return keyUnchecked(c)
	}
	if err != nil {
		// IAM did not answer and nothing is held for this key, so who pays is not
		// known: a paid request is not served on that. A free model has no one to
		// ask for, and a key this process knows without IAM is the controller's.
		if model := requestedModel(c); (model != "" && controllers.ModelCostsNothing(model, "")) || controllers.HeldLocally(extractAPIKey(c)) {
			return c.Continue()
		}
		return keyUnchecked(c)
	}
	if subject == "" {
		// Cannot identify the billing subject — let downstream auth filters handle rejection.
		return c.Continue()
	}

	// An inline upload spends nothing: /v1/ai/rag/ingest with source "upload" (or
	// unset, its default) indexes bytes the caller already has into the caller's
	// own store — no scrape, no crawl, no model. The controller's own gate prices
	// exactly the sources that DO spend (github/crawl/s3) and deliberately admits
	// upload; refusing it here made this gate and that one give different answers
	// to the same question. Same body requestedModel reads.
	if path == "/v1/ai/rag/ingest" {
		var req struct {
			Source string `json:"source"`
		}
		if err := json.Unmarshal(c.Body(), &req); err == nil {
			if req.Source == "" || req.Source == "upload" {
				return c.Continue()
			}
		}
	}

	// A model priced at zero has nothing for a WALLET gate to refuse.
	//
	// This gate runs before any controller, so the in-controller balance gate's
	// identical rule never gets the chance to speak: a $0 route was refused here
	// first, and a guest with no wallet at all — the caller a free tier exists for —
	// could not reach the very routes published for them. Two gates asking one
	// question have to give one answer.
	//
	// Fails closed the same way its twin does: only a model whose price is FOUND and
	// is zero skips. A body we cannot read, a model we cannot name, or a price we had
	// to synthesize all leave the gate in force.
	//
	// A decision body is decoded here, once its sender is known, and left plain —
	// unless the ledger already holds the wallet empty and no decision model is free
	// to it, when the refusal the decode would end in is given without it.
	//
	// Where the host decides who pays (object.Limits), an empty wallet is no answer on
	// its own — the plan may pay — so the body is decoded and the policy asked.
	if controllers.DecisionPath(path) {
		if avail, empty := balanceGate.empty(subject, namespace); empty && object.Limits() == nil && !decisionFree(namespace) {
			return denied(c, object.InsufficientBalance(c.Host(), namespace, ""), subject, namespace, avail, path)
		}
		if _, err := controllers.DecisionBody(c); err != nil {
			return err
		}
	}
	model := requestedModel(c)
	// The no-cost pool and its models are fallback rungs inside a tier, never a model a
	// caller asks for.
	if controllers.Unsold(model) {
		return refuse(c, http.StatusNotFound, "model_not_found",
			[]byte(`{"error":{"message":"The model `+strconv.Quote(model)+` does not exist; ask for enso-auto.","type":"invalid_request_error","code":"model_not_found"}}`),
			subject, namespace, time.Time{})
	}
	// A decision is gated as it is priced: a Kai version is Kai (controllers.DecisionAs).
	if controllers.DecisionPath(path) {
		model = controllers.DecisionAs(model)
	}
	// A push to or the close of a live transcript names no model: it is billed as the
	// model its open named, for the caller who opened it, and was counted there.
	session := false
	if model == "" {
		if m, ok := sessionModel(c.Method(), path, c.Header("Authorization")); ok {
			model, session = m, true
		} else if strings.EqualFold(strings.TrimRight(path, "/"), "/v1/voice/session") {
			model = "zen-voice-mini"
		}
	}
	// THE ENSO ROUTER. A router id (router.depth: enso, enso-auto, hanzo/enso) is no
	// SKU, and no request is served as one: each is resolved here, before anything
	// prices it, to the one tier the effort it states names, or, with none or auto, the
	// one the router chooses (controllers.RouteDepth), then gated, held, seated and
	// billed as that tier, exactly as a request naming the tier is.
	//
	// AN ENSO TIER IS SERVED TO EVERY CALLER, and who pays decides which of its rungs
	// (controllers.Kinds): a paid plan's included usage or prepaid cash serves it on
	// our credits first, then prepaid rungs while the wallet holds cash, then the
	// no-cost rungs; a request nothing pays the tier for is served on its no-cost rungs
	// and our credits at no charge (rest), held to the plan's request windows and the
	// free allowance, and the answer says so: the `routing` object and, for a refusal
	// for want of payment, limited mode's headers (fallBack).
	//
	// Nothing pays the tier when a program in this process made the call (its own
	// meter charges the customer for the id it named); with no usage policy, when the
	// wallet cannot cover it; with one, when the paid lane's switch is off, the policy
	// refuses the tier or names nothing, names a payer the paid lane does not seat (the
	// free plan, a free cap, granted credit), names prepaid cash the wallet cannot
	// cover, or the paid lane has no room for it. What admitting the tier took is given
	// back first.
	asked := model
	tier, routing, routed := routeDepth(c.Context(), model, c.Body(), namespace, userKey, controllers.RequestID(c.Header("X-Request-Id")))
	_, stated := object.CallerOf(c.Context())
	// onTier: the request names an Enso tier, which the policy has yet to pay for.
	onTier := false
	// freed: nothing pays for the tier, so it is served on its no-cost rungs. A request
	// asked again from the top (rest, handover) keeps what it was marked.
	_, _, freed := controllers.Order(c.Context())
	// paidPlanned: the host named a paid plan behind the grant that went on to the
	// wallet. Such a payer is never handed to the free model when the wallet refuses.
	paidPlanned := false
	name := func(m string) bool {
		body, ok := controllers.WithModel(c.Body(), m)
		if ok {
			c.Fiber().Request().SetBody(body)
			c.Fiber().Request().Header.Del("Content-Encoding")
			c.SetHeader(controllers.RoutedModelHeader, m)
			model = m
		}
		return ok
	}
	// rest serves the tier on its no-cost rungs at no charge. why is what kept it off
	// its paid rungs; code, when a refusal for want of payment did, is said as limited
	// mode, with the plan that lifts it (upgrade).
	rest := func(why, code, upgrade string) {
		if code != "" {
			why = "nothing pays for it (" + code + ")"
			fallBack(c, model, code, namespace, upgrade)
		}
		c.Fiber().Response().Header.Del(controllers.LaneReasonHeader)
		controllers.Free(c, asked)
		freed, onTier = true, false
		if routed {
			controllers.SetRouting(c, routing(why))
		}
	}
	// paying marks a tier something pays for: our credits, then prepaid rungs while
	// the wallet holds cash (cash), then the no-cost rungs; fast mode puts prepaid
	// first where cash pays its multiple, the multiple of the tier the request
	// resolved to (model), not of the router id it asked for.
	paying := func(cash bool) {
		fast := cash && controllers.WantsFast(c) && controllers.FastMultiple(model) > 1
		switch {
		case fast:
			controllers.Kinds(c, controllers.KindsFast(), true, asked)
		case cash:
			controllers.Kinds(c, controllers.KindsPaying(), false, asked)
		default:
			controllers.Kinds(c, controllers.KindsPlan(), false, asked)
		}
	}
	if routed && tier != "" {
		name(tier)
		controllers.SetRouting(c, routing(""))
	}
	if !freed && isEnso(model) {
		switch {
		case stated:
			// A program in this process meters its own call and charges the customer the
			// tier's price: it is served as paying.
			paying(true)
		case object.Limits() == nil:
			ok, deny, _ := balanceGate.checkBalance(c.Host(), subject, namespace, userKey)
			if !ok {
				rest("", deny.Code, "")
			} else {
				paying(true)
			}
		case controllers.FreeOnly():
			rest("the paid lane is closed", "", "")
		default:
			onTier = true
		}
	}
	// WHO PAYS IS THE HOST'S CALL. Its usage policy puts every model in a class and
	// spends, in order: the plan's included usage for that class, then prepaid cash,
	// then granted credit where the model takes it, then a model's daily cap on a plan
	// that cannot pay; past all of them the request is refused. A covered request — the
	// plan or a free cap pays — meets no wallet below; one the wallet pays goes on to it
	// carrying what may pay; a refused one is answered here.
	//
	// A PAID PLAN THAT USED ITS USAGE WAITS OR BUYS CREDITS. It is never answered by
	// another model, on any surface: it is told when its window reopens and where to buy
	// usage credits (limitReached: 429, Retry-After). Credits it bought pay the model it
	// asked for, with nothing in between.
	//
	// THE FREE PLAN KEEPS A CONVERSATION GOING in a signed-in app: a chat no paid plan
	// or cash pays for is answered by the free model instead, saying so in
	// X-Hanzo-Fallback (fallback); the free model is still held to the plan's request
	// windows, so the free lane is not a way around them. A program is refused (402).
	//
	// THE LANE IS DECIDED HERE, ONCE (controllers.Seat), from the grant: a payer owed
	// the paid lane holds the call's estimate on it, or is told it had no room. A plan
	// with no room for the call cannot pay for it, so the host is asked what pays past
	// the plan (LimitAsk.Past): the payer's own cash, where it may, pays the call it asked
	// for (pastPlan); else the plan waits or buys credits (planFull). A call on the org's
	// own key spends nothing of the platform's and is served on it (controllers.OwnKey).
	// What admitting it took is given back first. The seat is given back once the handler
	// is done, unless a stream's writer settles it (controllers.Unseat).
	//
	// A policy that cannot be read decides nothing: the wallet and the free allowance
	// below gate the request exactly as they would with no plans at all.
	// A CALL A PROGRAM IN THIS PROCESS MADE FOR A CUSTOMER (object.Caller) is metered
	// by that program, which charges the customer for it: it debits no wallet here —
	// the deployment's whose token carried it least of all — and is seated on the lane
	// as the customer's.
	if who, ok := object.CallerOf(c.Context()); ok && model != "" {
		return callerPays(c, who, subject, model)
	}
	if limits := object.Limits(); limits != nil && model != "" && controllers.Entitled(path) {
		for try := 0; try < 4; try++ {
			priced := !freed && !costsNothing(model, namespace)
			ask := object.LimitAsk{
				Subject: subject, Namespace: namespace, Actor: userKey, Model: model,
				Family: controllers.FamilyOf(model), Class: controllers.ClassOf(model), Priced: priced, Lane: controllers.LaneOf(model),
				Apps: controllers.Apps(c), Spend: controllers.ChatPath(path), Session: session,
			}
			grant, hit, err := limits(c.Context(), ask)
			if err != nil {
				log.Warning("limits: unreadable, refusing subject=%s namespace=%s path=%s: %v", subject, namespace, path, err)
				return denied(c, object.UsageUnavailable(), subject, namespace, 0, path)
			}
			// Fast mode only the payer's own money pays for is refused, never served
			// slower for nothing (the host's prepaid_required); any other refusal for
			// want of payment serves the tier on its no-cost rungs.
			if hit != nil && onTier && hit.Code != object.CodePrepaid {
				rest("", hit.Code, hit.Upgrade)
				continue
			}
			if hit != nil {
				log.Info("limits: %s %s subject=%s namespace=%s actor=%s path=%s model=%s", hit.Code, hit.Name, subject, namespace, userKey, path, model)
				// The free plan hands a conversation in an app to Enso's router at no
				// charge, asked again, so the tier that answers is still the policy's to
				// admit.
				if priced && fallback(c, path, hit.Code, namespace, controllers.ClassOf(model)) && handover(c, hit.Code, namespace, hit.Upgrade, &model) {
					asked, freed, onTier = controllers.FreeModel, true, false
					continue
				}
				return limitReached(c, hit, subject, namespace)
			}
			if grant == nil {
				if onTier {
					rest("", object.CodePaidPlan, "")
					continue
				}
				break
			}
			// An Enso tier is paid for only by a paid plan's included usage, or by prepaid
			// cash its wallet covers, and only on a seat of the paid lane; the wallet is
			// read before the seat holds anything.
			if onTier {
				if code := owes(c, grant, subject, namespace, userKey); code != "" {
					giveBack(grant)
					rest("", code, "")
					continue
				}
			}
			seat := controllers.Seat(c, grant, namespace, subject, model)
			if onTier && seat != controllers.SeatPaid {
				giveBack(grant)
				rest("", controllers.ReasonFull, "")
				continue
			}
			// A PAID PLAN'S CALL IS SERVED AS ASKED OR NOT AT ALL. One the paid lane has
			// no room for on the plan, or a chat its grant would leave on the free lane —
			// granted credit or a free cap past the plan, which the lane never seats, so a
			// free route would stand in for the model — is asked past the plan: the
			// payer's own cash serves it, else the plan waits or buys credits.
			off := seat == controllers.SeatFree && paidPlan(grant) && priced && controllers.ChatPath(path) && !controllers.FreeOnly()
			if (seat == controllers.SeatFull || off) && !controllers.OwnKey(namespace, model) {
				cash, past := pastPlan(c, limits, ask)
				giveBack(grant)
				if cash == nil {
					return planFull(c, grant, past, subject, namespace, seat == controllers.SeatFull)
				}
				grant = cash
				seat = controllers.Seat(c, grant, namespace, subject, model)
			}
			paidPlanned = paidPlan(grant)
			// Who pays orders the tier's rungs: cash beside a plan pays its prepaid rungs.
			if onTier {
				paying(grant.Pays == object.PaysPrepaid || balanceGate.funds(c, subject, namespace, userKey))
			}
			defer controllers.Unseat(c)
			usage(c, grant)
			controllers.Cover(c, grant)
			// A request that was not served keeps nothing it was counted against.
			defer release(c, grant.Release)
			if !grant.Covered() {
				break // the wallet pays: on to it, carrying what may pay
			}
			err = c.Continue()
			// A whole answer is over once its handler is: the grant ends, at nothing
			// more than its usage record already settled. A streamed answer is
			// settled by its own writer when the stream ends.
			if !c.Fiber().Response().IsBodyStream() {
				grant.Settle(0)
			}
			return err
		}
	}

	if model != "" && (freed || costsNothing(model, namespace)) {
		// Free is not unbounded. The wallet has nothing to refuse at zero, so the
		// plan's ALLOWANCE is what bounds this lane: a count of calls per person per
		// day, held by the host. It is the one gate a free caller meets, and the
		// moment to offer them a plan.
		//
		// THE HOST COUNTS THE CALL AS IT ADMITS IT. Asking is taking: the hook spends
		// one of the person's calls before any model is reached, and Spent says THIS
		// call was the one past the ceiling, so calls in flight cannot all slip past
		// the last unit because none of them waited to be counted. A call that was not
		// served — an answer of 400 or above — gives its unit back (Standing.Release).
		//
		// THE PERSON IS NAMED BY THE REQUEST (person). The host keys the count by the
		// caller's IAM home org and user, read with zip.CallerOf, and a raw handler's
		// own context carries no caller — handed c.Context(), the host could name
		// nobody and would count every member of an org as one. subject and namespace
		// still say which wallet sets the ceiling.
		//
		// Where the caller stands rides on the answer, admitted or refused, as
		// X-RateLimit-*: a client shows what is left without asking twice.
		//
		// An allowance that cannot be read refuses: a gate that cannot decide does
		// not admit (503, retryable). A priced route never reaches this branch.
		//
		// RETRIEVAL IS NOT A CALL THE ALLOWANCE COUNTS. An embedding or a rerank is
		// what the platform runs many of to answer one question — a file's chunks, a
		// search's documents — so counting each would spend a person's day on one
		// upload. Only a call that asks a model to answer is counted.
		if spent := object.Spent(); spent != nil && !retrieval(path) {
			out, err := spent(person(c), subject, namespace)
			if err != nil {
				log.Warning("allowance: unreadable, refusing subject=%s namespace=%s path=%s: %v", subject, namespace, path, err)
				return denied(c, object.UsageUnavailable(), subject, namespace, 0, path)
			}
			{
				standing(c, out)
				if out.Spent {
					log.Info("allowance: free calls spent subject=%s namespace=%s window=%s path=%s",
						subject, namespace, out.Window, path)
					return freeRefused(c, object.AllowanceSpent(c.Host(), namespace, out), subject, namespace)
				}
				defer release(c, out.Release)
			}
		}
		return c.Continue()
	}

	sufficient, deny, balance := balanceGate.checkBalance(c.Host(), subject, namespace, userKey)
	if sufficient {
		if isEnso(model) {
			paying(true)
		}
		return c.Continue()
	}
	// An Enso tier the wallet cannot cover is served on its no-cost rungs, asked again
	// from the top as a request nothing pays for is.
	if isEnso(model) && deny.Code == object.CodeInsufficientBalance {
		rest("", deny.Code, "")
		return BalanceGateFilter(c)
	}
	// A conversation the wallet cannot pay for goes on in limited mode, like one the
	// plan cannot: Enso's router answers at no charge and says why. Asked again from
	// the top, so it is held to the plan's windows and the free allowance.
	if deny.Code == object.CodeInsufficientBalance && model != "" && !paidPlanned &&
		fallback(c, path, deny.Code, namespace, controllers.ClassOf(model)) && handover(c, deny.Code, namespace, "", &model) {
		return BalanceGateFilter(c)
	}
	return denied(c, deny.For(model, controllers.ClassOf(model)), subject, namespace, balance, path)
}

// pastPlan asks the host what pays for a call its plan has no room for (LimitAsk.Past)
// and answers that grant when it is the payer's own money — cash or the org's credit
// line, which the paid lane always seats. Anything else — granted credit, a free cap —
// is given back. The host's refusal past the plan, when it gave one, is answered too:
// it says when the plan's usage reopens.
func pastPlan(c *zip.Ctx, limits object.LimitFunc, ask object.LimitAsk) (*object.LimitGrant, *object.LimitHit) {
	ask.Past = true
	g, hit, err := limits(c.Context(), ask)
	switch {
	case err != nil:
		log.Warning("limits: unreadable past the plan subject=%s namespace=%s model=%s: %v", ask.Subject, ask.Namespace, ask.Model, err)
		return nil, nil
	case g == nil:
		return nil, hit
	case g.Pays != object.PaysPrepaid:
		giveBack(g)
		return nil, nil
	}
	return g, nil
}

// busyRetry is how long a payer whose plan is paying for as many of its calls as it
// does at once is told to wait: a seat is given back the moment its answer is counted.
const busyRetry = 10 * time.Second

// planFull answers a paid plan's call that nothing past the plan pays for, never with
// another model: the plan's calls in flight hold its room, so it waits seconds
// (paid_lane_full); the call can cost more than the plan has left (full), so it is
// sent smaller or waits for the plan's usage to reopen; or the plan's usage is used.
// The last two are the host's refusal past the plan (plan_allowance_used, naming
// when it reopens). Each may buy usage credits and go on now.
func planFull(c *zip.Ctx, g *object.LimitGrant, past *object.LimitHit, subject, org string, full bool) error {
	if controllers.Busy(c) {
		return limitReached(c, &object.LimitHit{Code: controllers.ReasonFull, Class: g.Class, ResetsAt: time.Now().Add(busyRetry),
			Message: "Your plan is paying for as many of your calls as it does at once. Wait for one of them to be answered, or buy usage credits to go on now."}, subject, org)
	}
	// The plan's usage is the reason, not the lane's room.
	c.Fiber().Response().Header.Del(controllers.LaneHeader)
	c.Fiber().Response().Header.Del(controllers.LaneReasonHeader)
	hit := object.LimitHit{Code: object.CodePlanAllowance, Class: g.Class}
	if past != nil {
		hit = *past
	}
	if full {
		hit.Message = "This call can cost more than your plan has left. Send a shorter prompt or a lower max_tokens."
	}
	return limitReached(c, &hit, subject, org)
}

// callerPays serves a call a program in this process made for who, covered by that
// program's own meter: the wallet is never asked, the paid lane seats it as who's,
// and its usage is recorded to who's org with nothing to debit (PaidBy "caller").
// What the call cost is told to who's Bill, so the program charges the price every
// caller pays.
func callerPays(c *zip.Ctx, who object.Caller, subject, model string) error {
	g := &object.LimitGrant{
		Plan: object.PaysCaller, Pays: object.PaysCaller, Class: controllers.ClassOf(model),
		Settle: func(int64) {}, Bill: who.Bill,
	}
	// Free users get free models, whoever asks for them: a priced model seats a
	// program's call only for a customer with a paid plan. Unseated, a Hanzo family
	// answers from its free models and any other priced model is refused the paid
	// lane, as for a free caller of its own.
	if paidCustomer(who, model) {
		controllers.Seat(c, g, who.Org, subject, model)
	}
	defer controllers.Unseat(c)
	usage(c, g)
	controllers.Cover(c, g)
	return c.Continue()
}

// paidCustomer is controllers.PaidCustomer, indirected so the gate's tests state who
// pays.
var paidCustomer = controllers.PaidCustomer

// fallBack hands a chat request to model to and says so on the response: the lane
// that answers (X-Hanzo-Fallback), why (X-Hanzo-Usage-Reason, the refusal's own
// code), that the caller is in limited mode, and the two ways out — the wallet's
// top-up page and the plan that raises the limit (X-Hanzo-Topup-Url,
// X-Hanzo-Upgrade-Url). The model that actually serves is named by the handler in
// X-Hanzo-Served. It reports false when the body could not be rewritten.
func fallBack(c *zip.Ctx, to, code, org, upgrade string) bool {
	body, ok := controllers.WithModel(c.Body(), to)
	if !ok {
		return false
	}
	c.Fiber().Request().SetBody(body)
	c.Fiber().Request().Header.Del("Content-Encoding")
	pay := object.PayURL(c.Host(), org)
	c.SetHeader("X-Hanzo-Fallback", to)
	c.SetHeader("X-Hanzo-Usage-Reason", code)
	c.SetHeader("X-Hanzo-Usage", "limited")
	c.SetHeader("X-Hanzo-Topup-Url", pay)
	if upgrade != "" {
		c.SetHeader("X-Hanzo-Upgrade-Url", pay+"/cart?plan="+url.QueryEscape(upgrade))
	} else {
		c.SetHeader("X-Hanzo-Upgrade-Url", pay)
	}
	return true
}

// denied writes the gate's refusal. checkBalance decides WHICH: a known-insufficient
// balance (402, add credits) or a balance it could not verify (503, retry) — both
// fail-CLOSED. A 402 is written in the one billing error object a limit's refusal
// writes (object.BillingError: code, class, model, topup_url, actions) with the
// top-up headers, so a program reads the same refusal whichever rule refused.
func denied(c *zip.Ctx, deny object.BillingNotice, subject, namespace string, balance int64, path string) error {
	log.Info("balance_gate: deny subject=%s namespace=%s balance_cents=%d code=%s status=%d path=%s",
		subject, namespace, balance, deny.Code, deny.Status, path)
	for k, v := range deny.Headers() {
		c.SetHeader(k, v)
	}
	return refuse(c, deny.Status, deny.Code, deny.ErrorJSON(), subject, namespace, time.Time{})
}

// raiseWait bounds how long a refusal waits for the host to say how its limit is
// raised (object.RaiseHook). Past it the refusal goes out as it would with no hook: a
// slow host never holds a caller who is already refused.
const raiseWait = 500 * time.Millisecond

// keyUnchecked refuses a request whose key could not be checked, to be tried
// again.
func keyUnchecked(c *zip.Ctx) error {
	c.SetHeader("Retry-After", keyRetryAfter)
	return refuse(c, http.StatusServiceUnavailable, "temporarily_unavailable",
		[]byte(`{"error":{"message":"Your API key could not be checked; try again in a moment.","type":"server_error","code":"temporarily_unavailable"}}`),
		"", "", time.Time{})
}

// refuse writes a gate refusal as its site built it: status, the code it refuses with
// and the body. A refusal a limit lifts — 402 or 429, never the 503 of a gate that could
// not read — carries how the host says the caller raises it (lift): tier and raise in
// the error object (raised), and on a 429 the ceiling on X-RateLimit-*, unless the
// allowance already said where the caller stands (standing). reset is when the refusal
// lifts, zero when it does not say. With no hook, or no answer from it, the refusal is
// the bytes and headers it was before the hook existed.
func refuse(c *zip.Ctx, status int, code string, raw []byte, subject, namespace string, reset time.Time) error {
	if status == http.StatusPaymentRequired || status == http.StatusTooManyRequests {
		if r := lift(c, subject, namespace, code); r != nil {
			raw = raised(raw, r)
			if status == http.StatusTooManyRequests && len(c.Fiber().Response().Header.Peek("X-RateLimit-Limit")) == 0 {
				standing(c, object.Standing{Spent: true, Limit: r.Limit, Resets: reset})
			}
		}
	}
	if status == http.StatusPaymentRequired {
		// Every 402 says on the wire what limited it and where funds are added, whichever
		// site refused; a site that already said so (limitReached, handover) keeps its own.
		for k, v := range object.PaymentHeaders(code, "", object.PayURL(c.Host(), namespace)) {
			if len(c.Fiber().Response().Header.Peek(k)) == 0 {
				c.SetHeader(k, v)
			}
		}
	}
	c.SetHeader("Content-Type", "application/json")
	return c.Bytes(status, raw)
}

// lift asks the host how a refused caller raises its limit: nil with no hook, when the
// host names nothing for this caller, or when the hook panics or has not answered within
// raiseWait. The hook is handed the person as the allowance hook is (person), with the
// deadline on it, and runs apart from the request, so one that never returns holds only
// itself.
func lift(c *zip.Ctx, subject, namespace, code string) *object.Raise {
	f := object.RaiseHook()
	if f == nil {
		return nil
	}
	ctx, cancel := stdcontext.WithTimeout(person(c), raiseWait)
	defer cancel()
	got := make(chan *object.Raise, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				log.Warning("raise: hook panicked subject=%s namespace=%s code=%s: %v", subject, namespace, code, p)
				got <- nil
			}
		}()
		got <- f(ctx, subject, namespace, code)
	}()
	select {
	case r := <-got:
		return r
	case <-ctx.Done():
		log.Warning("raise: no answer within %v subject=%s namespace=%s code=%s", raiseWait, subject, namespace, code)
		return nil
	}
}

// raiseCall is the call a refusal names to raise the limit, as the body says it.
type raiseCall struct {
	Method  string         `json:"method"`
	Path    string         `json:"path"`
	Body    map[string]any `json:"body,omitempty"`
	Message string         `json:"message"`
}

// raised is a refusal body with the host's way on added to its error object, after
// every field the site wrote: the tier beside the code, and raise, the one call that
// lifts the limit with the host's sentence for it. A body that is not an error object,
// or a Body the host gave that does not encode, is answered unchanged.
func raised(raw []byte, r *object.Raise) []byte {
	var env struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Error) < 3 || env.Error[len(env.Error)-1] != '}' {
		return raw
	}
	add, err := json.Marshal(struct {
		Tier  string    `json:"tier"`
		Raise raiseCall `json:"raise"`
	}{r.Tier, raiseCall{Method: r.Method, Path: r.Path, Body: r.Body, Message: r.Message}})
	if err != nil {
		log.Warning("raise: the host's call does not encode: %v", err)
		return raw
	}
	merged := append(append(env.Error[:len(env.Error)-1:len(env.Error)-1], ','), add[1:]...)
	out, err := json.Marshal(struct {
		Error json.RawMessage `json:"error"`
	}{merged})
	if err != nil {
		return raw
	}
	return out
}

// costsNothing reports whether a model costs namespace nothing
// (controllers.ModelCostsNothing), indirected so the gate's tests state the prices
// directly.
var costsNothing = controllers.ModelCostsNothing

// decisionFree reports whether a decision model costs namespace nothing
// (controllers.DecisionFree), indirected so the gate's tests state the prices directly.
var decisionFree = controllers.DecisionFree

// routeDepth resolves a router id to its tier and the routing its answer publishes
// (controllers.RouteDepth), indirected so the gate's tests state the router directly.
var routeDepth = func(ctx stdcontext.Context, model string, body []byte, org, user, rid string) (string, func(string) *controllers.Routing, bool) {
	d, ok := controllers.RouteDepth(ctx, model, body, org, user, rid)
	if !ok {
		return "", nil, false
	}
	return d.Tier(), d.Routing, true
}

// routerStart is the tier Enso's router starts at (controllers.DepthRoute of
// FreeModel), "" when Enso serves none; indirected so the gate's tests state it.
var routerStart = func() string {
	tier, _, ok := controllers.DepthRoute(controllers.FreeModel, nil)
	if !ok {
		return ""
	}
	return tier
}

// isEnso reports whether model is an Enso tier (controllers.IsEnso), indirected so the
// gate's tests state the tier.
var isEnso = controllers.IsEnso

// handover hands a conversation nothing pays for to Enso's router, served at its start
// on the tier's no-cost rungs at no charge, and says so (fallBack): model becomes that
// tier. It reports false when the body could not be rewritten or Enso has no start.
func handover(c *zip.Ctx, code, org, upgrade string, model *string) bool {
	tier := routerStart()
	if tier == "" || !fallBack(c, tier, code, org, upgrade) {
		return false
	}
	c.SetHeader("X-Hanzo-Fallback", controllers.FreeModel)
	c.SetHeader(controllers.RoutedModelHeader, tier)
	controllers.Free(c, controllers.FreeModel)
	*model = tier
	return true
}

// owes is why grant does not pay for a routed tier on the paid lane, "" when it does:
// a paid plan's included usage, or prepaid cash the payer's wallet covers. Prepaid cash
// the wallet cannot cover owes insufficient_balance; anything else (the free plan, a
// free cap, granted credit) paid_plan_required.
func owes(c *zip.Ctx, g *object.LimitGrant, subject, namespace, userKey string) string {
	switch {
	case g.Pays == object.PaysPlan && paidPlan(g):
		return ""
	case g.Pays == object.PaysPrepaid && balanceGate.funds(c, subject, namespace, userKey):
		return ""
	case g.Pays == object.PaysPrepaid:
		return object.CodeInsufficientBalance
	}
	return object.CodePaidPlan
}

// funds reports whether the caller's wallet pays for a priced call: its balance
// admits it. Any refusal or unreadable answer is no.
func (g *BalanceGate) funds(c *zip.Ctx, subject, namespace, userKey string) bool {
	sufficient, _, _ := g.checkBalance(c.Host(), subject, namespace, userKey)
	return sufficient
}

// paidPlan reports whether g comes from a paid plan: a subscription the policy names
// that is not the free plan, for a class that is not the free one. A free cap, granted
// credit and a wallet with no plan behind it are not one: no marker says such credit
// may buy a paid model, so it never lifts a call onto one.
func paidPlan(g *object.LimitGrant) bool {
	p := strings.TrimSpace(g.Plan)
	return p != "" && !strings.EqualFold(p, "free") && !strings.EqualFold(g.Class, object.ClassFree)
}

// giveBack returns what admitting g took, for a request that will not be served as
// the model it was admitted for: its windows and caps (Release) and its hold
// (Settle at nothing). The policy's own Release logs a give-back that fails; a count
// it could not give back lapses with its window.
func giveBack(g *object.LimitGrant) {
	if g.Release != nil {
		g.Release()
	}
	if g.Settle != nil {
		g.Settle(0)
	}
}

// limitReached writes the host's refusal, named by its code and never by a figure.
//
// A paid plan that used what it includes WAITS OR BUYS CREDITS: 429 with
// plan_allowance_used (its included usage of the class), model_cap (a model's share
// of it) or paid_lane_full (its calls in flight hold its room), and 429
// usage_cap_exceeded for a spent request window or free_plan_cap for a free plan's
// daily cap on the model. Each says both ways on, in the body and in the headers:
// wait until it reopens (Retry-After, X-Hanzo-Usage-Resets, resets_at), or buy usage
// credits now (X-Hanzo-Topup-Url, the topup action), which pay the model asked for.
//
// A model nothing will pay for — no paid plan, no cash — is 402 paid_plan_required,
// naming the top-up page. A refusal also names the plan that raises it and, for a
// capped model, the Hanzo model the caller may choose instead; it never serves one.
// Where the host names the call that raises subject's limit, it rides along (refuse).
func limitReached(c *zip.Ctx, hit *object.LimitHit, subject, org string) error {
	var body struct {
		Error object.BillingError `json:"error"`
	}
	pay := object.PayURL(c.Host(), org)
	code := hit.Code
	if code == "" {
		code = object.CodeUsageCap
	}
	status, wait := http.StatusPaymentRequired, false
	body.Error.Type = "billing_error"
	switch code {
	case object.CodeUsageCap, object.CodeFreePlanCap:
		status, wait = http.StatusTooManyRequests, true
		body.Error.Type = "rate_limit_error"
	case object.CodePlanAllowance, object.CodeModelCap, controllers.ReasonFull:
		status, wait = http.StatusTooManyRequests, true
	}
	msg := hit.Message
	if msg == "" && code == object.CodeUsageCap {
		msg = fmt.Sprintf("You've used %s requests on your plan.", limitNoun(hit.Name))
		body.Error.Limit = hit.Name
	}
	if msg == "" {
		msg = "This request is outside what your plan includes."
	}
	// The policy's sentence ends on a colon for the page it leads to; the page is
	// named below, with the wait beside it.
	msg = strings.TrimSuffix(strings.TrimSpace(msg), ":")
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	if !hit.ResetsAt.IsZero() {
		reset := hit.ResetsAt.UTC()
		body.Error.ResetsAt = reset.Format(time.RFC3339)
		if wait {
			c.SetHeader("X-Hanzo-Usage-Resets", body.Error.ResetsAt)
			// Retry-After only for a wait a client can sit through (object.MaxRetryAfter);
			// a window that reopens hours away is said by X-Hanzo-Usage-Resets and resets_at.
			if left := int64(math.Ceil(time.Until(reset).Seconds())); left > 0 && left <= object.MaxRetryAfter {
				c.SetHeader("Retry-After", fmt.Sprint(left))
			}
		}
	}
	if wait && body.Error.ResetsAt != "" {
		body.Error.Actions = append(body.Error.Actions, object.BillingAction{Kind: "wait", Label: "Wait until " + body.Error.ResetsAt})
	}
	body.Error.Actions = append(body.Error.Actions, object.TopupAction(pay))
	if hit.Credits {
		// The payer holds granted credit and has not chosen to spend it: the action
		// turns the choice on (PUT /v1/ai/limits), it moves no money.
		body.Error.Actions = append(body.Error.Actions, object.BillingAction{Kind: "credits", Label: "Continue with credits", URL: "/v1/ai/limits"})
	}
	if hit.Upgrade != "" {
		body.Error.UpgradeURL = pay + "/cart?plan=" + url.QueryEscape(hit.Upgrade)
		body.Error.Actions = append(body.Error.Actions, object.BillingAction{Kind: "upgrade", Label: "Upgrade your plan", URL: body.Error.UpgradeURL, Plan: hit.Upgrade})
		c.SetHeader("X-Hanzo-Upgrade-Url", body.Error.UpgradeURL)
	}
	if code == object.CodeModelCap && hit.Fallback != "" {
		body.Error.Actions = append(body.Error.Actions, object.BillingAction{Kind: "switch", Label: "Try " + modelName(hit.Fallback), Model: hit.Fallback})
	}
	switch {
	case wait && body.Error.ResetsAt != "":
		msg += " Wait until " + body.Error.ResetsAt + ", or buy usage credits to go on now: " + pay
	case wait:
		msg += " Buy usage credits to go on now: " + pay
	default:
		msg += " Add funds or upgrade: " + pay
	}
	body.Error.Message = msg
	body.Error.Code = code
	body.Error.Class = hit.Class
	body.Error.Model = hit.Model
	body.Error.Fallback = hit.Fallback
	body.Error.TopupURL = pay
	raw, _ := json.Marshal(body)
	c.SetHeader("X-Hanzo-Usage", "limited")
	c.SetHeader("X-Hanzo-Usage-Reason", code)
	c.SetHeader("X-Hanzo-Topup-Url", pay)
	if hit.Class != "" {
		c.SetHeader("X-Hanzo-Usage-Class", hit.Class)
	}
	return refuse(c, status, code, raw, subject, org, hit.ResetsAt)
}

// sessionModel is controllers.TranscriptModel, indirected so the gate's tests state
// a live session directly.
var sessionModel = controllers.TranscriptModel

// release hands back what a request was counted against when it was not served:
// any answer of 400 or above, the gate's own refusals below included. A stream is
// served from its first byte, and stands. give is nil when nothing was counted.
func release(c *zip.Ctx, give func()) {
	if give != nil && c.Fiber().Response().StatusCode() >= http.StatusBadRequest {
		give()
	}
}

// usage says on the response who paid and where the class stands, never a figure.
func usage(c *zip.Ctx, g *object.LimitGrant) {
	if g.State != "" {
		c.SetHeader("X-Hanzo-Usage", g.State)
	}
	if g.Class != "" {
		c.SetHeader("X-Hanzo-Usage-Class", g.Class)
	}
	if g.Pays != "" {
		pays := g.Pays
		if pays == object.PaysPrepaid {
			pays = object.PaysCredits // to a customer, prepaid and granted are both credits
		}
		c.SetHeader("X-Hanzo-Paid-By", pays)
	}
}

// modelName is how a fallback model is named in an action label.
func modelName(id string) string {
	m := strings.ToLower(strings.TrimSpace(id))
	switch {
	case strings.HasPrefix(m, "enso") || strings.HasPrefix(m, "hanzo/enso"):
		return "Enso"
	case strings.HasPrefix(m, "zen"):
		return "Zen"
	}
	return id
}

// fallback reports whether a refused request is answered by another model instead.
// Only the free plan's conversation in a signed-in app is: a chat no paid plan and no
// cash pays for (paid_plan_required, or an empty wallet with no paid plan behind it),
// from a request whose validated token was minted for a registered app
// (controllers.Apps), which shows its person what answered (X-Hanzo-Fallback,
// X-Hanzo-Usage: limited). The host may refuse a class instead (object.HandoverHook):
// the app then gets the 402 that names the top-up, as a program does.
//
// Never a paid plan, on any surface: one that used what it includes waits until its
// usage reopens or buys usage credits (limitReached). Never an API key or a token
// delegated for model calls, whatever it sends: a program named its model, and gets
// that model or the refusal saying what pays, never another model on a 200.
func fallback(c *zip.Ctx, path, code, namespace, class string) bool {
	if c.Header("X-Hanzo-Strict") == "1" || c.Header("X-Hanzo-No-Fallback") == "1" {
		return false
	}
	if !controllers.ChatPath(path) {
		return false
	}
	switch code {
	case object.CodePaidPlan, object.CodeInsufficientBalance:
		if len(controllers.Apps(c)) == 0 {
			return false
		}
		if h := object.HandoverHook(); h != nil {
			return h(person(c), namespace, class)
		}
		return true
	}
	return false
}

// standing says on the response where a bounded caller's free calls stand: the
// ceiling, what is left of it, and when it resets, in unix seconds. A refused call
// has nothing left, whatever the count says. A caller no window bounds (Limit 0)
// gets none of the three.
func standing(c *zip.Ctx, s object.Standing) {
	if s.Limit <= 0 {
		return
	}
	left := max(s.Limit-s.Used, 0)
	if s.Spent {
		left = 0
	}
	c.SetHeader("X-RateLimit-Limit", fmt.Sprint(s.Limit))
	c.SetHeader("X-RateLimit-Remaining", fmt.Sprint(left))
	if !s.Resets.IsZero() {
		c.SetHeader("X-RateLimit-Reset", fmt.Sprint(s.Resets.Unix()))
	}
}

// freeRefused writes a Free-plan refusal with Retry-After when it clears within
// object.MaxRetryAfter.
func freeRefused(c *zip.Ctx, n object.FreeNotice, subject, namespace string) error {
	if wait := n.RetryAfter(time.Now()); wait > 0 {
		c.SetHeader("Retry-After", fmt.Sprint(wait))
	}
	return refuse(c, n.Status, n.Code, n.ErrorJSON(), subject, namespace, n.Resets)
}

// limitNoun is how a window is named to a person.
func limitNoun(name string) string {
	if name == "day" {
		return "today's"
	}
	return "this " + name + "'s"
}

// isReadMethod reports whether an HTTP method only READS — it lists or fetches a
// resource and can never spend, so the balance gate skips it. Every priced action is
// a POST (chat/completions, embeddings, images/audio/video, crawl/scrape/ingest), so a
// GET/HEAD/OPTIONS is always safe to admit at $0 balance; this is the "gate writes, not
// reads" rule in one place.
func isReadMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// balanceExemptNames are exemptions stated as POLICY NAMES rather than URLs, so
// they survive a resource moving to a different route. The usage reads are here
// for the reason the comment below spells out: a $0-balance org must be able to
// see the usage panel that tells it to add credit. Keying those on literal
// paths is what caused that outage once already, and moving the routes to
// /v1/ai/usages would have caused it again.
var balanceExemptNames = map[string]struct{}{
	"get-usages": {}, "get-range-usages": {}, "get-cloud-usages": {},
}

// requestedModel reads the model a metered POST is asking for, or "" when the body
// does not name one. The router caches the body, so this reads the cached copy and
// never consumes the stream the handler is about to read.
func requestedModel(c *zip.Ctx) string {
	body := c.Body()
	if len(body) == 0 {
		return ""
	}
	// A transcription is a form: its model is a field of it.
	if strings.HasPrefix(strings.ToLower(c.Header("Content-Type")), "multipart/form-data") {
		return strings.TrimSpace(c.Fiber().FormValue("model"))
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return ""
	}
	return strings.TrimSpace(req.Model)
}

// isBalanceExempt returns true for requests that should bypass balance checking
// (free/public endpoints, health checks, account + usage metadata).
func isBalanceExempt(path, method string) bool {
	if name, ok := normalizedControllerName(path, method); ok {
		if _, exempt := balanceExemptNames[name]; exempt {
			return true
		}
	}
	switch {
	// The public lane bills nobody and bounds itself, so this gate has nothing to
	// add and two ways to get it wrong. It resolves a billing subject from an
	// AMBIENT SESSION as readily as from a bearer, and the visitor widget runs on
	// our own pages — so a signed-in reader asking an anonymous question would have
	// their plan allowance spent for a call they did not make as themselves, on top
	// of the visitor count the lane spends: one request, charged twice, to two
	// counters. It also reads the model from the BODY, which is the one thing that
	// lane promises to ignore. Exempt from BALANCE, never from bounds — the ceiling
	// lives in the handler and is taken there exactly once.
	case path == "/v1/chat/public", path == "/v1/audio/transcriptions/public":
		return true
	case path == "/v1/health" || path == "/health":
		return true
	case path == "/v1/metrics" || path == "/metrics":
		return true
	// Public marketing aggregate — the world.hanzo.ai live-traffic globe. It exposes
	// only country/region counts + throughput rates (no IPs, no org/user), needs no
	// auth and no balance. Same class as /v1/ai/router/stats?scope=platform.
	case strings.HasPrefix(path, "/v1/ai/traffic/"):
		return true
	// Public marketing aggregate — the router flywheel stats the world.hanzo.ai /
	// console dashboards render (model/throughput/country counts; no org/user rows).
	// Same class as /v1/ai/traffic/: no balance needed. Explicitly exempt so it is 200 on
	// BOTH the anon and the authed path — a $0-balance org's dashboard must never 402
	// where an anon viewer sees 200. (The read-method skip in BalanceGateFilter covers
	// it too; this states the intent at the source and is method-independent.)
	case path == "/v1/ai/router/stats":
		return true
	// Model + pricing CATALOG listings are metadata, not metered inference:
	// a caller must still be authenticated (the auth filters enforce that —
	// balance-exemption is NOT auth-exemption), but must never need a positive
	// balance just to READ the available-models list. Gating /v1/models on
	// balance 402s a funded-but-zero or M2M caller browsing the catalog — the
	// "402 on free /v1/models" console-wide outage class.
	case path == "/v1/models" || strings.HasPrefix(path, "/v1/models/"):
		return true
	case path == "/v1/ai/version" || path == "/v1/ai/system":
		return true
	case strings.HasPrefix(path, "/v1/ai/signin"):
		return true
	case path == "/v1/ai/signout":
		return true
	case path == "/v1/ai/account":
		return true
	// Usage/spend READS are account metadata, not metered inference. A caller
	// must ALWAYS be able to SEE its own usage — especially to learn it needs
	// credits — so a $0-balance org never 402s on the usage view (same class as
	// /v1/models + /v1/get-account; the auth filters still require a principal).
	// Gating these was the "insufficient balance on the usage panel" outage.
	// The reward/feedback signal is training metadata, not metered inference: a
	// caller must be able to score a past request even at $0 balance (the outcome
	// label is exactly how the enso loop learns). Auth still required (the handler
	// self-auths); only the balance 402 is skipped.
	case path == "/v1/ai/feedback":
		return true
	// The router-config surface (/v1/ai/router/{policy,defaults,ledger,rewards,artifact-meta}
	// + /v1/ai/org/settings) is routing METADATA — per-org policy/allowlist/dial, the export
	// endpoints, the org settings — NOT metered inference. It is served over the router via
	// RouterConfigBridge → the ONE native ZAP handler, so it DOES traverse this filter and
	// must be balance-exempt exactly like /v1/ai/router/stats + /v1/ai/feedback: a $0-balance org
	// has to read/write its own router config from the console (auth is still enforced — the
	// handler self-auths). Dropping these from the exempt list would 402 every unfunded
	// org's Router → Policy tab.
	case path == "/v1/ai/router/policy" ||
		path == "/v1/ai/router/defaults" ||
		path == "/v1/ai/router/ledger" ||
		path == "/v1/ai/router/rewards" ||
		path == "/v1/ai/router/artifact-meta" ||
		strings.HasPrefix(path, "/v1/ai/org/settings"):
		return true
	// Router observability READS — the savings/quality aggregate + the improvement
	// time-series. Marketing/metadata, not metered inference (same class as
	// /v1/ai/router/defaults): the public platform scope is unauthenticated (the
	// no-subject path already passes), and an authenticated org-scope read must not
	// 402 a $0-balance org either.
	case path == "/v1/ai/router/stats" || path == "/v1/ai/router/history" || path == "/v1/ai/router/judge-panel":
		return true
	// Thread DAG management, handoffs, grants, chunk recall, and resumable stream
	// replay do not invoke metered inference — each caller still authenticates and
	// enforces thread ACLs in the handler, and actual inference on /v1/responses
	// remains fully balance-gated on the executing caller's org/user.
	case path == "/v1/threads" || strings.HasPrefix(path, "/v1/threads/"):
		return true
	default:
		return false
	}
}

// resolveBillingKey extracts the billing identity from the request context and
// returns (subject, namespace). The namespace is the IAM org slug (X-Org-Id);
// the subject is account.Payer(account.Credential{Owner: owner, Name: name}).Subject() — "owner/name" for a
// personal-billing org (e.g. the shared "hanzo" catch-all, so each individual is
// billed independently) or the org slug for a pooled org. This is the one place
// the billing identity is derived; recordUsage debits and the gate reads the same
// subject within the same namespace.
//
// It checks three sources in order:
//  1. Session user (set by AutoSigninFilter for legacy auth)
//  2. JWT (parsed locally, no network call)
//  3. IAM API key (sk- prefix, resolved via cached IAM lookup)
//
// Sources 2 and 3 read the credential through extractAPIKey, so a key names the
// same payer on every transport this estate accepts it on.
//
// Returns ("", "", "") if the subject cannot be identified, and the filter then
// passes the request on: the controller authenticates the credential itself and
// holds it to the wallet, though not to the usage policy. An error is IAM not
// answering about a key nothing is held for, which the filter refuses instead.
// The userKey is the exact "owner/name" identity used for per-user
// exemption matching (mirrors the controller backstop), independent of whether
// the billing subject collapses to the org slug for a pooled org.
//
// Only source 3 leaves this process. billingKey below answers the other two and
// the cache, and says whether its answer is final, so a caller who has to be
// asked about can be told apart from one already known — and the ceiling that
// decides whether this request may spend a round trip is reachable without
// spending one.
func resolveBillingKey(c *zip.Ctx) (subject, namespace, userKey string, err error) {
	subject, namespace, userKey, held := billingKey(c)
	if held {
		return subject, namespace, userKey, nil
	}

	// IAM API key (sk- prefix): resolve via IAM. An API key carries no signed
	// membership set, so it never switches — it bills the org that owns it.
	//
	// A lookup IAM did not answer is not cached; it stays on this request, so the
	// filters after the one that asked do not wait for IAM again. The MISS is
	// cached, and deliberately: an upstream vendor key wears the
	// same sk- spelling and IAM will never own it, so caching only the hit would
	// buy a fresh IAM round-trip on every request such a caller makes. A miss
	// resolves no subject, and the controller bills that call against its provider
	// row.
	if object.Unchecked(c) && strings.HasPrefix(extractAPIKey(c), "sk-") {
		return "", "", "", controllers.ErrKeyUnanswered
	}
	if err, ok := c.Locals(keyUnansweredLocal).(error); ok {
		return "", "", "", err
	}
	token := extractAPIKey(c)
	requested := strings.TrimSpace(c.Header("X-Org-Id"))
	subject, namespace, userKey, err = balanceGate.resolveIAMKeySubject(token)
	if err != nil {
		c.Locals(keyUnansweredLocal, err)
		return "", "", "", err
	}
	balanceGate.setUserKeyCache(token, requested, subject, namespace, userKey)
	return subject, namespace, userKey, nil
}

// billingKey is resolveBillingKey without the round trip: it answers from a
// session, from a token this process can parse itself, and from a key it has
// already resolved.
//
// held says the answer is FINAL. A held answer includes a held MISS — "" is what a
// vendor key resolves to here, and re-asking IAM about one on every request is
// exactly what the cache exists to stop, so an empty subject that came from the
// cache is an answer and not an absence.
func billingKey(c *zip.Ctx) (subject, namespace, userKey string, held bool) {
	// Balance enforcement disabled ⇒ balanceGate is nil (InitBalanceGate returns
	// early when commerceEndpoint is unconfigured). RateLimitFilter calls this on
	// EVERY authenticated /v1 request BEFORE BalanceGateFilter's own nil guard, so
	// without this check `balanceGate.getUserKeyCached` below nil-derefs and panics
	// — a bare 500 on every authed request the moment Commerce is unwired. Resolve
	// no billing subject instead (fail-open): RateLimitFilter then bounds the caller
	// by the address they arrived from (its documented fallback) and nothing bills.
	// A disabled billing subsystem must never crash a request.
	if balanceGate == nil {
		return "", "", "", true
	}

	// The org the caller asked to act in. It is honored only where a signed `orgs`
	// claim proves membership, and it scopes the cache: the same token resolves to
	// a different wallet in a different org.
	requested := strings.TrimSpace(c.Header("X-Org-Id"))

	// Source 1: the signed token this request carries, as a bearer or as the
	// sign-in cookie (GetSessionClaims reads both, and they are the same token). Its
	// `orgs` claim decides an org switch by the two rules the controller's debit
	// applies (account.EffectiveOrg, then account.LedgerOrg), so the gate reads the
	// wallet and the plan of the org the caller is working in. An org the claim does
	// not cover is refused here, not resolved to the home wallet: "" is this
	// function's "no billing subject", which the controller refuses.
	if claims := (&controllers.ApiController{Ctx: c}).GetSessionClaims(); claims != nil && claims.User.Owner != "" {
		ledger, orgErr := controllers.ResolveLedgerOrg(&claims.User, claims.Orgs, requested)
		if orgErr != nil {
			return "", "", "", true
		}
		return claims.User.PayerSubject(ledger), ledger, claims.User.Owner + "/" + claims.User.Name, true
	}

	// Source 2/3: the key the caller presented, on WHICHEVER transport this estate
	// accepts it — extractAPIKey names them, and naming them twice is how they drift.
	// It used to read the Authorization bearer alone, so an sk- key arriving on
	// x-api-key (the Anthropic wire protocol, /v1/messages, published in our own
	// docs) named no payer here at all: the same credential, the same tenant, and a
	// different answer depending on which header carried it.
	token := extractAPIKey(c)
	if token == "" {
		return "", "", "", true
	}

	// A publishable key identifies an org for ingest and authenticates nobody, so
	// there is no principal here to bill. Skip it in the router gate.
	if strings.HasPrefix(token, "pk-") {
		return "", "", "", true
	}

	// Check key cache first.
	if s, ns, uk, ok := balanceGate.getUserKeyCached(token, requested); ok {
		return s, ns, uk, true
	}

	// A JWT that did not verify above names nobody: signature and iss/aud are
	// checked by the one parse, so a foreign or forged token bills no subject and the
	// controller rejects it.
	if isJwtTokenLike(token) {
		return "", "", "", true
	}

	// An sk- this process has not resolved. Only IAM can say who holds it, so this
	// is the one answer billingKey does not have.
	if strings.HasPrefix(token, "sk-") {
		return "", "", "", false
	}

	return "", "", "", true
}

// isJwtTokenLike checks if a token looks like a JWT (3 dot-separated segments).
func isJwtTokenLike(token string) bool {
	parts := strings.Split(token, ".")
	return len(parts) == 3 && len(parts[0]) > 10 && len(parts[1]) > 10
}

// ── Balance checking ────────────────────────────────────────────────────────

// checkBalance reports whether the subject has a positive SPENDABLE balance
// (ledger balance minus outstanding reservations). When it does NOT, deny carries
// the ready-to-emit BillingNotice distinguishing the two denial reasons — because a
// funded caller behind a transient billing blip must never be told to add credits:
//
//   - KNOWN balance ≤ 0 (or fully reserved): genuine insufficiency → object.InsufficientBalance
//     (402, "add credits"). Applies to a fresh/stale ledger entry AND a cold subject
//     whose lookup SUCCEEDED with no spendable funds.
//   - COLD subject whose lookup ERRORS: the balance could not be verified →
//     object.BalanceUnavailable (503, "retry"). Still fail-CLOSED — the request is
//     denied — only the message/code/status differ.
//
// On a fresh ledger entry it returns immediately; on a stale entry it serves the
// (settle-adjusted) stale value and refreshes asynchronously; on a cold subject it
// fetches synchronously and seeds the ledger. Reading the ledger (not a private
// cache) makes the gate reservation-aware and reflects every local settle, so the
// cache window can never serve a stale-positive balance once the funds are spent.
//
// Fail posture is fail-CLOSED for BOTH denial reasons — an outage never becomes an
// unmetered bleed, and there is no exempt or fail-open escape. deny is the zero
// BillingNotice when sufficient. userKey is retained for caller-signature parity.
func (bg *BalanceGate) checkBalance(host, subject, namespace, userKey string) (sufficient bool, deny object.BillingNotice, balanceCents int64) {
	_ = userKey
	bal, reserved, fresh, known := bg.ledger.Snapshot(subject)
	if known {
		if !fresh {
			// Stale: serve the settle-adjusted value, refresh asynchronously.
			bg.refreshAsync(subject, namespace)
		}
		avail := bal - reserved
		if avail > 0 {
			return true, object.BillingNotice{}, avail
		}
		return false, object.InsufficientBalance(host, namespace, ""), avail
	}

	// Cold subject: fetch synchronously so the first request gets a real check.
	balance, err := bg.fetchBalance(subject, namespace)
	if err != nil {
		// Balance UNVERIFIABLE (transient billing-backend failure) → DENY, fail-CLOSED:
		// a balance we cannot read is never spent, and there is no exempt/fail-open
		// escape. DISTINCT from insufficiency — the caller is asked to retry (503), not
		// told to add credits, so a funded caller behind a blip is not misdirected.
		log.Warning("balance_gate: balance unverifiable for cold subject=%s: %v (fail-CLOSED, retryable)", subject, err)
		return false, object.BalanceUnavailable(), 0
	}

	bg.ledger.SetBalance(subject, balance)
	avail, _ := bg.ledger.Available(subject)
	if avail > 0 {
		return true, object.BillingNotice{}, avail
	}
	return false, object.InsufficientBalance(host, namespace, ""), avail
}

// empty reports a subject the ledger already holds with nothing to spend — the
// answer checkBalance gives it without a fetch, a stale entry refreshed behind it
// as there — and its spendable balance. A subject the ledger does not hold is not
// empty: only a fetch can say.
func (bg *BalanceGate) empty(subject, namespace string) (int64, bool) {
	bal, reserved, fresh, known := bg.ledger.Snapshot(subject)
	if !known || bal-reserved > 0 {
		return 0, false
	}
	if !fresh {
		bg.refreshAsync(subject, namespace)
	}
	return bal - reserved, true
}

// refreshAsync kicks off a background goroutine to refresh the ledger balance
// from Commerce. Deduplicates concurrent refreshes for the same subject.
func (bg *BalanceGate) refreshAsync(subject, namespace string) {
	bg.inflightMu.Lock()
	if _, running := bg.inflight[subject]; running {
		bg.inflightMu.Unlock()
		return
	}
	bg.inflight[subject] = struct{}{}
	bg.inflightMu.Unlock()

	go func() {
		defer func() {
			bg.inflightMu.Lock()
			delete(bg.inflight, subject)
			bg.inflightMu.Unlock()
		}()

		balance, err := bg.fetchBalance(subject, namespace)
		if err != nil {
			log.Warning("balance_gate: async refresh failed for user=%s: %v", subject, err)
			return
		}

		// SetBalance resets the balance from Commerce but PRESERVES outstanding
		// reservations for in-flight requests.
		bg.ledger.SetBalance(subject, balance)
	}()
}

// commerceBalanceResponse is the expected JSON shape from Commerce balance endpoint.
type commerceBalanceResponse struct {
	Available int64 `json:"available"`
}

// fetchBalance calls Commerce to get the current balance for a billing subject.
// The subject (?user=) is account.Payer(account.Credential{Owner: owner, Name: name}).Subject() — per-user for a
// personal-billing org, the org slug for a pooled org — and the namespace
// (X-Org-Id) is the org. Both must match what the deposit/usage writes use,
// so the credit a user receives is the balance read here and debited from.
// Per global rule: /v1/ only, never /api/. Commerce serves /v1/billing/balance.
func (bg *BalanceGate) fetchBalance(subject, namespace string) (int64, error) {
	// Native path: read the wallet balance DIRECTLY from the host's in-process
	// finance ledger (cloud), no HTTP. Falls back to the S2S HTTP read standalone.
	if r := object.BalanceReader(); r != nil {
		return r(stdcontext.Background(), subject, namespace, "usd")
	}
	balanceURL := fmt.Sprintf("%s/v1/billing/balance?user=%s&currency=usd", bg.endpoint, url.QueryEscape(subject))

	req, err := http.NewRequest(http.MethodGet, balanceURL, nil)
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	if bg.token != "" {
		req.Header.Set("Authorization", "Bearer "+bg.token)
	}
	// Scope the service-token call to this org's namespace (commerce reads
	// X-Org-Id on the service-token path; absent => "hanzo" default).
	req.Header.Set("X-Org-Id", namespace)

	resp, err := bg.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("http: %w", err)
	}
	defer func() {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("commerce returned %d", resp.StatusCode)
	}

	var balanceResp commerceBalanceResponse
	if err := json.NewDecoder(resp.Body).Decode(&balanceResp); err != nil {
		return 0, fmt.Errorf("decode response: %w", err)
	}

	return balanceResp.Available, nil
}

// ── User key cache ──────────────────────────────────────────────────────────

// userKeyCacheKey is the identity of a cached billing answer: the bearer token
// AND the org the request asked to act in. One token resolves to one billing
// identity PER ORG, so the token alone is not a key — caching by it would serve
// one org's wallet to a request made in another. The cache composes the key
// itself so no caller can forget the org half.
func userKeyCacheKey(token, org string) string { return token + "\x00" + org }

// getUserKeyCached returns the cached (subject, namespace, userKey) for a token
// acting in org. The bool is false on a miss.
//
// A STALE ANSWER IS SERVED WHILE ONE RE-CHECK RUNS. Past userKeyCacheTTL, up to the
// 2×TTL cleanupLoop evicts at, the held answer is returned and recheckUserKey
// replaces it in the background, so a key in steady use never drops back behind the
// address lanes limitSubject asks before a round trip. It names a payer and nothing
// more: the controller authenticates the key on its own one-minute answer.
func (bg *BalanceGate) getUserKeyCached(token, org string) (subject, namespace, userKey string, ok bool) {
	bg.userKeyMu.RLock()
	entry, found := bg.userKeyCache[userKeyCacheKey(token, org)]
	bg.userKeyMu.RUnlock()

	if !found {
		return "", "", "", false
	}
	age := time.Since(entry.fetchedAt)
	if age > 2*userKeyCacheTTL {
		return "", "", "", false
	}
	if age > userKeyCacheTTL {
		bg.recheckUserKey(token, org)
	}
	return entry.subject, entry.namespace, entry.userKey, true
}

// recheckUserKey resolves token afresh in the background and holds IAM's answer,
// whatever it is — a revoked key comes back a miss. With no answer the held entry
// stays, to its own limit. One re-check per (token, org) at
// a time; inflight dedupes it beside the balance refreshes, under a key no subject
// can spell.
func (bg *BalanceGate) recheckUserKey(token, org string) {
	id := "\x00" + userKeyCacheKey(token, org)
	bg.inflightMu.Lock()
	if _, running := bg.inflight[id]; running {
		bg.inflightMu.Unlock()
		return
	}
	bg.inflight[id] = struct{}{}
	bg.inflightMu.Unlock()

	go func() {
		defer func() {
			bg.inflightMu.Lock()
			delete(bg.inflight, id)
			bg.inflightMu.Unlock()
		}()
		if subject, namespace, userKey, err := bg.resolveIAMKeySubject(token); err == nil {
			bg.setUserKeyCache(token, org, subject, namespace, userKey)
		}
	}()
}

// setUserKeyCache stores a (token, org) -> (subject, namespace, userKey) mapping.
func (bg *BalanceGate) setUserKeyCache(token, org, subject, namespace, userKey string) {
	bg.userKeyMu.Lock()
	bg.userKeyCache[userKeyCacheKey(token, org)] = &userKeyCacheEntry{subject: subject, namespace: namespace, userKey: userKey, fetchedAt: time.Now()}
	bg.userKeyMu.Unlock()
}

// ── IAM key resolution ──────────────────────────────────────────────────────

// resolveIAMKeySubject resolves an sk- API key to its billing identity:
// (subject, namespace, userKey). The namespace is the org `owner`; the subject
// is account.Payer(account.Credential{Owner: owner, Name: name}).Subject() — so a
// personal-org key bills per-user; the userKey is the exact "owner/name" for
// exemption matching. An answer that the key is nobody's is ("", "", ""); the
// error is only IAM not answering (controllers.ErrKeyUnanswered).
//
// The lookup itself is controllers.GetUserByAccessKey — the ONE key resolver, so
// the billing subject and the authz principal are by construction the same
// identity resolved over the same authenticated IAM transport. This file used to
// carry a second copy that passed clientId/clientSecret as QUERY PARAMS; IAM
// derives no principal from those, so it 401'd and this gate silently fail-opened
// on every key. One resolver means that cannot drift again.
func (bg *BalanceGate) resolveIAMKeySubject(apiKey string) (subject, namespace, userKey string, err error) {
	u, err := controllers.GetUserByAccessKey(apiKey)
	if err != nil {
		log.Warning("balance_gate: IAM key resolve failed for key=%s: %v", maskKey(apiKey), err)
		if errors.Is(err, controllers.ErrKeyUnanswered) {
			return "", "", "", err
		}
		return "", "", "", nil
	}
	if u == nil || u.Owner == "" {
		return "", "", "", nil
	}
	return u.PayerSubject(""), u.Owner, u.Owner + "/" + u.Name, nil
}

// ── Cleanup ─────────────────────────────────────────────────────────────────

// cleanupLoop periodically evicts stale entries from both caches.
func (bg *BalanceGate) cleanupLoop() {
	ticker := time.NewTicker(balanceCacheCleanupInterval)
	defer ticker.Stop()

	for range ticker.C {
		now := time.Now()

		// Evict idle ledger entries (no holds, balance older than 2×TTL).
		bg.ledger.EvictIdle(2 * balanceCacheTTL)

		bg.userKeyMu.Lock()
		for key, entry := range bg.userKeyCache {
			if now.Sub(entry.fetchedAt) > 2*userKeyCacheTTL {
				delete(bg.userKeyCache, key)
			}
		}
		bg.userKeyMu.Unlock()
	}
}

// retrieval reports whether path is an embedding or a rerank.
func retrieval(path string) bool {
	switch strings.ToLower(strings.TrimRight(path, "/")) {
	case "/v1/embeddings", "/v1/rerank":
		return true
	}
	return false
}

// person is the context the allowance hook is handed: the request's caller, STATED
// on a context with no request behind it. Stated, because the host names the person
// with zip.CallerOf and a raw handler's context carries none. With no request behind
// it, because a context carrying the request forwards that request's headers on the
// host's own plane call, and a request with no X-Org-Id — a sibling's completion,
// a machine token — would reach the allowance naming no org, be refused, and be
// admitted uncounted. Stated, the host addresses its call to the wallet's org.
func person(c *zip.Ctx) stdcontext.Context {
	return zip.WithCaller(c.Context(), zip.CallerOf(c.Forward()))
}
