//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stanier/stoa/e2e/fakellm"
	"github.com/stanier/stoa/internal/agentproto"
)

// offersOnly matches a request that offers list_tools but not the named
// tool, i.e. the model has not discovered tools yet.
func notRevealed(tool string) func(fakellm.Request) bool {
	return func(r fakellm.Request) bool { return r.HasTool("list_tools") && !r.HasTool(tool) }
}

func offers(tool string) func(fakellm.Request) bool {
	return func(r fakellm.Request) bool { return r.HasTool(tool) }
}

// resultFor matches a request that carries a result or error for tool, in
// whichever form agentd sends tool results.
func resultFor(tool string) func(fakellm.Request) bool {
	return func(r fakellm.Request) bool { return r.HasToolResult(tool) }
}

func toolResults(tr turn) map[string][]agentproto.ToolResultEvent {
	out := map[string][]agentproto.ToolResultEvent{}
	for _, ev := range tr.ofType(agentproto.EventTypeToolResult) {
		out[ev.ToolResult.ToolName] = append(out[ev.ToolResult.ToolName], *ev.ToolResult)
	}
	return out
}

// The model discovers tools with list_tools, calls a real MCP server
// (mcp-time over stdio), and answers from the tool's output.
func TestAgentd_MCPToolRoundTrip(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{MCP: true})

	const tool = "mcp_time_current_time"
	llm.Script(
		fakellm.Reply{Match: notRevealed(tool), ToolCalls: []fakellm.ToolCall{{Name: "list_tools"}}},
		fakellm.Reply{Match: offers(tool), ToolCalls: []fakellm.ToolCall{{Name: tool, Arguments: `{"timezone":"America/New_York"}`}}},
		fakellm.Reply{Match: resultFor(tool), Content: "It is time to ship."},
	)

	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("what time is it in New York?")
	tr := c.untilDone(nil)

	if errs := tr.errors(); len(errs) > 0 {
		t.Fatalf("error events: %v", errs)
	}
	if tr.Done.FullContent != "It is time to ship." {
		t.Errorf("final reply = %q", tr.Done.FullContent)
	}
	var invoked []string
	for _, ev := range tr.ofType(agentproto.EventTypeToolInvoked) {
		invoked = append(invoked, ev.ToolInvoked.ToolName)
	}
	if strings.Join(invoked, ",") != "list_tools,"+tool {
		t.Errorf("tools invoked = %v", invoked)
	}
	res := toolResults(tr)[tool]
	if len(res) != 1 || res[0].IsError {
		t.Fatalf("tool result = %+v", res)
	}
	checkClock(t, res[0].Result, "America/New_York")

	reqs := llm.Requests()
	if len(reqs) != 3 {
		t.Fatalf("model got %d requests, want 3", len(reqs))
	}
	// Tools are hidden until the model calls list_tools. Session bookkeeping
	// tools may be offered alongside it, but no MCP tools.
	if !reqs[0].HasTool("list_tools") {
		t.Errorf("first request does not offer list_tools; offered %v", reqs[0].Tools)
	}
	for _, name := range reqs[0].Tools {
		if strings.HasPrefix(name, "mcp_") {
			t.Errorf("first request offers %s before list_tools was called", name)
		}
	}
	if !reqs[2].Contains(res[0].Result) {
		t.Errorf("final model request does not include the tool output")
	}
	requireNoUnmatched(t, llm)
}

// A write that needs approval is held until the client approves it, then
// really happens on disk.
func TestAgentd_PermissionApproved(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{MCP: true, Permissions: true})

	const tool = "mcp_fs_write_file"
	args, _ := json.Marshal(map[string]string{"path": "notes/approved.txt", "content": "written after approval"})
	llm.Script(
		fakellm.Reply{Match: notRevealed(tool), ToolCalls: []fakellm.ToolCall{{Name: "list_tools"}}},
		fakellm.Reply{Match: offers(tool), ToolCalls: []fakellm.ToolCall{{Name: tool, Arguments: string(args)}}},
		fakellm.Reply{Match: resultFor(tool), Content: "Saved."},
	)

	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("save a note")
	var asked []agentproto.PermRequestEvent
	tr := c.untilDone(func(ev agentproto.Event) {
		if ev.Type == agentproto.EventTypePermRequest {
			asked = append(asked, *ev.PermRequest)
			if _, err := os.Stat(filepath.Join(a.Workspace, "notes/approved.txt")); err == nil {
				t.Error("file existed before approval")
			}
			c.respondPerm(ev.PermRequest.RequestID, true)
		}
	})

	if errs := tr.errors(); len(errs) > 0 {
		t.Fatalf("error events: %v", errs)
	}
	if len(asked) != 1 || asked[0].ToolName != tool || asked[0].Rank != 2 {
		t.Fatalf("permission requests = %+v", asked)
	}
	for _, ev := range tr.ofType(agentproto.EventTypeToolInvoked) {
		if ev.ToolInvoked.ToolName == tool && !ev.ToolInvoked.RequiresPermission {
			t.Error("tool_invoked should say requires_permission")
		}
	}
	got, err := os.ReadFile(filepath.Join(a.Workspace, "notes/approved.txt"))
	if err != nil || string(got) != "written after approval" {
		t.Fatalf("file = %q, %v", got, err)
	}
	if tr.Done.FullContent != "Saved." {
		t.Errorf("final reply = %q", tr.Done.FullContent)
	}
	requireNoUnmatched(t, llm)
}

// A denied write never touches the disk and the model is told it failed.
func TestAgentd_PermissionDenied(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{MCP: true, Permissions: true})

	const tool = "mcp_fs_write_file"
	args, _ := json.Marshal(map[string]string{"path": "denied.txt", "content": "should not exist"})
	llm.Script(
		fakellm.Reply{Match: notRevealed(tool), ToolCalls: []fakellm.ToolCall{{Name: "list_tools"}}},
		fakellm.Reply{Match: offers(tool), ToolCalls: []fakellm.ToolCall{{Name: tool, Arguments: string(args)}}},
		fakellm.Reply{Match: resultFor(tool), Content: "OK, I won't."},
	)

	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("save a file")
	asked := 0
	tr := c.untilDone(func(ev agentproto.Event) {
		if ev.Type == agentproto.EventTypePermRequest {
			asked++
			c.respondPerm(ev.PermRequest.RequestID, false)
		}
	})

	if asked != 1 {
		t.Fatalf("permission requests = %d, want 1", asked)
	}
	if _, err := os.Stat(filepath.Join(a.Workspace, "denied.txt")); !os.IsNotExist(err) {
		t.Fatalf("denied file exists (err=%v)", err)
	}
	res := toolResults(tr)[tool]
	if len(res) != 1 || !strings.HasPrefix(res[0].Result, "ERROR") {
		t.Errorf("tool result = %+v, want an error", res)
	}
	if tr.Done.FullContent != "OK, I won't." {
		t.Errorf("final reply = %q (errors %v)", tr.Done.FullContent, tr.errors())
	}
	requireNoUnmatched(t, llm)
}

// When one model response asks for two tool calls, both run.
func TestAgentd_TwoToolCallsInOneResponse(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{MCP: true})

	const tool = "mcp_time_current_time"
	llm.Script(
		fakellm.Reply{Match: notRevealed(tool), ToolCalls: []fakellm.ToolCall{{Name: "list_tools"}}},
		fakellm.Reply{Match: offers(tool), ToolCalls: []fakellm.ToolCall{
			{Name: tool, Arguments: `{"timezone":"Asia/Tokyo"}`},
			{Name: tool, Arguments: `{"timezone":"Europe/London"}`},
		}},
		fakellm.Reply{Match: resultFor(tool), Content: "Both clocks read."},
	)

	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("time in Tokyo and London?")
	tr := c.untilDone(nil)

	knownBug(t, "agentd runs only the last tool call of a response")
	res := toolResults(tr)[tool]
	if len(res) != 2 {
		t.Fatalf("want both calls to run, got %d tool results: %+v", len(res), res)
	}
	// They run in the order the model gave them.
	for i, z := range []string{"Asia/Tokyo", "Europe/London"} {
		checkClock(t, res[i].Result, z)
	}
	if tr.Done.FullContent != "Both clocks read." {
		t.Errorf("final reply = %q (errors %v)", tr.Done.FullContent, tr.errors())
	}
	// The model's next request carries both results, in that order.
	reqs := llm.Requests()
	var seen []fakellm.ToolResult
	for _, r := range reqs[len(reqs)-1].ToolResults() {
		if r.Name == tool {
			seen = append(seen, r)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("model saw %d results for %s, want 2", len(seen), tool)
	}
	for i, r := range res {
		first, _, _ := strings.Cut(r.Result, "\n")
		if !strings.Contains(seen[i].Content, first) {
			t.Errorf("model result %d = %q, want it to hold %q", i, seen[i].Content, first)
		}
	}
	requireNoUnmatched(t, llm)
}

// clockOffset parses the RFC 3339 first line mcp-time returns and gives its
// UTC offset, e.g. "-05:00".
func clockOffset(t *testing.T, result string) string {
	t.Helper()
	first, _, _ := strings.Cut(result, "\n")
	ts, err := time.Parse(time.RFC3339, strings.TrimSpace(first))
	if err != nil {
		t.Fatalf("tool result is not a time: %q", result)
	}
	if d := time.Since(ts); d < -time.Minute || d > time.Minute {
		t.Errorf("tool time %s is not now", ts)
	}
	return ts.Format("-07:00")
}

func zoneOffset(t *testing.T, zone string) string {
	t.Helper()
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	return time.Now().In(loc).Format("-07:00")
}

// checkClock fails unless result is the current time in zone.
func checkClock(t *testing.T, result, zone string) {
	t.Helper()
	if got, want := clockOffset(t, result), zoneOffset(t, zone); got != want {
		t.Errorf("tool time offset %s, want %s for %s (%q)", got, want, zone, result)
	}
}
