package gimbal

import harness "github.com/tylergannon/agent-harness-go"

// HarnessAdapter is the native session contract used by a workflow model binding.
type HarnessAdapter = harness.Adapter

// TurnResult is the validated native turn result.
type TurnResult = harness.TurnResult

// ModelBinding is what one role runs on: the harness that serves it, the
// model, and the reasoning effort. A run binds every role its workflow
// names; the workflow itself names only the role.
type ModelBinding struct {
	Adapter HarnessAdapter
	Model   string
	// Effort is the reasoning effort, empty to leave it to the harness.
	Effort string
}
