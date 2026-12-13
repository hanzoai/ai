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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/ai/object"
	"hanzo.ai/decimal"
)

func TestDeterministicProviderPriority_NvidiaFreeOpenRouterOther(t *testing.T) {
	cooled.forget()
	t.Cleanup(cooled.forget)

	// Route lists paid "do-ai" first, then paid "fireworks", then free OpenRouter, then NVIDIA.
	// Deterministic routing must reorder to: nvidia -> openrouter (:free) -> other authorized.
	r := &modelRoute{
		providerName:  "do-ai",
		upstreamModel: "meta-llama/llama-3.3-70b-instruct",
		fallbacks: []modelRouteFallback{
			{providerName: "fireworks", upstreamModel: "accounts/fireworks/models/llama-v3p3-70b-instruct"},
			{providerName: "openrouter", upstreamModel: "meta-llama/llama-3.3-70b-instruct:free"},
			{providerName: "nvidia", upstreamModel: "meta/llama-3.3-70b-instruct"},
		},
	}

	got := planCandidates("acme", r, nil, false, CandidateOptions{})
	want := []string{"nvidia", "openrouter", "do-ai"}
	if !slices.Equal(names(got), want) {
		t.Fatalf("priority order = %v, want %v (NVIDIA -> free OpenRouter -> other authorized)", names(got), want)
	}

	// Verify KindsFree puts ours (NVIDIA) ahead of free (OpenRouter).
	if KindsFree != "ours,free" {
		t.Fatalf("KindsFree = %q, want %q", KindsFree, "ours,free")
	}
}

func TestProviderFiltering_CompatibilityHealthPrivacyCustomerOverride(t *testing.T) {
	cooled.forget()
	t.Cleanup(cooled.forget)

	baseRoute := &modelRoute{
		providerName:  "do-ai",
		upstreamModel: "llama-3.3-70b",
		fallbacks: []modelRouteFallback{
			{providerName: "openrouter", upstreamModel: "meta-llama/llama-3.3-70b:free"},
			{providerName: "nvidia", upstreamModel: "nvidia/nemotron-3.5-bolt-e4b"},
			{providerName: "fireworks", upstreamModel: "accounts/fw/llama"},
		},
	}

	t.Run("skip incompatible text-only nvidia on vision request", func(t *testing.T) {
		got := planCandidates("acme", baseRoute, nil, false, CandidateOptions{
			RequiresVision: true,
		})
		if slices.Contains(names(got), "nvidia") {
			t.Fatalf("vision request should skip text-only nvidia candidate, got %v", names(got))
		}
		if len(got) < 2 || got[0].provider != "openrouter" || got[1].provider != "do-ai" {
			t.Fatalf("expected free OpenRouter first after skipping incompatible nvidia, got %v", names(got))
		}
	})

	t.Run("skip unavailable nvidia and promote free openrouter", func(t *testing.T) {
		got := planCandidates("acme", baseRoute, nil, false, CandidateOptions{
			AvailableFn: func(c candidate) bool { return c.provider != "nvidia" },
		})
		want := []string{"openrouter", "do-ai", "fireworks"}
		if !slices.Equal(names(got), want) {
			t.Fatalf("unavailable nvidia order = %v, want %v", names(got), want)
		}
	})

	t.Run("skip free openrouter on privacy ZDR policy violation", func(t *testing.T) {
		got := planCandidates("acme", baseRoute, nil, false, CandidateOptions{
			DenyDataCollection: true,
		})
		if slices.Contains(names(got), "openrouter") {
			t.Fatalf("ZDR/privacy policy must skip free OpenRouter data-collection route, got %v", names(got))
		}
		want := []string{"nvidia", "do-ai", "fireworks"}
		if !slices.Equal(names(got), want) {
			t.Fatalf("privacy-filtered order = %v, want %v", names(got), want)
		}
	})

	t.Run("respect explicit customer configuration override", func(t *testing.T) {
		got := planCandidates("acme", baseRoute, nil, false, CandidateOptions{
			CustomerPreferredProviders: []string{"fireworks"},
		})
		if len(got) == 0 || got[0].provider != "fireworks" {
			t.Fatalf("customer override fireworks not prioritized first, got %v", names(got))
		}
		// Remaining providers still follow deterministic NVIDIA -> free OpenRouter order.
		want := []string{"fireworks", "nvidia", "openrouter"}
		if !slices.Equal(names(got), want) {
			t.Fatalf("customer override order = %v, want %v", names(got), want)
		}
	})
}

func TestZeroAnthropicInDefaultRoutingAndFallbacks(t *testing.T) {
	cooled.forget()
	t.Cleanup(cooled.forget)

	// Even when NVIDIA and OpenRouter both refused in prior, Anthropic in a default
	// fallback chain MUST NEVER be routed unless customer explicitly requested/configured it.
	r := &modelRoute{
		providerName:  "do-ai",
		upstreamModel: "gpt-4o",
		fallbacks: []modelRouteFallback{
			{providerName: "nvidia", upstreamModel: "nvidia/nemotron-3-ultra-550b-a55b"},
			{providerName: "openrouter", upstreamModel: "meta-llama/llama-3.3-70b:free"},
			{providerName: "anthropic", upstreamModel: "claude-sonnet-4-6"},
			{providerName: "fireworks", upstreamModel: "accounts/fw/gpt-oss-120b"},
		},
	}

	prior := []attempt{
		{provider: "nvidia"},
		{provider: "openrouter"},
	}
	got := candidates("acme", r, prior, false)
	for _, c := range got {
		if isAnthropicProvider(c.provider) || isAnthropicModel(c.upstream) {
			t.Fatalf("default fallback emitted Anthropic candidate %+v after NVIDIA+OpenRouter failure", c)
		}
	}
	if !slices.Equal(names(got), []string{"do-ai", "fireworks"}) {
		t.Fatalf("got %v, want [do-ai fireworks]", names(got))
	}

	// Explicit customer configuration allows Anthropic.
	explicit := planCandidates("acme", r, prior, false, CandidateOptions{AllowAnthropic: true})
	if !slices.Contains(names(explicit), "anthropic") {
		t.Fatalf("explicitly configured Anthropic was unexpectedly filtered: %v", names(explicit))
	}

	// Explicit customer model request (route.providerName == "anthropic") is allowed.
	explicitModel := &modelRoute{providerName: "anthropic", upstreamModel: "claude-opus-4"}
	if mGot := candidates("acme", explicitModel, nil, false); len(mGot) != 1 || mGot[0].provider != "anthropic" {
		t.Fatalf("explicit Anthropic model request got %v, want [anthropic]", names(mGot))
	}

	// Auto-routing routable() rejects Claude/Anthropic by default, admits only via explicit allowlist.
	for _, claudeID := range []string{"claude-opus-4-8", "claude-sonnet-4-6", "claude-haiku-4-5", "anthropic/claude-opus-4"} {
		if routable(claudeID, nil) {
			t.Fatalf("routable(%q, nil) = true, want false", claudeID)
		}
		if !routable(claudeID, map[string]bool{claudeID: true}) {
			t.Fatalf("routable(%q, explicit allowlist) = false, want true", claudeID)
		}
	}

	// Shipped conf/models.yaml router.prefer has zero Anthropic/Claude.
	mc := &ModelConfig{routes: map[string]modelRoute{}, pricing: map[string]modelPrice{}}
	if err := mc.loadFromFile(filepath.Join("..", "conf", "models.yaml")); err != nil {
		t.Fatalf("load conf/models.yaml: %v", err)
	}
	prefer, _ := mc.ConfRouterPolicy()
	for task, list := range prefer {
		for _, m := range list {
			if isAnthropicModel(m) {
				t.Fatalf("conf/models.yaml router.prefer[%q] contains Anthropic model %q", task, m)
			}
		}
	}

	// Default judge panel has zero Anthropic/Claude.
	if isAnthropicModel(object.JudgeModelsDefault) || strings.Contains(strings.ToLower(object.JudgeModelsDefault), "claude") || strings.Contains(strings.ToLower(object.JudgeModelsDefault), "anthropic") {
		t.Fatalf("JudgeModelsDefault = %q, must contain zero Anthropic/Claude", object.JudgeModelsDefault)
	}
}

func TestFreeRoutes_NvidiaThenFreeOpenRouterThenEngine(t *testing.T) {
	restore(t, nvidiaFam)
	restore(t, openrouterFam)
	restore(t, engineFam)

	nvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"nvidia/nemotron-3-ultra-550b-a55b"},{"id":"anthropic/claude-leak"}]}`))
	}))
	defer nvSrv.Close()

	nvidiaFam.providerFn = func() *object.Provider {
		return &object.Provider{Owner: "admin", Name: "nvidia", Category: "Model", Type: "Nvidia", State: "Active", ProviderUrl: nvSrv.URL}
	}
	nvidiaFam.spares = []string{"nvidia/nemotron-3-ultra-550b-a55b"}
	nvidiaFam.loaded, nvidiaFam.fetchedAt = true, time.Now()

	openrouterFam.spares = []string{"meta-llama/llama-3.3-70b:free"}
	openrouterFam.loaded, openrouterFam.fetchedAt = true, time.Now()

	t.Setenv("TEST_ENGINE_URL", "http://engine.invalid")
	engineFam.urlKey = "TEST_ENGINE_URL"

	got := freeRoutes()
	if len(got) != 3 {
		t.Fatalf("freeRoutes len = %d, want 3 (nvidia, openrouter:free, engine)", len(got))
	}
	if got[0].fam != nvidiaFam || got[1].fam != openrouterFam || got[2].fam != engineFam {
		t.Fatalf("freeRoutes order = [%s, %s, %s], want [nvidia, openrouter, engine]",
			got[0].fam.name, got[1].fam.name, got[2].fam.name)
	}

	// Verify collectionDeny (privacy) omits OpenRouter free pool while preserving NVIDIA & engine.
	orWithTerms := openrouterFam
	orWithTerms.byID = map[string]zenModel{"zen-strict": {ID: "zen-strict", Base: zenTier{In: decimal.MustParse("1"), Out: decimal.MustParse("2")}}}
	strict := standIn(orWithTerms, "zen-strict")
	for _, s := range strict {
		if s.fam == openrouterFam {
			t.Fatalf("collectionDeny leaked borrowed OpenRouter free route: %+v", s)
		}
	}
	if len(strict) == 0 || strict[0].fam != nvidiaFam {
		t.Fatalf("collectionDeny standIn = %+v, want nvidia first", strict)
	}
}

func TestEventDrivenConfigReload_NoPollingChurn(t *testing.T) {
	t.Run("StartRouterJudge reloads immediately on cache invalidation event", func(t *testing.T) {
		var calls atomic.Int32
		prevLoad, prevCfg, prevSig := loadJudgeConfig, judgeCfg.Load(), lastJudgeSig
		loadJudgeConfig = func() object.JudgeConfig {
			n := calls.Add(1)
			if n == 1 {
				return object.JudgeConfig{Enabled: true, Models: "gpt-4o-mini", Sample: 0.1}
			}
			return object.JudgeConfig{Enabled: true, Models: "llama-3.1-8b,gemma-3-31b", Sample: 0.5}
		}
		defer func() {
			StopRouterJudge()
			loadJudgeConfig, lastJudgeSig = prevLoad, prevSig
			judgeCfg.Store(prevCfg)
		}()

		StartRouterJudge()
		if got := judgeCfg.Load(); got == nil || !slices.Equal(got.models, []string{"gpt-4o-mini"}) {
			t.Fatalf("initial judgeCfg = %+v, want [gpt-4o-mini]", got)
		}

		// Broadcast org_settings invalidation — updates deterministically without waiting 60s ticker.
		object.NotifyCacheInvalidation("org_settings")

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if got := judgeCfg.Load(); got != nil && slices.Equal(got.models, []string{"llama-3.1-8b", "gemma-3-31b"}) && got.sample == 0.5 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("judgeCfg never reloaded on event: %+v (calls=%d)", judgeCfg.Load(), calls.Load())
	})

	t.Run("ModelConfig reloads YAML immediately on model_config event", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "models.yaml")
		var fetchCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetchCount.Add(1)
			_, _ = w.Write([]byte(`{"models":[{"name":"test-model","pricing":{"input":0.1,"output":0.2}}]}`))
		}))
		defer srv.Close()

		yaml1 := `
services:
  pricing_url: ` + srv.URL + `
features:
  live_mode: true
models:
  test-model:
    provider: nvidia
    upstream: nvidia/test-1
`
		if err := os.WriteFile(cfgPath, []byte(yaml1), 0o600); err != nil {
			t.Fatal(err)
		}

		prevGlobal := globalModelConfig
		defer func() { globalModelConfig = prevGlobal }()

		mc := &ModelConfig{
			routes:     map[string]modelRoute{},
			pricing:    map[string]modelPrice{},
			pricingTTL: time.Hour,
			refreshCh:  make(chan struct{}, 1),
			stopCh:     make(chan struct{}),
		}
		if err := mc.loadFromFile(cfgPath); err != nil {
			t.Fatal(err)
		}
		mc.configPath = cfgPath
		mc.unregHook = object.RegisterCacheInvalidationHook("model_config", mc.NotifyRefresh)
		defer mc.Stop()
		go mc.backgroundRefresh()

		// Wait for initial boot fetch (exactly 1 fetch, then idle without ticker churn).
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && fetchCount.Load() == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		if fetchCount.Load() != 1 {
			t.Fatalf("initial fetchCount = %d, want 1", fetchCount.Load())
		}

		yaml2 := `
services:
  pricing_url: ` + srv.URL + `
features:
  live_mode: true
models:
  test-model:
    provider: nvidia
    upstream: nvidia/test-2
`
		if err := os.WriteFile(cfgPath, []byte(yaml2), 0o600); err != nil {
			t.Fatal(err)
		}
		object.NotifyCacheInvalidation("model_config")

		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if r := mc.ResolveRoute("test-model"); r != nil && r.upstreamModel == "nvidia/test-2" && fetchCount.Load() >= 2 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("ModelConfig did not reload on event (route=%+v fetches=%d)", mc.ResolveRoute("test-model"), fetchCount.Load())
	})
}
