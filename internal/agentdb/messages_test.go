package agentdb

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/stanier/stoa/internal/chat"
)

// openTestDB opens the database named by STOA_TEST_AGENTDB_URL, migrated to
// the latest schema. Skipped when unset.
func openTestDB(t *testing.T) *DB {
	t.Helper()
	dsn := os.Getenv("STOA_TEST_AGENTDB_URL")
	if dsn == "" {
		t.Skip("STOA_TEST_AGENTDB_URL not set; skipping Postgres-backed test")
	}
	ctx := context.Background()
	if err := Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	db, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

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
	if err := db.InsertMessages(ctx, id, msgs, 0); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := db.GetMessages(ctx, id)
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
