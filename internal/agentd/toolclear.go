package agentd

import (
	"strings"
	"unicode/utf8"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/config"
	"github.com/stanier/stoa/internal/logging"
)

// Tool-result clearing, after Anthropic's context editing: in a long session
// most of the history is old tool output the model has already acted on.
// Once the history sent to the model passes agentd.clear_tool_results
// .trigger_tokens, the oldest successful tool results are replaced by a short
// placeholder in what is sent, while the newest few are always sent whole.
// The stored history keeps every result, so restore, the UI and compaction
// still see them.
//
// The cleared part only grows, and by at least clear_at_least tokens at a
// time, so the start of the history stays the same from one call to the next
// and prompt caching keeps working between clearing steps.

const (
	// clearedHeadChars is how much of a cleared result is kept, so the model
	// can still tell which result it was.
	clearedHeadChars = 200
	clearedNotice    = "\n[The rest of this tool result was cleared to save context. Call the tool again if you need it.]"
)

// clearToolResultsSettings returns the clearing settings, or ok false when
// clearing is off.
func (s *Server) clearToolResultsSettings() (trigger, keep, atLeast int, exclude []string, ok bool) {
	if s.cfg == nil || s.cfg.Agentd.ClearToolResults.TriggerTokens <= 0 {
		return 0, 0, 0, nil, false
	}
	c := s.cfg.Agentd.ClearToolResults
	keep, atLeast = c.Keep, c.ClearAtLeast
	if keep <= 0 {
		keep = config.DefaultClearToolResultsKeep
	}
	if atLeast <= 0 {
		atLeast = config.DefaultClearToolResultsAtLeast
	}
	return c.TriggerTokens, keep, atLeast, c.ExcludeTools, true
}

// isClearableToolResult reports whether m is a successful tool result from a
// tool not in exclude: a tool-role message, or the "[Tool result for NAME]:
// ..." user message agentd stores today. Errors are short and worth keeping,
// so they are not cleared.
func isClearableToolResult(m chat.Message, exclude []string) bool {
	var name string
	switch m.Role {
	case chat.RoleTool:
		if !m.ToolSuccess {
			return false
		}
		name = m.ToolName
	case chat.RoleUser:
		const prefix = "[Tool result for "
		if !strings.HasPrefix(m.Content, prefix) {
			return false
		}
		rest := m.Content[len(prefix):]
		if i := strings.Index(rest, "]:"); i >= 0 {
			name = rest[:i]
		}
	default:
		return false
	}
	for _, x := range exclude {
		if x == name {
			return false
		}
	}
	return true
}

// estimateTokens is the same rough estimate compaction's char counter uses.
func estimateTokens(content string) int { return len(content)/4 + 1 }

// clearedContent is what is sent in place of a cleared result.
func clearedContent(content string) string {
	if len(content) <= clearedHeadChars+len(clearedNotice) {
		return content
	}
	head := content[:clearedHeadChars]
	// Stop before any markup, such as the opening tag of a block that marks
	// untrusted output, so the head never leaves a tag open.
	if i := strings.IndexByte(head, '<'); i >= 0 {
		head = head[:i]
	}
	// Don't cut a UTF-8 sequence in half.
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	return head + "…" + clearedNotice
}

// clearOldToolResults returns msgs with old tool results cleared, as the
// session's clearing state and settings say. It returns msgs itself when
// nothing is cleared, and a copy otherwise; the caller's slice is never
// changed.
func (s *Server) clearOldToolResults(sess *Session, msgs []chat.Message) []chat.Message {
	trigger, keep, atLeast, exclude, ok := s.clearToolResultsSettings()
	if !ok {
		return msgs
	}

	var results []int // indexes of clearable results in msgs, oldest first
	total := 0
	for i, m := range msgs {
		total += 4 + estimateTokens(m.Content)
		if isClearableToolResult(m, exclude) {
			results = append(results, i)
		}
	}

	sess.mu.Lock()
	cleared := sess.toolResultsCleared
	if cleared > len(results) {
		// The history was replaced by something shorter; start over.
		cleared = 0
	}
	clearable := len(results) - keep
	if clearable < 0 {
		clearable = 0
	}
	if cleared > clearable {
		cleared = clearable
	}

	// What the history would weigh with the current cleared part.
	saved := 0
	for _, i := range results[:cleared] {
		saved += estimateTokens(msgs[i].Content) - estimateTokens(clearedContent(msgs[i].Content))
	}
	if total-saved > trigger && cleared < clearable {
		// Clear more: at least atLeast tokens, and enough to get back under
		// the trigger if the clearable results allow it.
		need := total - saved - trigger
		if need < atLeast {
			need = atLeast
		}
		step, next := 0, cleared
		for next < clearable && step < need {
			c := msgs[results[next]].Content
			step += estimateTokens(c) - estimateTokens(clearedContent(c))
			next++
		}
		// A step smaller than clear_at_least isn't worth breaking the prompt
		// cache for; wait until more can go.
		if step >= atLeast {
			cleared = next
			logging.Infof("agentd: session %s: cleared %d old tool results (~%d tokens) from what the model is sent",
				sess.id, cleared, saved+step)
		}
	}
	sess.toolResultsCleared = cleared
	sess.mu.Unlock()

	if cleared == 0 {
		return msgs
	}
	out := make([]chat.Message, len(msgs))
	copy(out, msgs)
	for _, i := range results[:cleared] {
		out[i].Content = clearedContent(out[i].Content)
	}
	return out
}
