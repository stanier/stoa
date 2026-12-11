//go:build e2e

// Package e2e runs whole stoa processes against a scripted fake model and
// checks real outcomes: what the client receives over the WebSocket, what the
// model was sent, what tools did on disk, and what survives a restart.
//
// Run with `make e2e` (or `go test -tags e2e ./e2e/...`). The tests build the
// binaries they need once, into a temporary directory, unless STOA_E2E_BIN
// points at a directory that already holds them.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/net/websocket"

	"github.com/stanier/stoa/e2e/fakellm"
	"github.com/stanier/stoa/internal/agentproto"
)

// binaries the suite needs, by ./cmd/<name>.
var binaries = []string{"agentd", "auth-admin", "mcp-time", "mcp-filesystem", "authd", "local-idp", "webd", "apikeyd"}

var binDir string

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	if dir := os.Getenv("STOA_E2E_BIN"); dir != "" {
		binDir = dir
		return m.Run()
	}
	dir, err := os.MkdirTemp("", "stoa-e2e-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: temp dir:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	binDir = dir
	start := time.Now()
	for _, b := range binaries {
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, b), "./cmd/"+b)
		cmd.Dir = ".."
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: build %s: %v\n%s", b, err, out)
			return 1
		}
	}
	fmt.Fprintf(os.Stderr, "e2e: built %d binaries in %s\n", len(binaries), time.Since(start).Round(time.Millisecond))
	return m.Run()
}

func bin(name string) string { return filepath.Join(binDir, name) }

// ---------------------------------------------------------------------------
// agentd process
// ---------------------------------------------------------------------------

// agentdOpts configures one agentd instance. The zero value runs agentd with
// no MCP servers, permissions off and compaction off.
type agentdOpts struct {
	// MCP adds the mcp-time ("time") and mcp-filesystem ("fs", rooted at
	// Workspace) stdio servers.
	MCP bool
	// Permissions turns the permission system on (writes need approval).
	Permissions bool
	// CompactThreshold > 0 turns auto-compaction on at that token count.
	CompactThreshold int
	KeepRecent       int
	// Postgres stores sessions in a fresh, migrated database instead of
	// AGENTD_SESSION_DIR files. Needs STOA_E2E_DATABASE_URL; see usePostgres.
	Postgres bool
	// ExtraYAML is appended to the generated config.yaml.
	ExtraYAML string
	// AuthdURL turns authentication on: agentd checks every request's token
	// with this authd instead of running with AGENTD_NO_AUTH.
	AuthdURL string
}

type agentd struct {
	t         *testing.T
	llm       *fakellm.Server
	opts      agentdOpts
	home      string // HOME for the process; config under .config/stoa
	SessDir   string
	Workspace string
	logPath   string
	dbURL     string
	addr      string
	cmd       *exec.Cmd
	exited    chan struct{}
}

// startAgentd writes a config, starts agentd and waits until it serves HTTP
// (and, with MCP on, until MCP tools are discovered).
func startAgentd(t *testing.T, llm *fakellm.Server, opts agentdOpts) *agentd {
	t.Helper()
	root := t.TempDir()
	a := &agentd{
		t:         t,
		llm:       llm,
		opts:      opts,
		home:      filepath.Join(root, "home"),
		SessDir:   filepath.Join(root, "sessions"),
		Workspace: filepath.Join(root, "workspace"),
		logPath:   filepath.Join(root, "agentd.log"),
	}
	for _, d := range []string{a.home, a.SessDir, a.Workspace, filepath.Join(a.home, ".config", "stoa")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(a.home, ".config", "stoa", "config.yaml"), []byte(a.config()), 0o600); err != nil {
		t.Fatal(err)
	}
	if opts.Postgres {
		a.dbURL = freshDatabase(t)
		migrate := exec.Command(bin("auth-admin"), "agentd", "migrate", "up")
		migrate.Env = append(cleanEnv(), "HOME="+a.home, "AGENTD_MIGRATE_DATABASE_URL="+a.dbURL)
		if out, err := migrate.CombinedOutput(); err != nil {
			t.Fatalf("migrate agentd db: %v\n%s", err, out)
		}
	}
	a.start()
	t.Cleanup(func() {
		a.stop()
		if t.Failed() {
			if b, err := os.ReadFile(a.logPath); err == nil {
				t.Logf("agentd log (%s):\n%s", a.logPath, tail(string(b), 120))
			}
		}
	})
	return a
}

func (a *agentd) config() string {
	var b strings.Builder
	fmt.Fprintf(&b, `llm:
  default: fake
  providers:
    - name: fake
      type: openai
      model: %s
      api_url: %s
      api_key_env: FAKE_LLM_API_KEY
      max_tokens: 1024
logging:
  level: debug
  log_file: %s
trace:
  enabled: false
prompts:
  enabled: false
`, fakellm.DefaultModel, a.llm.URL(), a.logPath)
	fmt.Fprintf(&b, "permissions:\n  enabled: %v\n  default_rank: 2\n  approval_timeout: 20s\n", a.opts.Permissions)
	if a.opts.CompactThreshold > 0 {
		keep := a.opts.KeepRecent
		if keep == 0 {
			keep = 2
		}
		fmt.Fprintf(&b, "compaction:\n  enabled: true\n  compact_threshold: %d\n  max_tokens: %d\n  keep_recent: %d\n  strategy: sliding_window\n",
			a.opts.CompactThreshold, a.opts.CompactThreshold*2, keep)
	} else {
		b.WriteString("compaction:\n  enabled: false\n")
	}
	if a.opts.MCP {
		fmt.Fprintf(&b, `mcp:
  enabled: true
  servers:
    - name: time
      transport: stdio
      command: %s
      policies:
        - tool_pattern: "mcp_time_*"
          rank: 0
          reason: read-only
    - name: fs
      transport: stdio
      command: %s
      args: ["-root", %q]
      policies:
        - tool_pattern: "mcp_fs_write_file"
          rank: 2
          reason: writes need approval
        - tool_pattern: "mcp_fs_read_file"
          rank: 0
          reason: reads are fine
        - tool_pattern: "mcp_fs_list_directory"
          rank: 1
          reason: listings are shown to the user
`, bin("mcp-time"), bin("mcp-filesystem"), a.Workspace)
	}
	b.WriteString(a.opts.ExtraYAML)
	return b.String()
}

func (a *agentd) start() {
	t := a.t
	t.Helper()
	// Keep the address across restarts, so clients (and webd) reconnect to
	// the same place.
	if a.addr == "" {
		a.addr = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	}
	_, port, _ := strings.Cut(a.addr, ":")
	cmd := exec.Command(bin("agentd"), "-port", port)
	cmd.Env = append(cleanEnv(),
		"HOME="+a.home,
		"AGENTD_SESSION_DIR="+a.SessDir,
		"FAKE_LLM_API_KEY=fake-key",
	)
	if a.opts.AuthdURL != "" {
		cmd.Env = append(cmd.Env, "AGENTD_AUTHD_URL="+a.opts.AuthdURL)
	} else {
		cmd.Env = append(cmd.Env, "AGENTD_NO_AUTH=true")
	}
	if a.dbURL != "" {
		cmd.Env = append(cmd.Env, "AGENTD_DATABASE_URL="+a.dbURL)
	}
	logf, err := os.OpenFile(a.logPath+".stdout", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start agentd: %v", err)
	}
	a.cmd = cmd
	a.exited = make(chan struct{})
	go func() { _ = cmd.Wait(); _ = logf.Close(); close(a.exited) }()

	deadline := time.Now().Add(20 * time.Second)
	for {
		select {
		case <-a.exited:
			b, _ := os.ReadFile(a.logPath + ".stdout")
			t.Fatalf("agentd exited during startup:\n%s", tail(string(b), 60))
		default:
		}
		resp, err := http.Get(a.url("/acp/ping"))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("agentd did not become ready on %s", a.addr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if a.opts.MCP {
		a.waitForTools("mcp_time_current_time", "mcp_fs_write_file")
	}
}

// stop sends SIGTERM and waits for a clean exit.
func (a *agentd) stop() {
	if a.cmd == nil || a.cmd.Process == nil {
		return
	}
	select {
	case <-a.exited:
		return
	default:
	}
	_ = a.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-a.exited:
	case <-time.After(15 * time.Second):
		_ = a.cmd.Process.Kill()
		<-a.exited
		a.t.Errorf("agentd did not exit within 15s of SIGTERM")
	}
}

// restart stops agentd and starts it again with the same config, HOME and
// session directory.
func (a *agentd) restart() {
	a.t.Helper()
	a.stop()
	a.start()
}

func (a *agentd) url(path string) string { return "http://" + a.addr + path }

func (a *agentd) waitForTools(names ...string) {
	t := a.t
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var tools []struct{ Name string }
		a.getJSON("/tools", &tools)
		have := map[string]bool{}
		for _, tl := range tools {
			have[tl.Name] = true
		}
		missing := ""
		for _, n := range names {
			if !have[n] {
				missing = n
				break
			}
		}
		if missing == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("tool %s never appeared in /tools (have %v)", missing, have)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (a *agentd) getJSON(path string, out any) {
	a.t.Helper()
	resp, err := http.Get(a.url(path))
	if err != nil {
		a.t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		a.t.Fatalf("GET %s: %d %s", path, resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		a.t.Fatalf("GET %s: decode: %v\n%s", path, err, body)
	}
}

func (a *agentd) createSession(cfg agentproto.SessionConfig) string {
	a.t.Helper()
	body, _ := json.Marshal(cfg)
	resp, err := http.Post(a.url("/sessions"), "application/json", bytes.NewReader(body))
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		a.t.Fatalf("POST /sessions: %d %s", resp.StatusCode, raw)
	}
	var out agentproto.CreateSessionResponse
	if err := json.Unmarshal(raw, &out); err != nil || out.SessionID == "" {
		a.t.Fatalf("POST /sessions: %v %s", err, raw)
	}
	return out.SessionID
}

// storedMessage mirrors chat.Message's JSON shape.
type storedMessage struct {
	Role    string
	Content string
}

func (a *agentd) messages(id string) []storedMessage {
	var msgs []storedMessage
	a.getJSON("/sessions/"+id+"/messages", &msgs)
	return msgs
}

func (a *agentd) sessions() []agentproto.SessionInfo {
	var out []agentproto.SessionInfo
	a.getJSON("/sessions", &out)
	return out
}

// ---------------------------------------------------------------------------
// WebSocket client
// ---------------------------------------------------------------------------

type wsClient struct {
	t      *testing.T
	ws     *websocket.Conn
	events chan agentproto.Event
	errs   chan error
}

func (a *agentd) dial(id string) *wsClient {
	a.t.Helper()
	ws, err := websocket.Dial("ws://"+a.addr+"/sessions/"+id+"/ws", "", "http://"+a.addr)
	if err != nil {
		a.t.Fatalf("dial ws: %v", err)
	}
	return newWSClient(a.t, ws)
}

// newWSClient reads events from ws in the background.
func newWSClient(t *testing.T, ws *websocket.Conn) *wsClient {
	c := &wsClient{t: t, ws: ws, events: make(chan agentproto.Event, 256), errs: make(chan error, 1)}
	go func() {
		for {
			var raw string
			if err := websocket.Message.Receive(ws, &raw); err != nil {
				c.errs <- err
				close(c.events)
				return
			}
			var ev agentproto.Event
			if err := json.Unmarshal([]byte(raw), &ev); err != nil {
				c.errs <- fmt.Errorf("bad event %q: %w", raw, err)
				continue
			}
			c.events <- ev
		}
	}()
	t.Cleanup(func() { _ = ws.Close() })
	return c
}

func (c *wsClient) sendRaw(msg agentproto.ClientMessage) {
	c.t.Helper()
	b, _ := json.Marshal(msg)
	if err := websocket.Message.Send(c.ws, string(b)); err != nil {
		c.t.Fatalf("ws send: %v", err)
	}
}

func (c *wsClient) send(content string) {
	c.t.Helper()
	c.sendRaw(agentproto.ClientMessage{
		Type:        agentproto.MessageTypeSendMessage,
		SendMessage: &agentproto.SendMessagePayload{Content: content},
	})
}

func (c *wsClient) respondPerm(requestID string, approved bool) {
	c.t.Helper()
	c.sendRaw(agentproto.ClientMessage{
		Type:         agentproto.MessageTypePermResponse,
		PermResponse: &agentproto.PermResponsePayload{RequestID: requestID, Approved: approved},
	})
}

// next returns the next event, failing the test after timeout.
func (c *wsClient) next(timeout time.Duration) agentproto.Event {
	c.t.Helper()
	select {
	case ev, ok := <-c.events:
		if !ok {
			c.t.Fatalf("ws closed: %v", <-c.errs)
		}
		return ev
	case <-time.After(timeout):
		c.t.Fatalf("no event within %s", timeout)
	}
	return agentproto.Event{}
}

// turn collects events until (and including) the done event. onEvent, if
// set, sees every event as it arrives (e.g. to answer permission requests).
type turn struct {
	Events []agentproto.Event
	Done   *agentproto.DoneEvent
}

func (c *wsClient) untilDone(onEvent func(agentproto.Event)) turn {
	c.t.Helper()
	var tr turn
	deadline := time.Now().Add(45 * time.Second)
	for {
		ev := c.next(time.Until(deadline))
		tr.Events = append(tr.Events, ev)
		if onEvent != nil {
			onEvent(ev)
		}
		if ev.Type == agentproto.EventTypeDone {
			tr.Done = ev.Done
			return tr
		}
	}
}

func (tr turn) ofType(typ agentproto.EventType) []agentproto.Event {
	var out []agentproto.Event
	for _, ev := range tr.Events {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func (tr turn) chunkText() string {
	var b strings.Builder
	for _, ev := range tr.ofType(agentproto.EventTypeChunk) {
		b.WriteString(ev.Chunk.Content)
	}
	return b.String()
}

func (tr turn) errors() []string {
	var out []string
	for _, ev := range tr.ofType(agentproto.EventTypeError) {
		out = append(out, ev.Error.Message)
	}
	return out
}

// ---------------------------------------------------------------------------
// Postgres
// ---------------------------------------------------------------------------

// dbEnv names an admin connection URL (any database, e.g. .../postgres) on
// a server where the user may CREATE DATABASE. Each agentd instance gets its
// own database, dropped at the end of the test.
const dbEnv = "STOA_E2E_DATABASE_URL"

// forEachStore runs fn once with file-backed sessions and, when dbEnv is
// set, once more with Postgres-backed sessions.
func forEachStore(t *testing.T, fn func(t *testing.T, postgres bool)) {
	t.Run("file", func(t *testing.T) { fn(t, false) })
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv(dbEnv) == "" {
			t.Skip(dbEnv + " not set; skipping Postgres-backed run")
		}
		fn(t, true)
	})
}

func freshDatabase(t *testing.T) string {
	t.Helper()
	admin := os.Getenv(dbEnv)
	if admin == "" {
		t.Skip(dbEnv + " not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("connect %s: %v", dbEnv, err)
	}
	defer conn.Close(context.Background())
	name := fmt.Sprintf("stoa_e2e_%d_%d", time.Now().UnixNano(), rand.IntN(1000))
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, admin)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		_, _ = c.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// cleanEnv drops variables that would point agentd at real services.
func cleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(k, "AGENTD_"), strings.HasPrefix(k, "ANTHROPIC_"), strings.HasPrefix(k, "OPENAI_"),
			strings.HasPrefix(k, "GATEWAY_"), k == "HOME", strings.HasSuffix(k, "_PROXY"), strings.HasSuffix(k, "_proxy"):
			continue
		}
		out = append(out, kv)
	}
	return out
}

func tail(s string, lines int) string {
	parts := strings.Split(s, "\n")
	if len(parts) > lines {
		parts = parts[len(parts)-lines:]
	}
	return strings.Join(parts, "\n")
}

// requireNoUnmatched fails if agentd made model calls the script didn't expect.
func requireNoUnmatched(t *testing.T, llm *fakellm.Server) {
	t.Helper()
	for _, r := range llm.Unmatched() {
		t.Errorf("unexpected model call: stream=%v last user=%q roles=%v", r.Stream, r.LastUser(), r.Roles())
	}
}
