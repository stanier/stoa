//go:build e2e

package e2e

// Full-stack checks: a browser-like client logs in through webd, authd and
// local-idp (a real OIDC login with a username and password), then chats
// through webd's API and WebSocket proxy to an agentd that checks every
// request with authd. Needs STOA_E2E_DATABASE_URL for authd's and
// local-idp's databases; agentd itself uses session files.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/stanier/stoa/e2e/fakellm"
	"github.com/stanier/stoa/internal/agentproto"
)

// proc is a stoa service other than agentd, started for one test.
type proc struct {
	t       *testing.T
	name    string
	cmd     *exec.Cmd
	exited  chan struct{}
	logPath string
}

// startProc runs bin(name) with args and env, and waits until ready answers
// with any HTTP status below 500.
func startProc(t *testing.T, name string, args, env []string, ready string) *proc {
	t.Helper()
	p := &proc{t: t, name: name, logPath: filepath.Join(t.TempDir(), name+".log")}
	logf, err := os.Create(p.logPath)
	if err != nil {
		t.Fatal(err)
	}
	p.cmd = exec.Command(bin(name), args...)
	p.cmd.Env = append(cleanEnv(), env...)
	p.cmd.Stdout, p.cmd.Stderr = logf, logf
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	p.exited = make(chan struct{})
	go func() { _ = p.cmd.Wait(); _ = logf.Close(); close(p.exited) }()
	t.Cleanup(func() {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.exited:
		case <-time.After(10 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.exited
		}
		if t.Failed() {
			b, _ := os.ReadFile(p.logPath)
			t.Logf("%s log:\n%s", name, tail(string(b), 60))
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		select {
		case <-p.exited:
			b, _ := os.ReadFile(p.logPath)
			t.Fatalf("%s exited during startup:\n%s", name, tail(string(b), 40))
		default:
		}
		if resp, err := http.Get(ready); err == nil {
			resp.Body.Close()
			if resp.StatusCode < 500 {
				return p
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not become ready at %s", name, ready)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func authAdmin(t *testing.T, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin("auth-admin"), args...)
	cmd.Env = append(cleanEnv(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("auth-admin %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// stack is local-idp + authd + agentd + webd wired together.
type stack struct {
	t      *testing.T
	llm    *fakellm.Server
	agentd *agentd
	authd  string // base URL
	webd   string // base URL
}

const testPassword = "e2e-password-not-secret"

func startStack(t *testing.T, llm *fakellm.Server, users ...string) *stack {
	t.Helper()
	idpDB, authdDB, keysDB := freshDatabase(t), freshDatabase(t), freshDatabase(t)
	idpPort, authdPort, webdPort, keysPort := freePort(t), freePort(t), freePort(t), freePort(t)
	idpURL := fmt.Sprintf("http://127.0.0.1:%d", idpPort)
	keysURL := fmt.Sprintf("http://127.0.0.1:%d", keysPort)
	authdURL := fmt.Sprintf("http://127.0.0.1:%d", authdPort)
	webdURL := fmt.Sprintf("http://127.0.0.1:%d", webdPort)
	const secret = "e2e-client-secret"
	const keysAdmin = "e2e-apikeyd-admin"

	idpEnv := []string{"LOCAL_IDP_MIGRATE_DATABASE_URL=" + idpDB}
	authAdmin(t, idpEnv, "idp", "migrate", "up")
	for _, u := range users {
		authAdmin(t, idpEnv, "idp", "user", "create", "--username", u,
			"--email", u+"@example.com", "--password", testPassword, "--name", u)
	}
	authAdmin(t, []string{"AUTHD_MIGRATE_DATABASE_URL=" + authdDB}, "authd", "migrate", "up")

	startProc(t, "local-idp",
		[]string{"-port", fmt.Sprint(idpPort), "-issuer", idpURL, "-client-id", "stoa",
			"-redirect-uris", authdURL + "/oauth/callback"},
		[]string{"LOCAL_IDP_DATABASE_URL=" + idpDB, "AUTHD_OAUTH_LOCAL_CLIENT_SECRET=" + secret},
		idpURL+"/healthz")

	// apikeyd provisions each user's inference key at login.
	startProc(t, "apikeyd", nil,
		[]string{"APIKEYD_DATABASE_URL=" + keysDB, "APIKEYD_PORT=" + fmt.Sprint(keysPort),
			"APIKEYD_EXTERNAL_URL=" + keysURL, "APIKEYD_AUTHD_URL=" + authdURL, "APIKEYD_ADMIN_TOKEN=" + keysAdmin},
		keysURL+"/healthz")

	authdCfg := filepath.Join(t.TempDir(), "authd.yaml")
	if err := os.WriteFile(authdCfg, []byte(fmt.Sprintf(
		"providers:\n  - id: local\n    issuer_url: %s\n    client_id: stoa\n", idpURL)), 0o600); err != nil {
		t.Fatal(err)
	}
	startProc(t, "authd",
		[]string{"-port", fmt.Sprint(authdPort), "-external-url", authdURL},
		[]string{"AUTHD_DATABASE_URL=" + authdDB, "AUTHD_CONFIG=" + authdCfg,
			"AUTHD_OAUTH_LOCAL_CLIENT_SECRET=" + secret, "AUTHD_ALLOWED_REDIRECT_ORIGINS=" + webdURL,
			"AUTHD_APIKEYD_URL=" + keysURL, "AUTHD_APIKEYD_ADMIN_TOKEN=" + keysAdmin},
		authdURL+"/healthz")

	a := startAgentd(t, llm, agentdOpts{AuthdURL: authdURL})

	startProc(t, "webd", nil,
		[]string{"WEBD_PORT=" + fmt.Sprint(webdPort), "WEBD_EXTERNAL_URL=" + webdURL,
			"WEBD_AUTHD_URL=" + authdURL, "WEBD_AGENTD_URL=http://" + a.addr},
		webdURL+"/api/me")

	return &stack{t: t, llm: llm, agentd: a, authd: authdURL, webd: webdURL}
}

// browser is a cookie-keeping HTTP client pointed at webd.
type browser struct {
	t    *testing.T
	s    *stack
	http *http.Client
}

func (s *stack) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: s.t, s: s, http: &http.Client{Jar: jar, Timeout: 15 * time.Second}}
}

var formAction = regexp.MustCompile(`<form[^>]*action="([^"]*)"`)

// login signs in as user through webd → authd → local-idp, submitting the
// IdP's username/password form the way a browser would.
func (b *browser) login(user string) {
	t := b.t
	t.Helper()
	resp, err := b.http.Get(b.s.webd + "/auth/login?provider=local")
	if err != nil {
		t.Fatalf("start login: %v", err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := formAction.FindSubmatch(page)
	if resp.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("login page: status %d at %s, no form:\n%s", resp.StatusCode, resp.Request.URL, page)
	}
	action, err := resp.Request.URL.Parse(strings.ReplaceAll(string(m[1]), "&amp;", "&"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err = b.http.PostForm(action.String(), url.Values{"username": {user}, "password": {testPassword}})
	if err != nil {
		t.Fatalf("submit login form: %v", err)
	}
	resp.Body.Close()
	if got := resp.Request.URL.String(); !strings.HasPrefix(got, b.s.webd) {
		t.Fatalf("login ended at %s (status %d), want back on webd", got, resp.StatusCode)
	}
}

func (b *browser) csrf() string { return b.cookie("__csrf") }

func (b *browser) cookie(name string) string {
	u, _ := url.Parse(b.s.webd)
	for _, c := range b.http.Jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

// lastAuth is the Authorization header of the model's latest request.
func lastAuth(llm *fakellm.Server) string {
	reqs := llm.Requests()
	if len(reqs) == 0 {
		return ""
	}
	return reqs[len(reqs)-1].Header.Get("Authorization")
}

// do calls webd and returns the status and body.
func (b *browser) do(method, path string, body any) (int, []byte) {
	b.t.Helper()
	var rd io.Reader
	if body != nil {
		j, _ := json.Marshal(body)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, b.s.webd+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		req.Header.Set("X-CSRF-Token", b.csrf())
	}
	resp, err := b.http.Do(req)
	if err != nil {
		b.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// dial opens the chat WebSocket for a session through webd's proxy.
func (b *browser) dial(id string) (*wsClient, error) {
	cfg, err := websocket.NewConfig(strings.Replace(b.s.webd, "http://", "ws://", 1)+"/ws/"+id, b.s.webd)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(b.s.webd)
	var cookies []string
	for _, c := range b.http.Jar.Cookies(u) {
		cookies = append(cookies, c.Name+"="+c.Value)
	}
	cfg.Header = http.Header{"Cookie": {strings.Join(cookies, "; ")}}
	ws, err := websocket.DialConfig(cfg)
	if err != nil {
		return nil, err
	}
	return newWSClient(b.t, ws), nil
}

type me struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
}

// A user logs in with a username and password, creates a session, and chats
// through webd. Another user can't see or open it, nobody gets in without
// signing in, the model is called with the user's own inference key, and the
// session, its owner and the key survive an agentd restart.
func TestFullStack_LoginAndChat(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	s := startStack(t, llm, "alice", "bob")

	anon := s.browser()
	if code, _ := anon.do(http.MethodGet, "/api/sessions", nil); code != http.StatusUnauthorized {
		t.Errorf("GET /api/sessions without login = %d, want 401", code)
	}
	if resp, err := http.Get(s.agentd.url("/sessions")); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("agentd without a token: %v %v, want 401", resp, err)
	}

	alice := s.browser()
	alice.login("alice")
	code, body := alice.do(http.MethodGet, "/api/me", nil)
	var am me
	if code != http.StatusOK || json.Unmarshal(body, &am) != nil || am.Email != "alice@example.com" || am.UserID == "" {
		t.Fatalf("alice /api/me = %d %s", code, body)
	}

	// Mutations need the CSRF double-submit header.
	req, _ := http.NewRequest(http.MethodPost, s.webd+"/api/sessions", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	if resp, err := alice.http.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("POST /api/sessions without the CSRF header: %v %v, want 403", resp, err)
	} else {
		resp.Body.Close()
	}
	code, body = alice.do(http.MethodPost, "/api/sessions", map[string]any{"source": "web"})
	var created agentproto.CreateSessionResponse
	if code != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.SessionID == "" {
		t.Fatalf("create session = %d %s", code, body)
	}
	id := created.SessionID

	llm.Script(fakellm.Reply{Match: fakellm.LastUserContains("hello from the web"), Content: "Hello, Alice."})
	c, err := alice.dial(id)
	if err != nil {
		t.Fatalf("alice ws: %v", err)
	}
	c.send("hello from the web")
	if tr := c.untilDone(nil); tr.Done.FullContent != "Hello, Alice." {
		t.Fatalf("reply = %q (errors %v)", tr.Done.FullContent, tr.errors())
	}
	// The model call is made with alice's own inference key, provisioned at
	// login and passed from webd's cookie through to agentd.
	aliceKey := alice.cookie("__llm_key")
	if !strings.HasPrefix(aliceKey, "stoa-infgw_") {
		t.Fatalf("alice has no inference key cookie after login (got %q)", aliceKey)
	}
	if got := lastAuth(llm); got != "Bearer "+aliceKey {
		t.Errorf("model call Authorization = %q, want alice's key", got)
	}

	var list []agentproto.SessionInfo
	code, body = alice.do(http.MethodGet, "/api/sessions", nil)
	if code != http.StatusOK || json.Unmarshal(body, &list) != nil || len(list) != 1 || list[0].ID != id {
		t.Errorf("alice's sessions = %d %s", code, body)
	}

	bob := s.browser()
	bob.login("bob")
	code, body = bob.do(http.MethodGet, "/api/sessions", nil)
	if code != http.StatusOK || strings.Contains(string(body), id) {
		t.Errorf("bob's session list = %d %s, must not include alice's session", code, body)
	}
	if code, _ := bob.do(http.MethodGet, "/api/sessions/"+id+"/messages", nil); code != http.StatusForbidden && code != http.StatusNotFound {
		t.Errorf("bob reading alice's messages = %d, want 403 or 404", code)
	}
	if code, _ := bob.do(http.MethodDelete, "/api/sessions/"+id, nil); code != http.StatusForbidden && code != http.StatusNotFound {
		t.Errorf("bob deleting alice's session = %d, want 403 or 404", code)
	}
	if bc, err := bob.dial(id); err == nil {
		// The proxy may accept the browser side and then close; it must not
		// deliver a turn.
		bc.send("let me in")
		select {
		case ev, ok := <-bc.events:
			if ok && ev.Type == agentproto.EventTypeDone {
				t.Errorf("bob got a reply in alice's session")
			}
		case <-time.After(2 * time.Second):
		}
	}

	// agentd restarts (a deploy); alice's session and its owner come back.
	s.agentd.restart()
	code, body = alice.do(http.MethodGet, "/api/sessions/"+id+"/messages", nil)
	if code != http.StatusOK || !strings.Contains(string(body), "Hello, Alice.") {
		t.Errorf("alice's history after restart = %d %s", code, body)
	}
	if code, _ := bob.do(http.MethodGet, "/api/sessions/"+id+"/messages", nil); code != http.StatusForbidden && code != http.StatusNotFound {
		t.Errorf("after restart, bob reading alice's messages = %d, want 403 or 404", code)
	}
	// agentd doesn't store the key; webd sends it again on connect, so the
	// restored session still bills alice's key.
	llm.Script(fakellm.Reply{Match: fakellm.LastUserContains("still there?"), Content: "Still here."})
	c, err = alice.dial(id)
	if err != nil {
		t.Fatalf("alice ws after restart: %v", err)
	}
	c.send("still there?")
	if tr := c.untilDone(nil); tr.Done.FullContent != "Still here." {
		t.Fatalf("reply after restart = %q (errors %v)", tr.Done.FullContent, tr.errors())
	}
	if got := lastAuth(llm); got != "Bearer "+aliceKey {
		t.Errorf("model call Authorization after restart = %q, want alice's key", got)
	}

	// Logging out ends the web session.
	resp, err := alice.http.Get(s.webd + "/auth/logout")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if code, _ := alice.do(http.MethodGet, "/api/me", nil); code != http.StatusUnauthorized {
		t.Errorf("/api/me after logout = %d, want 401", code)
	}
	requireNoUnmatched(t, llm)
}
