package routers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/ai/object"
	fiber "zap-proto.io/fiber/v3"
	"zap-proto.io/zip"
)

// A key IAM does not answer for is not a key that is nobody's: with no earlier
// answer a paid request is refused to be tried again, nothing is held about the
// key, and an earlier answer is kept through the fault.
func TestAKeyIAMDoesNotAnswerFor(t *testing.T) {
	const key, unknown = "sk-live-abcdefgh12345678", "sk-live-nosuchkey1234567"
	var down atomic.Bool
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Query().Get("accessKey") == key:
			_, _ = w.Write([]byte(`{"status":"ok","data":{"owner":"acme","name":"alice"}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"error","code":"key_unknown","msg":"no such key"}`))
		}
	}))
	t.Cleanup(iam.Close)
	t.Setenv("IAM_URL", iam.URL)
	t.Setenv("IAM_CLIENT_ID", "hanzo-ai")
	t.Setenv("IAM_CLIENT_SECRET", "secret")
	billing(t)
	object.SetBalanceReader(func(context.Context, string, string, string) (int64, error) { return 0, nil })
	t.Cleanup(func() { object.SetBalanceReader(nil) })
	paid := func(token string) probe {
		return ask(http.MethodPost, "/v1/chat/completions").body([]byte(`{"model":"anthropic/claude-opus-5.5"}`)).with("Authorization", "Bearer "+token).through(BalanceGateFilter)
	}
	held := func(token string) (string, bool) {
		s, _, _, ok := balanceGate.getUserKeyCached(token, "")
		return s, ok
	}

	down.Store(true)
	p := paid(key)
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if p.status() != http.StatusServiceUnavailable || p.replied("Retry-After") == "" {
		t.Errorf("IAM silent: %d Retry-After %q", p.status(), p.replied("Retry-After"))
	}
	if err := json.Unmarshal([]byte(p.said()), &body); err != nil || body.Error.Code != "temporarily_unavailable" {
		t.Errorf("IAM silent: %s %v", p.said(), err)
	}
	if _, ok := held(key); ok {
		t.Error("a lookup nobody answered was held")
	}

	// Answered again, the wallet decides.
	down.Store(false)
	if p := paid(key); p.status() != http.StatusPaymentRequired {
		t.Errorf("IAM back, empty wallet: %d %s", p.status(), p.said())
	}
	// A key IAM refuses is the controller's to refuse, as before.
	if p := paid(unknown); p.status() != http.StatusOK {
		t.Errorf("unknown key: %d %s", p.status(), p.said())
	}
	if s, ok := held(unknown); !ok || s != "" {
		t.Errorf("unknown key held as %q %v", s, ok)
	}

	// A stale answer whose re-check goes unanswered stays.
	// (A key the resolver itself holds no answer about: it remembers one a minute.)
	const earlier = "sk-live-earlierkey123456"
	balanceGate.setUserKeyCache(earlier, "", "acme", "acme", "acme/alice")
	id := userKeyCacheKey(earlier, "")
	age := func() time.Time {
		balanceGate.userKeyMu.Lock()
		defer balanceGate.userKeyMu.Unlock()
		e := balanceGate.userKeyCache[id]
		e.fetchedAt = time.Now().Add(-userKeyCacheTTL - time.Second)
		return e.fetchedAt
	}
	stale := age()
	down.Store(true)
	balanceGate.recheckUserKey(earlier, "")
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		balanceGate.inflightMu.Lock()
		_, running := balanceGate.inflight["\x00"+id]
		balanceGate.inflightMu.Unlock()
		if !running {
			break
		}
	}
	balanceGate.userKeyMu.RLock()
	entry := *balanceGate.userKeyCache[id]
	balanceGate.userKeyMu.RUnlock()
	if entry.subject == "" || !entry.fetchedAt.Equal(stale) {
		t.Errorf("after an unanswered re-check: %+v", entry)
	}
}

// A request waits for IAM once, however many filters want to know who is asking,
// and not for long.
func TestASilentIAMIsWaitedForOnce(t *testing.T) {
	var asked atomic.Int32
	release := make(chan struct{})
	iam := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		asked.Add(1)
		<-release
	}))
	t.Cleanup(iam.Close)
	t.Cleanup(func() { close(release) })
	t.Setenv("IAM_URL", iam.URL)
	t.Setenv("IAM_CLIENT_ID", "hanzo-ai")
	t.Setenv("IAM_CLIENT_SECRET", "secret")
	billing(t)

	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Use(zip.H(RateLimitFilter))
	app.Use(zip.H(BalanceGateFilter))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"anthropic/claude-opus-5.5"}`))
	req.Header.Set("Authorization", "Bearer sk-live-silentiam12345678")
	start := time.Now()
	resp, err := app.Fiber().Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); resp.StatusCode != http.StatusServiceUnavailable || asked.Load() != 1 || waited > 5*time.Second {
		t.Errorf("answered %d after %v, having asked %d time(s)", resp.StatusCode, waited, asked.Load())
	}
}

// A key the host already found it could not check is not asked about again, on a
// paid model or a free one.
func TestAKeyTheHostCouldNotCheckIsNotAskedAbout(t *testing.T) {
	var asked atomic.Int32
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"status":"ok","data":{"owner":"acme","name":"alice"}}`))
	}))
	t.Cleanup(iam.Close)
	t.Setenv("IAM_URL", iam.URL)
	t.Setenv("IAM_CLIENT_ID", "hanzo-ai")
	t.Setenv("IAM_CLIENT_SECRET", "secret")
	billing(t)
	object.SetUnchecked(func(*zip.Ctx) bool { return true })
	t.Cleanup(func() { object.SetUnchecked(nil) })
	balanceGate.setUserKeyCache("sk-live-hostheld12345678", "", "acme", "acme", "acme/alice")

	for _, key := range []string{"sk-live-hostsaid12345678", "sk-live-hostheld12345678"} {
		for _, model := range []string{"anthropic/claude-opus-5.5", "no-such-model"} {
			p := ask(http.MethodPost, "/v1/chat/completions").body([]byte(`{"model":"`+model+`"}`)).
				with("Authorization", "Bearer "+key).through(RateLimitFilter, BalanceGateFilter)
			if p.status() != http.StatusServiceUnavailable || p.replied("Retry-After") == "" {
				t.Errorf("%s %s: %d %s", key, model, p.status(), p.said())
			}
		}
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("IAM was asked %d time(s)", n)
	}
}
