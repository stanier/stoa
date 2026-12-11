#!/usr/bin/env bash
# agent-init.sh: non-interactive start-of-session check for coding agents
# (and humans) working on stoa. It never prompts and never touches your
# config, secrets or data directories; scripts/init.sh is the interactive
# first-time setup wizard and is a different thing.
#
# What it does:
#   1. prints where you are: branch, last commits, uncommitted changes
#   2. builds every Go package
#   3. runs the fast unit tests for the agent core
#   4. runs the end-to-end smoke check (real agentd + MCP servers against a
#      scripted fake model; no API keys or network needed)
#   5. prints which features in docs/agent/features.json still fail
#
# Usage: scripts/agent-init.sh [--full]
#   --full  run the whole e2e suite and `go test ./...` instead of the smoke set
#
# Exit status is non-zero if the build or any test fails: fix that before
# starting new work, because a broken tree hides the effect of your change.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
GO=${GO:-go}
full=false
[[ "${1:-}" == "--full" ]] && full=true

section() { printf '\n== %s ==\n' "$*"; }

section "where you are"
pwd
git status --short --branch | head -20
git log --oneline -5

section "build"
$GO build ./...

if $full; then
	section "unit tests (all packages)"
	$GO test ./...
	section "end-to-end tests (full suite)"
	$GO test -tags e2e -count=1 ./e2e/...
else
	section "unit tests (agent core)"
	$GO test ./internal/agentd/... ./internal/agentproto/... ./internal/llm/... ./internal/compaction/... ./e2e/...
	section "end-to-end smoke"
	$GO test -tags e2e -count=1 -run 'TestAgentd_(PlainReply|MCPToolRoundTrip|PermissionApproved)$' ./e2e/
fi

section "features not yet passing (docs/agent/features.json)"
if command -v jq >/dev/null; then
	jq -r '.features[] | select(.passes == false) | "- \(.id): \(.description)"' docs/agent/features.json
else
	echo "(install jq to list them; or read docs/agent/features.json)"
fi

section "latest progress notes (docs/agent/progress.md)"
sed -n '/^## /,$p' docs/agent/progress.md | head -40

echo
echo "agent-init: ok"
