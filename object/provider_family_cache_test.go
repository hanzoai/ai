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

package object

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func withFamilyTestStore(t *testing.T) {
	t.Helper()
	prevAdapter := adapter
	t.Setenv("driverName", "sqlite")
	t.Setenv("dataSourceName", filepath.Join(t.TempDir(), "family_cache.db"))
	InitConfig()
	InvalidateProviderNameCache("")
	t.Cleanup(func() {
		adapter = prevAdapter
		InvalidateProviderNameCache("")
	})
}

func TestFamilyRowCache_PositiveNegativeAndInvalidation(t *testing.T) {
	withFamilyTestStore(t)

	// 1. Negative cache hit: no admin row yet.
	if got := familyRow("openrouter"); got != nil {
		t.Fatalf("expected nil before insert, got %+v", got)
	}
	familyRowCache.RLock()
	entry, ok := familyRowCache.rows["openrouter"]
	familyRowCache.RUnlock()
	if !ok || entry.row != nil {
		t.Fatalf("expected negative cache entry for openrouter, ok=%v entry=%+v", ok, entry)
	}

	// 2. AddProvider immediately invalidates the negative cache entry.
	if _, err := AddProvider(&Provider{
		Owner:       "admin",
		Name:        "openrouter",
		Category:    "Model",
		Type:        "OpenRouter",
		State:       "Active",
		ProviderUrl: "https://or-v1.example",
	}); err != nil {
		t.Fatalf("AddProvider: %v", err)
	}

	got := familyRow("openrouter")
	if got == nil || got.ProviderUrl != "https://or-v1.example" {
		t.Fatalf("after AddProvider: got %+v, want https://or-v1.example", got)
	}

	// Mutating the returned pointer must not corrupt the cached copy.
	got.ProviderUrl = "https://mutated.invalid"
	if again := familyRow("openrouter"); again == nil || again.ProviderUrl != "https://or-v1.example" {
		t.Fatalf("cache mutated through returned pointer: got %+v", again)
	}

	// 3. UpdateProvider immediately invalidates the cached entry (e.g. console disable).
	if _, err := UpdateProvider("admin/openrouter", &Provider{
		Owner:       "admin",
		Name:        "openrouter",
		Category:    "Model",
		Type:        "OpenRouter",
		State:       "Disabled",
		ProviderUrl: "https://or-v2.example",
	}); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}

	got = familyRow("openrouter")
	if got == nil || got.State != "Disabled" || got.ProviderUrl != "https://or-v2.example" {
		t.Fatalf("after UpdateProvider: got %+v, want Disabled / https://or-v2.example", got)
	}
	if p := OpenRouterProvider(); p != nil {
		t.Fatalf("disabled admin row must return nil OpenRouterProvider, got %+v", p)
	}

	// 4. DeleteProvider immediately invalidates the cached entry.
	if ok, err := DeleteProvider(&Provider{Owner: "admin", Name: "openrouter"}); err != nil || !ok {
		t.Fatalf("DeleteProvider: ok=%v err=%v", ok, err)
	}
	if got := familyRow("openrouter"); got != nil {
		t.Fatalf("after DeleteProvider: got %+v, want nil", got)
	}
}

func TestFamilyRowCache_InvalidateProviderNameCacheEvicts(t *testing.T) {
	withFamilyTestStore(t)

	_ = familyRow("zen")
	_ = familyRow("enso")

	InvalidateProviderNameCache("zen")
	familyRowCache.RLock()
	_, hasZen := familyRowCache.rows["zen"]
	_, hasEnso := familyRowCache.rows["enso"]
	familyRowCache.RUnlock()
	if hasZen {
		t.Error("expected zen to be evicted by InvalidateProviderNameCache(\"zen\")")
	}
	if !hasEnso {
		t.Error("expected enso to remain cached")
	}

	InvalidateProviderNameCache("")
	familyRowCache.RLock()
	n := len(familyRowCache.rows)
	familyRowCache.RUnlock()
	if n != 0 {
		t.Errorf("expected empty familyRowCache after flush-all, got %d", n)
	}
}

func TestFamilyRowCache_TTLExpiryAndConcurrentAccess(t *testing.T) {
	withFamilyTestStore(t)
	if _, err := AddProvider(&Provider{
		Owner:       "admin",
		Name:        "zen",
		Category:    "Model",
		Type:        "Zen",
		State:       "Active",
		ProviderUrl: "https://zen.example",
	}); err != nil {
		t.Fatalf("AddProvider: %v", err)
	}

	prevTTL := familyRowTTL
	familyRowTTL = 20 * time.Millisecond
	t.Cleanup(func() { familyRowTTL = prevTTL })

	const goroutines = 32
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for range goroutines {
		go func() {
			defer wg.Done()
			for range 10 {
				p := familyRow("zen")
				if p == nil || p.ProviderUrl != "https://zen.example" {
					t.Errorf("unexpected familyRow: %+v", p)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Wait past TTL and verify cache refreshes cleanly.
	time.Sleep(30 * time.Millisecond)
	p := familyRow("zen")
	if p == nil || p.ProviderUrl != "https://zen.example" {
		t.Fatalf("after TTL expiry: got %+v", p)
	}
}

func BenchmarkFamilyRow_Cached(b *testing.B) {
	prevAdapter := adapter
	b.Setenv("driverName", "sqlite")
	b.Setenv("dataSourceName", filepath.Join(b.TempDir(), "family_bench.db"))
	InitConfig()
	InvalidateProviderNameCache("")
	b.Cleanup(func() {
		adapter = prevAdapter
		InvalidateProviderNameCache("")
	})

	if _, err := AddProvider(&Provider{
		Owner:       "admin",
		Name:        "openrouter",
		Category:    "Model",
		Type:        "OpenRouter",
		State:       "Active",
		ProviderUrl: "https://openrouter.ai/api/v1",
	}); err != nil {
		b.Fatalf("AddProvider: %v", err)
	}

	// Warm once.
	if p := familyRow("openrouter"); p == nil {
		b.Fatal("expected row")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if p := familyRow("openrouter"); p == nil {
			b.Fatal("expected row")
		}
	}
}
