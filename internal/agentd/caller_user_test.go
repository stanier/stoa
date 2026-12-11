package agentd

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/mcp"
	"github.com/stanier/stoa/internal/skills"
)

// callerUserTool records which user each call was made for.
type callerUserTool struct {
	mu  sync.Mutex
	got []string
}

func (t *callerUserTool) Name() string              { return "whoami" }
func (t *callerUserTool) Description() string       { return "records the caller" }
func (t *callerUserTool) Schema() skills.ToolSchema { return skills.ToolSchema{Type: "object"} }
func (t *callerUserTool) Execute(ctx context.Context, _ json.RawMessage) (skills.ToolResult, error) {
	t.mu.Lock()
	t.got = append(t.got, mcp.CallerUser(ctx))
	t.mu.Unlock()
	return skills.ToolResult{Success: true, Content: "ok"}, nil
}

// oneToolCallLLM asks for one whoami call, then ends the turn.
type oneToolCallLLM struct{ calls int }

func (c *oneToolCallLLM) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "", nil
}
func (c *oneToolCallLLM) StreamMessage(context.Context, []chat.Message, []llm.Tool) (<-chan llm.StreamChunk, error) {
	c.calls++
	chunks := []llm.StreamChunk{{Content: "done", Done: true}}
	if c.calls == 1 {
		chunks = []llm.StreamChunk{
			{ToolUse: &llm.ToolUse{ID: "w1", Name: "whoami", Parameters: json.RawMessage(`{}`)}},
			{Done: true},
		}
	}
	ch := make(chan llm.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		ch <- chunk
	}
	close(ch)
	return ch, nil
}
func (c *oneToolCallLLM) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (c *oneToolCallLLM) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

func TestRunAgenticLoop_ToolsSeeSessionOwner(t *testing.T) {
	for _, owner := range []string{"u1", ""} {
		s := newTestServer(t)
		tool := &callerUserTool{}
		s.skillRegistry.RegisterTool(tool)
		s.llmClient = &oneToolCallLLM{}
		sess := restrictedSession(s, nil)
		sess.userID = owner
		sess.toolsRevealed = true
		sess.messages = append(sess.messages, chat.NewUserMessage("who am I?"))

		if _, _, _, _, err := runAgenticLoop(context.Background(), s, sess, func(agentproto.Event) {}); err != nil {
			t.Fatalf("owner %q: loop: %v", owner, err)
		}
		if len(tool.got) != 1 || tool.got[0] != owner {
			t.Errorf("owner %q: tool saw callers %q", owner, tool.got)
		}
	}
}
