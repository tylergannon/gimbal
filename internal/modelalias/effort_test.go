package modelalias

import (
	"slices"
	"testing"
)

func TestExplicitEffortUsesKnownModelSupport(t *testing.T) {
	useTestModelFamilies(t,
		familyVersion{family: "haiku", provider: "anthropic", version: "4.5", native: "fixture-haiku"},
		familyVersion{family: "sonnet", provider: "anthropic", version: "4.5", native: "fixture-sonnet-old"},
		familyVersion{family: "sonnet", provider: "anthropic", version: "4.6", native: "fixture-sonnet-new"},
		familyVersion{family: "opus", provider: "anthropic", version: "4.6", native: "fixture-opus"},
		familyVersion{family: "fable", provider: "anthropic", version: "5.1", native: "fixture-fable"},
		familyVersion{family: "luna", provider: "openai", version: "5.6", native: "fixture-luna"},
		familyVersion{family: "glm", provider: "diffusion", version: "5.3", native: "diffusion/fixture-glm"},
	)
	for _, tc := range []struct {
		harness, model, effort string
		supported              bool
	}{
		{"claude", "fixture-haiku", "high", false},
		{"claude", "fixture-sonnet-old", "high", false},
		{"claude", "fixture-sonnet-new", "max", true},
		{"claude", "fixture-opus", "xhigh", false},
		{"claude", "fixture-fable", "xhigh", true},
		{"claude", "claude-unverified-9", "high", false},
		{"codex", "fixture-luna", "high", true},
		{"codex", "unknown-model", "high", false},
		{"agy", "gemini-3.8-flash-low", "high", false},
		{"agy", "gemini-3.8-flash-low", "low", true},
		{"pi", "diffusion/fixture-glm", "high", false},
	} {
		if got := slices.Contains(Efforts(tc.harness, tc.model), tc.effort); got != tc.supported {
			t.Errorf("%s/%s/%s: %v", tc.harness, tc.model, tc.effort, got)
		}
	}
}
