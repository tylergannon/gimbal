package gimbal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	harness "github.com/tylergannon/agent-harness-go"

	"github.com/tylergannon/gimbal/internal/observation"
	"github.com/tylergannon/gimbal/internal/runlog"
	"github.com/tylergannon/polytype"
	"golang.org/x/sync/errgroup"

	"github.com/tylergannon/gimbal/backend"
	"github.com/tylergannon/gimbal/internal/effects"
	"github.com/tylergannon/gimbal/runstore"
)

// fake is a HarnessAdapter whose turns are answered by a function.
type fake struct {
	answer func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error)
	// closeErr, when set, is called for every Close and its result returned.
	// A nil closeErr makes every Close succeed.
	closeErr func(session string) error
	// onClose, when set, is called with the ctx and session id of every
	// Close call, before closeErr; it lets a test inspect that ctx (for
	// example, that it is not already cancelled).
	onClose func(ctx context.Context, session string)
	report  map[string]Usage // the harness's own turn report, when this fake states one
	// dropSteers, when set, makes every Steer report that no turn received
	// it, as an adapter does when the turn ended while the steer was on its
	// way.
	dropSteers bool

	mu      sync.Mutex
	made    int
	steers  []string
	running map[string]func(AgentEvent) error
	closed  []string
}

func (f *fake) CreateSession(ctx context.Context, model, effort, workdir string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.made++
	return "native-" + string(rune('0'+f.made)), nil
}

func (f *fake) RunTurn(ctx context.Context, session, prompt string, schema json.RawMessage, onEvent func(AgentEvent) error) (TurnResult, error) {
	f.mu.Lock()
	if f.running == nil {
		f.running = map[string]func(AgentEvent) error{}
	}
	f.running[session] = onEvent
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.running, session)
		f.mu.Unlock()
	}()
	out, err := f.answer(ctx, session, prompt, schema, onEvent)
	if err != nil {
		return TurnResult{}, err
	}
	result := TurnResult{Output: json.RawMessage(out), Usage: f.report}
	if len(schema) == 0 {
		result.Output, err = json.Marshal(out)
	}
	if err == nil {
		err = harness.ValidateTurnResult(schema, result)
	}
	return result, err
}

func (f *fake) Steer(ctx context.Context, session, message string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dropSteers || f.running[session] == nil {
		return false, nil
	}
	f.steers = append(f.steers, message)
	return true, nil
}

func (f *fake) Fork(ctx context.Context, session string) (string, error) {
	return session + "-fork", nil
}

func (f *fake) Close(ctx context.Context, session string) error {
	f.mu.Lock()
	f.closed = append(f.closed, session)
	fn := f.closeErr
	hook := f.onClose
	f.mu.Unlock()
	if hook != nil {
		hook(ctx, session)
	}
	if fn != nil {
		return fn(session)
	}
	return nil
}

func runTest(t *testing.T, models map[WorkflowRole]ModelBinding, body func(ctx context.Context) error) error {
	t.Helper()
	return Run(Project(t.Context(), t.TempDir()), string(runstore.NewRunID()), "test", models, body)
}

// bind binds each role to one fake harness, for a test that cares about the
// runtime rather than about which model answers.
func bind(adapter HarnessAdapter, model string, roles ...WorkflowRole) map[WorkflowRole]ModelBinding {
	models := make(map[WorkflowRole]ModelBinding, len(roles))
	for _, role := range roles {
		models[role] = ModelBinding{Adapter: adapter, Model: model}
	}
	return models
}

func lifecycleKind(event LifecycleEvent) string {
	switch event.(type) {
	case RunStarted:
		return "run_started"
	case ResourceReady:
		return "resource_ready"
	case RunEnded:
		return "run_ended"
	case RunCancelled:
		return "run_cancelled"
	case ScopeBegan:
		return "scope_began"
	case ScopeEnded:
		return "scope_ended"
	case PlannerDecision:
		return "planner_decision"
	case ValueSet:
		return "value_set"
	case SessionCreated:
		return "session_created"
	case SessionClosed:
		return "session_closed"
	case TurnStarted:
		return "turn_started"
	case TurnEnded:
		return "turn_ended"
	case InteractiveChanged:
		return "interactive_changed"
	case CommandStarted:
		return "command_started"
	case CommandEnded:
		return "command_ended"
	case SuperviseAttached:
		return "supervise_attached"
	case Steer:
		return "steer"
	case Killed:
		return "killed"
	case Complete:
		return "complete"
	default:
		return "unknown"
	}
}

func agentKind(event AgentEvent) string {
	return event.Type
}

func fakeAgentEvent(eventType, session, message string, fields map[string]any) AgentEvent {
	data := map[string]any{"sessionID": session, "assistantMessageID": message}
	maps.Copy(data, fields)
	return nativeEvent(eventType, data, map[string]any{"provider": "fake"})
}

func TestRunLogCanBeRead(t *testing.T) {
	project := t.TempDir()
	var dir string
	if err := Run(Project(t.Context(), project), string(runstore.NewRunID()), "reader", nil, func(ctx context.Context) error {
		dir = runDir(ctx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if dir == "" {
		t.Fatal("run directory was empty inside a run")
	}
	if runDir(t.Context()) != "" {
		t.Fatal("run directory was present outside a run")
	}
	var got []string
	if err := runlog.Read[LifecycleRecord](t.Context(), dir, func(e LifecycleRecord) error {
		got = append(got, lifecycleKind(e.Event))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || got[len(got)-1] != "complete" {
		t.Fatalf("read events = %v", got)
	}

	liveDir := t.TempDir()
	w, err := newEventWriter(filepath.Join(liveDir, "run.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.close() }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	var readers errgroup.Group
	defer func() { cancel(); _ = readers.Wait() }()
	var seen []string
	readers.Go(func() error {
		return runlog.Read[LifecycleRecord](ctx, liveDir, func(e LifecycleRecord) error {
			seen = append(seen, lifecycleKind(e.Event))
			return nil
		})
	})
	if _, err := w.writeLifecycle("", "", "", RunStarted{}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := w.writeLifecycle("", "", "", Complete{}, true); err != nil {
		t.Fatal(err)
	}
	if err := readers.Wait(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen, []string{"run_started", "complete"}) {
		t.Fatalf("live events = %q", seen)
	}
}

func TestScopeData(t *testing.T) {
	err := runTest(t, nil, func(ctx context.Context) error {
		Set(ctx, "language", "go")
		SetJSON(ctx, "review", review{Objections: []string{"too big"}})
		var inner context.Context
		err := Scope(ctx, "lap", func(ctx context.Context) error {
			inner = ctx
			Set(ctx, "language", "zig")
			return nil
		})
		if err != nil {
			return err
		}
		got := scopeText(inner)
		want := "## language\n\ngo\n\n## review\n\n{\n  \"objections\": [\n    \"too big\"\n  ]\n}"
		if got != want {
			t.Errorf("ScopeText = %q, want %q", got, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGenerate(t *testing.T) {
	reasked := false
	var reaskPrompt string
	f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		switch {
		case len(schema) == 0:
			return "hello", nil
		case strings.HasPrefix(prompt, "review"):
			return `{"objections": ["one"]}`, nil
		case strings.HasPrefix(prompt, "bad") && !strings.Contains(prompt, "previous answer was invalid"):
			return `{"objections": "not a list"}`, nil
		case strings.HasPrefix(prompt, "bad") && strings.Contains(prompt, "previous answer was invalid") && strings.Contains(prompt, "objections"):
			reasked = true
			reaskPrompt = prompt
			return `{"objections": ["one"]}`, nil
		default:
			return `{"objections": ["one"]}`, nil
		}
	}}
	var escaped *Session
	err := runTest(t, bind(f, "m", "coder"), func(ctx context.Context) error {
		Set(ctx, "language", "go")
		s := NewSession(ctx, "coder", "/w")
		text, err := s.Generate[Text](ctx, "hi")
		if err != nil || text != "hello" {
			t.Errorf("Generate[Text] = %q, %v", text, err)
		}
		gotReview, err := s.Generate[review](ctx, "review")
		if err != nil || len(gotReview.Objections) != 1 {
			t.Errorf("Generate[review] = %v, %v", gotReview, err)
		}
		if got, err := s.Generate[review](ctx, "bad"); err != nil || len(got.Objections) != 1 || !reasked {
			t.Errorf("Generate did not recover by re-asking after an invalid result: %v, %v, reasked=%v", got, err, reasked)
		}
		// The re-ask must carry Generate's full scope-appended prompt
		// alongside the correction, not replace it: the scope holds
		// "language", and it must still be there on the retry.
		if !strings.Contains(reaskPrompt, "bad") || !strings.Contains(reaskPrompt, "## language\n\ngo") {
			t.Errorf("re-ask dropped the original scope-appended prompt: %q", reaskPrompt)
		}
		if s.id != "coder.1" || NewSession(ctx, "coder", "/w").id != "coder.2" {
			t.Errorf("session ids: %q", s.id)
		}
		return Scope(ctx, "lap", func(ctx context.Context) error {
			escaped = NewSession(ctx, "coder", "/w")
			if escaped.id != "lap.1/coder.1" {
				t.Errorf("id = %q", escaped.id)
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := escaped.Generate[Text](t.Context(), "zombie"); err == nil {
		t.Error("a session whose scope ended ran a turn")
	}
}

func TestGenerateRecordsPromptAndScopeContextSeparately(t *testing.T) {
	var sent []string
	adapter := &fake{answer: func(_ context.Context, _, prompt string, _ json.RawMessage, _ func(AgentEvent) error) (string, error) {
		sent = append(sent, prompt)
		return "done", nil
	}}
	project := t.TempDir()
	var dir string
	err := Run(Project(t.Context(), project), string(runstore.NewRunID()), "turn-context", bind(adapter, "m", "worker"), func(ctx context.Context) error {
		dir = runDir(ctx)
		Set(ctx, "first", "one")
		Set(ctx, "shared", "parent")
		return Scope(ctx, "child", func(ctx context.Context) error {
			Set(ctx, "shared", "child")
			Set(ctx, "last", "three")
			session := NewSession(ctx, "worker", "/w")
			if _, err := session.Generate[Text](ctx, "bare prompt"); err != nil {
				return err
			}
			if _, err := session.Generate[Text](ctx, "templated", WithScopeTemplate(`{{(index .By "shared").Text}}`)); err != nil {
				return err
			}
			_, err := dispatch[Text](ctx, session, "direct prompt", nil)
			return err
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	wantSent := []string{
		"bare prompt\n\n## first\n\none\n\n## shared\n\nchild\n\n## last\n\nthree",
		"templated\n\nchild",
		"direct prompt",
	}
	if !slices.Equal(sent, wantSent) {
		t.Fatalf("adapter prompts = %#v, want %#v", sent, wantSent)
	}

	records := readRecords[LifecycleRecord](t, filepath.Join(dir, "run.jsonl"))
	var started []TurnStarted
	for _, record := range records {
		if event, ok := record.Event.(TurnStarted); ok {
			started = append(started, event)
		}
	}
	if len(started) != 3 {
		t.Fatalf("started turns = %d, want 3", len(started))
	}
	wantContext := []ContextEntry{
		{Key: "first", Scope: "", Complete: true},
		{Key: "shared", Scope: "child.1", Complete: true},
		{Key: "last", Scope: "child.1", Complete: true},
	}
	if started[0].Prompt != "bare prompt" || !started[0].Context.Present || !slices.Equal(started[0].Context.Value, wantContext) {
		t.Errorf("default turn = %+v, want bare prompt and context %+v", started[0], wantContext)
	}
	templatedContext := []ContextEntry{
		{Key: "first", Scope: "", Complete: false},
		{Key: "shared", Scope: "child.1", Complete: true},
		{Key: "last", Scope: "child.1", Complete: false},
	}
	if started[1].Prompt != "templated" || !started[1].Context.Present || !slices.Equal(started[1].Context.Value, templatedContext) {
		t.Errorf("templated turn = %+v, want bare prompt and context %+v", started[1], templatedContext)
	}
	if started[2].Prompt != "direct prompt" || started[2].Context.Present {
		t.Errorf("direct dispatch turn = %+v, want its existing prompt and no context", started[2])
	}
}

func TestScopeTemplateRecordsCompletenessFromSentText(t *testing.T) {
	// Spill an ordinary document to an artifact while keeping the complete
	// template output below the overall context budget.
	artifact := strings.TrimSpace(strings.Repeat("artifact content ", 3_000))
	partial := artifact[:64]
	overBudget := strings.Repeat("template budget ", 20_000)
	var sent []string
	adapter := &fake{answer: func(_ context.Context, _, prompt string, _ json.RawMessage, _ func(AgentEvent) error) (string, error) {
		sent = append(sent, prompt)
		return "done", nil
	}}
	var dir string
	err := Run(Project(t.Context(), t.TempDir()), string(runstore.NewRunID()), "template-context", bind(adapter, "m", "worker"), func(ctx context.Context) error {
		dir = runDir(ctx)
		Set(ctx, "artifact", artifact)
		Set(ctx, "empty", "")
		Set(ctx, "omitted", "not sent")
		Set(ctx, "over-budget", overBudget)
		session := NewSession(ctx, "worker", "/w")
		if _, err := session.Generate[Text](ctx, "full", WithScopeTemplate(`{{.By.artifact.Text}}`)); err != nil {
			return err
		}
		if _, err := session.Generate[Text](ctx, "partial", WithScopeTemplate(`{{slice .By.artifact.Text 0 64}}`)); err != nil {
			return err
		}
		_, err := session.Generate[Text](ctx, "shortened", WithScopeTemplate(`{{(index .By "over-budget").Text}}`))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 3 {
		t.Fatalf("adapter prompts = %d, want 3", len(sent))
	}
	if sent[0] != "full\n\n"+artifact {
		t.Fatal("artifact-backed value was not sent byte-for-byte by the template")
	}
	if sent[1] != "partial\n\n"+partial {
		t.Fatal("partial template output changed")
	}
	shortened := strings.TrimPrefix(sent[2], "shortened\n\n")
	if shortened == overBudget || !strings.Contains(shortened, "bytes omitted") || tokenCount(shortened) > contextTokenLimit {
		t.Fatal("over-budget template output was not shortened as before")
	}

	records := readRecords[LifecycleRecord](t, filepath.Join(dir, "run.jsonl"))
	var started []TurnStarted
	for _, record := range records {
		if event, ok := record.Event.(TurnStarted); ok {
			started = append(started, event)
		}
	}
	if len(started) != 3 {
		t.Fatalf("started turns = %d, want 3", len(started))
	}
	want := [][]ContextEntry{
		{
			{Key: "artifact", Scope: "", Complete: true},
			{Key: "empty", Scope: "", Complete: false},
			{Key: "omitted", Scope: "", Complete: false},
			{Key: "over-budget", Scope: "", Complete: false},
		},
		{
			{Key: "artifact", Scope: "", Complete: false},
			{Key: "empty", Scope: "", Complete: false},
			{Key: "omitted", Scope: "", Complete: false},
			{Key: "over-budget", Scope: "", Complete: false},
		},
		{
			{Key: "artifact", Scope: "", Complete: false},
			{Key: "empty", Scope: "", Complete: false},
			{Key: "omitted", Scope: "", Complete: false},
			{Key: "over-budget", Scope: "", Complete: false},
		},
	}
	for i := range started {
		if !started[i].Context.Present || !slices.Equal(started[i].Context.Value, want[i]) {
			t.Errorf("turn %d context = %+v, want %+v", i+1, started[i].Context, want[i])
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "turns.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []observation.TurnRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(want) {
		t.Fatalf("turns.json rows = %d, want %d", len(rows), len(want))
	}
	for i := range rows {
		if !rows[i].Context.Present || len(rows[i].Context.Value) != len(want[i]) {
			t.Fatalf("turns.json row %d context = %+v, want %d entries", i+1, rows[i].Context, len(want[i]))
		}
		for j := range want[i] {
			got := rows[i].Context.Value[j]
			if got.Key != want[i][j].Key || got.Scope != want[i][j].Scope || got.Complete != want[i][j].Complete {
				t.Errorf("turns.json row %d context %d = %+v, want %+v", i+1, j+1, got, want[i][j])
			}
		}
	}
}

func TestGenerateRecordsAggregateSpillFromSentRepresentation(t *testing.T) {
	var sent, dir string
	var smallStoredAsArtifact bool
	adapter := &fake{answer: func(_ context.Context, _, prompt string, _ json.RawMessage, _ func(AgentEvent) error) (string, error) {
		sent = prompt
		return "done", nil
	}}
	err := Run(Project(t.Context(), t.TempDir()), string(runstore.NewRunID()), "aggregate-context", bind(adapter, "m", "worker"), func(ctx context.Context) error {
		dir = runDir(ctx)
		Set(ctx, "small", "kept whole")
		for i := range 7 {
			key := fmt.Sprintf("bulk-%d", i)
			store(ctx, key, encode(key, strings.Repeat("bulk ", 2_500)))
		}
		if _, err := NewSession(ctx, "worker", "/w").Generate[Text](ctx, "inspect"); err != nil {
			return err
		}
		scope, _ := current(ctx)
		scope.mu.Lock()
		smallStoredAsArtifact = scope.values["small"].artifact != nil
		scope.mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !smallStoredAsArtifact {
		t.Fatal("small value did not spill when the aggregate exceeded its budget")
	}
	if !strings.Contains(sent, "## small\n\nkept whole") {
		t.Fatal("adapter did not receive the small value's complete body")
	}

	records := readRecords[LifecycleRecord](t, filepath.Join(dir, "run.jsonl"))
	var started TurnStarted
	for _, record := range records {
		if event, ok := record.Event.(TurnStarted); ok {
			started = event
			break
		}
	}
	if !started.Context.Present || len(started.Context.Value) != 8 {
		t.Fatalf("TurnStarted context = %+v, want 8 entries", started.Context)
	}
	if got := started.Context.Value[0]; got != (ContextEntry{Key: "small", Scope: "", Complete: true}) {
		t.Fatalf("TurnStarted small entry = %+v, want complete", got)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "turns.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []observation.TurnRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !rows[0].Context.Present || len(rows[0].Context.Value) != 8 {
		t.Fatalf("turns.json rows = %+v, want one row with 8 context entries", rows)
	}
	if got := rows[0].Context.Value[0]; got.Key != "small" || got.Scope != "" || !got.Complete {
		t.Fatalf("turns.json small entry = %+v, want complete", got)
	}
}

func TestGenerateRecordsEmptyDefaultIndexAsIncomplete(t *testing.T) {
	var sent, dir string
	adapter := &fake{answer: func(_ context.Context, _, prompt string, _ json.RawMessage, _ func(AgentEvent) error) (string, error) {
		sent = prompt
		return "done", nil
	}}
	err := Run(Project(t.Context(), t.TempDir()), string(runstore.NewRunID()), "indexed-context", bind(adapter, "m", "worker"), func(ctx context.Context) error {
		dir = runDir(ctx)
		Set(ctx, "empty", "")
		for i := range 70 {
			key := fmt.Sprintf("key-%03d- %s", i, strings.Repeat("a b c ", 80))
			store(ctx, key, encode(key, "value"))
		}
		_, err := NewSession(ctx, "worker", "/w").Generate[Text](ctx, "inspect")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent, "## empty\n\nComplete value: ") {
		t.Fatal("default rendering did not use the pointer-only scope index")
	}
	contextText := strings.TrimPrefix(sent, "inspect\n\n")
	if got := tokenCount(contextText); got > contextTokenLimit {
		t.Fatalf("scope index uses %d tokens, limit %d", got, contextTokenLimit)
	}
	var index string
	for _, path := range referencePaths(contextText) {
		raw, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(raw), "key-000-") && strings.Contains(string(raw), "key-069-") {
			index = string(raw)
			break
		}
	}
	for i := range 70 {
		if !strings.Contains(index, fmt.Sprintf("key-%03d-", i)) {
			t.Fatalf("referenced scope index lacks key %d", i)
		}
	}

	records := readRecords[LifecycleRecord](t, filepath.Join(dir, "run.jsonl"))
	var started TurnStarted
	for _, record := range records {
		if event, ok := record.Event.(TurnStarted); ok {
			started = event
			break
		}
	}
	if !started.Context.Present || len(started.Context.Value) != 71 {
		t.Fatalf("TurnStarted context = %+v, want 71 entries", started.Context)
	}
	if got := started.Context.Value[0]; got != (ContextEntry{Key: "empty", Scope: "", Complete: false}) {
		t.Fatalf("TurnStarted empty entry = %+v, want incomplete", got)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "turns.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []observation.TurnRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !rows[0].Context.Present || len(rows[0].Context.Value) != 71 {
		t.Fatalf("turns.json rows = %+v, want one row with 71 context entries", rows)
	}
	if got := rows[0].Context.Value[0]; got.Key != "empty" || got.Scope != "" || got.Complete {
		t.Fatalf("turns.json empty entry = %+v, want incomplete", got)
	}
}

func TestGenerateRecordsShortenedContextWithoutChangingAdapterPrompt(t *testing.T) {
	var sent, expected, dir string
	adapter := &fake{answer: func(_ context.Context, _, prompt string, _ json.RawMessage, _ func(AgentEvent) error) (string, error) {
		sent = prompt
		return "done", nil
	}}
	err := Run(Project(t.Context(), t.TempDir()), string(runstore.NewRunID()), "short-context", bind(adapter, "m", "worker"), func(ctx context.Context) error {
		dir = runDir(ctx)
		Set(ctx, "large", strings.Repeat("scope context ", 20_000))
		expected = appendScopeText(ctx, "inspect")
		_, err := NewSession(ctx, "worker", "/w").Generate[Text](ctx, "inspect")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent != expected {
		t.Fatalf("adapter prompt changed:\nwant %q\n got %q", expected, sent)
	}
	records := readRecords[LifecycleRecord](t, filepath.Join(dir, "run.jsonl"))
	for _, record := range records {
		if event, ok := record.Event.(TurnStarted); ok {
			want := []ContextEntry{{Key: "large", Scope: "", Complete: false}}
			if event.Prompt != "inspect" || !event.Context.Present || !slices.Equal(event.Context.Value, want) {
				t.Fatalf("shortened turn = %+v, want bare prompt and %+v", event, want)
			}
			return
		}
	}
	t.Fatal("run log has no turn_started event")
}

func TestGroupFirstErrorCancelsTheRest(t *testing.T) {
	boom := errors.New("boom")
	f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		if prompt == "fail" {
			return "", boom
		}
		<-ctx.Done()
		return "", ctx.Err()
	}}
	var slow error
	err := runTest(t, bind(f, "m", "candidate"), func(ctx context.Context) error {
		g := Group(ctx, "bakeoff")
		g.Go("attempt", func(ctx context.Context) error {
			_, slow = NewSession(ctx, "candidate", "/w").Generate[Text](ctx, "wait")
			return nil
		})
		g.Go("attempt", func(ctx context.Context) error {
			_, err := NewSession(ctx, "candidate", "/w").Generate[Text](ctx, "fail")
			return err
		})
		return g.Wait()
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Wait = %v, want boom", err)
	}
	if !errors.Is(slow, context.Canceled) {
		t.Fatalf("the other turn ended with %v, want context.Canceled", slow)
	}
}

// A group cancels a sibling by ending its scope ahead of its body, so a
// sibling that has not yet entered a session was cancelled, not careless.
func TestGroupCancelledSiblingBeforeItEntersASession(t *testing.T) {
	for _, createFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("session-created-before-cancel=%v", createFirst), func(t *testing.T) {
			boom := errors.New("boom")
			f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
				if prompt != "fail" {
					t.Errorf("the cancelled sibling reached the adapter with %q", prompt)
				}
				return "", boom
			}}
			ready := make(chan struct{})
			var late error
			err := runTest(t, bind(f, "m", "candidate"), func(ctx context.Context) error {
				g := Group(ctx, "bakeoff")
				g.Go("attempt", func(ctx context.Context) error {
					sibling, _ := current(ctx)
					var session *Session
					if createFirst {
						session = NewSession(ctx, "candidate", "/w")
					}
					close(ready)
					<-ctx.Done()
					_ = sibling.end() // The group's cancellation has ended this scope; its body is still running.
					if !createFirst {
						session = NewSession(ctx, "candidate", "/w")
					}
					_, late = session.Generate[Text](ctx, "wait")
					return late
				})
				g.Go("attempt", func(ctx context.Context) error {
					<-ready
					_, err := NewSession(ctx, "candidate", "/w").Generate[Text](ctx, "fail")
					return err
				})
				return g.Wait()
			})
			if !errors.Is(err, boom) {
				t.Fatalf("Wait = %v, want boom", err)
			}
			if !errors.Is(late, context.Canceled) {
				t.Fatalf("the late sibling ended with %v, want context.Canceled", late)
			}
		})
	}
}

// slowCreate holds the "/slow" workdir's CreateSession until its ctx is
// cancelled and then returns a native session anyway, as an adapter does
// when the cancellation arrives too late to stop the allocation.
type slowCreate struct {
	*fake
	entered chan struct{}
}

func (a *slowCreate) CreateSession(ctx context.Context, model, effort, workdir string) (string, error) {
	if workdir == "/slow" {
		close(a.entered)
		<-ctx.Done()
	}
	return a.fake.CreateSession(ctx, model, effort, workdir)
}

func TestGroupCancelledSiblingInsideTheAdapterReleasesItsSession(t *testing.T) {
	boom := errors.New("boom")
	f := &slowCreate{fake: &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		return "", boom
	}}, entered: make(chan struct{})}
	var slow error
	err := runTest(t, bind(f, "m", "candidate"), func(ctx context.Context) error {
		g := Group(ctx, "bakeoff")
		g.Go("attempt", func(ctx context.Context) error {
			_, slow = NewSession(ctx, "candidate", "/slow").Generate[Text](ctx, "wait")
			return slow
		})
		g.Go("attempt", func(ctx context.Context) error {
			<-f.entered
			_, err := NewSession(ctx, "candidate", "/w").Generate[Text](ctx, "fail")
			return err
		})
		return g.Wait()
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Wait = %v, want boom", err)
	}
	if !errors.Is(slow, context.Canceled) {
		t.Fatalf("the sibling inside the adapter ended with %v, want context.Canceled", slow)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.made != 2 || len(f.closed) != 2 {
		t.Fatalf("created %d native sessions and closed %v, want both closed", f.made, f.closed)
	}
}

func TestFork(t *testing.T) {
	f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		return session, nil
	}}
	err := runTest(t, bind(f, "m", "researcher"), func(ctx context.Context) error {
		researcher := NewSession(ctx, "researcher", "/w")
		if _, err := researcher.Generate[Text](ctx, "prime"); err != nil {
			return err
		}
		judge, err := researcher.Fork(effects.WithExecutionIdentity(ctx, backend.NewExecutionIdentity("session")), "judge")
		if err != nil {
			return err
		}
		native, err := judge.Generate[Text](ctx, "who")
		if native != "native-1-fork" || judge.id != "judge.1" || judge.workdir != "/w" {
			t.Errorf("fork ran on %q as %q in %q", native, judge.id, judge.workdir)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSupervise(t *testing.T) {
	stubJev(t)
	var workerTurns, looks int
	f := &fake{}
	f.answer = func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		if session == "native-1" { // the worker, which runs until the supervisor's steer lands
			workerTurns++
			_ = emit(fakeAgentEvent("session.tool.called", session, "message-1", map[string]any{"id": "1", "input": map[string]any{"command": "make plugins"}, "executed": true}))
			_ = emit(fakeAgentEvent("session.tool.success", session, "message-1", map[string]any{"id": "1", "content": []any{map[string]any{"type": "text", "text": "built a plugin system"}}, "executed": true}))
			_ = emit(fakeAgentEvent("session.reasoning.ended", session, "message-1", map[string]any{"text": "built a plugin system"}))
			for range 200 {
				f.mu.Lock()
				n := len(f.steers)
				f.mu.Unlock()
				if n > 0 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			return "done", nil
		}
		f.mu.Lock() // the supervisor
		looks++
		f.mu.Unlock()
		if strings.Contains(prompt, "built a plugin system") {
			return `{"objections": ["remove the plugin system"]}`, nil
		}
		return `{"objections": []}`, nil
	}
	err := runTest(t, bind(f, "m", "coder", "taste"), func(ctx context.Context) error {
		worker := NewSession(ctx, "coder", "/w")
		supervisor := NewSession(ctx, "taste", "/w")
		res, err := worker.Generate[Text](ctx, "build it", WithSupervisor(supervisor, "no plugin systems"))
		if res != "done" {
			t.Errorf("result %q", res)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.steers) == 0 || !strings.Contains(f.steers[0], "remove the plugin system") {
		t.Errorf("steers: %q", f.steers)
	}
	// The completed reasoning triggers one review during the active worker turn.
	if workerTurns != 1 || looks != 1 {
		t.Errorf("worker turns=%d, looks=%d; want one of each", workerTurns, looks)
	}
}

func TestSuperviseASupervisor(t *testing.T) {
	stubJev(t)
	f := &fake{}
	steered := func(text string) bool {
		for range 400 {
			f.mu.Lock()
			found := slices.ContainsFunc(f.steers, func(s string) bool { return strings.Contains(s, text) })
			f.mu.Unlock()
			if found {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return false
	}
	f.answer = func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		switch {
		case session == "native-1": // the worker, until its supervisor objects
			_ = emit(fakeAgentEvent("session.tool.success", session, "message-1", map[string]any{"id": "1", "content": []any{map[string]any{"type": "text", "text": "built a plugin system"}}, "executed": true}))
			_ = emit(fakeAgentEvent("session.reasoning.ended", session, "message-1", map[string]any{"text": "built a plugin system"}))
			steered("remove the plugin system")
			return "done", nil
		case session == "native-2" && strings.Contains(prompt, "no plugin systems"): // the supervisor's first look, until its own supervisor objects
			_ = emit(fakeAgentEvent("session.reasoning.ended", session, "message-1", map[string]any{"text": "I object to the variable names"}))
			if !steered("object only to plugin systems") {
				return `{"objections": []}`, nil
			}
			return `{"objections": ["remove the plugin system"]}`, nil
		case session == "native-3" && strings.Contains(prompt, "no nitpicking"): // the supervisor's supervisor
			return `{"objections": ["object only to plugin systems"]}`, nil
		}
		return `{"objections": []}`, nil
	}
	err := runTest(t, bind(f, "m", "coder", "lead", "taste"), func(ctx context.Context) error {
		worker := NewSession(ctx, "coder", "/w")
		supervisor := NewSession(ctx, "taste", "/w")
		lead := NewSession(ctx, "lead", "/w")
		_, err := worker.Generate[Text](ctx, "build it", WithSupervisor(supervisor, "no plugin systems",
			WithSupervisor(lead, "no nitpicking"),
		))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.steers) < 2 || !strings.Contains(f.steers[0], "object only to plugin systems") || !strings.Contains(f.steers[1], "remove the plugin system") {
		t.Errorf("steers: %q, want the lead's steer to the supervisor, then the supervisor's to the worker", f.steers)
	}
}

func TestSuperviseCancelsAndJoinsLook(t *testing.T) {
	stubJev(t)
	workerFailure := errors.New("worker failed")
	for _, workerErr := range []error{nil, workerFailure} {
		name := "success"
		if workerErr != nil {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			looking := make(chan struct{}) // the worker finishes only after a look starts
			joined := false
			f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
				if prompt == "work" {
					_ = emit(fakeAgentEvent("session.reasoning.ended", session, "message-1", map[string]any{"text": "inspect my work"}))
					select {
					case <-looking:
						return "done", workerErr
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}
				close(looking)
				<-ctx.Done()
				joined = true
				return "", ctx.Err()
			}}
			err := Run(Project(ctx, t.TempDir()), string(runstore.NewRunID()), "join", bind(f, "m", "reviewer", "worker"), func(ctx context.Context) error {
				worker := NewSession(ctx, "worker", ".")
				reviewer := NewSession(ctx, "reviewer", ".")
				result, err := worker.Generate[Text](ctx, "work", WithSupervisor(reviewer, "watch"))
				if !joined {
					t.Error("Generate returned before the supervisor exited")
				}
				if workerErr == nil && result != "done" {
					t.Errorf("worker result = %q", result)
				}
				return err
			})
			if !errors.Is(err, workerErr) {
				t.Errorf("Run error = %v, want worker error %v", err, workerErr)
			}
			if ctx.Err() != nil {
				t.Fatal("supervisor stopped only when the parent's deadline expired")
			}
		})
	}
}

func TestLoopCarriesStructuredTaskAndFeedback(t *testing.T) {
	task := Task{Name: "Repair build", Description: "Restore the package after the observed compiler failure.", DefinitionOfDone: "The package builds and the failed check passes."}
	task.Validation.Command = "go test ./..."
	var prompts []string
	f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		prompts = append(prompts, prompt)
		if len(prompts) == 1 {
			raw, err := json.Marshal(Plan{Tasks: []Task{task}, Next: polytype.Nullable[int]{Present: true, Value: 0}})
			return string(raw), err
		}
		raw, err := json.Marshal(Plan{Tasks: []Task{}, Next: polytype.Nullable[int]{}})
		return string(raw), err
	}}
	project := t.TempDir()
	var tasks []Task
	var taskKeys []string
	var parentText string
	err := Run(Project(t.Context(), project), string(runstore.NewRunID()), "test", bind(f, "m", "planner"), func(ctx context.Context) error {
		Set(ctx, "constraint", "keep the public API small")
		planner := NewSession(ctx, "planner", t.TempDir())
		loop := PromiseLoop(ctx, "sprint", "ship", planner)
		for ctx, task := range loop.Tasks {
			tasks = append(tasks, task)
			s, _ := current(ctx)
			taskKeys = append(taskKeys, s.key)
			Set(ctx, "validation result", "exit 1: package does not compile")
		}
		parentText = scopeText(ctx)
		return loop.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0] != task || taskKeys[0] != "sprint.1/task.1" {
		t.Fatalf("tasks %v in %v", tasks, taskKeys)
	}
	if !strings.Contains(prompts[0], "keep the public API small") || !strings.Contains(prompts[1], "Previous task record") || !strings.Contains(prompts[1], "exit 1: package does not compile") {
		t.Errorf("planner prompts:\n%s\n---\n%s", prompts[0], prompts[1])
	}
	if strings.Contains(parentText, task.Name) || strings.Contains(parentText, "package does not compile") {
		t.Fatalf("task values were promoted to the parent:\n%s", parentText)
	}

	runs, err := filepath.Glob(filepath.Join(project, "runs", "*", "run.jsonl"))
	if err != nil || len(runs) != 1 {
		t.Fatalf("run logs = %v, %v", runs, err)
	}
	records := readRecords[LifecycleRecord](t, runs[0])
	var decided, began Task
	for _, record := range records {
		switch event := record.Event.(type) {
		case PlannerDecision:
			if event.Task.Present {
				decided = event.Task.Value
			}
		case ScopeBegan:
			if event.Task.Present {
				began = event.Task.Value
			}
		}
	}
	if decided != task || began != task {
		t.Fatalf("durable task changed: decision=%+v scope=%+v", decided, began)
	}

	backlogFile := filepath.Join(filepath.Dir(runs[0]), "scopes", "sprint.1", "backlog.md")
	raw, err := os.ReadFile(backlogFile)
	if err != nil {
		t.Fatalf("backlog.md: %v", err)
	}
	wantBacklog, err := backlogJSON("ship", []Task{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "---\n" + string(wantBacklog) + "\n---\n"; string(raw) != want {
		t.Fatalf("backlog.md = %q, want %q", raw, want)
	}
}

func TestPromiseLoopSupervisesEachPlanningDecision(t *testing.T) {
	stubJev(t)
	const instruction = "Keep each planning decision within the goal."
	var plannerCalls int
	var supervisorPrompts []string
	var dir string
	f := &fake{}
	f.answer = func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		switch session {
		case "native-1":
			plannerCalls++
			decision := "first"
			if plannerCalls == 2 {
				decision = "second"
			}
			if err := emit(fakeAgentEvent("session.tool.success", session, "message-1", map[string]any{
				"id":       "plan-" + decision,
				"content":  []any{map[string]any{"type": "text", "text": "planner evidence: " + decision}},
				"executed": true,
			})); err != nil {
				return "", err
			}
			_ = emit(fakeAgentEvent("session.reasoning.ended", session, "message-1", map[string]any{"text": "planner evidence: " + decision}))
			for range 500 {
				f.mu.Lock()
				steered := slices.ContainsFunc(f.steers, func(message string) bool {
					return strings.Contains(message, decision+" planner")
				})
				f.mu.Unlock()
				if steered {
					break
				}
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(time.Millisecond):
				}
			}
			f.mu.Lock()
			steered := slices.ContainsFunc(f.steers, func(message string) bool {
				return strings.Contains(message, decision+" planner")
			})
			f.mu.Unlock()
			if !steered {
				return "", errors.New("planner was not steered")
			}
			if plannerCalls == 1 {
				raw, err := json.Marshal(Plan{Tasks: []Task{{Name: "Inspect", Description: "Inspect the current behavior.", DefinitionOfDone: "The behavior is known."}}, Next: polytype.Nullable[int]{Present: true}})
				return string(raw), err
			}
			raw, err := json.Marshal(Plan{Tasks: []Task{}, Next: polytype.Nullable[int]{}})
			return string(raw), err

		case "native-2":
			f.mu.Lock()
			supervisorPrompts = append(supervisorPrompts, prompt)
			f.mu.Unlock()
			switch {
			case strings.Contains(prompt, "planner evidence: first"):
				return `{"objections":["keep the first planner decision within the goal"]}`, nil
			case strings.Contains(prompt, "planner evidence: second"):
				return `{"objections":["keep the second planner decision within the goal"]}`, nil
			default:
				return `{"objections":[]}`, nil
			}
		default:
			return "", errors.New("unexpected session")
		}
	}

	err := runTest(t, bind(f, "m", "planner", "planner-watch"), func(ctx context.Context) error {
		dir = runDir(ctx)
		planner := NewSession(ctx, "planner", t.TempDir())
		watcher := NewSession(ctx, "planner-watch", t.TempDir())
		loop := PromiseLoop(ctx, "sprint", "ship it", planner,
			WithSupervisor(watcher, instruction),
		)
		for range loop.Tasks {
		}
		return loop.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if plannerCalls != 2 {
		t.Fatalf("planning calls = %d, want two", plannerCalls)
	}
	f.mu.Lock()
	prompts := slices.Clone(supervisorPrompts)
	f.mu.Unlock()
	for _, evidence := range []string{"planner evidence: first", "planner evidence: second"} {
		if !slices.ContainsFunc(prompts, func(prompt string) bool { return strings.Contains(prompt, evidence) }) {
			t.Errorf("no supervisor observation contained %q:\n%s", evidence, strings.Join(prompts, "\n---\n"))
		}
	}

	var attached, landed int
	for _, record := range readRecords[LifecycleRecord](t, filepath.Join(dir, "run.jsonl")) {
		switch event := record.Event.(type) {
		case SuperviseAttached:
			if event.Reviewer == "planner-watch.1" && strings.HasPrefix(event.Worker, "planner.1/turn.") {
				attached++
				if event.Instruction != instruction {
					t.Errorf("planner supervision = %+v", event)
				}
			}
		case Steer:
			if event.Source == "planner-watch.1" && event.Target == "planner.1" && event.Landed {
				landed++
			}
		}
	}
	if attached != 2 {
		t.Errorf("planner supervision attachments = %d, want one for each decision", attached)
	}
	if landed < 2 {
		t.Errorf("landed planner steers = %d, want one for each decision", landed)
	}
}

func TestLoopReasksAfterInvalidPlan(t *testing.T) {
	task := Task{Name: "Build", Description: "Make it build.", DefinitionOfDone: "It builds."}
	good, err := json.Marshal(Plan{Tasks: []Task{task}, Next: polytype.Nullable[int]{Present: true, Value: 0}})
	if err != nil {
		t.Fatal(err)
	}
	blank, _ := json.Marshal(Plan{Tasks: []Task{{Name: "Build", DefinitionOfDone: "It builds."}}, Next: polytype.Nullable[int]{Present: true, Value: 0}})
	outOfRange, _ := json.Marshal(Plan{Tasks: []Task{task}, Next: polytype.Nullable[int]{Present: true, Value: 3}})
	duplicate, _ := json.Marshal(Plan{Tasks: []Task{task, task}, Next: polytype.Nullable[int]{Present: true, Value: 0}})
	for _, test := range []struct {
		name   string
		bad    string
		needle string
	}{
		{name: "blank description", bad: string(blank), needle: "description is blank"},
		{name: "next out of range", bad: string(outOfRange), needle: "out of range"},
		{name: "duplicate names", bad: string(duplicate), needle: "duplicate task name"},
		{name: "wrong shape", bad: `{"tasks":"none","next":"first"}`, needle: "invalid agent output"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var prompts []string
			f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
				prompts = append(prompts, prompt)
				switch len(prompts) {
				case 1, 2:
					return test.bad, nil
				case 3:
					return string(good), nil
				default:
					return `{"tasks":[],"next":null}`, nil
				}
			}}
			var tasks []Task
			err := runTest(t, bind(f, "m", "planner"), func(ctx context.Context) error {
				planner := NewSession(ctx, "planner", t.TempDir())
				loop := PromiseLoop(ctx, "sprint", "ship", planner)
				for _, task := range loop.Tasks {
					tasks = append(tasks, task)
				}
				return loop.Err()
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(tasks) != 1 || tasks[0] != task {
				t.Fatalf("tasks = %v, want the corrected plan's task", tasks)
			}
			if len(prompts) != 4 {
				t.Fatalf("planner calls = %d, want 2 re-asks, the dispatch, and the stop", len(prompts))
			}
			for _, i := range []int{1, 2} {
				if !strings.Contains(prompts[i], "previous answer was invalid") || !strings.Contains(prompts[i], test.needle) {
					t.Errorf("re-ask %d did not show the planner its problem:\n%s", i, prompts[i])
				}
			}
			if strings.Contains(prompts[3], "previous answer was invalid") {
				t.Errorf("the problem was carried past the corrected answer:\n%s", prompts[3])
			}
		})
	}

	t.Run("gives up", func(t *testing.T) {
		calls := 0
		f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
			calls++
			return string(duplicate), nil
		}}
		err := runTest(t, bind(f, "m", "planner"), func(ctx context.Context) error {
			planner := NewSession(ctx, "planner", t.TempDir())
			loop := PromiseLoop(ctx, "sprint", "ship", planner)
			for range loop.Tasks {
				t.Fatal("invalid task was yielded")
			}
			return loop.Err()
		})
		if err == nil || !strings.Contains(err.Error(), "no valid result after 3 attempts") || !strings.Contains(err.Error(), "duplicate task name") {
			t.Fatalf("error = %v", err)
		}
		if calls != generateAttempts {
			t.Fatalf("planner calls = %d, want %d", calls, generateAttempts)
		}
	})

	t.Run("harness error is not retried", func(t *testing.T) {
		calls := 0
		f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
			calls++
			return "", errors.New("harness fell over")
		}}
		err := runTest(t, bind(f, "m", "planner"), func(ctx context.Context) error {
			planner := NewSession(ctx, "planner", t.TempDir())
			loop := PromiseLoop(ctx, "sprint", "ship", planner)
			for range loop.Tasks {
				t.Fatal("task was yielded")
			}
			return loop.Err()
		})
		if err == nil || !strings.Contains(err.Error(), "harness fell over") || calls != 1 {
			t.Fatalf("error = %v after %d calls", err, calls)
		}
	})
}

func TestLoopEndsTaskScopeOnBreak(t *testing.T) {
	task := Task{Name: "Inspect", Description: "Establish the current behavior.", DefinitionOfDone: "The behavior is recorded."}
	f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		raw, err := json.Marshal(Plan{Tasks: []Task{task}, Next: polytype.Nullable[int]{Present: true, Value: 0}})
		return string(raw), err
	}}
	var taskCtx context.Context
	var worker *Session
	err := runTest(t, bind(f, "m", "planner", "worker"), func(ctx context.Context) error {
		planner := NewSession(ctx, "planner", t.TempDir())
		loop := PromiseLoop(ctx, "work", "inspect", planner)
		for ctx := range loop.Tasks {
			taskCtx = ctx
			worker = NewSession(ctx, "worker", t.TempDir())
			break
		}
		if err := loop.Err(); err != nil {
			return err
		}
		if !errors.Is(taskCtx.Err(), context.Canceled) {
			t.Fatalf("task context error = %v, want canceled", taskCtx.Err())
		}
		if _, err := worker.Generate[Text](ctx, "too late"); err == nil || !strings.Contains(err.Error(), "scope ended") {
			t.Fatalf("task-owned session remained usable: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoopEndsTaskScopeOnCancellation(t *testing.T) {
	task := Task{Name: "Wait", Description: "Observe cancellation while work is active.", DefinitionOfDone: "The active task stops with its parent."}
	f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		raw, err := json.Marshal(Plan{Tasks: []Task{task}, Next: polytype.Nullable[int]{Present: true, Value: 0}})
		return string(raw), err
	}}
	ctx, cancel := context.WithCancel(t.Context())
	var taskCtx context.Context
	var worker *Session
	err := Run(Project(ctx, t.TempDir()), string(runstore.NewRunID()), "test", bind(f, "m", "planner", "worker"), func(ctx context.Context) error {
		planner := NewSession(ctx, "planner", t.TempDir())
		loop := PromiseLoop(ctx, "work", "wait", planner)
		for ctx := range loop.Tasks {
			taskCtx = ctx
			worker = NewSession(ctx, "worker", t.TempDir())
			cancel()
			<-ctx.Done()
			break
		}
		return loop.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(taskCtx.Err(), context.Canceled) {
		t.Fatalf("task context error = %v, want canceled", taskCtx.Err())
	}
	if _, err := worker.Generate[Text](taskCtx, "too late"); err == nil || !strings.Contains(err.Error(), "scope ended") {
		t.Fatalf("task-owned session remained usable: %v", err)
	}
}

func TestAttestEventFixture(t *testing.T) {
	stubJev(t)
	project := t.TempDir()
	looking := make(chan struct{})
	f := &fake{}
	f.answer = func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		_ = emit(fakeAgentEvent("session.text.ended", session, "message-1", map[string]any{"ordinal": 0, "text": "working"}))
		if len(schema) != 0 {
			close(looking)
			<-ctx.Done() // keep the look active until the worker finishes
			return "", ctx.Err()
		}
		if strings.HasPrefix(prompt, "build") {
			_ = emit(fakeAgentEvent("session.reasoning.ended", session, "message-1", map[string]any{"text": "inspect my work"}))
			_ = emit(fakeAgentEvent("session.tool.called", session, "message-1", map[string]any{"id": "call-1", "input": map[string]any{"command": "test"}, "executed": true}))
			_ = emit(fakeAgentEvent("session.tool.success", session, "message-1", map[string]any{"id": "call-1", "content": []any{map[string]any{"type": "text", "text": "ok"}}, "executed": true}))
			for {
				f.mu.Lock()
				steered := len(f.steers) > 0
				f.mu.Unlock()
				if steered || ctx.Err() != nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
		}
		return "done", nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	runsGroup, runCtx := errgroup.WithContext(ctx)
	defer func() { cancel(); _ = runsGroup.Wait() }()
	runsGroup.Go(func() error {
		return Run(Project(runCtx, project), string(runstore.NewRunID()), "attest", bind(f, "m", "researcher", "reviewer", "worker"), func(ctx context.Context) error {
			if runDir(ctx) == "" {
				return errors.New("run directory was empty inside a run")
			}
			Set(ctx, "root", "value")
			researcher := NewSession(ctx, "researcher", project)
			if _, err := researcher.Generate[Text](ctx, "prime"); err != nil {
				return err
			}
			fork, err := researcher.Fork(effects.WithExecutionIdentity(ctx, backend.NewExecutionIdentity("session")), "planner")
			if err != nil {
				return err
			}
			worker := NewSession(ctx, "worker", project)
			reviewer := NewSession(ctx, "reviewer", project)
			turns := Group(ctx, "build")
			turns.Go("worker", func(ctx context.Context) error {
				_, err := worker.Generate[Text](ctx, "build", WithSupervisor(reviewer, "watch"))
				return err
			})
			turns.Go("steer", func(ctx context.Context) error {
				select {
				case <-looking:
					landed, err := worker.Steer(withSteerSource(ctx, reviewer.id), "continue")
					if err == nil && !landed {
						return errors.New("the steer during the worker turn did not land")
					}
					return err
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if err := turns.Wait(); err != nil {
				return err
			}
			if landed, err := worker.Steer(ctx, "too late"); err != nil {
				return err
			} else if landed {
				return errors.New("a steer with no turn running landed")
			}
			if _, err := fork.Generate[Text](ctx, "plan"); err != nil {
				return err
			}
			return Scope(ctx, "nested", func(ctx context.Context) error {
				Set(ctx, "child", "value")
				return nil
			})
		})
	})

	runs := filepath.Join(project, "runs")
	var runDir string
	for range 1000 {
		entries, _ := os.ReadDir(runs)
		if len(entries) == 1 {
			runDir = filepath.Join(runs, entries[0].Name())
			break
		}
		time.Sleep(time.Millisecond)
	}
	if runDir == "" {
		t.Fatal("run directory was not created")
	}
	var tailed []LifecycleRecord
	// Observation outlives the run context so it can consume the final record.
	readCtx, stopReading := context.WithTimeout(ctx, time.Second)
	defer stopReading()
	readErr := runlog.Read[LifecycleRecord](readCtx, runDir, func(e LifecycleRecord) error {
		tailed = append(tailed, e)
		return nil
	})
	if err := runsGroup.Wait(); err != nil {
		t.Fatal(err)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}

	if len(tailed) < 2 || lifecycleKind(tailed[0].Event) != "run_started" || lifecycleKind(tailed[len(tailed)-1].Event) != "complete" {
		t.Fatalf("tail did not replay through completion: %v", tailed)
	}
	seq := uint64(0)
	seen := map[string]bool{}
	intervals := map[string][2]time.Time{}
	scopes := map[string]bool{}
	var sessionIDs, turnIDs []string
	for _, e := range tailed {
		if e.Seq <= seq || e.Time.IsZero() {
			t.Fatalf("invalid event ordering: %+v", e)
		}
		seq = e.Seq
		kind := lifecycleKind(e.Event)
		seen[kind] = true
		switch e.Event.(type) {
		case ScopeBegan:
			scopes[e.Scope] = true
			intervals[e.Scope] = [2]time.Time{e.Time}
		case ScopeEnded:
			pair := intervals[e.Scope]
			pair[1] = e.Time
			intervals[e.Scope] = pair
		case SessionCreated:
			sessionIDs = append(sessionIDs, e.Session.Value)
		case TurnStarted:
			turnIDs = append(turnIDs, e.Turn.Value)
		}
	}
	for _, e := range tailed {
		if e.Scope == "" {
			continue
		}
		contained := false
		for scope := range scopes {
			if e.Scope == scope || strings.HasPrefix(e.Scope, scope+"/") {
				contained = true
				break
			}
		}
		if !contained {
			t.Fatalf("event %q has scope %q outside the began-scope prefix tree", lifecycleKind(e.Event), e.Scope)
		}
	}
	for scope, pair := range intervals {
		if pair[1].IsZero() || !pair[0].Before(pair[1]) {
			t.Fatalf("scope %q lacks a valid began/ended interval: %v", scope, pair)
		}
	}
	if len(sessionIDs) < 4 || !slices.Contains(sessionIDs, "researcher.1") || !slices.Contains(sessionIDs, "planner.1") || !slices.Contains(sessionIDs, "worker.1") || !slices.Contains(sessionIDs, "reviewer.1") {
		t.Fatalf("ordinal session ids = %v", sessionIDs)
	}
	for _, id := range turnIDs {
		if !strings.Contains(id, "/turn.") {
			t.Fatalf("turn id lacks ordinal = %q", id)
		}
	}
	for _, kind := range []string{"scope_began", "scope_ended", "value_set", "session_created", "session_closed", "turn_started", "turn_ended", "supervise_attached", "steer"} {
		if !seen[kind] {
			t.Errorf("run log lacks %s", kind)
		}
	}
	if !seen["complete"] {
		t.Error("run log lacks completion event")
	}
	if got := tailed[0].Scope; got != "" {
		t.Errorf("run_started scope = %q, want root scope", got)
	}
	for _, want := range []string{"nested.1", ""} {
		if !slices.ContainsFunc(tailed, func(e LifecycleRecord) bool {
			_, began := e.Event.(ScopeBegan)
			return began && e.Scope == want
		}) {
			t.Errorf("scope tree lacks began event for %q", want)
		}
	}
	for _, e := range tailed {
		if value, ok := e.Event.(ValueSet); ok {
			if value.Key == "root" && (!value.Value.Present || value.Value.Value != JSONText(`"value"`)) {
				t.Errorf("root set value = %+v, want JSON string", value.Value)
			}
			if value.Key == "child" && e.Scope != "nested.1" {
				t.Errorf("child set scope = %q, want nested.1", e.Scope)
			}
		}
	}
	var forked, supervised, landed, dropped bool
	var workerTurn, reviewerTurn [2]time.Time
	for _, e := range tailed {
		switch event := e.Event.(type) {
		case SessionCreated:
			if e.Session.Value == "planner.1" && event.Parent == "researcher.1" {
				forked = true
			}
		case SuperviseAttached:
			if event.Reviewer == "reviewer.1" && strings.HasPrefix(event.Worker, "worker.1/turn.") {
				supervised = true
			}
		case Steer:
			if event.Source == "reviewer.1" && event.Landed {
				landed = true
			}
			if event.Message == "too late" && !event.Landed {
				dropped = true
			}
		case TurnStarted:
			if strings.HasPrefix(e.Turn.Value, "worker.1/turn.") {
				workerTurn[0] = e.Time
			}
			if e.Session.Value == "reviewer.1" && reviewerTurn[0].IsZero() {
				reviewerTurn[0] = e.Time
			}
		case TurnEnded:
			if strings.HasPrefix(e.Turn.Value, "worker.1/turn.") {
				workerTurn[1] = e.Time
			}
			if e.Session.Value == "reviewer.1" && reviewerTurn[1].IsZero() {
				reviewerTurn[1] = e.Time
			}
		}
	}
	if !forked || !supervised || !landed || !dropped {
		t.Fatalf("relations: fork=%v supervise=%v landed=%v dropped=%v", forked, supervised, landed, dropped)
	}
	if workerTurn[0].IsZero() || workerTurn[1].IsZero() || reviewerTurn[0].IsZero() || !workerTurn[0].Before(reviewerTurn[0]) || !reviewerTurn[0].Before(workerTurn[1]) {
		t.Fatalf("worker/reviewer turns did not overlap: worker=%v reviewer=%v", workerTurn, reviewerTurn)
	}
	persisted := readRecords[LifecycleRecord](t, filepath.Join(runDir, "run.jsonl"))
	if len(persisted) != len(tailed) {
		t.Fatalf("persisted lifecycle records = %d, tailed %d", len(persisted), len(tailed))
	}

	projectEvents := readRecords[LifecycleRecord](t, filepath.Join(project, "project.jsonl"))
	if len(projectEvents) != 2 || lifecycleKind(projectEvents[0].Event) != "run_started" || lifecycleKind(projectEvents[1].Event) != "run_ended" {
		t.Fatalf("project lifecycle: %+v", projectEvents)
	}
	files, _ := filepath.Glob(filepath.Join(runDir, "sessions", "*.jsonl"))
	if len(files) < 3 {
		t.Fatalf("session transcripts = %d, want at least 3", len(files))
	}
	transcriptKinds := map[string]map[string]bool{}
	for _, file := range files {
		events := readRecords[AgentRecord](t, file)
		if len(events) == 0 || agentKind(events[0].Event) != "session.inbox.enqueued" {
			t.Errorf("%s is not a transcript: %+v", file, events)
		}
		seenKinds := map[string]bool{}
		for _, e := range events {
			if e.Seq == 0 || e.Time.IsZero() || e.Session == "" || e.Turn == "" {
				t.Errorf("%s has incomplete agent event placement: %+v", file, e)
			}
			seenKinds[agentKind(e.Event)] = true
		}
		transcriptKinds[filepath.Base(file)] = seenKinds
	}
	if !slices.ContainsFunc(files, func(file string) bool {
		kinds := transcriptKinds[filepath.Base(file)]
		return kinds["session.tool.called"] && kinds["session.tool.success"]
	}) {
		t.Error("no session transcript contains the tool call/result pair")
	}
}

func readRecords[T any](t *testing.T, file string) []T {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var records []T
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var e T
		if validator, ok := any(e).(interface{ ValidateJSON([]byte) error }); ok {
			if err := validator.ValidateJSON([]byte(line)); err != nil {
				t.Fatalf("validate %s: %v\n%s", file, err, line)
			}
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("decode %s: %v", file, err)
		}
		records = append(records, e)
	}
	return records
}

// TestCancelledRunStaysCancelled replays the shared fixture through the
// store's own fold. Cancellation is the terminal fact, and the run_ended
// behind it is not a second outcome.
func TestCancelledRunStaysCancelled(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("internal", "observation", "testdata", "cancelled-run.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := observation.Open(nil, "run-1", "cancelled", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	for line := range bytes.SplitSeq(bytes.TrimSpace(raw), []byte("\n")) {
		if err := store.Lifecycle(append(json.RawMessage(nil), line...)); err != nil {
			t.Fatalf("fold %s: %v", line, err)
		}
	}
	if got := store.Snapshot().Run; got.Status != observation.StatusCancelled {
		t.Fatalf("status = %q (error %q), want cancelled", got.Status, got.Error)
	}
}

// TestRunWritesTheTables is the run store on disk: a finished run's
// directory holds the seven tables, durable reduced snapshot and ordered delta
// journal beside its logs, and every turn the log started is a row with the
// scope it ran in.
func TestRunWritesTheTables(t *testing.T) {
	f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		_ = emit(fakeAgentEvent("session.text.ended", session, "message-1", map[string]any{"ordinal": 0, "text": "working"}))
		return "done", nil
	}}
	var dir string
	if err := Run(Project(t.Context(), t.TempDir()), string(runstore.NewRunID()), "tables", bind(f, "m", "coder"), func(ctx context.Context) error {
		dir = runDir(ctx)
		// A session created at the root and used inside a group: the turn
		// belongs to the scope it ran in, not the one it was made in.
		s := NewSession(ctx, "coder", "/w")
		if _, err := s.Generate[Text](ctx, "prime"); err != nil {
			return err
		}
		group := Group(ctx, "lap")
		group.Go("task", func(ctx context.Context) error {
			_, err := s.Generate[Text](ctx, "build")
			return err
		})
		return group.Wait()
	}); err != nil {
		t.Fatal(err)
	}

	for _, table := range []string{"run", "scopes", "sessions", "turns", "turn_usage", "model_calls", "commands"} {
		if _, err := os.Stat(filepath.Join(dir, table+".json")); err != nil {
			t.Errorf("%s.json: %v", table, err)
		}
	}
	for _, durable := range []string{"observation.json", "observation-deltas.jsonl"} {
		if _, err := os.Stat(filepath.Join(dir, durable)); err != nil {
			t.Errorf("%s: %v", durable, err)
		}
	}

	started := map[string]string{}
	for _, record := range readRecords[LifecycleRecord](t, filepath.Join(dir, "run.jsonl")) {
		if _, ok := record.Event.(TurnStarted); ok {
			started[record.Turn.Value] = record.Scope
		}
	}
	if len(started) != 2 {
		t.Fatalf("the log started %d turns, want 2", len(started))
	}
	raw, err := os.ReadFile(filepath.Join(dir, "turns.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		ID    string `json:"id"`
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(started) {
		t.Fatalf("turns.json = %+v, want a row per started turn %v", rows, started)
	}
	for _, row := range rows {
		scope, ok := started[row.ID]
		if !ok {
			t.Errorf("turns.json has %q, which the log never started", row.ID)
			continue
		}
		if row.Scope != scope {
			t.Errorf("turn %q ran in scope %q, and its row says %q", row.ID, scope, row.Scope)
		}
	}
}

// TestTurnRecordsValidationFailure is issue 144 item 1: a result the typed
// output rejects is the turn's own outcome, not a clean turn beside a failing
// scope. Each re-ask is its own recorded turn.
func TestTurnRecordsValidationFailure(t *testing.T) {
	f := &fake{answer: func(ctx context.Context, session, prompt string, schema json.RawMessage, emit func(AgentEvent) error) (string, error) {
		return `{"objections": "not a list"}`, nil
	}}
	var dir string
	if err := Run(Project(t.Context(), t.TempDir()), string(runstore.NewRunID()), "validate", bind(f, "m", "coder"), func(ctx context.Context) error {
		dir = runDir(ctx)
		s := NewSession(ctx, "coder", "/w")
		if _, err := s.Generate[review](ctx, "review"); err == nil {
			t.Error("a result that does not validate was accepted")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var ended []TurnEnded
	if err := runlog.Read[LifecycleRecord](t.Context(), dir, func(e LifecycleRecord) error {
		if turn, ok := e.Event.(TurnEnded); ok {
			ended = append(ended, turn)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(ended) != generateAttempts {
		t.Fatalf("recorded %d turn_ended records, want one per attempt (%d)", len(ended), generateAttempts)
	}
	for _, turn := range ended {
		if !strings.Contains(turn.Error, "objections") || turn.Result == "" {
			t.Fatalf("turn_ended = %+v, want the validation failure and the result it rejected", turn)
		}
	}
}

// TestUnboundRolePanicsNamingTheRole: a workflow that names a role the run
// did not bind is a programming error, caught where the session is made and
// reported by name, not silently run on some other role's model.
func TestUnboundRolePanicsNamingTheRole(t *testing.T) {
	f := &fake{}
	defer func() {
		v := recover()
		message, ok := v.(string)
		if !ok || !strings.Contains(message, `the run did not bind the role "validator"`) {
			t.Fatalf("panic = %v, want the unbound role named", v)
		}
	}()
	_ = runTest(t, bind(f, "m", "researcher"), func(ctx context.Context) error {
		NewSession(ctx, "validator", ".")
		return nil
	})
	t.Fatal("an unbound role did not panic")
}

// TestForkRunsOnItsParentsBinding: a fork continues its parent's
// conversation, so the run binds nothing for it and it keeps the parent's
// model and effort.
func TestForkRunsOnItsParentsBinding(t *testing.T) {
	f := &fake{}
	err := runTest(t, map[WorkflowRole]ModelBinding{"researcher": {Adapter: f, Model: "parent-model", Effort: "high"}}, func(ctx context.Context) error {
		researcher := NewSession(ctx, "researcher", ".")
		coder, err := researcher.Fork(effects.WithExecutionIdentity(ctx, backend.NewExecutionIdentity("session")), "coder")
		if err != nil {
			return err
		}
		if coder.model != "parent-model" || coder.effort != "high" {
			t.Fatalf("fork binding = %q/%q, want parent-model/high", coder.model, coder.effort)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
