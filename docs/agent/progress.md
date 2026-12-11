# Agent progress log

Coding sessions on stoa read this at the start (see "Startup routine" in
AGENTS.md) and add an entry at the end. Newest entry first. Keep each entry
short: what changed, what was verified and how, what is left or broken, and
the next step you'd take. Don't paste logs; link the commit, PR or test.

## 2026-12-11 · long-running sessions (#15) end to end

- `e2e/longrun_test.go` checks the step budget and continue, the task list
  across a restart (file and Postgres), and compaction between steps with the
  hand-off. All green on #15 merged with #18.
- `cancel` now stops a running turn (it was ignored, as noted below);
  `TestAgentd_CancelThenContinue` and `agentd.cancel` cover it, including a
  message sent the moment `done` arrives, which agentd used to refuse as busy.
- The auto-compaction event now carries the message counts and the summary;
  `TestAgentd_CompactionBetweenStepsHandsOff` checks them.
- Bug 2 below (summary never reaches the model) is fixed by #15; its
  `knownBug` call is gone and `compaction.summary-in-context` passes.
- Note for scripting: when the task list is in use, or few steps are left,
  agentd adds a `<session-state>` user message at the end of each request, so
  `LastUserContains` matches that note; match on `Contains` instead.

## 2026-12-11 · full-stack login and chat check

- `TestFullStack_LoginAndChat` runs local-idp, apikeyd, authd, agentd (with
  authd auth) and webd, and drives them like a browser: local-idp's login
  form, CSRF, creating a session, chatting over webd's WebSocket proxy,
  another user being refused, an agentd restart, and logout. It also checks
  that model calls carry the user's own inference key, before and after the
  restart.
- All green on the first real run once the test itself was right; no product
  bugs found in this path.
- Not covered: the Svelte UI in a real browser.

## 2026-12-11 · e2e harness, feature list, startup routine

- Added `e2e/`: a scripted OpenAI-compatible fake model (`e2e/fakellm`) and
  end-to-end tests that run the real agentd binary with real stdio MCP
  servers (mcp-time, mcp-filesystem). `make e2e` runs them; CI has an E2E job
  that also runs the restart checks against Postgres.
- Verified green (file store, and Postgres where marked): plain streamed
  reply, model error then recovery, busy session rejection, thinking stream,
  titling, list_tools discovery, MCP tool round trip, permission
  approve / deny / mention, auto-compaction, restart with history (file +
  Postgres), allowlist after restart (file + Postgres), branch / clear /
  delete, sub-agent spawn and completion.
- Confirmed bugs, each pinned by an e2e check that is skipped until fixed
  (`make e2e-known-bugs` runs them and should fail today):
  1. Only the last tool call of a model response runs
     (`TestAgentd_TwoToolCallsInOneResponse`).
  2. After compaction the summary never reaches the model: the OpenAI and
     Anthropic clients drop summary-role messages
     (`TestAgentd_AutoCompaction/summary_reaches_the_model`).
  3. File-backed agentd loses a session that was created but not used before
     a restart (`TestAgentd_NewSessionSurvivesRestart/file`).
- Also seen, not yet tested: the `cancel` client message is defined in
  agentproto but agentd ignores it; the auto-compaction event carries no
  compaction details.
- Not covered end to end yet: webd and the web UI (needs authd), the TUI,
  ACP runs, the inference gateway, bridges, speech and voice. See the
  `passes: false` entries in docs/agent/features.json.
- Next: fix the three bugs above (each fix should drop the matching
  `knownBug` call and flip the feature to `passes: true`).
