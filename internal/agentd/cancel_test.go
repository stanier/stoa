package agentd

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
)

// stuckLLM is a fake model whose first call waits until its context is
// cancelled; later calls reply "all done".
type stuckLLM struct {
	mu      sync.Mutex
	calls   [][]chat.Message
	started chan struct{}
}

func (c *stuckLLM) StreamMessage(ctx context.Context, msgs []chat.Message, _ []llm.Tool) (<-chan llm.StreamChunk, error) {
	c.mu.Lock()
	n := len(c.calls)
	c.calls = append(c.calls, append([]chat.Message(nil), msgs...))
	c.mu.Unlock()
	if n == 0 {
		close(c.started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Second):
			return nil, errors.New("not cancelled")
		}
	}
	ch := make(chan llm.StreamChunk, 1)
	ch <- llm.StreamChunk{Content: "all done", Done: true}
	close(ch)
	return ch, nil
}
func (c *stuckLLM) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "", nil
}
func (c *stuckLLM) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (c *stuckLLM) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

func (c *stuckLLM) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

// exerciseCancel cancels a turn whose model call hangs, then continues it.
func exerciseCancel(t *testing.T, client agentproto.Client, llmc *stuckLLM) {
	t.Helper()
	ctx := context.Background()
	id, err := client.CreateSession(ctx, agentproto.SessionConfig{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	conn, err := client.Connect(ctx, id)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer conn.Close()

	if err := conn.Send(agentproto.ClientMessage{
		Type:        agentproto.MessageTypeSendMessage,
		SendMessage: &agentproto.SendMessagePayload{Content: "build the thing"},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-llmc.started:
	case <-time.After(5 * time.Second):
		t.Fatal("model was never called")
	}
	if err := conn.Send(agentproto.ClientMessage{Type: agentproto.MessageTypeCancel}); err != nil {
		t.Fatal(err)
	}
	events := turnEvents(t, conn)
	e := findEvent(events, agentproto.EventTypeError)
	if e == nil || e.Error == nil || !strings.Contains(e.Error.Message, "turn cancelled") {
		t.Fatalf("cancelled turn error = %+v", e)
	}

	// The user's message is kept, so the turn can be continued.
	if err := conn.Send(agentproto.ClientMessage{Type: agentproto.MessageTypeContinue}); err != nil {
		t.Fatal(err)
	}
	events = turnEvents(t, conn)
	if e := findEvent(events, agentproto.EventTypeError); e != nil {
		t.Fatalf("continue after cancel: %+v", e.Error)
	}
	if d := findEvent(events, agentproto.EventTypeDone); d.Done == nil || d.Done.FullContent != "all done" {
		t.Fatalf("continued turn done = %+v", d.Done)
	}
	if llmc.callCount() != 2 {
		t.Fatalf("LLM calls = %d, want 2", llmc.callCount())
	}
	llmc.mu.Lock()
	second := llmc.calls[1]
	llmc.mu.Unlock()
	found := false
	for _, m := range second {
		if m.Role == chat.RoleUser && m.Content == "build the thing" {
			found = true
		}
	}
	if !found {
		t.Error("continued call lost the user's message")
	}
}

func TestCancel_OverWebSocket(t *testing.T) {
	s := newTestServer(t)
	llmc := &stuckLLM{started: make(chan struct{})}
	s.llmClient = llmc
	ts := httptest.NewServer(s.Router())
	defer ts.Close()
	exerciseCancel(t, agentproto.NewWSClient(ts.URL), llmc)
}

func TestCancel_LocalClient(t *testing.T) {
	s := newTestServer(t)
	llmc := &stuckLLM{started: make(chan struct{})}
	s.llmClient = llmc
	exerciseCancel(t, NewLocalClient(s), llmc)
}

func TestTurnError(t *testing.T) {
	sess := newSession("s", "", "", "", "", nil)
	other := errors.New("boom")
	if cancelTurn(sess) {
		t.Error("cancelTurn reported a turn with none running")
	}
	if got := turnError(sess, other); got != other {
		t.Errorf("turnError = %v, want boom", got)
	}

	ctx, finish := trackTurn(context.Background(), sess)
	if !cancelTurn(sess) {
		t.Fatal("cancelTurn found no running turn")
	}
	if ctx.Err() == nil {
		t.Error("turn context not cancelled")
	}
	finish()
	if got := turnError(sess, other); !errors.Is(got, errTurnCancelled) {
		t.Errorf("turnError after cancel = %v", got)
	}
	if got := turnError(sess, nil); got != nil {
		t.Errorf("turnError(nil) = %v", got)
	}

	// The next turn starts with the cancel cleared.
	_, finish = trackTurn(context.Background(), sess)
	finish()
	if got := turnError(sess, other); got != other {
		t.Errorf("turnError on the next turn = %v, want boom", got)
	}
}

// A client may send its next message as soon as it sees "done"; agentd must
// not refuse it as "already being processed".
func TestNextMessageRightAfterDone(t *testing.T) {
	for name, mk := range map[string]func(*Server) (agentproto.Client, func()){
		"websocket": func(s *Server) (agentproto.Client, func()) {
			ts := httptest.NewServer(s.Router())
			return agentproto.NewWSClient(ts.URL), ts.Close
		},
		"local": func(s *Server) (agentproto.Client, func()) { return NewLocalClient(s), func() {} },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t)
			s.llmClient = &longRunLLM{reply: func(int) llm.StreamChunk { return llm.StreamChunk{Content: "ok"} }}
			client, stop := mk(s)
			defer stop()
			ctx := context.Background()
			id, err := client.CreateSession(ctx, agentproto.SessionConfig{})
			if err != nil {
				t.Fatal(err)
			}
			conn, err := client.Connect(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			for i := 0; i < 100; i++ {
				if err := conn.Send(agentproto.ClientMessage{
					Type:        agentproto.MessageTypeSendMessage,
					SendMessage: &agentproto.SendMessagePayload{Content: "hi"},
				}); err != nil {
					t.Fatal(err)
				}
				events := turnEvents(t, conn)
				if e := findEvent(events, agentproto.EventTypeError); e != nil {
					t.Fatalf("message %d: %+v", i, e.Error)
				}
			}
		})
	}
}
