package compaction

import (
	"context"
	"fmt"
	"strings"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/prompts"
	"github.com/stanier/stoa/internal/tooltrust"
)

// DefaultSummaryPrompt is the summarizer's system prompt when no prompt
// registry is configured (agentd, /compact). It matches the embedded
// "compaction" prompt; a test keeps the two in step.
const DefaultSummaryPrompt = "You are a conversation summarizer. Write a summary of the following conversation that lets the assistant carry on with the work without the original messages. The summary replaces them, so anything left out is lost.\n\n" +
	"Keep:\n" +
	"- What the user asked for, in their own words where the wording matters, and any limits or preferences they set\n" +
	"- Decisions made and why, and approaches that were tried and ruled out\n" +
	"- The current state of the work: what is finished, what is in progress, and the next step\n" +
	"- Exact names the work depends on: files, functions, commands, URLs, ids, settings and values\n" +
	"- Errors met and how they were fixed, and problems still open\n" +
	"- Conclusions drawn from tool results, rather than the raw output\n\n" +
	"If the conversation starts with an earlier summary, carry forward what in it still matters. Leave out pleasantries, repeated attempts and tool output that led nowhere. A task list or progress log kept by the session is preserved separately, so there is no need to copy it.\n\n" +
	"Use short sections and bullet points."

// DefaultCompactor implements Compactor using LLM-based summarization
type DefaultCompactor struct {
	client           llm.Client
	tokenCounter     TokenCounter
	strategy         Strategy
	maxTokens        int
	compactThreshold int
	promptRegistry   *prompts.Registry
}

// NewDefaultCompactor creates a new default compactor
func NewDefaultCompactor(
	client llm.Client,
	tokenCounter TokenCounter,
	strategy Strategy,
	maxTokens int,
	compactThreshold int,
) *DefaultCompactor {
	return NewDefaultCompactorWithPrompts(
		client,
		tokenCounter,
		strategy,
		maxTokens,
		compactThreshold,
		nil,
	)
}

// NewDefaultCompactorWithPrompts creates a new default compactor with prompt registry
func NewDefaultCompactorWithPrompts(
	client llm.Client,
	tokenCounter TokenCounter,
	strategy Strategy,
	maxTokens int,
	compactThreshold int,
	promptRegistry *prompts.Registry,
) *DefaultCompactor {
	return &DefaultCompactor{
		client:           client,
		tokenCounter:     tokenCounter,
		strategy:         strategy,
		maxTokens:        maxTokens,
		compactThreshold: compactThreshold,
		promptRegistry:   promptRegistry,
	}
}

// ShouldCompact checks if compaction is needed
func (c *DefaultCompactor) ShouldCompact(messages []chat.Message) (bool, int, error) {
	tokens, err := c.tokenCounter.CountMessages(messages)
	if err != nil {
		return false, 0, err
	}

	return tokens >= c.compactThreshold, tokens, nil
}

// Compact performs the compaction
func (c *DefaultCompactor) Compact(ctx context.Context, messages []chat.Message) ([]chat.Message, error) {
	// Get current token count
	tokens, err := c.tokenCounter.CountMessages(messages)
	if err != nil {
		return nil, err
	}

	// Select messages to compact
	indicesToCompact := c.strategy.SelectMessagesToCompact(messages, tokens)
	if len(indicesToCompact) == 0 {
		// Nothing to compact
		return messages, nil
	}

	// Build list of messages to summarize
	var toSummarize []chat.Message
	for _, idx := range indicesToCompact {
		toSummarize = append(toSummarize, messages[idx])
	}

	// Generate summary
	summary, err := c.summarize(ctx, toSummarize)
	if err != nil {
		return nil, err
	}

	// Build new message list
	var newMessages []chat.Message

	// Add system messages that weren't compacted
	for i := 0; i < len(messages); i++ {
		if messages[i].Role == chat.RoleSystem && !contains(indicesToCompact, i) {
			newMessages = append(newMessages, messages[i])
		}
	}

	// Add summary as a summary message
	newMessages = append(newMessages, chat.NewSummaryMessage(summary))

	// Add remaining messages (not compacted)
	for i := 0; i < len(messages); i++ {
		if !contains(indicesToCompact, i) && messages[i].Role != chat.RoleSystem {
			newMessages = append(newMessages, messages[i])
		}
	}

	return newMessages, nil
}

// summarize generates a summary of the given messages
func (c *DefaultCompactor) summarize(ctx context.Context, messages []chat.Message) (string, error) {
	if len(messages) == 0 {
		return "No messages to summarize.", nil
	}

	// Build conversation text
	var sb strings.Builder
	for _, msg := range messages {
		switch {
		case chat.IsCompactionNotice(msg):
			// Display markers say nothing about the work.
			continue
		case msg.Role == chat.RoleSummary:
			sb.WriteString("earlier summary: ")
		case msg.Role == chat.RoleTool && msg.ToolName != "":
			fmt.Fprintf(&sb, "tool result (%s): ", msg.ToolName)
		default:
			fmt.Fprintf(&sb, "%s: ", msg.Role)
		}
		sb.WriteString(msg.Content)
		sb.WriteString("\n\n")
		for _, c := range msg.ToolCalls {
			fmt.Fprintf(&sb, "%s called tool %s: %s\n\n", msg.Role, c.Name, c.Input)
		}
	}

	// Create summarization prompt
	var systemPrompt string

	// Try to use prompt from registry if available
	if c.promptRegistry != nil {
		if rendered, err := c.promptRegistry.Render("compaction", nil); err == nil {
			systemPrompt = rendered
		} else {
			// Fallback to default if rendering fails
			systemPrompt = DefaultSummaryPrompt
		}
	} else {
		// Fallback to hardcoded default if no registry
		systemPrompt = DefaultSummaryPrompt
	}

	// Keep the untrusted marking through the summary (see tooltrust/summary.go).
	untrusted := tooltrust.ContainsBlock(sb.String())
	if untrusted {
		systemPrompt += "\n\n" + tooltrust.SummarizerNote
	}

	summaryPrompt := []chat.Message{
		chat.NewSystemMessage(systemPrompt),
		chat.NewUserMessage(fmt.Sprintf("Summarize this conversation:\n\n%s", sb.String())),
	}

	// Get summary from LLM (no tools needed for summarization)
	summary, err := c.client.SendMessage(ctx, summaryPrompt, nil)
	if err != nil {
		return "", fmt.Errorf("failed to generate summary: %w", err)
	}
	if untrusted {
		summary = tooltrust.MarkSummary(summary)
	}

	return summary, nil
}

// contains checks if slice contains value
func contains(slice []int, value int) bool {
	for _, v := range slice {
		if v == value {
			return true
		}
	}
	return false
}
