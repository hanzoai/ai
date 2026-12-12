package controllers

import (
	"net/http"
	"testing"
	"time"

	iam "hanzo.ai/ai/internal/iam"
)

// A chat answer that generated nothing and delivered nothing bills nothing, whatever
// the prompt measured or the upstream stated; one that generated tokens bills them,
// reasoning included. One rule for streams and whole answers, and embeddings (prompt
// only by nature) are untouched.
func TestEmptyChatAnswerBillsNothing(t *testing.T) {
	byID := withListing(t)
	_ = byID
	debits := captureDebits(t)
	c := visit(http.MethodPost, "/v1/x")
	w := whence{ledger: "acme", ip: c.Fiber().IP(), ctx: c.Context()}
	alice := &iam.User{Owner: "acme", Name: "alice"}
	cost := new(int64(500_000_000))
	for _, tc := range []struct {
		name   string
		t      tokens
		stream bool
		mk     *mark
		billed bool
	}{
		{"empty stream, prompt estimated", tokens{fresh: 2700}, true, &mark{}, false},
		{"empty stream, prompt reported", tokens{fresh: 2700, reported: true}, true, &mark{cost: cost}, false},
		{"stream with reasoning tokens", tokens{fresh: 2700, completion: 8000, reasoning: 8000, reported: true}, true, &mark{}, true},
		{"whole chat answer, nothing generated", tokens{fresh: 2700}, false, &mark{}, false},
	} {
		*debits = (*debits)[:0]
		nano := recordFamilyUsage(w, openrouterFam, "openrouter/auto", "", nil, tc.mk, alice, true, tc.stream, "r", tc.t, serving{}, time.Now(), nil, "success", "")
		if tc.billed && nano == 0 {
			t.Errorf("%s billed nothing", tc.name)
		}
		if !tc.billed && (nano != 0 || (len(*debits) == 1 && (*debits)[0].usd != "0")) {
			t.Errorf("%s billed %d nano, debits %+v; want nothing", tc.name, nano, *debits)
		}
	}
}
