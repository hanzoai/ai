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
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzoai/ai/object"
)

// accounts is a vendor that answers each request by the key it carries, and
// records the keys in the order they arrived.
type accounts struct {
	mu     sync.Mutex
	status map[string]int // bearer key → status; absent = 200
	asked  []string
	bodies []string
}

func (a *accounts) serve(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		b, _ := io.ReadAll(r.Body)
		var in struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(b, &in)
		a.mu.Lock()
		a.asked = append(a.asked, key)
		a.bodies = append(a.bodies, string(b))
		st, ok := a.status[key]
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if ok && st != http.StatusOK {
			w.WriteHeader(st)
			_, _ = w.Write([]byte(`{"error":{"message":"refused","code":` + strconv.Itoa(st) + `}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"gen-1","model":"` + in.Model + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}))
	t.Cleanup(s.Close)
	return s
}

func (a *accounts) calls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.asked)
}

func (a *accounts) reset() {
	a.mu.Lock()
	a.asked, a.bodies = nil, nil
	a.mu.Unlock()
}

// keyedRequest is a request the way dispatch builds one: a body it can replay.
func keyedRequest(t *testing.T, url string) *http.Request {
	t.Helper()
	b := []byte(`{"model":"vendor/paid","messages":[{"role":"user","content":"2+2?"}]}`)
	r, err := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
	return r
}

var orProvider = &object.Provider{Owner: "admin", Name: "openrouter", Type: "OpenRouter"}

func sendOnce(t *testing.T, a *accounts, url string, keys []string, free bool) int {
	t.Helper()
	resp, err := sendKeyed(keyedRequest(t, url), orProvider, nil, "", keys, free, http.DefaultClient.Do)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

var threeKeys = []string{"k1", "k2", "k3"}

func TestOpenRouterNamesItsKeysInOrderAndSkipsTheUnset(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "k1")
	t.Setenv("OPENROUTER_API_KEY_2", "")
	t.Setenv("OPENROUTER_API_KEY_3", "k3")
	if got := openrouterFam.keys(); !slices.Equal(got, []string{"k1", "k3"}) {
		t.Fatalf("keys = %v, want [k1 k3] — the priority key first, an unset name skipped", got)
	}
	t.Setenv("OPENROUTER_API_KEY_2", "k1")
	if got := openrouterFam.keys(); !slices.Equal(got, []string{"k1", "k3"}) {
		t.Fatalf("keys = %v, want [k1 k3] — one account named twice is tried once", got)
	}
	if got := zenFam.keys(); got != nil {
		t.Fatalf("zen keys = %v, want nil — a family naming no ring sends on its provider's key", got)
	}
}

func TestTheFirstKeyServesWhenItCan(t *testing.T) {
	forgetKeys()
	a := &accounts{}
	s := a.serve(t)
	if st := sendOnce(t, a, s.URL, threeKeys, false); st != http.StatusOK {
		t.Fatalf("status %d", st)
	}
	if got := a.calls(); !slices.Equal(got, []string{"k1"}) {
		t.Fatalf("asked %v, want [k1]", got)
	}
}

func TestAnAccountRefusalMovesTheSameRequestToTheNextKey(t *testing.T) {
	for _, st := range []int{http.StatusPaymentRequired, http.StatusUnauthorized, http.StatusTooManyRequests} {
		t.Run(http.StatusText(st), func(t *testing.T) {
			forgetKeys()
			a := &accounts{status: map[string]int{"k1": st}}
			s := a.serve(t)
			if got := sendOnce(t, a, s.URL, threeKeys, false); got != http.StatusOK {
				t.Fatalf("status %d, want 200 from k2", got)
			}
			if got := a.calls(); !slices.Equal(got, []string{"k1", "k2"}) {
				t.Fatalf("asked %v, want [k1 k2]", got)
			}
			if a.bodies[0] != a.bodies[1] {
				t.Fatalf("the second key was sent a different body:\n%s\n%s", a.bodies[0], a.bodies[1])
			}
		})
	}
}

func TestTheRequestsOwnErrorIsNotRetried(t *testing.T) {
	for _, st := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(http.StatusText(st), func(t *testing.T) {
			forgetKeys()
			a := &accounts{status: map[string]int{"k1": st}}
			s := a.serve(t)
			if got := sendOnce(t, a, s.URL, threeKeys, false); got != st {
				t.Fatalf("status %d, want %d as the vendor said it", got, st)
			}
			if got := a.calls(); !slices.Equal(got, []string{"k1"}) {
				t.Fatalf("asked %v, want [k1] only", got)
			}
		})
	}
}

func TestAKeyThatCannotPayCoolsThenIsProbedAgain(t *testing.T) {
	forgetKeys()
	now := time.Now()
	keyNow = func() time.Time { return now }
	t.Cleanup(func() { keyNow = time.Now })

	a := &accounts{status: map[string]int{"k1": http.StatusPaymentRequired}}
	s := a.serve(t)
	sendOnce(t, a, s.URL, threeKeys, false)

	a.reset()
	sendOnce(t, a, s.URL, threeKeys, false)
	if got := a.calls(); !slices.Equal(got, []string{"k2"}) {
		t.Fatalf("priced request asked %v, want [k2] — k1 is cooling", got)
	}

	a.reset()
	sendOnce(t, a, s.URL, threeKeys, true)
	if got := a.calls(); len(got) == 0 || got[0] != "k1" {
		t.Fatalf("free request asked %v, want k1 first — an account that cannot pay still serves free routes", got)
	}

	a.reset()
	now = now.Add(keyCool + time.Second)
	sendOnce(t, a, s.URL, threeKeys, false)
	if got := a.calls(); len(got) == 0 || got[0] != "k1" {
		t.Fatalf("after the cooldown asked %v, want k1 first — it is probed again", got)
	}
}

func TestARejectedKeyCoolsForEveryRoute(t *testing.T) {
	forgetKeys()
	a := &accounts{status: map[string]int{"k1": http.StatusUnauthorized}}
	s := a.serve(t)
	sendOnce(t, a, s.URL, threeKeys, false)
	a.reset()
	sendOnce(t, a, s.URL, threeKeys, true)
	if got := a.calls(); !slices.Equal(got, []string{"k2"}) {
		t.Fatalf("free request asked %v, want [k2] — a rejected key is out for every route", got)
	}
}

func TestARateLimitedKeyDoesNotCool(t *testing.T) {
	forgetKeys()
	a := &accounts{status: map[string]int{"k1": http.StatusTooManyRequests}}
	s := a.serve(t)
	sendOnce(t, a, s.URL, threeKeys, false)
	a.reset()
	sendOnce(t, a, s.URL, threeKeys, false)
	if got := a.calls(); len(got) == 0 || got[0] != "k1" {
		t.Fatalf("asked %v, want k1 first — a 429 moves one request, it does not bench the account", got)
	}
}

func TestWhenEveryKeyRefusesTheLastRefusalIsTheAnswer(t *testing.T) {
	forgetKeys()
	a := &accounts{status: map[string]int{"k1": 402, "k2": 402, "k3": 402}}
	s := a.serve(t)
	if got := sendOnce(t, a, s.URL, threeKeys, false); got != http.StatusPaymentRequired {
		t.Fatalf("status %d, want the vendor's 402", got)
	}
	if got := a.calls(); !slices.Equal(got, threeKeys) {
		t.Fatalf("asked %v, want every key once", got)
	}
	a.reset()
	if got := sendOnce(t, a, s.URL, threeKeys, false); got != http.StatusPaymentRequired {
		t.Fatalf("status %d with every key cooling, want 402 restated", got)
	}
	if got := a.calls(); len(got) != 0 {
		t.Fatalf("asked %v with every key cooling, want no round trip", got)
	}
}

// Through the real pipe: the first account cannot pay and the second serves;
// and when none can, the caller gets a supply refusal and not a bill.
func TestThePipeServesOnTheNextAccountAndNeverBillsTheCaller(t *testing.T) {
	const paid = "vendor/paid-a"
	const free = "vendor/big:free"
	restore(t, engineFam)
	engineFam.urlKey = "TEST_ENGINE_URL_UNSET"
	engineFam.providerFn = nil
	t.Setenv("OPENROUTER_API_KEY", "k1")
	t.Setenv("OPENROUTER_API_KEY_2", "k2")
	t.Setenv("OPENROUTER_API_KEY_3", "")

	body := []byte(`{"model":"` + paid + `","messages":[{"role":"user","content":"2+2?"}]}`)
	run := func(a *accounts) (*ApiController, []attempt) {
		s := a.serve(t)
		fam := spareFamily(t, s.URL, free, paid)
		c := visit(http.MethodPost, "/v1/chat/completions")
		c.Fiber().Request().SetBody(body)
		return c, c.pipeToFamily(fam, "chat/completions", "openai", paid, body, false, 0, "acme", nil, false, nil, time.Now())
	}

	forgetKeys()
	cooled.forget()
	a := &accounts{status: map[string]int{"k1": http.StatusPaymentRequired}}
	c, out := run(a)
	if out != nil || !strings.Contains(sent(c), `"ok"`) {
		t.Fatalf("attempts=%v sent=%s — k2 should have served", out, sent(c))
	}
	if got := a.calls(); !slices.Equal(got, []string{"k1", "k2"}) {
		t.Fatalf("asked %v, want [k1 k2]", got)
	}

	forgetKeys()
	cooled.forget()
	a = &accounts{status: map[string]int{"k1": http.StatusPaymentRequired, "k2": http.StatusPaymentRequired}}
	_, out = run(a)
	if len(out) != 1 || out[0].status != http.StatusPaymentRequired || out[0].fault != faultProvider {
		t.Fatalf("attempts=%+v, want one provider-side 402", out)
	}
	var ae *apiError
	if err := exhausted(paid, out); !errors.As(err, &ae) || ae.status != http.StatusServiceUnavailable || ae.code == object.CodeInsufficientBalance {
		t.Fatalf("caller answer = %+v, want a 503 supply refusal, never insufficient_balance", ae)
	}
}

// Accounts are asked in the order of what they hold: a priced route skips any with
// creditReserve or less and asks the richest first, and a free route asks every
// account whatever its balance.
func TestKeysGoByTheCreditTheirAccountsHold(t *testing.T) {
	forgetKeys()
	setCredit("k1", -0.21)
	setCredit("k2", -43.50)
	setCredit("k3", 17)
	if got := order(threeKeys, false); !slices.Equal(got, []string{"k3"}) {
		t.Fatalf("priced order %v, want [k3] — the overdrawn accounts are skipped", got)
	}
	got := order(threeKeys, true)
	slices.Sort(got)
	if !slices.Equal(got, threeKeys) {
		t.Fatalf("free order %v, want every key — an account below zero still serves free models", got)
	}

	forgetKeys()
	setCredit("k2", 5)
	setCredit("k3", 12)
	if got := order(threeKeys, false); !slices.Equal(got, []string{"k3", "k2", "k1"}) {
		t.Fatalf("priced order %v, want [k3 k2 k1] — most credit first, the unread account after", got)
	}

	forgetKeys()
	setCredit("k1", 0.40)
	setCredit("k2", 0)
	if got := order(threeKeys, false); !slices.Equal(got, []string{"k3"}) {
		t.Fatalf("priced order %v, want [k3] — an account at or under the reserve is left alone", got)
	}
	if got := order(threeKeys, true); len(got) != 3 {
		t.Fatalf("free order %v, want every key", got)
	}
}

// A priced request never reaches an account the vendor says is overdrawn.
func TestAnOverdrawnAccountIsNeverAskedForAPricedRoute(t *testing.T) {
	forgetKeys()
	setCredit("k1", -0.21)
	setCredit("k2", -43.50)
	setCredit("k3", 17)
	a := &accounts{}
	s := a.serve(t)
	a.reset()
	if st := sendOnce(t, a, s.URL, threeKeys, false); st != http.StatusOK {
		t.Fatalf("status %d", st)
	}
	if got := a.calls(); !slices.Equal(got, []string{"k3"}) {
		t.Fatalf("priced request asked %v, want [k3]", got)
	}
}

// Balances are read from the vendor with each account's own key and filed by key;
// an account whose balance cannot be read is filed as unread.
func TestCreditsAreReadFromTheVendor(t *testing.T) {
	forgetKeys()
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/credits" {
			http.NotFound(w, r)
			return
		}
		switch strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") {
		case "k1":
			_, _ = w.Write([]byte(`{"data":{"total_credits":20,"total_usage":20.21}}`))
		case "k2":
			_, _ = w.Write([]byte(`{"data":{"total_credits":17,"total_usage":0.5}}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(vendor.Close)
	p := &object.Provider{Owner: "admin", Name: "openrouter", Type: "OpenRouter", ProviderUrl: vendor.URL}
	openrouterFam.readCredits(p, threeKeys)

	if c, ok := creditOf("k1"); !ok || c > -0.20 || c < -0.22 {
		t.Fatalf("k1 = %v (read %v), want -0.21", c, ok)
	}
	if c, ok := creditOf("k2"); !ok || c != 16.5 {
		t.Fatalf("k2 = %v (read %v), want 16.5", c, ok)
	}
	if _, ok := creditOf("k3"); ok {
		t.Fatal("k3 was filed from a refused read")
	}
	if got := order(threeKeys, false); !slices.Equal(got, []string{"k2", "k3"}) {
		t.Fatalf("priced order %v, want [k2 k3]", got)
	}
}

// A balance nobody has re-read for three reads is treated as unread, so an account
// that was overdrawn once is asked again after reads start failing.
func TestAnOldBalanceIsTreatedAsUnread(t *testing.T) {
	forgetKeys()
	now := time.Now()
	keyNow = func() time.Time { return now }
	t.Cleanup(func() { keyNow = time.Now })
	setCredit("k1", -1)
	if got := order(threeKeys, false); slices.Contains(got, "k1") {
		t.Fatalf("priced order %v includes the overdrawn k1", got)
	}
	now = now.Add(3*creditEvery + time.Second)
	if got := order(threeKeys, false); !slices.Equal(got, threeKeys) {
		t.Fatalf("priced order %v, want every key once the balance is stale", got)
	}
}

// A key refused 402 on a free route sits out free routes as well.
func TestAKeyRefusedOnAFreeRouteSitsOutFreeRoutes(t *testing.T) {
	forgetKeys()
	a := &accounts{status: map[string]int{"k1": http.StatusPaymentRequired}}
	s := a.serve(t)
	for i := 0; i < 3; i++ {
		sendOnce(t, a, s.URL, threeKeys, true)
	}
	n := 0
	for _, k := range a.calls() {
		if k == "k1" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("k1 asked %d times over three free requests, want once", n)
	}
}

// An upstream HTTP 404 carrying OpenRouter's credit-pool restriction message is an
// account/key pool fault: sendKeyed rotates to the next healthy key and cools the
// restricted key, while a genuine 404 ("model not found") stops on the first key.
func TestCreditPool404RotatesKeysWhileGenuine404Stops(t *testing.T) {
	const (
		creditPoolBody = `{"error":{"message":"No endpoints match your active credit pool restrictions","code":404}}`
		modelNotFound  = `{"error":{"message":"model not found: gpt-99","code":404}}`
	)

	makeServer := func(t *testing.T, bodies map[string]string, sse map[string]bool) (*httptest.Server, *[]string) {
		t.Helper()
		var mu sync.Mutex
		var asked []string
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			_, _ = io.ReadAll(r.Body)
			mu.Lock()
			asked = append(asked, key)
			mu.Unlock()
			if errBody, fail := bodies[key]; fail {
				if sse[key] {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(": OPENROUTER PROCESSING\n\ndata: " + errBody + "\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(errBody))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"gen-1","model":"vendor/paid","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
		}))
		t.Cleanup(s.Close)
		return s, &asked
	}

	t.Run("priced route rotates off restricted key and cools it for priced routes", func(t *testing.T) {
		forgetKeys()
		s, asked := makeServer(t, map[string]string{"k1": creditPoolBody}, nil)
		resp, err := sendKeyed(keyedRequest(t, s.URL), orProvider, nil, "", threeKeys, false, http.DefaultClient.Do)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d, want 200 from k2", resp.StatusCode)
		}
		if !slices.Equal(*asked, []string{"k1", "k2"}) {
			t.Fatalf("asked=%v, want [k1 k2]", *asked)
		}
		if !cooling("k1", false) {
			t.Error("k1 must cool for priced routes after credit pool 404")
		}
		if cooling("k1", true) {
			t.Error("a priced credit pool 404 must not prematurely cool k1 for free routes")
		}
		// Next priced request skips k1 and goes straight to k2.
		*asked = nil
		resp2, err := sendKeyed(keyedRequest(t, s.URL), orProvider, nil, "", threeKeys, false, http.DefaultClient.Do)
		if err != nil {
			t.Fatal(err)
		}
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusOK || !slices.Equal(*asked, []string{"k2"}) {
			t.Fatalf("second priced call: status=%d asked=%v, want 200 [k2]", resp2.StatusCode, *asked)
		}
	})

	t.Run("streamed SSE-in-200 credit pool 404 rotates to next key", func(t *testing.T) {
		forgetKeys()
		s, asked := makeServer(t, map[string]string{"k1": creditPoolBody}, map[string]bool{"k1": true})
		do := func(r *http.Request) (*http.Response, error) {
			resp, err := http.DefaultClient.Do(r)
			if err != nil {
				return nil, err
			}
			return opening(resp), nil
		}
		resp, err := sendKeyed(keyedRequest(t, s.URL), orProvider, nil, "", threeKeys, false, do)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !slices.Equal(*asked, []string{"k1", "k2"}) {
			t.Fatalf("streamed credit pool 404: status=%d asked=%v, want 200 [k1 k2]", resp.StatusCode, *asked)
		}
	})

	t.Run("free route rotates off restricted key without marking free-quota exhausted", func(t *testing.T) {
		forgetKeys()
		s, asked := makeServer(t, map[string]string{"k1": creditPoolBody, "k2": creditPoolBody, "k3": creditPoolBody}, nil)
		resp, err := sendKeyed(keyedRequest(t, s.URL), orProvider, nil, "", threeKeys, true, http.DefaultClient.Do)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(b), "active credit pool restrictions") {
			t.Fatalf("all keys restricted: status=%d body=%s, want last 404 with body restored", resp.StatusCode, b)
		}
		if len(*asked) != 3 {
			t.Fatalf("asked=%v, want all 3 keys tried", *asked)
		}
		if quotaBenched(threeKeys, keyNow()) {
			t.Error("credit pool 404 must not mark quotaBenched (free-model quota)")
		}
		// Subsequent call while all cooling returns synthetic supply 402, not free-quota 429.
		*asked = nil
		resp2, err := sendKeyed(keyedRequest(t, s.URL), orProvider, nil, "", threeKeys, true, http.DefaultClient.Do)
		if err != nil {
			t.Fatal(err)
		}
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusPaymentRequired || len(*asked) != 0 {
			t.Fatalf("all cooling: status=%d asked=%v, want 402 []", resp2.StatusCode, *asked)
		}
	})

	t.Run("genuine model-not-found 404 stops on first key and cools nothing", func(t *testing.T) {
		forgetKeys()
		s, asked := makeServer(t, map[string]string{"k1": modelNotFound}, nil)
		resp, err := sendKeyed(keyedRequest(t, s.URL), orProvider, nil, "", threeKeys, false, http.DefaultClient.Do)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(b), "model not found: gpt-99") {
			t.Fatalf("status=%d body=%s, want 404 model not found", resp.StatusCode, b)
		}
		if !slices.Equal(*asked, []string{"k1"}) {
			t.Fatalf("asked=%v, want [k1] only — genuine 404 must not rotate keys", *asked)
		}
		if cooling("k1", false) || cooling("k1", true) {
			t.Error("genuine 404 must not cool k1")
		}
	})
}

// Through pipeToFamily: an enso-auto upstream 404 with OpenRouter credit pool
// restrictions fails over to the next healthy provider rung (200 OK) rather than
// returning 404 to the caller, whereas a genuine 404 returns 404 directly.
func TestPipeToFamilyFailsOverCreditPool404OnEnsoAuto(t *testing.T) {
	const (
		creditPoolBody = `{"error":{"message":"No endpoints match your active credit pool restrictions","code":404}}`
		modelNotFound  = `{"error":{"message":"model not found: enso-missing","code":404}}`
	)

	t.Run("credit pool 404 on enso-auto fails over to healthy pool rung", func(t *testing.T) {
		restore(t, engineFam)
		engineFam.urlKey = "TEST_ENGINE_URL_UNSET"
		engineFam.providerFn = nil
		t.Setenv("OPENROUTER_API_KEY", "k1")
		t.Setenv("OPENROUTER_API_KEY_2", "")
		t.Setenv("OPENROUTER_API_KEY_3", "")
		forgetKeys()
		cooled.forget()

		healthy := &accounts{}
		healthySrv := healthy.serve(t)
		spareFamily(t, healthySrv.URL, "vendor/big:free")

		restrictedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(creditPoolBody))
		}))
		t.Cleanup(restrictedSrv.Close)

		fam := otherFamily(t, restrictedSrv.URL)
		fam.byID = map[string]zenModel{"enso-auto": {ID: "enso-auto"}}
		fam.ids = []string{"enso-auto"}

		body := []byte(`{"model":"enso-auto","messages":[{"role":"user","content":"hi"}]}`)
		c := visit(http.MethodPost, "/v1/chat/completions")
		c.Fiber().Request().SetBody(body)
		if out := c.pipeToFamily(fam, "chat/completions", "openai", "enso-auto", body, false, 0, "acme", nil, false, nil, time.Now()); out != nil {
			t.Fatalf("attempts=%+v, want failover rung to serve 200 OK", out)
		}
		if st := answered(c); st != http.StatusOK || !strings.Contains(sent(c), `"ok"`) {
			t.Fatalf("status=%d body=%s, want 200 OK from failover rung", st, sent(c))
		}
	})

	t.Run("credit pool 404 with no stand-ins hands provider fault back for route failover", func(t *testing.T) {
		restore(t, engineFam)
		engineFam.urlKey = "TEST_ENGINE_URL_UNSET"
		engineFam.providerFn = nil
		restore(t, freeFamily())
		freeFamily().spares = nil
		freeFamily().loaded = true
		forgetKeys()
		cooled.forget()

		restrictedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(creditPoolBody))
		}))
		t.Cleanup(restrictedSrv.Close)

		fam := otherFamily(t, restrictedSrv.URL)
		fam.byID = map[string]zenModel{"enso-auto": {ID: "enso-auto"}}
		fam.ids = []string{"enso-auto"}

		body := []byte(`{"model":"enso-auto","messages":[{"role":"user","content":"hi"}]}`)
		c := visit(http.MethodPost, "/v1/chat/completions")
		c.Fiber().Request().SetBody(body)
		out := c.pipeToFamily(fam, "chat/completions", "openai", "enso-auto", body, false, 0, "acme", nil, false, nil, time.Now())
		if len(out) != 1 || out[0].fault != faultProvider || out[0].status != http.StatusNotFound {
			t.Fatalf("attempts=%+v, want one faultProvider attempt (not raw 404 written to caller)", out)
		}
		if st := statusOf(exhausted("enso-auto", out)); st != http.StatusServiceUnavailable {
			t.Fatalf("exhausted status=%d, want 503", st)
		}
	})

	t.Run("genuine 404 model not found returns 404 without failover", func(t *testing.T) {
		restore(t, engineFam)
		engineFam.urlKey = "TEST_ENGINE_URL_UNSET"
		engineFam.providerFn = nil
		forgetKeys()
		cooled.forget()

		healthy := &accounts{}
		healthySrv := healthy.serve(t)
		spareFamily(t, healthySrv.URL, "vendor/big:free")

		missingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(modelNotFound))
		}))
		t.Cleanup(missingSrv.Close)

		fam := otherFamily(t, missingSrv.URL)
		fam.byID = map[string]zenModel{"enso-missing": {ID: "enso-missing"}}
		fam.ids = []string{"enso-missing"}

		body := []byte(`{"model":"enso-missing","messages":[{"role":"user","content":"hi"}]}`)
		c := visit(http.MethodPost, "/v1/chat/completions")
		c.Fiber().Request().SetBody(body)
		if out := c.pipeToFamily(fam, "chat/completions", "openai", "enso-missing", body, false, 0, "acme", nil, false, nil, time.Now()); out != nil {
			t.Fatalf("attempts=%+v, want nil (genuine 404 ends the request)", out)
		}
		if st := answered(c); st != http.StatusNotFound || !strings.Contains(sent(c), "model not found") {
			t.Fatalf("status=%d body=%s, want 404 model not found", st, sent(c))
		}
		if len(healthy.calls()) != 0 {
			t.Fatalf("failover pool asked %v on genuine 404, want none", healthy.calls())
		}
	})
}
