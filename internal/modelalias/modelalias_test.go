package modelalias

import (
	"strings"
	"testing"
)

// Tests using these fixtures run serially because the resolver uses a package catalog.
func useTestModelFamilies(t *testing.T, entries ...familyVersion) {
	t.Helper()
	originalGenerated, originalFamilies, originalAliases := generatedFamilies, families, aliases
	t.Cleanup(func() { generatedFamilies, families, aliases = originalGenerated, originalFamilies, originalAliases })
	generatedFamilies = entries
	families, aliases = deriveAliases()
}

func TestResolve(t *testing.T) {
	useTestModelFamilies(t,
		familyVersion{family: "gpt", provider: "openai", version: "1", native: "gpt-fixture"},
		familyVersion{family: "fable", provider: "anthropic", version: "1", native: "claude-fixture-fable"},
		familyVersion{family: "deepseek-flash", provider: "diffusion", version: "1", native: "diffusion/fixture-deepseek"},
	)
	t.Setenv("HOME", t.TempDir())
	tests := []struct {
		selection Selection
		harness   string
		effort    string
	}{
		{Selection{Name: "gpt"}, "codex", "high"},
		{Selection{Name: "fable"}, "claude", "high"},
		{Selection{Name: "flash"}, "agy", "medium"},
		{Selection{Name: "pro"}, "agy", "high"},
		{Selection{Name: "pro", Effort: "low", EffortPresent: true}, "agy", "low"},
		{Selection{Name: "deepseek-flash"}, "pi", ""},
		{Selection{Name: "flash", Version: "3.7", VersionPresent: true, Effort: "low", EffortPresent: true}, "agy", "low"},
		{Selection{Name: "gemini-model-low"}, "agy", "low"},
		{Selection{Name: "pi/diffusion/deepseek-4.1-flash"}, "pi", ""},
		{Selection{Name: "pi/diffusion/glm-5.3"}, "pi", ""},
		{Selection{Name: "pi/diffusion/glm-5.3-flash"}, "pi", ""},
	}
	for _, test := range tests {
		got, err := Resolve(test.selection)
		if err != nil {
			t.Fatal(err)
		}
		if got.Harness != test.harness || got.Effort != test.effort {
			t.Fatalf("Resolve(%+v) = %+v", test.selection, got)
		}
		if strings.HasPrefix(test.selection.Name, "pi/diffusion/") && (got.Provider != "diffusion" || got.Model != strings.TrimPrefix(test.selection.Name, "pi/")) {
			t.Fatalf("Pi route = %+v, want provider diffusion and native model %q", got, strings.TrimPrefix(test.selection.Name, "pi/"))
		}
	}
}

func TestResolveRejectsInvalidSelections(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tests := []struct {
		selection Selection
		want      string
	}{
		{Selection{Name: ""}, "nonblank"},
		{Selection{Name: "flash", VersionPresent: true}, "version must be a nonblank"},
		{Selection{Name: "flash", Version: "9", VersionPresent: true}, "does not support version"},
		{Selection{Name: "mystery"}, "cannot determine provider"},
		{Selection{Name: "fable", Effort: "ultra", EffortPresent: true}, "unsupported model effort"},
		{Selection{Name: "gemini-model-low", Effort: "high", EffortPresent: true}, "fixes effort"},
		{Selection{Name: "pi/diffusion/"}, "expected pi/diffusion/<model-id>"},
		{Selection{Name: "pi/diffusion//bad"}, "expected pi/diffusion/<model-id>"},
		{Selection{Name: "pi/diffusion/deepseek-4.1-flash", Version: "1", VersionPresent: true}, "cannot also declare version"},
	}
	for _, test := range tests {
		_, err := Resolve(test.selection)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("Resolve(%+v) error = %v, want %q", test.selection, err, test.want)
		}
	}
}

func TestFamilyAliasIsNewestGeneratedVersion(t *testing.T) {
	useTestModelFamilies(t,
		familyVersion{family: "sol", provider: "openai", version: "1.2", native: "gpt-fixture-older"},
		familyVersion{family: "sol", provider: "openai", version: "1.10", native: "gpt-fixture-newer"},
	)
	t.Setenv("HOME", t.TempDir())
	latest, err := Resolve(Selection{Name: "sol"})
	if err != nil || latest.Version != "1.10" || latest.Model != "gpt-fixture-newer" {
		t.Fatalf("Resolve(sol) = %+v, %v", latest, err)
	}
	pinned, err := Resolve(Selection{Name: "sol", Version: "1.2", VersionPresent: true})
	if err != nil || pinned.Version != "1.2" || pinned.Model != "gpt-fixture-older" {
		t.Fatalf("Resolve(sol, version 1.2) = %+v, %v", pinned, err)
	}
}

func TestNewerVersionComparesNumerically(t *testing.T) {
	if !newerVersion("5.10", "5.9") || !newerVersion("5.5", "5") || newerVersion("5", "5.5") || newerVersion("6", "6") {
		t.Fatal("versions do not compare as dotted numbers")
	}
}
