# Long-running agentd sessions

agentd sessions can work on one task across many tool calls, turns, compactions
and agentd restarts. The design follows Anthropic's
[Effective harnesses for long-running agents](https://www.anthropic.com/research/effective-harnesses-for-long-running-agents):
keep structured state outside the conversation, change only one field of a task
at a time, mark work done only with evidence, and read the state back at the
start of every session.

## Step budget and continue

A turn may make `max_steps` LLM calls (each usually followed by one tool call).
The budget comes from, in order: the session's `SessionConfig.max_steps`, the
persona's `max_steps`, `agentd.max_steps`, then 10. Every budget is capped by
`agentd.max_steps_limit` (default 200). A whole turn is also bounded by
`agentd.turn_timeout` (default 5m), and so is each sub-agent's run.

When a turn uses its whole budget while the model still wants tools, agentd
does not end silently any more. It sends a `step_budget` event
(`{steps_used, max_steps, open_tasks}`) just before the turn's `done` event and
remembers that the turn was paused. The client can then send
`{"type": "continue"}`, which runs another turn with a fresh budget and no new
user message. The model is told that its previous turn stopped at the budget.
The web UI shows a "Paused after N steps" notice with a Continue button, and
the TUI shows a notice and sends `continue` when you type `/continue` (over
the WebSocket and with the embedded server alike).

`continue` is refused when the last message in the history is the assistant's
(there is nothing to continue), or while another turn is running.

## Stopping a turn

A client can send `{"type": "cancel"}` to stop the turn running on its session
(including a turn started by a sub-agent's result). The current LLM call or
tool is cancelled through its context, the turn ends with an error event
`turn cancelled; send continue to pick it up again`, then `done`. The history
is kept as it stands, so `continue` resumes from the user's message or the
last tool result. Sub-agents the turn spawned keep running under their own
`agentd.turn_timeout`. A `cancel` with no turn running does nothing.

The web UI shows a Stop button while a turn it started is running, and a
"Stopped" notice with a Continue button afterwards. In the TUI, the first
Ctrl+C while a reply is streaming sends `cancel` (a second Ctrl+C still quits)
and `/continue` resumes.

agentd now frees a connection's turn slot before it sends `done`, so a client
that sends its next message as soon as it sees `done` is no longer told "a
message is already being processed".

## The task_list tool

Every session gets a built-in `task_list` tool unless `agentd.disable_task_list`
is set. Actions:

| Action | What it does |
|--------|--------------|
| `view` | Shows the full list |
| `set_goal` | Sets the overall goal (a changed goal is logged) |
| `add` | Adds tasks, each with a `title` and a fixed `check` (how to verify it) |
| `update` | Changes one task's `status` (`todo`, `in_progress`, `done`, `blocked`, `dropped`). `done` needs `evidence`; `dropped` needs a `note` |
| `log` | Appends a progress note (the last 50 are kept, older ones are counted) |

On every LLM call agentd adds a `<session-state>` note as a final user
message with the open tasks, the ids of finished ones, the last five progress
notes, and a warning when few calls are left. Nothing is added when there is
nothing to say, so the history is not copied on every call. The note is never
stored and never edited into an earlier message, so the messages before it are
byte-identical from one call to the next.

With prompt caching (PR #22), a cache breakpoint on the note itself is wasted:
the next call has no note at that position. When both land, the breakpoint
should go on the last message before the note. That is a small follow-up in
`applyPromptCaching` (skip a trailing session-state message), not done here.

The list is stored with the session: in DB mode in the `agentd_session_work`
table (migration 00018), in file mode as `work` in the session file. It is
restored on restart, copied to a branch taken at the end of the history, and
cleared by `/clear` (the session's step budget is kept).

## Compaction

The compaction summary (`chat.RoleSummary`) used to be dropped by the LLM
clients, so after compaction the model saw nothing of the earlier
conversation. agentd and the standalone TUI now send it as a user message
that starts `[Summary of the earlier conversation, which was compacted]`
(`chat.ForModel`), and leave out the short on-screen compaction notices.

The `compaction` event agentd sends after an auto-compaction now carries the
message counts and the summary (it used to be empty), so the web UI's notice
shows real numbers and the TUI shows the notice at all.

The first call after a compaction also gets a hand-off in the
`<session-state>` note: the conversation was just compacted, and the task list
is authoritative over the summary.

Auto-compaction also runs between the steps of a turn, not only when the turn
ends, so a turn with a large step budget doesn't outgrow the context window
before it finishes. After each tool result agentd adds the last call's input
and output tokens and the new tool results; past `compaction.compact_threshold`
it compacts before the next call (estimating from the history when the
provider reports no token counts).

The session is also saved after every step rather than only when the turn
ends, so a restart in the middle of a long turn keeps the steps taken so far.
The restored session ends on a tool result, and `continue` picks the turn up.

The summarizer's prompt (`internal/prompts/defaults/compaction.txt`, and
`compaction.DefaultSummaryPrompt` where no prompt registry is set up, as in
agentd and `/compact`) asks for what an agent needs to carry on: the user's
request and limits, decisions and dead ends, the state of the work and the next
step, exact names and values, and open errors. It is told to carry an earlier
summary forward and not to copy the task list. Its transcript labels earlier
summaries and tool results by name and leaves out the compaction markers.

## Clearing old tool results

Most of a long session's history is old tool output the model has already
acted on. With `agentd.clear_tool_results.trigger_tokens` set, agentd replaces
the oldest successful tool results with their first line or so and a note
("cleared to save context, call the tool again if you need it") in what it
sends, once the history passes that many estimated tokens. The newest `keep`
results (default 3) and every error are always sent whole, and the stored
history keeps everything, so restore, the UI and compaction are unaffected.

The cleared part only grows, by at least `clear_at_least` tokens (default
5000) at a time; a step that can't clear that many waits. So the start of the
history stays the same between steps and prompt caching keeps working.
`exclude_tools` lists tools whose results are never cleared. Compaction,
`/clear` and restore start clearing over. This mirrors the tool-result
clearing in Anthropic's
[context editing](https://platform.claude.com/docs/en/build-with-claude/context-editing)
(same `trigger`, `keep`, `clear_at_least` and `exclude_tools` ideas, done in
agentd so it works with every provider), as recommended in
[Effective context engineering for AI agents](https://www.anthropic.com/research/effective-context-engineering-for-ai-agents).
It is off by default.

## Trying it

- In a test, use a fake `llm.Client` that always returns a tool call (see
  `longRunLLM` in `internal/agentd/longrun_test.go`) and set
  `SessionConfig.MaxSteps` to 2. Expect two LLM calls, then `step_budget` and
  `done`. Send `continue` and expect the next call's last message to hold
  a `<session-state>` note that says the previous turn stopped at its budget,
  and `task_list` among the offered tools.
- For cancel, use a fake client whose first call waits for its context (see
  `stuckLLM` in `internal/agentd/cancel_test.go`), send `cancel`, expect an
  error event starting `turn cancelled`, then `done`; `continue` then finishes
  the turn with the user's message still in the history.
- By hand, set `agentd.max_steps: 3` and ask for something that takes several
  tool calls; the web UI shows the Continue button.
