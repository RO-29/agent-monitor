# Examples and Recipes (Wave 5.1)

Copy-paste commands for wiring hooks, driving all eight coding agent apps, checking capabilities, and using the CLI and MCP tools. All curl examples assume the daemon runs on `http://127.0.0.1:7777`.

If `AGENT_MONITOR_LOCAL_STRICT=1` is enabled, include `-H "@$HOME/.agent-monitor/local-token.hdr"` on write requests.

## 1. First-Time Setup and Health Checks

```bash
# Build Go daemon and Rust am-helper:
go build -o agent-monitor ./cmd/agent-monitor
rust/am-helper/build.sh "$PWD"

# Preview wiring changes without writing files:
./agent-monitor wire --dry

# Apply wiring and verify installation health:
./agent-monitor install
./agent-monitor doctor

# Inspect daemon health and aggregate Wave 5 capabilities:
curl -s http://127.0.0.1:7777/api/health | jq .
curl -s http://127.0.0.1:7777/api/wave5/capabilities | jq .
```

## 2. Unified Approvals Inbox (`/api/needs-you`)

```bash
# List all waiting items across all eight apps in FIFO order:
curl -s http://127.0.0.1:7777/api/needs-you | jq .

# Decide any pending approval, including Wave 5 prefixed IDs
# (codex-hook:<id>, codex-bridge:<pid>:<req>, cursor-daemon:<sid>:<iid>):
curl -s -X POST "http://127.0.0.1:7777/api/approvals/<approval-id>/decide" \
  -H 'Content-Type: application/json' \
  -d '{"behavior":"allow","surface":"cli"}'

# Deny with feedback message:
curl -s -X POST "http://127.0.0.1:7777/api/approvals/<approval-id>/decide" \
  -H 'Content-Type: application/json' \
  -d '{"behavior":"deny","message":"Use a read-only query instead"}'

# Verify the stored biometric signature proof for a decided approval:
curl -s "http://127.0.0.1:7777/api/approvals/<approval-id>/proof" | jq .
```

## 3. Claude Code and Claude Desktop (Code + Cowork)

```bash
# List live Claude Code daemon workers (<tmpDir>/cc-daemon-<uid>/*/roster.json):
curl -s http://127.0.0.1:7777/api/claude/daemon-roster | jq .

# List Claude Desktop Cowork sessions, waiting-input items, limit-held items, and git worktrees:
curl -s http://127.0.0.1:7777/api/claude/cowork | jq .

# Build a validated claude:// deep link (set "open": true to open in Claude Desktop):
curl -s -X POST http://127.0.0.1:7777/api/claude/deeplink \
  -H 'Content-Type: application/json' \
  -d '{"kind":"code-new","folder":"/path/to/repo","prompt":"Review git status","open":false}'

# Supported deep link kinds: resume, code-needs-input, code-continue, code-new, cowork-new.

# List discovered Claude config directories and login profiles:
curl -s http://127.0.0.1:7777/api/claude/profiles | jq .
```

## 4. Codex CLI and Codex Desktop (`hooks.json`, Wake, and `codex-bridge`)

```bash
# Install Codex 0.178.0 hooks without modifying or reordering existing entries:
./bin/install-codex-hooks.sh --dry-run
./bin/install-codex-hooks.sh

# Inspect hook wiring, active sessions, and pending hook permissions:
curl -s http://127.0.0.1:7777/api/codex-hooks/status | jq .
curl -s http://127.0.0.1:7777/api/codex-hooks/pending | jq .

# Resolve a pending PermissionRequest hook:
curl -s -X POST http://127.0.0.1:7777/api/codex-hooks/resolve \
  -H 'Content-Type: application/json' \
  -d '{"id":"<perm-id>","allow":true}'

# Queue a follow-up prompt delivered automatically on the Stop hook:
curl -s -X POST http://127.0.0.1:7777/api/codex-hooks/followup \
  -H 'Content-Type: application/json' \
  -d '{"sessionId":"<thread-uuid>","prompt":"Run go vet and report results"}'

# Queue a message and wake an idle Codex Desktop thread via codex://threads/wake/<uuid>:
curl -s -X POST http://127.0.0.1:7777/api/codex-desktop/wake \
  -H 'Content-Type: application/json' \
  -d '{"threadId":"<thread-uuid>","message":"Proceed with phase 2"}'
```

Opt-in `codex-bridge` stdio JSON-RPC proxy:

```bash
# Launch real codex app-server behind the transparent NDJSON bridge:
agent-monitor codex-bridge app-server

# Inspect active bridge sockets:
curl -s http://127.0.0.1:7777/api/codex-bridge/status | jq .

# Actions: steer | interrupt | resolve_approval | rpc
curl -s -X POST http://127.0.0.1:7777/api/codex-bridge/action \
  -H 'Content-Type: application/json' \
  -d '{"action":"interrupt","threadId":"<thread-uuid>","turnId":"<turn-id>"}'
```

## 5. Cursor Desktop, Grok Build (`daemon.cjs`), and Cursor CLI

```bash
# Inspect discovered daemon.cjs runtime, capabilities, and persist sessions:
curl -s http://127.0.0.1:7777/api/cursor-daemon/status | jq .

# Start the daemon.cjs supervisor:
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/start \
  -H 'Content-Type: application/json' \
  -d '{"authMode":"pushed"}'

# List or manage sessions (action: create | fork | set_title | delete):
curl -s http://127.0.0.1:7777/api/cursor-daemon/sessions | jq .
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/sessions \
  -H 'Content-Type: application/json' \
  -d '{"action":"create","workspacePath":"/path/to/repo","title":"Refactor router"}'

# Send a turn or interrupt (action: send | interrupt):
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/send \
  -H 'Content-Type: application/json' \
  -d '{"action":"send","sessionId":"<sid>","message":"Explain the middleware chain"}'

# Manage queued turns (action: hold | cancel | reorder | edit):
curl -s "http://127.0.0.1:7777/api/cursor-daemon/queue?sessionId=<sid>" | jq .
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/queue \
  -H 'Content-Type: application/json' \
  -d '{"action":"hold","sessionId":"<sid>","turnId":"<turn-id>","hold":true}'

# List and answer pending interactions (exec_approval | ask_question | create_plan | switch_mode | mcp_auth):
curl -s "http://127.0.0.1:7777/api/cursor-daemon/interactions?sessionId=<sid>" | jq .
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/respond \
  -H 'Content-Type: application/json' \
  -d '{"sessionId":"<sid>","interactionId":"<iid>","kind":"switch_mode","queryId":1,"approved":true}'

# Restore file checkpoints (set dryRun: false to apply):
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/checkpoints/restore \
  -H 'Content-Type: application/json' \
  -d '{"sessionId":"<sid>","baseTurnCount":1,"dryRun":true}'

# Stop the supervised daemon cleanly:
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/stop
```

## 6. OpenCode HTTP and SSE Controls

```bash
# Check active OpenCode server health, VCS branch, and changed files:
curl -s "http://127.0.0.1:7777/api/opencode/global/health" | jq .
curl -s "http://127.0.0.1:7777/api/opencode/vcs?id=<session-id>" | jq .
curl -s "http://127.0.0.1:7777/api/opencode/file/status?id=<session-id>" | jq .

# Inspect session diff, todo list, and child sessions:
curl -s "http://127.0.0.1:7777/api/opencode/session/<session-id>/diff" | jq .
curl -s "http://127.0.0.1:7777/api/opencode/session/<session-id>/todo" | jq .
curl -s "http://127.0.0.1:7777/api/opencode/session/<session-id>/children" | jq .

# Rename or delete a session:
curl -s -X PATCH "http://127.0.0.1:7777/api/opencode/session/<session-id>" \
  -H 'Content-Type: application/json' \
  -d '{"title":"Fix SSE reconnect"}'

# Run a slash command or admin-gated shell command inside the session:
curl -s -X POST "http://127.0.0.1:7777/api/opencode/session/<session-id>/command" \
  -H 'Content-Type: application/json' \
  -d '{"command":"review","arguments":"HEAD~1"}'
curl -s -X POST "http://127.0.0.1:7777/api/opencode/session/<session-id>/shell" \
  -H 'Content-Type: application/json' \
  -d '{"command":"git status -s"}'
```

## 7. Pi RPC and Extension Controls

```bash
# Watched (pi-ext) or driven (pi --mode rpc) actions:
# steer | follow_up | abort | compact | set_model | set_thinking_level | set_session_name
curl -s -X POST "http://127.0.0.1:7777/api/pi/session/<session-id>/steer" \
  -H 'Content-Type: application/json' \
  -d '{"text":"Check edge cases in the lexer"}'

curl -s -X POST "http://127.0.0.1:7777/api/pi/session/<session-id>/command" \
  -H 'Content-Type: application/json' \
  -d '{"kind":"set_thinking_level","level":"high"}'

# Driven Pi RPC controls: clone | new-session | name | bash | steering-mode | follow-up-mode | auto-compaction | auto-retry
curl -s -X POST "http://127.0.0.1:7777/api/pi/session/<session-id>/auto-compaction" \
  -H 'Content-Type: application/json' \
  -d '{"enabled":true}'
```

## 8. Terminal CLI and Agent-to-Agent Talk

```bash
agent-monitor list                              # list active panes and session hosts
agent-monitor id                                # print current pane or host agent ID
agent-monitor resolve <alias-or-prefix>         # resolve target to canonical ID
agent-monitor name <target> backend-api         # assign a short alias
agent-monitor send backend-api "Run API tests"  # prompts Allow/Deny unless --no-confirm
agent-monitor read backend-api 60               # read last 60 lines from pane or host
agent-monitor keys backend-api Escape           # send named keys
```

## 9. Multi-Agent MCP Tool Calls

Every Claude, Codex, and ACP session wired with `agent-monitor` receives these MCP tools:

```json
// Search past transcripts on this Mac:
{"tool": "search_sessions", "arguments": {"query": "migration timeout", "agent": "claude", "since": "7d", "limit": 10}}

// Read surrounding turns from a hit:
{"tool": "session_context", "arguments": {"sessionId": "claude:<uuid>", "turn": 12, "around": 2}}

// Ask a peer agent and wait for its explicit reply:
{"tool": "talk_to_agent", "arguments": {"to": "backend-api", "message": "Which port does auth bind?", "wait_for_reply": true}}

// Delegate a read-only review task (driven threads only):
{"tool": "delegate_task", "arguments": {"title": "Review auth diff", "prompt": "Audit auth.go changes", "agent": "codex", "workspace": "read-only"}}
```
