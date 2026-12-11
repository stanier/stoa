package llm

import (
	"encoding/json"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/openai/openai-go"

	"github.com/stanier/stoa/internal/chat"
)

// This file converts a chat history that carries tool calls (assistant
// messages with ToolCalls, answered by RoleTool messages) into each
// provider's wire format. Every converter first runs chat.NormalizeToolHistory,
// so a call is never sent without its result or a result without its call.

// anthropicMessagesFromChat splits messages into Anthropic system blocks and
// conversation messages. Tool calls become tool_use blocks, tool results
// become tool_result blocks in the following user turn, and consecutive
// messages with the same role are merged, as the Messages API requires.
func anthropicMessagesFromChat(messages []chat.Message) ([]anthropic.TextBlockParam, []anthropic.MessageParam) {
	messages = chat.NormalizeToolHistory(messages)
	var system []anthropic.TextBlockParam
	out := make([]anthropic.MessageParam, 0, len(messages))

	appendTurn := func(m anthropic.MessageParam) {
		if n := len(out); n > 0 && out[n-1].Role == m.Role {
			out[n-1].Content = append(out[n-1].Content, m.Content...)
			return
		}
		out = append(out, m)
	}

	for _, msg := range messages {
		switch msg.Role {
		case chat.RoleSystem:
			system = append(system, anthropic.TextBlockParam{Text: msg.Content})
		case chat.RoleUser:
			appendTurn(anthropicUserMessage(msg))
		case chat.RoleAssistant:
			var blocks []anthropic.ContentBlockParamUnion
			if msg.Content != "" || len(msg.ToolCalls) == 0 {
				blocks = append(blocks, anthropic.ContentBlockParamUnion{
					OfText: &anthropic.TextBlockParam{Text: msg.Content},
				})
			}
			for _, c := range msg.ToolCalls {
				blocks = append(blocks, anthropic.ContentBlockParamUnion{
					OfToolUse: &anthropic.ToolUseBlockParam{
						ID:    c.ID,
						Name:  c.Name,
						Input: toolInputObject(c.Input),
					},
				})
			}
			appendTurn(anthropic.MessageParam{Role: anthropic.MessageParamRoleAssistant, Content: blocks})
		case chat.RoleTool:
			res := &anthropic.ToolResultBlockParam{ToolUseID: msg.ToolUseID}
			if msg.Content != "" {
				res.Content = []anthropic.ToolResultBlockParamContentUnion{
					{OfText: &anthropic.TextBlockParam{Text: msg.Content}},
				}
			}
			if !msg.ToolSuccess {
				res.IsError = anthropic.Bool(true)
			}
			appendTurn(anthropic.MessageParam{
				Role:    anthropic.MessageParamRoleUser,
				Content: []anthropic.ContentBlockParamUnion{{OfToolResult: res}},
			})
		}
	}

	// tool_result blocks must come first in their user turn.
	for i := range out {
		if out[i].Role != anthropic.MessageParamRoleUser {
			continue
		}
		var results, rest []anthropic.ContentBlockParamUnion
		for _, b := range out[i].Content {
			if b.OfToolResult != nil {
				results = append(results, b)
			} else {
				rest = append(rest, b)
			}
		}
		if len(results) > 0 && len(rest) > 0 {
			out[i].Content = append(results, rest...)
		}
	}
	return system, out
}

// openAIMessagesFromChat converts messages to OpenAI chat-completions
// messages. Tool calls go on the assistant message as tool_calls and each
// result is a role "tool" message with the matching tool_call_id.
func openAIMessagesFromChat(messages []chat.Message) []openai.ChatCompletionMessageParamUnion {
	messages = chat.NormalizeToolHistory(messages)
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(messages))
	for _, msg := range messages {
		switch msg.Role {
		case chat.RoleUser:
			out = append(out, openAIUserMessage(msg))
		case chat.RoleSystem:
			out = append(out, openai.SystemMessage(msg.Content))
		case chat.RoleAssistant:
			if len(msg.ToolCalls) == 0 {
				out = append(out, openai.AssistantMessage(msg.Content))
				continue
			}
			am := &openai.ChatCompletionAssistantMessageParam{}
			if msg.Content != "" {
				am.Content.OfString = openai.String(msg.Content)
			}
			for _, c := range msg.ToolCalls {
				args := string(c.Input)
				if args == "" {
					args = "{}"
				}
				am.ToolCalls = append(am.ToolCalls, openai.ChatCompletionMessageToolCallParam{
					ID: c.ID,
					Function: openai.ChatCompletionMessageToolCallFunctionParam{
						Name:      c.Name,
						Arguments: args,
					},
				})
			}
			out = append(out, openai.ChatCompletionMessageParamUnion{OfAssistant: am})
		case chat.RoleTool:
			out = append(out, openai.ToolMessage(msg.Content, msg.ToolUseID))
		}
	}
	return out
}

// toolInputObject decodes a tool call's JSON input for the Anthropic SDK.
// Anthropic requires an object, so empty or invalid input becomes {}.
func toolInputObject(raw json.RawMessage) any {
	var v map[string]any
	if len(raw) > 0 && json.Unmarshal(raw, &v) == nil && v != nil {
		return v
	}
	return map[string]any{}
}
