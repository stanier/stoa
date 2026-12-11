package fakellm_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stanier/stoa/e2e/fakellm"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/config"
	"github.com/stanier/stoa/internal/llm"
)

// These tests drive the fake server with stoa's own OpenAI client, so they
// also check that the fake speaks the wire format stoa understands.

func newClient(t *testing.T, f *fakellm.Server) *llm.OpenAIClient {
	t.Helper()
	c, err := llm.NewOpenAIClient(&config.LLMProviderConfig{
		Name: "fake", Type: "openai", APIURL: f.URL(), APIKey: "k", Model: fakellm.DefaultModel,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func collect(t *testing.T, ch <-chan llm.StreamChunk) (string, []*llm.ToolUse, llm.StreamChunk) {
	t.Helper()
	var text strings.Builder
	var tools []*llm.ToolUse
	var done llm.StreamChunk
	timeout := time.After(5 * time.Second)
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				return text.String(), tools, done
			}
			if c.Error != nil {
				t.Fatalf("stream error: %v", c.Error)
			}
			text.WriteString(c.Content)
			if c.ToolUse != nil {
				tools = append(tools, c.ToolUse)
			}
			if c.Done {
				done = c
			}
		case <-timeout:
			t.Fatal("stream did not finish")
		}
	}
}

func TestStreamingTextAndUsage(t *testing.T) {
	f := fakellm.New()
	defer f.Close()
	f.Script(fakellm.Reply{Content: "Hello from the fake model", PromptTokens: 42, CompletionTokens: 7})

	ch, err := newClient(t, f).StreamMessage(context.Background(),
		[]chat.Message{chat.NewUserMessage("hi there")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	text, tools, done := collect(t, ch)
	if text != "Hello from the fake model" {
		t.Errorf("text = %q", text)
	}
	if len(tools) != 0 {
		t.Errorf("unexpected tool calls: %v", tools)
	}
	if done.InputTokens != 42 || done.OutputTokens != 7 {
		t.Errorf("usage = %d/%d, want 42/7", done.InputTokens, done.OutputTokens)
	}
	reqs := f.Requests()
	if len(reqs) != 1 || !reqs[0].Stream || reqs[0].LastUser() != "hi there" {
		t.Fatalf("recorded requests = %+v", reqs)
	}
	if got := reqs[0].Header.Get("Authorization"); got != "Bearer k" {
		t.Errorf("Authorization = %q", got)
	}
}

func TestStreamingToolCall(t *testing.T) {
	f := fakellm.New()
	defer f.Close()
	f.Script(fakellm.Reply{ToolCalls: []fakellm.ToolCall{{Name: "get_time", Arguments: `{"tz":"UTC"}`}}})

	ch, err := newClient(t, f).StreamMessage(context.Background(),
		[]chat.Message{chat.NewUserMessage("what time is it")},
		[]llm.Tool{{Name: "get_time", InputSchema: map[string]any{"type": "object"}}})
	if err != nil {
		t.Fatal(err)
	}
	_, tools, _ := collect(t, ch)
	if len(tools) != 1 || tools[0].Name != "get_time" || string(tools[0].Parameters) != `{"tz":"UTC"}` || tools[0].ID != "call_1" {
		t.Fatalf("tool calls = %+v", tools)
	}
	if !f.Requests()[0].HasTool("get_time") {
		t.Error("request did not offer get_time")
	}
}

func TestMatchAndUnmatched(t *testing.T) {
	f := fakellm.New()
	defer f.Close()
	f.Script(
		fakellm.Reply{Match: fakellm.LastUserContains("second"), Content: "two"},
		fakellm.Reply{Match: fakellm.LastUserContains("first"), Content: "one"},
	)
	c := newClient(t, f)
	for _, tc := range []struct{ in, want string }{{"first", "one"}, {"second", "two"}} {
		got, err := c.SendMessage(context.Background(), []chat.Message{chat.NewUserMessage(tc.in)}, nil)
		if err != nil || got != tc.want {
			t.Fatalf("%s: got %q, %v", tc.in, got, err)
		}
	}
	if _, err := c.SendMessage(context.Background(), []chat.Message{chat.NewUserMessage("third")}, nil); err == nil {
		t.Fatal("expected an error with an empty script")
	}
	if n := len(f.Unmatched()); n != 1 {
		t.Fatalf("unmatched = %d, want 1", n)
	}
	if f.Pending() != 0 {
		t.Fatalf("pending = %d", f.Pending())
	}
}

func TestToolResultsBothEncodings(t *testing.T) {
	r := fakellm.Request{Messages: []fakellm.Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []string{"a", "b"}, ToolCallIDs: []string{"c1", "c2"}},
		{Role: "tool", ToolCallID: "c1", Content: "one"},
		{Role: "tool", ToolCallID: "c2", Content: "two"},
		{Role: "user", Content: "[Tool result for c]: three"},
		{Role: "user", Content: "[Tool error for d]: four"},
	}}
	got := r.ToolResults()
	want := []fakellm.ToolResult{{"a", "c1", "one"}, {"b", "c2", "two"}, {"c", "", "three"}, {"d", "", "four"}}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("result %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if !r.HasToolResult("d") || r.HasToolResult("e") {
		t.Error("HasToolResult")
	}
}
