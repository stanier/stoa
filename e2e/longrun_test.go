//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/stanier/stoa/e2e/fakellm"
	"github.com/stanier/stoa/internal/agentproto"
)

// Long-running turns (docs/LONG_RUNNING_SESSIONS.md): the step budget and
// continue, the task_list tool across a restart, and the hand-off after
// compaction.

func taskList(args string) fakellm.Reply {
	return fakellm.Reply{ToolCalls: []fakellm.ToolCall{{Name: "task_list", Arguments: args}}}
}

func streaming(r fakellm.Request) bool { return r.Stream }

// A turn that uses its whole step budget pauses with a step_budget event
// instead of ending silently; continue picks it up, and the task list the
// model kept comes back after a restart.
func TestAgentd_StepBudgetContinueAndTaskList(t *testing.T) {
	forEachStore(t, testStepBudgetContinueAndTaskList)
}

func testStepBudgetContinueAndTaskList(t *testing.T, postgres bool) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{Postgres: postgres, ExtraYAML: "agentd:\n  max_steps: 2\n"})

	goal := taskList(`{"action":"set_goal","goal":"Ship the widget"}`)
	goal.Match = streaming
	add := taskList(`{"action":"add","tasks":[{"title":"Write the parser","check":"go test ./parser passes"}]}`)
	add.Match = streaming
	llm.Script(goal, add)

	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("build the widget")
	tr := c.untilDone(nil)
	if errs := tr.errors(); len(errs) > 0 {
		t.Fatalf("error events: %v", errs)
	}
	budget := tr.ofType(agentproto.EventTypeStepBudget)
	if len(budget) != 1 || budget[0].StepBudget.MaxSteps != 2 || budget[0].StepBudget.OpenTasks != 1 {
		t.Fatalf("step_budget events = %+v, want one with max_steps 2 and 1 open task", budget)
	}
	if n := len(llm.Requests()); n != 2 {
		t.Fatalf("model requests = %d, want 2 (the budget)", n)
	}
	if !llm.Requests()[1].HasTool("task_list") {
		t.Error("task_list not offered to the model")
	}

	llm.Script(fakellm.Reply{
		Match:   func(r fakellm.Request) bool { return r.Stream && r.Contains("stopped at its step budget (2 calls)") },
		Content: "Parser written.",
	})
	c.sendRaw(agentproto.ClientMessage{Type: agentproto.MessageTypeContinue})
	tr = c.untilDone(nil)
	if tr.Done.FullContent != "Parser written." {
		t.Fatalf("continued reply = %q (errors %v)", tr.Done.FullContent, tr.errors())
	}
	last := llm.Requests()[len(llm.Requests())-1]
	if !last.Contains("Goal: Ship the widget") || !last.Contains("t1 [todo] Write the parser") {
		t.Errorf("continued request lacks the task list; last user message:\n%s", last.LastUser())
	}

	// Nothing left to continue: the model answered.
	c.sendRaw(agentproto.ClientMessage{Type: agentproto.MessageTypeContinue})
	if tr := c.untilDone(nil); len(tr.errors()) == 0 {
		t.Error("continue after a finished turn was not refused")
	}

	a.restart()
	llm.Script(fakellm.Reply{
		Match:   func(r fakellm.Request) bool { return r.Stream && r.Contains("t1 [todo] Write the parser") },
		Content: "Still on the parser.",
	})
	c = a.dial(id)
	c.send("where are we?")
	if tr := c.untilDone(nil); tr.Done.FullContent != "Still on the parser." {
		t.Fatalf("after restart the task list did not reach the model; reply %q (errors %v)", tr.Done.FullContent, tr.errors())
	}
	requireNoUnmatched(t, llm)
}

// When a turn's calls pass the compaction threshold, agentd compacts between
// steps, not only at the end of the turn, and the next call carries the
// summary, a hand-off and the task list.
func TestAgentd_CompactionBetweenStepsHandsOff(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{CompactThreshold: 1000, KeepRecent: 2})

	llm.Script(fakellm.Reply{Content: "Noted.", Match: streaming, PromptTokens: 50})
	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("remember the codeword PELICAN")
	c.untilDone(nil)

	logStep := taskList(`{"action":"log","text":"parser done; json next"}`)
	logStep.Match = streaming
	logStep.PromptTokens = 5000 // the next call would be over the threshold
	llm.Script(
		logStep,
		fakellm.Reply{Match: fakellm.NonStreaming, Content: "The user's codeword is PELICAN."},
		fakellm.Reply{
			Match: func(r fakellm.Request) bool {
				return r.Stream && r.Contains("codeword is PELICAN") && r.Contains("just compacted") && r.Contains("parser done; json next")
			},
			Content: "Carrying on with json.", PromptTokens: 200,
		},
	)
	c.send("keep going")
	tr := c.untilDone(nil)
	if errs := tr.errors(); len(errs) > 0 {
		t.Fatalf("error events: %v", errs)
	}
	comp := tr.ofType(agentproto.EventTypeCompaction)
	if len(comp) != 1 {
		t.Fatalf("compaction events = %d, want 1 (between the two steps)", len(comp))
	}
	if c := comp[0].Compaction; c == nil || c.MessagesBefore == 0 || c.MessagesAfter == 0 || !strings.Contains(c.Summary, "PELICAN") {
		t.Errorf("compaction event lacks its details: %+v", c)
	}
	if tr.Done.FullContent != "Carrying on with json." {
		reqs := llm.Requests()
		t.Fatalf("reply = %q; the call after compaction lacked the hand-off. Last request:\n%s",
			tr.Done.FullContent, strings.Join(reqs[len(reqs)-1].Roles(), ","))
	}
	requireNoUnmatched(t, llm)
}

// A cancel stops the turn while the model is still answering; the user's
// message is kept, so continue finishes the turn. The next message, sent the
// moment done arrives, is not refused as busy.
func TestAgentd_CancelThenContinue(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{})

	llm.Script(fakellm.Reply{Match: streaming, Content: "too late", Delay: time.Minute})
	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("write the report")
	deadline := time.Now().Add(10 * time.Second)
	for len(llm.Requests()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the model was never called")
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.sendRaw(agentproto.ClientMessage{Type: agentproto.MessageTypeCancel})
	tr := c.untilDone(nil)
	if errs := tr.errors(); len(errs) != 1 || !strings.HasPrefix(errs[0], "turn cancelled") {
		t.Fatalf("cancelled turn errors = %v", errs)
	}
	if strings.Contains(tr.Done.FullContent, "too late") {
		t.Fatalf("cancelled turn still replied: %q", tr.Done.FullContent)
	}

	llm.Script(fakellm.Reply{
		Match:   func(r fakellm.Request) bool { return r.Stream && r.Contains("write the report") },
		Content: "Report written.",
	})
	c.sendRaw(agentproto.ClientMessage{Type: agentproto.MessageTypeContinue})
	tr = c.untilDone(nil)
	if tr.Done.FullContent != "Report written." {
		t.Fatalf("continued reply = %q (errors %v)", tr.Done.FullContent, tr.errors())
	}

	llm.Script(fakellm.Reply{Match: streaming, Content: "Sure."})
	c.send("thanks")
	if tr := c.untilDone(nil); len(tr.errors()) > 0 || tr.Done.FullContent != "Sure." {
		t.Fatalf("next message: reply %q, errors %v", tr.Done.FullContent, tr.errors())
	}
	requireNoUnmatched(t, llm)
}
