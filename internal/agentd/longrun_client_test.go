package agentd

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/llm"
)

// keepsCallingTools is a fake model that calls task_list until finish is set,
// then replies.
func keepsCallingTools(finish *bool) *longRunLLM {
	return &longRunLLM{reply: func(n int) llm.StreamChunk {
		if *finish {
			return llm.StreamChunk{Content: "all done"}
		}
		if n == 0 {
			return toolCall(n, `{"action":"add","tasks":[{"title":"Build it","check":"tests pass"}]}`)
		}
		return toolCall(n, `{"action":"log","text":"still working"}`)
	}}
}

// turnEvents reads events until the turn's done event.
func turnEvents(t *testing.T, conn agentproto.ClientConn) []agentproto.Event {
	t.Helper()
	var got []agentproto.Event
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e, ok := <-conn.Events():
			if !ok {
				t.Fatal("connection closed before done")
			}
			got = append(got, e)
			if e.Type == agentproto.EventTypeDone {
				return got
			}
		case <-timeout:
			t.Fatalf("no done event; got %d events: %+v", len(got), got)
		}
	}
}

func findEvent(events []agentproto.Event, typ agentproto.EventType) *agentproto.Event {
	for i := range events {
		if events[i].Type == typ {
			return &events[i]
		}
	}
	return nil
}

// exerciseContinue runs the whole step-budget protocol through a client:
// a session with max_steps 2, a model that keeps calling tools, a
// step_budget event, then "continue" to finish.
func exerciseContinue(t *testing.T, client agentproto.Client, llmc *longRunLLM, finish *bool) {
	t.Helper()
	ctx := context.Background()

	if _, err := client.CreateSession(ctx, agentproto.SessionConfig{MaxSteps: 100000}); err == nil {
		t.Error("CreateSession accepted max_steps above the limit")
	}
	id, err := client.CreateSession(ctx, agentproto.SessionConfig{MaxSteps: 2})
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
	events := turnEvents(t, conn)
	budget := findEvent(events, agentproto.EventTypeStepBudget)
	if budget == nil || budget.StepBudget == nil {
		t.Fatalf("no step_budget event in %+v", events)
	}
	if got := *budget.StepBudget; got.StepsUsed != 2 || got.MaxSteps != 2 || got.OpenTasks != 1 {
		t.Errorf("step_budget = %+v, want 2 of 2 with 1 open task", got)
	}
	if llmc.callCount() != 2 {
		t.Fatalf("LLM calls = %d, want 2", llmc.callCount())
	}

	*finish = true
	if err := conn.Send(agentproto.ClientMessage{Type: agentproto.MessageTypeContinue}); err != nil {
		t.Fatal(err)
	}
	events = turnEvents(t, conn)
	done := findEvent(events, agentproto.EventTypeDone)
	if done.Done == nil || done.Done.FullContent != "all done" {
		t.Fatalf("continued turn done = %+v", done.Done)
	}
	if e := findEvent(events, agentproto.EventTypeError); e != nil {
		t.Errorf("unexpected error event: %+v", e.Error)
	}
	if !strings.Contains(lastText(llmc.call(2)), "stopped at its step budget (2 calls)") {
		t.Errorf("continued call has no paused note:\n%s", lastText(llmc.call(2)))
	}

	// Nothing to continue once the model has replied.
	if err := conn.Send(agentproto.ClientMessage{Type: agentproto.MessageTypeContinue}); err != nil {
		t.Fatal(err)
	}
	events = turnEvents(t, conn)
	if e := findEvent(events, agentproto.EventTypeError); e == nil || e.Error == nil {
		t.Error("continue after a reply sent no error")
	}
	if llmc.callCount() != 3 {
		t.Errorf("LLM calls = %d after a refused continue, want 3", llmc.callCount())
	}
}

func TestContinue_OverWebSocket(t *testing.T) {
	s := newTestServer(t)
	finish := false
	llmc := keepsCallingTools(&finish)
	s.llmClient = llmc
	ts := httptest.NewServer(s.Router())
	defer ts.Close()
	exerciseContinue(t, agentproto.NewWSClient(ts.URL), llmc, &finish)
}

func TestContinue_LocalClient(t *testing.T) {
	s := newTestServer(t)
	finish := false
	llmc := keepsCallingTools(&finish)
	s.llmClient = llmc
	exerciseContinue(t, NewLocalClient(s), llmc, &finish)
}
