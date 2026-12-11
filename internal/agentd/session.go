package agentd

import (
	"context"
	"sync"
	"time"

	"github.com/stanier/stoa/internal/app"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/skills"
	"github.com/stanier/stoa/internal/trace"
)

// SubAgentStatus represents the current state of a sub-agent.
type SubAgentStatus string

const (
	SubAgentStatusRunning   SubAgentStatus = "running"
	SubAgentStatusWaiting   SubAgentStatus = "waiting"
	SubAgentStatusCompleted SubAgentStatus = "completed"
	SubAgentStatusCancelled SubAgentStatus = "cancelled"
	SubAgentStatusError     SubAgentStatus = "error"
)

// SubAgent tracks a spawned child agent within a parent session.
type SubAgent struct {
	id        string
	task      string
	persona   string
	status    SubAgentStatus
	cancel    context.CancelFunc
	inbox     chan string     // buffered 4; message_agent writes, wait_for_message reads
	closeOnce sync.Once      // ensures inbox is closed exactly once
	messages  []chat.Message // child's own history; never shared with parent

	// result is the finished agent's result as sent to the parent, and
	// resultQueued whether it reached the parent's resultQueue. A result that
	// didn't (the queue was full) is shown by list_agents instead of dropped.
	result       string
	resultQueued bool
}

// closeInbox closes the inbox channel exactly once, preventing double-close panics.
func (sa *SubAgent) closeInbox() {
	sa.closeOnce.Do(func() { close(sa.inbox) })
}

// subAgentResult carries the final result of a completed sub-agent back to the
// parent session's resultQueue.
type subAgentResult struct {
	agentID string
	content string
	isError bool
}

// Session represents a single independent conversation.
// Each session has its own message history, LLM context, and permission channels
// so that concurrent sessions do not interfere with each other.
type Session struct {
	id      string
	persona string
	source  string // client that created the session ("web", "tui", "zulip", etc.)
	userID  string // authd user UUID; empty for service/anonymous sessions
	llmKey  string // per-user stoa-infgw_* key provisioned by authd at login; injected into LLM calls
	title   string // auto-generated conversation title; empty until first generation

	// persistedMsgCount is the high-water mark for DB message writes.
	persistedMsgCount int

	// historyGen counts wholesale history rewrites (compaction, clear,
	// restore); see replaceHistoryLocked. persistedGen is the generation the
	// stored copy matches. When they differ, persistSession rewrites the stored
	// history instead of appending to it.
	historyGen   uint64
	persistedGen uint64

	// turnSem allows one agentic loop at a time on this session. It lives on
	// the session, not the connection, so a second tab or a reconnect while a
	// turn is running can't start a second loop on the same history.
	turnSem chan struct{}

	// refs counts requests and connections using the session (see
	// acquireSession); lastUsed is when the last of them ended. evicted is set
	// when the idle sweep drops the session from memory, so a holder that sees
	// it looks the session up again instead of using a stale copy.
	refs     int
	lastUsed time.Time
	evicted  bool

	// persistMu serialises persistSession for this session, so a rewrite and an
	// append (or two session-file writes) never interleave.
	persistMu sync.Mutex

	// overrides holds per-session LLM parameter overrides set via the web UI
	// or update_config WebSocket message. Nil fields fall back to global config.
	overrides *llm.Overrides

	// Conversation history for this session.
	messages []chat.Message

	// llmCtx holds the system prompt and filtered tool list for this session.
	// Rebuilt at session creation and again after MCP tools register.
	llmCtx app.LLMContext

	// toolsRevealed tracks whether the LLM has asked for every tool by calling
	// list_tools with no arguments. Until then, only list_tools and the tools
	// in loadedTools are passed to the API; after it, the full llmCtx.Tools set.
	toolsRevealed bool

	// loadedTools holds the tools the LLM loaded by name or search through
	// list_tools, so each request carries only the tools it asked for.
	loadedTools map[string]bool

	// permPending maps permission request ID → response channel.
	// The agentic loop blocks on the channel; the WebSocket read loop sends to it.
	permPending map[string]chan bool

	// subAgents tracks all child agents spawned by this session.
	subAgents map[string]*SubAgent

	// resultQueue receives completed sub-agent results for injection into the
	// parent conversation. Buffered to handle burst completions without blocking.
	resultQueue chan subAgentResult

	// perSessionTools holds tool implementations that are specific to this session
	// (e.g. spawn_agent, message_agent). Checked before the global skill registry
	// in executeToolCall so real implementations shadow global stubs.
	perSessionTools map[string]skills.Tool

	// resultCache stores full tool result content for large results that were
	// truncated before being sent to the LLM. Keyed by a short ID included in
	// the truncation notice so the LLM can retrieve subsequent pages via the
	// read_tool_result per-session tool.
	resultCache map[string]string

	// allowedTools restricts which tools are available for LLM calls in this session.
	// Nil means the persona's full tool set; non-nil is an additional glob filter.
	allowedTools []string

	// toolsLocked is set when a service account (e.g. a chat bridge applying
	// role-based restrictions) created the session with an allowed_tools list.
	// The session owner may not then replace the list via PATCH /sessions/:id/tools.
	toolsLocked bool

	// tracer logs conversation events to a per-session JSONL file.
	tracer *trace.Tracer

	// Real token counts from LLM API responses. Zero until the first turn completes.
	// lastInputTokens is overwritten each turn (LLM input already contains full history).
	// totalOutputTokens accumulates across turns (each turn only generates new tokens).
	lastInputTokens   int
	totalOutputTokens int

	createdAt time.Time

	// Long-running work state (see longrun.go and tasklist.go).
	//
	// tasks is the model's task list and progress log, kept by the task_list
	// tool. maxSteps is this session's own step budget (0 = persona or config
	// default). pausedAfterSteps is non-zero when the last turn stopped at its
	// step budget, so the next call can say so. workDirty marks any of these
	// three as changed since they were last written to Postgres.
	tasks            taskState
	maxSteps         int
	pausedAfterSteps int
	workDirty        bool

	// compactedSinceCall is set when compaction replaced the history, so the
	// next LLM call carries a hand-off note.
	compactedSinceCall bool

	// toolResultsCleared is how many of the oldest tool results are sent to
	// the model cleared (see toolclear.go). It only grows until the history
	// is replaced.
	toolResultsCleared int

	// Turn cancel (see cancel.go). turnCancels holds the cancel func of each
	// agentic loop running on this session; cancelRequested is set when a
	// client cancelled the current turn.
	turnCancels     map[int]context.CancelFunc
	nextTurnID      int
	cancelRequested bool

	mu sync.Mutex
}

// replaceHistoryLocked swaps in a new conversation history and marks the
// stored copy as stale, so the next persistSession rewrites it rather than
// appending. Use it for anything that is not a plain append. sess.mu must be
// held.
func (sess *Session) replaceHistoryLocked(msgs []chat.Message) {
	sess.messages = msgs
	sess.historyGen++
	sess.toolResultsCleared = 0 // tool result clearing starts over (toolclear.go)
}

// newSession creates an initialised Session.
func newSession(id, persona, source, userID, llmKey string, allowedTools []string) *Session {
	return &Session{
		id:              id,
		persona:         persona,
		source:          source,
		userID:          userID,
		llmKey:          llmKey,
		allowedTools:    allowedTools,
		messages:        []chat.Message{},
		permPending:     make(map[string]chan bool),
		subAgents:       make(map[string]*SubAgent),
		resultQueue:     make(chan subAgentResult, 20),
		perSessionTools: make(map[string]skills.Tool),
		loadedTools:     make(map[string]bool),
		resultCache:     make(map[string]string),
		turnSem:         make(chan struct{}, 1),
		createdAt:       time.Now(),
	}
}
