package compaction

import (
	"context"
	"strings"
	"testing"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/prompts"
)

// The fallback prompt (agentd and /compact have no registry) and the
// embedded "compaction" prompt are the same text.
func TestDefaultSummaryPrompt_MatchesEmbedded(t *testing.T) {
	reg, err := prompts.NewRegistry(prompts.WithEmbeddedDefaults())
	if err != nil {
		t.Fatal(err)
	}
	got, err := reg.Render("compaction", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(got) != DefaultSummaryPrompt {
		t.Errorf("embedded compaction prompt and DefaultSummaryPrompt differ:\n--- embedded\n%s\n--- const\n%s", got, DefaultSummaryPrompt)
	}
}

// The summarizer sees earlier summaries and tool names labelled, and not
// the display-only compaction markers.
func TestSummarize_Transcript(t *testing.T) {
	var sent []chat.Message
	client := &mockLLMClientSum{sendMessageFunc: func(_ context.Context, m []chat.Message, _ []llm.Tool) (string, error) {
		sent = m
		return "new summary", nil
	}}
	c := NewDefaultCompactor(client, nil, nil, 0, 0)
	tool := chat.NewMessage(chat.RoleTool, "3 files")
	tool.ToolName = "list_files"
	_, err := c.summarize(context.Background(), []chat.Message{
		chat.NewSummaryMessage("we built the parser"),
		chat.NewSummaryMessage(chat.CompactedAutoNotice),
		chat.NewUserMessage("next?"),
		tool,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent[0].Content != DefaultSummaryPrompt {
		t.Errorf("system prompt = %q", sent[0].Content)
	}
	body := sent[1].Content
	for _, want := range []string{"earlier summary: we built the parser", "user: next?", "tool result (list_files): 3 files"} {
		if !strings.Contains(body, want) {
			t.Errorf("transcript lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, chat.CompactedAutoNotice) {
		t.Errorf("transcript includes the compaction marker:\n%s", body)
	}
}
