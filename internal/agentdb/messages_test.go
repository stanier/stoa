package agentdb

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stanier/stoa/internal/chat"
)

// TestMessages_ToolCallsRoundTrip checks that tool calls survive both
// InsertMessages and ReplaceMessages (compaction, clear and restore rewrite
// the stored history through the latter).
func TestMessages_ToolCallsRoundTrip(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const id = "test-tool-calls-roundtrip"
	_ = db.DeleteSession(ctx, id)
	if err := db.CreateSession(ctx, id, "u1", "default", "web", ToolLimits{}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() { _ = db.DeleteSession(context.Background(), id) })

	msgs := []chat.Message{
		chat.NewUserMessage("look at both"),
		chat.NewAssistantToolCallMessage("Checking both.", []chat.ToolCall{
			{ID: "call_a", Name: "read_file", Input: json.RawMessage(`{"path":"a"}`)},
			{ID: "call_b", Name: "list_dir", Input: json.RawMessage(`{"path":"b"}`)},
		}),
		chat.NewToolResultMessage("read_file", "call_a", "contents", true),
		chat.NewToolResultMessage("list_dir", "call_b", "no such dir", false),
		chat.NewAssistantMessage("Both done."),
	}
	for _, write := range []struct {
		name string
		run  func() error
	}{
		{"insert", func() error { return db.InsertMessages(ctx, id, msgs, 0) }},
		{"replace", func() error { return db.ReplaceMessages(ctx, id, msgs) }},
	} {
		if err := write.run(); err != nil {
			t.Fatalf("%s: %v", write.name, err)
		}
		checkToolCallsRoundTrip(t, db, id, msgs)
	}
}

func checkToolCallsRoundTrip(t *testing.T, db *DB, id string, msgs []chat.Message) {
	t.Helper()
	got, err := db.GetMessages(context.Background(), id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got) != len(msgs) {
		t.Fatalf("got %d messages, want %d", len(got), len(msgs))
	}
	calls := got[1].ToolCalls
	if len(calls) != 2 || calls[0].ID != "call_a" || calls[1].Name != "list_dir" {
		t.Fatalf("tool calls = %+v", calls)
	}
	var in map[string]string
	if err := json.Unmarshal(calls[0].Input, &in); err != nil || in["path"] != "a" {
		t.Fatalf("tool call input = %s (%v)", calls[0].Input, err)
	}
	for _, i := range []int{0, 2, 3, 4} {
		if len(got[i].ToolCalls) != 0 {
			t.Fatalf("message %d has tool calls %+v", i, got[i].ToolCalls)
		}
	}
	if got[3].ToolUseID != "call_b" || got[3].ToolSuccess {
		t.Fatalf("failed tool result = %+v", got[3])
	}
}
