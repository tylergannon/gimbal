package modelalias

import (
	"strings"
	"testing"

	"github.com/tylergannon/agent-harness-go/modelcatalog"
)

func TestResolve(t *testing.T) {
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

func TestFamilyAliasMatchesHarnessCatalog(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	latest, ok := modelcatalog.Family("sol", "")
	got, err := Resolve(Selection{Name: "sol"})
	if !ok || err != nil || got.Version != latest.Version || got.Model != latest.ID {
		t.Fatalf("Resolve(sol) = %+v, %v; Harness = %+v", got, err, latest)
	}
	for _, member := range modelcatalog.Members("sol") {
		pinned, err := Resolve(Selection{Name: "sol", Version: member.Version, VersionPresent: true})
		if err != nil || pinned.Version != member.Version || pinned.Model != member.ID {
			t.Fatalf("Resolve(sol, version %s) = %+v, %v; Harness = %+v", member.Version, pinned, err, member)
		}
	}
}
