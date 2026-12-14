# Codex IPC status (codex-cli 0.177.4)

Verified on 2026-12-15 against `codex-cli 0.177.4`.

## Why Phase 3 (`~/.codex/ipc/ipc.sock`) is not implemented

Codex `0.177.4` retired the legacy `~/.codex/ipc/ipc.sock` follower protocol. Any `~/.codex/ipc/ipc.sock` file still present on disk is a stale leftover from earlier releases and is no longer served as the active IPC channel.

Codex `0.177.4` replaced it with the app-server control socket and daemon layout:

- `~/.codex/app-server-control/app-server-control.sock`
- `~/.codex/app-server-control/app-server-startup.lock`
- `~/.codex/app-server-daemon/` (daemon process, lock, updater socket, and logs)

Because the legacy follower handshake and `thread-stream-state-changed` v13 socket protocol do not apply to `codex-cli 0.177.4`, `agent-monitor` does not implement an `ipc.sock` client.

## How agent-monitor covers Codex

1. **Hooks (`~/.codex/hooks.json`)**: append-only wiring for `PermissionRequest`, `PreToolUse`, `PostToolUse`, `Stop`, `SubagentStart`, `SubagentStop`, `SessionStart`, `SessionEnd`, and `UserPromptSubmit`. Entries are never reordered or rewritten, preserving Codex `trusted_hash` entries in `~/.codex/config.toml`.
2. **Rollout JSONL watching**: watches `~/.codex/sessions/` for live conversation history, usage, tool calls, and turn state.
3. **Driven `codex app-server`**: orchestrator-started threads communicate directly over `codex app-server` JSON-RPC with live `thread/settings/update` and approval handling.
4. **Terminal fallback**: watched Codex CLI panes in tmux or session hosts support prompt detection, key-based approval replies, and prompt delivery.
