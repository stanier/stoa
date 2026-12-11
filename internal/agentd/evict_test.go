package agentd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
)

// Idle Postgres-backed sessions are dropped from memory and come back from
// the database on next use, so a long-running agentd holds only the sessions
// in use.

func newEvictDBSession(t *testing.T) (*Server, *Session) {
	t.Helper()
	s, _ := newRestoreDBServer(t)
	sess := createViaHandler(t, s, asUser(httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(`{}`)), "u1"))
	cleanupSession(t, s.agentDB, sess.id)
	appendTurn(sess, 2, "before")
	s.persistSession(sess)
	return s, sess
}

func inMemory(s *Server, id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.sessions[id]
	return ok
}

func TestEvict_IdleSessionDroppedThenReloadedOnUse(t *testing.T) {
	s, sess := newEvictDBSession(t)
	appendTurn(sess, 1, "unsaved") // the sweep saves before dropping

	later := time.Now().Add(2 * time.Hour)
	if n := s.evictIdleSessions(later, time.Hour); n != 1 {
		t.Fatalf("evicted %d sessions, want 1", n)
	}
	if inMemory(s, sess.id) {
		t.Fatal("idle session still in memory")
	}

	// The session list still shows its message count from the DB.
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, asUser(httptest.NewRequest(http.MethodGet, "/sessions", nil), "u1"))
	var infos []agentproto.SessionInfo
	_ = json.NewDecoder(rec.Body).Decode(&infos)
	found := false
	for _, in := range infos {
		if in.ID == sess.id {
			found = true
			if in.MessageCount != 6 {
				t.Errorf("listed message count = %d for an evicted session, want 6", in.MessageCount)
			}
		}
	}
	if !found {
		t.Errorf("evicted session missing from the list (%d listed)", len(infos))
	}

	rec = httptest.NewRecorder()
	req := asUser(httptest.NewRequest(http.MethodGet, "/sessions/"+sess.id+"/messages", nil), "u1")
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("messages after eviction: %d %s", rec.Code, rec.Body)
	}
	var msgs []chat.Message
	_ = json.NewDecoder(rec.Body).Decode(&msgs)
	if len(msgs) != 6 {
		t.Fatalf("got %d messages after reload, want 6 (4 saved + 2 saved by the sweep)", len(msgs))
	}
	if !inMemory(s, sess.id) {
		t.Fatal("session not back in memory after use")
	}
	// Freshly loaded, so not idle.
	if n := s.evictIdleSessions(time.Now(), time.Hour); n != 0 {
		t.Fatalf("evicted a session that was just used")
	}
}

func TestEvict_KeepsSessionsInUse(t *testing.T) {
	later := time.Now().Add(2 * time.Hour)

	t.Run("held by a request or connection", func(t *testing.T) {
		s, sess := newEvictDBSession(t)
		if !sess.acquire() {
			t.Fatal("acquire failed")
		}
		defer sess.release()
		if s.evictIdleSessions(later, time.Hour) != 0 || !inMemory(s, sess.id) {
			t.Fatal("evicted a held session")
		}
	})
	t.Run("turn running", func(t *testing.T) {
		s, sess := newEvictDBSession(t)
		sess.turnSem <- struct{}{}
		defer func() { <-sess.turnSem }()
		if s.evictIdleSessions(later, time.Hour) != 0 {
			t.Fatal("evicted a session with a running turn")
		}
	})
	t.Run("ACP session", func(t *testing.T) {
		s, sess := newEvictDBSession(t)
		sess.mu.Lock()
		sess.source = "acp"
		sess.mu.Unlock()
		if s.evictIdleSessions(later, time.Hour) != 0 {
			t.Fatal("evicted an ACP session")
		}
	})
	t.Run("sub-agent running", func(t *testing.T) {
		s, sess := newEvictDBSession(t)
		sess.mu.Lock()
		sess.subAgents = map[string]*SubAgent{"a": {id: "a", status: SubAgentStatusRunning}}
		sess.mu.Unlock()
		if s.evictIdleSessions(later, time.Hour) != 0 {
			t.Fatal("evicted a session with a running sub-agent")
		}
	})
	t.Run("recently used", func(t *testing.T) {
		s, sess := newEvictDBSession(t)
		sess.acquire()
		sess.release()
		if s.evictIdleSessions(time.Now(), time.Hour) != 0 {
			t.Fatal("evicted a session used just now")
		}
	})
	t.Run("no database", func(t *testing.T) {
		s := newTestServer(t)
		seedSession(s, "mem-only")
		if s.evictIdleSessions(later, time.Hour) != 0 || !inMemory(s, "mem-only") {
			t.Fatal("evicted a session that only exists in memory")
		}
	})
}

// Requests racing the sweep either get a live session or load a fresh one;
// nobody ends up holding a session the sweep already dropped.
func TestEvict_RacingRequests(t *testing.T) {
	s, sess := newEvictDBSession(t)
	id := sess.id

	stop := make(chan struct{})
	var sweeper sync.WaitGroup
	sweeper.Add(1)
	go func() {
		defer sweeper.Done()
		for {
			select {
			case <-stop:
				return
			default:
				s.evictIdleSessions(time.Now().Add(time.Hour), time.Nanosecond)
			}
		}
	}()

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				got, err := s.acquireSession(context.Background(), id)
				if err != nil || got == nil {
					t.Errorf("acquire: %v, %v", got, err)
					return
				}
				got.mu.Lock()
				evicted := got.evicted
				got.mu.Unlock()
				if evicted {
					t.Error("holding a session the sweep dropped")
				}
				got.release()
			}
		}()
	}
	wg.Wait()
	close(stop)
	sweeper.Wait()
}

func TestIdleSessionTTL_Config(t *testing.T) {
	s := newTestServer(t)
	if got := s.idleSessionTTL(); got != defaultIdleSessionTTL {
		t.Errorf("default = %v", got)
	}
	s.cfg.Agentd.IdleSessionTTL = 10 * time.Minute
	if got := s.idleSessionTTL(); got != 10*time.Minute {
		t.Errorf("set = %v", got)
	}
	s.cfg.Agentd.IdleSessionTTL = -1
	if got := s.idleSessionTTL(); got != 0 {
		t.Errorf("disabled = %v", got)
	}
}

// With Postgres, start-up loads nothing; sessions are listed from the DB and
// loaded on first use, through the HTTP API and the local client alike.
func TestStartup_DBSessionsLoadOnFirstUse(t *testing.T) {
	_, sess := newEvictDBSession(t)
	id := sess.id

	s2, _ := newRestoreDBServer(t)
	s2.cfg.Agentd.SessionDir = t.TempDir() // the compose setup sets both
	s2.loadPersistedSessions()
	if inMemory(s2, id) {
		t.Fatal("start-up preloaded a Postgres session")
	}

	infos, err := NewLocalClient(s2).ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, in := range infos {
		if in.ID == id {
			listed = true
			if in.MessageCount != 4 {
				t.Errorf("local list message count = %d, want 4", in.MessageCount)
			}
		}
	}
	if !listed {
		t.Fatal("local client doesn't list a session that isn't loaded")
	}

	got, err := s2.acquireSession(context.Background(), id)
	if err != nil || got == nil {
		t.Fatalf("first use: %v, %v", got, err)
	}
	defer got.release()
	if n := len(nonSystemContents(got)); n != 4 {
		t.Fatalf("loaded %d messages, want 4", n)
	}
}

// Finished sub-agents stay listed but don't pin the session in memory.
func TestEvict_FinishedSubAgentsDontPinSession(t *testing.T) {
	s, sess := newEvictDBSession(t)
	sess.mu.Lock()
	sess.subAgents = map[string]*SubAgent{
		"a": {id: "a", status: SubAgentStatusCompleted},
		"b": {id: "b", status: SubAgentStatusCancelled},
	}
	sess.mu.Unlock()
	if s.evictIdleSessions(time.Now().Add(2*time.Hour), time.Hour) != 1 || inMemory(s, sess.id) {
		t.Fatal("finished sub-agents kept the session in memory")
	}
}
