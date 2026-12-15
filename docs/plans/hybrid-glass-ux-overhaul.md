# Agent Monitor Hybrid Glass UX/UI Overhaul Plan

| Field | Value |
|---|---|
| Repository | `/Users/rohit/agent-monitor` |
| Branch | `v3-live` |
| Date | 2026-12-14 |
| Visual Direction | Hybrid Glass: Cursor Glass calm reading canvas with native macOS and iOS translucent chrome |
| Surfaces Covered | Web (`web/src/v3/`), Mac Desktop (`desk/`), iPhone and iPad (`ios/AgentMonitor/` and `ios/AgentMonitorWidgets/`), Go Daemon (`cmd/agent-monitor/`) |
| Interactive Visual Plan | `https://highlevel-agent-artifact-home.pages.dev/agent-monitor-hybrid-glass/` |

---

## 1. Outcome

This plan turns `agent-monitor` from a dense operations console into a calm single workspace for every coding agent across Web, Mac, and iPhone.

The daemon already controls Claude Code CLI, Claude Desktop, Cursor Desktop (Glass and Classic), Cursor CLI/ACP, Codex CLI, OpenCode, Pi, multi-profile Claude logins, fleet peers, schedules, git checkpoints, subagents, and usage limits. The UI does not match that engine because each new runtime and transport added another border, chip, banner, or diagnostic line.

After this overhaul:

1. Reading an agent session feels like Cursor Glass: a centered `740px` prose column, soft pill user messages, quiet titled thinking streams, folded tool summaries, inline syntax-highlighted diffs, and one floating composer with docked action trays.
2. Every coding agent exposes the same core controls in one place: model, reasoning effort, mode, context ring with compact action, turn lifecycle (`Send`, `Queue`, `Steer`, `Stop`, `Resume`), unified subagent tray, inline diffs, checkpoints, and cross-agent handoff.
3. The Mac app behaves like a native macOS app with translucent sidebar vibrancy, a Menu Bar popover, a global Quick Switcher HUD, and actionable notifications for approvals, errors, and questions.
4. The iPhone app reaches full runtime parity (Cursor stop/resume/native queue and Claude Desktop), removes transport plumbing text, updates its navigation and composer to native iOS materials, and adds Resume and live step details to Lock Screen Live Activities and Dynamic Island.

---

## 2. Ground-Truth Diagnosis

Every issue below comes from direct inspection of `/Users/rohit/agent-monitor` on 2026-12-14.

| Surface | File and Symbol | Current Behavior | User Friction |
|---|---|---|---|
| Web layout | `web/src/v3/styles/workspace.css` (`.ws`) | `--wcol: clamp(1040px, 80%, 1720px)` inside a 4-column shell (`76px` `drail` + `288px` `wlist-col` + chat + `300px` `wside`) | Prose stretches up to `1720px` while fixed panels crowd the viewport |
| Web header and composer | `web/src/v3/views/workspace/WatchedChat.tsx` (`.wbar`, `.wcomp`) | 9+ buttons in `.wbar` (`EditTitle`, status pill, `LinkedChip`, `CostBadge`, `Find`, `Diff`, `New`, `BarMenu`, `DetailsBtn`) plus 5 stacked bars (`SessionTabs`, `wactivity`, `BgLine`, `wcur`, `Composer`) | Too many borders and micro-controls surround every chat |
| Web message and thinking blocks | `web/src/v3/styles/workspace.css` (`.wu`, `.wmeta`, `.wthink`, `.wsteps`) | Sharp `8px 8px 4px 8px` user box, repeated `wmeta` on every turn, left-bordered collapsed `wthink` row, file edits show counts without inline diff | Visually noisy feed; users must open a modal to inspect a 5-line edit |
| Web subagent UI | `WatchedChat.tsx`, `DrivenChat.tsx`, `Side.tsx` | Split across `RunningKids`, `BgLine`, `LinkedChip`, and `ChildrenBox` | No single calm tray like Cursor Glass's `Finished 8 background tasks` |
| Mac desktop shell | `desk/Window.swift`, `desk/main.swift`, `desk/Approvals.swift` | Plain `NSWindow` with opaque `WKWebView` and 4-segment toolbar (`kSections`); no `NSVisualEffectView`, no `NSStatusItem` menu bar popover, no global prompt switcher; `ApprovalsPanel` opens only for pending approvals | Feels like a wrapped webpage rather than a native Mac app |
| Mac notifications | `desk/Notify.swift` (`Notifier`) | Supports `ALLOW` and `DENY` on single pending permissions with Touch ID | No `RESUME` button for stopped sessions and no inline text reply for agent questions |
| iPhone runtime parity | `ios/AgentMonitor/APIClient+V3.swift`, `ThreadComposer.swift`, `PermissionsView.swift` | Zero `claude-desk` endpoints; Cursor API has only `send`, `continue-acp`, `open`, `remove`, `clear`, `release` | Cannot control Claude Desktop; cannot stop, resume, dismiss stop, or steer Cursor Desktop queue from iPhone |
| iPhone UX and chrome | `ios/AgentMonitor/Theme.swift`, `RootView.swift`, `ThreadComposer.swift` (lines 620 to 649) | Sharp radii (`Radius.chip = 5`, `btn = 6`, `box = 7`); permanent plumbing labels above keyboard (`Direct send via agent-monitor on your Mac`, `Approvals: ready...`); Search, Tasks, Alerts, and Settings open as top-bar modal sheets | Utilitarian look, wasted vertical space above keyboard, awkward thumb reach |
| iPhone Live Activities | `ios/AgentMonitorWidgets/AgentsWidgets.swift` (`AgentsLiveActivity`) | Already renders `working`, `waiting`, `background`, and `AnswerApprovalIntent` (`Approve` / `Deny`) | No `stopped` / `error` state, no `ResumeSessionIntent`, no live step label or agent glyph |

---

## 3. Hard-to-Reverse Architecture Decisions

Lock these four decisions before UI edits begin.

### 3.1 Unified `AgentCapabilities` Contract (Backend)

Today each client duplicates runtime branches (`mode === "cursor" || mode === "claude-desktop" || ...` in `WatchedChat.tsx`, and separate forks in `ThreadComposer.swift`). Adding a new runtime or feature forces edits in four places and causes iPhone drift.

Add a single additive capability object returned on `GET /api/thread/{id}/capabilities` and embedded optionally in watched/driven detail responses (`cmd/agent-monitor/capabilities.go`):

```json
{
  "threadId": "cursor:8c4daa4d-8e02-49d7-9bf9-33c40a3f3b14",
  "runtime": "cursor-desktop",
  "controls": {
    "model": { "current": "claude-4.6-sonnet", "editable": false, "options": [] },
    "effort": { "current": "high", "editable": false, "options": ["low", "medium", "high", "max"] },
    "mode": { "current": "agent", "editable": false, "options": ["agent", "plan", "ask"] },
    "context": { "usedPct": 42, "canCompact": false },
    "attachments": { "supported": false, "reason": "Desktop bridge accepts text only" }
  },
  "lifecycle": {
    "state": "stopped",
    "canSend": true,
    "canQueue": true,
    "canSteer": true,
    "canStop": true,
    "canResume": true,
    "canFork": true,
    "canHandoffTo": ["cursor-acp", "claude-driven", "codex-driven"]
  },
  "bridgeHealth": {
    "status": "ok",
    "summary": "Cursor AX and hooks active",
    "fixAction": null
  },
  "stopped": {
    "status": "error",
    "reason": "Agent stopped retrying",
    "detail": "Upstream 503 after 3 attempts",
    "requestId": "req_01J...",
    "at": 1797268140000
  }
}
```

Rules for this contract:

1. Reuse existing sources: `cursor_desktop.go`, `cursor_stopped.go`, `claude_desktop.go`, `orch_models.go`, `statusline_collect.go`, `usage_limits.go`, and `pane_registry.go`.
2. Clients render controls strictly from `controls` and `lifecycle`, never from hardcoded runtime name checks.
3. Clients hide `bridgeHealth` completely whenever `bridgeHealth.status === "ok"`. Clients display a calm fix banner only when `status === "degraded"` or `"broken"`.

### 3.2 Hybrid Glass Token Architecture (Web, Mac, iPhone)

Define one shared semantic token table mapped across `web/src/v3/styles/v3.css` and `ios/AgentMonitor/Theme.swift`:

| Token | Light Mode | Dark Mode | Role |
|---|---|---|---|
| `--canvas` | `#ffffff` | `#111214` | Primary chat reading canvas |
| `--chrome` | `rgba(246, 246, 248, 0.78)` | `rgba(24, 25, 29, 0.78)` | Translucent sidebar, toolbar, and floating bars (`blur(22px)`) |
| `--panel-float` | `#ffffff` | `#18191d` | Elevated floating composer and docked tray cards |
| `--bubble-user` | `#f1f2f5` | `#22242a` | Soft right-aligned pill user bubble |
| `--line-hair` | `rgba(15, 18, 28, 0.08)` | `rgba(255, 255, 255, 0.08)` | Subtle hairline borders on floating cards only |
| `--fg` / `--fg-2` / `--muted` | `#141518` / `#4b4e57` / `#7c808b` | `#eceef2` / `#a3a7b3` / `#747986` | Three-step neutral text scale |
| `--wcol-prose` | `740px` | `740px` | Maximum chat prose width |
| `--wcol-code` | `920px` | `920px` | Maximum wide code and diff width |
| `--r-card` / `--r-composer` / `--r-pill` | `16px` / `20px` / `999px` | `16px` / `20px` / `999px` | Continuous rounded geometry (matching iOS `Radius` squircles) |

### 3.3 Translucent `WKWebView` Strategy on macOS (`desk/`)

Keep the shared React workspace inside `desk/` so feature velocity stays unified, while wrapping it in true native macOS chrome:

1. Add `.fullSizeContentView` and `titlebarAppearsTransparent = true` on `WebWindow`.
2. Place an `NSVisualEffectView` (`.sidebar` material, `.followsWindowActiveState`) behind the left sidebar column and set `web.setValue(false, forKey: "drawsBackground")` when `document.documentElement.dataset.shell === "mac"`.
3. In CSS (`[data-shell="mac"]`), render `.wlist-col` with `background: transparent` so macOS vibrancy shows directly through the sidebar while `.wchat` keeps the crisp opaque `--canvas`.
4. Build the Menu Bar Popover (`NSStatusItem` + `NSPopover`) and Global Quick Switcher (`NSPanel`) as lightweight native SwiftUI/AppKit views calling the daemon REST/WS API directly so they open in under 30 ms without booting a second heavy web view.

### 3.4 iPhone Navigation and Zero-Plumbing Composer (`ios/AgentMonitor/`)

1. Replace top-bar modal routing in `RootView.swift` with a native iOS `TabView` (`Now`, `Threads`, `Tasks`, `Usage`) and a persistent Search action, while keeping `NavigationSplitView` on iPad.
2. Replace `ThreadComposer.swift`'s transport caption blocks (lines 620 to 649) with a single docked tray stack driven by `AgentCapabilities`.
3. Extend `AgentsActivity.ContentState` (`AgentsWidgets.swift`) with additive optional fields (`stopped: Int?`, `stoppedId: String?`, `stoppedTitle: String?`, `liveStep: String?`, `agentKind: String?`) so older daemons remain compatible.

---

## 4. Runtime Capability Parity Matrix

Every coding agent maps into one consistent composer and tray experience.

| Capability | Claude CLI (tmux / driven) | Claude Desktop | Cursor Desktop (Glass / Classic) | Cursor CLI / ACP | Codex CLI / App | OpenCode / Pi |
|---|---|---|---|---|---|---|
| Live narrative thinking + folded duration | Exists (`wthink`) -> restyle | Exists -> restyle | Exists (`cursor_transcript.go`) -> restyle | Exists -> restyle | Exists (`watched_items_codex.go`) -> restyle | Exists (`opencode_items.go`) -> restyle |
| Inline expandable diff cards in stream | Add via `watched_files.go` | Add via `watched_files.go` | Add via `watched_files.go` | Add via `watched_files.go` | Add via `watched_files.go` | Add via `watched_files.go` |
| Model / Effort / Mode pills in composer | Wire existing statusline + slash/RPC switches | Show live state (read-only until AX selector added) | Read from `composerHeaders` + show live pills | Wire existing `orch_models.go` | Wire existing Codex RPC / CLI flags | Wire existing `orch_models.go` |
| Context % ring + one-click Compact | Parse `statusline_collect.go` + `/compact` | Read transcript token count | Read `contextUsagePercent` from `state.vscdb` | Read ACP metadata + `/summarize` | Read Codex token usage | Read transcript token count |
| Unified Turn Lifecycle (`Send` / `Queue` / `Steer` / `Stop` / `Resume`) | Exists -> unify buttons | Exists (`claudeDeskApi`) -> add iOS client | Exists (`cursor_stopped.go`, `cursor_send.go`) -> add iOS client | Exists -> unify buttons | Exists -> unify buttons | Exists -> unify buttons |
| Native Queue Tray (`Steer`, `Edit`, `Remove`, `Send now`) | Exists (`CLIQueueView`) -> dock tray | Queue while running -> dock tray | Exists (`native-queue`) -> add iOS + dock tray | Exists -> dock tray | Exists -> dock tray | Queue while running -> dock tray |
| Unified Subagent & Background Tray | Reuse `children_subagents.go` + `bgtasks.go` | Reuse `children.go` | Reuse `cursor_subagents.go` | Reuse `children.go` | Reuse `children.go` | Reuse `children.go` |
| Approvals (Web + Mac + iPhone + Lock Screen) | Hooks + terminal | `claude_desk_ax.go` | Hooks + `CursorAX` + classic ext | ACP requests | `bin/codex-hook.sh` | ACP / terminal |
| Cross-agent `Continue in...` handoff | Extend `orch_continue.go` | Add handoff to Claude CLI / ACP | Exists (`continue-acp`) -> extend to Claude / Codex | Extend `orch_continue.go` | Extend `orch_continue.go` | Extend `orch_continue.go` |
| Git Checkpoints & Fork | Reuse `GitBox` checkpoints | Reuse git watcher checkpoints | Reuse git watcher checkpoints | Reuse `GitBox` checkpoints | Reuse `GitBox` checkpoints | Reuse `GitBox` checkpoints |

---

## 5. Phased Implementation Roadmap

Build in five phases ordered by daily user joy per engineering week. Every phase ships cleanly on its own without breaking existing sessions.

### Phase 1: Hybrid Glass Reading Calm and Unified Composer (Web + Mac WebView)

**Goal**: Deliver the Cursor Glass reading feel and silence UI clutter across every chat.

- **Reuses**: `WatchedChat.tsx`, `DrivenChat.tsx`, `ChatBlocks.tsx`, `Composer.tsx`, `ThreadList.tsx`, `Shell.tsx`, `v3.css`, `workspace.css`, `cursor.ts`, `claudeDesk.ts`, `orch.ts`.
- **Adds / Changes**:
  - `cmd/agent-monitor/capabilities.go` (new) + `v3routes.go`: add `GET /api/thread/{id}/capabilities` and expose Cursor `contextUsagePercent` from `cursor_detail.go`.
  - `web/src/v3/styles/v3.css` and `workspace.css`: apply Hybrid Glass tokens, set `--wcol: 740px` (code/diff breakout `920px`), remove heavy borders, style soft pill `.wu`, hover-only `.wmeta`, elevated `.wcomp`, and `[data-shell="mac"]` translucent sidebar.
  - `web/src/v3/views/workspace/ChatBlocks.tsx`: stream narrative thinking with section headers, fold completed thinking to `Thought Xs`, group consecutive read/search tool rows into one quiet line (`Explored 6 files`).
  - `web/src/v3/views/workspace/DockedTrays.tsx` (new): single smooth stack above the composer hosting Approval card, Stopped/Resume card, Subagent & Background collapsible pill (`Finished 8 background tasks` / `3 subagents running`), Native Queue list, and live terminal question.
  - `web/src/v3/views/workspace/WatchedChat.tsx` and `DrivenChat.tsx`: slim `.wbar` down to 4 items (title, status dot, `+add -del` diff pill, inspector button), move secondary actions into `⌘K` and overflow menu, silence healthy bridge captions, add compact `Model`, `Effort`, `Mode`, and `Context %` ring pills inside the composer footer.
  - `web/src/v3/Shell.tsx`: replace permanent `76px` `drail` with a compact top-left switcher pill in workspace mode so the chat owns the viewport.
- **Verification (on `rohit-mac`)**:
  - `python3 scripts/css-collisions.py`
  - `cd web && npx tsc -b && npm run build`
  - `go vet ./... && go test -race ./cmd/agent-monitor/...`
  - Visual screenshot audit of light + dark modes in idle, running+subagents, approval, and stopped states.

### Phase 2: iPhone Parity, Native Glass Polish, and Live Activities (`ios/AgentMonitor/`)

**Goal**: Make managing every coding agent from iPhone effortless and close every runtime gap.

- **Reuses**: `AppStore.swift`, `APIClient+V3.swift`, `V3Models.swift`, `Theme.swift`, `RootView.swift`, `WorkspaceView.swift`, `ThreadChatView.swift`, `ThreadChatItems.swift`, `ThreadComposer.swift`, `PermissionsView.swift`, `AgentsWidgets.swift`.
- **Adds / Changes**:
  - `ios/AgentMonitor/APIClient+V3.swift` and `V3Models.swift`: add `cursorStop`, `cursorResume`, `cursorDismissStop`, `cursorNativeQueue`, full `claudeDesk*` methods (`get`, `send`, `stop`, `open`, `clear`), and `threadCapabilities`.
  - `ios/AgentMonitor/Views/ThreadComposer.swift`: remove permanent transport/approval plumbing text (lines 620 to 649), add floating glass composer with `Model / Mode / Context%` pills, first-class Voice button, unified `Stop` / `Resume` controls, and docked tray stack (approvals, stopped card, subagent pill, queue with steer/edit/remove).
  - `ios/AgentMonitor/Views/PermissionsView.swift`: add one-tap `Resume` on `ErrorFocus` cards for stopped Cursor and driven sessions.
  - `ios/AgentMonitor/Theme.swift` and `ThreadChatItems.swift`: move to continuous squircle radii (`16pt` to `22pt`), subtle `.ultraThinMaterial` floating chrome, quiet pill user bubbles, folded thinking lines, inline expandable syntax-highlighted code/diff cards, and haptic feedback on send/approve/deny/resume/stop.
  - `ios/AgentMonitor/Views/RootView.swift` and `WorkspaceView.swift`: move to ergonomic bottom tab bar (`Now`, `Threads`, `Tasks`, `Usage`) and swipe row actions (`Swipe right` approve/resume, `Swipe left` pin/snooze/settle).
  - `ios/AgentMonitorWidgets/AgentsWidgets.swift` + App Intents: add `stopped` state, `ResumeSessionIntent`, `StopRunIntent`, active agent glyph, and live step text to Lock Screen and Dynamic Island.
- **Verification (on `rohit-mac`)**:
  - `xcodebuild` build + unit tests for `AgentMonitor` and `AgentMonitorWidgets` targets on `rohit-mac`.
  - Simulator screenshot sweep via `DebugRoute` (`threads`, `approvals`, `chat:<id>`, `details:<id>`).

### Phase 3: True Native Mac App (`desk/`)

**Goal**: Make the Mac app feel built for macOS rather than wrapped in a browser frame.

- **Reuses**: `desk/main.swift`, `desk/Window.swift`, `desk/Approvals.swift`, `desk/Notify.swift`, `desk/CursorAX.swift`, `desk/ClaudeAX.swift`, `desk/TouchID.swift`.
- **Adds / Changes**:
  - `desk/Window.swift`: adopt `.fullSizeContentView`, `titlebarAppearsTransparent = true`, `NSVisualEffectView` (`.sidebar`) vibrancy behind translucent sidebar, live `Needs you` badge count on toolbar, Tasks quick item, and calm bridge health dot (`Mac Setup` popover showing Accessibility, Cursor Extension, Hooks, Tailscale checks with one-click fixes).
  - `desk/MenuBarController.swift` (new): native `NSStatusItem` showing live running and waiting counts, opening an instant popover to approve, deny, resume, inspect active subagents, or fire a quick prompt without leaving the current app.
  - `desk/QuickSwitcher.swift` (new): Spotlight-style translucent floating `NSPanel` (`⌥Space` / `⌘⇧A`) to jump to any agent, send a follow-up prompt, or spawn a new agent in any repo across local Mac and `rohit-mac`.
  - `desk/Approvals.swift`: evolve `ApprovalsPanel` into an ambient pill that collapses to a minimal running badge while agents work and expands smoothly for approvals or error stops.
  - `desk/Notify.swift`: add `AM_STOPPED` category (`Resume`, `Dismiss`, `Open`) and `AM_QUESTION` category (`UNTextInputNotificationAction` for inline reply from Notification Center).
- **Verification (on `rohit-mac`)**:
  - `desk/build.sh` Swift build and launch smoke check.
  - Manual test of Menu Bar popover, `⌥Space` HUD across Spaces, notification `Resume` + `Reply`, and vibrancy in Light and Dark appearances.

### Phase 4: Inline Diffs, Cursor-Style Review Drawer, Checkpoints, and Handoff

**Goal**: Review code changes and recover or switch agents without leaving the chat.

- **Reuses**: `watched_files.go`, `GitBox.tsx`, `git.ts`, `orch_continue.go`, `ThreadDetailsSheet.swift`.
- **Adds / Changes**:
  - Inline expandable file-edit diff cards directly inside `ChatBlocks.tsx` and `ThreadChatItems.swift` with syntax highlighting, `Open in editor`, `Revert file`, and `Comment to agent`.
  - `web/src/v3/views/workspace/ReviewDrawer.tsx` (new): Cursor-style slide-over Review panel with file tree, unified/split diff, click-any-line comment box that sends targeted feedback to the active agent, and one-click `Commit`, `Revert`, or `Open PR`.
  - Inline turn checkpoint markers with `Restore checkpoint` and `Fork from here` (into a new CoW worktree via `git cow-worktree` or a new branch).
  - Generalize `Continue in...` handoff across Claude CLI, Claude Desktop, Cursor Desktop, Cursor ACP, Codex, and OpenCode, carrying cwd, branch, and a compact handoff summary.

### Phase 5: Multi-Agent Mission Control and Parallel Runs

**Goal**: Supervise many agents across repos and machines in one calm view.

- **Reuses**: `Now` view (`/now`), `useOrch`, `peers.tsx`, `usage_limits.go`, `mcp_servers.go`, `claude_profiles.go`.
- **Adds / Changes**:
  - Upgrade `/now` into an airy Mission Control board: top priority `Needs you` strip (inline `Allow`, `Resume`, `Reply`), live grid of running agents with streaming 2-line activity previews across `Local Mac` and `rohit-mac`, and quick `New Agent` launcher.
  - Optional Split View (`⌘\`) to hold two threads side-by-side (or one thread + Review Drawer / Terminal).
  - Parallel `Compare` launch: send one prompt to two agents or worktrees at once and review their diffs side-by-side.
  - Compact `MCP / Skills / Rules` and `Quota & Spend` popovers inside the thread inspector without navigating away to Settings.

---

## 6. Explicit Non-Goals (Out of Scope)

1. Do not replace the Go daemon's storage format (`sessions.db`, `approvals.db`, JSONL parsers) or break existing `/api/*` endpoints. All new fields are additive.
2. Do not rewrite the full Mac workspace in SwiftUI; keep the shared React chat engine inside `WKWebView` while building native AppKit/SwiftUI chrome around it (vibrancy, Menu Bar, Quick Switcher, Notifications).
3. Do not embed LLM calls into the `agent-monitor` runtime for chat summarization or auto-approval. Keep all AI execution in the user's chosen coding agents.
4. Do not touch or revert the uncommitted Cursor Resume implementation currently on `v3-live`.

---

## 7. Verification Status and Confidence

- **Verified from codebase on 2026-12-14**:
  - All file paths, CSS tokens, Swift types, and API gaps listed in Section 2 and Section 4 were read directly from `/Users/rohit/agent-monitor`.
  - Confirmed `AgentsLiveActivity` (`ios/AgentMonitorWidgets/AgentsWidgets.swift`) and macOS `ALLOW`/`DENY` notification actions (`desk/Notify.swift`) already exist and only need `stopped`/`Resume` and `Question`/`Reply` extensions.
  - Confirmed `ios/AgentMonitor` lacks `claudeDeskApi` and lacks Cursor `stop`, `resume`, `dismiss-stop`, and `native-queue` routes.
- **Not yet verified (to confirm during implementation)**:
  - Whether Cursor Glass exposes writable model/effort/mode controls through `CursorAX` or `cursor-ext` beyond read-only `composerHeaders` state.
  - Exact macOS 26 SDK availability for Liquid Glass APIs on `rohit-mac` (`NSGlassEffectView` vs `NSVisualEffectView` fallback).
