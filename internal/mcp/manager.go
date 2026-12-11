package mcp

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/stanier/stoa/internal/config"
	"github.com/stanier/stoa/internal/logging"
	"github.com/stanier/stoa/internal/mcp/transport"
	"github.com/stanier/stoa/internal/skills"
)

// ServerManager manages multiple MCP server connections
type ServerManager struct {
	servers        map[string]*ServerConnection
	proxyAddress   string // HTTP proxy URL for containers with AllowedDomains
	mu             sync.RWMutex
	ctx            context.Context
	cancel         context.CancelFunc
	reconnectChans map[string]chan struct{} // per-server signal channel for reconnect loop

	// discovered is set once DiscoverTools has run. After that, a server
	// whose tools were never listed (it was down at start-up) has them listed
	// when it first connects, and handed to onLateTools.
	discovered  bool
	onLateTools func(server string, tools []skills.Tool)
}

// ServerConnection represents a connection to an MCP server
type ServerConnection struct {
	Config config.MCPServerConfig
	Client *Client
	Tools  []ToolDescription
}

// NewServerManager creates a new server manager
func NewServerManager(mcpCfg config.MCPConfig) *ServerManager {
	ctx, cancel := context.WithCancel(context.Background())
	sm := &ServerManager{
		servers:        make(map[string]*ServerConnection),
		proxyAddress:   mcpCfg.ProxyAddress,
		ctx:            ctx,
		cancel:         cancel,
		reconnectChans: make(map[string]chan struct{}),
	}

	for _, cfg := range mcpCfg.Servers {
		if cfg.Enabled != nil && !*cfg.Enabled {
			continue
		}
		sm.servers[cfg.Name] = &ServerConnection{
			Config: cfg,
		}
		ch := make(chan struct{}, 1)
		sm.reconnectChans[cfg.Name] = ch
		go sm.reconnectLoop(cfg.Name, ch)
	}

	return sm
}

// SetLateToolsHandler sets the function that receives the tools of a server
// that was down during DiscoverTools and connected later. Call it before
// ConnectAll. It is called from the server's reconnect goroutine.
func (sm *ServerManager) SetLateToolsHandler(fn func(server string, tools []skills.Tool)) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.onLateTools = fn
}

// ConnectAll connects to all configured servers in parallel. A server that
// fails keeps being retried in the background with backoff.
func (sm *ServerManager) ConnectAll(ctx context.Context) error {
	sm.mu.RLock()
	configs := make(map[string]config.MCPServerConfig, len(sm.servers))
	for name, conn := range sm.servers {
		configs[name] = conn.Config
	}
	sm.mu.RUnlock()

	type result struct {
		name   string
		client *Client
		err    error
	}
	results := make(chan result, len(configs))
	// Dial without holding sm.mu, so one slow server neither delays the
	// others nor blocks GetServer and tool calls.
	for name, cfg := range configs {
		go func() {
			client, err := sm.dial(ctx, name, cfg)
			results <- result{name, client, err}
		}()
	}

	var errors []error
	for range configs {
		r := <-results
		if r.err != nil {
			logging.Warnf("MCP server %q: connect failed, retrying in the background: %v", r.name, r.err)
			errors = append(errors, fmt.Errorf("%s: %w", r.name, r.err))
			sm.scheduleReconnect(r.name)
			continue
		}
		sm.mu.Lock()
		conn := sm.servers[r.name]
		if sm.ctx.Err() != nil || conn.Client != nil {
			// Closed meanwhile, or the reconnect loop got there first.
			sm.mu.Unlock()
			_ = r.client.Close()
			continue
		}
		conn.Client = r.client
		sm.mu.Unlock()
		logging.Infof("MCP server %q: connected", r.name)
	}

	if len(errors) > 0 {
		return fmt.Errorf("failed to connect to some servers: %v", errors)
	}

	return nil
}

// reconnectDialTimeout bounds one reconnect attempt, so a server that hangs
// during start-up or the handshake can't stall the reconnect loop forever.
const reconnectDialTimeout = 30 * time.Second

// currentClient returns the server's live client, or nil while it is
// disconnected or reconnecting. Tool adapters call it on every Execute, so a
// reconnect takes effect for tools registered before it.
func (sm *ServerManager) currentClient(name string) *Client {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if conn, ok := sm.servers[name]; ok {
		return conn.Client
	}
	return nil
}

// dial starts a transport for cfg, performs the MCP handshake and, when the
// server answers pings, starts the heartbeat. It does not touch sm.servers, so
// it needs no lock.
func (sm *ServerManager) dial(ctx context.Context, name string, srvCfg config.MCPServerConfig) (*Client, error) {
	// Expand ${VAR} references in args and env values using agentd's environment.
	// This lets config.yaml reference env vars (e.g. ${PROMETHEUS_BASE_URL}) that
	// are injected via docker-compose, keeping secrets out of the config file.
	args := expandStringSlice(srvCfg.Args)
	env := expandStringMap(srvCfg.Env)

	// Create transport based on config
	var t transport.Transport
	switch srvCfg.Transport {
	case "stdio":
		t = transport.NewStdioTransport(srvCfg.Command, args, env)
	case "http":
		t = transport.NewHTTPTransport(srvCfg.URL)
	case "docker":
		// Inject proxy env vars for containers on an isolated per-container network.
		// The container has no direct internet route; HTTP/HTTPS goes through squid,
		// which handles DNS resolution itself.  We do NOT override the container's
		// DNS — Docker's embedded resolver (127.0.0.11) must remain active so the
		// container can resolve "stoa-squid" to reach the proxy.
		if srvCfg.ProxySubnet != "" && sm.proxyAddress != "" {
			if env == nil {
				env = make(map[string]string)
			}
			env["HTTP_PROXY"] = sm.proxyAddress
			env["HTTPS_PROXY"] = sm.proxyAddress
			env["NO_PROXY"] = "localhost,127.0.0.1"
		}
		cfg := transport.DockerTransportConfig{
			Image:         srvCfg.Image,
			ContainerName: "stoa-mcp-" + transport.SanitizeContainerName(srvCfg.Name),
			Args:          args,
			Env:           env,
			Volumes:       convertVolumeConfigs(srvCfg.Volumes),
			NetworkMode:   srvCfg.NetworkMode,
			DockerHost:    srvCfg.DockerHost,
		}
		var err error
		t, err = transport.NewDockerTransport(cfg)
		if err != nil {
			return nil, fmt.Errorf("docker transport: %w", err)
		}
	default:
		return nil, fmt.Errorf("unknown transport type: %s", srvCfg.Transport)
	}

	// Create client
	client := NewClient(t)

	// Connect
	if err := client.Connect(ctx); err != nil {
		_ = client.Close() // a failed handshake can leave the transport running
		return nil, fmt.Errorf("failed to connect: %w", err)
	}

	// Probe ping support; only enable heartbeat if server responds
	probeCtx, probeCancel := context.WithTimeout(sm.ctx, 3*time.Second)
	pingErr := client.Ping(probeCtx)
	probeCancel()
	if pingErr != nil {
		logging.Warnf("MCP server %q: ping not supported (%v), heartbeat disabled", name, pingErr)
	} else {
		client.StartHeartbeat(sm.ctx, 30*time.Second, 5*time.Second, func() {
			logging.Warnf("MCP server %q: heartbeat failed, scheduling reconnect", name)
			sm.scheduleReconnect(name)
		})
	}

	return client, nil
}

// scheduleReconnect signals the per-server reconnect loop to start a reconnect attempt.
// It is non-blocking: if a reconnect is already pending, the signal is dropped.
func (sm *ServerManager) scheduleReconnect(name string) {
	ch, ok := sm.reconnectChans[name]
	if !ok {
		return
	}
	select {
	case ch <- struct{}{}:
	default: // reconnect already pending, drop
	}
}

// reconnectLoop runs for the lifetime of the ServerManager, waiting for reconnect
// signals and retrying with exponential backoff. One goroutine per server.
func (sm *ServerManager) reconnectLoop(name string, trigger <-chan struct{}) {
	const maxBackoff = 5 * time.Minute
	for {
		// Wait for a reconnect signal or shutdown.
		select {
		case <-sm.ctx.Done():
			return
		case <-trigger:
		}

		backoff := time.Second
		for {
			select {
			case <-sm.ctx.Done():
				return
			case <-time.After(backoff):
			}

			sm.mu.Lock()
			conn, ok := sm.servers[name]
			var oldClient *Client
			if ok && conn.Client != nil {
				oldClient = conn.Client
				conn.Client = nil
			}
			sm.mu.Unlock()

			if !ok {
				return
			}

			if oldClient != nil {
				_ = oldClient.Close()
			}

			// Dial without holding sm.mu: a slow or hung server must not block
			// discovery or tool calls on the other servers.
			dialCtx, cancel := context.WithTimeout(sm.ctx, reconnectDialTimeout)
			client, err := sm.dial(dialCtx, name, conn.Config)
			cancel()
			if err == nil {
				sm.mu.Lock()
				if sm.ctx.Err() != nil { // CloseAll ran while we were dialling
					sm.mu.Unlock()
					_ = client.Close()
					return
				}
				conn.Client = client
				sm.mu.Unlock()
			}

			if err == nil {
				logging.Infof("MCP server %q: reconnected successfully", name)
				sm.discoverLate(name, conn, client)
				backoff = time.Second // reset for next failure
				break
			}

			logging.Warnf("MCP server %q: reconnect failed (%v), retrying in %v", name, err, backoff*2)
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// discoverLate lists the tools of a server that was down when DiscoverTools
// ran, now that it has connected, and hands them to the late-tools handler.
// Servers whose tools are already registered need nothing: their adapters
// pick up the new client by themselves.
func (sm *ServerManager) discoverLate(name string, conn *ServerConnection, client *Client) {
	sm.mu.RLock()
	pending := sm.discovered && conn.Tools == nil && sm.onLateTools != nil
	handler := sm.onLateTools
	sm.mu.RUnlock()
	if !pending {
		return
	}

	// A healthy server may never reconnect again, so a failed listing is
	// retried here rather than left for the next reconnect.
	var descs []ToolDescription
	for backoff := time.Second; ; backoff = min(backoff*2, 5*time.Minute) {
		ctx, cancel := context.WithTimeout(sm.ctx, reconnectDialTimeout)
		var err error
		descs, err = client.ListTools(ctx)
		cancel()
		if err == nil {
			break
		}
		logging.Warnf("MCP server %q: ListTools after late connect failed (%v), retrying in %v", name, err, backoff)
		select {
		case <-sm.ctx.Done():
			return
		case <-time.After(backoff):
		}
		if sm.currentClient(name) != client {
			return // reconnected meanwhile; that connect lists the tools
		}
	}

	sm.mu.Lock()
	if conn.Tools != nil { // another goroutine registered them meanwhile
		sm.mu.Unlock()
		return
	}
	conn.Tools = descs
	tools := sm.adaptersLocked(conn, descs)
	sm.mu.Unlock()

	logging.Infof("MCP server %q: connected after start-up, registering %d tools", name, len(tools))
	handler(name, tools)
}

// adaptersLocked wraps a server's tool descriptions as skills.Tools that
// always call the server's current client. Caller holds sm.mu.
func (sm *ServerManager) adaptersLocked(conn *ServerConnection, descs []ToolDescription) []skills.Tool {
	serverName := conn.Config.Name
	tools := make([]skills.Tool, 0, len(descs))
	for _, desc := range descs {
		adapter := NewMCPToolAdapter(conn.Client, serverName, desc).
			WithUserID(conn.Config.PassUserID)
		adapter.current = func() *Client { return sm.currentClient(serverName) }
		tools = append(tools, adapter)
	}
	return tools
}

// DiscoverTools discovers tools from all connected servers
func (sm *ServerManager) DiscoverTools(ctx context.Context) ([]skills.Tool, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.discovered = true

	var allTools []skills.Tool

	for _, conn := range sm.servers {
		if conn.Client == nil {
			logging.Warnf("MCP server %q: client is nil, skipping", conn.Config.Name)
			continue
		}
		if !conn.Client.IsConnected() {
			logging.Warnf("MCP server %q: not connected, skipping", conn.Config.Name)
			continue
		}

		// List tools from this server
		tools, err := conn.Client.ListTools(ctx)
		if err != nil {
			logging.Warnf("MCP server %q: ListTools failed: %v", conn.Config.Name, err)
			continue
		}

		logging.Infof("MCP server %q: discovered %d tools", conn.Config.Name, len(tools))
		conn.Tools = tools

		allTools = append(allTools, sm.adaptersLocked(conn, tools)...)
	}

	return allTools, nil
}

// GetServer returns a server connection by name
func (sm *ServerManager) GetServer(name string) (*ServerConnection, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	conn, ok := sm.servers[name]
	return conn, ok
}

// ListServers returns all server connections
func (sm *ServerManager) ListServers() map[string]*ServerConnection {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	result := make(map[string]*ServerConnection, len(sm.servers))
	for k, v := range sm.servers {
		result[k] = v
	}
	return result
}

// CloseAll closes all server connections
func (sm *ServerManager) CloseAll() error {
	sm.cancel() // Stop all heartbeats and reconnect goroutines first
	sm.mu.Lock()
	defer sm.mu.Unlock()

	var errors []error

	for name, conn := range sm.servers {
		if conn.Client != nil {
			if err := conn.Client.Close(); err != nil {
				errors = append(errors, fmt.Errorf("%s: %w", name, err))
			}
		}
	}

	if len(errors) > 0 {
		return fmt.Errorf("failed to close some servers: %v", errors)
	}

	return nil
}

// expandStringSlice returns a new slice with environment variable references
// expanded. Only values that explicitly contain ${VAR} or $VAR syntax are
// expanded; plain strings are returned as-is. This prevents accidental
// expansion of values that happen to contain dollar signs.
func expandStringSlice(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = expandIfNeeded(s)
	}
	return out
}

// expandStringMap returns a new map with environment variable references in
// values expanded. Keys are never expanded.
func expandStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = expandIfNeeded(v)
	}
	return out
}

// expandIfNeeded expands environment variable references only if the string
// contains ${ or $ followed by an identifier character. This limits expansion
// to explicitly-templated values and avoids touching strings that happen to
// contain a bare dollar sign.
func expandIfNeeded(s string) string {
	for i, c := range s {
		if c == '$' && i+1 < len(s) {
			next := s[i+1]
			if next == '{' || (next >= 'A' && next <= 'Z') || (next >= 'a' && next <= 'z') || next == '_' {
				return os.ExpandEnv(s)
			}
		}
	}
	return s
}

// convertVolumeConfigs converts config.VolumeConfig to transport.VolumeConfig
func convertVolumeConfigs(configs []config.VolumeConfig) []transport.VolumeConfig {
	result := make([]transport.VolumeConfig, 0, len(configs))
	for _, cfg := range configs {
		result = append(result, transport.VolumeConfig{
			Type:     cfg.Type,
			Source:   cfg.Source,
			Target:   cfg.Target,
			ReadOnly: cfg.ReadOnly,
		})
	}
	return result
}
