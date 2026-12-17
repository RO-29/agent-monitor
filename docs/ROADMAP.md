# agent-monitor Roadmap

This document tracks completed engineering waves through **Wave 5.1 (`v5.1.0`)** and the planned **Wave 6** milestones.

## Completed Waves (Waves 1 through 5.1)

| Wave | Status | Summary |
|---|---|---|
| **Wave 1: Core Workspace, Approvals, and Orchestrator** | Complete | Local Go daemon (`cmd/agent-monitor`), Rust native helper (`rust/am-helper`), unified React Workspace (`web/src/v3`), SQLite FTS5 + trigram search (`search.db`), driven agents (Claude `stream-json`, Codex `app-server`, ACP), subagent delegation, git checkpoints and `merge-tree`, browser PTY terminal, templates, cron schedules, spend limits, pairing, Face ID (`X-AM-Bio`), WebAuthn Passkeys (`X-AM-Passkey`), and multi-machine fleet. |
| **Wave 2: Performance, Ghost Subagents, and Reliability** | Complete | Fixed Cursor ghost subagents, bounded agent-host heap growth, cut `/api/needs-you` latency and GC pressure, hardened thread cache invalidation, and stabilized realtime WebSocket multiplexing and desktop approval state machines. |
| **Wave 3: Hybrid Glass UX and Agent Adapters (Phases 2 to 7)** | Complete | Added unified `GET /api/thread/{id}/capabilities`, Hybrid Glass reading canvas, inline edit diff cards, Diff and Review drawer, cross-agent handoff modal, native macOS vibrancy (`desk/Window.swift`), Menu Bar popover (`desk/MenuBarController.swift`), Quick Switcher (`desk/QuickSwitcher.swift`), iOS `TabView` and Live Activities with Resume intents, Pi extension (`pi-ext`), OpenCode HTTP/SSE + 1.2 SQLite reader, Hermes adapter, and extra CLI adapters. |
| **Wave 4: Native Driving Foundation and Parity** | Complete | Unified native driving paths across all eight agent apps, Cursor desktop bridge and persist socket detection, Claude prompt suggestion detection, Codex desktop status and queue wiring, OpenCode and Pi native tests, and full iOS runtime parity. |
| **Wave 5: Zero-Focus Native Driving Across All Eight Apps** | Complete | Added Claude Code 2.1.348 UDS (`claude_uds.go`) and daemon roster discovery, Claude Desktop Cowork scanner and `claude://` deep links (`claude_cowork.go`), Codex 0.178.0 hooks manager + `bin/install-codex-hooks.sh` + `codex://threads/wake` (`codex_hooks.go`) + opt-in stdio JSON-RPC proxy `agent-monitor codex-bridge` (`codex_bridge.go`), Cursor and Grok Build `daemon.cjs` Connect-RPC (`h2c`) supervisor with `RespondToInteraction`, queue controls, and checkpoint restore (`cursor_daemon.go`), OpenCode extended HTTP/SSE endpoints, Pi watched and driven RPC controls, unified `/api/wave5/capabilities`, unified `/api/needs-you` resolution (`codex-hook:`, `codex-bridge:`, `cursor-daemon:`), and Cursor Glass typography. |
| **Wave 5.1: Cursor Wave Turn Scrubber and Glass Scroll Flow** | Complete | Shipped continuous-Y WAAPI wave turn scrubber on Web and Mac (`MessageJumpRail.tsx`) and native SwiftUI turn scrubber on iOS (`TurnScrubberRail.swift`), matched Cursor Glass broadness and scroll flow, and resolved session capabilities mux routing conflict. |

## Wave 6 Roadmap (Planned)

Wave 6 focuses on removing remaining manual setup steps, lowering turn start latency, and deepening zero-AX session controls across the four heaviest agent runtimes.

### 1. Cursor `daemon.cjs` Default OAuth Sync

- **Goal**: Authenticate supervised `daemon.cjs` sessions cleanly without manual API key environment configuration or reading forbidden browser/app credential stores.
- **Scope**:
  - Support native pushed-auth refresh handshakes with the active Cursor / Grok Build runtime where permitted by the daemon protocol.
  - Surface clear token-expiry status and one-click re-auth guidance in `GET /api/cursor-daemon/status`, Web `Wave5Controls.tsx`, and iOS `Wave5ToolsSheet.swift`.
  - Keep strict privacy compliance: never read Keychain items or `cursorAuth/*` records from `state.vscdb`.

### 2. Claude `--await-claim` Warm Pool and `claude/channel` Push

- **Goal**: Cut cold-start delay for driven Claude threads and receive push updates without polling transcripts.
- **Scope**:
  - Manage a bounded warm worker pool using Claude daemon `--await-claim` rendezvous sockets discovered in the daemon roster.
  - Claim pre-warmed workers on demand from New thread and subagent delegation with clean idle eviction.
  - Subscribe to `claude/channel` push frames over the UDS channel to stream live turn state, queue updates, and permission prompts directly into `/ws` and `/api/needs-you`.

### 3. OpenCode `/pty`, `/mcp`, and Worktree Support

- **Goal**: Bring OpenCode sessions to full parity with Claude and Codex for interactive shells, MCP inspection, and isolated git worktrees.
- **Scope**:
  - Proxy OpenCode native `/pty` sessions into the Workspace Terminal drawer alongside daemon PTY shells.
  - Expose OpenCode `/mcp` server status and tool health in the thread inspector and `/api/wave5/capabilities`.
  - Add OpenCode worktree creation, switching, and merge support matching existing `orch_git.go` checkpoints and `git merge-tree` flows.

### 4. Cursor CLI `worker.sock` and `agent cloud`

- **Goal**: Drive background Cursor CLI workers and cloud-backed agent runs from the same unified Workspace.
- **Scope**:
  - Discover and speak directly to Cursor CLI `worker.sock` Unix domain sockets for zero-focus turn control, queue editing, and interaction responses.
  - Track and control `agent cloud` remote runs inside the thread list with live status, diffs, and handoff into local sessions.
  - Report `worker.sock` and `agent cloud` availability under `/api/wave5/capabilities` and `GET /api/thread/{id}/capabilities`.
