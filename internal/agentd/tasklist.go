package agentd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/stanier/stoa/internal/skills"
)

// The task list is the structured state a session keeps for long-running
// work, following Anthropic's "Effective harnesses for long-running agents":
// a list of tasks that each start open and are only marked done with evidence,
// plus a progress log. The model maintains it through the task_list tool;
// agentd stores it with the session (Postgres row or session file) and shows
// it back to the model on every call (see callMessages in longrun.go), so it survives
// compaction and agentd restarts even when the conversation history does not.

const (
	taskListToolName = "task_list"

	taskStatusTodo       = "todo"
	taskStatusInProgress = "in_progress"
	taskStatusDone       = "done"
	taskStatusBlocked    = "blocked"
	taskStatusDropped    = "dropped"

	maxTasks         = 100
	maxTaskTitle     = 200
	maxTaskCheck     = 500
	maxTaskEvidence  = 1000
	maxTaskNote      = 1000
	maxGoalLen       = 1000
	maxProgressNote  = 2000
	maxProgressNotes = 50 // older notes are dropped and counted
	reminderNotes    = 5  // notes shown in the per-call reminder
)

// taskState is the persisted task list of one session. The JSON form is
// stored as-is in agentd_session_work.state and in session files.
type taskState struct {
	Goal         string         `json:"goal,omitempty"`
	Tasks        []taskItem     `json:"tasks,omitempty"`
	Notes        []progressNote `json:"notes,omitempty"`
	NotesDropped int            `json:"notes_dropped,omitempty"`
	NextID       int            `json:"next_id,omitempty"`
}

// taskItem is one entry of the task list. Title and Check are fixed when the
// task is added; the model can change the status and attach evidence or a
// note, but cannot rewrite what the task is or how it is checked. That keeps
// it from quietly narrowing a task until it passes.
type taskItem struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Check     string    `json:"check,omitempty"`
	Status    string    `json:"status"`
	Evidence  string    `json:"evidence,omitempty"`
	Note      string    `json:"note,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// progressNote is one entry of the progress log.
type progressNote struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

func (st *taskState) empty() bool {
	return st.Goal == "" && len(st.Tasks) == 0 && len(st.Notes) == 0
}

// openCount returns how many tasks are neither done nor dropped.
func (st *taskState) openCount() int {
	n := 0
	for _, t := range st.Tasks {
		if t.Status != taskStatusDone && t.Status != taskStatusDropped {
			n++
		}
	}
	return n
}

func (st *taskState) find(id string) *taskItem {
	for i := range st.Tasks {
		if st.Tasks[i].ID == id {
			return &st.Tasks[i]
		}
	}
	return nil
}

func (st *taskState) clone() taskState {
	c := *st
	c.Tasks = append([]taskItem(nil), st.Tasks...)
	c.Notes = append([]progressNote(nil), st.Notes...)
	return c
}

func (st *taskState) addNote(text string, now time.Time) {
	st.Notes = append(st.Notes, progressNote{At: now.UTC(), Text: text})
	if over := len(st.Notes) - maxProgressNotes; over > 0 {
		st.Notes = append([]progressNote(nil), st.Notes[over:]...)
		st.NotesDropped += over
	}
}

func validStatus(s string) bool {
	switch s {
	case taskStatusTodo, taskStatusInProgress, taskStatusDone, taskStatusBlocked, taskStatusDropped:
		return true
	}
	return false
}

// taskListInput is the task_list tool's parameter object.
type taskListInput struct {
	Action string `json:"action"`
	Goal   string `json:"goal"`
	Tasks  []struct {
		Title string `json:"title"`
		Check string `json:"check"`
	} `json:"tasks"`
	ID       string `json:"id"`
	Status   string `json:"status"`
	Evidence string `json:"evidence"`
	Note     string `json:"note"`
	Text     string `json:"text"`
}

// apply runs one task_list action against st and returns the text for the
// model. A returned error is a usage error to show the model, not a failure
// of agentd. now is passed in so tests are deterministic.
func (st *taskState) apply(in taskListInput, now time.Time) (string, error) {
	switch in.Action {
	case "view", "":
		return st.render(renderFull), nil

	case "set_goal":
		goal := strings.TrimSpace(in.Goal)
		if goal == "" {
			return "", fmt.Errorf("set_goal needs a non-empty goal")
		}
		if len(goal) > maxGoalLen {
			return "", fmt.Errorf("goal is longer than %d characters", maxGoalLen)
		}
		if st.Goal != "" && st.Goal != goal {
			st.addNote("Goal changed from: "+st.Goal, now)
		}
		st.Goal = goal
		return "Goal set.", nil

	case "add":
		if len(in.Tasks) == 0 {
			return "", fmt.Errorf("add needs a tasks array with at least one {title, check}")
		}
		if len(st.Tasks)+len(in.Tasks) > maxTasks {
			return "", fmt.Errorf("a session holds at most %d tasks (has %d); finish or group tasks instead", maxTasks, len(st.Tasks))
		}
		var ids []string
		for i, t := range in.Tasks {
			title := strings.TrimSpace(t.Title)
			if title == "" {
				return "", fmt.Errorf("task %d has no title", i+1)
			}
			if len(title) > maxTaskTitle || len(t.Check) > maxTaskCheck {
				return "", fmt.Errorf("task %d: title is limited to %d characters and check to %d", i+1, maxTaskTitle, maxTaskCheck)
			}
		}
		for _, t := range in.Tasks {
			st.NextID++
			id := fmt.Sprintf("t%d", st.NextID)
			st.Tasks = append(st.Tasks, taskItem{
				ID: id, Title: strings.TrimSpace(t.Title), Check: strings.TrimSpace(t.Check),
				Status: taskStatusTodo, UpdatedAt: now.UTC(),
			})
			ids = append(ids, id)
		}
		return "Added " + strings.Join(ids, ", ") + ".", nil

	case "update":
		t := st.find(in.ID)
		if t == nil {
			return "", fmt.Errorf("no task with id %q; use action view to see ids", in.ID)
		}
		if in.Status == "" && in.Note == "" && in.Evidence == "" {
			return "", fmt.Errorf("update needs a status, note or evidence")
		}
		if in.Status != "" && !validStatus(in.Status) {
			return "", fmt.Errorf("status must be one of todo, in_progress, done, blocked, dropped")
		}
		if len(in.Evidence) > maxTaskEvidence || len(in.Note) > maxTaskNote {
			return "", fmt.Errorf("evidence is limited to %d characters and note to %d", maxTaskEvidence, maxTaskNote)
		}
		evidence := strings.TrimSpace(in.Evidence)
		note := strings.TrimSpace(in.Note)
		if in.Status == taskStatusDone && evidence == "" {
			return "", fmt.Errorf("marking %s done needs evidence: say how you checked it (%s)", t.ID, checkOrDefault(t.Check))
		}
		if in.Status == taskStatusDropped && note == "" {
			return "", fmt.Errorf("dropping %s needs a note saying why", t.ID)
		}
		if in.Status != "" {
			t.Status = in.Status
		}
		if evidence != "" {
			t.Evidence = evidence
		}
		if note != "" {
			t.Note = note
		}
		t.UpdatedAt = now.UTC()
		return fmt.Sprintf("Updated %s (%s).", t.ID, t.Status), nil

	case "log":
		text := strings.TrimSpace(in.Text)
		if text == "" {
			return "", fmt.Errorf("log needs text")
		}
		if len(text) > maxProgressNote {
			return "", fmt.Errorf("a progress note is limited to %d characters", maxProgressNote)
		}
		st.addNote(text, now)
		return "Logged.", nil
	}
	return "", fmt.Errorf("unknown action %q; use view, set_goal, add, update or log", in.Action)
}

func checkOrDefault(check string) string {
	if check == "" {
		return "no check was set when the task was added"
	}
	return "check: " + check
}

type renderMode int

const (
	// renderFull lists every task with its evidence and every kept note.
	renderFull renderMode = iota
	// renderBrief is the per-call reminder: open tasks in full, closed tasks
	// by id only, and the last few notes.
	renderBrief
)

func (st *taskState) render(mode renderMode) string {
	if st.empty() {
		return "The task list is empty."
	}
	var b strings.Builder
	if st.Goal != "" {
		fmt.Fprintf(&b, "Goal: %s\n", st.Goal)
	}
	var done, dropped []string
	open := 0
	for _, t := range st.Tasks {
		closed := t.Status == taskStatusDone || t.Status == taskStatusDropped
		if mode == renderBrief && closed {
			if t.Status == taskStatusDone {
				done = append(done, t.ID)
			} else {
				dropped = append(dropped, t.ID)
			}
			continue
		}
		if !closed {
			open++
		}
		fmt.Fprintf(&b, "- %s [%s] %s", t.ID, t.Status, t.Title)
		if t.Check != "" {
			fmt.Fprintf(&b, " (check: %s)", t.Check)
		}
		if t.Evidence != "" && (mode == renderFull || !closed) {
			fmt.Fprintf(&b, " evidence: %s", t.Evidence)
		}
		if t.Note != "" {
			fmt.Fprintf(&b, " note: %s", t.Note)
		}
		b.WriteByte('\n')
	}
	if mode == renderBrief {
		if len(done) > 0 {
			fmt.Fprintf(&b, "Done: %s\n", strings.Join(done, ", "))
		}
		if len(dropped) > 0 {
			fmt.Fprintf(&b, "Dropped: %s\n", strings.Join(dropped, ", "))
		}
		if len(st.Tasks) > 0 && open == 0 {
			b.WriteString("No open tasks.\n")
		}
	}
	notes := st.Notes
	if mode == renderBrief && len(notes) > reminderNotes {
		notes = notes[len(notes)-reminderNotes:]
	}
	if len(notes) > 0 {
		hidden := st.NotesDropped + len(st.Notes) - len(notes)
		if hidden > 0 {
			fmt.Fprintf(&b, "Progress notes (latest %d of %d):\n", len(notes), hidden+len(notes))
		} else {
			b.WriteString("Progress notes:\n")
		}
		for _, n := range notes {
			fmt.Fprintf(&b, "- %s %s\n", n.At.UTC().Format("2006-01-02 15:04Z"), n.Text)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// taskListTool is the per-session task_list tool. It edits sess.tasks under
// sess.mu and marks the session's work state for persistence.
type taskListTool struct {
	sess *Session
	now  func() time.Time
}

func newTaskListTool(sess *Session) *taskListTool {
	return &taskListTool{sess: sess, now: time.Now}
}

func (t *taskListTool) Name() string { return taskListToolName }

func (t *taskListTool) Description() string {
	return "Your task list and progress log for this session. It is kept with the session and shown back to you " +
		"on every call, so it survives context compaction and restarts when the conversation does not. " +
		"For work that takes more than a few steps: set_goal, then add the tasks it needs (each with a check: how you " +
		"will verify it), work on one task at a time (update status in_progress), and mark a task done only after " +
		"you have verified it, giving evidence. Use log to record what you did and what is next before you stop, so " +
		"a later turn can pick up. Titles and checks cannot be edited once added; drop a task with a note instead. " +
		"Actions: view, set_goal {goal}, add {tasks:[{title, check}]}, update {id, status?, evidence?, note?}, log {text}."
}

func (t *taskListTool) Schema() skills.ToolSchema {
	return skills.ToolSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"action": map[string]interface{}{
				"type": "string",
				"enum": []string{"view", "set_goal", "add", "update", "log"},
			},
			"goal": map[string]interface{}{"type": "string", "description": "set_goal: what the whole piece of work is for"},
			"tasks": map[string]interface{}{
				"type":        "array",
				"description": "add: tasks to append, each starting as todo",
				"items": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"title": map[string]interface{}{"type": "string"},
						"check": map[string]interface{}{"type": "string", "description": "how to verify the task is really done"},
					},
					"required": []string{"title"},
				},
			},
			"id":       map[string]interface{}{"type": "string", "description": "update: task id, e.g. t3"},
			"status":   map[string]interface{}{"type": "string", "enum": []string{"todo", "in_progress", "done", "blocked", "dropped"}},
			"evidence": map[string]interface{}{"type": "string", "description": "update: required for done; how you verified it"},
			"note":     map[string]interface{}{"type": "string", "description": "update: required for dropped; any blocker or detail"},
			"text":     map[string]interface{}{"type": "string", "description": "log: a progress note"},
		},
		Required: []string{"action"},
	}
}

func (t *taskListTool) Execute(_ context.Context, params json.RawMessage) (skills.ToolResult, error) {
	var in taskListInput
	if len(params) > 0 {
		if err := json.Unmarshal(params, &in); err != nil {
			return skills.ToolResult{Success: false, Error: "invalid parameters: " + err.Error()}, nil
		}
	}
	t.sess.mu.Lock()
	defer t.sess.mu.Unlock()
	out, err := t.sess.tasks.apply(in, t.now())
	if err != nil {
		return skills.ToolResult{Success: false, Error: err.Error()}, nil
	}
	if in.Action != "view" && in.Action != "" {
		t.sess.workDirty = true
	}
	return skills.ToolResult{Success: true, Content: out}, nil
}
