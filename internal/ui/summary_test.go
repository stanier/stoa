package ui

import (
	"context"
	"strings"
	"testing"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
)

// recordingClient records the messages of the last StreamMessage call.
type recordingClient struct{ got []chat.Message }

func (c *recordingClient) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "", nil
}
func (c *recordingClient) StreamMessage(_ context.Context, msgs []chat.Message, _ []llm.Tool) (<-chan llm.StreamChunk, error) {
	c.got = append([]chat.Message(nil), msgs...)
	ch := make(chan llm.StreamChunk)
	close(ch)
	return ch, nil
}
func (c *recordingClient) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (c *recordingClient) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

// After a standalone compaction, the summary must reach the model and the
// on-screen notice must not.
func TestStreamFromLLM_SendsCompactionSummary(t *testing.T) {
	client := &recordingClient{}
	m := &Model{llmClient: client}
	m.messages = []chat.Message{
		chat.NewSystemMessage("system"),
		chat.NewSummaryMessage("we renamed the config loader"),
		chat.NewUserMessage("recent question"),
		chat.NewSummaryMessage(chat.CompactedTUINotice),
		chat.NewUserMessage("what did we rename?"),
	}
	for range m.streamFromLLM() {
	}

	var summaries, notices int
	for _, msg := range client.got {
		if msg.Role == chat.RoleSummary {
			t.Errorf("summary role sent to the model: %q", msg.Content)
		}
		if strings.HasPrefix(msg.Content, chat.SummaryPrefix) {
			summaries++
			if msg.Role != chat.RoleUser || !strings.Contains(msg.Content, "config loader") {
				t.Errorf("summary sent as %q: %q", msg.Role, msg.Content)
			}
		}
		if strings.Contains(msg.Content, chat.CompactedTUINotice) {
			notices++
		}
	}
	if summaries != 1 || notices != 0 {
		t.Fatalf("got %d summaries and %d notices in %d messages", summaries, notices, len(client.got))
	}
}
