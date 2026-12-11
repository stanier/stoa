package agentd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/config"
)

// Stored history must follow the in-memory history through rewrites
// (compaction, clear, restore), not only appends. The DB writer used to keep a
// high-water mark and insert with ON CONFLICT DO NOTHING, so after a
// compaction every new message landed on a seq that already existed and was
// dropped; a restart then brought back the pre-compaction history.

// nonSystemContents lists the contents of a session's non-system messages.
func nonSystemContents(sess *Session) []string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	var out []string
	for _, m := range sess.messages {
		if m.Role != "system" {
			out = append(out, string(m.Role)+":"+m.Content)
		}
	}
	return out
}

func appendTurn(sess *Session, n int, tag string) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for i := 0; i < n; i++ {
		sess.messages = append(sess.messages,
			chat.NewUserMessage(fmt.Sprintf("%s user %d", tag, i)),
			chat.NewAssistantMessage(fmt.Sprintf("%s reply %d", tag, i)))
	}
}

// assertReloadMatches loads the session into a fresh server and compares it
// with the live one.
func assertReloadMatches(t *testing.T, live *Session) {
	t.Helper()
	s2, _ := newRestoreDBServer(t)
	got, err := s2.loadSessionFromDB(context.Background(), live.id)
	if err != nil || got == nil {
		t.Fatalf("reload: %v, %v", got, err)
	}
	want := nonSystemContents(live)
	have := nonSystemContents(got)
	if strings.Join(have, "\n") != strings.Join(want, "\n") {
		t.Fatalf("stored history differs from memory\nstored (%d): %q\nmemory (%d): %q",
			len(have), have, len(want), want)
	}
}

func newHistoryDBSession(t *testing.T) (*Server, *Session) {
	t.Helper()
	s, _ := newRestoreDBServer(t)
	s.llmClient = &mockLLMForAgentd{}
	s.cfg.Compaction = config.CompactionConfig{
		Enabled:          true,
		MaxTokens:        100000,
		CompactThreshold: 10,
		KeepRecent:       2,
		Strategy:         "sliding_window",
	}
	sess := createViaHandler(t, s, asUser(httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(`{}`)), "u1"))
	cleanupSession(t, s.agentDB, sess.id)
	return s, sess
}

func TestPersist_AutoCompactionThenMoreTurns(t *testing.T) {
	s, sess := newHistoryDBSession(t)

	appendTurn(sess, 6, "early")
	s.persistSession(sess)

	// The end of a turn: new messages, auto-compaction, then the save.
	appendTurn(sess, 1, "compacting")
	s.maybeAutoCompact(context.Background(), sess, 1000, nil)
	s.persistSession(sess)
	assertReloadMatches(t, sess)

	// Later turns keep being saved.
	appendTurn(sess, 2, "after")
	s.persistSession(sess)
	assertReloadMatches(t, sess)
}

func TestPersist_ManualCompaction(t *testing.T) {
	s, sess := newHistoryDBSession(t)
	appendTurn(sess, 5, "early")
	s.persistSession(sess)

	rec := httptest.NewRecorder()
	s.handleCompactSession(rec, httptest.NewRequest(http.MethodPost, "/compact", nil), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("compact: %d %s", rec.Code, rec.Body)
	}
	appendTurn(sess, 1, "after")
	s.persistSession(sess)
	assertReloadMatches(t, sess)
}

func TestPersist_ClearThenNewTurn(t *testing.T) {
	s, sess := newHistoryDBSession(t)
	appendTurn(sess, 4, "old")
	s.persistSession(sess)

	rec := httptest.NewRecorder()
	s.handleClearSession(rec, asUser(httptest.NewRequest(http.MethodPost, "/clear", nil), "u1"), sess)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body)
	}
	appendTurn(sess, 1, "new")
	s.persistSession(sess)
	assertReloadMatches(t, sess)
}

func TestPersist_RestoreEndpointIsSaved(t *testing.T) {
	s, sess := newHistoryDBSession(t)
	appendTurn(sess, 4, "old")
	s.persistSession(sess)

	body := `[{"role":"user","content":"restored question"},{"role":"assistant","content":"restored answer"}]`
	rec := httptest.NewRecorder()
	s.handleRestoreMessages(rec, httptest.NewRequest(http.MethodPost, "/restore", strings.NewReader(body)), sess)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	assertReloadMatches(t, sess)
	if got := nonSystemContents(sess); len(got) != 2 {
		t.Fatalf("restored history = %q", got)
	}
}

func TestPersist_LocalClientClearAndRestore(t *testing.T) {
	s, sess := newHistoryDBSession(t)
	c := &LocalClient{srv: s}
	appendTurn(sess, 3, "old")
	s.persistSession(sess)

	if err := c.ClearSession(context.Background(), sess.id); err != nil {
		t.Fatalf("clear: %v", err)
	}
	assertReloadMatches(t, sess)

	if err := c.RestoreMessages(context.Background(), sess.id, []chat.Message{
		chat.NewUserMessage("a"), chat.NewAssistantMessage("b"), chat.NewUserMessage("c"),
	}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	assertReloadMatches(t, sess)
}

// Saves racing with appends and rewrites still converge on what is in memory.
func TestPersist_ConcurrentSavesAndRewrites(t *testing.T) {
	s, sess := newHistoryDBSession(t)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				appendTurn(sess, 1, fmt.Sprintf("w%d-%d", w, i))
				if i%5 == 4 {
					sess.mu.Lock()
					keep := sess.messages[len(sess.messages)-2:]
					sess.replaceHistoryLocked(append([]chat.Message{chat.NewSummaryMessage("rewritten")}, keep...))
					sess.mu.Unlock()
				}
				s.persistSession(sess)
			}
		}(w)
	}
	wg.Wait()
	s.persistSession(sess)
	assertReloadMatches(t, sess)
}

// File mode writes the whole session each time, so it was already right; the
// restore endpoint just never saved.
func TestPersist_RestoreEndpointSavedToFile(t *testing.T) {
	s := newTestServer(t)
	s.cfg.Agentd.SessionDir = t.TempDir()
	sess := seedSession(s, "file-restore")

	body := `[{"role":"user","content":"q"},{"role":"assistant","content":"a"}]`
	rec := httptest.NewRecorder()
	s.handleRestoreMessages(rec, httptest.NewRequest(http.MethodPost, "/restore", strings.NewReader(body)), sess)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("restore: %d", rec.Code)
	}
	loaded, err := loadAllSessions(s.cfg.Agentd.SessionDir)
	if err != nil || len(loaded) != 1 || len(loaded[0].Messages) != 2 {
		t.Fatalf("session file after restore: %+v, %v", loaded, err)
	}
}
