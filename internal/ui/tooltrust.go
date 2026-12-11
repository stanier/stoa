package ui

import "github.com/stanier/stoa/internal/tooltrust"

// toolResultForModel wraps an untrusted tool result for the model, the same
// way agentd does. The id is stable per process because standalone mode
// rebuilds the request from history on every turn.
func (m *Model) toolResultForModel(toolName, content string) string {
	server := ""
	if t, ok := m.skillRegistry.GetTool(toolName); ok {
		if sn, ok := t.(interface{ ServerName() string }); ok {
			server = sn.ServerName()
		}
	}
	if !tooltrust.NewPolicy(m.config).Untrusted(toolName, server) {
		return content
	}
	return tooltrust.WrapStable(toolName, content)
}
