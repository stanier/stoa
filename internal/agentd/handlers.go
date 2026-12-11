package agentd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/stanier/stoa/internal/agentdb"
	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/app"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/compaction"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/logging"
	"github.com/stanier/stoa/internal/mcp"
	"github.com/stanier/stoa/internal/permissions"
	"golang.org/x/net/websocket"

	"github.com/google/uuid"
)

// handleCreateSession handles POST /sessions.
// Body (optional JSON): { "persona": "coder" }
// Response: { "session_id": "<uuid>" }
func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req agentproto.SessionConfig
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request: invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
	}

	// The session's owner comes from the authenticated caller, not the request
	// body. Only service accounts (bridges acting for a user) may name the owner.
	if callerID, ok := UserIDFromContext(r.Context()); ok && !IsServiceFromContext(r.Context()) {
		if req.UserID != "" && req.UserID != callerID {
			http.Error(w, "forbidden: user_id does not match the authenticated user", http.StatusForbidden)
			return
		}
		req.UserID = callerID
	}

	if req.MaxSteps < 0 || req.MaxSteps > s.maxStepsLimit() {
		http.Error(w, fmt.Sprintf("bad request: max_steps must be between 0 and %d", s.maxStepsLimit()), http.StatusBadRequest)
		return
	}

	sessionID := uuid.New().String()
	sess := newSession(sessionID, req.Persona, req.Source, req.UserID, req.LLMKey, req.AllowedTools)
	sess.maxSteps = req.MaxSteps
	sess.workDirty = req.MaxSteps != 0
	sess.toolsLocked = len(req.AllowedTools) > 0 && IsServiceFromContext(r.Context())
	sess.tracer = app.SetupTracer(s.cfg, sessionID)

	// Build the initial LLM context (system prompt + tools). A persona that
	// names a published agent in the registry uses that agent's tools, still
	// narrowed by the session's allowed_tools.
	sess.llmCtx = s.sessionLLMContext(r.Context(), req.Persona, req.AllowedTools)

	// Register list_tools as a per-session tool so the LLM can discover
	// available tools on demand rather than receiving the full list up front.
	sess.perSessionTools["list_tools"] = newListToolsTool(&sess.mu, &sess.llmCtx)

	// Prepend the system message to the conversation history.
	if sess.llmCtx.SystemPrompt != "" {
		sess.messages = append(sess.messages, systemMessage(sess.llmCtx.SystemPrompt))
	}

	s.mu.Lock()
	s.sessions[sessionID] = sess
	s.mu.Unlock()

	// Persist to DB if configured.
	if s.agentDB != nil {
		if err := s.agentDB.CreateSession(r.Context(), sessionID, req.UserID, req.Persona, req.Source,
			agentdb.ToolLimits{AllowedTools: req.AllowedTools, Locked: sess.toolsLocked}); err != nil {
			logging.Warnf("agentd: db: create session %s: %v", sessionID, err)
		}
		s.persistWork(r.Context(), sess)
	}
	// Write the session file now too, so a session that is created but not
	// used before a restart still exists afterwards (the DB path above
	// already saves it on create).
	if s.cfg != nil && s.cfg.Agentd.SessionDir != "" {
		if err := saveSession(s.cfg.Agentd.SessionDir, sess); err != nil {
			logging.Warnf("agentd: persist new session %s: %v", sessionID, err)
		}
	}

	logging.Infof("agentd: created session %s (persona=%q, source=%q, user=%q)", sessionID, req.Persona, req.Source, req.UserID)
	s.metrics.sessionsCreated.WithLabelValues(req.Source, req.Persona).Inc()
	s.metrics.activeSessions.WithLabelValues(req.Source).Inc()
	s.runPostCreate(r.Context(), sessionID, req.UserID, req.Source)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(agentproto.CreateSessionResponse{SessionID: sessionID})
}

// handleClearSession handles POST /sessions/:id/clear.
// It resets the conversation history while keeping the system prompt.
func (s *Server) handleClearSession(w http.ResponseWriter, r *http.Request, sess *Session) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// History rewrites wait for no turn: one running now would append to
	// the old history, and its messages would be lost.
	if !sess.tryTurn() {
		http.Error(w, errTurnRunning.Error(), http.StatusConflict)
		return
	}
	defer sess.endTurn()

	sess.mu.Lock()
	// Keep only the leading system message (contains the system prompt + tool list).
	var kept []chat.Message
	for _, msg := range sess.messages {
		if msg.Role == "system" {
			kept = append(kept, msg)
			break
		}
	}
	// persistSession below then replaces the stored history, so the old
	// messages don't bleed back on restore.
	sess.replaceHistoryLocked(kept)
	resetWork(sess)            // a cleared conversation starts a fresh task list
	sess.mu.Unlock()

	logging.Infof("agentd: session %s cleared", sess.id)

	s.persistSession(sess)
	userID, _ := UserIDFromContext(r.Context())
	s.runPostClear(r.Context(), sess.id, userID)

	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteSession handles DELETE /sessions/:id.
// Removes the session from memory and, if configured, from the database.
func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	// Ownership check before deletion, whether the session is in memory or
	// only in the database (evicted or not yet recovered).
	s.mu.RLock()
	sess, exists := s.sessions[sessionID]
	s.mu.RUnlock()
	if exists {
		sess.mu.Lock()
		owner := sess.userID
		sess.mu.Unlock()
		if !callerMayAccess(r.Context(), owner) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	} else if s.agentDB != nil {
		ds, err := s.agentDB.GetSession(r.Context(), sessionID)
		if err != nil {
			logging.Errorf("agentd: db: get session %s for delete: %v", sessionID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if ds == nil {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		if !callerMayAccess(r.Context(), ds.UserID) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}

	s.mu.Lock()
	existing, ok := s.sessions[sessionID]
	if ok {
		delete(s.sessions, sessionID)
	}
	s.mu.Unlock()
	if ok {
		existing.mu.Lock()
		src := existing.source
		existing.mu.Unlock()
		s.metrics.activeSessions.WithLabelValues(src).Dec()
		if existing.tracer != nil {
			_ = existing.tracer.Close() // one open file per deleted session otherwise
		}
	}

	// Remove from DB even if not in memory (may have been evicted).
	if s.agentDB != nil {
		if err := s.agentDB.DeleteSession(r.Context(), sessionID); err != nil {
			logging.Warnf("agentd: db: delete session %s: %v", sessionID, err)
		}
	}

	if !ok && s.agentDB == nil {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	logging.Infof("agentd: deleted session %s", sessionID)
	userID, _ := UserIDFromContext(r.Context())
	s.runPostDelete(r.Context(), sessionID, userID)
	w.WriteHeader(http.StatusNoContent)
}

// dbSessionInfos lists sessions from Postgres (all of them when userID is
// empty), matching q when it is set, with the live title and message count of
// sessions in memory. Sessions not in memory (never opened since start-up, or
// dropped by the idle sweep) take their message count from the DB.
func (s *Server) dbSessionInfos(ctx context.Context, userID, q string) ([]agentproto.SessionInfo, error) {
	var (
		dbSessions []agentdb.Session
		err        error
	)
	if q != "" {
		dbSessions, err = s.agentDB.SearchSessions(ctx, userID, q)
	} else {
		dbSessions, err = s.agentDB.ListSessions(ctx, userID)
	}
	if err != nil {
		return nil, err
	}

	var notLoaded []string
	s.mu.RLock()
	for _, ds := range dbSessions {
		if _, ok := s.sessions[ds.ID]; !ok {
			notLoaded = append(notLoaded, ds.ID)
		}
	}
	s.mu.RUnlock()
	storedCounts, err := s.agentDB.MessageCounts(ctx, notLoaded)
	if err != nil {
		logging.Warnf("agentd: db: message counts: %v", err)
	}

	infos := make([]agentproto.SessionInfo, 0, len(dbSessions))
	for _, ds := range dbSessions {
		msgCount := storedCounts[ds.ID]
		title := ds.Title
		s.mu.RLock()
		if sess, ok := s.sessions[ds.ID]; ok {
			sess.mu.Lock()
			msgCount = nonSystemCount(sess.messages)
			if sess.title != "" {
				title = sess.title
			}
			sess.mu.Unlock()
		}
		s.mu.RUnlock()
		infos = append(infos, agentproto.SessionInfo{
			ID:           ds.ID,
			UserID:       ds.UserID,
			Persona:      ds.Persona,
			Source:       ds.Source,
			Title:        title,
			ProjectID:    ds.ProjectID,
			CreatedAt:    ds.CreatedAt.UTC().Truncate(time.Second),
			LastActiveAt: ds.LastActiveAt.UTC().Truncate(time.Second),
			MessageCount: msgCount,
		})
	}
	return infos, nil
}

// handleListSessions handles GET /sessions.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	// Determine which user is asking. Service accounts see all sessions;
	// regular users only see their own.
	requesterID, _ := UserIDFromContext(r.Context())
	isService := IsServiceFromContext(r.Context())

	filterUserID := requesterID
	if isService {
		filterUserID = "" // empty = no filter
	}

	// When DB is configured, query it for the authoritative list (includes
	// message counts and last_active_at from all historical sessions).
	if s.agentDB != nil {
		infos, err := s.dbSessionInfos(r.Context(), filterUserID, r.URL.Query().Get("q"))
		if err != nil {
			logging.Warnf("agentd: db: list sessions: %v", err)
		} else {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(infos)
			return
		}
	}

	// Fallback: in-memory list, filtered by user.
	s.mu.RLock()
	sessions := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		// Only list sessions the caller may open.
		if !callerMayAccess(r.Context(), sess.userID) {
			continue
		}
		sessions = append(sessions, sess)
	}
	s.mu.RUnlock()

	infos := make([]agentproto.SessionInfo, 0, len(sessions))
	for _, sess := range sessions {
		sess.mu.Lock()
		infos = append(infos, agentproto.SessionInfo{
			ID:           sess.id,
			UserID:       sess.userID,
			Persona:      sess.persona,
			Source:       sess.source,
			Title:        sess.title,
			CreatedAt:    sess.createdAt.UTC().Truncate(time.Second),
			MessageCount: len(sess.messages),
		})
		sess.mu.Unlock()
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(infos)
}

// handleCompactSession handles POST /sessions/:id/compact.
// It runs manual compaction on the session's conversation history using the configured strategy.
func (s *Server) handleCompactSession(w http.ResponseWriter, r *http.Request, sess *Session) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// History rewrites wait for no turn: one running now would append to
	// the old history, and its messages would be lost.
	if !sess.tryTurn() {
		http.Error(w, errTurnRunning.Error(), http.StatusConflict)
		return
	}
	defer sess.endTurn()

	if !s.cfg.Compaction.Enabled {
		http.Error(w, "compaction is not enabled", http.StatusBadRequest)
		return
	}

	// TODO: Replace with server-returned token counts once the LLM client propagates
	// usage statistics (input_tokens / output_tokens) from API responses.
	tokenCounter := compaction.NewCharEstimateCounter()

	sess.mu.Lock()
	msgsBefore := make([]chat.Message, len(sess.messages))
	copy(msgsBefore, sess.messages)
	sess.mu.Unlock()

	if len(msgsBefore) <= s.cfg.Compaction.KeepRecent {
		http.Error(w, fmt.Sprintf("too few messages to compact (have %d, need more than %d)",
			len(msgsBefore), s.cfg.Compaction.KeepRecent), http.StatusBadRequest)
		return
	}

	tokensBefore, _ := tokenCounter.CountMessages(msgsBefore)

	var strategy compaction.Strategy
	switch s.cfg.Compaction.Strategy {
	case "importance":
		strategy = compaction.NewImportanceBasedStrategy(s.cfg.Compaction.KeepRecent)
	default:
		strategy = compaction.NewSlidingWindowStrategy(s.cfg.Compaction.KeepRecent)
	}

	compactor := compaction.NewDefaultCompactor(
		s.llmClient,
		tokenCounter,
		strategy,
		s.cfg.Compaction.MaxTokens,
		s.cfg.Compaction.CompactThreshold,
	)

	newMessages, err := compactor.Compact(r.Context(), msgsBefore)
	if err != nil {
		http.Error(w, fmt.Sprintf("compaction failed: %v", err), http.StatusInternalServerError)
		return
	}
	newMessages = append(newMessages, chat.NewSummaryMessage(compactedManualMarker))

	tokensAfter, _ := tokenCounter.CountMessages(newMessages)

	sess.mu.Lock()
	sess.replaceHistoryLocked(newMessages)
	markCompacted(sess)
	sess.mu.Unlock()

	logging.Infof("agentd: session %s compacted (%d→%d messages, %d→%d tokens)",
		sess.id, len(msgsBefore), len(newMessages), tokensBefore, tokensAfter)
	s.metrics.compactionsTotal.WithLabelValues("manual").Inc()

	s.persistSession(sess)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(agentproto.CompactResponse{
		MessagesBefore: len(msgsBefore),
		MessagesAfter:  len(newMessages),
		TokensBefore:   tokensBefore,
		TokensAfter:    tokensAfter,
	})
}

// maybeAutoCompact checks whether the session has exceeded the compaction
// threshold and, if so, compacts it in-place. currentTokens should be the
// total (input+output) so it matches what is shown to users via !tokens.
// Falls back to a char estimate when currentTokens is 0. Safe to call with a
// nil sendEvent (skips the event).
func (s *Server) maybeAutoCompact(ctx context.Context, sess *Session, currentTokens int, sendEvent func(agentproto.Event)) {
	if !s.cfg.Compaction.Enabled {
		return
	}

	// Use real token count when available, otherwise char estimate.
	tokenCount := currentTokens
	if tokenCount == 0 {
		sess.mu.Lock()
		msgs := make([]chat.Message, len(sess.messages))
		copy(msgs, sess.messages)
		sess.mu.Unlock()
		tokenCount, _ = compaction.NewCharEstimateCounter().CountMessages(msgs)
	}

	if tokenCount <= s.cfg.Compaction.CompactThreshold {
		return
	}

	sess.mu.Lock()
	msgsBefore := make([]chat.Message, len(sess.messages))
	copy(msgsBefore, sess.messages)
	sess.mu.Unlock()

	if len(msgsBefore) <= s.cfg.Compaction.KeepRecent {
		return
	}

	logging.Infof("agentd: auto-compacting session %s (%d tokens > threshold %d)",
		sess.id, tokenCount, s.cfg.Compaction.CompactThreshold)
	s.metrics.compactionsTotal.WithLabelValues("auto").Inc()

	var strategy compaction.Strategy
	switch s.cfg.Compaction.Strategy {
	case "importance":
		strategy = compaction.NewImportanceBasedStrategy(s.cfg.Compaction.KeepRecent)
	default:
		strategy = compaction.NewSlidingWindowStrategy(s.cfg.Compaction.KeepRecent)
	}

	compactor := compaction.NewDefaultCompactor(
		s.llmClient,
		compaction.NewCharEstimateCounter(),
		strategy,
		s.cfg.Compaction.MaxTokens,
		s.cfg.Compaction.CompactThreshold,
	)

	newMessages, err := compactor.Compact(ctx, msgsBefore)
	if err != nil {
		logging.Errorf("agentd: auto-compaction failed for session %s: %v", sess.id, err)
		return
	}
	newMessages = append(newMessages, chat.NewSummaryMessage(compactedAutoMarker))

	// Estimate tokens in the compacted context so !tokens reflects the new size.
	// This is a char estimate; it will be replaced by real API counts on the next turn.
	estimatedTokens, _ := compaction.NewCharEstimateCounter().CountMessages(newMessages)

	sess.mu.Lock()
	sess.replaceHistoryLocked(newMessages)
	sess.lastInputTokens = estimatedTokens
	markCompacted(sess)
	sess.mu.Unlock()

	logging.Infof("agentd: session %s auto-compacted (%d→%d messages)",
		sess.id, len(msgsBefore), len(newMessages))

	if sendEvent != nil {
		sendEvent(agentproto.Event{
			Type:       agentproto.EventTypeCompaction,
			Compaction: compactionDetails(msgsBefore, newMessages),
		})
	}

	sess.mu.Lock()
	userID := sess.userID
	sess.mu.Unlock()
	s.runPostCompact(ctx, sess.id, userID, tokenCount, estimatedTokens)
}

// handleGetTokens handles GET /sessions/:id/tokens.
// It returns token counts for the session's current conversation history.
func (s *Server) handleGetTokens(w http.ResponseWriter, r *http.Request, sess *Session) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sess.mu.Lock()
	msgs := make([]chat.Message, len(sess.messages))
	copy(msgs, sess.messages)
	realInput := sess.lastInputTokens
	realOutput := sess.totalOutputTokens
	sess.mu.Unlock()

	var total int
	byRole := make(map[string]int)

	if realInput > 0 || realOutput > 0 {
		// Real API total: lastInputTokens already includes system prompt + tool schemas.
		// Use char estimate for per-role breakdown (approximate proportions only).
		total = realInput + realOutput
		byRole["input"] = realInput
		byRole["output"] = realOutput
		tokenCounter := compaction.NewCharEstimateCounter()
		for _, msg := range msgs {
			count, _ := tokenCounter.Count(msg.Content)
			byRole[string(msg.Role)] += count
		}
	} else {
		// Fall back to char estimate before first turn completes.
		tokenCounter := compaction.NewCharEstimateCounter()
		total, _ = tokenCounter.CountMessages(msgs)
		for _, msg := range msgs {
			count, _ := tokenCounter.Count(msg.Content)
			byRole[string(msg.Role)] += count
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(agentproto.TokensResponse{
		TotalTokens:   total,
		TotalMessages: len(msgs),
		ByRole:        byRole,
	})
}

// handleGetMessages handles GET /sessions/:id/messages.
// It returns the conversation history for a session, excluding system messages.
func (s *Server) handleGetMessages(w http.ResponseWriter, r *http.Request, sess *Session) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sess.mu.Lock()
	msgs := make([]chat.Message, 0, len(sess.messages))
	for _, m := range sess.messages {
		if m.Role != "system" {
			msgs = append(msgs, m)
		}
	}
	sess.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(msgs)
}

// handleRestoreMessages handles POST /sessions/:id/restore.
// It replaces the session's non-system conversation history with the provided messages.
func (s *Server) handleRestoreMessages(w http.ResponseWriter, r *http.Request, sess *Session) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// History rewrites wait for no turn: one running now would append to
	// the old history, and its messages would be lost.
	if !sess.tryTurn() {
		http.Error(w, errTurnRunning.Error(), http.StatusConflict)
		return
	}
	defer sess.endTurn()

	var msgs []chat.Message
	if err := json.NewDecoder(r.Body).Decode(&msgs); err != nil {
		// Drain the body so the connection can be reused.
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}

	sess.mu.Lock()
	// Keep only the leading system message, then append the restored messages.
	var kept []chat.Message
	for _, m := range sess.messages {
		if m.Role == "system" {
			kept = append(kept, m)
			break
		}
	}
	sess.replaceHistoryLocked(append(kept, msgs...))
	sess.mu.Unlock()
	s.persistSession(sess)

	logging.Infof("agentd: session %s restored (%d messages)", sess.id, len(msgs))
	w.WriteHeader(http.StatusNoContent)
}

// handleStream upgrades the HTTP connection to a WebSocket for session streaming.
// It uses golang.org/x/net/websocket which is already a project dependency.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request, sess *Session) {
	token := bearerToken(r)
	s.reattachLLMKey(r, sess)
	wsHandler := websocket.Handler(func(ws *websocket.Conn) {
		s.serveWebSocket(ws, sess, token)
	})
	wsHandler.ServeHTTP(w, r)
}

// reattachLLMKey takes the per-user LLM key that webd sends on each connect
// and attaches it to the session. The key is never stored, so this is how a
// session gets it back after an agentd restart. Only the session's owner may
// set it, so nobody can attach their key (and quota) to someone else's chat.
func (s *Server) reattachLLMKey(r *http.Request, sess *Session) {
	key := r.Header.Get(agentproto.LLMKeyHeader)
	if key == "" {
		return
	}
	callerID, ok := UserIDFromContext(r.Context())
	if !ok || callerID == "" || IsServiceFromContext(r.Context()) {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.userID == callerID {
		sess.llmKey = key
	}
}

// wsWriter wraps a websocket.Conn with a mutex so concurrent goroutines can
// safely call send. (x/net/websocket does not guarantee concurrent writes.)
type wsWriter struct {
	ws     *websocket.Conn
	mu     sync.Mutex
	broken bool // a send failed; the connection is gone
}

// send serialises ev as JSON and writes it to the WebSocket.
//
// A turn can outlive its connection (it keeps running so its result is saved).
// After the first failed send the writer drops events quietly, instead of
// encoding and logging a warning for every streamed chunk.
func (w *wsWriter) send(ev agentproto.Event) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.broken {
		return
	}
	data, err := json.Marshal(ev)
	if err != nil {
		logging.Warnf("agentd: failed to marshal event: %v", err)
		return
	}
	if err := websocket.Message.Send(w.ws, string(data)); err != nil {
		w.broken = true
		logging.Warnf("agentd: WS send error, dropping further events on this connection: %v", err)
	}
}

// serveWebSocket is the core WebSocket session handler.
//
// Goroutine layout:
//  1. tokenRecheck goroutine – periodically re-validates the Bearer token against
//     authd and closes the connection if the token has been revoked or expired.
//  2. permForwarder goroutine – drains sess.permRequestChan and sess.permMentionChan,
//     forwards events to the client via wsWriter.
//  3. read loop (current goroutine) – processes ClientMessage JSON from the client.
//     "send_message" messages trigger a new goroutine running the agentic loop.
//     "perm_response" messages are delivered to sess.permPending channels.
//
// A semaphore (agentSem) ensures at most one agentic loop runs per session at a time.
func (s *Server) serveWebSocket(ws *websocket.Conn, sess *Session, token string) {
	logging.Infof("agentd: WS connected for session %s", sess.id)
	s.metrics.activeWSConns.Inc()
	defer func() {
		logging.Infof("agentd: WS disconnected for session %s", sess.id)
		s.metrics.activeWSConns.Dec()
		ws.Close()
	}()

	// done is closed when the read loop exits (connection closes).
	done := make(chan struct{})
	defer close(done)

	// Periodically re-validate the token so that revoked sessions are closed
	// promptly rather than running until the WebSocket is torn down naturally.
	if s.authdClient != nil && token != "" {
		go func() {
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					if _, err := s.authdClient.Verify(context.Background(), token); err != nil {
						logging.Infof("agentd: WS token revoked or expired for session %s, closing connection", sess.id)
						ws.Close()
						return
					}
				}
			}
		}()
	}

	writer := &wsWriter{ws: ws}
	sendEvent := func(ev agentproto.Event) {
		if err := s.runPreSend(context.Background(), sess.id, &ev); err != nil {
			return
		}
		writer.send(ev)
	}

	// Wire per-session tool implementations (spawn_agent, message_agent, etc.).
	registerSubAgentTools(s, sess, sendEvent)

	// agentSem prevents overlapping agentic loop invocations for this session,
	// across all of its connections.
	agentSem := sess.turnSem

	// agentResultForwarder: drains sub-agent results from sess.resultQueue, emits
	// an AgentCompleted event, injects the result as a user message, then re-runs
	// the parent agentic loop (acquiring agentSem to serialize with the read loop).
	go func() {
		for {
			select {
			case <-done:
				cancelAllSubAgents(sess)
				return
			case result, ok := <-sess.resultQueue:
				if !ok {
					return
				}
				// Emit observability event.
				sendEvent(agentproto.Event{
					Type: agentproto.EventTypeAgentCompleted,
					AgentCompleted: &agentproto.AgentCompletedEvent{
						AgentID: result.agentID,
						IsError: result.isError,
						Result:  result.content,
					},
				})
				// Acquire semaphore — block until parent loop is idle.
				select {
				case agentSem <- struct{}{}:
				case <-done:
					cancelAllSubAgents(sess)
					return
				}
				go func(r subAgentResult) {
					// Free the slot before "done" so a client that sends its next
					// message as soon as it sees "done" is not told to wait.
					release := releaseOnce(agentSem)
					defer release()
					sess.mu.Lock()
					sess.messages = append(sess.messages, chat.NewUserMessage(
						s.formatSubAgentResult(r),
					))
					sess.mu.Unlock()
					ctx, cancel := context.WithTimeout(context.Background(), s.turnTimeout())
					defer cancel()
					finalContent, finalThinking, inputTokens, outputTokens, err := runAgenticLoop(ctx, s, sess, sendEvent)
					sess.mu.Lock()
					sess.totalOutputTokens += outputTokens
					sess.mu.Unlock()
					if err = turnError(sess, err); err != nil {
						sendEvent(agentproto.Event{
							Type:  agentproto.EventTypeError,
							Error: &agentproto.ErrorEvent{Message: err.Error()},
						})
					}
					release()
					sendEvent(agentproto.Event{
						Type: agentproto.EventTypeDone,
						Done: &agentproto.DoneEvent{
							FullContent:  finalContent,
							FullThinking: finalThinking,
							InputTokens:  inputTokens,
							OutputTokens: outputTokens,
						},
					})
				}(result)
			}
		}
	}()

	// permForwarder: receives this session's permission requests and mentions
	// from s.permRouter (which reads the global MCP permission channels and
	// routes by session ID) and forwards them to this client.
	var permReqChan <-chan *permissions.PermissionRequest
	var permMentionChan <-chan *permissions.PermissionMention
	if s.permRouter != nil {
		sub, unsubscribe := s.permRouter.subscribe(sess.id)
		defer unsubscribe()
		permReqChan = sub.reqs
		permMentionChan = sub.mentions
	}

	go func() {
		for {
			select {
			case <-done:
				// Connection closed — deny any pending permissions to unblock agentic loops.
				sess.mu.Lock()
				for id, ch := range sess.permPending {
					select {
					case ch <- false:
					default:
					}
					delete(sess.permPending, id)
				}
				sess.mu.Unlock()
				return

			case req, ok := <-permReqChan:
				if !ok {
					return
				}
				// Register a response channel BEFORE notifying the client so that
				// a fast perm_response can't race ahead of registration.
				respCh := make(chan bool, 1)
				sess.mu.Lock()
				sess.permPending[req.ID] = respCh
				sess.mu.Unlock()

				logging.Infof("agentd: permission request for %q (rank=%d, session %s)", req.ToolName, req.Rank, sess.id)

				// Notify the client.
				var paramsRaw json.RawMessage
				if len(req.Parameters) > 0 {
					if b, err := json.Marshal(req.Parameters); err == nil {
						paramsRaw = b
					}
				}
				sendEvent(agentproto.Event{
					Type: agentproto.EventTypePermRequest,
					PermRequest: &agentproto.PermRequestEvent{
						RequestID:   req.ID,
						ToolName:    req.ToolName,
						Description: req.Description,
						Params:      paramsRaw,
						Rank:        int(req.Rank),
					},
				})

				// Wire the response: when the client sends perm_response, the read
				// loop writes approved/denied to respCh. Forward that decision to
				// the PermissionRequest's ResponseChan so the blocked tool continues.
				go func(id string, respChan chan permissions.PermissionResponse) {
					select {
					case approved, ok := <-respCh:
						if ok {
							select {
							case respChan <- permissions.PermissionResponse{Approved: approved}:
							default:
								logging.Warnf("agentd: permission response channel full, dropping response (approved=%v)", approved)
							}
						}
					case <-done:
						select {
						case respChan <- permissions.PermissionResponse{Approved: false}:
						default:
						}
					}
				}(req.ID, req.ResponseChan)

			case mention, ok := <-permMentionChan:
				if !ok {
					return
				}
				sendEvent(agentproto.Event{
					Type: agentproto.EventTypePermMention,
					PermMention: &agentproto.PermMentionEvent{
						ToolName:    mention.ToolName,
						Description: mention.Message,
					},
				})
			}
		}
	}()

	// Read loop: process frames from the client.
	for {
		var raw string
		if err := websocket.Message.Receive(ws, &raw); err != nil {
			// Connection closed or read error.
			return
		}

		var msg agentproto.ClientMessage
		if err := json.Unmarshal([]byte(raw), &msg); err != nil {
			logging.Warnf("agentd: bad client message: %v", err)
			continue
		}

		switch msg.Type {
		case agentproto.MessageTypeSendMessage:
			if msg.SendMessage == nil {
				continue
			}
			turn := userTurnFromPayload(msg.SendMessage)
			if turn.empty() {
				continue
			}

			// Acquire the semaphore (non-blocking). Reject if previous loop is still running.
			select {
			case agentSem <- struct{}{}:
			default:
				sendEvent(agentproto.Event{
					Type:  agentproto.EventTypeError,
					Error: &agentproto.ErrorEvent{Message: "a message is already being processed; please wait"},
				})
				continue
			}

			// Run the agentic loop in a goroutine so the read loop can still
			// process "perm_response" messages while the loop is executing.
			go func() {
				// Free the slot before "done" so a client that sends its next
				// message as soon as it sees "done" is not told to wait.
				release := releaseOnce(agentSem)
				defer release()
				finalContent, finalThinking, inputTokens, outputTokens, err := handleMessage(s, sess, turn, sendEvent)
				sess.mu.Lock()
				sess.totalOutputTokens += outputTokens
				sess.mu.Unlock()
				if err = turnError(sess, err); err != nil {
					sendEvent(agentproto.Event{
						Type:  agentproto.EventTypeError,
						Error: &agentproto.ErrorEvent{Message: err.Error()},
					})
				}
				release()
				sendEvent(agentproto.Event{
					Type: agentproto.EventTypeDone,
					Done: &agentproto.DoneEvent{
						FullContent:  finalContent,
						FullThinking: finalThinking,
						InputTokens:  inputTokens,
						OutputTokens: outputTokens,
					},
				})
			}()

		case agentproto.MessageTypeContinue:
			// Resume a turn that stopped at its step budget (or ended before
			// the model replied). Same one-turn-at-a-time rule as send_message.
			select {
			case agentSem <- struct{}{}:
			default:
				sendEvent(agentproto.Event{
					Type:  agentproto.EventTypeError,
					Error: &agentproto.ErrorEvent{Message: "a message is already being processed; please wait"},
				})
				continue
			}
			go func() {
				// Free the slot before "done" so a client that sends its next
				// message as soon as it sees "done" is not told to wait.
				release := releaseOnce(agentSem)
				defer release()
				finalContent, finalThinking, inputTokens, outputTokens, err := continueTurn(s, sess, sendEvent)
				sess.mu.Lock()
				sess.totalOutputTokens += outputTokens
				sess.mu.Unlock()
				if err = turnError(sess, err); err != nil {
					sendEvent(agentproto.Event{
						Type:  agentproto.EventTypeError,
						Error: &agentproto.ErrorEvent{Message: err.Error()},
					})
				}
				release()
				sendEvent(agentproto.Event{
					Type: agentproto.EventTypeDone,
					Done: &agentproto.DoneEvent{
						FullContent:  finalContent,
						FullThinking: finalThinking,
						InputTokens:  inputTokens,
						OutputTokens: outputTokens,
					},
				})
			}()

		case agentproto.MessageTypeCancel:
			// Stop the running turn; its goroutine reports the cancel.
			if !cancelTurn(sess) {
				logging.Debugf("agentd: cancel with no turn running (session %s)", sess.id)
			}

		case agentproto.MessageTypePermResponse:
			if msg.PermResponse == nil {
				logging.Warnf("agentd: perm_response with nil payload")
				continue
			}
			sess.mu.Lock()
			respCh, ok := sess.permPending[msg.PermResponse.RequestID]
			if ok {
				delete(sess.permPending, msg.PermResponse.RequestID)
			}
			sess.mu.Unlock()

			if ok {
				// Non-blocking: the agentic loop may have already timed out.
				select {
				case respCh <- msg.PermResponse.Approved:
				default:
				}
			} else {
				logging.Warnf("agentd: perm_response for unknown request ID %s", msg.PermResponse.RequestID)
			}

		default:
			logging.Warnf("agentd: unknown client message type: %q", msg.Type)
		}
	}
}

// handleGetUsage handles GET /sessions/usage.
// Returns today's and this month's token usage plus budget limits for the authenticated user.
// When agentDB is nil or userID is empty, returns a graceful "not available" response.
func (s *Server) handleGetUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	userID, _ := UserIDFromContext(r.Context())
	if s.agentDB == nil || userID == "" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "usage tracking not available"})
		return
	}

	summary, err := s.agentDB.GetUsageSummary(r.Context(), userID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(summary)
}

// handleGetModels handles GET /models.
// Returns all models available across all configured providers.
func (s *Server) handleGetModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	type providerInfo struct {
		Name   string   `json:"name"`
		Models []string `json:"models"`
		// Capabilities maps model ID → non-chat capabilities ("voice",
		// "decision"); models with none are left out.
		Capabilities map[string][]string `json:"capabilities,omitempty"`
	}

	var providers []providerInfo
	if s.providerRegistry != nil {
		for _, name := range s.providerRegistry.ProviderNames() {
			var models []string
			caps := map[string][]string{}
			for _, m := range s.providerRegistry.ListAllModels() {
				if m.Provider == name {
					models = append(models, m.ID)
					if len(m.Capabilities) > 0 {
						caps[m.ID] = m.Capabilities
					}
				}
			}
			providers = append(providers, providerInfo{Name: name, Models: models, Capabilities: caps})
		}
	}
	if providers == nil {
		providers = []providerInfo{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"providers": providers})
}

// handleSessionConfig handles GET and PATCH /sessions/:id/config.
// GET returns the current per-session LLM overrides.
// PATCH merges the provided fields into the session overrides.
func (s *Server) handleSessionConfig(w http.ResponseWriter, r *http.Request, sess *Session) {
	switch r.Method {
	case http.MethodGet:
		sess.mu.Lock()
		o := sess.overrides
		sess.mu.Unlock()
		if o == nil {
			o = &llm.Overrides{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(o)

	case http.MethodPatch:
		var patch llm.Overrides
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		sess.mu.Lock()
		if sess.overrides == nil {
			sess.overrides = &llm.Overrides{}
		}
		o := sess.overrides
		if patch.Temperature != nil {
			o.Temperature = patch.Temperature
		}
		if patch.TopP != nil {
			o.TopP = patch.TopP
		}
		if patch.TopK != nil {
			o.TopK = patch.TopK
		}
		if patch.MaxTokens != nil {
			o.MaxTokens = patch.MaxTokens
		}
		if patch.EnableThinking != nil {
			o.EnableThinking = patch.EnableThinking
		}
		if patch.ThinkingBudgetTokens != nil {
			o.ThinkingBudgetTokens = patch.ThinkingBudgetTokens
		}
		if patch.EnableOAIThinking != nil {
			o.EnableOAIThinking = patch.EnableOAIThinking
		}
		if patch.Provider != nil {
			o.Provider = patch.Provider
		}
		if patch.Model != nil {
			o.Model = patch.Model
		}
		sess.mu.Unlock()

		if s.agentDB != nil {
			if data, err := json.Marshal(o); err == nil {
				if err := s.agentDB.UpdateOverrides(r.Context(), sess.id, data); err != nil {
					logging.Warnf("agentd: db: update overrides for %s: %v", sess.id, err)
				}
			}
		}

		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleListTools handles GET /tools.
// Returns the full catalogue of registered tools with name, description, and source.
// Source is "builtin" for built-in tools or "mcp_<servername>" for MCP tools.
func (s *Server) handleListTools(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	type toolInfo struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Source      string `json:"source"`
	}

	allTools := s.skillRegistry.ListTools()
	result := make([]toolInfo, 0, len(allTools))
	for _, t := range allTools {
		source := "builtin"
		if mcpTool, ok := t.(*mcp.MCPToolAdapter); ok {
			source = "mcp_" + mcpTool.ServerName()
		} else if permTool, ok := t.(*mcp.PermissionAwareMCPTool); ok {
			source = "mcp_" + permTool.ServerName()
		}
		result = append(result, toolInfo{
			Name:        t.Name(),
			Description: t.Description(),
			Source:      source,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// handleSessionTools handles GET and PATCH /sessions/:id/tools.
// GET returns the session's current allowed_tools filter.
// PATCH replaces the allowed_tools filter and rebuilds the session's LLM context.
func (s *Server) handleSessionTools(w http.ResponseWriter, r *http.Request, sess *Session) {
	switch r.Method {
	case http.MethodGet:
		sess.mu.Lock()
		allowed := sess.allowedTools
		sess.mu.Unlock()
		if allowed == nil {
			allowed = []string{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"allowed_tools": allowed,
		})

	case http.MethodPatch:
		sess.mu.Lock()
		locked := sess.toolsLocked
		sess.mu.Unlock()
		if locked && !IsServiceFromContext(r.Context()) {
			http.Error(w, "forbidden: tool restrictions for this session were set by a service account", http.StatusForbidden)
			return
		}

		var patch struct {
			AllowedTools []string `json:"allowed_tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}

		sess.mu.Lock()
		sess.allowedTools = patch.AllowedTools
		sess.llmCtx = s.sessionLLMContext(r.Context(), sess.persona, sess.allowedTools)
		// Refresh the per-session list_tools reference so it sees the new context.
		sess.perSessionTools["list_tools"] = newListToolsTool(&sess.mu, &sess.llmCtx)
		limits := agentdb.ToolLimits{AllowedTools: sess.allowedTools, Locked: sess.toolsLocked}
		sess.mu.Unlock()

		// Store the new limits so they survive a restart.
		if s.agentDB != nil {
			if err := s.agentDB.UpdateToolLimits(r.Context(), sess.id, limits); err != nil {
				logging.Warnf("agentd: db: update tool limits for %s: %v", sess.id, err)
			}
		}
		if s.cfg != nil && s.cfg.Agentd.SessionDir != "" {
			if err := saveSession(s.cfg.Agentd.SessionDir, sess); err != nil {
				logging.Warnf("agentd: persist session %s: %v", sess.id, err)
			}
		}

		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

