package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stanier/stoa/internal/config"
	"github.com/stanier/stoa/internal/skills"
)

// fakeSSEServer is a minimal MCP server over the HTTP+SSE transport: requests
// arrive by POST /message and responses go out on the newest GET /sse stream.
type fakeSSEServer struct {
	*httptest.Server

	mu      sync.Mutex
	out     chan []byte   // current stream's outbox
	closeCh chan struct{} // closing it ends the current stream

	streams  atomic.Int32 // GET /sse requests seen
	hangFrom int32        // from this stream on, initialize gets no answer (0: never)
	calls    atomic.Int32 // tools/call requests answered
	down     atomic.Bool  // refuse new streams, as a server that isn't up yet
}

func newFakeSSEServer(t *testing.T) *fakeSSEServer {
	f := &fakeSSEServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", f.handleStream)
	mux.HandleFunc("/message", f.handleMessage)
	f.Server = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.dropStream()
		f.Close()
	})
	return f
}

func (f *fakeSSEServer) handleStream(w http.ResponseWriter, r *http.Request) {
	if f.down.Load() {
		http.Error(w, "starting", http.StatusServiceUnavailable)
		return
	}
	f.streams.Add(1)
	out := make(chan []byte, 16)
	closeCh := make(chan struct{})
	f.mu.Lock()
	f.out, f.closeCh = out, closeCh
	f.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	for {
		select {
		case data := <-out:
			fmt.Fprintf(w, "data: %s\n\n", data)
			w.(http.Flusher).Flush()
		case <-closeCh:
			return
		case <-r.Context().Done():
			return
		}
	}
}

// dropStream ends the current SSE stream, as a crashed server would.
func (f *fakeSSEServer) dropStream() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closeCh != nil {
		close(f.closeCh)
		f.closeCh = nil
	}
}

func (f *fakeSSEServer) handleMessage(w http.ResponseWriter, r *http.Request) {
	var req JSONRPCRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	if req.ID == nil {
		return // notification
	}
	var result any
	switch req.Method {
	case "initialize":
		if f.hangFrom > 0 && f.streams.Load() >= f.hangFrom {
			return
		}
		result = InitializeResult{ServerInfo: ServerInfo{Name: "fake"}}
	case "ping":
		result = struct{}{}
	case "tools/list":
		result = ListToolsResult{Tools: []ToolDescription{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}}
	case "tools/call":
		f.calls.Add(1)
		result = CallToolResult{Content: []ContentBlock{{Type: "text", Text: "pong"}}}
	default:
		return
	}
	raw, _ := json.Marshal(result)
	data, _ := json.Marshal(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: raw})
	f.mu.Lock()
	out := f.out
	f.mu.Unlock()
	if out != nil {
		out <- data
	}
}

// startManager connects a manager to f the way SetupMCPManager does: with a
// connect timeout that is cancelled once discovery is done.
func startManager(t *testing.T, f *fakeSSEServer) (*ServerManager, *MCPToolAdapter) {
	t.Helper()
	sm := NewServerManager(config.MCPConfig{Servers: []config.MCPServerConfig{{
		Name: "fake", Transport: "http", URL: f.URL,
	}}})
	t.Cleanup(func() { _ = sm.CloseAll() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := sm.ConnectAll(ctx); err != nil {
		cancel()
		t.Fatalf("connect: %v", err)
	}
	tools, err := sm.DiscoverTools(ctx)
	cancel()
	if err != nil || len(tools) != 1 {
		t.Fatalf("discover: %v, %v", tools, err)
	}
	return sm, tools[0].(*MCPToolAdapter)
}

func callEcho(t *testing.T, tool *MCPToolAdapter) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := tool.Execute(ctx, json.RawMessage(`{}`))
	if err != nil {
		return err
	}
	if !res.Success {
		return fmt.Errorf("%s", res.Error)
	}
	return nil
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The SSE stream used to be tied to the connect context, so an HTTP MCP
// server's tools broke as soon as start-up finished.
func TestHTTPServer_ToolsWorkAfterConnectContextEnds(t *testing.T) {
	f := newFakeSSEServer(t)
	_, tool := startManager(t, f)
	time.Sleep(50 * time.Millisecond)
	if err := callEcho(t, tool); err != nil {
		t.Fatalf("tool call after start-up: %v", err)
	}
}

// Tools registered at start-up used to keep the first client, so after a
// reconnect they called a closed connection until agentd restarted.
func TestReconnect_RegisteredToolsUseNewClient(t *testing.T) {
	f := newFakeSSEServer(t)
	sm, tool := startManager(t, f)
	first := sm.currentClient("fake")

	f.dropStream()
	sm.scheduleReconnect("fake")
	waitFor(t, "a new client", func() bool {
		c := sm.currentClient("fake")
		return c != nil && c != first
	})

	if err := callEcho(t, tool); err != nil {
		t.Fatalf("tool call after reconnect: %v", err)
	}
	if f.calls.Load() != 1 {
		t.Fatalf("server saw %d tool calls, want 1", f.calls.Load())
	}
}

// A reconnect that hangs in the handshake must not hold the manager's lock,
// and tools say the server is reconnecting instead of hanging.
func TestReconnect_HungServerDoesNotBlockManager(t *testing.T) {
	f := newFakeSSEServer(t)
	f.hangFrom = 2
	sm, tool := startManager(t, f)

	f.dropStream()
	sm.scheduleReconnect("fake")
	waitFor(t, "the reconnect to start", func() bool { return f.streams.Load() >= 2 })
	time.Sleep(50 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		_, _ = sm.GetServer("fake")
		_ = sm.ListServers()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("manager lock held while a reconnect is stuck in the handshake")
	}

	err := callEcho(t, tool)
	if err == nil {
		t.Fatal("tool call succeeded against a server that is reconnecting")
	}
}

// A server that is down when agentd starts is retried in the background, and
// its tools are registered once it comes up.
func TestStartup_ServerDownAtStartIsRetriedAndRegistered(t *testing.T) {
	f := newFakeSSEServer(t)
	f.down.Store(true)

	sm := NewServerManager(config.MCPConfig{Servers: []config.MCPServerConfig{{
		Name: "fake", Transport: "http", URL: f.URL,
	}}})
	t.Cleanup(func() { _ = sm.CloseAll() })

	late := make(chan []skills.Tool, 1)
	sm.SetLateToolsHandler(func(server string, tools []skills.Tool) {
		if server != "fake" {
			t.Errorf("late tools from %q", server)
		}
		late <- tools
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := sm.ConnectAll(ctx); err == nil {
		t.Fatal("connect succeeded while the server was down")
	}
	tools, err := sm.DiscoverTools(ctx)
	cancel()
	if err != nil || len(tools) != 0 {
		t.Fatalf("discover while down: %v, %v", tools, err)
	}

	f.down.Store(false)
	var got []skills.Tool
	select {
	case got = <-late:
	case <-time.After(10 * time.Second):
		t.Fatal("tools of the late server were never registered")
	}
	if len(got) != 1 || got[0].Name() != "mcp_fake_echo" {
		t.Fatalf("late tools = %v", got)
	}
	if err := callEcho(t, got[0].(*MCPToolAdapter)); err != nil {
		t.Fatalf("late tool call: %v", err)
	}
}

// ConnectAll dials servers in parallel, so a hung server doesn't use up the
// connect timeout of the others.
func TestConnectAll_HungServerDoesNotDelayOthers(t *testing.T) {
	good := newFakeSSEServer(t)
	hung := newFakeSSEServer(t)
	hung.hangFrom = 1

	sm := NewServerManager(config.MCPConfig{Servers: []config.MCPServerConfig{
		{Name: "hung", Transport: "http", URL: hung.URL},
		{Name: "good", Transport: "http", URL: good.URL},
	}})
	t.Cleanup(func() { _ = sm.CloseAll() })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = sm.ConnectAll(ctx) // hung fails at the deadline

	tools, err := sm.DiscoverTools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].(*MCPToolAdapter).ServerName() != "good" {
		t.Fatalf("discover = %v, %v; want the good server's tool", tools, err)
	}
}
