package agentd

import (
	"context"
	"errors"

	"github.com/stanier/stoa/internal/logging"
)

// Turn cancel: a client's "cancel" message stops the turn running on its
// session. The history is kept as it stands (the user's message and any tool
// results already in), so "continue" can pick the turn up again. Sub-agents
// the turn spawned keep running; they have their own time limit.

// errTurnCancelled is the error a cancelled turn reports to its client.
var errTurnCancelled = errors.New("turn cancelled; send continue to pick it up again")

// trackTurn makes ctx cancellable by cancelTurn for the length of one agentic
// loop on sess. The caller defers the returned func.
func trackTurn(ctx context.Context, sess *Session) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	sess.mu.Lock()
	if sess.turnCancels == nil {
		sess.turnCancels = make(map[int]context.CancelFunc)
	}
	if len(sess.turnCancels) == 0 {
		sess.cancelRequested = false
	}
	id := sess.nextTurnID
	sess.nextTurnID++
	sess.turnCancels[id] = cancel
	sess.mu.Unlock()
	return ctx, func() {
		sess.mu.Lock()
		delete(sess.turnCancels, id)
		sess.mu.Unlock()
		cancel()
	}
}

// cancelTurn cancels every agentic loop running on sess. It reports whether
// one was running.
func cancelTurn(sess *Session) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.turnCancels) == 0 {
		return false
	}
	sess.cancelRequested = true
	for _, cancel := range sess.turnCancels {
		cancel()
	}
	logging.Infof("agentd: turn cancelled by client (session %s)", sess.id)
	return true
}

// turnError returns the error to report for a finished turn: errTurnCancelled
// when a client cancelled it, else err.
func turnError(sess *Session, err error) error {
	if err == nil {
		return nil
	}
	sess.mu.Lock()
	cancelled := sess.cancelRequested
	sess.mu.Unlock()
	if cancelled {
		return errTurnCancelled
	}
	return err
}

// releaseOnce returns a func that frees one slot of sem the first time it is
// called. Turn goroutines call it before sending "done" and defer it too.
func releaseOnce(sem chan struct{}) func() {
	released := false
	return func() {
		if !released {
			released = true
			<-sem
		}
	}
}
