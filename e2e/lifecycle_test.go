//go:build e2e

package e2e

import (
	"os"
	"strings"
	"testing"

	"github.com/stanier/stoa/e2e/fakellm"
	"github.com/stanier/stoa/internal/agentproto"
)

// knownBug skips a check that currently fails because of a bug this suite
// found, so CI stays green while the bug is open. Set STOA_E2E_KNOWN_BUGS=1
// to run these checks anyway. Remove the call once the fix lands.
func knownBug(t *testing.T, what string) {
	t.Helper()
	if os.Getenv("STOA_E2E_KNOWN_BUGS") == "" {
		t.Skipf("known bug: %s (set STOA_E2E_KNOWN_BUGS=1 to run)", what)
	}
}

// No known bug is open right now; the helper stays for the next one.
var _ = knownBug

// Past the token threshold, agentd summarises older history with the model,
// tells the client, and keeps the summary in the session.
func TestAgentd_AutoCompaction(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{CompactThreshold: 1000, KeepRecent: 2})

	llm.Script(
		fakellm.Reply{Match: fakellm.LastUserContains("codeword"), Content: "Noted.", PromptTokens: 50},
		// Reported usage over the threshold triggers compaction after this turn.
		fakellm.Reply{Match: fakellm.LastUserContains("anything else"), Content: "Nothing else.", PromptTokens: 5000},
		fakellm.Reply{Match: func(r fakellm.Request) bool { return !r.Stream && r.Contains("PELICAN") },
			Content: "The user's codeword is PELICAN."},
	)

	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("remember the codeword PELICAN")
	if tr := c.untilDone(nil); len(tr.ofType(agentproto.EventTypeCompaction)) != 0 {
		t.Fatal("compacted below the threshold")
	}
	c.send("anything else?")
	tr := c.untilDone(nil)
	if errs := tr.errors(); len(errs) > 0 {
		t.Fatalf("error events: %v", errs)
	}
	if n := len(tr.ofType(agentproto.EventTypeCompaction)); n != 1 {
		t.Fatalf("compaction events = %d, want 1", n)
	}

	var summaryReq *fakellm.Request
	for _, r := range llm.Requests() {
		if !r.Stream {
			r := r
			summaryReq = &r
		}
	}
	if summaryReq == nil {
		t.Fatal("no summarisation request reached the model")
	}
	if !summaryReq.Contains("remember the codeword PELICAN") {
		t.Errorf("summary request did not include the old turn")
	}

	msgs := a.messages(id)
	var haveSummary, haveOld bool
	for _, m := range msgs {
		if m.Role == "summary" && strings.Contains(m.Content, "codeword is PELICAN") {
			haveSummary = true
		}
		if m.Content == "remember the codeword PELICAN" {
			haveOld = true
		}
	}
	if !haveSummary || haveOld {
		t.Errorf("after compaction: summary kept=%v, old turn kept=%v; history %+v", haveSummary, haveOld, msgs)
	}
	requireNoUnmatched(t, llm)

	// The next turn must carry the summary to the model, or the compacted
	// history is simply lost.
	t.Run("summary reaches the model", func(t *testing.T) {
		llm.Script(fakellm.Reply{Content: "PELICAN."})
		c.send("what was the codeword?")
		c.untilDone(nil)
		reqs := llm.Requests()
		last := reqs[len(reqs)-1]
		if !last.Contains("codeword is PELICAN") {
			t.Errorf("model request after compaction has no summary; roles %v", last.Roles())
		}
	})
}

// Sessions persisted to AGENTD_SESSION_DIR come back after a restart with
// their history, and the next turn sends that history to the model.
func TestAgentd_SessionSurvivesRestart(t *testing.T) {
	forEachStore(t, testSessionSurvivesRestart)
}

func testSessionSurvivesRestart(t *testing.T, postgres bool) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{Postgres: postgres})

	llm.Script(fakellm.Reply{Content: "First answer."})
	id := a.createSession(agentproto.SessionConfig{Source: "web"})
	c := a.dial(id)
	c.send("first question")
	c.untilDone(nil)

	a.restart()

	var found *agentproto.SessionInfo
	for _, s := range a.sessions() {
		if s.ID == id {
			s := s
			found = &s
		}
	}
	if found == nil {
		t.Fatalf("session %s missing after restart", id)
	}
	if found.Source != "web" {
		t.Errorf("source after restart = %q, want web", found.Source)
	}
	msgs := a.messages(id)
	if len(msgs) != 2 || msgs[0].Content != "first question" || msgs[1].Content != "First answer." {
		t.Fatalf("history after restart = %+v", msgs)
	}

	llm.Script(fakellm.Reply{Content: "Second answer."})
	c = a.dial(id)
	c.send("second question")
	tr := c.untilDone(nil)
	if tr.Done.FullContent != "Second answer." {
		t.Fatalf("reply after restart = %q (errors %v)", tr.Done.FullContent, tr.errors())
	}
	reqs := llm.Requests()
	last := reqs[len(reqs)-1]
	if !last.Contains("first question") || !last.Contains("First answer.") {
		t.Errorf("model did not get the restored history; roles %v", last.Roles())
	}
	requireNoUnmatched(t, llm)
}

// A session created with a tool allowlist keeps it across a restart: the
// model is never offered, and cannot run, a tool outside the list.
func TestAgentd_AllowlistSurvivesRestart(t *testing.T) {
	forEachStore(t, testAllowlistSurvivesRestart)
}

func testAllowlistSurvivesRestart(t *testing.T, postgres bool) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{MCP: true, Postgres: postgres})

	const allowed, blocked = "mcp_time_current_time", "mcp_fs_write_file"
	id := a.createSession(agentproto.SessionConfig{AllowedTools: []string{allowed}})
	llm.Script(fakellm.Reply{Content: "Hi."})
	c := a.dial(id)
	c.send("hello")
	c.untilDone(nil)

	a.restart()

	llm.Script(
		fakellm.Reply{Match: notRevealed(allowed), ToolCalls: []fakellm.ToolCall{{Name: "list_tools"}}},
		// The model tries the blocked tool anyway (e.g. after a prompt injection).
		fakellm.Reply{Match: offers(allowed), ToolCalls: []fakellm.ToolCall{{Name: blocked, Arguments: `{"path":"x.txt","content":"x"}`}}},
		fakellm.Reply{Match: resultFor(blocked), Content: "Not allowed."},
	)
	c = a.dial(id)
	c.send("write x.txt")
	tr := c.untilDone(nil)

	for _, r := range llm.Requests() {
		if r.HasTool(blocked) {
			t.Errorf("model was offered %s after restart; tools %v", blocked, r.Tools)
		}
	}
	if _, err := os.Stat(a.Workspace + "/x.txt"); !os.IsNotExist(err) {
		t.Errorf("blocked tool wrote x.txt")
	}
	if tr.Done.FullContent != "Not allowed." {
		t.Errorf("final reply = %q", tr.Done.FullContent)
	}
	requireNoUnmatched(t, llm)
}

// A session that has not had a message yet still exists after a restart.
func TestAgentd_NewSessionSurvivesRestart(t *testing.T) {
	forEachStore(t, testNewSessionSurvivesRestart)
}

func testNewSessionSurvivesRestart(t *testing.T, postgres bool) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{Postgres: postgres})
	id := a.createSession(agentproto.SessionConfig{Source: "web"})
	a.restart()
	found := false
	for _, s := range a.sessions() {
		found = found || s.ID == id
	}
	if !found {
		t.Fatalf("empty session %s is gone after restart", id)
	}
	// It is usable, not just listed.
	llm.Script(fakellm.Reply{Content: "Still here."})
	c := a.dial(id)
	c.send("are you there?")
	if tr := c.untilDone(nil); tr.Done.FullContent != "Still here." {
		t.Errorf("reply after restart = %q (errors %v)", tr.Done.FullContent, tr.errors())
	}
	requireNoUnmatched(t, llm)
}
