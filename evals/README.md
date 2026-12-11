# Evals

`stoa-eval` runs the scripted conversations in `evals/tasks` against a running
agentd and reports how often each one passed. Use it to check a change to a
prompt, a tool description or the agent loop against the same tasks before and
after, instead of by trying a few chats by hand.

Every trial is a real conversation with the configured model, so a run costs
what that many conversations cost. While writing a task, run it alone with
`-trials 1`.

```sh
go run ./cmd/stoa-eval -tasks evals/tasks -trials 3 -transcripts /tmp/eval.jsonl
```

It connects the way `cli-bridge` does: `-address` or `AGENT_ADDRESS` (default
`http://localhost:7777`), and `AGENTD_API_KEY` for the token. Sessions are
created with source `eval`.

Permission prompts are answered **no** unless you pass `-approve-permissions`.
Only approve them against an agentd whose tools can't touch anything you care
about.

## Reading the report

```
TASK                             PASS  ALL  IN TOK  OUT TOK  TOOLS  SECS
time-in-two-zones                3/3   yes  5120    140      2.0    4.1
subagent-result-without-polling  1/3   no   9800    310      3.7    12.6

4 of 6 trials passed (67%); 1 of 2 tasks passed every trial.

subagent-result-without-polling:
  2× called list_agents (list_agents)
```

`PASS` is the share of trials that passed. `ALL` says whether every trial
passed, which is the number to watch for behaviour people rely on every time.
The token, tool and time columns are means per trial. Under the table, each
task that failed at least once lists its most common failures.

`-transcripts` writes every trial as one JSON line, with each turn's final
reply, tool calls (results cut to 2,000 bytes), permission prompts, tokens and
failures. Read those before changing a prompt to fix a failure.

## Writing a task

```yaml
id: date-difference            # defaults to the file name
description: Why this task exists, in a sentence.
tags: [tools, time]            # pick tasks with -tags tools,time
persona: default               # optional; -persona sets the default
allowed_tools: ["list_tools", "mcp_time_*"]  # optional; restricts the tools
turns:
  - prompt: How many days are there from 2026-01-15 to 2026-03-01?
    wait_for_agents: false     # see below
    expect:
      final_contains: ["45"]         # case-insensitive
      final_not_contains: ["sorry"]
      final_matches: ['\b45\b']      # Go regular expressions
      tools_called: ["*date_diff"]   # each must be called at least once
      tools_not_called: ["*shell*"]  # use ["*"] for no tools at all
      max_tool_calls: 3
      no_tool_errors: true
      max_output_tokens: 500
```

Tool names match as globs. Tools from MCP servers are named
`mcp_<server>_<tool>`, so the time server's `current_time` is
`mcp_time_current_time`; `*current_time` matches it.

All the turns of a trial run in one fresh session, and a trial passes only if
every turn's checks hold.

A turn normally ends at the agent's first reply. Set `wait_for_agents: true` on
a turn that spawns sub-agents (or messages or cancels one) to keep it open until
each of those agents has reported back and the agent has replied to its result.
The final reply checked is then the last one. Without it, the next turn may be
sent while the agent is still busy, and agentd turns it away.

Prefer checks on what the agent did (tools called, how many, the facts in its
answer) over exact wording. A model can be right in many phrasings.

Memory written by one trial, with the memory MCP server, is still there in the
next one, so a task that uses memory should not depend on it starting empty.
