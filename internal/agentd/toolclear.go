package agentd

import (
	"fmt"

	"github.com/stanier/stoa/internal/chat"
)

// Tool result clearing, after Anthropic's "Effective context engineering for
// AI agents": a tool result deep in the history is rarely needed again, but
// it is sent with every later call until compaction. Once the older results
// add up to more than a threshold, their content is replaced with a short
// note in what goes to the model. The stored history keeps them, so clients,
// compaction and restore see everything.
//
// Clearing moves forward in one step and then stays put until the threshold
// is crossed again, so the start of the request is identical from one call to
// the next and provider prompt caches keep hitting in between.

const (
	defaultToolResultKeep    = 4
	defaultToolResultClearAt = 200_000
)

// toolResultClearing returns how many of the newest tool results to keep and
// the byte threshold for clearing the older ones; ok is false when clearing
// is off.
func (s *Server) toolResultClearing() (keep, clearAt int, ok bool) {
	keep, clearAt = defaultToolResultKeep, defaultToolResultClearAt
	if s.cfg == nil {
		return keep, clearAt, true
	}
	c := s.cfg.Agentd.ToolResultClearing
	if c.Disabled {
		return 0, 0, false
	}
	if c.Keep > 0 {
		keep = c.Keep
	}
	if c.ClearAt > 0 {
		clearAt = c.ClearAt
	}
	return keep, clearAt, true
}

// toolResultsViewLocked returns msgs as they should be sent to the model, with
// cleared tool results replaced by a note. It returns msgs itself (no copy)
// when nothing is cleared. Caller holds sess.mu; msgs is sess.messages.
func (s *Server) toolResultsViewLocked(sess *Session, msgs []chat.Message) []chat.Message {
	keep, clearAt, ok := s.toolResultClearing()
	if !ok {
		return msgs
	}
	if sess.clearedGen != sess.historyGen { // compaction, clear or restore
		sess.clearedGen = sess.historyGen
		sess.clearedTools = 0
	}

	total := 0
	for _, m := range msgs {
		if m.Role == chat.RoleTool {
			total++
		}
	}
	if total-keep > sess.clearedTools {
		// Bytes of the results that could be cleared but aren't yet.
		pending, n := 0, 0
		for _, m := range msgs {
			if m.Role != chat.RoleTool {
				continue
			}
			if n >= sess.clearedTools && n < total-keep {
				pending += len(m.Content)
			}
			n++
		}
		if pending > clearAt {
			sess.clearedTools = total - keep
		}
	}
	if sess.clearedTools == 0 {
		return msgs
	}

	view := make([]chat.Message, len(msgs))
	copy(view, msgs)
	n := 0
	for i := range view {
		if view[i].Role != chat.RoleTool {
			continue
		}
		if n < sess.clearedTools && len(view[i].Content) > len(clearedNote) {
			view[i].Content = fmt.Sprintf(clearedNote, len(view[i].Content))
		}
		n++
	}
	return view
}

const clearedNote = "[Older tool result cleared to save context (%d bytes). Call the tool again if you need it.]"
