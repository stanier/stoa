package agentd

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
)

// scriptedLLM replays one scripted response per StreamMessage call and keeps
// a copy of the history each call was given.
type scriptedLLM struct {
	mu      sync.Mutex
	turns   [][]llm.StreamChunk
	call    int
	history [][]chat.Message
}

func (c *scriptedLLM) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "summary", nil
}

func (c *scriptedLLM) StreamMessage(_ context.Context, msgs []chat.Message, _ []llm.Tool) (<-chan llm.StreamChunk, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.history = append(c.history, append([]chat.Message(nil), msgs...))
	var chunks []llm.StreamChunk
	if c.call < len(c.turns) {
		chunks = c.turns[c.call]
	} else {
		chunks = []llm.StreamChunk{{Content: "done", Done: true}}
	}
	c.call++
	ch := make(chan llm.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		ch <- chunk
	}
	close(ch)
	return ch, nil
}

func (c *scriptedLLM) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (c *scriptedLLM) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

func TestRunAgenticLoop_RunsEveryParallelToolCall(t *testing.T) {
	s, readTool, _ := newAllowlistServer(t)
	other := &countingTool{name: "list_dir"}
	s.skillRegistry.RegisterTool(other)
	sess := restrictedSession(s, []string{"read_file", "list_dir"})
	sess.toolsRevealed = true
	sess.messages = append(sess.messages, chat.NewUserMessage("look at both"))

	client := &scriptedLLM{turns: [][]llm.StreamChunk{
		{
			{Content: "Checking both."},
			{ToolUse: &llm.ToolUse{ID: "call_a", Name: "read_file", Parameters: json.RawMessage(`{"path":"a"}`)}},
			{ToolUse: &llm.ToolUse{ID: "call_b", Name: "list_dir", Parameters: json.RawMessage(`{"path":"b"}`)}},
			{Done: true},
		},
		{{Content: "Both done.", Done: true}},
	}}
	s.llmClient = client

	var events []agentproto.Event
	var evMu sync.Mutex
	resp, _, _, _, err := runAgenticLoop(context.Background(), s, sess, func(e agentproto.Event) {
		evMu.Lock()
		events = append(events, e)
		evMu.Unlock()
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	if resp != "Both done." {
		t.Fatalf("final response = %q", resp)
	}
	if readTool.calls.Load() != 1 || other.calls.Load() != 1 {
		t.Fatalf("tool runs: read_file=%d list_dir=%d, want 1 each",
			readTool.calls.Load(), other.calls.Load())
	}

	if len(client.history) != 2 {
		t.Fatalf("model called %d times, want 2", len(client.history))
	}
	// The second model call must see: user, assistant with both calls, then
	// one tool result per call, in the order the calls were made.
	h := client.history[1]
	var tail []chat.Message
	for _, m := range h {
		if m.Role != chat.RoleSystem {
			tail = append(tail, m)
		}
	}
	if len(tail) != 4 {
		t.Fatalf("history has %d non-system messages, want 4: %+v", len(tail), tail)
	}
	asst := tail[1]
	if asst.Role != chat.RoleAssistant || asst.Content != "Checking both." || len(asst.ToolCalls) != 2 {
		t.Fatalf("assistant message = %+v", asst)
	}
	if asst.ToolCalls[0].ID != "call_a" || asst.ToolCalls[1].ID != "call_b" {
		t.Fatalf("tool call ids = %s, %s", asst.ToolCalls[0].ID, asst.ToolCalls[1].ID)
	}
	if string(asst.ToolCalls[0].Input) != `{"path":"a"}` {
		t.Fatalf("tool call input = %s", asst.ToolCalls[0].Input)
	}
	for i, id := range []string{"call_a", "call_b"} {
		r := tail[2+i]
		if r.Role != chat.RoleTool || r.ToolUseID != id || !r.ToolSuccess {
			t.Fatalf("result %d = %+v", i, r)
		}
	}
	if got := chat.NormalizeToolHistory(h); len(got) != len(h) {
		t.Fatalf("history needed repair: %d -> %d messages", len(h), len(got))
	}
}

func TestRunAgenticLoop_FailedToolIsReportedAsError(t *testing.T) {
	s, _, _ := newAllowlistServer(t)
	sess := restrictedSession(s, []string{"read_file"})
	sess.toolsRevealed = true
	sess.messages = append(sess.messages, chat.NewUserMessage("go"))

	client := &scriptedLLM{turns: [][]llm.StreamChunk{
		{
			{ToolUse: &llm.ToolUse{ID: "call_x", Name: "no_such_tool", Parameters: json.RawMessage(`{}`)}},
			{Done: true},
		},
	}}
	s.llmClient = client

	var sawError bool
	_, _, _, _, err := runAgenticLoop(context.Background(), s, sess, func(e agentproto.Event) {
		if e.Type == agentproto.EventTypeToolResult && e.ToolResult != nil && e.ToolResult.IsError {
			sawError = true
		}
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	if !sawError {
		t.Fatal("expected a tool result event marked as an error")
	}
	h := client.history[1]
	last := h[len(h)-1]
	if last.Role != chat.RoleTool || last.ToolUseID != "call_x" || last.ToolSuccess {
		t.Fatalf("last message = %+v, want a failed tool result for call_x", last)
	}
}
