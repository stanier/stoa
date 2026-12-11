package ui

import (
	"fmt"
	"testing"

	"github.com/charmbracelet/bubbles/viewport"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
)

type fakeConn struct{ events chan agentproto.Event }

func (c *fakeConn) Send(agentproto.ClientMessage) error { return nil }
func (c *fakeConn) Events() <-chan agentproto.Event     { return c.events }
func (c *fakeConn) Close() error                        { return nil }

func streamTestModel(t *testing.T, earlier int) Model {
	t.Helper()
	md, err := NewMarkdownRenderer(80)
	if err != nil {
		t.Fatal(err)
	}
	m := Model{
		ready:                true,
		width:                100,
		viewport:             viewport.New(96, 40),
		markdownRenderer:     md,
		toolResultClickZones: make(map[int]ClickZone),
		expandedToolResults:  make(map[int]bool),
		tokenCountCache:      make(map[string]int),
		streamingMsgIndex:    -1,
		conn:                 &fakeConn{events: make(chan agentproto.Event, 1)},
	}
	for i := 0; i < earlier; i++ {
		m.messages = append(m.messages,
			chat.NewUserMessage(fmt.Sprintf("question %d", i)),
			chat.NewAssistantMessage(fmt.Sprintf("## Answer %d\n\nSome **markdown** with `code`.", i)))
	}
	return m
}

func chunk(s string) agentproto.Event {
	return agentproto.Event{Type: agentproto.EventTypeChunk, Chunk: &agentproto.ChunkEvent{Content: s}}
}

// While agentd streams a reply, each chunk re-renders only the reply, not
// every earlier message, and the screen matches a full render.
func TestStreaming_ChunksRenderOnlyTheStreamingMessage(t *testing.T) {
	m := streamTestModel(t, 30)
	m, _ = m.sendMessageToAgentD("next question")

	before := m.markdownRenderer.renders.Load()
	for i := 0; i < 10; i++ {
		m, _ = m.handleAgentEvent(chunk(fmt.Sprintf("word%d ", i)))
	}
	if per := (m.markdownRenderer.renders.Load() - before) / 10; per > 1 {
		t.Fatalf("each chunk rendered %d markdown messages, want 1", per)
	}
	if got, want := m.viewport.View(), fullRender(m).viewport.View(); got != want {
		t.Fatalf("streaming view differs from a full render:\n%s\n---\n%s", got, want)
	}

	// A tool step adds messages; the next part of the reply still renders alone.
	m, _ = m.handleAgentEvent(agentproto.Event{Type: agentproto.EventTypeToolResult,
		ToolResult: &agentproto.ToolResultEvent{ToolName: "read_file", Result: "contents"}})
	before = m.markdownRenderer.renders.Load()
	m, _ = m.handleAgentEvent(chunk("after the tool"))
	if n := m.markdownRenderer.renders.Load() - before; n > 1 {
		t.Fatalf("chunk after a tool step rendered %d markdown messages, want 1", n)
	}
	if got, want := m.viewport.View(), fullRender(m).viewport.View(); got != want {
		t.Fatalf("view after a tool step differs from a full render:\n%s\n---\n%s", got, want)
	}

	m, _ = m.handleAgentEvent(agentproto.Event{Type: agentproto.EventTypeDone, Done: &agentproto.DoneEvent{}})
	if m.stableRenderedCache != "" {
		t.Fatal("snapshot kept after the stream ended")
	}
}

// fullRender returns m with the viewport rebuilt from every message.
func fullRender(m Model) Model {
	m.viewport.SetContent(m.renderMessages())
	m.viewport.GotoBottom()
	return m
}
