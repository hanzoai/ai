package routers

import (
	"net/http"
	"testing"
)

func TestEveryV1AnswerCarriesARequestID(t *testing.T) {
	p := ask(http.MethodPost, "/v1/chat/completions").through(RequestIDFilter, limited)
	if len(p.replied("X-Request-Id")) < 8 {
		t.Fatalf("no request id on a chat refusal: %q", p.replied("X-Request-Id"))
	}
	p = ask(http.MethodPost, "/v1/chat/completions").with("X-Request-Id", "mine-1").through(RequestIDFilter, limited)
	if p.replied("X-Request-Id") != "mine-1" {
		t.Fatalf("caller id not kept: %q", p.replied("X-Request-Id"))
	}
	p = ask(http.MethodGet, "/healthz").through(RequestIDFilter, limited)
	if p.replied("X-Request-Id") != "" {
		t.Fatalf("non-/v1 path got an id")
	}
}
