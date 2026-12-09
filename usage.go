package gimbal

import (
	"maps"
	"slices"

	harness "github.com/tylergannon/agent-harness-go"
)

type Tokens = harness.Tokens
type Usage = harness.Usage

// add sums one usage into another, field by field, as OpenCode's
// SessionUsage.add does.
func addUsage(u *Usage, other Usage) {
	u.Cost += other.Cost
	u.Tokens.Input += other.Tokens.Input
	u.Tokens.Output += other.Tokens.Output
	u.Tokens.Reasoning += other.Tokens.Reasoning
	u.Tokens.Cache.Read += other.Tokens.Cache.Read
	u.Tokens.Cache.Write += other.Tokens.Cache.Write
}

// ModelUsage is what one model spent, under its name. The run log carries a
// turn's usage as one entry per model: the type grammar the log's schema is
// generated from has no map shape.
type ModelUsage struct {
	Model  string  `json:"model"`
	Cost   float64 `json:"cost"`
	Tokens Tokens  `json:"tokens"`
}

// modelUsage is one turn's report as the run log carries it, ordered by
// model name so one turn always records the same way.
func modelUsage(report map[string]Usage) []ModelUsage {
	out := make([]ModelUsage, 0, len(report))
	for _, model := range slices.Sorted(maps.Keys(report)) {
		out = append(out, ModelUsage{Model: model, Cost: report[model].Cost, Tokens: report[model].Tokens})
	}
	return out
}
