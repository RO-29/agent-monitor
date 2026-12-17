# Codex IPC, Hooks, Wake, and Bridge Architecture (codex-cli 0.178.0)

Verified against `codex-cli 0.177.4` and `codex-cli 0.178.0`.

## Why legacy `~/.codex/ipc/ipc.sock` is not implemented

Codex `0.177.4` retired the legacy `~/.codex/ipc/ipc.sock` follower protocol. Any `~/.codex/ipc/ipc.sock` file still present on disk is a stale leftover from earlier releases and is no longer served as the active IPC channel.

Current Codex releases use the app-server control socket and daemon layout:

- `~/.codex/app-server-control/app-server-control.sock`
- `~/.codex/app-server-control/app-server-startup.lock`
- `~/.codex/app-server-daemon/` (daemon process, lock, updater socket, and logs)

Because the legacy follower handshake and `thread-stream-state-changed` v13 socket protocol do not apply to current Codex builds, `agent-monitor` does not implement an `ipc.sock` client.

## How agent-monitor drives Codex CLI and Codex Desktop (Wave 5.1)

1. **Hooks (`~/.codex/hooks.json` via `bin/install-codex-hooks.sh`)**: Idempotent append-only wiring for `PermissionRequest`, `Stop`, `SubagentStop`, `SessionStart`, `SessionEnd`, `UserPromptSubmit`, `Interrupt`, `PreToolUse`, and `PostToolUse`. Existing hook order is preserved so Codex `trusted_hash` entries in `~/.codex/config.toml` remain valid.
   - Pending `PermissionRequest` hooks appear in `/api/needs-you` (`codex-hook:<id>`) and resolve through `/api/codex-hooks/resolve` or `/api/approvals/{id}/decide`.
   - Follow-ups queued via `/api/codex-hooks/followup` inject automatically through the `Stop` hook output.
2. **Zero-focus Desktop Wake (`/api/codex-desktop/wake`)**: Runs `codex queue` for a valid thread UUID and triggers `codex://threads/wake/<uuid>` without stealing macOS window focus.
3. **Opt-in stdio JSON-RPC proxy (`agent-monitor codex-bridge`)**: Wraps `codex app-server` transparently over stdio NDJSON and opens a mode-0700 Unix control socket under `~/.agent-monitor/codex-bridge/`. Exposes live turn state, approval interception (`codex-bridge:<pid>:<req>`), `steer`, `interrupt`, `resolve_approval`, and raw RPC forwarding via `/api/codex-bridge/status` and `/api/codex-bridge/action`.
4. **Driven `codex app-server`**: Orchestrator-started threads talk directly over `codex app-server` JSON-RPC (`thread/resume`, `turn/steer`, `turn/interrupt`, `account/rateLimits/read`, and approval responses).
5. **Rollout JSONL watching and terminal fallback**: Watches `~/.codex/sessions/` for live history, usage, tool calls, and `!` user shell items, with PTY/tmux screen fallback for unmanaged CLI panes.
