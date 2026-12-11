package agentd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
)

// The step budget and task list must come back from an agentd restart, from
// session files and from Postgres, and compaction must not leave Postgres
// with a history that no longer matches the session.

// seedWork gives sess a step budget, a paused turn and a task list, through
// the task_list tool as the model would.
func seedWork(t *testing.T, sess *Session) {
	t.Helper()
	tool := newTaskListTool(sess)
	for _, p := range []string{
		`{"action":"set_goal","goal":"Port the importer"}`,
		`{"action":"add","tasks":[{"title":"Read the old importer","check":"notes list every format"},{"title":"Write the new one","check":"importer tests pass"}]}`,
		`{"action":"update","id":"t1","status":"done","evidence":"notes cover csv, json, xml"}`,
		`{"action":"update","id":"t2","status":"in_progress"}`,
		`{"action":"log","text":"csv done; json next"}`,
	} {
		if res, _ := tool.Execute(context.Background(), json.RawMessage(p)); !res.Success {
			t.Fatalf("%s: %s", p, res.Error)
		}
	}
	sess.mu.Lock()
	sess.maxSteps = 25
	sess.pausedAfterSteps = 25
	sess.workDirty = true
	sess.mu.Unlock()
}

func assertSameWork(t *testing.T, got, want *Session) {
	t.Helper()
	gw, ww := workSnapshot(got), workSnapshot(want)
	// Times come back from JSON/Postgres; compare them as instants.
	for i := range gw.Tasks.Tasks {
		if i < len(ww.Tasks.Tasks) && gw.Tasks.Tasks[i].UpdatedAt.Equal(ww.Tasks.Tasks[i].UpdatedAt) {
			gw.Tasks.Tasks[i].UpdatedAt = ww.Tasks.Tasks[i].UpdatedAt
		}
	}
	for i := range gw.Tasks.Notes {
		if i < len(ww.Tasks.Notes) && gw.Tasks.Notes[i].At.Equal(ww.Tasks.Notes[i].At) {
			gw.Tasks.Notes[i].At = ww.Tasks.Notes[i].At
		}
	}
	if !reflect.DeepEqual(gw, ww) {
		t.Fatalf("restored work state differs:\n got %+v\nwant %+v", gw, ww)
	}
	// The restored session can keep using its task list.
	got.mu.Lock()
	tools := toolNames(s0CallTools(got))
	got.mu.Unlock()
	if !strings.Contains(tools, taskListToolName) {
		t.Errorf("restored session does not offer task_list: %s", tools)
	}
}

// s0CallTools offers the session's tools as the loop would. Called with sess.mu held.
func s0CallTools(sess *Session) []llm.Tool {
	return (&Server{}).callTools(sess, nil)
}

func TestRestoreFromFile_KeepsWork(t *testing.T) {
	dir := t.TempDir()
	s := newTestServer(t)
	s.cfg.Agentd.SessionDir = dir
	orig := seedSession(s, "work-file")
	seedWork(t, orig)
	s.persistSession(orig)

	s2 := newTestServer(t)
	s2.cfg.Agentd.SessionDir = dir
	s2.loadPersistedSessions()
	sess := s2.sessions["work-file"]
	if sess == nil {
		t.Fatal("session not restored")
	}
	assertSameWork(t, sess, orig)
	if s2.stepBudget(sess) != 25 {
		t.Errorf("restored budget = %d, want 25", s2.stepBudget(sess))
	}
	// The next call says the turn was paused and shows the task list.
	note := lastText(s2.callMessages(sess, []chat.Message{chat.NewUserMessage("continue")}, 25, 25, true))
	for _, want := range []string{"stopped at its step budget (25 calls)", "t2 [in_progress] Write the new one", "csv done; json next"} {
		if !strings.Contains(note, want) {
			t.Errorf("first call after restore missing %q:\n%s", want, note)
		}
	}
}

func TestRestoreFromDB_KeepsWork(t *testing.T) {
	s, _ := newRestoreDBServer(t)
	orig := createViaHandler(t, s, asUser(httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(`{"max_steps":25}`)), "u1"))
	cleanupSession(t, s.agentDB, orig.id)

	// max_steps alone is stored at creation, before any turn.
	s1, _ := newRestoreDBServer(t)
	early, err := s1.loadSessionFromDB(context.Background(), orig.id)
	if err != nil || early == nil || early.maxSteps != 25 {
		t.Fatalf("lazy load before any turn: sess=%v err=%v", early, err)
	}

	seedWork(t, orig)
	s.persistSession(orig)
	if orig.workDirty {
		t.Fatal("work state still dirty after persist")
	}

	s2, _ := newRestoreDBServer(t)
	s2.loadSessionsFromDB()
	sess := s2.sessions[orig.id]
	if sess == nil {
		t.Fatal("session not restored at startup")
	}
	assertSameWork(t, sess, orig)

	s3, _ := newRestoreDBServer(t)
	sess, err = s3.loadSessionFromDB(context.Background(), orig.id)
	if err != nil || sess == nil {
		t.Fatalf("lazy load: %v, %v", sess, err)
	}
	assertSameWork(t, sess, orig)

	// Clearing the conversation clears the task list but keeps the budget.
	rec := httptest.NewRecorder()
	s3.handleClearSession(rec, asUser(httptest.NewRequest(http.MethodPost, "/clear", nil), "u1"), sess)
	s4, _ := newRestoreDBServer(t)
	cleared, _ := s4.loadSessionFromDB(context.Background(), orig.id)
	if cleared == nil || !cleared.tasks.empty() || cleared.maxSteps != 25 || cleared.pausedAfterSteps != 0 {
		t.Fatalf("after clear: %+v", workSnapshot(cleared))
	}
}

// The session is saved after every step, so a restart in the middle of a
// long turn keeps the steps taken so far, and the turn can be continued.
func TestPersist_BetweenSteps(t *testing.T) {
	dir := t.TempDir()
	s := newTestServer(t)
	s.cfg.Agentd.SessionDir = dir
	var savedAtSecondCall string
	llmc := &longRunLLM{reply: func(n int) llm.StreamChunk {
		if n == 1 {
			b, _ := os.ReadFile(sessionPath(dir, "midsave"))
			savedAtSecondCall = string(b)
		}
		if n < 2 {
			return toolCall(n, fmt.Sprintf(`{"action":"log","text":"step %d saved"}`, n))
		}
		return llm.StreamChunk{Content: "finished"}
	}}
	s.llmClient = llmc
	sess := seedSession(s, "midsave")
	if _, _, _, _, err := handleMessage(s, sess, userTurn{Content: "go"}, func(agentproto.Event) {}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(savedAtSecondCall, "step 0 saved") {
		t.Fatalf("first step not saved before the second call:\n%s", savedAtSecondCall)
	}

	// A session restored from that file ends on the tool result and can be
	// continued.
	if err := os.WriteFile(sessionPath(dir, "midsave"), []byte(savedAtSecondCall), 0o600); err != nil {
		t.Fatal(err)
	}
	s2 := newTestServer(t)
	s2.cfg.Agentd.SessionDir = dir
	s2.loadPersistedSessions()
	restored := s2.sessions["midsave"]
	if restored == nil {
		t.Fatal("session not restored")
	}
	s2.llmClient = &longRunLLM{reply: func(int) llm.StreamChunk { return llm.StreamChunk{Content: "picked up"} }}
	if _, _, _, _, err := continueTurn(s2, restored, func(agentproto.Event) {}); err != nil {
		t.Fatalf("restored mid-turn session can't be continued: %v", err)
	}
}
