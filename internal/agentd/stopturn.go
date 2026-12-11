package agentd

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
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

// stoppedNote ends a reply the user stopped, so the model knows on the next
// turn that it was cut off rather than finished.
const stoppedNote = "\n\n[Stopped by the user]"

// streamedReply passes a turn's events on to the client and remembers the
// reply text streamed since the last tool call, which the loop only adds to
// the history once the model finishes. If the user stops the turn mid-reply,
// keepStopped saves that text, so "stop" keeps what was said up to that
// point, as Claude Code's Esc does.
type streamedReply struct {
	send func(agentproto.Event)

	mu      sync.Mutex
	current strings.Builder // text streamed since the last tool call
	last    string          // the previous reply's text, for the done event
}

func (r *streamedReply) sendEvent(ev agentproto.Event) {
	r.mu.Lock()
	switch ev.Type {
	case agentproto.EventTypeChunk:
		if ev.Chunk != nil {
			r.current.WriteString(ev.Chunk.Content)
		}
	case agentproto.EventTypeToolInvoked:
		if r.current.Len() > 0 {
			r.last = r.current.String()
		}
		r.current.Reset()
	}
	r.mu.Unlock()
	r.send(ev)
}

// keepStopped adds the reply cut off by a stop to the history and returns the
// text the client should keep showing in the done event.
func (r *streamedReply) keepStopped(sess *Session) string {
	r.mu.Lock()
	text := r.current.String()
	last := r.last
	r.mu.Unlock()
	if strings.TrimSpace(text) == "" {
		// Stopped between replies (during a tool call): nothing was cut off.
		return last
	}
	sess.mu.Lock()
	sess.messages = append(sess.messages, chat.NewAssistantMessage(text+stoppedNote))
	sess.mu.Unlock()
	return text
}
