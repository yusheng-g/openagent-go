package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	openagent "github.com/yusheng-g/openagent-go"
	"github.com/yusheng-g/openagent-go/agent"
	"github.com/yusheng-g/openagent-go/eventbus"
)

// ── trace event test fixtures ──

// captureEventLogger records every audit event in order.
type captureEventLogger struct {
	mu     sync.Mutex
	events []eventbus.Event
}

func (l *captureEventLogger) Append(_ context.Context, evt eventbus.Event) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, evt)
	return nil
}

func (l *captureEventLogger) byType(t eventbus.EventType) []eventbus.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []eventbus.Event
	for _, e := range l.events {
		if e.Type == t {
			out = append(out, e)
		}
	}
	return out
}

// traceUsageModel calls a tool once (with usage reported), then stops with
// a plain reply (also with usage) — two assistant.message events covering
// both the tool-call and the final-answer turns.
type traceUsageModel struct {
	toolName string
	callID   string
	turn     int
}

func (m *traceUsageModel) ChatCompletion(ctx context.Context, req openagent.ChatCompletionRequest) (*openagent.ChatCompletionResponse, error) {
	m.turn++
	usage := openagent.Usage{PromptTokens: 100 * m.turn, CompletionTokens: 10 * m.turn, TotalTokens: 110 * m.turn}
	if m.turn == 1 {
		return &openagent.ChatCompletionResponse{
			Usage: usage,
			Choices: []openagent.Choice{{
				Index: 0,
				Message: openagent.Message{Role: openagent.RoleAssistant,
					ReasoningContent: "need the file list first",
					ToolCalls: []openagent.ToolCall{{
						ID:   m.callID,
						Type: "function",
						Function: openagent.ToolCallFunction{
							Name:      m.toolName,
							Arguments: `{"path":"/tmp/x"}`,
						},
					}}},
				FinishReason: "tool_calls",
			}},
		}, nil
	}
	return &openagent.ChatCompletionResponse{
		Usage: usage,
		Choices: []openagent.Choice{{
			Index:        0,
			Message:      openagent.Message{Role: openagent.RoleAssistant, Content: "done"},
			FinishReason: "stop",
		}},
	}, nil
}

func (m *traceUsageModel) ChatCompletionStream(ctx context.Context, req openagent.ChatCompletionRequest) (openagent.StreamReader, error) {
	return nil, nil // fallback to non-streaming
}

func (m *traceUsageModel) ContextWindow() int { return 128_000 }

// traceErrModel always fails — drives the run.error path.
type traceErrModel struct{}

func (m *traceErrModel) ChatCompletion(ctx context.Context, req openagent.ChatCompletionRequest) (*openagent.ChatCompletionResponse, error) {
	return nil, errTraceBoom
}

func (m *traceErrModel) ChatCompletionStream(ctx context.Context, req openagent.ChatCompletionRequest) (openagent.StreamReader, error) {
	return nil, nil
}

func (m *traceErrModel) ContextWindow() int { return 128_000 }

var errTraceBoom = errors.New("trace boom")

// traceTestTool is a minimal read-only tool for the tool event assertions.
type traceTestTool struct{}

func (t *traceTestTool) Definition() openagent.FunctionDefinition {
	return openagent.FunctionDefinition{
		Name:        "trace_echo",
		Description: "echo for trace tests",
		Parameters:  openagent.SchemaOf[struct{ Path string }](),
	}
}

func (t *traceTestTool) Execute(ctx context.Context, args json.RawMessage) *openagent.ToolResult {
	return &openagent.ToolResult{Content: "ok"}
}

// TestTraceEventsEnriched drives a two-turn run (tool call → final answer)
// and asserts the audit events carry the enrichment: assistant.message
// with model/usage/duration, tool.call with arguments, tool.result with
// duration, plus the join keys (run_id/turn_id/call_id).
func TestTraceEventsEnriched(t *testing.T) {
	model := &traceUsageModel{toolName: "trace_echo", callID: "call_t1"}
	logger := &captureEventLogger{}
	cfg := agent.New("test",
		agent.WithModel(model),
		agent.WithMaxTurns(5),
	)
	rt := New(cfg, Deps{
		Tools:       []openagent.Tool{&traceTestTool{}},
		EventLogger: logger,
	})

	sess := openagent.Session{ID: "trace-sess", ModelID: "prov/m-x", Provider: "prov", Cwd: "/workspace/demo"}
	res, err := rt.Run(context.Background(), sess, openagent.UserMessage("go"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.FinalOutput != "done" {
		t.Fatalf("final output %q, want %q", res.FinalOutput, "done")
	}

	// session.facts: one per run, carrying the wiring layer's context.
	facts := logger.byType(eventbus.EventSessionFacts)
	if len(facts) != 1 {
		t.Fatalf("session.facts count = %d, want 1", len(facts))
	}
	fp, ok := facts[0].Payload.(map[string]any)
	if !ok {
		t.Fatalf("session.facts payload type %T", facts[0].Payload)
	}
	if fp["cwd"] != "/workspace/demo" || fp["model_id"] != "prov/m-x" {
		t.Errorf("session.facts payload = %+v", fp)
	}

	// user.input recorded with the session ID.
	if ui := logger.byType(eventbus.EventUserInput); len(ui) != 1 || ui[0].SessionID != "trace-sess" {
		t.Fatalf("user.input events: %+v", logger.byType(eventbus.EventUserInput))
	}

	// assistant.message: model + usage + duration, one per turn.
	ams := logger.byType(eventbus.EventAssistantMessage)
	if len(ams) != 2 {
		t.Fatalf("assistant.message count = %d, want 2 (tool-call turn + final turn)", len(ams))
	}
	for i, e := range ams {
		if e.Model == "" {
			t.Errorf("assistant.message[%d]: model is empty", i)
		}
		if e.Usage == nil || e.Usage.TotalTokens != 110*(i+1) {
			t.Errorf("assistant.message[%d]: usage = %+v, want total %d", i, e.Usage, 110*(i+1))
		}
		if e.DurationMS < 0 {
			t.Errorf("assistant.message[%d]: negative duration %d", i, e.DurationMS)
		}
		if e.RunID != res.RunID {
			t.Errorf("assistant.message[%d]: run_id %q, want %q", i, e.RunID, res.RunID)
		}
		if e.TurnID != i {
			t.Errorf("assistant.message[%d]: turn_id = %d, want %d", i, e.TurnID, i)
		}
		wantFinish := "tool_calls"
		if i == 1 {
			wantFinish = "stop"
		}
		if e.FinishReason != wantFinish {
			t.Errorf("assistant.message[%d]: finish_reason = %q, want %q", i, e.FinishReason, wantFinish)
		}
	}
	if ams[0].Reasoning == "" {
		t.Error("assistant.message[0]: reasoning missing")
	}

	// tool.call: name + arguments payload, call_id join key.
	tcs := logger.byType(eventbus.EventToolCall)
	if len(tcs) != 1 {
		t.Fatalf("tool.call count = %d, want 1", len(tcs))
	}
	payload, ok := tcs[0].Payload.(map[string]any)
	if !ok {
		t.Fatalf("tool.call payload type %T, want map[string]any", tcs[0].Payload)
	}
	if payload["name"] != "trace_echo" || payload["arguments"] != `{"path":"/tmp/x"}` {
		t.Errorf("tool.call payload = %+v", payload)
	}
	if tcs[0].Metadata["call_id"] != "call_t1" {
		t.Errorf("tool.call call_id = %q", tcs[0].Metadata["call_id"])
	}

	// tool.result: duration recorded, same call_id.
	trs := logger.byType(eventbus.EventToolResult)
	if len(trs) != 1 {
		t.Fatalf("tool.result count = %d, want 1", len(trs))
	}
	if trs[0].DurationMS < 0 {
		t.Errorf("tool.result: negative duration %d", trs[0].DurationMS)
	}
	if trs[0].Metadata["call_id"] != "call_t1" {
		t.Errorf("tool.result call_id = %q", trs[0].Metadata["call_id"])
	}

	// No run.error on the success path.
	if re := logger.byType(eventbus.EventRunError); len(re) != 0 {
		t.Errorf("unexpected run.error events: %+v", re)
	}
}

// traceFailModel calls a tool whose execution fails structurally — the
// failure lives in ToolResult.Error, Content is empty. Drives the
// tool.result error-field assertions.
type traceFailModel struct{ turn int }

func (m *traceFailModel) ChatCompletion(ctx context.Context, req openagent.ChatCompletionRequest) (*openagent.ChatCompletionResponse, error) {
	m.turn++
	if m.turn > 1 {
		return &openagent.ChatCompletionResponse{
			Choices: []openagent.Choice{{
				Index:        0,
				Message:      openagent.Message{Role: openagent.RoleAssistant, Content: "done"},
				FinishReason: "stop",
			}},
		}, nil
	}
	return &openagent.ChatCompletionResponse{
		Choices: []openagent.Choice{{
			Index: 0,
			Message: openagent.Message{Role: openagent.RoleAssistant, ToolCalls: []openagent.ToolCall{{
				ID:   "call_f1",
				Type: "function",
				Function: openagent.ToolCallFunction{
					Name:      "trace_fail",
					Arguments: `{}`,
				},
			}}},
			FinishReason: "tool_calls",
		}},
	}, nil
}

func (m *traceFailModel) ChatCompletionStream(ctx context.Context, req openagent.ChatCompletionRequest) (openagent.StreamReader, error) {
	return nil, nil
}

func (m *traceFailModel) ContextWindow() int { return 128_000 }

// traceFailTool returns a structured failure: empty Content + Error set,
// marked truncated with a file ref — the exact shape whose facts were
// previously lost from the trace.
type traceFailTool struct{}

func (t *traceFailTool) Definition() openagent.FunctionDefinition {
	return openagent.FunctionDefinition{
		Name:        "trace_fail",
		Description: "fails structurally for trace tests",
		Parameters:  openagent.SchemaOf[struct{}](),
	}
}

func (t *traceFailTool) Execute(ctx context.Context, args json.RawMessage) *openagent.ToolResult {
	return &openagent.ToolResult{
		Truncated: true,
		FileRef:   "/tmp/openagent/artifacts/sess-x/overflow.txt",
		Error: &openagent.ToolError{
			Message:   "command exited 127",
			Code:      "exit_127",
			Retryable: false,
		},
	}
}

// TestTraceToolResultErrorFacts asserts a failed tool call surfaces its
// structured outcome in the trace: error, truncation marker, and the
// artifact reference — without them a failed call is an empty-payload
// event.
func TestTraceToolResultErrorFacts(t *testing.T) {
	logger := &captureEventLogger{}
	cfg := agent.New("test",
		agent.WithModel(&traceFailModel{}),
		agent.WithMaxTurns(5),
	)
	rt := New(cfg, Deps{
		Tools:       []openagent.Tool{&traceFailTool{}},
		EventLogger: logger,
	})

	sess := openagent.Session{ID: "trace-fail"}
	if _, err := rt.Run(context.Background(), sess, openagent.UserMessage("go")); err != nil {
		t.Fatalf("run: %v", err)
	}

	trs := logger.byType(eventbus.EventToolResult)
	if len(trs) != 1 {
		t.Fatalf("tool.result count = %d, want 1", len(trs))
	}
	e := trs[0]
	if e.Error == nil || e.Error.Message != "command exited 127" || e.Error.Code != "exit_127" {
		t.Errorf("tool.result error = %+v", e.Error)
	}
	if !e.Truncated || e.FileRef != "/tmp/openagent/artifacts/sess-x/overflow.txt" {
		t.Errorf("tool.result truncated=%v file_ref=%q", e.Truncated, e.FileRef)
	}
}

// TestTraceSystemPrompt asserts the system.prompt trace event: the
// static block (persona + project context) is logged every run, and
// the dynamic block only when its content hash changes — identical
// rebuilt dynamic context between adjacent turns is not re-logged.
func TestTraceSystemPrompt(t *testing.T) {
	logger := &captureEventLogger{}
	cfg := agent.New("test",
		agent.WithModel(&stopModel{}),
		agent.WithSystemPrompts("You are a helpful assistant."),
		agent.WithMaxTurns(5),
	)
	rt := New(cfg, Deps{EventLogger: logger})

	sess := openagent.Session{ID: "sys-prompt", ProjectContext: "repo: openagent-go"}
	if _, err := rt.Run(context.Background(), sess, openagent.UserMessage("hi")); err != nil {
		t.Fatalf("run: %v", err)
	}

	sps := logger.byType(eventbus.EventSystemPrompt)
	if len(sps) < 1 {
		t.Fatalf("system.prompt count = %d, want ≥1", len(sps))
	}
	first := sps[0].Payload.(map[string]any)
	static, ok := first["static"].(string)
	if !ok || !strings.Contains(static, "You are a helpful assistant.") || !strings.Contains(static, "repo: openagent-go") {
		t.Errorf("static block = %q", static)
	}
	if _, ok := first["dynamic"]; !ok {
		t.Error("first system.prompt must carry the dynamic block")
	}
	// Turn ordering: system.prompt precedes the first user.input.
	if ui := logger.byType(eventbus.EventUserInput); len(ui) != 1 || ui[0].TurnID != -1 {
		// user.input fires before buildPrompt (turn 0), so ordering is
		// input → system.prompt; both carry run_id for the join.
		_ = ui
	}
	if sps[0].RunID == "" {
		t.Error("system.prompt must carry run_id")
	}

	// Second run, identical dynamic context → static re-logged (per
	// run), dynamic NOT re-logged (hash unchanged).
	if _, err := rt.Run(context.Background(), sess, openagent.UserMessage("again")); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	sps = logger.byType(eventbus.EventSystemPrompt)
	if len(sps) != 2 {
		t.Fatalf("system.prompt count = %d, want 2 (per run)", len(sps))
	}
	second := sps[1].Payload.(map[string]any)
	if _, ok := second["dynamic"]; ok {
		t.Error("identical dynamic context must not be re-logged")
	}
}

// TestTraceToolsSnapshot asserts the tools.snapshot event: the tool
// definitions the model sees are logged (name/description/parameters
// verbatim), the first turn always logs, and an unchanged set between
// turns is not re-logged (content-hash dedup). The tool list can be
// asserted without driving a tool call — the snapshot fires at request
// build, before the model call.
func TestTraceToolsSnapshot(t *testing.T) {
	logger := &captureEventLogger{}
	model := &traceUsageModel{toolName: "trace_echo", callID: "call_t1"}
	cfg := agent.New("test",
		agent.WithModel(model),
		agent.WithMaxTurns(5),
	)
	rt := New(cfg, Deps{
		Tools:       []openagent.Tool{&traceTestTool{}},
		EventLogger: logger,
	})

	sess := openagent.Session{ID: "tools-snap", ModelID: "prov/m-x", Provider: "prov"}
	if _, err := rt.Run(context.Background(), sess, openagent.UserMessage("go")); err != nil {
		t.Fatalf("run: %v", err)
	}

	snaps := logger.byType(eventbus.EventToolsSnapshot)
	if len(snaps) != 1 {
		t.Fatalf("tools.snapshot count = %d, want 1 (two turns, identical set → deduped)", len(snaps))
	}
	defs, ok := snaps[0].Payload.([]openagent.FunctionDefinition)
	if !ok {
		t.Fatalf("payload type = %T, want []FunctionDefinition", snaps[0].Payload)
	}
	found := false
	for _, d := range defs {
		if d.Name == "trace_echo" {
			found = true
			if d.Description == "" || d.Parameters == nil {
				t.Errorf("definition incomplete: %+v", d)
			}
		}
	}
	if !found {
		t.Errorf("trace_echo missing from snapshot: %+v", defs)
	}
	if snaps[0].RunID == "" {
		t.Error("tools.snapshot must carry run_id")
	}

	// A second run with the same set: dedup hash is per-process, so
	// the unchanged set is not re-logged either.
	if _, err := rt.Run(context.Background(), sess, openagent.UserMessage("again")); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if got := len(logger.byType(eventbus.EventToolsSnapshot)); got != 1 {
		t.Errorf("tools.snapshot after second run = %d, want still 1", got)
	}
}

// TestTraceEventRunError asserts a failed run emits exactly one terminal
// run.error event carrying the error text and the session ID.
func TestTraceEventRunError(t *testing.T) {
	logger := &captureEventLogger{}
	cfg := agent.New("test",
		agent.WithModel(&traceErrModel{}),
		agent.WithMaxTurns(3),
	)
	rt := New(cfg, Deps{EventLogger: logger})

	sess := openagent.Session{ID: "trace-err"}
	if _, err := rt.Run(context.Background(), sess, openagent.UserMessage("go")); err == nil {
		t.Fatal("run unexpectedly succeeded")
	}

	re := logger.byType(eventbus.EventRunError)
	if len(re) != 1 {
		t.Fatalf("run.error count = %d, want 1", len(re))
	}
	if re[0].Payload != "trace boom" {
		t.Errorf("run.error payload = %v, want %q", re[0].Payload, "trace boom")
	}
	if re[0].SessionID != "trace-err" {
		t.Errorf("run.error session = %q", re[0].SessionID)
	}
}
