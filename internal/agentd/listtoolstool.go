package agentd

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/stanier/stoa/internal/app"
	"github.com/stanier/stoa/internal/llm"
	"github.com/stanier/stoa/internal/skills"
)

// maxSearchMatches caps how many tools one list_tools search loads.
const maxSearchMatches = 8

// listToolsTool is a per-session tool that loads the session's tools on
// demand. The system prompt lists every tool by name and description, but
// the API request carries only list_tools and the tools the LLM has loaded
// with it: by name, by search, or all at once.
type listToolsTool struct {
	mu     *sync.Mutex
	llmCtx *app.LLMContext // pointer so updates to sess.llmCtx are reflected
}

func newListToolsTool(mu *sync.Mutex, llmCtx *app.LLMContext) *listToolsTool {
	return &listToolsTool{mu: mu, llmCtx: llmCtx}
}

func (t *listToolsTool) Name() string { return "list_tools" }

func (t *listToolsTool) Description() string {
	return "Load tools so you can call them. Your system prompt lists every tool in this session, " +
		"but a tool can only be called after it is loaded. Pass `names` to load the tools you need, " +
		"or `query` to search tool names and descriptions and load the best matches. " +
		"With no arguments, every tool is loaded. Loaded tools stay available for the rest of the session."
}

func (t *listToolsTool) Schema() skills.ToolSchema {
	return skills.ToolSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"names": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": "Exact names of tools to load.",
			},
			"query": map[string]interface{}{
				"type":        "string",
				"description": "Words describing what you need, matched against tool names and descriptions.",
			},
		},
		Required: []string{},
	}
}

// listToolsParams are list_tools' arguments.
type listToolsParams struct {
	Names []string `json:"names"`
	Query string   `json:"query"`
}

// parseListToolsParams reads list_tools' arguments. Anything unreadable
// counts as no arguments, which loads every tool.
func parseListToolsParams(raw json.RawMessage) listToolsParams {
	var p listToolsParams
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p)
	}
	p.Query = strings.TrimSpace(p.Query)
	return p
}

func (p listToolsParams) loadsAll() bool { return len(p.Names) == 0 && p.Query == "" }

// toolEntry is the JSON representation of a single tool returned by list_tools.
// Schemas are left out: a loaded tool's schema reaches the model with the
// tool's definition, so repeating it here would only fill the context.
type toolEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func (t *listToolsTool) Execute(_ context.Context, raw json.RawMessage) (skills.ToolResult, error) {
	t.mu.Lock()
	tools := make([]llm.Tool, len(t.llmCtx.Tools))
	copy(tools, t.llmCtx.Tools)
	t.mu.Unlock()

	p := parseListToolsParams(raw)
	matched, unknown := tools, []string(nil)
	if !p.loadsAll() {
		matched, unknown = matchTools(tools, p)
	}

	entries := make([]toolEntry, 0, len(matched))
	for _, tool := range matched {
		entries = append(entries, toolEntry{Name: tool.Name, Description: tool.Description})
	}
	out := struct {
		Loaded   []toolEntry `json:"loaded"`
		NotFound []string    `json:"not_found,omitempty"`
		Note     string      `json:"note"`
	}{Loaded: entries, NotFound: unknown}
	switch {
	case len(entries) == 0 && p.Query != "":
		out.Note = fmt.Sprintf("No tools matched %q. Try other words, or pass exact names from your system prompt.", p.Query)
	case len(entries) == 0:
		out.Note = "No tools were loaded. Pass exact names from your system prompt."
	default:
		out.Note = "These tools are loaded. Call them directly from your next step."
	}

	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return skills.ToolResult{Success: false, Error: "failed to marshal tool list"}, nil
	}
	return skills.ToolResult{Success: true, Content: string(b)}, nil
}

// matchTools returns the tools that p loads: each tool named in p.Names, then
// up to maxSearchMatches tools that match p.Query, best first. Names that are
// not tools in this session are returned as unknown.
func matchTools(tools []llm.Tool, p listToolsParams) (matched []llm.Tool, unknown []string) {
	byName := make(map[string]llm.Tool, len(tools))
	for _, tool := range tools {
		byName[tool.Name] = tool
	}
	seen := make(map[string]bool)
	for _, name := range p.Names {
		name = strings.TrimSpace(name)
		if seen[name] {
			continue
		}
		tool, ok := byName[name]
		if !ok {
			unknown = append(unknown, name)
			continue
		}
		seen[name] = true
		matched = append(matched, tool)
	}

	words := searchWords(p.Query)
	if len(words) == 0 {
		return matched, unknown
	}
	type scored struct {
		tool  llm.Tool
		score int
	}
	var hits []scored
	for _, tool := range tools {
		if seen[tool.Name] {
			continue
		}
		name := strings.ToLower(tool.Name)
		desc := strings.ToLower(tool.Description)
		score := 0
		for _, w := range words {
			if strings.Contains(name, w) {
				score += 2
			}
			if strings.Contains(desc, w) {
				score++
			}
		}
		if score > 0 {
			hits = append(hits, scored{tool, score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	for i := 0; i < len(hits) && i < maxSearchMatches; i++ {
		matched = append(matched, hits[i].tool)
	}
	return matched, unknown
}

// searchWords splits a query into lower-case words of two or more letters.
func searchWords(query string) []string {
	fields := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
	words := fields[:0]
	for _, f := range fields {
		if len(f) >= 2 {
			words = append(words, f)
		}
	}
	return words
}

// loadListedTools records what a list_tools call loads, so the next request
// carries those tools: everything when it had no arguments, otherwise the
// tools it named or found.
func loadListedTools(sess *Session, raw json.RawMessage) {
	p := parseListToolsParams(raw)
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.toolsRevealed {
		return // every tool is already loaded
	}
	if p.loadsAll() {
		sess.toolsRevealed = true
		return
	}
	if sess.loadedTools == nil {
		sess.loadedTools = make(map[string]bool)
	}
	matched, _ := matchTools(sess.llmCtx.Tools, p)
	for _, tool := range matched {
		sess.loadedTools[tool.Name] = true
	}
}

// sessionTools returns the tools to pass to the API for sess: all of them
// once revealed, otherwise list_tools followed by the loaded tools in the
// session's own order, which keeps the request prefix stable for caching.
// Called with sess.mu held.
func sessionTools(sess *Session) []llm.Tool {
	if sess.toolsRevealed {
		return sess.llmCtx.Tools
	}
	tools := sessionListTool(sess)
	for _, tool := range sess.llmCtx.Tools {
		if sess.loadedTools[tool.Name] {
			tools = append(tools, tool)
		}
	}
	return tools
}
