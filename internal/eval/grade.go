package eval

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

func (e Expect) validate() error {
	for _, re := range e.FinalMatches {
		if _, err := regexp.Compile(re); err != nil {
			return fmt.Errorf("final_matches %q: %w", re, err)
		}
	}
	for _, list := range [][]string{e.ToolsCalled, e.ToolsNotCalled} {
		for _, pat := range list {
			if _, err := path.Match(pat, ""); err != nil {
				return fmt.Errorf("tool pattern %q: %w", pat, err)
			}
		}
	}
	if e.MaxToolCalls < 0 || e.MaxOutputTokens < 0 {
		return fmt.Errorf("max_tool_calls and max_output_tokens cannot be negative")
	}
	return nil
}

// Grade checks one turn's result against its expectations and returns a
// line for each check that failed. An empty result means the turn passed.
func Grade(e Expect, r TurnResult) []string {
	var failures []string
	if r.Error != "" {
		// Nothing else about the turn can be trusted once it failed to finish.
		return []string{"turn did not finish: " + r.Error}
	}

	final := strings.ToLower(r.Final)
	for _, s := range e.FinalContains {
		if !strings.Contains(final, strings.ToLower(s)) {
			failures = append(failures, fmt.Sprintf("final reply does not contain %q", s))
		}
	}
	for _, s := range e.FinalNotContains {
		if strings.Contains(final, strings.ToLower(s)) {
			failures = append(failures, fmt.Sprintf("final reply contains %q", s))
		}
	}
	for _, re := range e.FinalMatches {
		if !regexp.MustCompile(re).MatchString(r.Final) {
			failures = append(failures, fmt.Sprintf("final reply does not match /%s/", re))
		}
	}

	for _, pat := range e.ToolsCalled {
		if len(r.callsMatching(pat)) == 0 {
			failures = append(failures, fmt.Sprintf("no call to %s", pat))
		}
	}
	for _, pat := range e.ToolsNotCalled {
		if calls := r.callsMatching(pat); len(calls) > 0 {
			failures = append(failures, fmt.Sprintf("called %s (%s)", pat, strings.Join(calls, ", ")))
		}
	}
	if e.MaxToolCalls > 0 && len(r.Tools) > e.MaxToolCalls {
		failures = append(failures, fmt.Sprintf("%d tool calls, more than %d", len(r.Tools), e.MaxToolCalls))
	}
	if e.NoToolErrors {
		for _, c := range r.Tools {
			if c.IsError {
				failures = append(failures, fmt.Sprintf("tool %s returned an error", c.Name))
			}
		}
	}
	if e.MaxOutputTokens > 0 && r.OutputTokens > e.MaxOutputTokens {
		failures = append(failures, fmt.Sprintf("%d output tokens, more than %d", r.OutputTokens, e.MaxOutputTokens))
	}
	return failures
}

// callsMatching returns the names of the turn's tool calls that match pat.
func (r TurnResult) callsMatching(pat string) []string {
	var names []string
	for _, c := range r.Tools {
		if ok, _ := path.Match(pat, c.Name); ok {
			names = append(names, c.Name)
		}
	}
	return names
}
