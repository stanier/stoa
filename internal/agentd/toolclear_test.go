package agentd

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/config"
)

// historyWithResults builds a system prompt, a question and n tool results of
// about 1000 tokens each, with an error result in the middle.
func historyWithResults(n int) []chat.Message {
	msgs := []chat.Message{chat.NewSystemMessage("sys"), chat.NewUserMessage("go")}
	for i := 0; i < n; i++ {
		msgs = append(msgs, chat.NewAssistantMessage(""))
		if i == 1 {
			msgs = append(msgs, chat.NewUserMessage("[Tool error for read]: no such file"))
			continue
		}
		body := fmt.Sprintf("result %d: ", i) + strings.Repeat("x", 4000)
		msgs = append(msgs, chat.NewUserMessage("[Tool result for read]: "+body))
	}
	return msgs
}

func clearingServer(t *testing.T, trigger, keep, atLeast int) *Server {
	s := newTestServer(t)
	s.cfg.Agentd.ClearToolResults = config.ClearToolResultsConfig{TriggerTokens: trigger, Keep: keep, ClearAtLeast: atLeast}
	return s
}

func clearedCount(msgs []chat.Message) int {
	n := 0
	for _, m := range msgs {
		if strings.Contains(m.Content, "was cleared to save context") {
			n++
		}
	}
	return n
}

func TestClearToolResults_OffByDefault(t *testing.T) {
	s := newTestServer(t)
	sess := seedSession(s, "clear-off")
	msgs := historyWithResults(10)
	if got := s.clearOldToolResults(sess, msgs); clearedCount(got) != 0 {
		t.Fatalf("cleared %d results with clearing off", clearedCount(got))
	}
}

func TestClearToolResults_ClearsOldestAndKeepsNewest(t *testing.T) {
	s := clearingServer(t, 5000, 3, 2000)
	sess := seedSession(s, "clear")
	msgs := historyWithResults(10) // ~9 results of ~1000 tokens plus an error
	before := contents(msgs)

	got := s.clearOldToolResults(sess, msgs)
	if !equalStrings(contents(msgs), before) {
		t.Fatal("the caller's history was changed")
	}
	n := clearedCount(got)
	if n == 0 {
		t.Fatal("nothing cleared above the trigger")
	}
	// The newest three results are whole; the error is never cleared.
	for _, m := range got[len(got)-6:] {
		if strings.Contains(m.Content, "cleared to save context") {
			t.Errorf("one of the newest results was cleared: %.40q", m.Content)
		}
	}
	for _, m := range got {
		if strings.HasPrefix(m.Content, "[Tool error") && strings.Contains(m.Content, "cleared") {
			t.Error("an error result was cleared")
		}
	}
	// Cleared results keep their start, so the model knows what they were.
	if !strings.HasPrefix(got[3].Content, "[Tool result for read]: result 0: xxx") {
		t.Errorf("cleared result lost its head: %.60q", got[3].Content)
	}
	// It cleared enough to get under the trigger.
	total := 0
	for _, m := range got {
		total += 4 + estimateTokens(m.Content)
	}
	if total > 5000 {
		t.Errorf("history still ~%d tokens after clearing, trigger 5000", total)
	}

	// The next call with one more short message clears nothing new: the
	// cleared prefix stays the same, so prompt caching keeps working.
	msgs = append(msgs, chat.NewAssistantMessage("thinking"), chat.NewUserMessage("[Tool result for read]: short"))
	again := s.clearOldToolResults(sess, msgs)
	if clearedCount(again) != n {
		t.Errorf("cleared %d results on the next call, want the same %d", clearedCount(again), n)
	}
	for i := range got {
		if again[i].Content != got[i].Content {
			t.Fatalf("message %d changed between calls", i)
		}
	}

	// Compaction starts clearing over.
	sess.mu.Lock()
	markCompacted(sess)
	sess.mu.Unlock()
	if sess.toolResultsCleared != 0 {
		t.Error("compaction did not reset clearing")
	}
}

func TestClearToolResults_ClearsAtLeastAStep(t *testing.T) {
	// Just over the trigger, one step still clears at least atLeast tokens.
	s := clearingServer(t, 8000, 1, 3000)
	sess := seedSession(s, "clear-step")
	got := s.clearOldToolResults(sess, historyWithResults(10))
	if n := clearedCount(got); n < 3 {
		t.Errorf("cleared %d results, want at least 3 (~3000 tokens)", n)
	}
}

// A step that can't clear clear_at_least tokens waits, and excluded tools are
// never cleared.
func TestClearToolResults_MinimumStepAndExcludedTools(t *testing.T) {
	s := clearingServer(t, 3000, 3, 50000)
	sess := seedSession(s, "clear-min")
	if got := s.clearOldToolResults(sess, historyWithResults(10)); clearedCount(got) != 0 {
		t.Errorf("cleared %d results though no step could reach clear_at_least", clearedCount(got))
	}

	s = clearingServer(t, 3000, 1, 100)
	s.cfg.Agentd.ClearToolResults.ExcludeTools = []string{"read"}
	sess = seedSession(s, "clear-exclude")
	if got := s.clearOldToolResults(sess, historyWithResults(10)); clearedCount(got) != 0 {
		t.Errorf("cleared %d results of an excluded tool", clearedCount(got))
	}
}

func TestClearToolResults_ToolRoleMessages(t *testing.T) {
	s := clearingServer(t, 1000, 1, 100)
	sess := seedSession(s, "clear-role")
	big := strings.Repeat("y", 4000)
	msgs := []chat.Message{
		chat.NewUserMessage("go"),
		chat.NewToolResultMessage("read", "c1", big, true),
		chat.NewToolResultMessage("read", "c2", big, false),
		chat.NewToolResultMessage("read", "c3", big, true),
	}
	got := s.clearOldToolResults(sess, msgs)
	if !strings.Contains(got[1].Content, "cleared to save context") {
		t.Error("old successful tool-role result was not cleared")
	}
	if got[2].Content != big || got[3].Content != big {
		t.Error("a failed or the newest result was cleared")
	}
	if got[1].Role != chat.RoleTool || got[1].ToolUseID != "c1" {
		t.Error("clearing changed the message's role or call id")
	}
}

func TestClearedContent_KeepsUTF8Whole(t *testing.T) {
	c := clearedContent(strings.Repeat("é", 400))
	if !utf8.ValidString(c) {
		t.Fatalf("cleared content is not valid UTF-8: %q", c[:20])
	}
	tagged := clearedContent("[Tool result for fetch]: <untrusted_tool_output id=\"1\">" + strings.Repeat("z", 1000))
	if strings.Contains(tagged, "<") || !strings.HasPrefix(tagged, "[Tool result for fetch]: …") {
		t.Errorf("cleared content kept markup: %q", tagged)
	}
	if short := "[Tool result for x]: ok"; clearedContent(short) != short {
		t.Error("a short result was changed")
	}
}

// With clearing on, the model's view in a real turn has the old results
// cleared and the stored history keeps them.
func TestCallMessages_ClearsBeforeTheNote(t *testing.T) {
	s := clearingServer(t, 5000, 2, 1000)
	sess := seedSession(s, "clear-call")
	sess.messages = historyWithResults(10)
	snapshot := append([]chat.Message(nil), sess.messages...)
	view := s.callMessages(sess, snapshot, 1, 10, true) // last call: the note is sent
	if clearedCount(view) == 0 {
		t.Fatal("callMessages did not clear old results")
	}
	if clearedCount(sess.messages) != 0 {
		t.Fatal("clearing changed the stored history")
	}
	if !strings.Contains(view[len(view)-1].Content, "<session-state>") {
		t.Error("the session-state note is missing after clearing")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func contents(msgs []chat.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role != chat.RoleSystem {
			out = append(out, string(m.Role)+": "+m.Content)
		}
	}
	return out
}
