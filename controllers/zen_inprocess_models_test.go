package controllers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/ai/object"
)

func TestZenFamilyRefreshUsesInProcessModelsHook(t *testing.T) {
	prev := Zen
	t.Cleanup(func() { Zen = prev })

	Zen = &RoutingHost{
		Models: func(_ context.Context) ([]byte, error) {
			return []byte(`{"object":"list","paid":true,"data":[{"id":"zen7","object":"model","owned_by":"zenlm","context_length":1048576},{"id":"zen7-coder","object":"model","owned_by":"zenlm","context_length":1048576},{"id":"zen7-mini","object":"model","owned_by":"zenlm","context_length":1048576}]}`), nil
		},
	}

	if err := zenFam.refresh(); err != nil {
		t.Fatalf("zenFam.refresh() with in-process Zen.Models failed: %v", err)
	}
	for _, id := range []string{"zen7", "zen7-coder", "zen7-mini"} {
		if _, ok := zenFam.lookup(id); !ok {
			t.Fatalf("expected %q in zenFam snapshot after in-process refresh", id)
		}
	}
	if !zenFam.open() {
		t.Fatalf("expected zenFam.open() == true from in-process paid:true snapshot")
	}
}

func TestOpenRouterListAtSkipsEgressAuthForPublicGet(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-5"}]}`))
	}))
	defer srv.Close()

	p := &object.Provider{ProviderUrl: srv.URL, ClientSecret: "sk-should-not-trigger-relay"}
	body, err := openrouterFam.listAt(context.Background(), p, "/v1/models")
	if err != nil {
		t.Fatalf("openrouterFam.listAt failed: %v", err)
	}
	if len(body) == 0 {
		t.Fatal("expected non-empty catalog body")
	}
	if gotAuth != "" {
		t.Fatalf("expected public OpenRouter GET /v1/models without Authorization header, got %q", gotAuth)
	}
}
