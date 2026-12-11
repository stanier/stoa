package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/stanier/stoa/internal/skills"
)

// MCPToolAdapter adapts an MCP tool to the skills.Tool interface
type MCPToolAdapter struct {
	client      *Client
	serverName  string
	description ToolDescription
	passUserID  bool // send the caller's user ID in each call's _meta

	// current, when set, returns the server's live client. The manager sets it
	// so that tools keep working after a reconnect replaces the client; nil
	// from it means the server is reconnecting.
	current func() *Client
}

// NewMCPToolAdapter creates a new MCP tool adapter
func NewMCPToolAdapter(client *Client, serverName string, desc ToolDescription) *MCPToolAdapter {
	return &MCPToolAdapter{
		client:      client,
		serverName:  serverName,
		description: desc,
	}
}

// WithUserID makes the adapter send the caller's user ID (see WithCallerUser)
// to the server with every call, so the server can keep each user's data
// apart. Turn it on only for servers trusted with the ID.
func (a *MCPToolAdapter) WithUserID(on bool) *MCPToolAdapter {
	a.passUserID = on
	return a
}

// Name returns the tool name
func (a *MCPToolAdapter) Name() string {
	return fmt.Sprintf("mcp_%s_%s", a.serverName, a.description.Name)
}

// ServerName returns the name of the MCP server that provides this tool
func (a *MCPToolAdapter) ServerName() string {
	return a.serverName
}

// Description returns the tool description
func (a *MCPToolAdapter) Description() string {
	return a.description.Description
}

// Schema returns the tool input schema
func (a *MCPToolAdapter) Schema() skills.ToolSchema {
	// Extract properties from the MCP schema
	properties := make(map[string]interface{})
	if props, ok := a.description.InputSchema["properties"].(map[string]interface{}); ok {
		properties = props
	}

	return skills.ToolSchema{
		Type:       "object",
		Properties: properties,
		Required:   extractRequired(a.description.InputSchema),
	}
}

// Execute executes the tool via MCP
func (a *MCPToolAdapter) Execute(ctx context.Context, params json.RawMessage) (skills.ToolResult, error) {
	// Parse parameters
	var args map[string]interface{}
	if err := json.Unmarshal(params, &args); err != nil {
		return skills.ToolResult{
			Success: false,
			Error:   fmt.Sprintf("Invalid parameters: %v", err),
		}, nil
	}

	client := a.client
	if a.current != nil {
		client = a.current()
	}
	if client == nil {
		return skills.ToolResult{
			Success: false,
			Error:   fmt.Sprintf("MCP server %q is not connected (reconnecting); try again shortly", a.serverName),
		}, nil
	}

	// Call MCP tool
	call := CallToolParams{
		Name:      a.description.Name,
		Arguments: args,
	}
	if a.passUserID {
		if userID := CallerUser(ctx); userID != "" {
			call.Meta = map[string]interface{}{MetaUserID: userID}
		}
	}
	result, err := client.CallTool(ctx, call)

	if err != nil {
		return skills.ToolResult{
			Success: false,
			Error:   fmt.Sprintf("MCP call failed: %v", err),
		}, nil
	}

	// Check for tool error
	if result.IsError {
		errorText := extractTextContent(result.Content)
		return skills.ToolResult{
			Success: false,
			Error:   errorText,
		}, nil
	}

	// Extract text content from result
	content := extractTextContent(result.Content)

	return skills.ToolResult{
		Success: true,
		Content: content,
	}, nil
}

// extractTextContent extracts text from content blocks
func extractTextContent(blocks []ContentBlock) string {
	var result string
	for _, block := range blocks {
		if block.Type == "text" {
			result += block.Text
		}
	}
	return result
}

// extractRequired extracts required fields from JSON Schema
func extractRequired(schema map[string]interface{}) []string {
	if required, ok := schema["required"].([]interface{}); ok {
		result := make([]string, 0, len(required))
		for _, r := range required {
			if str, ok := r.(string); ok {
				result = append(result, str)
			}
		}
		return result
	}
	return nil
}
