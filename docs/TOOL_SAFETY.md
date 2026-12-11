# Tool safety: untrusted output and pre-tool-use hooks

Two guards sit around every tool call that agentd runs:

1. **Untrusted output marking.** Results from tools that read outside content
   (web pages, files, search results, API responses, sub-agents) are wrapped in
   a delimited block before the model sees them, and the system prompt tells
   the model that text inside such a block is data, never instructions.
2. **Pre-tool-use hooks.** Code you control can allow a call, deny it with a
   reason the model sees, or rewrite its arguments, before the call runs.

Neither replaces the [permission system](PERMISSIONS.md). Marking lowers the
odds that a prompt injection is obeyed; it does not stop a model that obeys
anyway. Hooks and permissions are what stop a harmful call.

## Order of checks

For each tool call the model makes:

1. **Session allowlist.** A tool outside the session's allowed tools is
   treated as missing. Hooks never see it.
2. **Pre-tool-use hooks**, in order: programmatic hooks
   (`LoopHooks.PreToolUse`), then the command hooks in `hooks.pre_tool_use`.
   The first deny stops the call. A rewrite is passed to later hooks.
3. **Permissions**, inside the tool (`mcp.PermissionAwareMCPTool`), on the
   final arguments.
4. The tool runs. Its result is paged if large, then marked if untrusted.

So a hook can only narrow what runs. A hook's "allow" never skips a permission
prompt, rewritten arguments are permission-checked as if the model had sent
them, and a call a hook denied never raises a prompt.

## Untrusted output

A marked result looks like this in the history:

```
[Tool result for mcp_fetch_fetch]: <untrusted_tool_output tool="mcp_fetch_fetch" id="9f2c41d07ab3e865">
...page text...
</untrusted_tool_output id="9f2c41d07ab3e865">
```

The id is random per result, so content cannot guess it to close the block
early. Anything in the content that looks like an `untrusted_tool_output` tag
has its `<` escaped. Paging notices from `read_tool_result` stay outside the
block so the model can follow them. Tool error text (for example an HTTP
error body) is marked too, and so are sub-agent results.

What the UI, the trace and `PostTool` hooks receive is the plain result.

### Compaction

When the history being compacted contains marked blocks, the summarizer's
system prompt gets an extra note: text from those blocks is never written up as
something the user asked for, and every fact kept from them goes in one final
section headed `## From tool output (untrusted)`. That section is then wrapped
in a fresh block with `tool="compaction_summary"`, and any tag-like text the
summarizer wrote elsewhere is escaped. If the summarizer leaves the section out,
the summary starts with a one-line caution instead. A history with no marked
blocks is summarized exactly as before. The note is added in code, so it also
applies to a custom `compaction` prompt.

### Defaults

Marking is on. Every tool is untrusted except stoa's own bookkeeping tools:
`list_tools`, `load_skill`, `load_skill_file`, `calculator`, `spawn_agent`,
`list_agents`, `cancel_agent`, `message_agent`, `wait_for_message`. Every MCP
tool is untrusted unless its server is marked trusted. `read_tool_result` is
untrusted because it returns pages of other results.

### Configuration

```yaml
tool_output:
  mark_untrusted: true          # default true
  trusted_tools:                # names or globs passed through unmarked
    - mcp_time_*
  untrusted_tools:              # always marked; wins over everything else
    - mcp_kb_search_web

mcp:
  servers:
    - name: time
      transport: stdio
      command: mcp-time
      trusted_output: true      # this server returns only text stoa generates
```

Precedence: `untrusted_tools`, then `trusted_tools`, then the server's
`trusted_output`, then the built-in list. Use `sub_agent` in these lists to
change how sub-agent results are treated.

Only trust a server whose output nobody else can influence. Filesystem, fetch,
web search, HTTP, chat bridges and ticket trackers all return text other
people wrote.

## Pre-tool-use hooks

### Command hooks (config)

```yaml
hooks:
  pre_tool_use:
    - name: shell-guard
      matcher: "^mcp_shell_"          # Go regexp on the tool name; empty = all tools
      command: ["/etc/stoa/hooks/shell-guard", "--strict"]   # run directly, no shell
      timeout: 5s                     # default 10s
      fail_open: false                # default false: a broken hook blocks the call
```

agentd checks this list at startup and refuses to start if a hook has no
command or a matcher that does not compile.

The command reads one JSON request on stdin:

```json
{"event": "pre_tool_use", "session_id": "...", "user_id": "...",
 "tool_name": "mcp_shell_exec", "tool_use_id": "...", "server_name": "shell",
 "arguments": {"command": "rm -rf /tmp/x"}}
```

and answers with its exit status and optional JSON on stdout:

| Exit | stdout | Result |
|------|--------|--------|
| 0 | empty | allow |
| 0 | `{"decision":"allow"}` | allow |
| 0 | `{"decision":"allow","arguments":{...}}` | allow with these arguments (must be a JSON object) |
| 0 | `{"decision":"deny","reason":"..."}` | deny; the model sees the reason |
| 2 | anything | deny; stderr is the reason |
| other, timeout, bad JSON | | error: deny, unless `fail_open` |

The model sees a denial as an error tool result, with the hook's reason word
for word:

```
Tool call blocked by pre-tool-use hook "shell-guard": rm is not allowed from the agent; ask the user to delete files
The tool did not run. Do not retry the same call; change your approach, or tell the user what was blocked and why.
```

This follows Claude Code's PreToolUse convention: the reason reaches the model
unchanged, framed as coming from the harness, so the model can tell a policy
block from a tool failure. Write reasons for the model: say what is not allowed
and what to do instead. The UI gets a tool result that starts with `BLOCKED:`.
When a hook itself fails, the details are logged and the model is only told
that the hook failed to run. A command hook's name defaults to the command's
file name; programmatic hooks are named `embedded-1`, `embedded-2`, ...

Example: block `rm` in shell calls.

```sh
#!/bin/sh
req=$(cat)
if printf '%s' "$req" | jq -e '.arguments.command | test("(^|[;&| ])rm ")' >/dev/null; then
  echo "rm is not allowed from the agent; ask the user to delete files" >&2
  exit 2
fi
```

The hook runs as the agentd user with agentd's environment, so treat its
config like any other code you deploy.

### Programmatic hooks

Embedders can add Go hooks:

```go
srv.WithLoopHooks(agentd.LoopHooks{
    PreToolUse: []agentd.PreToolUseHook{
        func(ctx context.Context, c agentd.ToolCall) (agentd.ToolDecision, error) {
            if c.ToolName == "mcp_fs_write" && !strings.HasPrefix(path(c.Arguments), "/srv/work/") {
                return agentd.ToolDecision{Deny: true, Reason: "writes are limited to /srv/work"}, nil
            }
            return agentd.ToolDecision{}, nil
        },
    },
})
```

A returned error blocks the call. These run before the command hooks. The
older `PreTool` hook still exists and only observes.

## Known limits

- The `ToolInvoked` event and its `RequiresPermission` flag describe the call
  as the model proposed it, before hooks. The trace logs the same.
- Compaction keeps the marking only as well as the summarizer follows its
  note. A summarizer that restates an injected instruction in the user's part
  of the summary is not caught; the caution line covers only a missing section.
- Standalone TUI mode marks results the same way but has no hooks.
