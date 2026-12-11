package agentproto

import "time"

// CurrentProtocolVersion is the agentproto WebSocket protocol version
// implemented by this build. Clients should send this in SessionConfig so the
// server can detect incompatible clients.
const CurrentProtocolVersion = "1"

// SessionConfig is passed to CreateSession.
type SessionConfig struct {
	// Persona selects the system prompt persona (e.g. "coder", "analyzer").
	// Empty string uses the default persona.
	Persona string `json:"persona,omitempty"`
	// ProtocolVersion is the agentproto version the client implements.
	// Servers may reject or warn on mismatches. Omit to skip version checking.
	ProtocolVersion string `json:"protocol_version,omitempty"`
	// Source identifies the client that created the session.
	// Convention: "web", "tui", "zulip", "cli". Empty means unknown.
	Source string `json:"source,omitempty"`
	// UserID is the authd user UUID of the authenticated user creating the session.
	// Empty for service accounts and anonymous sessions.
	UserID string `json:"user_id,omitempty"`
	// AllowedTools is an optional list of glob patterns restricting which tools
	// are available in this session. Empty means the persona's full tool set.
	AllowedTools []string `json:"allowed_tools,omitempty"`
	// LLMKey is the per-user stoa-infgw_* key issued by apikeyd at login.
	// When set, agentd injects it as the API key on outbound LLM calls so
	// inference-gateway enforces per-user quotas. Populated by webd from the auth cookie.
	LLMKey string `json:"llm_key,omitempty"`
	// MaxSteps sets this session's step budget: how many LLM calls one turn
	// may make before agentd pauses it with a step_budget event. 0 uses the
	// persona's or agentd's default. agentd caps it at agentd.max_steps_limit.
	MaxSteps int `json:"max_steps,omitempty"`
}

// SessionInfo describes an active session.
type SessionInfo struct {
	ID              string    `json:"id"`
	UserID          string    `json:"user_id,omitempty"`
	Persona         string    `json:"persona"`
	Source          string    `json:"source"`
	Title           string    `json:"title,omitempty"`
	MessageCount    int       `json:"message_count"`
	ProjectID       string    `json:"project_id,omitempty"`
	ParentSessionID string    `json:"parent_session_id,omitempty"`
	BranchPoint     int       `json:"branch_point,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	LastActiveAt    time.Time `json:"last_active_at,omitempty"`
}

// BranchSessionConfig is the request body for POST /sessions/:id/branch.
type BranchSessionConfig struct {
	// Persona for the new session. Empty keeps the parent's persona.
	Persona string `json:"persona,omitempty"`
	// Model override for the new session (stored in llm_overrides). Empty keeps parent's.
	Model string `json:"model,omitempty"`
	// BranchPoint is the message seq index to fork at (inclusive).
	// -1 or omitted means fork at the current end of the conversation.
	BranchPoint int `json:"branch_point,omitempty"`
}

// BranchSessionResponse is returned by POST /sessions/:id/branch.
type BranchSessionResponse struct {
	SessionID   string `json:"session_id"`
	BranchPoint int    `json:"branch_point"`
}

// CreateSessionResponse is returned by POST /sessions.
type CreateSessionResponse struct {
	SessionID string `json:"session_id"`
}

// CompactResponse is returned by POST /sessions/:id/compact.
type CompactResponse struct {
	MessagesBefore int `json:"messages_before"`
	MessagesAfter  int `json:"messages_after"`
	TokensBefore   int `json:"tokens_before"`
	TokensAfter    int `json:"tokens_after"`
}

// TokensResponse is returned by GET /sessions/:id/tokens.
type TokensResponse struct {
	TotalTokens  int            `json:"total_tokens"`
	TotalMessages int           `json:"total_messages"`
	ByRole       map[string]int `json:"by_role,omitempty"`
}

// LLMKeyHeader carries the per-user LLM key on the WebSocket connect to
// /sessions/:id/ws. agentd does not store the key, so webd sends it again on
// every connect; agentd attaches it to the session when the caller owns it.
// This restores the key after an agentd restart.
const LLMKeyHeader = "X-Stoa-LLM-Key"
