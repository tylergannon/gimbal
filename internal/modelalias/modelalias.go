// Package modelalias resolves CLI model names to provider-native model IDs
// and the Gimbal harness that serves them.
package modelalias

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tylergannon/agent-harness-go/modelcatalog"
)

type Selection struct {
	Name           string
	Version        string
	VersionPresent bool
	Effort         string
	EffortPresent  bool
}

type ResolvedSelection struct {
	Name     string
	Version  string
	Model    string
	Effort   string
	Provider string
	Harness  string
}

type model struct {
	alias, provider, native, version, effort string
}

var families, aliases = sharedAliases()

func sharedAliases() (map[string]map[string]model, map[string]model) {
	families := map[string]map[string]model{}
	aliases := map[string]model{}
	for _, name := range modelcatalog.Families() {
		latest, _ := modelcatalog.Family(name, "")
		aliases[name] = gimbalModel(latest)
		members := map[string]model{}
		for _, member := range modelcatalog.Members(name) {
			entry := gimbalModel(member)
			members[member.Version] = entry
			if member.Provider != "agy" {
				aliases[name+"-"+member.Version] = entry
			}
		}
		families[name] = members
	}
	return families, aliases
}

func gimbalModel(m modelcatalog.Model) model {
	effort := "high"
	switch m.Provider {
	case "pi":
		effort = ""
	case "agy":
		effort = nativeEffort(m.ID)
	}
	return model{alias: m.Family, provider: catalogProviders[m.Provider], native: m.ID, version: m.Version, effort: effort}
}

var catalogProviders = map[string]string{"codex": "openai", "claude": "anthropic", "agy": "gemini", "pi": "diffusion"}

// Newest lists the effective default model of each family, grouped by
// harness. Families that share a native model list it once.
func Newest() (map[string][]string, error) {
	overrides, err := configuredAliases()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(families))
	for name := range families {
		names = append(names, name)
	}
	slices.Sort(names)
	listed := map[string]bool{}
	newest := map[string][]string{}
	for _, name := range names {
		entry := aliases[name]
		if override, ok := overrides[name]; ok {
			entry = override
		}
		if listed[entry.native] {
			continue
		}
		listed[entry.native] = true
		harness := harnesses[entry.provider]
		newest[harness] = append(newest[harness], entry.native)
	}
	return newest, nil
}

var harnesses = map[string]string{"openai": "codex", "anthropic": "claude", "gemini": "agy", "diffusion": "pi"}

func Resolve(selection Selection) (ResolvedSelection, error) {
	var override model
	if _, family := families[selection.Name]; family && !selection.VersionPresent {
		overrides, err := configuredAliases()
		if err != nil {
			return ResolvedSelection{}, err
		}
		override = overrides[selection.Name]
	}
	return resolve(selection, override)
}

func resolve(selection Selection, override model) (ResolvedSelection, error) {
	if strings.TrimSpace(selection.Name) == "" {
		return ResolvedSelection{}, fmt.Errorf("model name must be a nonblank string")
	}
	if selection.Name != strings.TrimSpace(selection.Name) {
		return ResolvedSelection{}, fmt.Errorf("model name %q must not have surrounding whitespace", selection.Name)
	}
	if selection.VersionPresent && strings.TrimSpace(selection.Version) == "" {
		return ResolvedSelection{}, fmt.Errorf("model version must be a nonblank string")
	}
	if selection.VersionPresent && selection.Version != strings.TrimSpace(selection.Version) {
		return ResolvedSelection{}, fmt.Errorf("model version %q must not have surrounding whitespace", selection.Version)
	}
	if selection.EffortPresent && !validEffort(selection.Effort) {
		return ResolvedSelection{}, fmt.Errorf("unsupported model effort %q; expected low, medium, high, xhigh, or max", selection.Effort)
	}

	entry, known := aliases[selection.Name]
	if override.native != "" {
		entry = override
	}
	if after, ok := strings.CutPrefix(selection.Name, "pi/diffusion/"); ok {
		if after == "" || strings.HasPrefix(after, "/") || strings.HasSuffix(after, "/") || strings.Contains(after, "//") {
			return ResolvedSelection{}, fmt.Errorf("invalid Pi model name %q; expected pi/diffusion/<model-id>", selection.Name)
		}
		if selection.VersionPresent {
			return ResolvedSelection{}, fmt.Errorf("pi model name %q already selects a model and cannot also declare version", selection.Name)
		}
		entry = model{alias: selection.Name, provider: "diffusion", native: "diffusion/" + after}
		known = true
	}
	if selection.VersionPresent {
		if _, isFamily := families[selection.Name]; known && !isFamily {
			return ResolvedSelection{}, fmt.Errorf("model name %q already selects a version and cannot also declare version", selection.Name)
		}
		versions, ok := families[selection.Name]
		if !ok {
			if providerForNative(selection.Name) != "" {
				return ResolvedSelection{}, fmt.Errorf("provider-native model name %q already selects a version and cannot also declare version", selection.Name)
			}
			return ResolvedSelection{}, fmt.Errorf("model name %q does not support a separate version", selection.Name)
		}
		entry, ok = versions[selection.Version]
		if !ok {
			return ResolvedSelection{}, fmt.Errorf("model %q does not support version %q", selection.Name, selection.Version)
		}
	} else if !known {
		provider := providerForNative(selection.Name)
		if provider == "" {
			return ResolvedSelection{}, fmt.Errorf("cannot determine provider for model name %q", selection.Name)
		}
		entry = model{alias: selection.Name, provider: provider, native: selection.Name, effort: "high"}
	}

	effort := entry.effort
	fixedEffort := ""
	if entry.provider != "diffusion" {
		fixedEffort = nativeEffort(entry.native)
	}
	if fixedEffort != "" {
		effort = fixedEffort
	}
	if selection.EffortPresent {
		if fixedEffort != "" && fixedEffort != selection.Effort {
			if _, family := families[selection.Name]; !family || entry.provider != "gemini" {
				return ResolvedSelection{}, fmt.Errorf("model name %q fixes effort at %q and conflicts with explicit effort %q", selection.Name, fixedEffort, selection.Effort)
			}
			entry.native = strings.TrimSuffix(entry.native, "-"+fixedEffort) + "-" + selection.Effort
		}
		effort = selection.Effort
	}
	return ResolvedSelection{
		Name: selection.Name, Version: entry.version, Model: entry.native, Effort: effort,
		Provider: entry.provider, Harness: harnesses[entry.provider],
	}, nil
}

func validEffort(value string) bool {
	return value == "low" || value == "medium" || value == "high" || value == "xhigh" || value == "max"
}

func nativeEffort(value string) string {
	if strings.HasPrefix(value, "gemini-") {
		for _, effort := range []string{"low", "medium", "high"} {
			if strings.HasSuffix(value, "-"+effort) {
				return effort
			}
		}
	}
	return ""
}

func providerForNative(value string) string {
	switch {
	case strings.HasPrefix(value, "claude-"):
		return "anthropic"
	case strings.HasPrefix(value, "gemini-"):
		return "gemini"
	case strings.HasPrefix(value, "gpt-"), strings.HasPrefix(value, "o1"), strings.HasPrefix(value, "o3"), strings.HasPrefix(value, "o4"):
		return "openai"
	default:
		return ""
	}
}
