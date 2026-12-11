package agentd

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
)

// replyLLM streams one scripted reply per call; calls past the script get "".
type replyLLM struct {
	mu      sync.Mutex
	replies []string
	calls   int
}

func (c *replyLLM) StreamMessage(context.Context, []chat.Message, []llm.Tool) (<-chan llm.StreamChunk, error) {
	c.mu.Lock()
	reply := ""
	if c.calls < len(c.replies) {
		reply = c.replies[c.calls]
	}
	c.calls++
	c.mu.Unlock()
	ch := make(chan llm.StreamChunk, 2)
	if reply != "" {
		ch <- llm.StreamChunk{Content: reply}
	}
	ch <- llm.StreamChunk{Done: true, InputTokens: 10, OutputTokens: 1}
	close(ch)
	return ch, nil
}
func (c *replyLLM) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "", nil
}
func (c *replyLLM) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (c *replyLLM) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

func runEmptyReplyTurn(t *testing.T, replies ...string) (*replyLLM, *Session, string, error) {
	t.Helper()
	s := newTestServer(t)
	model := &replyLLM{replies: replies}
	s.llmClient = model
	sess := seedSession(s, "empty")
	sess.messages = append(sess.messages, chat.NewUserMessage("hello"))
	content, _, _, _, err := runAgenticLoop(context.Background(), s, sess, func(agentproto.Event) {})
	return model, sess, content, err
}

// One empty reply is asked again, and the second answer is the turn's reply.
func TestRunAgenticLoop_EmptyReplyIsAskedAgain(t *testing.T) {
	model, sess, content, err := runEmptyReplyTurn(t, "", "hi there")
	if err != nil || content != "hi there" {
		t.Fatalf("content = %q, err = %v; want the second reply", content, err)
	}
	if model.calls != 2 {
		t.Errorf("model called %d times, want 2", model.calls)
	}
	last := sess.messages[len(sess.messages)-1]
	if last.Role != "assistant" || last.Content != "hi there" || len(sess.messages) != 2 {
		t.Errorf("history = %+v; want the user message and one assistant reply", sess.messages)
	}
}

// Two empty replies end the turn with an error instead of a blank answer,
// and nothing empty is added to the history.
func TestRunAgenticLoop_RepeatedEmptyReplyIsAnError(t *testing.T) {
	model, sess, content, err := runEmptyReplyTurn(t, "", "")
	if !errors.Is(err, errEmptyReply) || content != "" {
		t.Fatalf("content = %q, err = %v; want errEmptyReply", content, err)
	}
	if model.calls != maxEmptyReplies {
		t.Errorf("model called %d times, want %d", model.calls, maxEmptyReplies)
	}
	if len(sess.messages) != 1 {
		t.Errorf("history = %+v; want only the user message", sess.messages)
	}
}

// A normal reply is unaffected.
func TestRunAgenticLoop_ReplyIsNotRetried(t *testing.T) {
	model, _, content, err := runEmptyReplyTurn(t, "hello back")
	if err != nil || content != "hello back" || model.calls != 1 {
		t.Fatalf("content = %q, err = %v, calls = %d", content, err, model.calls)
	}
}
