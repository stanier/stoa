package eval

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
)

// TaskSummary aggregates the trials of one task.
type TaskSummary struct {
	TaskID string
	Trials int
	Passed int
	// AllPassed is true when every trial passed (pass^k with k = Trials): the
	// number to watch for behaviour users rely on every time, since a 90% pass
	// rate still fails one conversation in ten.
	AllPassed      bool
	MeanInput      float64
	MeanOutput     float64
	MeanToolCalls  float64
	MeanDurationMS float64
	FailureCounts  map[string]int // failure line -> trials it appeared in
}

// PassRate is the fraction of trials that passed.
func (s TaskSummary) PassRate() float64 {
	if s.Trials == 0 {
		return 0
	}
	return float64(s.Passed) / float64(s.Trials)
}

// Summarize groups trials by task, keeping the order in which tasks first appear.
func Summarize(trials []Trial) []TaskSummary {
	var order []string
	byTask := make(map[string]*TaskSummary)
	for _, t := range trials {
		s, ok := byTask[t.TaskID]
		if !ok {
			s = &TaskSummary{TaskID: t.TaskID, FailureCounts: make(map[string]int)}
			byTask[t.TaskID] = s
			order = append(order, t.TaskID)
		}
		s.Trials++
		if t.Pass {
			s.Passed++
		}
		s.MeanInput += float64(t.InputTokens())
		s.MeanOutput += float64(t.OutputTokens())
		seen := make(map[string]bool)
		note := func(line string) {
			if !seen[line] {
				seen[line] = true
				s.FailureCounts[line]++
			}
		}
		if t.Error != "" {
			note(t.Error)
		}
		for i, turn := range t.Turns {
			s.MeanToolCalls += float64(len(turn.Tools))
			s.MeanDurationMS += float64(turn.DurationMS)
			for _, f := range turn.Failures {
				if len(t.Turns) > 1 {
					f = fmt.Sprintf("turn %d: %s", i+1, f)
				}
				note(f)
			}
		}
	}

	out := make([]TaskSummary, 0, len(order))
	for _, id := range order {
		s := byTask[id]
		n := float64(s.Trials)
		s.MeanInput /= n
		s.MeanOutput /= n
		s.MeanToolCalls /= n
		s.MeanDurationMS /= n
		s.AllPassed = s.Passed == s.Trials
		out = append(out, *s)
	}
	return out
}

// WriteReport prints one row per task, the overall pass rate, and the most
// common failures of each task that did not always pass.
func WriteReport(w io.Writer, summaries []TaskSummary) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TASK\tPASS\tALL\tIN TOK\tOUT TOK\tTOOLS\tSECS")
	var trials, passed, allPassed int
	for _, s := range summaries {
		all := "no"
		if s.AllPassed {
			all = "yes"
			allPassed++
		}
		fmt.Fprintf(tw, "%s\t%d/%d\t%s\t%.0f\t%.0f\t%.1f\t%.1f\n",
			s.TaskID, s.Passed, s.Trials, all, s.MeanInput, s.MeanOutput, s.MeanToolCalls, s.MeanDurationMS/1000)
		trials += s.Trials
		passed += s.Passed
	}
	tw.Flush()
	if trials > 0 {
		fmt.Fprintf(w, "\n%d of %d trials passed (%.0f%%); %d of %d tasks passed every trial.\n",
			passed, trials, 100*float64(passed)/float64(trials), allPassed, len(summaries))
	}

	for _, s := range summaries {
		if s.AllPassed {
			continue
		}
		lines := make([]string, 0, len(s.FailureCounts))
		for line := range s.FailureCounts {
			lines = append(lines, line)
		}
		sort.Slice(lines, func(i, j int) bool {
			if s.FailureCounts[lines[i]] != s.FailureCounts[lines[j]] {
				return s.FailureCounts[lines[i]] > s.FailureCounts[lines[j]]
			}
			return lines[i] < lines[j]
		})
		if len(lines) > 5 {
			lines = lines[:5]
		}
		fmt.Fprintf(w, "\n%s:\n", s.TaskID)
		for _, line := range lines {
			fmt.Fprintf(w, "  %d× %s\n", s.FailureCounts[line], strings.ReplaceAll(line, "\n", " "))
		}
	}
}
