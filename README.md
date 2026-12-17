# agent-monitor

**Drive and answer eight coding agent apps from your Mac, browser, or iPhone, with no cloud.**

agent-monitor is a local Go daemon (`cmd/agent-monitor`) paired with a Rust helper (`rust/am-helper`). It watches and drives Claude Code, Claude Desktop (Code and Cowork), Codex CLI, Codex Desktop, Cursor Desktop (Glass and Grok Build), Cursor CLI/ACP, OpenCode, and Pi over native sockets, hooks, RPC, and HTTP streams. When an agent asks for permission, hits an error, or finishes a turn, the request appears in the Web app, the macOS native app, and the iOS app. Your answer returns directly to the agent and closes the card on every other device. All transcripts, indexes, approvals, and tokens stay on your machine. A phone connects over Tailscale.

![agent-monitor Wave 5.1 architecture](docs/assets/architecture-wave5.svg)

Website: [agent-monitor-5xo.pages.dev](https://agent-monitor-5xo.pages.dev)

## 8-App Native Driving Matrix (Wave 5.1)

Every supported app uses its native zero-focus transport first and falls back to PTY/tmux or Accessibility only when needed.

| App | Primary Native Transport | Approvals | Follow-ups and Queue | Session and Runtime Controls |
|---|---|---|---|---|
| **Claude Code 2.1.348+** | `~/.claude/sessions/<pid>.json` UDS (live status, control, `from=agent` peer messaging) + tmux human prompts + `claude -p` `stream-json` + hooks | `PermissionRequest` / `PreToolUse` hooks, `can_use_tool` stdio, terminal key fallback | Human prompts over tmux (preserves `human` origin, approvals, `@file` attachments); UDS for `from=agent` peer frames; Claude native `queue-operation` tray (`send-now`, `edit`, `remove`) | Daemon roster inspection (`/api/claude/daemon-roster`), multi-profile login tracking, steer, interrupt, `/side`, `!` bash |
| **Claude Desktop (Code + Cowork)** | Cowork session and audit scanner + `claude://` deep links + AX fallback | Unified `/api/needs-you` cards (`waiting-input`, `limit-held`, AX bridge) | `claude://code/continue`, `claude://code/new`, `claude://cowork/new`, direct send | Cowork and Code-tab extra discovery (`/api/claude/cowork`), git worktree scan, deep link builder (`/api/claude/deeplink`) |
| **Codex CLI** | `codex app-server` JSON-RPC + `hooks.json` (`0.178.0`) | `PermissionRequest` hook (`/api/codex-hook`), app-server approval RPC | `Stop` / `SubagentStop` hook follow-up queue (`/api/codex-hooks/followup`), `turn/steer` | `thread/resume`, `turn/interrupt`, model and sandbox policy, account rate-limit RPC, `!` user shell items |
| **Codex Desktop (`ChatGPT.app`)** | `hooks.json` (`bin/install-codex-hooks.sh`) + `codex://threads/wake` + opt-in `codex-bridge` | Zero-focus `codex-hook:<id>` and `codex-bridge:<pid>:<req>` cards in `/api/needs-you` | `codex queue` + `codex://threads/wake/<uuid>` (`/api/codex-desktop/wake`), `Stop` follow-ups | Live bridge NDJSON control socket (`steer`, `interrupt`, `resolve_approval`, `rpc`) via `/api/codex-bridge/*` |
| **Cursor Desktop & Grok Build** | Bundled `daemon.cjs` Connect-RPC (`h2c` UDS) + `desktopBridge` UDS + hooks | `RespondToInteraction` (`ExecApproval`, `AskQuestion`, `CreatePlan`, `SwitchMode`, `McpAuth`, `McpElicitation`) | Native queue controls (`hold`, `cancel`, `reorder`, `edit`) via `/api/cursor-daemon/queue` | Create, fork, rename, delete sessions, interrupt turns, file checkpoint restore (`/api/cursor-daemon/checkpoints/restore`), stop/resume detection |
| **Cursor CLI & ACP** | `cursor-agent acp` stdio JSON-RPC + `cursor-agent-persist` sockets + hooks | `session/request_permission` ACP cards + hook preToolUse | Prompt delivery, queued turn tracking, ACP cancel | `session/resume`, `session/set_model`, `session/set_mode`, workspace-jailed `fs/*` via `os.OpenRoot`, persist socket discovery |
| **OpenCode** | HTTP REST + SSE (`/event`) + SQLite `opencode.db` / 1.1 JSON storage | `POST /session/:id/permissions/:id` + ACP fallback | `prompt_async`, slash `/command`, admin-gated `/shell` | Live SSE (`todo.updated`, `session.compacted`, `vcs.branch.updated`), `/diff`, `/todo`, `/children`, `/vcs`, `/file/status`, delete/rename |
| **Pi (`pi-mono`)** | `pi --mode rpc` JSONL + `~/.pi/agent/extensions/agent-monitor.ts` (`pi-ext`) | Policy engine in daemon (`run`, `deny`, fail-closed `held`) | `steer`, `follow_up`, `abort` over `pi-ext` long-poll or RPC | `compact`, `set_model`, `set_thinking_level`, `set_session_name`, `clone`, `new_session`, `bash`, steering/compaction/retry modes |

Other installed CLIs (`gemini`, `hermes`, `goose`, `kiro-cli`, `qwen`, `grok`, `amp`, `crush`, `aider`) are supported through built-in ACP entries, `~/.agent-monitor/acp-agents.json`, and terminal prompt matchers.

## Web, Mac, and iOS UX Highlights

![Zero-focus approval and turn-control pipeline](docs/assets/approvals-turn-control.svg)

- **Cursor Glass reading canvas**: Centered prose typography (`web/src/v3`), soft pill user messages, folded thinking streams (`Thought Xs`), grouped read/search steps, inline syntax-highlighted diff cards, and a slide-over Diff and Review drawer.
- **Continuous-Y WAAPI wave turn scrubber**: Right-edge turn rail on Web and Mac (`MessageJumpRail.tsx`) and native SwiftUI rail on iOS (`TurnScrubberRail.swift`). Piecewise-linear wave widths (`16 / 12 / 9 / 7 / 6 px` across distances `0..4`) glide with pointer or finger movement, display turn status (`ok`, `run`, `need`, `err`), and preview prompt and step counts before jumping.
- **Unified `/api/needs-you` inbox**: Every surface renders one oldest-first FIFO queue covering hook approvals, `codex-hook:`, `codex-bridge:`, `cursor-daemon:` interactions, MCP prompts, terminal questions, stopped Cursor/Claude Desktop sessions, and driven errors. Answering on one device closes the card everywhere over `/ws`.
- **Biometric policy and audit proofs**: iPhone Face ID signs requests with a Secure Enclave P-256 key (`X-AM-Bio`). Paired HTTPS browsers sign with WebAuthn Passkeys (`X-AM-Passkey`). The Mac app gates approvals with Touch ID. Medium and high risk prompts require a signature by default, low/medium approvals can use a 10-minute session trust window, deny requires no signature, and every decision stores a verifiable proof at `GET /api/approvals/{id}/proof`.
- **Native macOS app (`desk/agent-monitor.app`)**: Translucent sidebar vibrancy, a Menu Bar popover (`MenuBarController.swift`), a global Quick Switcher HUD (`QuickSwitcher.swift`), an auto-showing Approvals window (`Approvals.swift`), and actionable macOS notifications (`Allow`, `Deny`, `Resume`, inline `Reply`).
- **Native iOS app (`ios/AgentMonitor`)**: Native `TabView` (`Now`, `Threads`, `Tasks`, `Usage`), `Wave5ToolsSheet.swift` for per-app controls, `TurnScrubberRail.swift`, multi-machine fleet views, and Lock Screen / Dynamic Island Live Activities with Approve, Deny, and Resume intents.

![agent-monitor end-to-end flow](docs/assets/flow.svg)

## Requirements

| Need | Why |
|---|---|
| macOS or Linux | The Go daemon and Rust `am-helper` run on both. The Mac app (`desk/`) and Desktop AX helpers are macOS only. |
| Go toolchain (version in `go.mod`) | Builds `cmd/agent-monitor`. `web/dist` is committed, so Node is only needed for web edits. |
| Rust (`cargo`) | Builds `rust/am-helper`. The daemon exits without a matching `am-helper` binary next to it. |
| tmux (optional for native transports) | Used for terminal-hosted sessions and remote terminal sessions started from New thread. |
| Tailscale (optional) | Needed only to reach the daemon from your phone or across multiple machines. |
| Xcode / Command Line Tools | Optional: needed for `desk/build.sh` (Mac app) and `ios/` (iOS app). |

## Quick Start

```bash
git clone https://github.com/RO-29/agent-monitor.git
cd agent-monitor
go build -o agent-monitor ./cmd/agent-monitor   # web/dist is committed, so no Node is needed
rust/am-helper/build.sh "$PWD"                  # builds am-helper next to the Go binary
./agent-monitor install                         # wires hooks and MCP entries into found agent CLIs
./agent-monitor                                 # starts daemon on http://127.0.0.1:7777
```

Open `http://127.0.0.1:7777`. Start a terminal agent with the session host:

```bash
tmux new -s work
./agent-monitor run claude        # or codex, cursor-agent, opencode, pi
```

Daemon lifecycle:

```bash
agent-monitor            # run daemon in foreground
agent-monitor stop       # stop only the listen-port owner
agent-monitor restart    # stop, then start
agent-monitor doctor     # check helper, hooks, sockets, and agent binaries
```

Do not run `pkill -f agent-monitor`. That command kills `mcp-perm-server` children started by Claude and Codex, and those CLIs do not reconnect their MCP transport.

### Optional Mac App and Phone Access

- **Mac app**: `./desk/build.sh` builds `agent-monitor.app` and copies it to `/Applications` or `~/Applications`. Nothing registers at login.
- **Phone over Tailscale**: Start the daemon with `AGENT_MONITOR_BIND=<tailscale-ip> ./agent-monitor`. On the Mac, open Settings, Devices, add a device, and open the one-time pair link on the phone.

## Copy-Paste Examples (Wave 5.1)

More examples live in [docs/EXAMPLES.md](docs/EXAMPLES.md).

### 1. Wire Codex 0.178.0 Hooks (Zero-Focus Approvals and Follow-ups)

`bin/install-codex-hooks.sh` backs up `~/.codex/hooks.json` and appends `codex-hook.sh` entries for `PermissionRequest`, `Stop`, `SubagentStop`, `SessionStart`, `SessionEnd`, `UserPromptSubmit`, `Interrupt`, `PreToolUse`, and `PostToolUse` without reordering existing hooks:

```bash
./bin/install-codex-hooks.sh --dry-run          # preview exact diff without writing
./bin/install-codex-hooks.sh                    # apply idempotently
curl -s http://127.0.0.1:7777/api/codex-hooks/status | jq .
```

### 2. Opt-in `agent-monitor codex-bridge` Wrapper

`codex-bridge` is a transparent stdio NDJSON JSON-RPC proxy that opens a local Unix control socket under `~/.agent-monitor/codex-bridge/` so agent-monitor can observe turns, resolve approvals, steer, and interrupt Codex Desktop app-server sessions without Accessibility:

```bash
# Point a custom Codex CLI wrapper or test invocation through the bridge:
agent-monitor codex-bridge app-server

# Inspect live bridges and steer or interrupt an active turn:
curl -s http://127.0.0.1:7777/api/codex-bridge/status | jq .
curl -s -X POST http://127.0.0.1:7777/api/codex-bridge/action \
  -H 'Content-Type: application/json' \
  -d '{"action":"steer","threadId":"<uuid>","text":"Run unit tests after that edit"}'
```

### 3. Inspect Wave 5 Capabilities Across All Eight Apps

```bash
curl -s http://127.0.0.1:7777/api/wave5/capabilities | jq .
curl -s http://127.0.0.1:7777/api/thread/<thread-id>/capabilities | jq .
```

### 4. Drive Cursor / Grok Build `daemon.cjs` Over Connect-RPC

```bash
# Check discovered bundled runtime and supervisor status:
curl -s http://127.0.0.1:7777/api/cursor-daemon/status | jq .

# Start daemon.cjs supervisor (uses discovered Grok Build or Cursor bundle):
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/start \
  -H 'Content-Type: application/json' \
  -d '{"authMode":"pushed"}'

# Create a session, send a turn, inspect queued turns, and answer pending interactions:
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/sessions \
  -H 'Content-Type: application/json' \
  -d '{"action":"create","workspacePath":"/path/to/repo","title":"Fix auth middleware"}'

curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/send \
  -H 'Content-Type: application/json' \
  -d '{"action":"send","sessionId":"<sid>","message":"Add tests for token expiry"}'

curl -s "http://127.0.0.1:7777/api/cursor-daemon/queue?sessionId=<sid>" | jq .
curl -s "http://127.0.0.1:7777/api/cursor-daemon/interactions?sessionId=<sid>" | jq .

curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/respond \
  -H 'Content-Type: application/json' \
  -d '{"sessionId":"<sid>","interactionId":"<iid>","kind":"exec_approval","approved":true}'

# Preview or restore file checkpoints back to turn N:
curl -s -X POST http://127.0.0.1:7777/api/cursor-daemon/checkpoints/restore \
  -H 'Content-Type: application/json' \
  -d '{"sessionId":"<sid>","baseTurnCount":2,"dryRun":true}'
```

### 5. Claude Roster, Cowork, and Deep Links

```bash
curl -s http://127.0.0.1:7777/api/claude/daemon-roster | jq .
curl -s http://127.0.0.1:7777/api/claude/cowork | jq .
curl -s -X POST http://127.0.0.1:7777/api/claude/deeplink \
  -H 'Content-Type: application/json' \
  -d '{"kind":"code-new","folder":"/path/to/repo","prompt":"Check failing tests","open":false}'
```

### 6. Codex Hook Approvals, Follow-ups, and Zero-Focus Desktop Wake

```bash
# List and decide pending Codex PermissionRequest hooks:
curl -s http://127.0.0.1:7777/api/codex-hooks/pending | jq .
curl -s -X POST http://127.0.0.1:7777/api/codex-hooks/resolve \
  -H 'Content-Type: application/json' \
  -d '{"id":"<perm-id>","allow":true}'

# Queue a follow-up injected cleanly when the current turn hits Stop:
curl -s -X POST http://127.0.0.1:7777/api/codex-hooks/followup \
  -H 'Content-Type: application/json' \
  -d '{"sessionId":"<uuid>","prompt":"Summarize changed files and run vet"}'

# Queue and wake an idle Codex Desktop thread without stealing focus:
curl -s -X POST http://127.0.0.1:7777/api/codex-desktop/wake \
  -H 'Content-Type: application/json' \
  -d '{"threadId":"<uuid>","message":"Continue with step 2"}'
```

### 7. OpenCode HTTP/SSE and Pi RPC / Extension Controls

```bash
# OpenCode live VCS, file status, diff, todos, and slash commands:
curl -s "http://127.0.0.1:7777/api/opencode/global/health" | jq .
curl -s "http://127.0.0.1:7777/api/opencode/vcs?id=<session-id>" | jq .
curl -s "http://127.0.0.1:7777/api/opencode/session/<session-id>/diff" | jq .
curl -s "http://127.0.0.1:7777/api/opencode/session/<session-id>/todo" | jq .
curl -s -X POST "http://127.0.0.1:7777/api/opencode/session/<session-id>/command" \
  -H 'Content-Type: application/json' \
  -d '{"command":"compact","arguments":""}'

# Pi watched or driven session steering, model/thinking control, and compaction:
curl -s -X POST "http://127.0.0.1:7777/api/pi/session/<session-id>/steer" \
  -H 'Content-Type: application/json' \
  -d '{"text":"Focus on the failing parser test first"}'
curl -s -X POST "http://127.0.0.1:7777/api/pi/session/<session-id>/command" \
  -H 'Content-Type: application/json' \
  -d '{"kind":"set_thinking_level","level":"high"}'
```

### 8. MCP Tools Exposed to Every Agent

The `am-helper` MCP server gives Claude, Codex, and ACP sessions local tools over stdio:

- **History search (read-only)**: `search_sessions`, `session_context`
- **Agent-to-agent coordination**: `who_am_i`, `list_agents`, `register_self`, `read_pane`, `talk_to_agent`, `reply_to_talk`
- **Subagent delegation (driven threads)**: `delegate_task`, `wait_tasks`, `task_status`
- **Human-in-the-loop prompts**: `permission_prompt`, `request_secret` (one-read named pipe), `run_interactive` (real TTY prompt card)

## Core Capabilities

### Workspace, Search, and Fleet

- **One session list**: Watched sessions (terminal or desktop apps) and driven sessions (started from New thread) share one list grouped into Needs you, Working, Ready, and Settled. Sessions settle automatically after 24 hours idle.
- **Full-text transcript search (`search.db`)**: SQLite FTS5 plus trigram index over prompts, replies, commands, tool outputs, errors, and file paths with chips (`agent:`, `repo:`, `tool:`, `kind:`, `file:`, `is:error`, `since:`, `until:`). Opening a hit jumps to the exact turn and highlights the matched block.
- **Multi-machine fleet**: Pair peer machines to merge their thread lists (`/api/fleet/threads`) and subscription usage (`/api/fleet/usage`) into one workspace with per-machine View only or Full grants.
- **Multi-profile Claude logins**: Reads `~/.claude`, `~/.claude-*`, and `AGENT_MONITOR_CLAUDE_DIRS`, tracks usage per subscription account, and resumes threads under their owning config directory.

### Driven Agents, Subagents, Git, and Schedules

- **Workspaces**: Run driven threads **Here**, in a **Worktree** (`~/.agent-monitor/wt/` on `am/<slug>-<id>`), or **Read-only** (strict read-only Bash allowlist for Claude, read-only sandbox for Codex, plan mode for ACP).
- **Subagent lineage**: Driven agents delegate work up to depth 2 (max 8 concurrent children per parent, 32 per root). Child permissions never exceed parent permissions, and child output returns fenced as untrusted data.
- **Git panel and Review drawer**: Private-index checkpoints (`refs/am/cp/<thread>/...`), inline diff cards, safe checkpoint restore, commit with your own git config and hooks, push (blocked on main/master/default branch), Create PR (`gh pr create`), `git merge-tree` worktree merge, and read-only review subagents.
- **Spend limits, Templates, and Schedules**: Per-thread and per-day USD caps (80% warning, 100% interrupt with Allow once override), variable templates (`{{cwd}}`, `{{branch}}`, `{{date}}`), and in-daemon 5-field cron schedules.

### Terminal, Session Host, and Shell Functions

- **Browser terminal**: `$SHELL -l` on a PTY per thread, capped at 6 concurrent shells, loopback-only by default unless `remoteTerminal` is enabled for paired devices.
- **Session host (`agent-monitor run`)**: Relays your terminal transparently with Ctrl-Z job control (`__pty-leader`) and exposes `~/.agent-monitor/hosts/<id>.sock` (mode `0600`) for screen capture and key delivery, with or without tmux.
- **Zsh integration**: Add `source /path/to/agent-monitor/bin/shell-functions.zsh` to `~/.zshrc` so interactive `claude` and `codex` runs wrap through `am-helper run` while pipes and `-p` bypass it.

## Linux

The Go daemon and `am-helper` target Linux with tmux. Supported: daemon, Web UI, tmux and session-host sessions, hooks, MCP, search, approvals, pairing, fleet, schedules, and Wave 5 CLI transports (Claude UDS, Codex hooks, OpenCode HTTP, Pi RPC). macOS-only items are `desk/agent-monitor.app`, Desktop AX bridges, Touch ID (use WebAuthn Passkeys instead), and iOS signing.

## Security Model

- **Loopback plus local token**: The daemon listens on `127.0.0.1` and writes `~/.agent-monitor/local-token` (mode `0600`) on start. Hooks, CLI, `am-helper`, and `desk` send `X-AM-Local`. Proxied loopback writes without the token must sign in as remote callers. Set `AGENT_MONITOR_LOCAL_STRICT=1` to enforce the check on all loopback hosts.
- **Remote devices**: Remote access requires a paired device token (`amd_...`, stored hashed in `devices.db`) or password sign-in (`am_auth` session cookie). Admin routes require a paired device, and `requireDeviceToken` disables password sign-in remotely.
- **Host and Origin guards**: Requests must match an IP literal, `localhost`, or `AGENT_MONITOR_ALLOWED_HOSTS` (blocks DNS rebinding). Browser reads and writes to `/api/` and `/ws` enforce same-origin checks.
- **Secrets and privacy**: Never reads browser cookies, Electron tokens, Cursor auth keys in `state.vscdb`, or Keychain credentials. `request_secret` hands secrets to agents over a single-read named pipe so values stay out of transcripts and disk.

See [docs/V3-SPEC.md](docs/V3-SPEC.md) for known limits (including loopback authority scope and per-agent read-only enforcement).

## Environment Variables

| Variable | Use |
|---|---|
| `AGENT_MONITOR_PORT` | Daemon port (default `7777`). Used by CLI, MCP helper, and hooks. |
| `AGENT_MONITOR_BIND` | Extra bind address besides `127.0.0.1`, such as a private Tailscale IP. |
| `AGENT_MONITOR_HOME` | State folder (default `~/.agent-monitor`). Use a separate folder for a test daemon. |
| `AGENT_MONITOR_PASSWORD` | Remote password (else first line of `~/.agent-monitor/password`). |
| `AGENT_MONITOR_ALLOWED_HOSTS` | Comma-separated extra allowed Host headers (for example behind a reverse proxy). |
| `AGENT_MONITOR_PAIR_BASE` | Base URL for device pairing links (for example `https://mac.example.com`). |
| `AGENT_MONITOR_LOCAL_STRICT` | `1` enforces `X-AM-Local` or auth on all loopback write routes. |
| `AGENT_MONITOR_VAPID_SUB` | Web Push `mailto:` or `https://` contact URL. |
| `AGENT_MONITOR_CLAUDE_DIRS` | Colon-separated extra Claude config dirs (`~/.claude*` are auto-detected). |
| `AGENT_MONITOR_CLAUDE_BIN` | Override path for the `claude` binary. |
| `AGENT_MONITOR_CODEX_BIN` | Override path for the `codex` binary. |
| `AGENT_MONITOR_GH_BIN` | Override path for `gh` used by Create PR. |
| `AGENT_MONITOR_MCP_BIN` | Override binary used by driven agents for `mcp-perm-server`. |
| `AGENT_MONITOR_SEARCH` | `0` disables the transcript search indexer. |
| `AGENT_MONITOR_ENRICH` | `1` enables optional LLM chapter enrichment on startup. |
| `AGENT_MONITOR_NO_RESUME` | `1` skips automatic continuation of interrupted driven runs after restart. |
| `AGENT_MONITOR_NO_TMUX_BADGES` | `1` disables `@am_badge` tmux window status markers. |
| `AGENT_MONITOR_URL` | Daemon URL for hooks and `agent-monitor.app`. |
| `AGENT_MONITOR_TOKEN` | Bearer token for `agent-monitor.app` talking to a remote daemon. |

## Repository Layout

| Folder | Content |
|---|---|
| `cmd/agent-monitor` | Go daemon, Wave 5 native drivers, orchestrator, approvals, search, fleet |
| `rust/am-helper` | Native Rust helper: `run`, `__pty-leader`, `mcp-perm-server`, `hook claude\|codex` |
| `web` | React 18 + Vite + TypeScript Cursor Glass Workspace (`web/dist` embedded in Go) |
| `desk` | Native macOS Swift app (`agent-monitor.app`): vibrancy, Menu Bar, Quick Switcher, Approvals, AX |
| `ios` | Native SwiftUI iPhone and iPad app plus Lock Screen / Dynamic Island widgets |
| `cursor-ext` | Zero-dependency local Cursor bridge extension |
| `bin` | Hooks (`claude-hook.sh`, `codex-hook.sh`, `cursor-hook.sh`), installers, build and privacy checks |
| `docs` | Architecture, API spec, examples, roadmap, change log, animated SVG diagrams |
| `e2e` | End-to-end smoke tests |

## Documentation

- [docs/DESIGN.md](docs/DESIGN.md): Architecture overview, native transport hierarchy, and design invariants.
- [docs/V3-SPEC.md](docs/V3-SPEC.md): Full HTTP, WebSocket, SSE, MCP, and Wave 5 API specification.
- [docs/EXAMPLES.md](docs/EXAMPLES.md): Copy-paste CLI, hook, bridge, and REST recipes across all eight apps.
- [docs/ROADMAP.md](docs/ROADMAP.md): Completed Waves 1 through 5.1 and planned Wave 6 milestones.
- [docs/CHANGES.md](docs/CHANGES.md): Release notes and branch history.
- [docs/codex-ipc.md](docs/codex-ipc.md): Codex `0.178.0` hook, wake, and app-server bridge architecture.
- [rust/am-helper/PROTOCOL.md](rust/am-helper/PROTOCOL.md): Native helper protocol contract.
- [CONTRIBUTING.md](CONTRIBUTING.md): Build commands, CSS collision check, tests, and privacy rules.

## License

MIT.
