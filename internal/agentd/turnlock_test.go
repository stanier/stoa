package agentd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
)

// blockingLLM holds every stream open until release is closed.
type blockingLLM struct {
	calls   atomic.Int32
	started chan struct{} // gets a value per StreamMessage call
	release chan struct{}
}

func (b *blockingLLM) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "", nil
}
func (b *blockingLLM) StreamMessage(ctx context.Context, _ []chat.Message, _ []llm.Tool) (<-chan llm.StreamChunk, error) {
	b.calls.Add(1)
	b.started <- struct{}{}
	ch := make(chan llm.StreamChunk, 1)
	go func() {
		defer close(ch)
		select {
		case <-b.release:
		case <-ctx.Done():
		}
		ch <- llm.StreamChunk{Content: "done", Done: true}
	}()
	return ch, nil
}
func (b *blockingLLM) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (b *blockingLLM) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

func dialSession(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	ws, err := websocket.Dial("ws"+strings.TrimPrefix(url, "http"), "", "http://localhost/")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { ws.Close() })
	return ws
}

func sendText(t *testing.T, ws *websocket.Conn, text string) {
	t.Helper()
	msg := agentproto.ClientMessage{
		Type:        agentproto.MessageTypeSendMessage,
		SendMessage: &agentproto.SendMessagePayload{Content: text},
	}
	if err := websocket.JSON.Send(ws, msg); err != nil {
		t.Fatalf("send: %v", err)
	}
}

// nextEvent reads events until one of type typ arrives.
func nextEvent(t *testing.T, ws *websocket.Conn, typ agentproto.EventType) agentproto.Event {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var ev agentproto.Event
		if err := websocket.JSON.Receive(ws, &ev); err != nil {
			t.Fatalf("waiting for %s: %v", typ, err)
		}
		if ev.Type == typ {
			return ev
		}
	}
}

// Two connections to one session (a second tab, or a reconnect while a turn
// is running) used to get a semaphore each, so both could run the agent loop
// on the same history at once.
func TestTurnLock_SharedAcrossConnections(t *testing.T) {
	s := newTestServer(t)
	llmc := &blockingLLM{started: make(chan struct{}, 4), release: make(chan struct{})}
	s.llmClient = llmc
	sess := seedSession(s, "turnlock")

	srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		s.serveWebSocket(ws, sess, "")
	}))
	defer srv.Close()

	a := dialSession(t, srv.URL)
	sendText(t, a, "first")
	select {
	case <-llmc.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first turn never reached the LLM")
	}

	b := dialSession(t, srv.URL)
	sendText(t, b, "second, from another tab")
	ev := nextEvent(t, b, agentproto.EventTypeError)
	if ev.Error == nil || !strings.Contains(ev.Error.Message, "already being processed") {
		t.Fatalf("second connection got %+v, want a busy error", ev.Error)
	}

	close(llmc.release)
	nextEvent(t, a, agentproto.EventTypeDone)
	if n := llmc.calls.Load(); n != 1 {
		t.Fatalf("LLM called %d times, want 1", n)
	}

	// Once the turn is over, the other connection can send.
	sendText(t, b, "now it's free")
	nextEvent(t, b, agentproto.EventTypeDone)
}

// After the connection is gone, the writer stops encoding and logging every
// event of a turn that is still running.
func TestWSWriter_StopsAfterFailedSend(t *testing.T) {
	gotConn := make(chan *websocket.Conn, 1)
	hold := make(chan struct{})
	srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		gotConn <- ws
		<-hold
	}))
	defer srv.Close()
	defer close(hold)
	_ = dialSession(t, srv.URL)

	serverSide := <-gotConn
	w := &wsWriter{ws: serverSide}
	w.send(agentproto.Event{Type: agentproto.EventTypeChunk})
	if w.broken {
		t.Fatal("writer marked broken on a live connection")
	}
	serverSide.Close()
	for i := 0; i < 3; i++ {
		w.send(agentproto.Event{Type: agentproto.EventTypeChunk})
	}
	if !w.broken {
		t.Fatal("writer not marked broken after sending on a closed connection")
	}
}

// ACP runs on one session take the same turn lock as WebSocket turns: a
// second run waits for the first instead of running a second loop.
func TestTurnLock_ACPRunsWaitForEachOther(t *testing.T) {
	s := newTestServer(t)
	llmc := &blockingLLM{started: make(chan struct{}, 4), release: make(chan struct{})}
	s.llmClient = llmc
	sess := seedSession(s, "acp-lock")

	done := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		go func() {
			s.runACPSync(context.Background(), &ACPRun{}, sess, "hi")
			done <- struct{}{}
		}()
	}

	<-llmc.started
	select {
	case <-llmc.started:
		t.Fatal("second ACP run started a loop while the first was running")
	case <-time.After(200 * time.Millisecond):
	}
	llmc.release <- struct{}{}
	<-done
	select {
	case <-llmc.started:
	case <-time.After(5 * time.Second):
		t.Fatal("second ACP run never started")
	}
	llmc.release <- struct{}{}
	<-done
}

func TestTurnLock_ACPRunGivesUpWhenCancelled(t *testing.T) {
	s := newTestServer(t)
	s.llmClient = &blockingLLM{started: make(chan struct{}, 1), release: make(chan struct{})}
	sess := seedSession(s, "acp-busy")
	sess.turnSem <- struct{}{} // a WebSocket turn is running
	defer func() { <-sess.turnSem }()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	run := &ACPRun{}
	s.runACPSync(ctx, run, sess, "hi")
	if run.Status != ACPRunStatusFailed || !strings.Contains(run.Error, "running turn") {
		t.Fatalf("run = %q %q, want failed while waiting for the running turn", run.Status, run.Error)
	}
}

// Clear, compact and restore rewrite the history, so they refuse while a
// turn is running instead of losing what the turn appends.
func TestTurnLock_HistoryRewritesRefuseDuringTurn(t *testing.T) {
	s := newTestServer(t)
	sess := seedSession(s, "rewrite")
	c := NewLocalClient(s)
	ctx := context.Background()

	sess.turnSem <- struct{}{} // a turn is running

	for name, h := range map[string]func(http.ResponseWriter, *http.Request, *Session){
		"clear":   s.handleClearSession,
		"compact": s.handleCompactSession,
		"restore": s.handleRestoreMessages,
	} {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"messages":[]}`)), sess)
		if rec.Code != http.StatusConflict {
			t.Errorf("%s during a turn: status %d, want 409", name, rec.Code)
		}
	}
	if err := c.ClearSession(ctx, sess.id); !errors.Is(err, errTurnRunning) {
		t.Errorf("LocalClient clear: %v, want errTurnRunning", err)
	}
	if _, err := c.CompactSession(ctx, sess.id); err == nil {
		t.Error("LocalClient compact ran during a turn")
	}
	if err := c.RestoreMessages(ctx, sess.id, nil); !errors.Is(err, errTurnRunning) {
		t.Errorf("LocalClient restore: %v, want errTurnRunning", err)
	}

	<-sess.turnSem // turn over
	if err := c.ClearSession(ctx, sess.id); err != nil {
		t.Fatalf("clear after the turn: %v", err)
	}
	rec := httptest.NewRecorder()
	s.handleClearSession(rec, httptest.NewRequest(http.MethodPost, "/", nil), sess)
	if rec.Code >= 400 {
		t.Fatalf("HTTP clear after the turn: %d %s", rec.Code, rec.Body.String())
	}
	if !sess.tryTurn() {
		t.Fatal("turn lock left held after a rewrite")
	}
	sess.endTurn()
}
