package eval

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
)

// fakeClient plays back one scripted list of events per message sent.
type fakeClient struct {
	script  [][]agentproto.Event
	created []agentproto.SessionConfig
	conn    *fakeConn
}

func (c *fakeClient) CreateSession(_ context.Context, cfg agentproto.SessionConfig) (string, error) {
	c.created = append(c.created, cfg)
	return "sess-1", nil
}
func (c *fakeClient) Connect(context.Context, string) (agentproto.ClientConn, error) {
	c.conn = &fakeConn{script: c.script, events: make(chan agentproto.Event, 64)}
	return c.conn, nil
}
func (c *fakeClient) ListSessions(context.Context) ([]agentproto.SessionInfo, error) { return nil, nil }
func (c *fakeClient) ClearSession(context.Context, string) error                     { return nil }
func (c *fakeClient) CompactSession(context.Context, string) (agentproto.CompactResponse, error) {
	return agentproto.CompactResponse{}, nil
}
func (c *fakeClient) GetTokens(context.Context, string) (agentproto.TokensResponse, error) {
	return agentproto.TokensResponse{}, nil
}
func (c *fakeClient) GetMessages(context.Context, string) ([]chat.Message, error) { return nil, nil }
func (c *fakeClient) RestoreMessages(context.Context, string, []chat.Message) error {
	return nil
}
func (c *fakeClient) BranchSession(context.Context, string, agentproto.BranchSessionConfig) (agentproto.BranchSessionResponse, error) {
	return agentproto.BranchSessionResponse{}, nil
}
func (c *fakeClient) ListSubAgents(context.Context, string) ([]agentproto.SubAgentInfo, error) {
	return nil, nil
}
func (c *fakeClient) SpawnSubAgent(context.Context, string, agentproto.SpawnSubAgentConfig) (string, error) {
	return "", nil
}
func (c *fakeClient) KillSubAgent(context.Context, string, string) error { return nil }
func (c *fakeClient) Close() error                                       { return nil }

type fakeConn struct {
	mu     sync.Mutex
	script [][]agentproto.Event
	turn   int
	sent   []agentproto.ClientMessage
	events chan agentproto.Event
}

func (c *fakeConn) Send(msg agentproto.ClientMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, msg)
	if msg.Type == agentproto.MessageTypeSendMessage && c.turn < len(c.script) {
		for _, e := range c.script[c.turn] {
			c.events <- e
		}
		c.turn++
	}
	return nil
}
func (c *fakeConn) Events() <-chan agentproto.Event { return c.events }
func (c *fakeConn) Close() error                    { return nil }

func (c *fakeConn) sentOfType(t agentproto.MessageType) []agentproto.ClientMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []agentproto.ClientMessage
	for _, m := range c.sent {
		if m.Type == t {
			out = append(out, m)
		}
	}
	return out
}

func chunk(s string) agentproto.Event {
	return agentproto.Event{Type: agentproto.EventTypeChunk, Chunk: &agentproto.ChunkEvent{Content: s}}
}
func done(s string, in, out int) agentproto.Event {
	return agentproto.Event{Type: agentproto.EventTypeDone, Done: &agentproto.DoneEvent{FullContent: s, InputTokens: in, OutputTokens: out}}
}
func invoked(name, id string) agentproto.Event {
	return agentproto.Event{Type: agentproto.EventTypeToolInvoked, ToolInvoked: &agentproto.ToolInvokedEvent{ToolName: name, ToolUseID: id}}
}
func result(name, id, text string, isErr bool) agentproto.Event {
	return agentproto.Event{Type: agentproto.EventTypeToolResult, ToolResult: &agentproto.ToolResultEvent{ToolName: name, ToolUseID: id, Result: text, IsError: isErr}}
}
func spawned(id string) agentproto.Event {
	return agentproto.Event{Type: agentproto.EventTypeAgentSpawned, AgentSpawned: &agentproto.AgentSpawnedEvent{AgentID: id}}
}
func completed(id string) agentproto.Event {
	return agentproto.Event{Type: agentproto.EventTypeAgentCompleted, AgentCompleted: &agentproto.AgentCompletedEvent{AgentID: id}}
}
func errEvent(msg string) agentproto.Event {
	return agentproto.Event{Type: agentproto.EventTypeError, Error: &agentproto.ErrorEvent{Message: msg}}
}

func TestRunTrial_RecordsToolsAndGradesEachTurn(t *testing.T) {
	client := &fakeClient{script: [][]agentproto.Event{
		{
			chunk("Let me check."),
			invoked("current_time", "t1"),
			invoked("current_time", "t2"),
			result("current_time", "t1", "09:00 JST", false),
			result("current_time", "t2", "19:00 PET", false),
			chunk("Tokyo: 09:00. Lima: 19:00."),
			done("", 100, 20),
		},
		{done("Nothing else.", 50, 5)},
	}}
	task := Task{ID: "times", Persona: "coder", AllowedTools: []string{"current_time"}, Turns: []Turn{
		{Prompt: "Tokyo and Lima?", Expect: Expect{ToolsCalled: []string{"current_*"}, FinalContains: []string{"tokyo", "LIMA"}, MaxToolCalls: 2, NoToolErrors: true}},
		{Prompt: "Anything else?", Expect: Expect{ToolsNotCalled: []string{"*"}}},
	}}

	trial := (&Runner{Client: client, Persona: "default"}).RunTrial(context.Background(), task, 1)

	if !trial.Pass {
		t.Fatalf("trial failed: %+v", trial)
	}
	if got := client.created[0]; got.Persona != "coder" || got.Source != "eval" || len(got.AllowedTools) != 1 {
		t.Errorf("session config = %+v", got)
	}
	first := trial.Turns[0]
	if first.Final != "Tokyo: 09:00. Lima: 19:00." {
		t.Errorf("final = %q; want the text after the last tool call when done carries none", first.Final)
	}
	if len(first.Tools) != 2 || first.Tools[1].Result != "19:00 PET" {
		t.Errorf("tools = %+v", first.Tools)
	}
	if trial.InputTokens() != 150 || trial.OutputTokens() != 25 {
		t.Errorf("tokens = %d in, %d out", trial.InputTokens(), trial.OutputTokens())
	}
}

func TestRunTrial_DeniesPermissionsUnlessApproved(t *testing.T) {
	for _, approve := range []bool{false, true} {
		client := &fakeClient{script: [][]agentproto.Event{{
			{Type: agentproto.EventTypePermRequest, PermRequest: &agentproto.PermRequestEvent{RequestID: "p1", ToolName: "shell_exec"}},
			done("ok", 1, 1),
		}}}
		trial := (&Runner{Client: client, ApprovePermissions: approve}).RunTrial(context.Background(),
			Task{ID: "perm", Turns: []Turn{{Prompt: "run it"}}}, 1)
		resp := client.conn.sentOfType(agentproto.MessageTypePermResponse)
		if len(resp) != 1 || resp[0].PermResponse.RequestID != "p1" || resp[0].PermResponse.Approved != approve {
			t.Errorf("approve=%v: perm responses = %+v", approve, resp)
		}
		if got := trial.Turns[0].Permissions; len(got) != 1 || got[0] != "shell_exec" {
			t.Errorf("permissions = %v", got)
		}
	}
}

func TestRunTrial_WaitForAgentsWaitsForTheResultReply(t *testing.T) {
	script := [][]agentproto.Event{{
		invoked("spawn_agent", "s1"),
		spawned("a1"),
		result("spawn_agent", "s1", `{"agent_id":"a1"}`, false),
		done("Started it.", 10, 2),
		completed("a1"),
		done("It said PINEAPPLE.", 20, 3),
	}}
	expect := Expect{FinalContains: []string{"PINEAPPLE"}}

	waited := (&Runner{Client: &fakeClient{script: script}}).RunTrial(context.Background(),
		Task{ID: "w", Turns: []Turn{{Prompt: "go", WaitForAgents: true, Expect: expect}}}, 1)
	if !waited.Pass || waited.Turns[0].Final != "It said PINEAPPLE." || waited.Turns[0].OutputTokens != 5 {
		t.Errorf("waiting turn = %+v", waited.Turns[0])
	}

	notWaited := (&Runner{Client: &fakeClient{script: script}}).RunTrial(context.Background(),
		Task{ID: "w", Turns: []Turn{{Prompt: "go", Expect: expect}}}, 1)
	if notWaited.Pass || notWaited.Turns[0].Final != "Started it." {
		t.Errorf("turn without waiting = %+v", notWaited.Turns[0])
	}
}

func TestRunTrial_WaitForAgentsCountsAResultThatArrivesMidTurn(t *testing.T) {
	// The agent finishes before the parent's first reply; its result still
	// starts a second parent run, which the turn has to wait for.
	client := &fakeClient{script: [][]agentproto.Event{{
		spawned("a1"),
		completed("a1"),
		done("Started it.", 1, 1),
		done("Done: 42.", 1, 1),
	}}}
	trial := (&Runner{Client: client}).RunTrial(context.Background(),
		Task{ID: "w", Turns: []Turn{{Prompt: "go", WaitForAgents: true}}}, 1)
	if got := trial.Turns[0].Final; got != "Done: 42." {
		t.Errorf("final = %q", got)
	}
}

func TestRunTrial_ErrorsEndTheTrial(t *testing.T) {
	cases := map[string][]agentproto.Event{
		"loop error then done": {errEvent("model unavailable"), done("", 0, 0)},
		"busy":                 {errEvent("a message is already being processed; please wait")},
		"fatal":                {{Type: agentproto.EventTypeError, Error: &agentproto.ErrorEvent{Message: "session gone", Fatal: true}}},
	}
	for name, events := range cases {
		client := &fakeClient{script: [][]agentproto.Event{events, {done("never", 0, 0)}}}
		task := Task{ID: "e", Turns: []Turn{{Prompt: "one"}, {Prompt: "two"}}}
		trial := (&Runner{Client: client, TurnTimeout: time.Second}).RunTrial(context.Background(), task, 1)
		if trial.Pass || len(trial.Turns) != 1 || trial.Turns[0].Error == "" {
			t.Errorf("%s: trial = %+v; want one failed turn", name, trial)
		}
		if f := trial.Turns[0].Failures; len(f) != 1 || !strings.HasPrefix(f[0], "turn did not finish") {
			t.Errorf("%s: failures = %v", name, f)
		}
	}
}

func TestRunTrial_TimeoutCancelsTheTurn(t *testing.T) {
	client := &fakeClient{script: [][]agentproto.Event{{chunk("thinking...")}}}
	trial := (&Runner{Client: client, TurnTimeout: 20 * time.Millisecond}).RunTrial(context.Background(),
		Task{ID: "slow", Turns: []Turn{{Prompt: "go"}}}, 1)
	if trial.Pass || !strings.Contains(trial.Turns[0].Error, "no reply within") {
		t.Fatalf("trial = %+v", trial)
	}
	if n := len(client.conn.sentOfType(agentproto.MessageTypeCancel)); n != 1 {
		t.Errorf("sent %d cancel messages; want 1", n)
	}
}

func TestRunTrial_TruncatesLongToolResults(t *testing.T) {
	long := strings.Repeat("x", maxRecordedResult+500)
	client := &fakeClient{script: [][]agentproto.Event{{invoked("fetch", "f"), result("fetch", "f", long, false), done("ok", 0, 0)}}}
	trial := (&Runner{Client: client}).RunTrial(context.Background(), Task{ID: "t", Turns: []Turn{{Prompt: "go"}}}, 1)
	got := trial.Turns[0].Tools[0].Result
	if len(got) >= len(long) || !strings.HasSuffix(got, "[500 more bytes]") {
		t.Errorf("result kept %d bytes, ending %q", len(got), got[len(got)-20:])
	}
}

func TestGrade(t *testing.T) {
	r := TurnResult{
		Final:        "The answer is 45 days.",
		OutputTokens: 300,
		Tools:        []ToolCall{{Name: "date_diff"}, {Name: "date_diff", IsError: true}, {Name: "list_agents"}},
	}
	cases := []struct {
		name string
		e    Expect
		want []string
	}{
		{"all hold", Expect{FinalContains: []string{"45 DAYS"}, FinalMatches: []string{`\b45\b`}, ToolsCalled: []string{"date_*"}, MaxToolCalls: 3}, nil},
		{"missing text", Expect{FinalContains: []string{"46"}}, []string{`final reply does not contain "46"`}},
		{"forbidden text", Expect{FinalNotContains: []string{"answer"}}, []string{`final reply contains "answer"`}},
		{"no match", Expect{FinalMatches: []string{`^\d+$`}}, []string{`final reply does not match /^\d+$/`}},
		{"missing tool", Expect{ToolsCalled: []string{"current_time"}}, []string{"no call to current_time"}},
		{"forbidden tool", Expect{ToolsNotCalled: []string{"list_*"}}, []string{"called list_* (list_agents)"}},
		{"too many calls", Expect{MaxToolCalls: 2}, []string{"3 tool calls, more than 2"}},
		{"tool error", Expect{NoToolErrors: true}, []string{"tool date_diff returned an error"}},
		{"too many tokens", Expect{MaxOutputTokens: 200}, []string{"300 output tokens, more than 200"}},
	}
	for _, c := range cases {
		got := Grade(c.e, r)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}

	if got := Grade(Expect{FinalContains: []string{"x"}}, TurnResult{Error: "boom"}); len(got) != 1 || got[0] != "turn did not finish: boom" {
		t.Errorf("unfinished turn: %q", got)
	}
}

func TestLoadTasks_SeedTasksAreValid(t *testing.T) {
	tasks, err := LoadTasks(filepath.Join("..", "..", "evals", "tasks"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) == 0 {
		t.Fatal("no seed tasks found")
	}
	for _, task := range tasks {
		if task.Description == "" || len(task.Tags) == 0 {
			t.Errorf("task %s needs a description and at least one tag", task.ID)
		}
	}
}

func TestLoadTasks_RejectsBadFiles(t *testing.T) {
	cases := map[string]string{
		"unknown field": "turns:\n  - prompt: hi\n    expect:\n      final_contain: [x]\n",
		"no turns":      "id: empty\n",
		"empty prompt":  "turns:\n  - prompt: ' '\n",
		"bad regex":     "turns:\n  - prompt: hi\n    expect:\n      final_matches: ['(']\n",
		"bad glob":      "turns:\n  - prompt: hi\n    expect:\n      tools_called: ['[']\n",
	}
	for name, body := range cases {
		path := filepath.Join(t.TempDir(), "task.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadTasks(path); err == nil {
			t.Errorf("%s: loaded without error", name)
		}
	}

	dir := t.TempDir()
	for _, f := range []string{"a.yaml", "b.yml"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("id: same\nturns:\n  - prompt: hi\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := LoadTasks(dir); err == nil || !strings.Contains(err.Error(), `"same"`) {
		t.Errorf("duplicate ids: err = %v", err)
	}
}

func TestLoadTasks_IDDefaultsToFileName(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "greeting.yaml"), []byte("turns:\n  - prompt: hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not a task"), 0o600); err != nil {
		t.Fatal(err)
	}
	tasks, err := LoadTasks(dir)
	if err != nil || len(tasks) != 1 || tasks[0].ID != "greeting" {
		t.Fatalf("tasks = %+v, err = %v", tasks, err)
	}
}

func TestSummarizeAndReport(t *testing.T) {
	trials := []Trial{
		{TaskID: "a", Pass: true, Turns: []TurnResult{{InputTokens: 100, OutputTokens: 10, Tools: []ToolCall{{Name: "x"}}, DurationMS: 2000}}},
		{TaskID: "a", Pass: false, Turns: []TurnResult{{InputTokens: 300, OutputTokens: 30, DurationMS: 4000, Failures: []string{"no call to x"}}}},
		{TaskID: "b", Pass: true, Turns: []TurnResult{{}}},
		{TaskID: "a", Pass: false, Turns: []TurnResult{{Failures: []string{"no call to x"}}}},
		{TaskID: "c", Pass: false, Error: "create session: refused"},
	}
	sums := Summarize(trials)
	if len(sums) != 3 || sums[0].TaskID != "a" || sums[1].TaskID != "b" {
		t.Fatalf("summaries = %+v", sums)
	}
	a := sums[0]
	if a.Trials != 3 || a.Passed != 1 || a.AllPassed || a.MeanInput != 400.0/3 || a.FailureCounts["no call to x"] != 2 {
		t.Errorf("task a = %+v", a)
	}
	if !sums[1].AllPassed {
		t.Errorf("task b should have passed every trial")
	}

	var buf bytes.Buffer
	WriteReport(&buf, sums)
	out := buf.String()
	for _, want := range []string{"2 of 5 trials passed (40%); 1 of 3 tasks passed every trial.", "2× no call to x", "1× create session: refused"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\nb:\n") {
		t.Errorf("report lists failures for a task that always passed:\n%s", out)
	}
}
