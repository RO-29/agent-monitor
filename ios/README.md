# Agent Monitor iOS App

A native SwiftUI client for the `agent-monitor` daemon on iPhone and iPad, built for private remote access over Tailscale.

## Features (Wave 5.1)

- **Native navigation**: Bottom `TabView` on iPhone (`Now`, `Threads`, `Tasks`, `Usage`) and `NavigationSplitView` on iPad, with quick search and multi-machine fleet filtering.
- **Unified Workspace and eight-app parity**: View and drive Claude Code, Claude Desktop (Code and Cowork), Codex CLI, Codex Desktop, Cursor Desktop (Glass and Grok Build), Cursor CLI/ACP, OpenCode, and Pi threads from one list.
- **Wave 5 Tools sheet (`Wave5ToolsSheet.swift`)**: Per-session native actions for Cursor `daemon.cjs` queue/interactions/checkpoints, Codex hooks/wake/bridge, Claude UDS/Cowork/deep links, OpenCode diffs/todos/commands, and Pi RPC/extension controls.
- **Turn Scrubber rail (`TurnScrubberRail.swift`)**: Native right-edge turn scrubber with status indicators (`ok`, `run`, `need`, `err`), step counts, and smooth turn jumping.
- **Zero-focus approvals and Face ID signing**: Unified `/api/needs-you` inbox supporting Allow, Always, Deny, questions, plans, stopped-session Resume, and secret prompts. Face ID creates a Secure Enclave P-256 key and signs requests with `X-AM-Bio`.
- **Lock Screen Live Activities and Dynamic Island (`AgentsWidgets.swift`)**: Shows live working, waiting, and stopped agent counts with interactive Approve, Deny, and Resume App Intents.
- **Glass chat and inline diffs**: Folded thinking streams, inline syntax-highlighted edit diffs, text selection sheet, voice dictation button, image attachments, and swipe actions.

All data hydrates over REST (`/api/fleet/threads`, `/api/needs-you`, `/api/wave5/capabilities`) and stays live over `/ws` and `/api/orch/stream` with automatic backoff reconnect.

## Configuration

The default daemon URL comes from the `AM_DEFAULT_SERVER` build setting (for example `http://<tailscale-ip>:7777`). Change it anytime in **Settings > Daemon**.

1. Start the daemon on your Mac bound to your Tailscale IP: `AGENT_MONITOR_BIND=<tailscale-ip> ./agent-monitor`.
2. Open **Settings > Devices** on the Mac, add a device, and open the one-time pair link on the iPhone.
3. Enable **Face ID for approvals** in **Settings > Security** to enforce Secure Enclave request signing.

## Build and Run

Requires Xcode 16+ (deployment target iOS 17).

```sh
open ios/AgentMonitor.xcodeproj
```

1. Select the **AgentMonitor** scheme and your iPhone or simulator.
2. Set your Apple Developer signing team on the `AgentMonitor` and `AgentMonitorWidgets` targets.
3. Build and run while connected to the same tailnet as the Mac running the daemon.

The Xcode project uses file-system-synchronized groups, so new `.swift` files under `ios/AgentMonitor/` are picked up automatically without manual project file edits.
