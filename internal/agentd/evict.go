package agentd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stanier/stoa/internal/logging"
)

// Long-running agentd: sessions backed by Postgres don't need to stay in
// memory once nobody is using them. handleSessionSubroute and the ACP lookups
// load a session again from Postgres on demand, so the idle sweep can drop it,
// which keeps memory bounded by the sessions in use rather than every session
// ever opened.

const defaultIdleSessionTTL = time.Hour

// idleSessionTTL is how long a session may sit unused before eviction; zero
// or less means never.
func (s *Server) idleSessionTTL() time.Duration {
	if s.cfg == nil {
		return 0
	}
	switch ttl := s.cfg.Agentd.IdleSessionTTL; {
	case ttl < 0:
		return 0
	case ttl == 0:
		return defaultIdleSessionTTL
	default:
		return ttl
	}
}

// acquire marks the session in use. It fails when the idle sweep has already
// dropped it; the caller then looks the session up again.
func (sess *Session) acquire() bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.evicted {
		return false
	}
	sess.refs++
	return true
}

// release ends a use started by acquire.
func (sess *Session) release() {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.refs--
	sess.lastUsed = time.Now()
}

// waitTurn takes the session's turn lock, waiting for a running turn to end.
// It fails when ctx ends first. Callers call endTurn when the turn is over.
func (sess *Session) waitTurn(ctx context.Context) error {
	select {
	case sess.turnSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for the session's running turn: %w", ctx.Err())
	}
}

// tryTurn takes the session's turn lock if no turn is running.
func (sess *Session) tryTurn() bool {
	select {
	case sess.turnSem <- struct{}{}:
		return true
	default:
		return false
	}
}

// errTurnRunning is returned by history rewrites (clear, compact, restore)
// while a turn is running: the turn would append to the old history and its
// messages would be lost.
var errTurnRunning = errors.New("a turn is running on this session; try again when it finishes")

// endTurn releases the turn lock taken by waitTurn or tryTurn.
func (sess *Session) endTurn() { <-sess.turnSem }

// acquireSession returns the live session for id, loading it from Postgres
// when it isn't in memory, and marks it in use. It returns nil, nil when the
// session doesn't exist. Call release when done.
func (s *Server) acquireSession(ctx context.Context, id string) (*Session, error) {
	for attempt := 0; attempt < 3; attempt++ {
		s.mu.RLock()
		sess := s.sessions[id]
		s.mu.RUnlock()
		if sess == nil && s.agentDB != nil {
			var err error
			if sess, err = s.loadSessionFromDB(ctx, id); err != nil {
				return nil, err
			}
		}
		if sess == nil {
			return nil, nil
		}
		if sess.acquire() {
			return sess, nil
		}
		// Evicted between the lookup and acquire; look again.
	}
	return nil, context.DeadlineExceeded
}

// StartIdleEviction starts the sweep that drops idle Postgres-backed sessions
// from memory. It does nothing without a database or when the TTL is
// disabled. The sweep stops with Stop.
func (s *Server) StartIdleEviction() {
	ttl := s.idleSessionTTL()
	if s.agentDB == nil || ttl <= 0 {
		return
	}
	every := max(min(ttl/2, 5*time.Minute), time.Second)
	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopCh:
				return
			case now := <-ticker.C:
				if n := s.evictIdleSessions(now, ttl); n > 0 {
					logging.Infof("agentd: evicted %d idle session(s) from memory", n)
				}
			}
		}
	}()
}

// evictIdleSessions drops sessions unused for longer than ttl and returns how
// many it dropped. A session stays while anything holds it (a connection or a
// request), a turn is running, it has sub-agents or pending permission
// prompts, or it is an ACP session (runs refer to those by ID).
//
// Each candidate is saved first, outside the server lock, and dropped only if
// it is still idle and fully saved afterwards. Dropping before saving would
// let a request reload the session from Postgres before its last messages
// were written.
func (s *Server) evictIdleSessions(now time.Time, ttl time.Duration) int {
	if s.agentDB == nil {
		return 0
	}
	s.mu.RLock()
	var candidates []*Session
	for _, sess := range s.sessions {
		sess.mu.Lock()
		if sess.idleLocked(now, ttl) {
			candidates = append(candidates, sess)
		}
		sess.mu.Unlock()
	}
	s.mu.RUnlock()

	var dropped []*Session
	for _, sess := range candidates {
		s.persistSession(sess)

		s.mu.Lock()
		sess.mu.Lock()
		if s.sessions[sess.id] == sess && sess.idleLocked(now, ttl) && sess.savedLocked() {
			// Hold the turn lock so no turn can start on a dropped session.
			select {
			case sess.turnSem <- struct{}{}:
				sess.evicted = true
				delete(s.sessions, sess.id)
				dropped = append(dropped, sess)
			default: // a turn is running
			}
		}
		sess.mu.Unlock()
		s.mu.Unlock()
	}

	for _, sess := range dropped {
		if sess.tracer != nil {
			_ = sess.tracer.Close() // the trace file is reopened on reload
		}
	}
	return len(dropped)
}

// idleLocked reports whether nothing is using the session and it has been
// unused for longer than ttl. Caller holds sess.mu.
func (sess *Session) idleLocked(now time.Time, ttl time.Duration) bool {
	last := sess.lastUsed
	if last.IsZero() {
		last = sess.createdAt
	}
	return sess.refs == 0 &&
		sess.source != "acp" &&
		!sess.subAgentsActiveLocked() &&
		len(sess.resultQueue) == 0 &&
		len(sess.permPending) == 0 &&
		now.Sub(last) > ttl
}

// subAgentsActiveLocked reports whether a sub-agent is still running or
// waiting. Finished ones stay in sess.subAgents for list_agents and don't
// keep the session in memory. Caller holds sess.mu.
func (sess *Session) subAgentsActiveLocked() bool {
	for _, sa := range sess.subAgents {
		if sa.status == SubAgentStatusRunning || sa.status == SubAgentStatusWaiting {
			return true
		}
	}
	return false
}

// savedLocked reports whether Postgres holds the session's whole history.
// Caller holds sess.mu.
func (sess *Session) savedLocked() bool {
	return sess.persistedGen == sess.historyGen &&
		sess.persistedMsgCount == nonSystemCount(sess.messages)
}
