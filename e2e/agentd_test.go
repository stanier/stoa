//go:build e2e

package e2e

import (
	"testing"
	"time"

	"github.com/stanier/stoa/e2e/fakellm"
	"github.com/stanier/stoa/internal/agentproto"
)

// A user message streams back the model's reply and lands in history.
func TestAgentd_PlainReply(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{})

	llm.Script(fakellm.Reply{Content: "Hello, Keyton. Nice day for a test.", PromptTokens: 120, CompletionTokens: 9})

	id := a.createSession(agentproto.SessionConfig{Source: "web"})
	c := a.dial(id)
	c.send("say hello")
	tr := c.untilDone(nil)

	if errs := tr.errors(); len(errs) > 0 {
		t.Fatalf("error events: %v", errs)
	}
	want := "Hello, Keyton. Nice day for a test."
	if tr.Done.FullContent != want {
		t.Errorf("done.full_content = %q, want %q", tr.Done.FullContent, want)
	}
	if got := tr.chunkText(); got != want {
		t.Errorf("streamed chunks = %q, want %q", got, want)
	}
	if n := len(tr.ofType(agentproto.EventTypeChunk)); n < 2 {
		t.Errorf("got %d chunk events, want the reply streamed in several", n)
	}
	if tr.Done.InputTokens != 120 || tr.Done.OutputTokens != 9 {
		t.Errorf("done tokens = %d/%d, want 120/9", tr.Done.InputTokens, tr.Done.OutputTokens)
	}

	reqs := llm.Requests()
	if len(reqs) != 1 {
		t.Fatalf("model got %d requests, want 1", len(reqs))
	}
	if got := reqs[0].LastUser(); got != "say hello" {
		t.Errorf("model saw last user message %q", got)
	}
	if reqs[0].Model != fakellm.DefaultModel {
		t.Errorf("model = %q", reqs[0].Model)
	}
	if reqs[0].Messages[0].Role != "system" || reqs[0].Messages[0].Content == "" {
		t.Errorf("first message should be a non-empty system prompt, got %+v", reqs[0].Messages[0])
	}

	msgs := a.messages(id)
	if len(msgs) != 2 || msgs[0].Role != "user" || msgs[0].Content != "say hello" ||
		msgs[1].Role != "assistant" || msgs[1].Content != want {
		t.Errorf("stored history = %+v", msgs)
	}
	requireNoUnmatched(t, llm)
}

// A model error reaches the client as an error event followed by done, and
// the session stays usable.
func TestAgentd_ModelErrorThenRecovery(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{})

	llm.Script(
		fakellm.Reply{Status: 400, ErrorMessage: "context too long (scripted)"},
		fakellm.Reply{Content: "Back again."},
	)
	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)

	c.send("first")
	tr := c.untilDone(nil)
	if errs := tr.errors(); len(errs) != 1 {
		t.Fatalf("want one error event, got %v", errs)
	}
	c.send("second")
	tr = c.untilDone(nil)
	if errs := tr.errors(); len(errs) > 0 {
		t.Fatalf("second turn errors: %v", errs)
	}
	if tr.Done.FullContent != "Back again." {
		t.Errorf("second reply = %q", tr.Done.FullContent)
	}
	requireNoUnmatched(t, llm)
}

// A second message while a turn is running is rejected, not interleaved.
func TestAgentd_BusySessionRejectsSecondMessage(t *testing.T) {
	llm := fakellm.New()
	defer llm.Close()
	a := startAgentd(t, llm, agentdOpts{})

	llm.Script(fakellm.Reply{Content: "slow answer", Delay: 1500 * time.Millisecond})
	id := a.createSession(agentproto.SessionConfig{})
	c := a.dial(id)
	c.send("one")
	time.Sleep(200 * time.Millisecond)
	c.send("two")
	tr := c.untilDone(nil)
	errs := tr.errors()
	if len(errs) != 1 {
		t.Fatalf("want one busy error, got %v", errs)
	}
	if tr.Done.FullContent != "slow answer" {
		t.Errorf("reply = %q", tr.Done.FullContent)
	}
	if n := len(llm.Requests()); n != 1 {
		t.Errorf("model got %d requests, want 1", n)
	}
}
