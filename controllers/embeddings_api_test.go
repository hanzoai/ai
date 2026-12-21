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

package controllers

import (
	"encoding/json"
	"math"
	"slices"
	"testing"

	"hanzo.ai/ai/object"
	"hanzo.ai/ai/upstream"
)

// TestEndpoint asserts the single per-provider endpoint map produces the right
// URL for every API path, chat included — one map, and every OpenAI-compatible
// surface is built by varying the path alone.
func TestEndpoint(t *testing.T) {
	cases := []struct {
		name     string
		provider object.Provider
		apiPath  string
		wantURL  string
	}{
		// chat
		{"openai-chat", object.Provider{Type: "OpenAI", ProviderUrl: "https://api.openai.com/v1", ClientSecret: "k"}, "chat/completions", "https://api.openai.com/v1/chat/completions"},
		{"openai-no-url-chat", object.Provider{Type: "OpenAI", ClientSecret: "k"}, "chat/completions", "https://api.openai.com/v1/chat/completions"},
		{"fireworks-chat", object.Provider{Type: "Fireworks", ClientSecret: "k"}, "chat/completions", "https://api.fireworks.ai/inference/v1/chat/completions"},
		{"grok-chat", object.Provider{Type: "Grok", ClientSecret: "k"}, "chat/completions", "https://api.x.ai/v1/chat/completions"},
		{"openrouter-chat", object.Provider{Type: "OpenRouter", ClientSecret: "k"}, "chat/completions", "https://openrouter.ai/api/v1/chat/completions"},
		{"moonshot-chat", object.Provider{Type: "Moonshot", ClientSecret: "k"}, "chat/completions", "https://api.moonshot.cn/v1/chat/completions"},
		{"gemini-chat", object.Provider{Type: "Gemini", ClientSecret: "k"}, "chat/completions", "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions"},
		{"azure-chat", object.Provider{Type: "Azure", ProviderUrl: "https://x.openai.azure.com", SubType: "dep1", ClientSecret: "k"}, "chat/completions", "https://x.openai.azure.com/openai/deployments/dep1/chat/completions?api-version=2024-02-01"},
		{"do-chat", object.Provider{Type: "DigitalOcean", ProviderUrl: "https://inference.do-ai.run/v1", ClientSecret: "k"}, "chat/completions", "https://inference.do-ai.run/v1/chat/completions"},
		{"local-no-v1-chat", object.Provider{Type: "Local", ProviderUrl: "http://host:11434", ClientSecret: "k"}, "chat/completions", "http://host:11434/v1/chat/completions"},

		// embeddings
		{"openai-embed", object.Provider{Type: "OpenAI", ProviderUrl: "https://api.openai.com/v1", ClientSecret: "k"}, "embeddings", "https://api.openai.com/v1/embeddings"},
		{"fireworks-embed", object.Provider{Type: "Fireworks", ClientSecret: "k"}, "embeddings", "https://api.fireworks.ai/inference/v1/embeddings"},
		{"do-embed", object.Provider{Type: "DigitalOcean", ProviderUrl: "https://inference.do-ai.run/v1", ClientSecret: "k"}, "embeddings", "https://inference.do-ai.run/v1/embeddings"},
		{"azure-embed", object.Provider{Type: "Azure", ProviderUrl: "https://x.openai.azure.com", SubType: "embdep", ClientSecret: "k"}, "embeddings", "https://x.openai.azure.com/openai/deployments/embdep/embeddings?api-version=2024-02-01"},
		{"jina-embed", object.Provider{Type: "Jina", ClientSecret: "k"}, "embeddings", "https://api.jina.ai/v1/embeddings"},

		// rerank
		{"jina-rerank", object.Provider{Type: "Jina", ClientSecret: "k"}, "rerank", "https://api.jina.ai/v1/rerank"},
		{"cohere-rerank", object.Provider{Type: "Cohere", ClientSecret: "k"}, "rerank", "https://api.cohere.com/v1/rerank"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.provider
			if got := upstream.Endpoint(&p, tc.apiPath); got != tc.wantURL {
				t.Fatalf("url = %q, want %q", got, tc.wantURL)
			}
		})
	}
}

// TestSetJSONModel rewrites the model field and preserves every other field.
func TestSetJSONModel(t *testing.T) {
	in := []byte(`{"model":"text-embedding-3-small","input":["a","b"],"encoding_format":"float","dimensions":256}`)
	out, err := setJSONModel(in, "text-embedding-3-large")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if m["model"] != "text-embedding-3-large" {
		t.Fatalf("model = %v, want text-embedding-3-large", m["model"])
	}
	if m["encoding_format"] != "float" {
		t.Fatalf("encoding_format not preserved: %v", m["encoding_format"])
	}
	if m["dimensions"].(float64) != 256 {
		t.Fatalf("dimensions not preserved: %v", m["dimensions"])
	}
	input, ok := m["input"].([]any)
	if !ok || len(input) != 2 || input[0] != "a" {
		t.Fatalf("input not preserved: %v", m["input"])
	}
}

// TestCoerceDocText accepts both bare strings and {text} objects.
func TestCoerceDocText(t *testing.T) {
	if got := coerceDocText(json.RawMessage(`"hello"`)); got != "hello" {
		t.Fatalf("string doc = %q", got)
	}
	if got := coerceDocText(json.RawMessage(`{"text":"world"}`)); got != "world" {
		t.Fatalf("object doc = %q", got)
	}
}

// TestIsNativeRerankProvider gates which providers are proxied vs synthesized.
func TestIsNativeRerankProvider(t *testing.T) {
	for _, ty := range []string{"Jina", "Cohere", "Voyage"} {
		if !isNativeRerankProvider(ty) {
			t.Fatalf("%s should be a native rerank provider", ty)
		}
	}
	for _, ty := range []string{"OpenAI", "DigitalOcean", "Fireworks", ""} {
		if isNativeRerankProvider(ty) {
			t.Fatalf("%s should NOT be a native rerank provider", ty)
		}
	}
}

// TestCosineSimilarity checks identity, orthogonality, and the undefined cases.
func TestCosineSimilarity(t *testing.T) {
	if s := cosineSimilarity([]float64{1, 0}, []float64{1, 0}); math.Abs(s-1) > 1e-9 {
		t.Fatalf("identical vectors cosine = %v, want 1", s)
	}
	if s := cosineSimilarity([]float64{1, 0}, []float64{0, 1}); math.Abs(s) > 1e-9 {
		t.Fatalf("orthogonal vectors cosine = %v, want 0", s)
	}
	if s := cosineSimilarity([]float64{1, 2, 3}, []float64{1, 2}); s != 0 {
		t.Fatalf("mismatched length cosine = %v, want 0", s)
	}
	if s := cosineSimilarity([]float64{0, 0}, []float64{1, 1}); s != 0 {
		t.Fatalf("zero vector cosine = %v, want 0", s)
	}
}

// TestRankByCosine ranks documents by similarity to the query, most-similar
// first, preserving original document indices.
func TestRankByCosine(t *testing.T) {
	query := []float64{1, 0}
	docs := [][]float64{
		{0, 1},     // index 0 — orthogonal (score 0)
		{1, 0},     // index 1 — identical (score 1)
		{0.7, 0.7}, // index 2 — 45° (score ~0.707)
	}
	ranked := rankByCosine(query, docs)
	if len(ranked) != 3 {
		t.Fatalf("ranked len = %d", len(ranked))
	}
	if ranked[0].Index != 1 {
		t.Fatalf("top doc index = %d, want 1", ranked[0].Index)
	}
	if ranked[1].Index != 2 {
		t.Fatalf("second doc index = %d, want 2", ranked[1].Index)
	}
	if ranked[2].Index != 0 {
		t.Fatalf("third doc index = %d, want 0", ranked[2].Index)
	}
	// Scores must be in descending order.
	if !(ranked[0].Score >= ranked[1].Score && ranked[1].Score >= ranked[2].Score) {
		t.Fatalf("scores not descending: %+v", ranked)
	}
}

// TestBgeM3AliasAndZenEmbedding2Routing verifies both BGE-M3 (canonical id and
// HuggingFace repo alias) and zen-embedding-2 (discovered via the Zen family
// catalog) resolve cleanly for /v1/embeddings with Matryoshka dimensions intact.
func TestBgeM3AliasAndZenEmbedding2Routing(t *testing.T) {
	// 1. Static route & pricing for BAAI/bge-m3 alias alongside bge-m3.
	for _, id := range []string{"bge-m3", "BAAI/bge-m3", "baai/bge-m3"} {
		r := resolveModelRoute(id)
		if r == nil {
			t.Fatalf("resolveModelRoute(%q) = nil", id)
		}
		if r.providerName != "do-ai" || r.upstreamModel != "bge-m3" {
			t.Errorf("resolveModelRoute(%q) = {%q, %q}, want {do-ai, bge-m3}", id, r.providerName, r.upstreamModel)
		}
	}
	if r := resolveModelRoute("BAAI/bge-m3"); !r.hidden {
		t.Errorf("BAAI/bge-m3 alias should be hidden from /v1/models")
	}

	// 2. YAML catalog resolves BAAI/bge-m3 at $0.02/1M input and keeps it hidden.
	useCatalog(t, "../conf/models.yaml")
	cfg := GetModelConfig()
	if r := cfg.ResolveRoute("BAAI/bge-m3"); r == nil || r.providerName != "do-ai" || r.upstreamModel != "bge-m3" || !r.hidden {
		t.Fatalf("YAML ResolveRoute(BAAI/bge-m3) = %+v", r)
	}
	if p := cfg.GetPrice("BAAI/bge-m3"); p.InputPerMillion != 0.02 || p.OutputPerMillion != 0 {
		t.Fatalf("YAML price(BAAI/bge-m3) = %+v, want {0.02, 0}", p)
	}
	for _, m := range cfg.ListModels() {
		if m.ID == "baai/bge-m3" {
			t.Errorf("hidden alias baai/bge-m3 leaked into ListModels")
		}
	}

	// 3. zen-embedding-2 advertised by the Zen family lists on /v1/embeddings,
	// resolves to the Zen family, and preserves Matryoshka `dimensions`.
	withFamily(t, zenFam, `{"data":[
		{"id":"zen-embedding-2","owned_by":"zenlm","mode":"embedding","context_window":8192,"pricing":{"input":"0.01","output":"0"}}
	]}`)
	byID := indexModels(listAvailableModels())
	ze2, ok := byID["zen-embedding-2"]
	if !ok {
		t.Fatal("zen-embedding-2 missing from /v1/models when served by zen family")
	}
	if ze2.Endpoint != "/v1/embeddings" || !slices.Equal(ze2.Outputs, []string{"embeddings"}) {
		t.Errorf("zen-embedding-2 catalog entry wrong: endpoint=%q outputs=%v", ze2.Endpoint, ze2.Outputs)
	}
	if r := resolveModelRoute("zen-embedding-2"); r == nil || r.providerName != zenFam.name {
		t.Fatalf("resolveModelRoute(zen-embedding-2) = %+v, want provider %q", r, zenFam.name)
	}
	body := decoded(t, familyBody([]byte(`{"model":"zen-embedding-2","input":"hello","dimensions":256,"encoding_format":"float"}`), "embeddings", 0))
	if string(body["dimensions"]) != "256" || string(body["encoding_format"]) != `"float"` {
		t.Errorf("familyBody dropped embedding fields: %+v", body)
	}
}
