package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/skills"
)

// brokenTool fails to run: it returns an error, or panics when panicMsg is set.
// cancel, when set, is called first, as if the turn were stopped meanwhile.
type brokenTool struct {
	name     string
	panicMsg string
	cancel   context.CancelFunc
}

func (t *brokenTool) Name() string              { return t.name }
func (t *brokenTool) Description() string       { return "broken tool " + t.name }
func (t *brokenTool) Schema() skills.ToolSchema { return skills.ToolSchema{Type: "object"} }
func (t *brokenTool) Execute(context.Context, json.RawMessage) (skills.ToolResult, error) {
	if t.cancel != nil {
		t.cancel()
	}
	if t.panicMsg != "" {
		panic(t.panicMsg)
	}
	return skills.ToolResult{}, errors.New("connection reset by peer")
}

func TestRunAgenticLoop_ToolThatFailsToRunDoesNotEndTurn(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool *brokenTool
		want string
	}{
		{"error", &brokenTool{name: "fetch"}, "connection reset by peer"},
		{"panic", &brokenTool{name: "fetch", panicMsg: "nil map"}, "tool panicked: nil map"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, readTool, _ := newAllowlistServer(t)
			s.skillRegistry.RegisterTool(tc.tool)
			sess := restrictedSession(s, []string{"read_file", "fetch"})
			sess.toolsRevealed = true
			sess.messages = append(sess.messages, chat.NewUserMessage("go"))

			// The model calls the broken tool and a working one in the same
			// turn, then answers once it has seen both results.
			client := &scriptedLLM{turns: [][]llm.StreamChunk{
				{
					{ToolUse: &llm.ToolUse{ID: "call_f", Name: "fetch", Parameters: json.RawMessage(`{}`)}},
					{ToolUse: &llm.ToolUse{ID: "call_r", Name: "read_file", Parameters: json.RawMessage(`{"path":"a"}`)}},
					{Done: true},
				},
				{{Content: "Fetch failed, but I read the file.", Done: true}},
			}}
			s.llmClient = client

			var errorEvents int
			resp, _, _, _, err := runAgenticLoop(context.Background(), s, sess, func(e agentproto.Event) {
				if e.Type == agentproto.EventTypeToolResult && e.ToolResult.IsError {
					errorEvents++
				}
			})
			if err != nil {
				t.Fatalf("loop ended the turn: %v", err)
			}
			if resp != "Fetch failed, but I read the file." {
				t.Fatalf("final response = %q", resp)
			}
			if readTool.calls.Load() != 1 {
				t.Fatalf("read_file ran %d times, want 1", readTool.calls.Load())
			}
			if errorEvents != 1 {
				t.Fatalf("%d tool result events marked as errors, want 1", errorEvents)
			}

			h := client.history[1]
			var failed *chat.Message
			for i := range h {
				if h[i].Role == chat.RoleTool && h[i].ToolUseID == "call_f" {
					failed = &h[i]
				}
			}
			if failed == nil || failed.ToolSuccess || !strings.Contains(failed.Content, tc.want) {
				t.Fatalf("result for call_f = %+v, want a failed result containing %q", failed, tc.want)
			}
			if got := chat.NormalizeToolHistory(h); len(got) != len(h) {
				t.Fatalf("history needed repair: %d -> %d messages", len(h), len(got))
			}
		})
	}
}

func TestRunAgenticLoop_ToolFailureAfterCancelEndsTurn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, _, _ := newAllowlistServer(t)
	s.skillRegistry.RegisterTool(&brokenTool{name: "fetch", cancel: cancel})
	sess := restrictedSession(s, []string{"fetch"})
	sess.toolsRevealed = true
	sess.messages = append(sess.messages, chat.NewUserMessage("go"))

	client := &scriptedLLM{turns: [][]llm.StreamChunk{{
		{ToolUse: &llm.ToolUse{ID: "call_f", Name: "fetch", Parameters: json.RawMessage(`{}`)}},
		{Done: true},
	}}}
	s.llmClient = client

	_, _, _, _, err := runAgenticLoop(ctx, s, sess, func(agentproto.Event) {})
	if err == nil {
		t.Fatal("expected the cancelled turn to end with an error")
	}
	if len(client.history) != 1 {
		t.Fatalf("model called %d times after cancel, want 1", len(client.history))
	}
	// The call still gets a result, so the saved history stays valid.
	if got := chat.NormalizeToolHistory(sess.messages); len(got) != len(sess.messages) {
		t.Fatalf("history needed repair: %d -> %d messages", len(sess.messages), len(got))
	}
}
