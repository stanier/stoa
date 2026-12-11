package chat

import "encoding/json"

// ToolCall is one tool call made by the model in an assistant turn.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input,omitempty"`
}

// NewAssistantToolCallMessage returns an assistant message that records the
// text the model wrote this turn (may be empty) and the tool calls it made.
func NewAssistantToolCallMessage(content string, calls []ToolCall) Message {
	msg := NewAssistantMessage(content)
	msg.ToolCalls = calls
	return msg
}

// NormalizeToolHistory returns messages with every tool call paired with its
// result, which provider APIs require:
//
//   - a tool call with no RoleTool result before the next assistant message is
//     dropped from its assistant message (and an assistant message left with no
//     text and no calls is dropped);
//   - a RoleTool result with no matching call (for example after compaction
//     summarised the call away, or in history saved before tool calls were
//     recorded) is turned into a plain user message so its text is kept.
//
// Messages that already pair up are returned unchanged. The input is not
// modified.
func NormalizeToolHistory(msgs []Message) []Message {
	// Collect, for each assistant message, the IDs answered before the next
	// assistant message, and the set of call IDs that are open at each tool
	// result.
	answered := make(map[int]map[string]bool) // assistant index -> answered IDs
	resultOK := make([]bool, len(msgs))
	lastAsst := -1
	open := map[string]bool{}
	for i, m := range msgs {
		switch m.Role {
		case RoleAssistant:
			lastAsst = i
			open = map[string]bool{}
			for _, c := range m.ToolCalls {
				open[c.ID] = true
			}
			answered[i] = map[string]bool{}
		case RoleTool:
			if lastAsst >= 0 && m.ToolUseID != "" && open[m.ToolUseID] {
				resultOK[i] = true
				answered[lastAsst][m.ToolUseID] = true
				delete(open, m.ToolUseID) // a second result for the same call is an orphan
			}
		}
	}

	changed := false
	for i, m := range msgs {
		if m.Role == RoleTool && !resultOK[i] {
			changed = true
			break
		}
		if m.Role == RoleAssistant {
			for _, c := range m.ToolCalls {
				if !answered[i][c.ID] {
					changed = true
					break
				}
			}
		}
	}
	if !changed {
		return msgs
	}

	out := make([]Message, 0, len(msgs))
	for i, m := range msgs {
		switch {
		case m.Role == RoleTool && !resultOK[i]:
			label := "Tool result for "
			if !m.ToolSuccess {
				label = "Tool error for "
			}
			u := NewUserMessage("[" + label + m.ToolName + "]: " + m.Content)
			u.Timestamp = m.Timestamp
			out = append(out, u)
		case m.Role == RoleAssistant && len(m.ToolCalls) > 0:
			kept := make([]ToolCall, 0, len(m.ToolCalls))
			for _, c := range m.ToolCalls {
				if answered[i][c.ID] {
					kept = append(kept, c)
				}
			}
			if len(kept) == 0 && m.Content == "" && m.Thinking == "" {
				continue
			}
			m.ToolCalls = kept
			if len(kept) == 0 {
				m.ToolCalls = nil
			}
			out = append(out, m)
		default:
			out = append(out, m)
		}
	}
	return out
}
