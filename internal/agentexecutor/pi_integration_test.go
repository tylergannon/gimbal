package agentexecutor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/tylergannon/agent-harness-go/pi"
	"github.com/tylergannon/gimbal"
	"github.com/tylergannon/gimbal/runstore"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

const routerCatalogJSON = `{
  "object": "list",
  "data": [
    {"id": "djev", "capabilities": ["systemone"]},
    {"id": "deepseek-4.1-flash", "object": "model", "context_window": 1048576, "max_output_tokens": 262144,
     "capabilities": ["anthropic", "json_schema", "chat", "responses", "reasoning", "tools", "vision"],
     "client_compat": {"pi": {"maxTokensField": "max_tokens", "supportsReasoningEffort": true, "thinkingFormat": "deepseek",
       "thinkingLevelMap": {"high": "high", "off": "none"}}}},
    {"id": "glm-5.3-flash", "object": "model", "context_window": 524288, "max_output_tokens": 163840,
     "capabilities": {"openai_chat": true, "reasoning": true, "tools": true, "vision": true},
     "client_compat": {"pi": {"maxTokensField": "max_tokens", "supportsReasoningEffort": true, "thinkingFormat": "zai",
       "thinkingLevelMap": {"high": "high", "off": "none", "xhigh": "max"}}}},
    {"id": "glm-5.3", "object": "model", "context_window": 524288, "max_output_tokens": 131072,
     "capabilities": {"openai_chat": true, "reasoning": true, "tools": true, "vision": true}}
  ]
}`

// serveRouterModels answers the adapter's authenticated catalog lookup.
func serveRouterModels(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/v1/models" {
		return false
	}
	if got := r.Header.Get("Authorization"); got != "Bearer fake-router-key" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(routerCatalogJSON))
	return true
}

func TestSchemaCandidateFeedsGimbalValidation(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "test-key")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveRouterModels(w, r) {
			return
		}
		answer := `{"wrong":"no"}`
		if requests.Add(1) > 1 {
			answer = `{"answer":"yes"}`
		}
		writeFakeCompletion(w, answer, 1)
	}))
	defer server.Close()

	a := pi.New(pi.Config{Endpoint: server.URL + "/v1", APIKey: func() string { return "fake-router-key" }})
	workdir := t.TempDir()
	var got schemaAnswer
	err := gimbal.Run(gimbal.Project(context.Background(), workdir), string(runstore.NewRunID()), "pi-schema-reask", map[gimbal.WorkflowRole]gimbal.ModelBinding{
		"pi": {Adapter: a, Model: "diffusion/deepseek-4.1-flash"},
	}, func(ctx context.Context) error {
		var err error
		got, err = gimbal.NewSession(ctx, "pi", workdir).Generate[schemaAnswer](ctx, "Return an answer")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Answer != "yes" {
		t.Fatalf("schema answer = %#v", got)
	}
	if requests.Load() != 2 {
		t.Fatalf("request count = %d, want 2", requests.Load())
	}
}

type schemaAnswer struct {
	Answer string `json:"answer"`
}

func (schemaAnswer) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
}

func (schemaAnswer) ValidateJSON(raw []byte) error {
	var answer schemaAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return err
	}
	if answer.Answer == "" {
		return errors.New("answer is required")
	}
	return nil
}

func writeFakeCompletion(w http.ResponseWriter, answer string, number int32) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	chunks := []map[string]any{
		{"id": fmt.Sprintf("chatcmpl-%d", number), "object": "chat.completion.chunk", "created": 1, "model": "deepseek-4.1-flash", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}}},
		{"id": fmt.Sprintf("chatcmpl-%d", number), "object": "chat.completion.chunk", "created": 1, "model": "deepseek-4.1-flash", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": answer}, "finish_reason": nil}}},
		{"id": fmt.Sprintf("chatcmpl-%d", number), "object": "chat.completion.chunk", "created": 1, "model": "deepseek-4.1-flash", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}, "usage": map[string]int{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5}},
	}
	for _, chunk := range chunks {
		data, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		w.(http.Flusher).Flush()
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	w.(http.Flusher).Flush()
}
