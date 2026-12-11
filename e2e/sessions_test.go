//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stanier/stoa/e2e/fakellm"
	"github.com/stanier/stoa/internal/agentproto"
)

func (a *agentd) do(method, path string, body any) *http.Response {
	a.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(method, a.url(path), &buf)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// With titling on, the first turn produces a title event and the title is
// listed with the session.
func TestAgentd_Titling(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{ExtraYAML: "titling:\n  enabled: true\n"})

	llm.Script(
		fakellm.Reply{Match: fakellm.NonStreaming, Content: "Planning the garden"},
		fakellm.Reply{Match: fakellm.Streaming, Content: "Tomatoes go in May."},
	)
	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("when do I plant tomatoes?")
	tr := c.untilDone(nil)
	titles := tr.ofType(agentproto.EventTypeTitle)
	if len(titles) == 0 {
		// The title is generated concurrently and may arrive after done.
		ev := c.next(10 * time.Second)
		if ev.Type == agentproto.EventTypeTitle {
			titles = append(titles, ev)
		}
	}
	if len(titles) != 1 || titles[0].Title.Title != "Planning the garden" {
		t.Fatalf("title events = %+v", titles)
	}
	for _, s := range a.sessions() {
		if s.ID == id && s.Title != "Planning the garden" {
			t.Errorf("listed title = %q", s.Title)
		}
	}
	requireNoUnmatched(t, llm)
}

// Reasoning from an OpenAI-compatible model streams as thinking when the
// provider enables it, and is kept apart from the reply text.
func TestAgentd_ThinkingStream(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{})
	// Enable thinking for this session via its config overrides.
	id := a.createSession(agentproto.SessionConfig{})
	resp := a.do(http.MethodPatch, "/sessions/"+id+"/config", map[string]any{"enable_oai_thinking": true})
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Skipf("PATCH /config returned %d; per-session thinking not available", resp.StatusCode)
	}

	llm.Script(fakellm.Reply{Reasoning: "The user wants 2+2.", Content: "4"})
	c := a.dial(id)
	c.send("2+2?")
	tr := c.untilDone(nil)
	var thinking strings.Builder
	for _, ev := range tr.ofType(agentproto.EventTypeChunk) {
		thinking.WriteString(ev.Chunk.Thinking)
	}
	if thinking.String() != "The user wants 2+2." {
		t.Errorf("streamed thinking = %q", thinking.String())
	}
	if tr.Done.FullContent != "4" || tr.Done.FullThinking != "The user wants 2+2." {
		t.Errorf("done = %+v", tr.Done)
	}
	requireNoUnmatched(t, llm)
}

// Branching copies history into a new session; clearing and deleting do
// what they say.
func TestAgentd_BranchClearDelete(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{})

	llm.Script(fakellm.Reply{Content: "one"}, fakellm.Reply{Content: "two"})
	id := a.createSession(agentproto.SessionConfig{Source: "web"})
	c := a.dial(id)
	c.send("first")
	c.untilDone(nil)
	c.send("second")
	c.untilDone(nil)

	// Branch after the first exchange.
	resp := a.do(http.MethodPost, "/sessions/"+id+"/branch", agentproto.BranchSessionConfig{BranchPoint: 2})
	var br agentproto.CreateSessionResponse
	_ = json.NewDecoder(resp.Body).Decode(&br)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK || br.SessionID == "" {
		t.Fatalf("branch: %d %+v", resp.StatusCode, br)
	}
	if msgs := a.messages(br.SessionID); len(msgs) != 2 || msgs[1].Content != "one" {
		t.Errorf("branch history = %+v", msgs)
	}
	if msgs := a.messages(id); len(msgs) != 4 {
		t.Errorf("parent history changed: %+v", msgs)
	}

	resp = a.do(http.MethodPost, "/sessions/"+id+"/clear", nil)
	resp.Body.Close()
	if msgs := a.messages(id); len(msgs) != 0 {
		t.Errorf("history after clear = %+v", msgs)
	}

	resp = a.do(http.MethodDelete, "/sessions/"+br.SessionID, nil)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	for _, s := range a.sessions() {
		if s.ID == br.SessionID {
			t.Errorf("deleted session still listed")
		}
	}
	requireNoUnmatched(t, llm)
}

// A rank-1 (mention) tool runs without asking, and the client is told.
func TestAgentd_PermissionMention(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{MCP: true, Permissions: true})

	const tool = "mcp_fs_list_directory"
	llm.Script(
		fakellm.Reply{Match: notRevealed(tool), ToolCalls: []fakellm.ToolCall{{Name: "list_tools"}}},
		fakellm.Reply{Match: offers(tool), ToolCalls: []fakellm.ToolCall{{Name: tool, Arguments: `{"path":"."}`}}},
		fakellm.Reply{Match: contains("[Tool result for " + tool + "]"), Content: "Listed."},
	)
	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("what's in the workspace?")
	tr := c.untilDone(func(ev agentproto.Event) {
		if ev.Type == agentproto.EventTypePermRequest {
			t.Errorf("rank-1 tool asked for permission: %+v", ev.PermRequest)
			c.respondPerm(ev.PermRequest.RequestID, true)
		}
	})
	mentions := tr.ofType(agentproto.EventTypePermMention)
	if len(mentions) != 1 || mentions[0].PermMention.ToolName != tool {
		t.Errorf("perm_mention events = %+v", mentions)
	}
	if res := toolResults(tr)[tool]; len(res) != 1 || res[0].IsError {
		t.Errorf("tool result = %+v", res)
	}
	if tr.Done.FullContent != "Listed." {
		t.Errorf("final reply = %q (errors %v)", tr.Done.FullContent, tr.errors())
	}
	requireNoUnmatched(t, llm)
}

// The model delegates to a sub-agent; the child's answer comes back to the
// parent, which runs another turn with it.
func TestAgentd_SubAgent(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{})

	isChild := func(r fakellm.Request) bool { return r.Contains("You are operating as a sub-agent") }
	parent := func(f func(fakellm.Request) bool) func(fakellm.Request) bool {
		return func(r fakellm.Request) bool { return !isChild(r) && f(r) }
	}
	llm.Script(
		fakellm.Reply{Match: isChild, Content: "Mars has two moons: Phobos and Deimos."},
		fakellm.Reply{Match: parent(notRevealed("spawn_agent")), ToolCalls: []fakellm.ToolCall{{Name: "list_tools"}}},
		fakellm.Reply{Match: parent(func(r fakellm.Request) bool {
			return r.HasTool("spawn_agent") && !r.Contains("[Tool result for spawn_agent]")
		}),
			ToolCalls: []fakellm.ToolCall{{Name: "spawn_agent", Arguments: `{"task":"count the moons of Mars"}`}}},
		fakellm.Reply{Match: parent(func(r fakellm.Request) bool {
			return r.Contains("[Tool result for spawn_agent]") && !strings.HasPrefix(r.LastUser(), "[Agent ")
		}), Content: "I've asked a helper."},
		fakellm.Reply{Match: parent(func(r fakellm.Request) bool { return strings.HasPrefix(r.LastUser(), "[Agent ") }),
			Content: "Mars has two moons."},
	)

	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("how many moons does Mars have? use a helper")
	first := c.untilDone(nil)
	spawned := first.ofType(agentproto.EventTypeAgentSpawned)
	if len(spawned) != 1 || spawned[0].AgentSpawned.Task != "count the moons of Mars" {
		t.Fatalf("agent_spawned events = %+v (errors %v)", spawned, first.errors())
	}
	second := c.untilDone(nil)
	// The child can finish before the parent's first turn ends, so its
	// completion event may arrive in either turn.
	done := append(first.ofType(agentproto.EventTypeAgentCompleted), second.ofType(agentproto.EventTypeAgentCompleted)...)
	if len(done) != 1 || done[0].AgentCompleted.IsError ||
		done[0].AgentCompleted.Result != "Mars has two moons: Phobos and Deimos." ||
		done[0].AgentCompleted.AgentID != spawned[0].AgentSpawned.AgentID {
		t.Fatalf("agent_completed events = %+v", done)
	}
	if first.Done.FullContent != "I've asked a helper." || second.Done.FullContent != "Mars has two moons." {
		t.Errorf("parent replies = %q then %q", first.Done.FullContent, second.Done.FullContent)
	}
	msgs := a.messages(id)
	if last := msgs[len(msgs)-1]; last.Role != "assistant" || last.Content != "Mars has two moons." {
		t.Errorf("last stored message = %+v", last)
	}
	requireNoUnmatched(t, llm)
}
