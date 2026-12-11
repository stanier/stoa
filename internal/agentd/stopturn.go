package agentd

import (
	"context"
	"errors"
)

// errTurnStopped is the cancel cause when the user stops a running turn.
var errTurnStopped = errors.New("stopped by the user")

// startTurn makes ctx cancellable by stopTurn for as long as the turn runs.
// The returned func ends the turn; call it when the agentic loop returns.
func (sess *Session) startTurn(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	sess.mu.Lock()
	sess.stopCurrentTurn = cancel
	sess.mu.Unlock()
	return ctx, func() {
		sess.mu.Lock()
		sess.stopCurrentTurn = nil
		sess.mu.Unlock()
		cancel(nil)
	}
}

// stopTurn stops the session's running turn, if any, and reports whether one
// was running. Sub-agents the turn started keep running; cancel_agent stops
// those.
func (sess *Session) stopTurn() bool {
	sess.mu.Lock()
	stop := sess.stopCurrentTurn
	sess.mu.Unlock()
	if stop == nil {
		return false
	}
	stop(errTurnStopped)
	return true
}

// stoppedByUser reports whether ctx ended because the user stopped the turn.
func stoppedByUser(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errTurnStopped)
}
