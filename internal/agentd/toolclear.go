package agentd

import (
	"fmt"
	"strings"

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
		if isToolResult(m) {
			total++
		}
	}
	if total-keep > sess.clearedTools {
		// Bytes of the results that could be cleared but aren't yet.
		pending, n := 0, 0
		for _, m := range msgs {
			if !isToolResult(m) {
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
		if !isToolResult(view[i]) {
			continue
		}
		if n < sess.clearedTools {
			view[i].Content = clearedContent(view[i])
		}
		n++
	}
	return view
}

// toolResultPrefix starts the user message the loop appends for a tool's
// result (executeToolCall). Tool errors are short and stay as they are.
const toolResultPrefix = "[Tool result for "

// isToolResult reports whether m carries a tool's output: a tool-role
// message, or the user message the agentd loop writes for a result.
func isToolResult(m chat.Message) bool {
	if m.Role == chat.RoleTool {
		return true
	}
	return m.Role == chat.RoleUser && strings.HasPrefix(m.Content, toolResultPrefix)
}

// clearedContent is what a cleared result is sent as. It keeps the tool name
// (in the loop's own format for user-message results) so the model knows
// which call it was.
func clearedContent(m chat.Message) string {
	note := fmt.Sprintf(clearedNote, len(m.Content))
	if len(note) >= len(m.Content) {
		return m.Content
	}
	if m.Role == chat.RoleUser {
		rest := strings.TrimPrefix(m.Content, toolResultPrefix)
		if name, _, ok := strings.Cut(rest, "]: "); ok && !strings.Contains(name, "\n") {
			return toolResultPrefix + name + "]: " + note
		}
		return note
	}
	return note
}

const clearedNote = "[Older tool result cleared to save context (%d bytes). Call the tool again if you need it.]"
