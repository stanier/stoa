package chat

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestNormalizeToolHistory_PairedUnchanged(t *testing.T) {
	msgs := []Message{
		NewUserMessage("hi"),
		NewAssistantToolCallMessage("let me look", []ToolCall{
			{ID: "a", Name: "read", Input: json.RawMessage(`{"p":1}`)},
			{ID: "b", Name: "grep", Input: json.RawMessage(`{}`)},
		}),
		NewToolResultMessage("read", "a", "A", true),
		NewToolResultMessage("grep", "b", "B", false),
		NewAssistantMessage("done"),
	}
	got := NormalizeToolHistory(msgs)
	if !reflect.DeepEqual(got, msgs) {
		t.Fatalf("paired history changed:\n%+v", got)
	}
}

func TestNormalizeToolHistory_OrphanResultBecomesUserText(t *testing.T) {
	msgs := []Message{
		NewSummaryMessage("earlier"),
		NewToolResultMessage("read", "gone", "file body", true),
		NewToolResultMessage("write", "gone2", "denied", false),
		NewUserMessage("next"),
	}
	got := NormalizeToolHistory(msgs)
	if len(got) != 4 {
		t.Fatalf("len = %d", len(got))
	}
	if got[1].Role != RoleUser || got[1].Content != "[Tool result for read]: file body" {
		t.Errorf("orphan result = %+v", got[1])
	}
	if got[2].Content != "[Tool error for write]: denied" {
		t.Errorf("orphan error = %+v", got[2])
	}
}

func TestNormalizeToolHistory_UnansweredCallDropped(t *testing.T) {
	msgs := []Message{
		NewUserMessage("hi"),
		NewAssistantToolCallMessage("", []ToolCall{{ID: "a", Name: "read"}, {ID: "b", Name: "grep"}}),
		NewToolResultMessage("read", "a", "A", true),
		NewUserMessage("next"),
		NewAssistantToolCallMessage("", []ToolCall{{ID: "c", Name: "x"}}),
	}
	got := NormalizeToolHistory(msgs)
	if len(got) != 4 {
		t.Fatalf("len = %d: %+v", len(got), got)
	}
	if len(got[1].ToolCalls) != 1 || got[1].ToolCalls[0].ID != "a" {
		t.Errorf("calls = %+v", got[1].ToolCalls)
	}
	// Input must not be modified.
	if len(msgs[1].ToolCalls) != 2 {
		t.Error("input modified")
	}
}

func TestNormalizeToolHistory_ResultAfterLaterAssistantIsOrphan(t *testing.T) {
	msgs := []Message{
		NewAssistantToolCallMessage("", []ToolCall{{ID: "a", Name: "read"}}),
		NewToolResultMessage("read", "a", "A", true),
		NewAssistantMessage("ok"),
		NewToolResultMessage("read", "a", "again", true),
	}
	got := NormalizeToolHistory(msgs)
	if got[3].Role != RoleUser {
		t.Errorf("late result kept as tool: %+v", got[3])
	}
}

func TestToolCallsJSONRoundTrip(t *testing.T) {
	m := NewAssistantToolCallMessage("x", []ToolCall{{ID: "a", Name: "n", Input: json.RawMessage(`{"k":"v"}`)}})
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back Message
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.ToolCalls) != 1 || string(back.ToolCalls[0].Input) != `{"k":"v"}` {
		t.Fatalf("round trip = %+v", back.ToolCalls)
	}
	// A message without calls must not grow a tool_calls key (file saves stay small).
	b2, err := json.Marshal(NewUserMessage("u"))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b2, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["tool_calls"]; ok {
		t.Error("tool_calls present on plain message")
	}
}
