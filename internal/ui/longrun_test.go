package ui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/stanier/stoa/internal/agentproto"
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

// fakeConn records what the TUI sends to agentd.
type fakeConn struct {
	sent   []agentproto.ClientMessage
	events chan agentproto.Event
}

func (c *fakeConn) Send(msg agentproto.ClientMessage) error {
	c.sent = append(c.sent, msg)
	return nil
}
func (c *fakeConn) Events() <-chan agentproto.Event { return c.events }
func (c *fakeConn) Close() error                    { return nil }

// A step_budget event tells the person how to go on, and /continue sends
// agentd a continue message.
func TestStepBudget_NoticeAndContinue(t *testing.T) {
	conn := &fakeConn{events: make(chan agentproto.Event, 1)}
	m := Model{conn: conn, textarea: textarea.New()}

	m, _ = m.handleAgentEvent(agentproto.Event{
		Type:       agentproto.EventTypeStepBudget,
		StepBudget: &agentproto.StepBudgetEvent{StepsUsed: 10, MaxSteps: 10, OpenTasks: 2},
	})
	last := m.messages[len(m.messages)-1]
	if !strings.Contains(last.Content, "Paused after 10 steps with 2 open tasks") || !strings.Contains(last.Content, "/continue") {
		t.Fatalf("notice = %q", last.Content)
	}

	m.textarea.SetValue("/continue")
	m, cmd := handleKeyEnter(m)
	if !m.isStreaming || cmd == nil {
		t.Fatalf("/continue did not start a turn (streaming=%v)", m.isStreaming)
	}
	conn.events <- agentproto.Event{Type: agentproto.EventTypeDone}
	cmd()
	if len(conn.sent) != 1 || conn.sent[0].Type != agentproto.MessageTypeContinue {
		t.Fatalf("sent %+v, want one continue", conn.sent)
	}
}

// Ctrl+C while agentd is working sends cancel; a second press still quits.
func TestCtrlC_CancelsRunningTurn(t *testing.T) {
	conn := &fakeConn{events: make(chan agentproto.Event, 1)}
	m := Model{conn: conn, textarea: textarea.New(), isStreaming: true}

	m, cmd := handleKeyCtrlC(m)
	if !m.ctrlCPending || cmd == nil {
		t.Fatalf("first Ctrl+C: pending=%v cmd=%v", m.ctrlCPending, cmd != nil)
	}
	batch, ok := cmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("first Ctrl+C returned %T, want a batch", cmd())
	}
	if len(batch) != 2 || batch[0] == nil {
		t.Fatalf("batch = %d commands", len(batch))
	}
	batch[0]() // the cancel; batch[1] is the quit timer
	if len(conn.sent) != 1 || conn.sent[0].Type != agentproto.MessageTypeCancel {
		t.Fatalf("sent %+v, want one cancel", conn.sent)
	}

	// Without a running turn, Ctrl+C sends nothing.
	idle := Model{conn: &fakeConn{}, textarea: textarea.New()}
	idle, _ = handleKeyCtrlC(idle)
	if got := idle.conn.(*fakeConn).sent; len(got) != 0 {
		t.Errorf("idle Ctrl+C sent %+v", got)
	}
}
