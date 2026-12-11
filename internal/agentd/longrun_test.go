package agentd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/config"
	"github.com/stanier/stoa/internal/llm"
)

// longRunLLM is an llm.Client whose reply to call n comes from reply(n).
// It records the messages and tools of every call.
type longRunLLM struct {
	mu    sync.Mutex
	calls [][]chat.Message
	tools [][]llm.Tool
	reply func(n int) llm.StreamChunk
}

func (c *longRunLLM) StreamMessage(_ context.Context, msgs []chat.Message, tools []llm.Tool) (<-chan llm.StreamChunk, error) {
	c.mu.Lock()
	n := len(c.calls)
	c.calls = append(c.calls, append([]chat.Message(nil), msgs...))
	c.tools = append(c.tools, append([]llm.Tool(nil), tools...))
	c.mu.Unlock()
	chunk := c.reply(n)
	chunk.Done = true
	ch := make(chan llm.StreamChunk, 1)
	ch <- chunk
	close(ch)
	return ch, nil
}
func (c *longRunLLM) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "the earlier work was about the widget", nil
}
func (c *longRunLLM) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (c *longRunLLM) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

func (c *longRunLLM) call(n int) []chat.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[n]
}

func (c *longRunLLM) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

// toolCall returns a reply that calls task_list with params.
func toolCall(n int, params string) llm.StreamChunk {
	return llm.StreamChunk{ToolUse: &llm.ToolUse{ID: fmt.Sprintf("tu%d", n), Name: taskListToolName, Parameters: json.RawMessage(params)}}
}

// lastText is the content of the last message of a call.
func lastText(msgs []chat.Message) string {
	if len(msgs) == 0 {
		return ""
	}
	return msgs[len(msgs)-1].Content
}

func collectEvents() (func(agentproto.Event), func() []agentproto.Event) {
	var mu sync.Mutex
	var evs []agentproto.Event
	return func(e agentproto.Event) {
			mu.Lock()
			evs = append(evs, e)
			mu.Unlock()
		}, func() []agentproto.Event {
			mu.Lock()
			defer mu.Unlock()
			return append([]agentproto.Event(nil), evs...)
		}
}

// --- task list ---

func TestTaskState_Apply(t *testing.T) {
	now := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)
	var st taskState
	mustApply := func(in taskListInput) string {
		t.Helper()
		out, err := st.apply(in, now)
		if err != nil {
			t.Fatalf("%+v: %v", in, err)
		}
		return out
	}
	add := taskListInput{Action: "add"}
	add.Tasks = append(add.Tasks, struct {
		Title string `json:"title"`
		Check string `json:"check"`
	}{"Parse the config", "go test ./config passes"}, struct {
		Title string `json:"title"`
		Check string `json:"check"`
	}{"Write the docs", ""})
	if out := mustApply(add); out != "Added t1, t2." {
		t.Fatalf("add: %q", out)
	}
	mustApply(taskListInput{Action: "set_goal", Goal: "Ship config parsing"})

	// done needs evidence; dropped needs a reason.
	if _, err := st.apply(taskListInput{Action: "update", ID: "t1", Status: "done"}, now); err == nil ||
		!strings.Contains(err.Error(), "go test ./config passes") {
		t.Errorf("done without evidence: err = %v, want it to name the check", err)
	}
	if _, err := st.apply(taskListInput{Action: "update", ID: "t2", Status: "dropped"}, now); err == nil {
		t.Error("dropped without a note was accepted")
	}
	if _, err := st.apply(taskListInput{Action: "update", ID: "t9", Status: "todo"}, now); err == nil {
		t.Error("update of a missing task was accepted")
	}
	if _, err := st.apply(taskListInput{Action: "update", ID: "t1", Status: "passing"}, now); err == nil {
		t.Error("unknown status was accepted")
	}
	if _, err := st.apply(taskListInput{Action: "delete", ID: "t1"}, now); err == nil {
		t.Error("unknown action was accepted")
	}
	mustApply(taskListInput{Action: "update", ID: "t1", Status: "done", Evidence: "ran go test ./config: ok"})
	mustApply(taskListInput{Action: "update", ID: "t2", Status: "in_progress"})
	mustApply(taskListInput{Action: "log", Text: "config done, docs next"})

	if got := st.openCount(); got != 1 {
		t.Errorf("openCount = %d, want 1", got)
	}
	brief := st.render(renderBrief)
	for _, want := range []string{"Goal: Ship config parsing", "- t2 [in_progress] Write the docs", "Done: t1", "config done, docs next"} {
		if !strings.Contains(brief, want) {
			t.Errorf("brief render missing %q:\n%s", want, brief)
		}
	}
	if strings.Contains(brief, "ran go test") {
		t.Errorf("brief render shows a closed task's evidence:\n%s", brief)
	}
	if full := st.render(renderFull); !strings.Contains(full, "evidence: ran go test ./config: ok") {
		t.Errorf("full render missing evidence:\n%s", full)
	}
}

func TestTaskState_NotesAreCapped(t *testing.T) {
	var st taskState
	now := time.Now()
	for i := 0; i < maxProgressNotes+7; i++ {
		if _, err := st.apply(taskListInput{Action: "log", Text: fmt.Sprintf("note %d", i)}, now); err != nil {
			t.Fatal(err)
		}
	}
	if len(st.Notes) != maxProgressNotes || st.NotesDropped != 7 {
		t.Fatalf("notes = %d, dropped = %d", len(st.Notes), st.NotesDropped)
	}
	if st.Notes[0].Text != "note 7" {
		t.Errorf("oldest kept note = %q, want note 7", st.Notes[0].Text)
	}
	if brief := st.render(renderBrief); !strings.Contains(brief, fmt.Sprintf("latest %d of %d", reminderNotes, maxProgressNotes+7)) {
		t.Errorf("brief render does not count hidden notes:\n%s", brief)
	}
}

func TestTaskListTool_MarksWorkDirty(t *testing.T) {
	sess := newSession("s", "", "", "", "", nil)
	tool := newTaskListTool(sess)
	res, _ := tool.Execute(context.Background(), json.RawMessage(`{"action":"view"}`))
	if !res.Success || sess.workDirty {
		t.Fatalf("view: %+v dirty=%v", res, sess.workDirty)
	}
	res, _ = tool.Execute(context.Background(), json.RawMessage(`{"action":"log","text":"started"}`))
	if !res.Success || !sess.workDirty {
		t.Fatalf("log: %+v dirty=%v", res, sess.workDirty)
	}
	res, _ = tool.Execute(context.Background(), json.RawMessage(`{"action":"update","id":"t1","status":"done"}`))
	if res.Success {
		t.Fatal("update of a missing task succeeded")
	}
}

// --- step budget ---

func TestStepBudget_Precedence(t *testing.T) {
	s := newTestServer(t)
	sess := newSession("s", "", "", "", "", nil)
	if got := s.stepBudget(sess); got != config.DefaultAgentdMaxSteps {
		t.Errorf("default = %d, want %d", got, config.DefaultAgentdMaxSteps)
	}
	s.cfg.Agentd.MaxSteps = 40
	if got := s.stepBudget(sess); got != 40 {
		t.Errorf("config = %d, want 40", got)
	}
	sess.maxSteps = 60
	if got := s.stepBudget(sess); got != 60 {
		t.Errorf("session = %d, want 60", got)
	}
	s.cfg.Agentd.MaxStepsLimit = 50
	if got := s.stepBudget(sess); got != 50 {
		t.Errorf("capped = %d, want 50", got)
	}
}

func TestCreateSession_MaxSteps(t *testing.T) {
	s := newTestServer(t)
	sess := createViaHandler(t, s, httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(`{"max_steps":30}`)))
	if sess.maxSteps != 30 || s.stepBudget(sess) != 30 {
		t.Errorf("maxSteps = %d, budget = %d", sess.maxSteps, s.stepBudget(sess))
	}
	for _, body := range []string{`{"max_steps":-1}`, fmt.Sprintf(`{"max_steps":%d}`, config.DefaultAgentdMaxStepsLimit+1)} {
		rec := httptest.NewRecorder()
		s.handleCreateSession(rec, httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", body, rec.Code)
		}
	}
}

// A model that keeps calling tools stops at the budget with a step_budget
// event, and "continue" resumes it with a note saying it was paused.
func TestLoop_StopsAtBudgetAndContinues(t *testing.T) {
	s := newTestServer(t)
	s.cfg.Agentd.MaxSteps = 3
	finish := false
	llmc := &longRunLLM{reply: func(n int) llm.StreamChunk {
		if finish {
			return llm.StreamChunk{Content: "all done"}
		}
		if n == 0 {
			return toolCall(n, `{"action":"add","tasks":[{"title":"Build it","check":"tests pass"}]}`)
		}
		return toolCall(n, `{"action":"log","text":"still working"}`)
	}}
	s.llmClient = llmc
	sess := seedSession(s, "budget")

	send, events := collectEvents()
	final, _, _, _, err := handleMessage(s, sess, userTurn{Content: "build the thing"}, send)
	if err != nil || final != "" {
		t.Fatalf("first turn: final=%q err=%v", final, err)
	}
	if llmc.callCount() != 3 {
		t.Fatalf("LLM calls = %d, want 3 (the budget)", llmc.callCount())
	}
	var budgetEv *agentproto.StepBudgetEvent
	for _, e := range events() {
		if e.Type == agentproto.EventTypeStepBudget {
			budgetEv = e.StepBudget
		}
	}
	if budgetEv == nil || budgetEv.MaxSteps != 3 || budgetEv.OpenTasks != 1 {
		t.Fatalf("step_budget event = %+v, want max 3 with 1 open task", budgetEv)
	}
	if sess.pausedAfterSteps != 3 {
		t.Errorf("pausedAfterSteps = %d, want 3", sess.pausedAfterSteps)
	}
	// The task list tool was offered from the first call, before list_tools.
	if names := toolNames(llmc.tools[0]); !strings.Contains(names, taskListToolName) {
		t.Errorf("first call tools = %s, want task_list", names)
	}
	// The last call of the turn warns that it is the last one.
	if !strings.Contains(lastText(llmc.call(2)), "last call of this turn") {
		t.Errorf("last call has no last-step warning:\n%s", lastText(llmc.call(2)))
	}

	finish = true
	final, _, _, _, err = continueTurn(s, sess, send)
	if err != nil || final != "all done" {
		t.Fatalf("continue: final=%q err=%v", final, err)
	}
	resumed := lastText(llmc.call(3))
	for _, want := range []string{"stopped at its step budget (3 calls)", "t1 [todo] Build it", "still working"} {
		if !strings.Contains(resumed, want) {
			t.Errorf("continued call missing %q:\n%s", want, resumed)
		}
	}
	if sess.pausedAfterSteps != 0 {
		t.Errorf("pausedAfterSteps = %d after continuing, want 0", sess.pausedAfterSteps)
	}
	// The note is not stored in the history.
	for _, m := range sess.messages {
		if strings.Contains(m.Content, "<session-state>") {
			t.Fatalf("session-state note leaked into history: %q", m.Content)
		}
	}
	// Nothing left to continue once the model replied.
	if _, _, _, _, err := continueTurn(s, sess, send); err != errNothingToContinue {
		t.Errorf("continue after a reply: err = %v", err)
	}
}

func toolNames(tools []llm.Tool) string {
	var names []string
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return strings.Join(names, ",")
}

func TestLoop_TaskListCanBeDisabled(t *testing.T) {
	s := newTestServer(t)
	s.cfg.Agentd.DisableTaskList = true
	llmc := &longRunLLM{reply: func(int) llm.StreamChunk { return llm.StreamChunk{Content: "hi"} }}
	s.llmClient = llmc
	sess := seedSession(s, "off")
	if _, _, _, _, err := handleMessage(s, sess, userTurn{Content: "hello"}, func(agentproto.Event) {}); err != nil {
		t.Fatal(err)
	}
	if names := toolNames(llmc.tools[0]); strings.Contains(names, taskListToolName) {
		t.Errorf("tools = %s, task_list should be off", names)
	}
	if strings.Contains(lastText(llmc.call(0)), "<session-state>") {
		t.Error("session-state note sent with plenty of steps left and no task list")
	}
}

// --- what the model is sent ---

func TestCallMessages_SummaryAndNote(t *testing.T) {
	s := newTestServer(t)
	sess := newSession("s", "", "", "", "", nil)
	sess.tasks.Goal = "Ship it"
	history := []chat.Message{
		chat.NewSystemMessage("sys"),
		chat.NewSummaryMessage("we built the parser"),
		chat.NewSummaryMessage(compactedAutoMarker),
		chat.NewUserMessage("next?"),
	}
	before := history[3].Content

	out := s.callMessages(sess, history, 8, 10, true)
	if history[3].Content != before || history[1].Role != chat.RoleSummary {
		t.Fatal("callMessages modified the history it was given")
	}
	if len(out) != 4 {
		t.Fatalf("got %d messages, want 4 (marker dropped, note added): %+v", len(out), out)
	}
	if out[1].Role != chat.RoleUser || !strings.Contains(out[1].Content, "we built the parser") {
		t.Errorf("summary not sent as a user message: %+v", out[1])
	}
	// The note is a message of its own, so the user's message is sent as it
	// was stored and stays identical when it is no longer last (prompt caching).
	if out[2].Content != "next?" {
		t.Errorf("user message changed: %q", out[2].Content)
	}
	if out[3].Role != chat.RoleUser || !strings.HasPrefix(out[3].Content, "<session-state>") || !strings.Contains(out[3].Content, "Goal: Ship it") {
		t.Errorf("note is not the final message: %+v", out[3])
	}

	// Nothing to add: the same slice comes back.
	plain := []chat.Message{chat.NewUserMessage("hi")}
	if got := s.callMessages(newSession("p", "", "", "", "", nil), plain, 8, 10, true); &got[0] != &plain[0] {
		t.Error("callMessages copied a history it had nothing to add to")
	}
}

// Auto-compaction keeps the task list: the next call carries the summary, a
// hand-off note and the task list, however little of the history is left.
func TestCompaction_HandsOffTaskList(t *testing.T) {
	s := newTestServer(t)
	s.cfg.Compaction = config.CompactionConfig{Enabled: true, CompactThreshold: 10, MaxTokens: 1000, KeepRecent: 2}
	llmc := &longRunLLM{reply: func(int) llm.StreamChunk { return llm.StreamChunk{Content: "ok"} }}
	s.llmClient = llmc
	sess := seedSession(s, "compact")
	_, _ = sess.tasks.apply(taskListInput{Action: "log", Text: "parser works; tests next"}, time.Now())
	for i := 0; i < 6; i++ {
		sess.messages = append(sess.messages, chat.NewUserMessage(strings.Repeat("x", 200)), chat.NewAssistantMessage("ok"))
	}

	s.maybeAutoCompact(context.Background(), sess, 5000, nil)
	if !sess.compactedSinceCall {
		t.Fatal("compaction not recorded")
	}
	s.cfg.Compaction.CompactThreshold = 1 << 30 // no second compaction after the turn

	if _, _, _, _, err := handleMessage(s, sess, userTurn{Content: "carry on"}, func(agentproto.Event) {}); err != nil {
		t.Fatal(err)
	}
	sent := llmc.call(0)
	var all strings.Builder
	for _, m := range sent {
		all.WriteString(m.Content + "\n")
	}
	for _, want := range []string{"the earlier work was about the widget", "just compacted", "parser works; tests next"} {
		if !strings.Contains(all.String(), want) {
			t.Errorf("call after compaction missing %q:\n%s", want, all.String())
		}
	}
	if sess.compactedSinceCall {
		t.Error("hand-off note not consumed by the call")
	}
}

// continue works when the history ends with a tool result, whether it is
// stored as a user message or as a tool message, and not after the model's
// reply.
// A turn that outgrows the compaction threshold is compacted between steps,
// not only when it ends, and the next call gets the summary and hand-off.
func TestCompaction_BetweenSteps(t *testing.T) {
	s := newTestServer(t)
	s.cfg.Compaction = config.CompactionConfig{Enabled: true, CompactThreshold: 500, MaxTokens: 1000, KeepRecent: 2}
	llmc := &longRunLLM{reply: func(n int) llm.StreamChunk {
		if n < 2 {
			c := toolCall(n, `{"action":"log","text":"step done"}`)
			c.InputTokens = 400 * (n + 1) // 400, then 800: over the threshold
			return c
		}
		return llm.StreamChunk{Content: "finished", InputTokens: 100}
	}}
	s.llmClient = llmc
	sess := seedSession(s, "midturn")
	for i := 0; i < 4; i++ {
		sess.messages = append(sess.messages, chat.NewUserMessage(strings.Repeat("x", 200)), chat.NewAssistantMessage("ok"))
	}

	send, events := collectEvents()
	if _, _, _, _, err := handleMessage(s, sess, userTurn{Content: "keep going"}, send); err != nil {
		t.Fatal(err)
	}
	if n := llmc.callCount(); n != 3 {
		t.Fatalf("got %d LLM calls, want 3", n)
	}
	compactions := 0
	for _, e := range events() {
		if e.Type == agentproto.EventTypeCompaction {
			compactions++
			// Clients show the counts and the summary.
			if c := e.Compaction; c == nil || c.MessagesBefore == 0 || c.MessagesAfter == 0 || !strings.Contains(c.Summary, "the earlier work was about the widget") {
				t.Errorf("compaction event = %+v", c)
			}
		}
	}
	if compactions != 1 {
		t.Errorf("got %d compaction events, want 1 (after the second step)", compactions)
	}
	var second, third strings.Builder
	for _, m := range llmc.call(1) {
		second.WriteString(m.Content + "\n")
	}
	for _, m := range llmc.call(2) {
		third.WriteString(m.Content + "\n")
	}
	if strings.Contains(second.String(), "the earlier work was about the widget") {
		t.Error("compacted before the threshold was passed")
	}
	for _, want := range []string{"the earlier work was about the widget", "just compacted", "step done"} {
		if !strings.Contains(third.String(), want) {
			t.Errorf("call after mid-turn compaction missing %q:\n%s", want, third.String())
		}
	}
}

// Earlier results are already in the last call's input count, so a turn
// whose calls stay under the threshold is not compacted however many results
// it piles up.
func TestCompaction_BetweenStepsCountsOnlyNewResults(t *testing.T) {
	s := newTestServer(t)
	s.cfg.Compaction = config.CompactionConfig{Enabled: true, CompactThreshold: 500, MaxTokens: 1000, KeepRecent: 2}
	llmc := &longRunLLM{reply: func(n int) llm.StreamChunk {
		if n < 6 {
			// Log a long note, then view the list: each view result repeats
			// the notes, so the results add up to well over the threshold.
			c := toolCall(n, `{"action":"view"}`)
			if n == 0 {
				c = toolCall(n, fmt.Sprintf(`{"action":"log","text":"%s"}`, strings.Repeat("z", 400)))
			}
			c.InputTokens = 300
			return c
		}
		return llm.StreamChunk{Content: "finished", InputTokens: 300}
	}}
	s.llmClient = llmc
	sess := seedSession(s, "noover")
	send, events := collectEvents()
	if _, _, _, _, err := handleMessage(s, sess, userTurn{Content: "go"}, send); err != nil {
		t.Fatal(err)
	}
	for _, e := range events() {
		if e.Type == agentproto.EventTypeCompaction {
			t.Fatal("compacted although no call came near the threshold")
		}
	}
}

func TestTrailingToolResultTokens(t *testing.T) {
	// Results stored as user messages come one per step with nothing between
	// them, so only the last is new since the previous call.
	userResults := []chat.Message{
		chat.NewUserMessage("do it"),
		chat.NewUserMessage("[Tool result for a]: " + strings.Repeat("a", 3979)), // 4000 chars
		chat.NewUserMessage("[Tool error for b]: " + strings.Repeat("b", 80)),    // 100 chars
	}
	if got, want := trailingToolResultTokens(userResults), 100/4+1; got != want {
		t.Errorf("user-message results: got %d, want %d (the last result only)", got, want)
	}
	// Tool messages follow the assistant message that made the calls; all of
	// them are new.
	call := chat.NewAssistantMessage("")
	toolMsgs := []chat.Message{
		chat.NewMessage(chat.RoleTool, strings.Repeat("o", 4000)),
		call,
		chat.NewMessage(chat.RoleTool, strings.Repeat("r", 400)),
		chat.NewMessage(chat.RoleTool, strings.Repeat("s", 400)),
	}
	if got, want := trailingToolResultTokens(toolMsgs), (400/4+1)*2; got != want {
		t.Errorf("tool messages: got %d, want %d (those after the assistant message)", got, want)
	}
	if got := trailingToolResultTokens([]chat.Message{chat.NewUserMessage("hi")}); got != 0 {
		t.Errorf("plain user message counted: %d", got)
	}
}

func TestContinueTurn_WhatCanBeContinued(t *testing.T) {
	s := newTestServer(t)
	s.llmClient = &longRunLLM{reply: func(int) llm.StreamChunk { return llm.StreamChunk{Content: "ok"} }}
	send, _ := collectEvents()
	for _, tc := range []struct {
		name string
		last chat.Message
		want bool
	}{
		{"user", chat.NewUserMessage("[Tool result for x]: 1"), true},
		{"tool", chat.NewToolResultMessage("x", "call_1", "1", true), true},
		{"assistant", chat.NewAssistantMessage("done"), false},
	} {
		sess := seedSession(s, "cont-"+tc.name)
		sess.messages = append(sess.messages, chat.NewUserMessage("go"), tc.last, chat.NewSummaryMessage(compactedAutoMarker))
		_, _, _, _, err := continueTurn(s, sess, send)
		if got := err != errNothingToContinue; got != tc.want {
			t.Errorf("%s: can continue = %v (err %v), want %v", tc.name, got, err, tc.want)
		}
	}
}
