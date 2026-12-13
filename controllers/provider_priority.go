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
	"sort"
	"strings"

	"hanzo.ai/ai/object"
)

const (
	rankCustomerOverride = -1
	rankNvidia           = 0
	rankFreeOpenRouter   = 1
	rankOtherProvider    = 2
)

// CandidateOptions configures deterministic provider filtering and priority
// ordering for a single routing decision.
type CandidateOptions struct {
	AllowAnthropic             bool
	DenyDataCollection         bool
	RequiresVision             bool
	CustomerPreferredProviders []string
	CompatibleFn               func(candidate) bool
	AvailableFn                func(candidate) bool
	PrivacyAllowedFn           func(candidate) bool
}

var (
	providerAvailableHook func(org, provider string) bool
	orgPrivacyDenyHook    func(org string) bool
	orgPreferredOrderHook func(org string) []string
)

// isAnthropicProvider reports whether name identifies Anthropic as a vendor.
func isAnthropicProvider(name string) bool {
	s := strings.ToLower(strings.TrimSpace(name))
	return s == "anthropic" ||
		s == "claude" ||
		strings.HasPrefix(s, "anthropic-") ||
		strings.HasPrefix(s, "byo-anthropic")
}

// isAnthropicModel reports whether id names an Anthropic / Claude model.
func isAnthropicModel(id string) bool {
	s := strings.ToLower(strings.TrimSpace(id))
	return s == "anthropic" ||
		s == "claude" ||
		strings.HasPrefix(s, "claude-") ||
		strings.HasPrefix(s, "anthropic/") ||
		strings.HasPrefix(s, "anthropic-")
}

// isNvidiaProvider reports whether name identifies NVIDIA inference endpoints.
func isNvidiaProvider(name string) bool {
	s := strings.ToLower(strings.TrimSpace(name))
	return s == "nvidia" || strings.HasPrefix(s, "nvidia-") || strings.HasPrefix(s, "nvidia/")
}

// isOpenRouterProvider reports whether name identifies OpenRouter.
func isOpenRouterProvider(name string) bool {
	return strings.ToLower(strings.TrimSpace(name)) == "openrouter"
}

// isFreeOpenRouterModel reports whether upstream is a zero-cost OpenRouter route.
func isFreeOpenRouterModel(upstream string) bool {
	s := strings.ToLower(strings.TrimSpace(upstream))
	if s == "" {
		return false
	}
	if strings.HasSuffix(s, ":free") {
		return true
	}
	if fam := freeFamily(); fam != nil && fam.free(s) {
		return true
	}
	return false
}

func isAnthropicRoute(route *modelRoute) bool {
	if route == nil {
		return false
	}
	return isAnthropicProvider(route.providerName) || isAnthropicModel(route.upstreamModel)
}

func customerConfiguredAnthropic(org string) bool {
	if org != "" && (ownRow(org, "anthropic") || ownRow(org, "byo-anthropic")) {
		return true
	}
	if org != "" {
		for id := range effectiveRouterEnabledModels(org) {
			if isAnthropicModel(id) {
				return true
			}
		}
	}
	return false
}

func isTextOnlyUpstream(provider, upstream string) bool {
	if !isNvidiaProvider(provider) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(upstream)) {
	case "nvidia/nemotron-3.5-bolt-e4b",
		"nvidia/nemotron-3.5-lightning-30b-a3b",
		"nvidia/nemotron-3-ultra-550b-a55b",
		"nvidia/llama-3.1-nemotron-70b-instruct",
		"meta/llama-3.3-70b-instruct":
		return true
	}
	return false
}

// providerPriorityRank enforces deterministic priority:
// NVIDIA (0) -> free OpenRouter (1) -> other authorized providers (2).
func providerPriorityRank(provider, upstream string) int {
	if isNvidiaProvider(provider) {
		return rankNvidia
	}
	if isOpenRouterProvider(provider) && isFreeOpenRouterModel(upstream) {
		return rankFreeOpenRouter
	}
	return rankOtherProvider
}

func filterNonAnthropicList(models []string) []string {
	if len(models) == 0 {
		return models
	}
	out := make([]string, 0, len(models))
	for _, m := range models {
		if isAnthropicModel(m) {
			continue
		}
		out = append(out, m)
	}
	return out
}

func filterNonAnthropicPrefer(prefer map[string][]string) map[string][]string {
	if len(prefer) == 0 {
		return prefer
	}
	out := make(map[string][]string, len(prefer))
	for k, list := range prefer {
		out[k] = filterNonAnthropicList(list)
	}
	return out
}

func defaultCandidateOptions(org string, route *modelRoute) CandidateOptions {
	opts := CandidateOptions{
		AllowAnthropic: isAnthropicRoute(route) || customerConfiguredAnthropic(org),
	}
	if orgPrivacyDenyHook != nil && orgPrivacyDenyHook(org) {
		opts.DenyDataCollection = true
	}
	if orgPreferredOrderHook != nil {
		opts.CustomerPreferredProviders = orgPreferredOrderHook(org)
	}
	if route != nil {
		opts.RequiresVision = route.vision
	}
	return opts
}

func providerLiveAvailable(org string, c candidate, opts CandidateOptions) bool {
	if opts.AvailableFn != nil && !opts.AvailableFn(c) {
		return false
	}
	if providerAvailableHook != nil && !providerAvailableHook(org, c.provider) {
		return false
	}
	if row, err := object.GetModelProviderByNameForOrg(org, c.provider); err == nil && row != nil {
		return object.ModelProviderUsable(row)
	}
	return true
}

func providerPrivacyAllowed(c candidate, opts CandidateOptions) bool {
	if opts.DenyDataCollection && isOpenRouterProvider(c.provider) && isFreeOpenRouterModel(c.upstream) {
		return false
	}
	if opts.PrivacyAllowedFn != nil && !opts.PrivacyAllowedFn(c) {
		return false
	}
	return true
}

func providerCompatible(c candidate, opts CandidateOptions) bool {
	if strings.TrimSpace(c.provider) == "" || strings.TrimSpace(c.upstream) == "" {
		return false
	}
	if opts.RequiresVision && isTextOnlyUpstream(c.provider, c.upstream) {
		return false
	}
	if opts.CompatibleFn != nil && !opts.CompatibleFn(c) {
		return false
	}
	return true
}

// planCandidates gathers, filters, and deterministically ranks provider
// candidates for route under NVIDIA -> free OpenRouter -> other authorized
// providers, gating Anthropic strictly on explicit customer request/config.
func planCandidates(org string, route *modelRoute, prior []attempt, free bool, opts CandidateOptions) []candidate {
	if route == nil {
		return nil
	}
	refused := make(map[string]bool, len(prior))
	for _, a := range prior {
		refused[a.provider] = true
	}

	customerRank := make(map[string]int, len(opts.CustomerPreferredProviders))
	for i, p := range opts.CustomerPreferredProviders {
		key := strings.ToLower(strings.TrimSpace(p))
		if key != "" {
			if _, exists := customerRank[key]; !exists {
				customerRank[key] = i
			}
		}
	}

	type ranked struct {
		cand     candidate
		cooling  bool
		custPos  int
		tierRank int
		seq      int
	}

	var items []ranked
	seen := make(map[string]bool)
	seq := 0
	add := func(provider, upstream string) {
		if provider == "" || refused[provider] {
			return
		}
		key := strings.ToLower(strings.TrimSpace(provider)) + "\x00" + strings.ToLower(strings.TrimSpace(upstream))
		if seen[key] {
			return
		}
		seen[key] = true

		c := candidate{provider: provider, upstream: upstream}
		if !opts.AllowAnthropic && (isAnthropicProvider(provider) || isAnthropicModel(upstream)) {
			return
		}
		if !providerCompatible(c, opts) {
			return
		}
		if !providerLiveAvailable(org, c, opts) {
			return
		}
		if !providerPrivacyAllowed(c, opts) {
			return
		}

		custPos := len(customerRank) + 1
		tier := providerPriorityRank(provider, upstream)
		if pos, ok := customerRank[strings.ToLower(strings.TrimSpace(provider))]; ok {
			custPos = pos
			tier = rankCustomerOverride
		}
		items = append(items, ranked{
			cand:     c,
			cooling:  cooled.cooling(credential{org, provider}),
			custPos:  custPos,
			tierRank: tier,
			seq:      seq,
		})
		seq++
	}

	if !free || (!FreeOnly() && ownRow(org, route.providerName)) || isNvidiaProvider(route.providerName) {
		add(route.providerName, route.upstreamModel)
	}
	for _, fb := range route.fallbacks {
		if !free || isNvidiaProvider(fb.providerName) || (isOpenRouterProvider(fb.providerName) && isFreeOpenRouterModel(fb.upstreamModel)) {
			add(fb.providerName, fb.upstreamModel)
		}
	}
	for _, c := range openrouterTail(route, free) {
		add(c.provider, c.upstream)
	}

	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.cooling != b.cooling {
			return !a.cooling
		}
		if a.tierRank != b.tierRank {
			return a.tierRank < b.tierRank
		}
		if a.tierRank == rankCustomerOverride && a.custPos != b.custPos {
			return a.custPos < b.custPos
		}
		return a.seq < b.seq
	})

	queue := make([]candidate, 0, min(len(items), maxProviders))
	for i := 0; i < len(items) && i < maxProviders; i++ {
		queue = append(queue, items[i].cand)
	}
	return queue
}
