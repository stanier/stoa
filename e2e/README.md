# End-to-end tests

These tests run the real `agentd` binary, with real stdio MCP servers
(`mcp-time`, `mcp-filesystem`), against `fakellm`: a scripted
OpenAI-compatible model server. They drive sessions over the same HTTP and
WebSocket API that webd, the TUI and the bridges use, and check what the
client sees, what reaches the model, and what happens on disk.

`fullstack_test.go` goes further: it runs local-idp, apikeyd, authd, agentd
and webd together and drives them like a browser, from the username and
password form through chat to logout.

No API keys or network access are needed.

```sh
make e2e                 # whole suite (file-backed sessions)
make e2e-known-bugs      # also run checks for known bugs; these should fail
STOA_E2E_DATABASE_URL=postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable make e2e
                         # also run the restart checks against Postgres
go test -tags e2e -run TestAgentd_PermissionApproved -v ./e2e/   # one test
```

The suite is behind the `e2e` build tag, so `go test ./...` skips it. The
one exception is `features_test.go`, which has no tag and checks
`docs/agent/features.json` on every `make test`.

## Environment

| Variable | Effect |
|---|---|
| `STOA_E2E_DATABASE_URL` | Admin URL of a Postgres server. Each Postgres test creates, migrates and drops its own database. Unset: Postgres variants and the full-stack test skip. |
| `STOA_E2E_KNOWN_BUGS=1` | Run checks marked with `knownBug(...)` instead of skipping them. |
| `STOA_E2E_BIN` | Directory with prebuilt `agentd`, `auth-admin`, `mcp-time`, `mcp-filesystem`, `authd`, `local-idp`, `apikeyd` and `webd`. Unset: `TestMain` builds them into a temp dir. |

agentd's log is printed when a test fails.

## Writing a test

1. Start a fake model and script its replies. A `Reply` with no `Match`
   answers the next request; with `Match` it answers the first request it
   matches, in any order. Unmatched requests get HTTP 400 and fail the test
   through `requireNoUnmatched`.
2. `startAgentd(t, llm, agentdOpts{...})` writes a config, starts agentd on a
   free port and waits until its MCP tools are discovered.
3. `createSession`, then `dial` the WebSocket, `send` a message and collect
   the turn with `untilDone`, answering permission requests in the callback.
4. Assert on the events (`ofType`, `chunkText`, `errors`), on
   `llm.Requests()` (what the model was sent), and on side effects
   (`a.Workspace` for files, `a.messages` for history, `a.restart()`).

Remember two agentd habits when scripting: the model first sees only
`list_tools` and must call it before other tools are offered
(`notRevealed`/`offers` in `tools_test.go`), and tool results come back to the
model as user messages starting `[Tool result for NAME]:`.

When you find a bug, write the failing check anyway and call
`knownBug(t, "what is wrong")` at its top, so it is skipped in CI but runs
under `make e2e-known-bugs`. The fix removes that call. Record it in
`docs/agent/features.json` (`passes: false` with a note) and in
`docs/agent/progress.md`.

## Feature list

`docs/agent/features.json` lists stoa's user-facing features with the steps
that check each one. A feature is `passes: true` only when an e2e test named
in `verified_by` checks it and runs green without skipping. `TestFeatureList`
checks the file is well formed and that every named test exists.

### Long-running sessions

`longrun_test.go` covers the step budget and `continue`, `cancel`, the `task_list` tool
across a restart, and compaction between steps with its hand-off (see
docs/LONG_RUNNING_SESSIONS.md). When the task list is in use, or few steps are
left, agentd ends each request with a `<session-state>` user message, so
`fakellm.LastUserContains` sees that note rather than the user's message; match
with `Request.Contains` in those tests.
