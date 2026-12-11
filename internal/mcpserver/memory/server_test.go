package memory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stanier/stoa/internal/mcpserver"
)

func newTestServer(t *testing.T, path string, maxEntries int) *Server {
	t.Helper()
	if path == "" {
		path = filepath.Join(t.TempDir(), "memory.json")
	}
	s, err := NewServer(path, "mcp-memory", "test", maxEntries)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return s
}

func call(t *testing.T, s *Server, ctx context.Context, tool string, args map[string]interface{}) (string, bool) {
	t.Helper()
	res, err := s.CallTool(ctx, tool, args)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		sb.WriteString(c.Text)
	}
	return sb.String(), res.IsError
}

func as(user string) context.Context {
	return mcpserver.WithCallerUser(context.Background(), user)
}

func TestMemory_UsersDoNotSeeEachOthersEntries(t *testing.T) {
	s := newTestServer(t, "", 0)

	if _, isErr := call(t, s, as("alice"), "memory_set", map[string]interface{}{"key": "plan", "value": "alice's plan"}); isErr {
		t.Fatal("alice's set failed")
	}
	if _, isErr := call(t, s, as("bob"), "memory_set", map[string]interface{}{"key": "plan", "value": "bob's plan"}); isErr {
		t.Fatal("bob's set failed")
	}

	got, isErr := call(t, s, as("alice"), "memory_get", map[string]interface{}{"key": "plan"})
	if isErr || !strings.Contains(got, "alice's plan") || strings.Contains(got, "bob") {
		t.Errorf("alice got %q (error=%v), want only her own entry", got, isErr)
	}

	for _, tool := range []string{"memory_list", "memory_search"} {
		args := map[string]interface{}{}
		if tool == "memory_search" {
			args["query"] = "plan"
		}
		got, _ := call(t, s, as("bob"), tool, args)
		if strings.Contains(got, "alice") {
			t.Errorf("%s for bob shows alice's entry: %q", tool, got)
		}
	}

	if _, isErr := call(t, s, as("carol"), "memory_get", map[string]interface{}{"key": "plan"}); !isErr {
		t.Error("carol, who saved nothing, could read a plan")
	}
	if _, isErr := call(t, s, as("bob"), "memory_delete", map[string]interface{}{"key": "plan"}); isErr {
		t.Fatal("bob's delete failed")
	}
	if got, isErr := call(t, s, as("alice"), "memory_get", map[string]interface{}{"key": "plan"}); isErr {
		t.Errorf("bob's delete removed alice's entry: %q", got)
	}

	// A call that names no user still uses the shared store, which holds
	// neither user's entries.
	if _, isErr := call(t, s, context.Background(), "memory_get", map[string]interface{}{"key": "plan"}); !isErr {
		t.Error("a call with no user could read a user's entry")
	}
	if _, ok := s.data.Users["carol"]; ok {
		t.Error("a read made a store for carol")
	}
}

func TestMemory_RequireUserRefusesCallsWithoutOne(t *testing.T) {
	s := newTestServer(t, "", 0)
	s.RequireUser(true)

	for _, tool := range []string{"memory_set", "memory_get", "memory_delete", "memory_list", "memory_search", "memory_stats"} {
		got, isErr := call(t, s, context.Background(), tool, map[string]interface{}{"key": "k", "value": "v", "query": "v"})
		if !isErr || !strings.Contains(got, "pass_user_id") {
			t.Errorf("%s without a user: got %q (error=%v), want refusal", tool, got, isErr)
		}
	}
	if _, isErr := call(t, s, as("alice"), "memory_set", map[string]interface{}{"key": "k", "value": "v"}); isErr {
		t.Error("call with a user was refused")
	}
	if len(s.data.Entries) != 0 {
		t.Errorf("shared store has %d entries, want 0", len(s.data.Entries))
	}
}

func TestMemory_CapIsPerStore(t *testing.T) {
	s := newTestServer(t, "", 1)
	if _, isErr := call(t, s, as("alice"), "memory_set", map[string]interface{}{"key": "a", "value": "1"}); isErr {
		t.Fatal("first set failed")
	}
	if _, isErr := call(t, s, as("alice"), "memory_set", map[string]interface{}{"key": "b", "value": "2"}); !isErr {
		t.Error("alice went over the cap")
	}
	if _, isErr := call(t, s, as("bob"), "memory_set", map[string]interface{}{"key": "a", "value": "1"}); isErr {
		t.Error("alice's entries counted against bob's cap")
	}
}

func TestMemory_KeepsUsersAcrossRestartAndLoadsVersion1Files(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.json")
	v1 := `{"entries":{"old":{"key":"old","value":"from before","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}},"version":1}`
	if err := os.WriteFile(path, []byte(v1), 0644); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t, path, 0)
	if got, isErr := call(t, s, context.Background(), "memory_get", map[string]interface{}{"key": "old"}); isErr || !strings.Contains(got, "from before") {
		t.Fatalf("version 1 entry not readable from the shared store: %q (error=%v)", got, isErr)
	}
	if _, isErr := call(t, s, as("alice"), "memory_set", map[string]interface{}{"key": "mine", "value": "alice only"}); isErr {
		t.Fatal("set failed")
	}

	s2 := newTestServer(t, path, 0)
	if got, isErr := call(t, s2, as("alice"), "memory_get", map[string]interface{}{"key": "mine"}); isErr || !strings.Contains(got, "alice only") {
		t.Errorf("alice's entry lost on restart: %q (error=%v)", got, isErr)
	}
	if got, isErr := call(t, s2, context.Background(), "memory_get", map[string]interface{}{"key": "old"}); isErr || !strings.Contains(got, "from before") {
		t.Errorf("shared entry lost on restart: %q (error=%v)", got, isErr)
	}
	if s2.data.Version != storageVersion {
		t.Errorf("version = %d, want %d", s2.data.Version, storageVersion)
	}
}
