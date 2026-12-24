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
	"fmt"
	"testing"
	"time"

	"hanzo.ai/decimal"
)

// seedBenchmarkFamily populates f with n discovered models and restores its
// prior snapshot when the benchmark finishes.
func seedBenchmarkFamily(b *testing.B, f *modelFamily, n int) {
	b.Helper()
	f.mu.Lock()
	prevIDs, prevByID, prevLoaded, prevAt := f.ids, f.byID, f.loaded, f.fetchedAt
	ids := make([]string, 0, n)
	byID := make(map[string]zenModel, n)
	inPrice := decimal.MustParse("1.0")
	outPrice := decimal.MustParse("2.0")
	for i := range n {
		id := fmt.Sprintf("%s-vendor-%d/model-%03d", f.name, i%10, i)
		ids = append(ids, id)
		byID[id] = zenModel{
			ID:      id,
			Name:    id,
			OwnedBy: f.owner,
			MaxCtx:  128000,
			MaxOut:  8192,
			Outputs: []string{"text"},
			Base:    zenTier{MaxCtx: 128000, In: inPrice, Out: outPrice},
			Tiers:   []zenTier{{MaxCtx: 128000, In: inPrice, Out: outPrice}},
		}
	}
	f.ids = ids
	f.byID = byID
	f.loaded = true
	f.fetchedAt = time.Now()
	f.mu.Unlock()
	b.Cleanup(func() {
		f.mu.Lock()
		f.ids, f.byID, f.loaded, f.fetchedAt = prevIDs, prevByID, prevLoaded, prevAt
		f.mu.Unlock()
	})
}

// BenchmarkModelCatalogBuild_WithStore measures (*modelCatalog).build against a
// live SQLite store and a production-sized (~350-model) catalog with all three
// families configured. This reproduces the live pprof hotspot where
// (*modelCatalog).build -> (*modelFamily).provider -> dbx.SelectQuery.One
// issued thousands of uncached SQL queries per catalog build.
func BenchmarkModelCatalogBuild_WithStore(b *testing.B) {
	withStore(b)
	useCatalog(b, "../conf/models.yaml")
	b.Setenv("ZEN_URL", "http://127.0.0.1:1")
	b.Setenv("ENSO_URL", "http://127.0.0.1:1")
	b.Setenv("OPENROUTER_URL", "http://127.0.0.1:1")
	seedBenchmarkFamily(b, openrouterFam, 320)
	seedBenchmarkFamily(b, zenFam, 15)
	seedBenchmarkFamily(b, ensoFam, 10)

	cfg := GetModelConfig()
	var cat modelCatalog

	// Warm once outside timed loop (also warms GetCachedModelRoutes).
	if got := cat.build(cfg); len(got) < 300 {
		b.Fatalf("catalog too small: %d", len(got))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := cat.build(cfg); len(got) == 0 {
			b.Fatal("empty catalog")
		}
	}
}

// BenchmarkListAvailableModels_WithStore measures steady-state /v1/models
// cache hits when a real SQLite store is attached and all families are active.
func BenchmarkListAvailableModels_WithStore(b *testing.B) {
	withStore(b)
	useCatalog(b, "../conf/models.yaml")
	b.Setenv("ZEN_URL", "http://127.0.0.1:1")
	b.Setenv("ENSO_URL", "http://127.0.0.1:1")
	b.Setenv("OPENROUTER_URL", "http://127.0.0.1:1")
	seedBenchmarkFamily(b, openrouterFam, 320)
	seedBenchmarkFamily(b, zenFam, 15)
	seedBenchmarkFamily(b, ensoFam, 10)

	if got := listAvailableModels(); len(got) < 300 {
		b.Fatalf("catalog too small: %d", len(got))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := listAvailableModels(); len(got) == 0 {
			b.Fatal("empty catalog")
		}
	}
}
