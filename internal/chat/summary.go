package chat

// Compaction leaves two kinds of RoleSummary message in a history: the
// summary of the compacted messages, which the model needs, and short
// notices for the person ("Conversation automatically compacted."), which it
// does not. LLM providers have no summary role, so ForModel turns a real
// summary into a user message and drops the notices.

// SummaryPrefix starts a compaction summary when it is sent to a model.
const SummaryPrefix = "[Summary of the earlier conversation, which was compacted]\n"

// Display-only notices that compaction adds after the summary.
const (
	CompactedAutoNotice   = "Conversation automatically compacted."
	CompactedManualNotice = "Conversation manually compacted"
	CompactedTUINotice    = "Conversation compacted. Earlier messages summarized."
)

// IsCompactionNotice reports whether m is a display-only compaction notice.
func IsCompactionNotice(m Message) bool {
	if m.Role != RoleSummary {
		return false
	}
	switch m.Content {
	case CompactedAutoNotice, CompactedManualNotice, CompactedTUINotice:
		return true
	}
	return false
}

// ForModel returns m as an LLM provider should see it, and false when m
// should not be sent at all. A compaction summary becomes a user message
// that says what it is; notes and compaction notices are dropped. Every
// other message is returned unchanged.
func ForModel(m Message) (Message, bool) {
	switch m.Role {
	case RoleNote:
		return m, false
	case RoleSummary:
		if IsCompactionNotice(m) || m.Content == "" {
			return m, false
		}
		m.Role = RoleUser
		m.Content = SummaryPrefix + m.Content
		return m, true
	}
	return m, true
}
