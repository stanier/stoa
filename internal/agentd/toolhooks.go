package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/stanier/stoa/internal/config"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/logging"
	"github.com/stanier/stoa/internal/skills"
	"github.com/stanier/stoa/internal/tooltrust"
)

// ToolCall is a tool call the model proposed, as shown to PreToolUse hooks.
type ToolCall struct {
	SessionID  string
	UserID     string // empty for service and anonymous sessions
	ToolName   string
	ToolUseID  string
	ServerName string // MCP server that provides the tool; "" for built-ins
	// Arguments are the call's arguments as rewritten by earlier hooks.
	Arguments json.RawMessage
}

// ToolDecision is a PreToolUse hook's answer. The zero value allows the call
// unchanged.
type ToolDecision struct {
	// Deny stops the call. The tool does not run and the model sees Reason.
	Deny bool
	// Reason explains a denial to the model. Ignored when Deny is false.
	Reason string
	// Arguments, when non-nil, replace the call's arguments. They must be a
	// JSON object. Later hooks and the permission check see the new ones.
	Arguments json.RawMessage
}

// PreToolUseHook inspects a proposed tool call before it runs. Returning an
// error blocks the call (fail closed); log the cause, as the model is only
// told that a policy check failed.
type PreToolUseHook func(ctx context.Context, call ToolCall) (ToolDecision, error)

// Order of checks for one tool call:
//
//  1. the session's tool allowlist (toolAllowedForSession),
//  2. PreToolUse hooks: programmatic ones (LoopHooks.PreToolUse) first, then
//     the command hooks from config (hooks.pre_tool_use), in order,
//  3. the permission system, which runs inside the tool's Execute
//     (mcp.PermissionAwareMCPTool) on the final arguments.
//
// So a hook can only narrow what runs: "allow" never skips a permission prompt,
// and rewritten arguments are permission-checked as if the model had sent them.
// A denied call never raises a permission prompt.

const (
	defaultToolHookTimeout = 10 * time.Second
	maxToolHookOutput      = 256 * 1024
	maxToolHookReason      = 2000
)

// commandToolHook runs an external program as a PreToolUse hook.
type commandToolHook struct {
	name     string
	matcher  *regexp.Regexp // nil matches every tool
	argv     []string
	timeout  time.Duration
	failOpen bool
}

// newCommandToolHooks compiles hook configuration. It rejects hooks with no
// command or a bad matcher so a typo cannot silently turn a guard off.
func newCommandToolHooks(cfgs []config.ToolHookConfig) ([]*commandToolHook, error) {
	hooks := make([]*commandToolHook, 0, len(cfgs))
	for i, c := range cfgs {
		if len(c.Command) == 0 || strings.TrimSpace(c.Command[0]) == "" {
			return nil, fmt.Errorf("hooks.pre_tool_use[%d]: command is required", i)
		}
		h := &commandToolHook{
			name:     c.Name,
			argv:     append([]string(nil), c.Command...),
			timeout:  c.Timeout,
			failOpen: c.FailOpen,
		}
		if h.name == "" {
			h.name = filepath.Base(c.Command[0])
		}
		if h.timeout <= 0 {
			h.timeout = defaultToolHookTimeout
		}
		if c.Matcher != "" {
			re, err := regexp.Compile(c.Matcher)
			if err != nil {
				return nil, fmt.Errorf("hooks.pre_tool_use[%d] (%s): bad matcher: %w", i, h.name, err)
			}
			h.matcher = re
		}
		hooks = append(hooks, h)
	}
	return hooks, nil
}

func (h *commandToolHook) matches(toolName string) bool {
	return h.matcher == nil || h.matcher.MatchString(toolName)
}

// hookRequest is the JSON a command hook reads on stdin.
type hookRequest struct {
	Event      string          `json:"event"`
	SessionID  string          `json:"session_id"`
	UserID     string          `json:"user_id,omitempty"`
	ToolName   string          `json:"tool_name"`
	ToolUseID  string          `json:"tool_use_id,omitempty"`
	ServerName string          `json:"server_name,omitempty"`
	Arguments  json.RawMessage `json:"arguments"`
}

// hookResponse is the optional JSON a command hook writes on stdout.
type hookResponse struct {
	Decision  string          `json:"decision"`
	Reason    string          `json:"reason"`
	Arguments json.RawMessage `json:"arguments"`
}

// run executes the hook. The program is started directly, with no shell.
func (h *commandToolHook) run(ctx context.Context, call ToolCall) (ToolDecision, error) {
	args := call.Arguments
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	in, err := json.Marshal(hookRequest{
		Event:      "pre_tool_use",
		SessionID:  call.SessionID,
		UserID:     call.UserID,
		ToolName:   call.ToolName,
		ToolUseID:  call.ToolUseID,
		ServerName: call.ServerName,
		Arguments:  args,
	})
	if err != nil {
		return ToolDecision{}, fmt.Errorf("encode request: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.argv[0], h.argv[1:]...)
	cmd.Stdin = bytes.NewReader(in)
	stdout := &limitedBuffer{max: maxToolHookOutput}
	stderr := &limitedBuffer{max: maxToolHookOutput}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second

	runErr := cmd.Run()
	if ctx.Err() != nil {
		return ToolDecision{}, fmt.Errorf("timed out after %s", h.timeout)
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 2 {
			reason := strings.TrimSpace(stderr.String())
			if reason == "" {
				reason = "blocked by " + h.name
			}
			return ToolDecision{Deny: true, Reason: reason}, nil
		}
		return ToolDecision{}, fmt.Errorf("%v: %s", runErr, truncateString(strings.TrimSpace(stderr.String()), 500))
	}
	if stdout.overflow {
		return ToolDecision{}, fmt.Errorf("output over %d bytes", maxToolHookOutput)
	}

	out := bytes.TrimSpace(stdout.Bytes())
	if len(out) == 0 {
		return ToolDecision{}, nil
	}
	var resp hookResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return ToolDecision{}, fmt.Errorf("unparseable output: %w", err)
	}
	switch strings.ToLower(resp.Decision) {
	case "", "allow", "approve":
		return ToolDecision{Arguments: resp.Arguments}, nil
	case "deny", "block":
		reason := resp.Reason
		if strings.TrimSpace(reason) == "" {
			reason = "blocked by " + h.name
		}
		return ToolDecision{Deny: true, Reason: reason}, nil
	default:
		return ToolDecision{}, fmt.Errorf("unknown decision %q", resp.Decision)
	}
}

// limitedBuffer keeps at most max bytes and records whether more arrived.
type limitedBuffer struct {
	bytes.Buffer
	max      int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room < len(p) {
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		b.overflow = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// initToolHooks compiles the config hooks once. NewServer calls it so a bad
// config fails at startup; the loop calls it lazily for servers built in tests.
func (s *Server) initToolHooks() error {
	s.toolHooksOnce.Do(func() {
		var cfgs []config.ToolHookConfig
		if s.cfg != nil {
			cfgs = s.cfg.Hooks.PreToolUse
		}
		s.cmdToolHooks, s.toolHooksErr = newCommandToolHooks(cfgs)
		if s.toolHooksErr == nil && len(s.cmdToolHooks) > 0 {
			logging.Infof("agentd: %d pre-tool-use hook(s) configured", len(s.cmdToolHooks))
		}
	})
	return s.toolHooksErr
}

// toolServerName returns the MCP server behind tool, or "" for built-ins.
func toolServerName(tool skills.Tool) string {
	if sn, ok := tool.(interface{ ServerName() string }); ok {
		return sn.ServerName()
	}
	return ""
}

// runPreToolUse runs every PreToolUse hook on a call. It returns the
// arguments to execute with, or denied=true and the reason for the model.
func (s *Server) runPreToolUse(ctx context.Context, sess *Session, toolUse *llm.ToolUse, tool skills.Tool) (args json.RawMessage, denied bool, blockedBy, reason string) {
	call := ToolCall{
		SessionID:  sess.id,
		UserID:     sess.userID,
		ToolName:   toolUse.Name,
		ToolUseID:  toolUse.ID,
		ServerName: toolServerName(tool),
		Arguments:  toolUse.Parameters,
	}

	if err := s.initToolHooks(); err != nil {
		logging.Errorf("agentd: pre-tool-use hooks misconfigured, blocking %q: %v", toolUse.Name, err)
		return nil, true, "config", "the hook configuration is invalid, so no tool calls can run"
	}

	apply := func(name string, d ToolDecision, err error, failOpen bool) (stop bool) {
		if err != nil {
			if failOpen {
				logging.Warnf("agentd: pre-tool-use hook %s failed for %q (fail_open, allowing): %v", name, call.ToolName, err)
				return false
			}
			logging.Warnf("agentd: pre-tool-use hook %s failed for %q, blocking: %v", name, call.ToolName, err)
			denied, blockedBy, reason = true, name, "the hook failed to run, so the call was blocked"
			return true
		}
		if d.Deny {
			denied, blockedBy, reason = true, name, truncateString(strings.TrimSpace(d.Reason), maxToolHookReason)
			if reason == "" {
				reason = "no reason given"
			}
			logging.Infof("agentd: pre-tool-use hook %s denied %q in session %s: %s", name, call.ToolName, call.SessionID, reason)
			return true
		}
		if d.Arguments != nil {
			if !isJSONObject(d.Arguments) {
				logging.Warnf("agentd: pre-tool-use hook %s returned non-object arguments for %q, blocking", name, call.ToolName)
				denied, blockedBy, reason = true, name, "the hook returned invalid arguments, so the call was blocked"
				return true
			}
			logging.Infof("agentd: pre-tool-use hook %s rewrote arguments for %q in session %s", name, call.ToolName, call.SessionID)
			call.Arguments = d.Arguments
		}
		return false
	}

	for i, h := range s.loopHooks.PreToolUse {
		if h == nil {
			continue
		}
		d, err := h(ctx, call)
		if apply(fmt.Sprintf("embedded-%d", i+1), d, err, false) {
			return nil, denied, blockedBy, reason
		}
	}
	for _, h := range s.cmdToolHooks {
		if !h.matches(call.ToolName) {
			continue
		}
		d, err := h.run(ctx, call)
		if apply(h.name, d, err, h.failOpen) {
			return nil, denied, blockedBy, reason
		}
	}
	return call.Arguments, false, "", ""
}

// blockedMessage is what the model sees for a denied call, as an error tool
// result. Like Claude Code's PreToolUse hooks, it passes the hook's reason
// through word for word, framed as coming from the harness so the model can
// tell a policy block from a tool failure and adjust instead of retrying.
func blockedMessage(hook, reason string) string {
	return fmt.Sprintf("Tool call blocked by pre-tool-use hook %q: %s\n"+
		"The tool did not run. Do not retry the same call; change your approach, "+
		"or tell the user what was blocked and why.", hook, reason)
}

func isJSONObject(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return false
	}
	var m map[string]json.RawMessage
	return json.Unmarshal(t, &m) == nil
}

// gateToolCall runs PreToolUse hooks for a resolved, allowlisted tool call.
// When the call may run, it returns ok=true and toolUse.Parameters holds the
// arguments to run with (possibly rewritten). When a hook denies it, it
// returns ok=false with the text for the model's history and for the UI; the
// caller records the denial in history the same way as any tool error.
func gateToolCall(ctx context.Context, s *Server, sess *Session, toolUse *llm.ToolUse, tool skills.Tool) (forModel, forUI string, ok bool) {
	args, denied, blockedBy, reason := s.runPreToolUse(ctx, sess, toolUse, tool)
	if !denied {
		toolUse.Parameters = args
		return "", "", true
	}
	s.metrics.toolCallsTotal.WithLabelValues(toolUse.Name, "blocked").Inc()
	forModel = blockedMessage(blockedBy, reason)
	return forModel, "BLOCKED: " + reason, false
}

// --- untrusted output ---

// toolOutputPolicy returns the untrusted-output policy for this server.
func (s *Server) toolOutputPolicy() *tooltrust.Policy {
	s.toolTrustOnce.Do(func() { s.toolTrust = tooltrust.NewPolicy(s.cfg) })
	return s.toolTrust
}

// presentToolResult pages a successful tool result. It returns the text for
// the UI and hooks (plain) and the text for the model's history, which wraps
// the result when the tool is untrusted. The paging notice stays outside the
// wrapper so the model can follow it. Neither includes the "[Tool result for
// X]:" prefix.
func (s *Server) presentToolResult(sess *Session, toolName string, tool skills.Tool, content string) (display, forModel string) {
	display = maybePageResult(sess, toolName, content)
	if !s.toolOutputPolicy().Untrusted(toolName, toolServerName(tool)) {
		return display, display
	}
	notice, body := splitPageNotice(display)
	return display, notice + tooltrust.Wrap(toolName, body)
}

// toolErrorForModel returns a tool-level error (Success=false) as the model
// should see it. Error text from an untrusted tool can carry outside content
// (an HTTP error body, a file name), so it is wrapped the same way.
func (s *Server) toolErrorForModel(toolName string, tool skills.Tool, errText string) string {
	return s.toolOutputPolicy().Format(toolName, toolServerName(tool), errText)
}

// formatSubAgentResult formats a finished sub-agent's result for the parent's
// history. A sub-agent's answer is built from whatever its own tools read, so
// it is marked untrusted unless "sub_agent" is configured as trusted.
func (s *Server) formatSubAgentResult(r subAgentResult) string {
	label := "completed"
	if r.isError {
		label = "error"
	}
	return fmt.Sprintf("[Agent %s %s]: %s", r.agentID, label,
		s.toolOutputPolicy().Format(tooltrust.SubAgentSource, "", r.content))
}

// splitPageNotice separates maybePageResult's truncation notice from the page.
func splitPageNotice(paged string) (notice, body string) {
	if !strings.HasPrefix(paged, pageNoticePrefix) {
		return "", paged
	}
	if i := strings.Index(paged, "]\n\n"); i >= 0 {
		return paged[:i+3], paged[i+3:]
	}
	return "", paged
}
