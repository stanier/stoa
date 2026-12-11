// Command stoa-eval runs the YAML tasks in evals/tasks against a running
// agentd and reports how often each one passed.
//
// Every trial is a real conversation with the configured model, so a run
// costs what that many conversations cost. Start with -trials 1 and a -tags
// filter while writing a task.
//
//	stoa-eval -tasks evals/tasks -trials 3 -transcripts /tmp/eval.jsonl
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/eval"
)

func main() {
	os.Exit(run())
}

func run() int {
	address := flag.String("address", "", "agentd URL (env: AGENT_ADDRESS, default: http://localhost:7777)")
	tasksPath := flag.String("tasks", "evals/tasks", "task file, or directory of .yaml task files")
	trials := flag.Int("trials", 3, "trials per task; each is a fresh session")
	parallel := flag.Int("parallel", 1, "trials to run at once")
	persona := flag.String("persona", "", "persona for tasks that do not name one")
	tags := flag.String("tags", "", "comma-separated tags; run only tasks with at least one of them")
	approve := flag.Bool("approve-permissions", false, "answer yes to every permission prompt (default: answer no)")
	timeout := flag.Duration("timeout", 5*time.Minute, "time limit for each turn")
	transcripts := flag.String("transcripts", "", "write every trial as a JSON line to this file")
	minPass := flag.Float64("min-pass", 0, "exit 1 if the overall pass rate is below this fraction (0 to 1)")
	userID := flag.String("user", "", "create sessions as this user ID")
	tlsSkipVerify := flag.Bool("tls-skip-verify", false, "skip TLS certificate verification (env: AGENTD_TLS_SKIP_VERIFY)")
	flag.Parse()

	if *trials < 1 || *parallel < 1 {
		fmt.Fprintln(os.Stderr, "stoa-eval: -trials and -parallel must be at least 1")
		return 2
	}

	tasks, err := eval.LoadTasks(*tasksPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stoa-eval: %v\n", err)
		return 2
	}
	var wantTags []string
	for _, t := range strings.Split(*tags, ",") {
		if t = strings.TrimSpace(t); t != "" {
			wantTags = append(wantTags, t)
		}
	}
	selected := tasks[:0]
	for _, t := range tasks {
		if t.HasAnyTag(wantTags) {
			selected = append(selected, t)
		}
	}
	if len(selected) == 0 {
		fmt.Fprintln(os.Stderr, "stoa-eval: no tasks selected")
		return 2
	}

	addr := *address
	if addr == "" {
		addr = os.Getenv("AGENT_ADDRESS")
	}
	if addr == "" {
		addr = "http://localhost:7777"
	}
	skip := *tlsSkipVerify || os.Getenv("AGENTD_TLS_SKIP_VERIFY") == "true"
	client := agentproto.NewWSClientWithOptions(addr, os.Getenv("AGENTD_API_KEY"), skip)
	defer client.Close()

	var out *json.Encoder
	if *transcripts != "" {
		f, err := os.Create(*transcripts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "stoa-eval: %v\n", err)
			return 2
		}
		defer f.Close()
		out = json.NewEncoder(f)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Fail fast, before any trial, if agentd can't be reached.
	if _, err := client.ListSessions(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "stoa-eval: cannot reach agentd at %s: %v\n", addr, err)
		return 2
	}

	runner := &eval.Runner{
		Client:             client,
		Persona:            *persona,
		ApprovePermissions: *approve,
		TurnTimeout:        *timeout,
		UserID:             *userID,
	}

	fmt.Fprintf(os.Stderr, "stoa-eval: %d tasks × %d trials against %s\n", len(selected), *trials, addr)
	results := runAll(ctx, runner, selected, *trials, *parallel, func(t eval.Trial) {
		mark := "pass"
		if !t.Pass {
			mark = "FAIL"
		}
		fmt.Fprintf(os.Stderr, "  %s %s #%d\n", mark, t.TaskID, t.Trial)
		if out != nil {
			if err := out.Encode(t); err != nil {
				fmt.Fprintf(os.Stderr, "stoa-eval: write transcript: %v\n", err)
			}
		}
	})
	if ctx.Err() != nil {
		fmt.Fprintln(os.Stderr, "stoa-eval: interrupted; the report covers the trials that finished")
	}

	summaries := eval.Summarize(results)
	fmt.Println()
	eval.WriteReport(os.Stdout, summaries)

	passed := 0
	for _, t := range results {
		if t.Pass {
			passed++
		}
	}
	if len(results) == 0 || float64(passed)/float64(len(results)) < *minPass {
		return 1
	}
	return 0
}

// runAll runs every trial of every task, at most parallel at a time, and
// returns them in task order. done is called as each trial finishes.
func runAll(ctx context.Context, r *eval.Runner, tasks []eval.Task, trials, parallel int, done func(eval.Trial)) []eval.Trial {
	type job struct{ task, trial int }
	jobs := make(chan job)
	results := make([][]eval.Trial, len(tasks))
	for i := range results {
		results[i] = make([]eval.Trial, trials)
	}
	finished := make([][]bool, len(tasks))
	for i := range finished {
		finished[i] = make([]bool, trials)
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < parallel; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				t := r.RunTrial(ctx, tasks[j.task], j.trial+1)
				if ctx.Err() != nil {
					continue // cut short by an interrupt, so it says nothing about the agent
				}
				mu.Lock()
				results[j.task][j.trial] = t
				finished[j.task][j.trial] = true
				done(t)
				mu.Unlock()
			}
		}()
	}
feed:
	for i := range tasks {
		for k := 0; k < trials; k++ {
			select {
			case jobs <- job{i, k}:
			case <-ctx.Done():
				break feed
			}
		}
	}
	close(jobs)
	wg.Wait()

	var all []eval.Trial
	for i := range tasks {
		for k := 0; k < trials; k++ {
			if finished[i][k] {
				all = append(all, results[i][k])
			}
		}
	}
	return all
}
