package agentd

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/app"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/compaction"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/logging"
	"github.com/stanier/stoa/internal/permissions"
)

// LocalClient implements agentproto.Client using an in-process Server.
// No network round-trips: session creation, message routing, and event delivery
// all happen in-memory via Go channels.
type LocalClient struct {
	srv *Server
}

// NewLocalClient creates a LocalClient backed by the given Server.
func NewLocalClient(srv *Server) *LocalClient {
	return &LocalClient{srv: srv}
}

// CreateSession creates a session directly on the embedded server.
func (c *LocalClient) CreateSession(ctx context.Context, cfg agentproto.SessionConfig) (string, error) {
	if cfg.Source == "" {
		cfg.Source = "tui"
	}

	if cfg.MaxSteps < 0 || cfg.MaxSteps > c.srv.maxStepsLimit() {
		return "", fmt.Errorf("max_steps must be between 0 and %d", c.srv.maxStepsLimit())
	}

	sessionID := uuid.New().String()
	sess := newSession(sessionID, cfg.Persona, cfg.Source, cfg.UserID, cfg.LLMKey, cfg.AllowedTools)
	sess.maxSteps = cfg.MaxSteps
	sess.tracer = app.SetupTracer(c.srv.cfg, sessionID)
	sess.llmCtx = app.BuildLLMContext(
		c.srv.cfg,
		c.srv.skillRegistry,
		c.srv.promptReg,
		c.srv.personaReg,
		cfg.Persona,
		cfg.AllowedTools,
		c.srv.agentSkills...,
	)
	sess.perSessionTools["list_tools"] = newListToolsTool(&sess.mu, &sess.llmCtx)
	if sess.llmCtx.SystemPrompt != "" {
		sess.messages = append(sess.messages, systemMessage(sess.llmCtx.SystemPrompt))
	}

	c.srv.mu.Lock()
	c.srv.sessions[sessionID] = sess
	c.srv.mu.Unlock()

	logging.Infof("agentd: local: created session %s (persona=%q)", sessionID, cfg.Persona)
	c.srv.metrics.sessionsCreated.WithLabelValues(cfg.Source, cfg.Persona).Inc()
	c.srv.metrics.activeSessions.WithLabelValues(cfg.Source).Inc()
	c.srv.runPostCreate(ctx, sessionID, cfg.UserID, cfg.Source)

	return sessionID, nil
}

// ListSessions returns the session list: from Postgres when configured, so
// sessions that aren't loaded yet are listed too, otherwise from memory.
func (c *LocalClient) ListSessions(ctx context.Context) ([]agentproto.SessionInfo, error) {
	if c.srv.agentDB != nil {
		infos, err := c.srv.dbSessionInfos(ctx, "", "")
		if err == nil {
			return infos, nil
		}
		logging.Warnf("agentd: local: db: list sessions: %v", err)
	}
	c.srv.mu.RLock()
	sessions := make([]*Session, 0, len(c.srv.sessions))
	for _, sess := range c.srv.sessions {
		sessions = append(sessions, sess)
	}
	c.srv.mu.RUnlock()

	infos := make([]agentproto.SessionInfo, 0, len(sessions))
	for _, sess := range sessions {
		sess.mu.Lock()
		infos = append(infos, agentproto.SessionInfo{
			ID:           sess.id,
			Persona:      sess.persona,
			Source:       sess.source,
			Title:        sess.title,
			CreatedAt:    sess.createdAt.UTC().Truncate(time.Second),
			MessageCount: nonSystemCount(sess.messages),
		})
		sess.mu.Unlock()
	}
	return infos, nil
}

// BranchSession forks an existing session into a new one with an optional new persona/model.
func (c *LocalClient) BranchSession(ctx context.Context, sessionID string, cfg agentproto.BranchSessionConfig) (agentproto.BranchSessionResponse, error) {
	parent, err := c.lookupSession(sessionID)
	if err != nil {
		return agentproto.BranchSessionResponse{}, err
	}

	parent.mu.Lock()
	// Snapshot messages up to the branch point (inclusive).
	// branchPoint 0 (default) means copy everything.
	msgs := make([]chat.Message, len(parent.messages))
	copy(msgs, parent.messages)
	branchPoint := nonSystemCount(parent.messages)
	parentPersona := parent.persona
	parent.mu.Unlock()

	// Trim to requested branch point if specified.
	if cfg.BranchPoint > 0 {
		// Walk messages keeping the system message plus cfg.BranchPoint non-system messages.
		var trimmed []chat.Message
		nonSys := 0
		for _, m := range msgs {
			trimmed = append(trimmed, m)
			if m.Role != "system" {
				nonSys++
				if nonSys >= cfg.BranchPoint {
					break
				}
			}
		}
		msgs = trimmed
		branchPoint = cfg.BranchPoint
	}

	persona := cfg.Persona
	if persona == "" {
		persona = parentPersona
	}

	newID := uuid.New().String()
	newSess := newSession(newID, persona, parent.source, parent.userID, "", nil)
	newSess.tracer = app.SetupTracer(c.srv.cfg, newID)
	newSess.llmCtx = app.BuildLLMContext(
		c.srv.cfg,
		c.srv.skillRegistry,
		c.srv.promptReg,
		c.srv.personaReg,
		persona,
		nil,
		c.srv.agentSkills...,
	)
	newSess.perSessionTools["list_tools"] = newListToolsTool(&newSess.mu, &newSess.llmCtx)

	// Inject the new system prompt, then replay non-system messages from parent.
	if newSess.llmCtx.SystemPrompt != "" {
		newSess.messages = append(newSess.messages, systemMessage(newSess.llmCtx.SystemPrompt))
	}
	for _, m := range msgs {
		if m.Role != "system" {
			newSess.messages = append(newSess.messages, m)
		}
	}

	// Apply model override if requested.
	if cfg.Model != "" {
		newSess.overrides = &llm.Overrides{Model: &cfg.Model}
	}

	c.srv.mu.Lock()
	c.srv.sessions[newID] = newSess
	c.srv.mu.Unlock()

	c.srv.metrics.sessionsCreated.WithLabelValues(newSess.source, persona).Inc()
	c.srv.metrics.activeSessions.WithLabelValues(newSess.source).Inc()
	logging.Infof("agentd: local: branched session %s → %s (persona=%q, branchPoint=%d)", sessionID, newID, persona, branchPoint)

	return agentproto.BranchSessionResponse{SessionID: newID, BranchPoint: branchPoint}, nil
}

// ClearSession resets the conversation history for a session, keeping the system message.
func (c *LocalClient) ClearSession(ctx context.Context, sessionID string) error {
	sess, err := c.lookupSession(sessionID)
	if err != nil {
		return err
	}
	if !sess.tryTurn() {
		return errTurnRunning
	}
	defer sess.endTurn()
	sess.mu.Lock()
	var kept []chat.Message
	for _, m := range sess.messages {
		if m.Role == "system" {
			kept = append(kept, m)
			break
		}
	}
	sess.replaceHistoryLocked(kept)
	resetWork(sess)
	sess.mu.Unlock()
	c.srv.persistSession(sess)
	logging.Infof("agentd: local: session %s cleared", sessionID)
	return nil
}

// CompactSession runs manual compaction on the session's conversation history.
func (c *LocalClient) CompactSession(ctx context.Context, sessionID string) (agentproto.CompactResponse, error) {
	if !c.srv.cfg.Compaction.Enabled {
		return agentproto.CompactResponse{}, fmt.Errorf("compaction is not enabled")
	}

	sess, err := c.lookupSession(sessionID)
	if err != nil {
		return agentproto.CompactResponse{}, err
	}
	if !sess.tryTurn() {
		return agentproto.CompactResponse{}, errTurnRunning
	}
	defer sess.endTurn()

	tokenCounter := compaction.NewCharEstimateCounter()

	sess.mu.Lock()
	msgsBefore := make([]chat.Message, len(sess.messages))
	copy(msgsBefore, sess.messages)
	sess.mu.Unlock()

	if len(msgsBefore) <= c.srv.cfg.Compaction.KeepRecent {
		return agentproto.CompactResponse{}, fmt.Errorf("too few messages to compact (have %d, need more than %d)",
			len(msgsBefore), c.srv.cfg.Compaction.KeepRecent)
	}

	tokensBefore, _ := tokenCounter.CountMessages(msgsBefore)

	var strategy compaction.Strategy
	switch c.srv.cfg.Compaction.Strategy {
	case "importance":
		strategy = compaction.NewImportanceBasedStrategy(c.srv.cfg.Compaction.KeepRecent)
	default:
		strategy = compaction.NewSlidingWindowStrategy(c.srv.cfg.Compaction.KeepRecent)
	}

	compactor := compaction.NewDefaultCompactor(
		c.srv.llmClient,
		tokenCounter,
		strategy,
		c.srv.cfg.Compaction.MaxTokens,
		c.srv.cfg.Compaction.CompactThreshold,
	)

	newMessages, err := compactor.Compact(ctx, msgsBefore)
	if err != nil {
		return agentproto.CompactResponse{}, fmt.Errorf("compaction failed: %w", err)
	}
	newMessages = append(newMessages, chat.NewSummaryMessage(compactedManualMarker))
	tokensAfter, _ := tokenCounter.CountMessages(newMessages)

	sess.mu.Lock()
	sess.replaceHistoryLocked(newMessages)
	markCompacted(sess)
	sess.mu.Unlock()

	c.srv.persistSession(sess)

	return agentproto.CompactResponse{
		MessagesBefore: len(msgsBefore),
		MessagesAfter:  len(newMessages),
		TokensBefore:   tokensBefore,
		TokensAfter:    tokensAfter,
	}, nil
}

// GetTokens returns token counts for the session's current conversation history.
func (c *LocalClient) GetTokens(ctx context.Context, sessionID string) (agentproto.TokensResponse, error) {
	sess, err := c.lookupSession(sessionID)
	if err != nil {
		return agentproto.TokensResponse{}, err
	}

	sess.mu.Lock()
	msgs := make([]chat.Message, len(sess.messages))
	copy(msgs, sess.messages)
	realInput := sess.lastInputTokens
	realOutput := sess.totalOutputTokens
	sess.mu.Unlock()

	tokenCounter := compaction.NewCharEstimateCounter()
	var total int
	byRole := make(map[string]int)

	if realInput > 0 || realOutput > 0 {
		total = realInput + realOutput
		byRole["input"] = realInput
		byRole["output"] = realOutput
		for _, m := range msgs {
			count, _ := tokenCounter.Count(m.Content)
			byRole[string(m.Role)] += count
		}
	} else {
		total, _ = tokenCounter.CountMessages(msgs)
		for _, m := range msgs {
			count, _ := tokenCounter.Count(m.Content)
			byRole[string(m.Role)] += count
		}
	}

	return agentproto.TokensResponse{
		TotalTokens:   total,
		TotalMessages: len(msgs),
		ByRole:        byRole,
	}, nil
}

// GetMessages returns the non-system conversation history for a session.
func (c *LocalClient) GetMessages(ctx context.Context, sessionID string) ([]chat.Message, error) {
	sess, err := c.lookupSession(sessionID)
	if err != nil {
		return nil, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	var msgs []chat.Message
	for _, m := range sess.messages {
		if m.Role != "system" {
			msgs = append(msgs, m)
		}
	}
	return msgs, nil
}

// RestoreMessages replaces the non-system conversation history with the provided messages.
func (c *LocalClient) RestoreMessages(ctx context.Context, sessionID string, messages []chat.Message) error {
	sess, err := c.lookupSession(sessionID)
	if err != nil {
		return err
	}
	if !sess.tryTurn() {
		return errTurnRunning
	}
	defer sess.endTurn()
	sess.mu.Lock()
	var sys []chat.Message
	for _, m := range sess.messages {
		if m.Role == "system" {
			sys = append(sys, m)
		}
	}
	sess.replaceHistoryLocked(append(sys, messages...))
	sess.mu.Unlock()
	c.srv.persistSession(sess)
	return nil
}

// ListSubAgents returns a snapshot of the live sub-agents for a session.
func (c *LocalClient) ListSubAgents(ctx context.Context, sessionID string) ([]agentproto.SubAgentInfo, error) {
	sess, err := c.lookupSession(sessionID)
	if err != nil {
		return nil, err
	}
	sess.mu.Lock()
	result := make([]agentproto.SubAgentInfo, 0, len(sess.subAgents))
	for _, sa := range sess.subAgents {
		result = append(result, agentproto.SubAgentInfo{
			ID:      sa.id,
			Persona: sa.persona,
			Task:    sa.task,
			Status:  string(sa.status),
		})
	}
	sess.mu.Unlock()
	return result, nil
}

// SpawnSubAgent starts a new sub-agent within the session and returns its ID.
func (c *LocalClient) SpawnSubAgent(ctx context.Context, sessionID string, cfg agentproto.SpawnSubAgentConfig) (string, error) {
	sess, err := c.lookupSession(sessionID)
	if err != nil {
		return "", err
	}
	if cfg.Persona == "" {
		cfg.Persona = "default"
	}
	agentID := spawnSubAgentInSession(c.srv, sess, cfg.Persona, cfg.Task)
	return agentID, nil
}

// KillSubAgent cancels a running sub-agent within the session.
func (c *LocalClient) KillSubAgent(ctx context.Context, sessionID, agentID string) error {
	sess, err := c.lookupSession(sessionID)
	if err != nil {
		return err
	}
	if !cancelSubAgentInSession(sess, agentID) {
		return fmt.Errorf("local: sub-agent %s not found or not active", agentID)
	}
	return nil
}

// Connect returns an in-process ClientConn for the given session.
// Starts the goroutines equivalent to serveWebSocket but using Go channels
// instead of network I/O.
func (c *LocalClient) Connect(ctx context.Context, sessionID string) (agentproto.ClientConn, error) {
	sess, err := c.lookupSession(sessionID)
	if err != nil {
		return nil, err
	}
	lc := &localConn{
		events: make(chan agentproto.Event, 64),
		msgs:   make(chan agentproto.ClientMessage, 16),
		done:   make(chan struct{}),
		sess:   sess,
		srv:    c.srv,
	}
	go lc.serve()
	return lc, nil
}

// Close is a no-op; LocalClient holds no persistent network resources.
func (c *LocalClient) Close() error { return nil }

// lookupSession retrieves a session by ID from the server's in-memory map.
func (c *LocalClient) lookupSession(sessionID string) (*Session, error) {
	// With Postgres, sessions load on first use rather than at start-up.
	sess, err := c.srv.acquireSession(context.Background(), sessionID)
	if err != nil {
		return nil, fmt.Errorf("local: session %s: %w", sessionID, err)
	}
	if sess == nil {
		return nil, fmt.Errorf("local: session %s not found", sessionID)
	}
	sess.release()
	return sess, nil
}

// localConn implements agentproto.ClientConn over in-process channels.
// It mirrors the goroutine layout of serveWebSocket without network I/O.
type localConn struct {
	events chan agentproto.Event
	msgs   chan agentproto.ClientMessage
	done   chan struct{}
	sess   *Session
	srv    *Server
}

// Send routes a client message into the in-process connection.
func (l *localConn) Send(msg agentproto.ClientMessage) error {
	select {
	case l.msgs <- msg:
		return nil
	case <-l.done:
		return fmt.Errorf("local: connection closed")
	}
}

// Events returns the server→client event channel.
func (l *localConn) Events() <-chan agentproto.Event { return l.events }

// Close signals the serve goroutine to stop and drains any pending events.
func (l *localConn) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

// serve is the goroutine equivalent of serveWebSocket, using channels instead
// of WebSocket I/O. Goroutine layout mirrors the WebSocket version exactly:
//  1. agentResultForwarder — injects sub-agent results and re-runs the parent loop.
//  2. permForwarder — drains global permission channels and forwards to the client.
//  3. message read loop — processes ClientMessages from the TUI.
func (l *localConn) serve() {
	defer close(l.events)

	sendEvent := func(ev agentproto.Event) {
		if err := l.srv.runPreSend(context.Background(), l.sess.id, &ev); err != nil {
			return
		}
		select {
		case l.events <- ev:
		case <-l.done:
		}
	}

	// Wire per-session tools (spawn_agent, message_agent, etc.).
	registerSubAgentTools(l.srv, l.sess, sendEvent)

	// agentSem: at most one agentic loop running per session at a time,
	// shared with every other connection to the session.
	agentSem := l.sess.turnSem

	// agentResultForwarder: drains sub-agent results from sess.resultQueue, emits
	// an AgentCompleted event, injects the result as a user message, then re-runs
	// the parent agentic loop (acquiring agentSem to serialise with the read loop).
	go func() {
		for {
			select {
			case <-l.done:
				cancelAllSubAgents(l.sess)
				return
			case result, ok := <-l.sess.resultQueue:
				if !ok {
					return
				}
				sendEvent(agentproto.Event{
					Type: agentproto.EventTypeAgentCompleted,
					AgentCompleted: &agentproto.AgentCompletedEvent{
						AgentID: result.agentID,
						IsError: result.isError,
						Result:  result.content,
					},
				})
				select {
				case agentSem <- struct{}{}:
				case <-l.done:
					cancelAllSubAgents(l.sess)
					return
				}
				go func(r subAgentResult) {
					release := releaseOnce(agentSem)
					defer release()
					defer func() {
						if r := recover(); r != nil {
							logging.Errorf("agentd: local: panic in sub-agent result handler: %v", r)
							sendEvent(agentproto.Event{
								Type:  agentproto.EventTypeError,
								Error: &agentproto.ErrorEvent{Message: fmt.Sprintf("internal error: %v", r)},
							})
							sendEvent(agentproto.Event{Type: agentproto.EventTypeDone, Done: &agentproto.DoneEvent{}})
						}
					}()
					l.sess.mu.Lock()
					l.sess.messages = append(l.sess.messages, chat.NewUserMessage(
						l.srv.formatSubAgentResult(r),
					))
					l.sess.mu.Unlock()
					ctx, cancel := context.WithTimeout(context.Background(), l.srv.turnTimeout())
					defer cancel()
					finalContent, finalThinking, inputTokens, outputTokens, err := runAgenticLoop(ctx, l.srv, l.sess, sendEvent)
					l.sess.mu.Lock()
					l.sess.totalOutputTokens += outputTokens
					l.sess.mu.Unlock()
					if err = turnError(l.sess, err); err != nil {
						sendEvent(agentproto.Event{
							Type:  agentproto.EventTypeError,
							Error: &agentproto.ErrorEvent{Message: err.Error()},
						})
					}
					release() // before "done", so the next message is not refused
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

	// permForwarder: receive this session's permission events from the router
	// and forward them to the TUI. Mirrors the WS permForwarder in handlers.go.
	var permReqChan <-chan *permissions.PermissionRequest
	var permMentionChan <-chan *permissions.PermissionMention
	if l.srv.permRouter != nil {
		sub, unsubscribe := l.srv.permRouter.subscribe(l.sess.id)
		defer unsubscribe()
		permReqChan = sub.reqs
		permMentionChan = sub.mentions
	}

	go func() {
		for {
			select {
			case <-l.done:
				// Connection closing — deny any pending permission requests to
				// unblock blocked agentic loops.
				l.sess.mu.Lock()
				for id, ch := range l.sess.permPending {
					select {
					case ch <- false:
					default:
					}
					delete(l.sess.permPending, id)
				}
				l.sess.mu.Unlock()
				return

			case req, ok := <-permReqChan:
				if !ok {
					return
				}
				// Register the response channel BEFORE notifying the client so
				// that a fast perm_response cannot race ahead of registration.
				respCh := make(chan bool, 1)
				l.sess.mu.Lock()
				l.sess.permPending[req.ID] = respCh
				l.sess.mu.Unlock()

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

				go func(id string, respChan chan permissions.PermissionResponse) {
					select {
					case approved, ok := <-respCh:
						if ok {
							select {
							case respChan <- permissions.PermissionResponse{Approved: approved}:
							default:
								logging.Warnf("agentd: local: permission response channel full (approved=%v)", approved)
							}
						}
					case <-l.done:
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

	// runTurn runs one turn in the background, one at a time per session, and
	// always ends it with a done event.
	runTurn := func(turn func() (string, string, int, int, error)) {
		select {
		case agentSem <- struct{}{}:
		default:
			sendEvent(agentproto.Event{
				Type:  agentproto.EventTypeError,
				Error: &agentproto.ErrorEvent{Message: "a message is already being processed; please wait"},
			})
			return
		}

		go func() {
			release := releaseOnce(agentSem)
			defer release()
			defer func() {
				if r := recover(); r != nil {
					logging.Errorf("agentd: local: panic in message handler: %v", r)
					sendEvent(agentproto.Event{
						Type:  agentproto.EventTypeError,
						Error: &agentproto.ErrorEvent{Message: fmt.Sprintf("internal error: %v", r)},
					})
					sendEvent(agentproto.Event{
						Type: agentproto.EventTypeDone,
						Done: &agentproto.DoneEvent{},
					})
				}
			}()
			finalContent, finalThinking, inputTokens, outputTokens, err := turn()
			l.sess.mu.Lock()
			l.sess.totalOutputTokens += outputTokens
			l.sess.mu.Unlock()
			if err = turnError(l.sess, err); err != nil {
				logging.Errorf("agentd: local: turn error (session %s): %v", l.sess.id, err)
				sendEvent(agentproto.Event{
					Type:  agentproto.EventTypeError,
					Error: &agentproto.ErrorEvent{Message: err.Error()},
				})
			}
			release() // before "done", so the next message is not refused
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
	}

	// Message read loop: process ClientMessages from the TUI.
	for {
		select {
		case <-l.done:
			return
		case msg, ok := <-l.msgs:
			if !ok {
				return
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

				runTurn(func() (string, string, int, int, error) {
					logging.Infof("agentd: local: handling message (session %s)", l.sess.id)
					return handleMessage(l.srv, l.sess, turn, sendEvent)
				})

			case agentproto.MessageTypeContinue:
				// Resume a turn that stopped at its step budget.
				runTurn(func() (string, string, int, int, error) {
					logging.Infof("agentd: local: continuing turn (session %s)", l.sess.id)
					return continueTurn(l.srv, l.sess, sendEvent)
				})

			case agentproto.MessageTypeCancel:
				// Stop the running turn; runTurn reports the cancel.
				cancelTurn(l.sess)

			case agentproto.MessageTypePermResponse:
				if msg.PermResponse == nil {
					logging.Warnf("agentd: local: perm_response with nil payload")
					continue
				}
				l.sess.mu.Lock()
				respCh, ok := l.sess.permPending[msg.PermResponse.RequestID]
				if ok {
					delete(l.sess.permPending, msg.PermResponse.RequestID)
				}
				l.sess.mu.Unlock()
				if ok {
					select {
					case respCh <- msg.PermResponse.Approved:
					default:
					}
				} else {
					logging.Warnf("agentd: local: perm_response for unknown request ID %s", msg.PermResponse.RequestID)
				}

			default:
				logging.Warnf("agentd: local: unknown client message type: %q", msg.Type)
			}
		}
	}
}
