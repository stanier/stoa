package agentd

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/config"
	"github.com/stanier/stoa/internal/llm"
)

func clearingServer(t *testing.T, keep, clearAt int) *Server {
	t.Helper()
	s := newTestServer(t)
	if s.cfg == nil {
		s.cfg = &config.Config{}
	}
	s.cfg.Agentd.ToolResultClearing = config.ToolResultClearingConfig{Keep: keep, ClearAt: clearAt}
	return s
}

// addToolRound appends an assistant turn and a tool result of size bytes.
func addToolRound(sess *Session, i, size int) {
	id := "call-" + string(rune('a'+i))
	sess.messages = append(sess.messages,
		chat.NewAssistantMessage("calling"),
		chat.NewToolResultMessage("read_file", id, strings.Repeat("x", size), true))
}

func view(s *Server, sess *Session) []chat.Message {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return s.toolResultsViewLocked(sess, sess.messages)
}

func clearedCount(msgs []chat.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == chat.RoleTool && strings.HasPrefix(m.Content, "[Older tool result cleared") {
			n++
		}
	}
	return n
}

func TestToolClearing_BelowThresholdSendsHistoryAsIs(t *testing.T) {
	s := clearingServer(t, 2, 1000)
	sess := seedSession(s, "below")
	sess.messages = append(sess.messages, chat.NewUserMessage("go"))
	for i := 0; i < 5; i++ {
		addToolRound(sess, i, 100)
	}
	v := view(s, sess)
	if &v[0] != &sess.messages[0] {
		t.Fatal("history copied although nothing is cleared")
	}
	if clearedCount(v) != 0 {
		t.Fatal("cleared below the threshold")
	}
}

func TestToolClearing_ClearsOlderResultsOnly(t *testing.T) {
	s := clearingServer(t, 2, 1000)
	sess := seedSession(s, "clear")
	sess.messages = append(sess.messages, chat.NewUserMessage("go"))
	for i := 0; i < 5; i++ {
		addToolRound(sess, i, 600)
	}
	v := view(s, sess)
	if got := clearedCount(v); got != 3 {
		t.Fatalf("cleared %d results, want the 3 older than the newest 2", got)
	}
	var tools []chat.Message
	for _, m := range v {
		if m.Role == chat.RoleTool {
			tools = append(tools, m)
		}
	}
	for i, m := range tools {
		if m.ToolUseID != "call-"+string(rune('a'+i)) || m.ToolName != "read_file" {
			t.Errorf("result %d lost its tool name or id: %+v", i, m)
		}
		if i >= 3 && len(m.Content) != 600 {
			t.Errorf("newest result %d was changed", i)
		}
	}
	if !strings.Contains(tools[0].Content, "600 bytes") {
		t.Errorf("note = %q", tools[0].Content)
	}
	for _, m := range sess.messages {
		if m.Role == chat.RoleTool && len(m.Content) != 600 {
			t.Fatal("stored history was changed")
		}
	}
}

// Between clears, the request only grows at the end, so a prompt cache keyed
// on its start keeps hitting.
func TestToolClearing_StablePrefixBetweenClears(t *testing.T) {
	s := clearingServer(t, 2, 1000)
	sess := seedSession(s, "stable")
	sess.messages = append(sess.messages, chat.NewUserMessage("go"))
	for i := 0; i < 5; i++ {
		addToolRound(sess, i, 600)
	}
	first := view(s, sess)

	addToolRound(sess, 5, 100) // small: no new clear
	second := view(s, sess)
	for i := range first {
		if first[i].Content != second[i].Content {
			t.Fatalf("message %d changed between calls without a new clear", i)
		}
	}

	// Enough new output to cross the threshold again clears up to the newest 2.
	for i := 6; i < 9; i++ {
		addToolRound(sess, i, 600)
	}
	if got := clearedCount(view(s, sess)); got != 7 {
		t.Fatalf("cleared %d after the second crossing, want 7", got)
	}
}

func TestToolClearing_ResetsAfterHistoryRewrite(t *testing.T) {
	s := clearingServer(t, 1, 500)
	sess := seedSession(s, "rewrite")
	for i := 0; i < 4; i++ {
		addToolRound(sess, i, 400)
	}
	if clearedCount(view(s, sess)) == 0 {
		t.Fatal("setup: nothing cleared")
	}
	sess.mu.Lock()
	sess.replaceHistoryLocked([]chat.Message{chat.NewUserMessage("summary")})
	sess.mu.Unlock()
	addToolRound(sess, 0, 400)
	addToolRound(sess, 1, 50)
	if got := clearedCount(view(s, sess)); got != 0 {
		t.Fatalf("cleared %d results of the new history; the old count carried over", got)
	}
}

func TestToolClearing_Disabled(t *testing.T) {
	s := clearingServer(t, 1, 10)
	s.cfg.Agentd.ToolResultClearing.Disabled = true
	sess := seedSession(s, "off")
	for i := 0; i < 4; i++ {
		addToolRound(sess, i, 400)
	}
	if clearedCount(view(s, sess)) != 0 {
		t.Fatal("cleared while disabled")
	}
}

// recordingLLM answers with text and remembers what each call was sent.
type recordingLLM struct {
	mockLLMForAgentd
	mu   sync.Mutex
	sent [][]chat.Message
}

func (r *recordingLLM) StreamMessage(ctx context.Context, msgs []chat.Message, tools []llm.Tool) (<-chan llm.StreamChunk, error) {
	r.mu.Lock()
	r.sent = append(r.sent, msgs)
	r.mu.Unlock()
	return r.mockLLMForAgentd.StreamMessage(ctx, msgs, tools)
}

func TestToolClearing_AppliedToLLMCalls(t *testing.T) {
	s := clearingServer(t, 1, 1000)
	rec := &recordingLLM{}
	s.llmClient = rec
	sess := seedSession(s, "loop")
	for i := 0; i < 3; i++ {
		addToolRound(sess, i, 800)
	}

	if _, _, _, _, err := handleMessage(s, sess, "next", nil, func(agentproto.Event) {}); err != nil {
		t.Fatalf("turn: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.sent) == 0 {
		t.Fatal("no LLM call")
	}
	if got := clearedCount(rec.sent[0]); got != 2 {
		t.Fatalf("model was sent %d cleared results, want 2", got)
	}
	for _, m := range sess.messages {
		if m.Role == chat.RoleTool && len(m.Content) != 800 {
			t.Fatal("stored history was changed")
		}
	}
}
