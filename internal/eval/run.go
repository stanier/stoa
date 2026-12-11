package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/stanier/stoa/internal/agentproto"
)

// maxRecordedResult bounds how much of each tool result a transcript keeps.
const maxRecordedResult = 2000

// Runner drives tasks against agentd through an agentproto.Client.
type Runner struct {
	Client agentproto.Client
	// Persona is used for tasks that do not name one. Empty means agentd's default.
	Persona string
	// ApprovePermissions answers every permission prompt with yes. When false,
	// every prompt is denied, which is the safe default for unattended runs.
	ApprovePermissions bool
	// TurnTimeout bounds each turn. Zero means 5 minutes.
	TurnTimeout time.Duration
	// UserID, when set, creates sessions as that user.
	UserID string
}

// ToolCall is one tool call the agent made during a turn.
type ToolCall struct {
	Name    string          `json:"name"`
	ID      string          `json:"id,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  string          `json:"result,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
}

// TurnResult is what happened in one turn of a trial.
type TurnResult struct {
	Prompt        string     `json:"prompt"`
	Final         string     `json:"final"`
	Tools         []ToolCall `json:"tools,omitempty"`
	Permissions   []string   `json:"permissions,omitempty"` // tools that asked for permission
	AgentsSpawned int        `json:"agents_spawned,omitempty"`
	InputTokens   int        `json:"input_tokens"`
	OutputTokens  int        `json:"output_tokens"`
	DurationMS    int64      `json:"duration_ms"`
	Error         string     `json:"error,omitempty"`
	Failures      []string   `json:"failures,omitempty"`
}

// Trial is one run of a task in a fresh session.
type Trial struct {
	TaskID    string       `json:"task_id"`
	Trial     int          `json:"trial"`
	SessionID string       `json:"session_id,omitempty"`
	Pass      bool         `json:"pass"`
	Turns     []TurnResult `json:"turns"`
	Error     string       `json:"error,omitempty"`
}

// InputTokens and OutputTokens total the trial's turns.
func (t Trial) InputTokens() int {
	n := 0
	for _, turn := range t.Turns {
		n += turn.InputTokens
	}
	return n
}

func (t Trial) OutputTokens() int {
	n := 0
	for _, turn := range t.Turns {
		n += turn.OutputTokens
	}
	return n
}

// RunTrial runs every turn of task in one new session and grades each turn.
// The trial stops at the first turn that fails to finish, since later turns
// would build on a conversation that is not the one the task describes.
func (r *Runner) RunTrial(ctx context.Context, task Task, n int) Trial {
	trial := Trial{TaskID: task.ID, Trial: n}

	persona := task.Persona
	if persona == "" {
		persona = r.Persona
	}
	sid, err := r.Client.CreateSession(ctx, agentproto.SessionConfig{
		Persona:         persona,
		ProtocolVersion: agentproto.CurrentProtocolVersion,
		Source:          "eval",
		UserID:          r.UserID,
		AllowedTools:    task.AllowedTools,
	})
	if err != nil {
		trial.Error = fmt.Sprintf("create session: %v", err)
		return trial
	}
	trial.SessionID = sid

	conn, err := r.Client.Connect(ctx, sid)
	if err != nil {
		trial.Error = fmt.Sprintf("connect: %v", err)
		return trial
	}
	defer conn.Close()

	trial.Pass = true
	for _, turn := range task.Turns {
		res := r.runTurn(ctx, conn, turn)
		res.Failures = Grade(turn.Expect, res)
		if len(res.Failures) > 0 {
			trial.Pass = false
		}
		trial.Turns = append(trial.Turns, res)
		if res.Error != "" {
			break
		}
	}
	return trial
}

// errBusy is the text agentd sends when a message arrives while a turn is
// still running. No done event follows it, so the turn has to end here.
const errBusy = "already being processed"

func (r *Runner) runTurn(ctx context.Context, conn agentproto.ClientConn, turn Turn) TurnResult {
	res := TurnResult{Prompt: turn.Prompt}
	start := time.Now()
	defer func() { res.DurationMS = time.Since(start).Milliseconds() }()

	timeout := r.TurnTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := conn.Send(agentproto.ClientMessage{
		Type:        agentproto.MessageTypeSendMessage,
		SendMessage: &agentproto.SendMessagePayload{Content: turn.Prompt},
	}); err != nil {
		res.Error = fmt.Sprintf("send: %v", err)
		return res
	}

	var (
		streamed    strings.Builder // text since the last tool call, in case done carries none
		byID        = make(map[string]int)
		outstanding = make(map[string]bool) // sub-agents spawned and not yet reported back
		completions int                     // sub-agent results; each starts one more parent run
		dones       int
		loopErrs    []string
	)

	for {
		select {
		case <-ctx.Done():
			// Ask agentd to stop the turn so it does not run on unseen.
			_ = conn.Send(agentproto.ClientMessage{Type: agentproto.MessageTypeCancel})
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				res.Error = fmt.Sprintf("no reply within %s", timeout)
			} else {
				res.Error = ctx.Err().Error()
			}
			return res

		case e, ok := <-conn.Events():
			if !ok {
				res.Error = "connection closed before the turn finished"
				return res
			}
			switch e.Type {
			case agentproto.EventTypeChunk:
				if e.Chunk != nil {
					streamed.WriteString(e.Chunk.Content)
				}

			case agentproto.EventTypeToolInvoked:
				if e.ToolInvoked != nil {
					streamed.Reset()
					byID[e.ToolInvoked.ToolUseID] = len(res.Tools)
					res.Tools = append(res.Tools, ToolCall{
						Name:   e.ToolInvoked.ToolName,
						ID:     e.ToolInvoked.ToolUseID,
						Params: e.ToolInvoked.Params,
					})
				}

			case agentproto.EventTypeToolResult:
				if tr := e.ToolResult; tr != nil {
					i, known := byID[tr.ToolUseID]
					if !known {
						i = len(res.Tools)
						res.Tools = append(res.Tools, ToolCall{Name: tr.ToolName, ID: tr.ToolUseID})
					}
					res.Tools[i].Result = truncate(tr.Result, maxRecordedResult)
					res.Tools[i].IsError = tr.IsError
				}

			case agentproto.EventTypePermRequest:
				if pr := e.PermRequest; pr != nil {
					res.Permissions = append(res.Permissions, pr.ToolName)
					if err := conn.Send(agentproto.ClientMessage{
						Type: agentproto.MessageTypePermResponse,
						PermResponse: &agentproto.PermResponsePayload{
							RequestID: pr.RequestID,
							Approved:  r.ApprovePermissions,
						},
					}); err != nil {
						res.Error = fmt.Sprintf("answer permission prompt: %v", err)
						return res
					}
				}

			case agentproto.EventTypeAgentSpawned:
				if e.AgentSpawned != nil {
					res.AgentsSpawned++
					outstanding[e.AgentSpawned.AgentID] = true
				}

			case agentproto.EventTypeAgentCompleted:
				if e.AgentCompleted != nil {
					delete(outstanding, e.AgentCompleted.AgentID)
					completions++
				}

			case agentproto.EventTypeError:
				if e.Error != nil {
					if e.Error.Fatal || strings.Contains(e.Error.Message, errBusy) {
						res.Error = e.Error.Message
						return res
					}
					// A failed loop reports its error, then sends done.
					loopErrs = append(loopErrs, e.Error.Message)
				}

			case agentproto.EventTypeDone:
				dones++
				if d := e.Done; d != nil {
					res.InputTokens += d.InputTokens
					res.OutputTokens += d.OutputTokens
					res.Final = d.FullContent
				}
				if res.Final == "" {
					res.Final = streamed.String()
				}
				streamed.Reset()

				if turn.WaitForAgents && (len(outstanding) > 0 || dones < 1+completions) {
					continue
				}
				if len(loopErrs) > 0 {
					res.Error = strings.Join(loopErrs, "; ")
				}
				return res
			}
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("… [%d more bytes]", len(s)-n)
}
