# agent-monitor

**Watch and drive every coding agent from your Mac, browser, or iPhone, with no cloud.**

agent-monitor is a local Go daemon (`cmd/agent-monitor`) paired with a Rust helper (`rust/am-helper`). It connects to Claude Code, Claude Desktop (Code and Cowork), Codex CLI, Codex Desktop, Cursor, Grok Build, OpenCode, Pi, and Hermes/ACP agents over native sockets, hooks, RPC, and HTTP streams. When an agent asks for permission, hits an error, or finishes a turn, the card appears in the Mac Desk app, the Web app, and the iOS app. Your answer goes straight back to the agent and closes the card on every device. All transcripts, indexes, approvals, and tokens stay on your machine.

Website: [agent-monitor-app.pages.dev](https://agent-monitor-app.pages.dev)

![agent-monitor architecture and live approval flow](docs/assets/flow.svg)

## Quick Start

```bash
git clone https://github.com/RO-29/agent-monitor.git
cd agent-monitor
go build -o agent-monitor ./cmd/agent-monitor   # web/dist is committed, so no Node is needed
rust/am-helper/build.sh "$PWD"                  # builds required am-helper next to the Go binary
./agent-monitor install                         # wires hooks and MCP entries into found agent CLIs
./agent-monitor                                 # starts daemon on http://127.0.0.1:7777
```

Open `http://127.0.0.1:7777`. To wrap a terminal session:

```bash
tmux new -s work
./agent-monitor run claude        # or codex, cursor-agent, opencode, pi
```

Daemon commands:

```bash
agent-monitor            # run daemon in foreground
agent-monitor stop       # stop only the listen-port owner
agent-monitor restart    # stop, then start
agent-monitor doctor     # check helper, hooks, sockets, and agent binaries
```

Do not run `pkill -f agent-monitor`. That command kills `mcp-perm-server` children started by Claude and Codex, and those CLIs do not reconnect their MCP transport.

- **Mac Desk app**: Run `./desk/build.sh` to build `agent-monitor.app` into `/Applications` or `~/Applications`. Nothing registers at login.
- **iPhone over Tailscale**: Start the daemon with `AGENT_MONITOR_BIND=<tailscale-ip> ./agent-monitor`. Open Settings, Devices, add a device, and open the one-time pair link on your phone.

## Visual Tour

All screenshots below use built-in mock sample data (`?mock=1`).

### Unified Workspace, Live Transcripts, and Subagents

![agent-monitor workspace with live transcript, subagents, and queue](docs/assets/shots/workspace-desktop-dark.png)

### Zero-Focus Approvals on Desktop and iPhone

| Desktop Approval Card | iPhone Approval Card |
|---|---|
| ![Desktop high-risk approval card](docs/assets/shots/approval-desktop-dark.png) | ![iPhone approval card and composer](docs/assets/shots/approval-phone-dark.png) |

## Supported Agents

Every supported app uses its native zero-focus transport first and falls back to PTY/tmux or Accessibility only when needed.

| Agent | Native Transport | Approvals | Turn & Session Control |
|---|---|---|---|
| **Claude Code** | `~/.claude/sessions/<pid>.json` UDS + tmux human prompts + `stream-json` + hooks | `PermissionRequest` / `PreToolUse` hooks, `can_use_tool` | Native queue tray, steer, interrupt, `/side`, `!` bash, multi-profile logins |
| **Claude Desktop** | Cowork scanner + `claude://` deep links + AX fallback | Unified `/api/needs-you` cards | `claude://code/continue`, `claude://code/new`, worktree scan |
| **Codex CLI** | `codex app-server` JSON-RPC + `hooks.json` | `PermissionRequest` hook, app-server RPC | `Stop` follow-up queue, `turn/steer`, `thread/resume`, rate-limit RPC |
| **Codex Desktop** | `hooks.json` + `codex://threads/wake` + opt-in `codex-bridge` | Zero-focus `codex-hook:` and `codex-bridge:` cards | Wake idle threads, NDJSON bridge steer and interrupt |
| **Cursor & Grok Build** | Bundled `daemon.cjs` Connect-RPC (`h2c` UDS) + `desktopBridge` + hooks | `RespondToInteraction` (`ExecApproval`, `AskQuestion`, `CreatePlan`, `SwitchMode`) | Queue (`hold`, `cancel`, `reorder`, `edit`), fork, file checkpoint restore |
| **Cursor CLI & ACP** | `cursor-agent acp` stdio JSON-RPC + persist sockets + hooks | `session/request_permission` + hooks | Resume, model/mode switch, workspace-jailed `fs/*` |
| **OpenCode** | HTTP REST + SSE (`/event`) + SQLite | `POST /session/:id/permissions/:id` | Live SSE, `/diff`, `/todo`, `/vcs`, slash commands |
| **Pi (`pi-mono`)** | `pi --mode rpc` JSONL + `pi-ext` | Daemon policy engine (`run`, `deny`, fail-closed `held`) | `steer`, `follow_up`, `abort`, `compact`, thinking level |
| **Hermes & ACP CLIs** | Built-in ACP entries + `~/.agent-monitor/acp-agents.json` | ACP permission cards + terminal matchers | `gemini`, `hermes`, `goose`, `kiro-cli`, `qwen`, `grok`, `amp`, `crush`, `aider` |

## Key Features

- **Live transcripts and subagents**: One session list grouped into Needs you, Working, Ready, and Settled. Running subagents appear in a live tree so waiting parents never look stuck.
- **Unified approvals and biometric proofs**: One oldest-first `/api/needs-you` inbox across every agent. Medium and high risk prompts can require Touch ID (Mac), Face ID (iOS Secure Enclave), or WebAuthn Passkeys (Web), with verifiable proofs at `GET /api/approvals/{id}/proof`.
- **Continue in... and Resume All**: Hand off a thread between agents or resume stopped sessions across your workspace without losing context.
- **Mac Desk, Web, and iOS**: Native macOS app (`desk/`) with Menu Bar popover and Quick Switcher HUD, embedded Cursor Glass Web app with right-edge turn scrubber, and native SwiftUI iOS app with Lock Screen and Dynamic Island Live Activities.
- **Multi-machine Tailscale fleet**: Pair peer Macs or Linux hosts to merge thread lists (`/api/fleet/threads`) and subscription usage (`/api/fleet/usage`) into one workspace.
- **Full-text transcript search**: Local SQLite FTS5 + trigram index (`search.db`) with filter chips (`agent:`, `repo:`, `tool:`, `file:`, `is:error`, `since:`) and read-only MCP tools (`search_sessions`, `session_context`).
- **Driven workspaces, Git, and limits**: Start threads Here, in a Git Worktree, or Read-only. Includes private-index checkpoints, inline diffs, Create PR, spend caps in USD, templates, and in-daemon cron schedules.

For copy-paste CLI, hook, bridge, and REST recipes across all eight apps, see [docs/EXAMPLES.md](docs/EXAMPLES.md).

## Requirements & Linux

- **macOS or Linux**: The Go daemon and Rust `am-helper` run on both. `web/dist` is committed, so Node is only needed for web edits.
- **Optional**: `tmux` for terminal-hosted sessions, `Tailscale` for phone and fleet access, and `Xcode` for `desk/` and `ios/`.
- **Linux support**: Daemon, Web UI, tmux/session-host, hooks, MCP, search, approvals, pairing, fleet, schedules, and CLI transports all run on Linux. macOS-only items are `desk/agent-monitor.app`, Desktop AX bridges, Touch ID (use WebAuthn Passkeys instead), and iOS signing.

## Security Model

- **Loopback plus local token**: Listens on `127.0.0.1` and writes `~/.agent-monitor/local-token` (mode `0600`). Local callers send `X-AM-Local`. Set `AGENT_MONITOR_LOCAL_STRICT=1` to enforce on all loopback hosts.
- **Remote devices**: Requires a paired device token (`amd_...`, stored hashed in `devices.db`) or password sign-in (`am_auth` cookie). Admin routes require a paired device.
- **Host and Origin guards**: Blocks DNS rebinding and enforces same-origin checks on `/api/` and `/ws`.
- **Secrets and privacy**: Never reads browser cookies, Electron tokens, Cursor auth keys in `state.vscdb`, or Keychain credentials. `request_secret` delivers secrets over a single-read named pipe so values stay out of transcripts and disk.

## Environment Variables

| Variable | Use |
|---|---|
| `AGENT_MONITOR_PORT` | Daemon port (default `7777`). |
| `AGENT_MONITOR_BIND` | Extra bind address besides `127.0.0.1`, such as a Tailscale IP. |
| `AGENT_MONITOR_HOME` | State folder (default `~/.agent-monitor`). |
| `AGENT_MONITOR_PASSWORD` | Remote password (else first line of `~/.agent-monitor/password`). |
| `AGENT_MONITOR_ALLOWED_HOSTS` | Comma-separated extra allowed Host headers behind a reverse proxy. |
| `AGENT_MONITOR_PAIR_BASE` | Base URL for device pairing links. |
| `AGENT_MONITOR_LOCAL_STRICT` | `1` enforces `X-AM-Local` or auth on all loopback write routes. |
| `AGENT_MONITOR_CLAUDE_DIRS` | Colon-separated extra Claude config dirs (`~/.claude*` auto-detected). |
| `AGENT_MONITOR_SEARCH` | `0` disables the transcript search indexer. |
| `AGENT_MONITOR_NO_RESUME` | `1` skips automatic continuation of interrupted driven runs on restart. |
| `AGENT_MONITOR_URL` / `AGENT_MONITOR_TOKEN` | Daemon URL and bearer token for remote hooks or `agent-monitor.app`. |

## Repository Layout & Docs

| Folder / Doc | Content |
|---|---|
| `cmd/agent-monitor` | Go daemon, native drivers, orchestrator, approvals, search, fleet |
| `rust/am-helper` | Native Rust helper: `run`, `__pty-leader`, `mcp-perm-server`, `hook` |
| `web` | React 18 + Vite + TypeScript Cursor Glass Workspace (`web/dist` embedded) |
| `desk` / `ios` | Native macOS Swift app (`agent-monitor.app`) and SwiftUI iOS app |
| `site` | Cloudflare Pages landing site (`https://agent-monitor-app.pages.dev`) |
| [docs/DESIGN.md](docs/DESIGN.md) | Architecture overview, native transport hierarchy, and design invariants |
| [docs/V3-SPEC.md](docs/V3-SPEC.md) | Full HTTP, WebSocket, SSE, MCP, and Wave 5 API specification |
| [docs/EXAMPLES.md](docs/EXAMPLES.md) | Copy-paste CLI, hook, bridge, and REST recipes |
| [docs/ROADMAP.md](docs/ROADMAP.md) | Completed Waves 1 to 5.1 and planned Wave 6 milestones |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Build commands, CSS collision check, tests, and privacy rules |

## License

MIT.
