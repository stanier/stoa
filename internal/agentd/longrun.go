package agentd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/stanier/stoa/internal/agentdb"
	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/config"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/logging"
)

// Long-running turns: the step budget, the per-call view of the history the
// model is sent, and the compaction hand-off. The task list itself is in
// tasklist.go.

// Display-only markers appended after compaction. They are summary messages
// for the user's benefit and are not shown to the model.
const (
	compactedAutoMarker   = chat.CompactedAutoNotice
	compactedManualMarker = chat.CompactedManualNotice
)

// compactionDetails describes a compaction for clients: the message counts
// and the summary text (not the display markers).
func compactionDetails(before, after []chat.Message) *agentproto.CompactionEvent {
	ev := &agentproto.CompactionEvent{MessagesBefore: len(before), MessagesAfter: len(after)}
	for _, m := range after {
		if m.Role == chat.RoleSummary && !chat.IsCompactionNotice(m) {
			ev.Summary = m.Content
			break
		}
	}
	return ev
}

// stepBudget returns how many LLM calls one turn of sess may make: the
// session's own max_steps, else its persona's, else agentd.max_steps, else
// config.DefaultAgentdMaxSteps, capped at agentd.max_steps_limit.
func (s *Server) stepBudget(sess *Session) int {
	sess.mu.Lock()
	n := sess.maxSteps
	persona := sess.persona
	sess.mu.Unlock()

	if n <= 0 && s.personaReg != nil && persona != "" {
		if p, ok := s.personaReg.GetPersona(persona); ok {
			if ms, ok := p.(interface{ MaxSteps() int }); ok {
				n = ms.MaxSteps()
			}
		}
	}
	if n <= 0 && s.cfg != nil {
		n = s.cfg.Agentd.MaxSteps
	}
	if n <= 0 {
		n = config.DefaultAgentdMaxSteps
	}
	if limit := s.maxStepsLimit(); n > limit {
		n = limit
	}
	return n
}

func (s *Server) maxStepsLimit() int {
	if s.cfg != nil && s.cfg.Agentd.MaxStepsLimit > 0 {
		return s.cfg.Agentd.MaxStepsLimit
	}
	return config.DefaultAgentdMaxStepsLimit
}

// turnTimeout bounds one turn in wall time.
func (s *Server) turnTimeout() time.Duration {
	if s.cfg != nil && s.cfg.Agentd.TurnTimeout > 0 {
		return s.cfg.Agentd.TurnTimeout
	}
	return config.DefaultAgentdTurnTimeout
}

func (s *Server) taskListEnabled() bool {
	return s.cfg == nil || !s.cfg.Agentd.DisableTaskList
}

// callTools returns the tools to offer on this call: tools (the session's
// current set, from the loop's snapshot) plus task_list, which is registered
// on first use. Called with sess.mu held.
func (s *Server) callTools(sess *Session, tools []llm.Tool) []llm.Tool {
	if !s.taskListEnabled() {
		return tools
	}
	tool, ok := sess.perSessionTools[taskListToolName]
	if !ok {
		tool = newTaskListTool(sess)
		sess.perSessionTools[taskListToolName] = tool
	}
	for _, t := range tools {
		if t.Name == taskListToolName {
			return tools
		}
	}
	out := make([]llm.Tool, 0, len(tools)+1)
	out = append(out, tools...)
	return append(out, llm.Tool{Name: tool.Name(), Description: tool.Description(), InputSchema: tool.Schema()})
}

// callMessages returns the messages to send on one LLM call. msgs is the
// loop's snapshot of the history and is not modified. The result differs
// from msgs in two ways:
//
//   - Compaction summaries (role "summary") become user messages. The LLM
//     clients drop the summary role, so without this the model never saw what
//     compaction kept. The display-only markers are left out.
//   - A session-state note is added as a final user message: the task
//     list, how many steps are left, and a hand-off after compaction or a
//     paused turn. It is rebuilt from session state on every call rather than
//     stored in the history, so compaction cannot lose it.
//
// first is true on the first call of a turn; that call consumes the
// paused-turn and compaction flags.
func (s *Server) callMessages(sess *Session, msgs []chat.Message, stepsLeft, budget int, first bool) []chat.Message {
	msgs = s.clearOldToolResults(sess, msgs)

	sess.mu.Lock()
	tasks := sess.tasks.clone()
	paused := sess.pausedAfterSteps
	compacted := sess.compactedSinceCall
	sess.compactedSinceCall = false
	if first && paused > 0 {
		sess.pausedAfterSteps = 0
		sess.workDirty = true
	}
	sess.mu.Unlock()

	note := sessionStateNote(tasks, s.taskListEnabled(), stepsLeft, budget, paused, compacted)

	hasSummary := false
	for _, m := range msgs {
		if m.Role == chat.RoleSummary {
			hasSummary = true
			break
		}
	}
	if note == "" && !hasSummary {
		return msgs
	}

	out := make([]chat.Message, 0, len(msgs)+1)
	for _, m := range msgs {
		if m.Role == chat.RoleSummary {
			var keep bool
			if m, keep = chat.ForModel(m); !keep {
				continue
			}
		}
		out = append(out, m)
	}
	if note == "" {
		return out
	}
	// The note goes in a message of its own rather than onto the last one:
	// the last message stays byte-identical on the next call, when it is no
	// longer last, so a cached prompt prefix still covers it.
	return append(out, chat.NewUserMessage(note))
}

// sessionStateNote renders the note callMessages appends, or "" when there is
// nothing worth saying: no task list, no hand-off and plenty of steps left.
func sessionStateNote(tasks taskState, taskList bool, stepsLeft, budget, paused int, compacted bool) string {
	var lines []string
	if compacted {
		lines = append(lines, "The earlier conversation was just compacted into the summary above. "+
			"The task list below is your record of progress: trust it over the summary, and re-check any "+
			"task in progress before building on it.")
	}
	if paused > 0 {
		lines = append(lines, fmt.Sprintf("Your previous turn stopped at its step budget (%d calls) before it finished. "+
			"Pick up from the last tool result and the task list.", paused))
	}
	showTasks := taskList && !tasks.empty()
	switch {
	case stepsLeft <= 1:
		keep := ""
		if taskList {
			keep = " (task_list log keeps it)"
		}
		lines = append(lines, "This is the last call of this turn's step budget. If the work is not finished, "+
			"say where you stopped and what is next"+keep+".")
	case stepsLeft <= 3 || showTasks:
		lines = append(lines, fmt.Sprintf("Calls left in this turn: %d of %d.", stepsLeft, budget))
	}
	if showTasks {
		lines = append(lines, "Task list (yours, kept with task_list):\n"+tasks.render(renderBrief))
	}
	if len(lines) == 0 {
		return ""
	}
	return "<session-state>\nagentd adds this note to every call; it is not from the user.\n" +
		strings.Join(lines, "\n") + "\n</session-state>"
}

// pauseAtBudget records that a turn used its whole step budget while the
// model still wanted tools, and tells the client.
func (s *Server) pauseAtBudget(sess *Session, budget int, sendEvent func(agentproto.Event)) {
	sess.mu.Lock()
	sess.pausedAfterSteps = budget
	sess.workDirty = true
	open := sess.tasks.openCount()
	sess.mu.Unlock()
	logging.Infof("agentd: session %s stopped at its step budget (%d)", sess.id, budget)
	if sendEvent != nil {
		sendEvent(agentproto.Event{
			Type:       agentproto.EventTypeStepBudget,
			StepBudget: &agentproto.StepBudgetEvent{StepsUsed: budget, MaxSteps: budget, OpenTasks: open},
		})
	}
}

// markCompacted records that compaction replaced sess.messages, so the next
// call gets a hand-off note. Called with sess.mu held.
func markCompacted(sess *Session) {
	sess.compactedSinceCall = true
	sess.toolResultsCleared = 0
}

// resetWork clears the task list and paused flag when a conversation is
// cleared. The session's own step budget stays. Called with sess.mu held.
func resetWork(sess *Session) {
	sess.tasks = taskState{}
	sess.pausedAfterSteps = 0
	sess.compactedSinceCall = false
	sess.toolResultsCleared = 0
	sess.workDirty = true
}

// errNothingToContinue is returned by continueTurn when the model already
// answered the last message.
var errNothingToContinue = fmt.Errorf("nothing to continue: the last turn finished with a reply")

// continueTurn runs another turn without a new user message, for a client's
// "continue" after a step_budget event. It also lets a client retry a turn
// that ended in a timeout or error before the model replied. It refuses when
// the history ends with the model's reply.
func continueTurn(s *Server, sess *Session, sendEvent func(agentproto.Event)) (string, string, int, int, error) {
	sess.mu.Lock()
	canContinue := false
	for i := len(sess.messages) - 1; i >= 0; i-- {
		r := sess.messages[i].Role
		if r == chat.RoleSystem || r == chat.RoleSummary || r == chat.RoleNote {
			continue
		}
		// A tool result may be stored as a user message or, with native
		// tool-call history, as a tool message; either can be continued.
		canContinue = r == chat.RoleUser || r == chat.RoleTool
		break
	}
	sess.mu.Unlock()
	if !canContinue {
		return "", "", 0, 0, errNothingToContinue
	}
	logging.Infof("agentd: continuing turn (session %s)", sess.id)
	ctx, cancel := context.WithTimeout(context.Background(), s.turnTimeout())
	defer cancel()
	return runAgenticLoop(ctx, s, sess, sendEvent)
}

// storedWork is the long-running state stored with a session: in the
// agentd_session_work row, or under "work" in a session file.
type storedWork struct {
	MaxSteps         int       `json:"max_steps,omitempty"`
	PausedAfterSteps int       `json:"paused_after_steps,omitempty"`
	Tasks            taskState `json:"tasks"`
}

func (w *storedWork) isZero() bool {
	return w == nil || (w.MaxSteps == 0 && w.PausedAfterSteps == 0 && w.Tasks.empty())
}

// workSnapshot returns sess's long-running state. Called with sess.mu held.
func workSnapshot(sess *Session) storedWork {
	return storedWork{MaxSteps: sess.maxSteps, PausedAfterSteps: sess.pausedAfterSteps, Tasks: sess.tasks.clone()}
}

// applyWork restores long-running state into sess. Called with sess.mu held
// or before sess is shared.
func applyWork(sess *Session, w *storedWork) {
	if w == nil {
		return
	}
	sess.maxSteps = w.MaxSteps
	sess.pausedAfterSteps = w.PausedAfterSteps
	sess.tasks = w.Tasks.clone()
}

// persistWork writes sess's long-running state to Postgres when it changed.
// The file store saves it with the rest of the session in saveSession.
func (s *Server) persistWork(ctx context.Context, sess *Session) {
	if s.agentDB == nil {
		return
	}
	sess.mu.Lock()
	if !sess.workDirty {
		sess.mu.Unlock()
		return
	}
	w := workSnapshot(sess)
	sess.workDirty = false
	sess.mu.Unlock()

	state, err := json.Marshal(w.Tasks)
	if err == nil {
		err = s.agentDB.SaveSessionWork(ctx, sess.id, agentdb.SessionWork{
			MaxSteps: w.MaxSteps, PausedAfterSteps: w.PausedAfterSteps, State: state,
		})
	}
	if err != nil {
		logging.Warnf("agentd: db: save work state for %s: %v", sess.id, err)
		sess.mu.Lock()
		sess.workDirty = true
		sess.mu.Unlock()
	}
}

// workFromDB converts a stored agentd_session_work row. A row whose state
// does not parse keeps its step settings and loses only the task list.
func workFromDB(id string, row *agentdb.SessionWork) *storedWork {
	if row == nil {
		return nil
	}
	w := &storedWork{MaxSteps: row.MaxSteps, PausedAfterSteps: row.PausedAfterSteps}
	if len(row.State) > 0 {
		if err := json.Unmarshal(row.State, &w.Tasks); err != nil {
			logging.Warnf("agentd: db: task list for session %s does not parse: %v", id, err)
		}
	}
	return w
}

// betweenSteps runs after a step's tool results are in the history and
// before the next LLM call of the same turn. Both of its jobs otherwise wait
// for the turn to end, which a turn with a large step budget may take a long
// time to reach, or never reach.
//
//   - Auto-compaction, so the turn doesn't outgrow the context window. The
//     size of the next call is the last call's input and output plus the tool
//     results added since. With no token count from the provider,
//     maybeAutoCompact estimates from the history instead.
//   - Saving the session, so a restart mid-turn loses at most one step; the
//     restored session ends on a tool result and can be continued.
func (s *Server) betweenSteps(ctx context.Context, sess *Session, lastInput, lastOutput int, sendEvent func(agentproto.Event)) {
	if s.cfg.Compaction.Enabled {
		tokens := 0
		if lastInput > 0 {
			sess.mu.Lock()
			tokens = lastInput + lastOutput + trailingToolResultTokens(sess.messages)
			sess.mu.Unlock()
		}
		s.maybeAutoCompact(ctx, sess, tokens, sendEvent)
	}
	s.persistSession(sess)
}

// trailingToolResultTokens estimates the tool results added to the history
// since the last LLM call. A result stored as a user message
// ("[Tool result for X]: ...") follows its call's result with no assistant
// message in between, so only the last one is new. Tool messages (native
// tool-call history) follow the assistant message that made the calls, so
// every one after it is new.
func trailingToolResultTokens(msgs []chat.Message) int {
	if len(msgs) == 0 {
		return 0
	}
	last := msgs[len(msgs)-1]
	if last.Role == chat.RoleUser {
		if strings.HasPrefix(last.Content, "[Tool result for ") || strings.HasPrefix(last.Content, "[Tool error for ") {
			return len(last.Content)/4 + 1
		}
		return 0
	}
	n := 0
	for i := len(msgs) - 1; i >= 0 && msgs[i].Role == chat.RoleTool; i-- {
		n += len(msgs[i].Content)/4 + 1
	}
	return n
}
