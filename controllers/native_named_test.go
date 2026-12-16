// Copyright 2026 Hanzo AI Inc. All Rights Reserved.

package controllers

import "testing"

// Anthropic's own API is asked for a model only when the caller named a Claude model: no
// router id, no Enso tier, no model the free pool or NVIDIA serves and no request that
// named nothing is a model of its maker.
func TestOnlyANamedClaudeModelIsTheMakersModel(t *testing.T) {
	for _, model := range []string{
		"", "enso", "enso-auto", "hanzo/enso", "enso-flash", "enso-pro", "enso-max", "enso-ultra",
		"hanzo/zen", "zen6", "zen-coder",
		"nvidia/nemotron-3-ultra-550b-a55b", "nvidia/nemotron-3-ultra-550b-a55b:free",
		"mistralai/mistral-large-4-1t-a52b", "google/gemini-4-argon", "openai/gpt-6.1-sol", "moonshotai/kimi-k3.1-pro",
		"anthropic/claude-opus-5:free",
	} {
		if id, ok := anthropicNative.spelled(model); ok {
			t.Errorf("%q is asked of Anthropic as %q", model, id)
		}
	}
	for model, want := range map[string]string{
		"anthropic/claude-opus-5":    "claude-opus-5",
		"anthropic/claude-haiku-5.5": "claude-haiku-5-5",
	} {
		if id, ok := anthropicNative.spelled(model); !ok || id != want {
			t.Errorf("%q is %q, %v; want %q", model, id, ok, want)
		}
	}
}
