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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Regression test for hanzo-inc/site#179: production's cloud-api-models
// ConfigMap declares kai, hanzo/kai, typesafe/jev-1.13, and ~typesafe/jev-latest
// without inline pricing blocks, relying on live pricing refresh. Before live
// pricing lands (or on any replica where the refresh fails/has not completed),
// AND even after live pricing lands for hanzo/kai (because /v1/pricing/models
// names the entry "kai" with owned_by "hanzo"), /v1/models previously emitted
// pricing: null. Every decision model must carry its canonical pricing on both
// full /v1/models and filtered /v1/models?id=... listings.
func TestListModels_KaiAndHanzoKaiAlwaysHavePricing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.yaml")
	const slimProdCatalog = `version: 1
default_pricing:
  input_per_million: 1.0
  output_per_million: 4.0
models:
  "kai":
    provider: kai
    upstream: kai
    owned_by: hanzo
    outputs: [decision]
    name: Kai 1.7
    description: Hanzo's decision model, which answers typed questions at /v1/decisions rather than a chat turn.
  "hanzo/kai":
    provider: kai
    upstream: kai
    owned_by: hanzo
    outputs: [decision]
    name: Kai 2.0
    description: Hanzo's decision model, which answers typed questions at /v1/decisions rather than a chat turn.
  "kai-2":
    provider: kai
    upstream: kai
    owned_by: hanzo
    outputs: [decision]
    name: Kai 2.0
    description: Kai 2.0 (UltraBERT + confidence-gated Zen7 causal backbone), answering typed questions at /v1/decisions rather than a chat turn.
  "typesafe/jev-1.13":
    provider: kai
    upstream: typesafe/jev-1.13
    owned_by: typesafe
    outputs: [decision]
    name: Jev 1.13
  "~typesafe/jev-latest":
    provider: kai
    upstream: "~typesafe/jev-latest"
    owned_by: typesafe
    outputs: [decision]
    name: Jev
`
	if err := os.WriteFile(path, []byte(slimProdCatalog), 0o600); err != nil {
		t.Fatal(err)
	}
	useCatalog(t, path)

	want := map[string]float64{
		"kai":                  0.021,
		"kai-2":                0.021,
		"hanzo/kai":            0.021,
		"typesafe/jev-1.13":    0.042,
		"~typesafe/jev-latest": 0.042,
	}

	raw, err := modelListing(nil, nil)
	if err != nil {
		t.Fatalf("modelListing(nil, nil): %v", err)
	}
	var env modelList
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal /v1/models: %v", err)
	}

	seen := map[string]bool{}
	for _, m := range env.Data {
		seen[m.ID] = true
		expectedIn, ok := want[m.ID]
		if !ok {
			continue
		}
		if m.Pricing == nil {
			t.Fatalf("/v1/models row %q has nil pricing; want input_per_million=%v", m.ID, expectedIn)
		}
		if m.Pricing.InputPerMillion != expectedIn || m.Pricing.OutputPerMillion != 0 {
			t.Fatalf("/v1/models row %q pricing = %+v, want input=%v output=0", m.ID, m.Pricing, expectedIn)
		}
	}
	for id := range want {
		if !seen[id] {
			t.Fatalf("/v1/models missing expected row %q", id)
		}
	}

	// Filtered /v1/models?id=kai and /v1/models?id=hanzo/kai must also carry pricing.
	for _, id := range []string{"kai", "hanzo/kai"} {
		body, err := modelListing(nil, []string{id})
		if err != nil {
			t.Fatalf("modelListing(nil, [%s]): %v", id, err)
		}
		var single modelList
		if err := json.Unmarshal(body, &single); err != nil {
			t.Fatalf("unmarshal /v1/models?id=%s: %v", id, err)
		}
		if len(single.Data) != 1 || single.Data[0].Pricing == nil || single.Data[0].Pricing.InputPerMillion != 0.021 {
			t.Fatalf("/v1/models?id=%s = %s, want 1 row with input_per_million=0.021", id, string(body))
		}
	}
}

// Live pricing updates for "kai" (owned_by: "hanzo") from /v1/pricing/models
// must propagate to both "kai" and "hanzo/kai" on /v1/models.
func TestFetchLivePricing_PropagatesToCanonicalSlugAndUpstreamRoute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/pricing/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"kai","owned_by":"hanzo","pricing":{"input":0.025,"output":0}}]}`))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "models.yaml")
	catalog := `version: 1
services:
  pricing_url: ` + srv.URL + `
models:
  "kai":
    provider: kai
    upstream: kai
    owned_by: hanzo
    outputs: [decision]
  "hanzo/kai":
    provider: kai
    upstream: kai
    owned_by: hanzo
    outputs: [decision]
`
	if err := os.WriteFile(path, []byte(catalog), 0o600); err != nil {
		t.Fatal(err)
	}
	useCatalog(t, path)

	cfg := GetModelConfig()
	if !cfg.fetchLivePricing() {
		t.Fatal("fetchLivePricing() = false, want true")
	}

	for _, id := range []string{"kai", "hanzo/kai"} {
		p, ok := getModelPriceForOrgOK(id, "")
		if !ok || p.InputPerMillion != 0.025 || p.OutputPerMillion != 0 {
			t.Fatalf("getModelPriceForOrgOK(%q) = (%+v, %v), want (0.025/0, true)", id, p, ok)
		}
	}

	models := listAvailableModels()
	for _, id := range []string{"kai", "hanzo/kai"} {
		i := slices.IndexFunc(models, func(m modelInfo) bool { return m.ID == id })
		if i < 0 || models[i].Pricing == nil || models[i].Pricing.InputPerMillion != 0.025 {
			t.Fatalf("/v1/models row %q after live refresh = %+v, want input_per_million=0.025", id, models)
		}
	}
}

// Every token-priced model (chat, embedding, decision — including kai) listed by
// /v1/models from the shipped conf/models.yaml must carry non-nil pricing.
func TestListModels_ShippedCatalogEveryTokenModelHasPricing(t *testing.T) {
	useCatalog(t, "../conf/models.yaml")
	models := listAvailableModels()
	if len(models) == 0 {
		t.Fatal("shipped catalog listed zero models")
	}
	foundKai := false
	for _, m := range models {
		if m.ID == "kai" {
			foundKai = true
		}
		// Per-unit media models (audio/image/video) have their own unit rate tables,
		// not per-token pricing blocks.
		if slices.Contains(m.Outputs, "audio") || slices.Contains(m.Outputs, "transcript") || slices.Contains(m.Outputs, "speech") ||
			imagePricePerImageCents[m.ID] > 0 || videoPricePerVideoCents[m.ID] > 0 {
			continue
		}
		if m.Pricing == nil {
			t.Errorf("/v1/models shipped catalog row %q has nil pricing", m.ID)
		}
	}
	if !foundKai {
		t.Fatal("shipped catalog /v1/models missing kai")
	}
}
