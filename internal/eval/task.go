// Package eval runs scripted conversations against a running agentd and
// grades what the agent did: its final reply, the tools it called, and what
// it cost. It exists so that changes to prompts, tool descriptions and the
// agent loop can be checked against the same tasks before and after, instead
// of by trying a few chats by hand.
//
// A task is a short YAML file:
//
//	id: parallel-lookups
//	description: Independent lookups should not wait on each other.
//	persona: default
//	turns:
//	  - prompt: What time is it in Tokyo and in Lima?
//	    expect:
//	      tools_called: ["get_current_time"]
//	      final_contains: ["Tokyo", "Lima"]
//	      max_tool_calls: 4
//
// Each trial runs every turn of the task in one fresh session. A trial
// passes when every turn's expectations hold. Run several trials per task,
// because the same prompt does not always produce the same behaviour.
package eval

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Task is one scripted conversation and what should happen in it.
type Task struct {
	// ID names the task in reports. Defaults to the file name without its extension.
	ID          string `yaml:"id"`
	Description string `yaml:"description"`
	// Persona selects the agentd persona. Empty uses the runner's default.
	Persona string `yaml:"persona"`
	// AllowedTools restricts the session's tools (glob patterns), as in SessionConfig.
	AllowedTools []string `yaml:"allowed_tools"`
	// Tags let a run pick a subset of tasks (-tags on the command line).
	Tags  []string `yaml:"tags"`
	Turns []Turn   `yaml:"turns"`
}

// Turn is one user message and the expectations for the agent's turn that follows.
type Turn struct {
	Prompt string `yaml:"prompt"`
	// WaitForAgents keeps the turn open until every sub-agent spawned in it has
	// completed and the parent has replied to its result. Without it the turn
	// ends at the parent's first reply.
	WaitForAgents bool   `yaml:"wait_for_agents"`
	Expect        Expect `yaml:"expect"`
}

// Expect lists the checks for one turn. Every set field must hold.
// Tool names match as path.Match globs, so "spawn_*" works.
type Expect struct {
	// FinalContains: each string must appear in the final reply (case-insensitive).
	FinalContains []string `yaml:"final_contains"`
	// FinalNotContains: none of these may appear in the final reply (case-insensitive).
	FinalNotContains []string `yaml:"final_not_contains"`
	// FinalMatches: each regular expression must match the final reply.
	FinalMatches []string `yaml:"final_matches"`
	// ToolsCalled: each tool must be called at least once in the turn.
	ToolsCalled []string `yaml:"tools_called"`
	// ToolsNotCalled: none of these tools may be called in the turn.
	ToolsNotCalled []string `yaml:"tools_not_called"`
	// MaxToolCalls caps the number of tool calls in the turn. 0 means no cap;
	// use ToolsNotCalled: ["*"] to require no tool calls at all.
	MaxToolCalls int `yaml:"max_tool_calls"`
	// NoToolErrors fails the turn if any tool result came back as an error.
	NoToolErrors bool `yaml:"no_tool_errors"`
	// MaxOutputTokens caps the output tokens reported for the turn. 0 means no cap.
	MaxOutputTokens int `yaml:"max_output_tokens"`
}

// LoadTasks reads one task file, or every .yaml and .yml file in a directory
// (not recursively), sorted by path.
func LoadTasks(path string) ([]Task, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	var files []string
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			ext := filepath.Ext(e.Name())
			if !e.IsDir() && (ext == ".yaml" || ext == ".yml") {
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
		sort.Strings(files)
	} else {
		files = []string{path}
	}

	tasks := make([]Task, 0, len(files))
	seen := make(map[string]string)
	for _, f := range files {
		t, err := loadTask(f)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[t.ID]; dup {
			return nil, fmt.Errorf("%s: task id %q is also used by %s", f, t.ID, prev)
		}
		seen[t.ID] = f
		tasks = append(tasks, t)
	}
	return tasks, nil
}

func loadTask(file string) (Task, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return Task{}, err
	}
	var t Task
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&t); err != nil {
		return Task{}, fmt.Errorf("%s: %w", file, err)
	}
	if t.ID == "" {
		t.ID = strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	}
	if err := t.validate(); err != nil {
		return Task{}, fmt.Errorf("%s: %w", file, err)
	}
	return t, nil
}

func (t Task) validate() error {
	if len(t.Turns) == 0 {
		return fmt.Errorf("task %q has no turns", t.ID)
	}
	for i, turn := range t.Turns {
		if strings.TrimSpace(turn.Prompt) == "" {
			return fmt.Errorf("task %q turn %d has no prompt", t.ID, i+1)
		}
		if err := turn.Expect.validate(); err != nil {
			return fmt.Errorf("task %q turn %d: %w", t.ID, i+1, err)
		}
	}
	return nil
}

// HasAnyTag reports whether the task carries at least one of tags.
// An empty tags list matches every task.
func (t Task) HasAnyTag(tags []string) bool {
	if len(tags) == 0 {
		return true
	}
	for _, want := range tags {
		for _, have := range t.Tags {
			if want == have {
				return true
			}
		}
	}
	return false
}
