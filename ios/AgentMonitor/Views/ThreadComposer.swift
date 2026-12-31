import SwiftUI

// Message box. Watched sessions: POST /api/session/{id}/cli-queue/send types the message into the
// terminal, and a busy Claude Code queues it. Driven threads: POST /api/orch/threads/{id}/messages.
struct Composer: View {
    let target: ChatTarget
    let agent: String
    let busyCLI: Bool
    var hasRunningSubagents = false
    var model: String? = nil
    /// The Claude login of the thread ("" or nil: the default one); picks the usage card.
    var profile: String? = nil
    var cwd: String = ""
    var nativeID: String = ""
    var closed = false
    var drivenStatus: String? = nil
    var drivenMode: String? = nil
    var drivenEffort: String? = nil
    var onSpendBlock: ((SpendBlock) -> Void)? = nil
    /// Opens the command history sheet (Claude terminal threads).
    var onHistory: (() -> Void)? = nil
    /// The thread id: drafts follow the thread, not the session it is on now.
    var draftID: String? = nil
    /// The machine the thread runs on; peers go through the primary server's proxy.
    var api: APIClient = .shared
    var sendPosition: () -> SendPosition = { SendPosition([]) }
    @Environment(AppStore.self) private var store
    @Environment(\.dynamicTypeSize) private var typeSize
    @Environment(\.horizontalSizeClass) private var sizeClass
    private var isCompact: Bool { sizeClass == .compact }

    @State private var text = ""
    @State private var sending = false
    @State private var acting = false
    @State private var status: String?
    @State private var error: String?
    @State private var pane: WatchedPane?
    @State private var queue: CLIQueueView?
    @State private var queueSeq = 0
    @State private var editingReplies = false
    @State private var tray = AttachmentTray()
    @FocusState private var focused: Bool
    @State private var fullEditor = false
    @State private var sentCount = 0
    @State private var dictation = Dictation()
    @State private var restoredKey: String?
    @State private var hist: [String] = []
    @State private var histIdx = -1
    @State private var histTyped = ""
    @State private var histBash = true
    @State private var promptHist: [String] = []
    @State private var promptAt = Date.distantPast
    @State private var showPrompts = false
    @State private var histAt = Date.distantPast
    @State private var cursorChat: CursorChatState?
    @State private var cursorIdle = false
    @State private var cursorNotFound = false
    @State private var cursorStateGen = 0
    @State private var lastCursorNeedsRefresh = Date.distantPast
    @State private var claudeDesk: ClaudeDeskChatState?
    @State private var claudeDeskNotFound = false
    @State private var cliAll = false
    @State private var receipts: [DeliveryReceipt] = []
    @State private var daemonQueue: [DaemonQueueItem] = []
    @State private var queuePaused: String? = nil
    @State private var editingQueueItem: DaemonQueueItem? = nil
    @State private var editingQueueThread = ""
    @State private var editingQueueText = ""
    @State private var pickedModel: String? = nil
    @State private var pickedMode: String? = nil
    @State private var pickedEffort: String? = nil
    @State private var pickedConfig: [String: String] = [:]
    @State private var capabilities: ThreadCapabilities? = nil
    @State private var stopHaptic = 0
    @State private var resumeHaptic = 0
    @State private var queueExpanded = false

    private var capabilityID: String? { drivenID ?? sessionID ?? draftID }
    private var activeTransport: Wave5Transport? {
        let uds = session?.claudeUdsReady == true || draftID.flatMap { store.thread($0)?.claudeUdsReady } == true
        return Wave5Transport.active(agent: agent, caps: capabilities, driven: drivenID != nil, claudeUdsReady: uds, paneSendable: pane?.sendable == true)
    }

    private var sessionID: String? { if case .watched(let s) = target { return s } else { return nil } }
    private var drivenID: String? { if case .driven(let d) = target { return d } else { return nil } }
    private var session: Session? { sessionID.flatMap { store.sessionsByID[$0] } }
    private var cliName: String {
        switch agentKey(agent) {
        case "claude": return "Claude Code"
        case "codex": return "Codex"
        default: return agentName(agent)
        }
    }
    private var hasKnownPane: Bool {
        if pane?.sendable == true || pane?.registered == true { return true }
        if let sid = sessionID, store.hasPane(sid) { return true }
        return false
    }
    /// Matches Web cursorCliChat: Cursor CLI transcripts live on disk, not under cursordb:/cursorhost:.
    private var cursorCliChat: Bool {
        session?.isCursorCliChat == true
    }
    /// True for a local Cursor desktop chat even while its initial cursorChat state is loading.
    private var isCursorDesktopSession: Bool {
        // Peer proxy does not expose /api/cursor/chat; keep peer Cursor sessions on the terminal path.
        api.via == nil && (sessionID ?? "").hasPrefix("cursor:") && !cursorCliChat && !hasKnownPane && !cursorNotFound
    }
    /// A Cursor desktop chat whose daemon state has loaded.
    private var cursorDesktop: Bool { isCursorDesktopSession && cursorChat != nil }
    /// True for a local Claude Code Desktop chat with no tmux pane.
    private var isClaudeDesktopSession: Bool {
        guard api.via == nil, sessionID != nil, agentKey(agent) == "claude", !hasKnownPane, !claudeDeskNotFound else { return false }
        return session?.entrypoint == "claude-desktop" || session?.entrypoint == "local-agent"
    }
    private var claudeDesktop: Bool { isClaudeDesktopSession && claudeDesk != nil }
    private var claudeDeskActive: Bool { busyCLI || (claudeDesk?.running == true) }
    private var claudeDeskSendBlocked: Bool { claudeDesktop && claudeDesk?.canSend == false }
    private var reachable: Bool {
        if drivenID != nil { return !closed }
        if isCursorDesktopSession || isClaudeDesktopSession { return true }
        if capabilities?.canSend == true { return true }
        return pane?.sendable ?? true
    }
    private var cursorDirectReady: Bool {
        guard let c = cursorChat, c.canSend else { return false }
        return c.deliveryMode == "desk-ax" || c.deliveryMode == "official-bridge"
    }
    private var cursorActive: Bool { busyCLI || hasRunningSubagents || (cursorChat?.subagentRunning == true) }
    private var cursorSendBlocked: Bool { cursorDesktop && cursorChat?.canSend == false }
    private var cursorIdleActive: Bool { cursorIdle }
    private var showOpenParentPrimary: Bool {
        cursorDesktop && cursorSendBlocked && (cursorChat?.isSubagent == true) && !(cursorChat?.parentSessionId ?? "").isEmpty
    }
    private var showContinuePrimary: Bool {
        !showOpenParentPrimary && cursorDesktop && (cursorSendBlocked || cursorIdleActive) && cursorChat?.canContinueAcp == true
    }
    private var showOpenPrimary: Bool {
        !showOpenParentPrimary && cursorDesktop && cursorSendBlocked && !(cursorChat?.canContinueAcp ?? false)
    }
    private var hasContent: Bool { !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || !tray.ids.isEmpty }
    private var actionLabel: String {
        let body = text.trimmingCharacters(in: .whitespacesAndNewlines)
        if tray.ids.isEmpty && body.hasPrefix("!") && bashCapable { return "Run" }
        if claudeDesktop { return claudeDeskActive ? "Queue" : "Send" }
        if cursorDesktop { return cursorActive && cursorChat?.listening != true && !cursorDirectReady ? "Queue" : "Send" }
        if drivenID != nil {
            if tray.ids.isEmpty && (body.hasPrefix("/side ") || body.hasPrefix("/model ")) { return "Send" }
            if !daemonQueue.isEmpty { return "Queue" }
            if busyCLI || drivenStatus == "waiting" {
                return capabilities?.canQueue == false && capabilities?.canSteer == true ? "Steer" : "Queue"
            }
        }
        return busyCLI ? "Queue" : "Send"
    }

    @ViewBuilder private var deliveryDetails: some View {
        if capabilities?.canSend == false, let why = capabilities?.reasons?["send"] {
            Text(why).font(.footnote).foregroundStyle(Tok.need)
        }
        if capabilities?.controller != nil || !receipts.isEmpty {
            Menu {
                if let cap = capabilities {
                    Section("Destination") {
                        if let machine = cap.machine { Text(machine) }
                        if let controller = cap.controller { Text(controller) }
                        if let native = cap.nativeId { Text(native) }
                        if let observed = cap.observedAt { Text(observed) }
                    }
                }
                if !receipts.isEmpty {
                    Section("Recent commands") {
                        ForEach(receipts.prefix(10)) { receipt in
                            let date = Date(timeIntervalSince1970: Double(receipt.updatedAt) / 1000)
                            Text("\(receipt.mode) · \(receipt.state) · \(date.formatted(date: .abbreviated, time: .standard)) · \(receipt.id.prefix(8))")
                        }
                    }
                }
            } label: {
                HStack {
                    Text(capabilities?.controller ?? "Delivery")
                    if let last = receipts.first { Text("· \(last.mode) \(last.state)") }
                    Image(systemName: "chevron.down")
                }
                .font(.caption)
                .foregroundStyle(["unknown", "failed"].contains(receipts.first?.state ?? "") ? Tok.need : Tok.fg2)
            }
        }
    }

    private var canSend: Bool {
        reachable
            && (isCursorDesktopSession || isClaudeDesktopSession || capabilities?.canSend != false)
            && !cursorSendBlocked && !claudeDeskSendBlocked
            && !(isCursorDesktopSession && cursorChat == nil)
            && !(isClaudeDesktopSession && claudeDesk == nil)
            && !sending && !tray.uploading && hasContent
    }
    private var canStopNow: Bool {
        if drivenID != nil { return !closed && (busyCLI || drivenStatus == "waiting") && (capabilities?.canStop ?? true) }
        if cursorDesktop { return cursorActive && (capabilities?.canStop ?? true) }
        if claudeDesktop { return claudeDeskActive && (capabilities?.canStop ?? true) }
        return busyCLI && sessionID != nil && !isCursorDesktopSession && !isClaudeDesktopSession && reachable && (capabilities?.canStop ?? (pane?.sendable ?? true))
    }
    private var draftKey: String { "chat:" + api.pushKey(draftID ?? sessionID ?? drivenID ?? "") }
    /// Claude Code and Codex run a line that starts with ! as a shell command in their terminal.
    private var bashCapable: Bool { sessionID != nil && ["claude", "codex"].contains(agentKey(agent)) }
    /// Agents with slash commands and skill completion in driven threads or sendable terminal panes.
    private var slashCapable: Bool {
        let key = agentKey(agent)
        guard ["claude", "codex", "cursor", "opencode", "pi"].contains(key) else { return false }
        if drivenID != nil && !closed { return true }
        return bashCapable || (sessionID != nil && pane?.sendable == true)
    }
    private var bangTyped: Bool { text.hasPrefix("!") }
    private var bashMode: Bool { bashCapable && bangTyped }
    /// The text Clear removed, kept 5 s for Undo.
    @State private var clearedText: String?
    @State private var slashPanel: SlashPanel?
    /// This agent's usage credits, shown under the status line.
    @State private var credits: String?
    @AppStorage("composerStatusOpen") private var statusOpen = false
    @State private var skillCmds: [(String, String)] = []
    /// While the box holds "/word" with no space: the agent's built-in commands and skills that match.
    private var slashHits: [(String, String)] {
        guard slashCapable, text.hasPrefix("/"), !text.contains(" "), !text.contains("\n") else { return [] }
        let q = text.dropFirst().lowercased()
        let all = agentSlashCommands(agentKey(agent)) + skillCmds
        var seen = Set<String>()
        return all.filter { q.isEmpty || $0.0.lowercased().contains(q) }.filter { seen.insert($0.0).inserted }.prefix(8).map { $0 }
    }

    @ViewBuilder
    private var composerTopStatus: some View {
        if reachable, let detail = queue?.activityDetail, !detail.isEmpty {
            VStack(alignment: .leading, spacing: 4) {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    Image(systemName: "circle.fill").amIcon(7).foregroundStyle(Tok.run)
                        .symbolEffect(.pulse, options: .repeating)
                    Text(detail[0]).font(.caption).foregroundStyle(Tok.fg2).lineLimit(3)
                }
                if detail.count > 1 {
                    Text(detail.dropFirst().joined(separator: "\n"))
                        .font(.caption2.monospaced()).foregroundStyle(Tok.muted)
                        .lineLimit(5).frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.leading, 13)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, 10).padding(.vertical, 7)
            .background(Tok.panel2, in: RoundedRectangle(cornerRadius: 8))
            .overlay(RoundedRectangle(cornerRadius: 8).stroke(Tok.line, lineWidth: 0.5))
            .accessibilityElement(children: .combine)
        }
        if reachable, let a = queue?.activity, !a.isEmpty {
            HStack(spacing: 6) {
                Image(systemName: "circle.fill").amIcon(7).foregroundStyle(Tok.accent)
                    .symbolEffect(.pulse, options: .repeating)
                Text(a).font(.caption).foregroundStyle(.secondary).lineLimit(1)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityElement(children: .combine)
        }
        let sl = (reachable ? queue?.statusLine ?? [] : []) + (credits.map { [$0] } ?? [])
        // One line by default and none while typing; a tap shows every line.
        if !sl.isEmpty, !focused {
            Button { withAnimation(.snappy) { statusOpen.toggle() } } label: {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    Text(statusOpen ? sl.joined(separator: "\n") : sl[0])
                        .font(.caption2.monospaced()).foregroundStyle(.secondary)
                        .lineLimit(statusOpen ? 6 : 1).truncationMode(.tail)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    if sl.count > 1 {
                        Image(systemName: statusOpen ? "chevron.up" : "chevron.down")
                            .font(.caption2.weight(.semibold)).foregroundStyle(Tok.muted)
                    }
                }
                .padding(.horizontal, 14)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel(statusOpen ? "Hide the status lines" : "Show all status lines")
        }
        if let d = queue?.draft, !d.isEmpty, reachable {
            VStack(alignment: .leading, spacing: 6) {
                Text("IN THE TERMINAL BOX").font(Typo.ui(10.5, .semibold)).tracking(0.5).foregroundStyle(Tok.muted)
                Text(d).font(Typo.mono(13)).foregroundStyle(Tok.fg).lineLimit(4)
                    .frame(maxWidth: .infinity, alignment: .leading).textSelection(.enabled)
                HStack(spacing: 8) {
                    Spacer()
                    Button("Edit here") {
                        Task {
                            if await act("clear-draft", nil) { text = withInsert(text, d) }
                        }
                    }.buttonStyle(.am(.ghost)).disabled(acting)
                    Button("Clear") { Task { _ = await act("clear-draft", nil) } }.buttonStyle(.am(.ghost)).disabled(acting)
                }
            }
            .padding(10)
            .background(Tok.panel, in: RoundedRectangle(cornerRadius: 8))
            .overlay(RoundedRectangle(cornerRadius: 8).strokeBorder(Tok.line2, style: StrokeStyle(lineWidth: 1, dash: [4, 3])))
            .padding(.horizontal, 4)
        }
    }

    @ViewBuilder
    private var composerQueueSections: some View {
        if let q = queue, ((q.items?.isEmpty == false) || (q.supported && ((q.hidden ?? 0) > 0 || cliAll))) {
            queueBox(q, q.items ?? [])
        }
        if let qKey = drivenID ?? draftID, (!daemonQueue.isEmpty || queuePaused == "terminal") {
            daemonQueueBox(qKey)
        }
    }

    @ViewBuilder
    private var composerDegradedBanner: some View {
        if let d = capabilities?.degraded, let msg = d.message, !msg.isEmpty {
            degradedRow(icon: "exclamationmark.triangle.fill", color: Tok.need, text: msg, actionLabel: d.actionLabel, action: d.action)
        } else if !reachable {
            degradedRow(
                icon: closed ? "lock" : "terminal",
                color: Tok.muted,
                text: closed ? "This thread is closed." : "Terminal not reachable from phone.",
                actionLabel: nil, action: nil
            )
        } else if cursorSendBlocked, let c = cursorChat {
            let b = cursorBlockedBanner(c)
            degradedRow(icon: "exclamationmark.triangle.fill", color: Tok.need, text: b.0, actionLabel: b.1, action: b.2)
        } else if claudeDeskSendBlocked, let cd = claudeDesk {
            let b = claudeBlockedBanner(cd)
            degradedRow(icon: "exclamationmark.triangle.fill", color: Tok.need, text: b.0, actionLabel: b.1, action: b.2)
        }
    }

    private func cursorBlockedBanner(_ c: CursorChatState) -> (String, String?, String?) {
        if c.cursorRunning == false {
            return ("Cursor desktop is not running on your Mac.", "Open in Cursor", "open-app")
        }
        if c.deskConnected && !c.deskAxTrusted {
            return ("Enable Accessibility for agent-monitor on your Mac to send directly.", "Grant Accessibility", "enable-ax")
        }
        if c.isSubagent {
            let hasParent = !(c.parentSessionId ?? "").isEmpty
            return ("Cursor Desktop subagents do not accept direct messages. Stop this subagent or message the parent chat.", hasParent ? "Open parent chat" : nil, hasParent ? "open-parent" : nil)
        }
        if c.archived {
            return ("Archived Cursor Desktop chats are read-only.", c.canContinueAcp ? "Continue in Cursor ACP" : nil, c.canContinueAcp ? "continue-acp" : nil)
        }
        if c.draft {
            return ("Send the first message in Cursor Desktop before messaging from agent-monitor.", nil, nil)
        }
        if c.canContinueAcp {
            return ("Chat is idle in Cursor. Open in Cursor or continue in background.", "Continue in background", "continue-acp")
        }
        return ("Chat is idle in Cursor. Open in Cursor or continue in background.", "Open in Cursor", "open-app")
    }

    private func claudeBlockedBanner(_ cd: ClaudeDeskChatState) -> (String, String?, String?) {
        if !cd.appRunning {
            return ("Claude Desktop is not running on your Mac.", "Open Claude Desktop", "open-app")
        }
        if cd.deskConnected && !cd.axTrusted {
            return ("Enable Accessibility for agent-monitor on your Mac to send.", "Grant Accessibility", "enable-ax")
        }
        return ("Cannot send to Claude Desktop right now.", nil, nil)
    }

    private func degradedRow(icon: String, color: Color, text: String, actionLabel: String?, action: String?) -> some View {
        HStack(spacing: 8) {
            Image(systemName: icon).font(.caption).foregroundStyle(color)
            Text(text).font(.caption).foregroundStyle(Tok.fg2).lineLimit(2)
            Spacer(minLength: 4)
            if let label = actionLabel, !label.isEmpty {
                Button(label) {
                    Task { await runDegradedAction(action ?? "") }
                }
                .buttonStyle(.am(.ghost))
                .disabled(acting)
            }
        }
        .padding(.horizontal, 10).padding(.vertical, 7)
        .background(color.opacity(0.10), in: RoundedRectangle(cornerRadius: Radius.chip, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: Radius.chip, style: .continuous).stroke(color.opacity(0.28), lineWidth: 0.75))
        .padding(.horizontal, 4)
    }

    private func runDegradedAction(_ action: String) async {
        switch action {
        case "open-parent":
            if let pid = cursorChat?.parentSessionId, !pid.isEmpty {
                store.openThread(pid)
            }
        case "continue-acp", "continue_acp", "continue_background", "cursor-acp":
            await continueInBackground()
        case "open-app":
            if isClaudeDesktopSession || claudeDesktop || capabilities?.kind == "claude-desktop" {
                await openInClaudeDesktop()
            } else if isCursorDesktopSession || cursorDesktop || capabilities?.kind == "cursor-desktop" {
                await openInCursor()
            } else if session?.entrypoint == "codex-desktop" || capabilities?.kind == "codex-desktop" {
                await wakeCodexDesktop()
            } else {
                store.tab = .settings
            }
        case "open_cursor", "cursor-open":
            await openInCursor()
        case "open_claude_desktop", "cd-open":
            await openInClaudeDesktop()
        case "enable-ax", "open-accessibility":
            error = nil
            status = "On your Mac, open System Settings -> Privacy & Security -> Accessibility and enable agent-monitor.app."
            ToastCenter.shared.show("Grant Accessibility to agent-monitor.app on your Mac", icon: "hand.raised")
            store.tab = .settings
        case "open-settings", "open-desk":
            store.tab = .settings
        case "resume":
            if let sid = sessionID {
                await cursorResumeAction(sid)
            }
        default:
            await loadCapabilities()
        }
    }

    @ViewBuilder
    private var composerDesktopAndControls: some View {
        composerDegradedBanner
        if cursorDesktop, let c = cursorChat { cursorBar(c) }
        if claudeDesktop, let cd = claudeDesk { claudeDeskBar(cd) }
        if cursorDesktop, (cursorIdleActive || cursorSendBlocked) {
            HStack(spacing: 8) {
                if cursorChat?.canContinueAcp == true && !showContinuePrimary {
                    Button { Task { await continueInBackground() } } label: {
                        Label("Continue in background", systemImage: "arrow.triangle.branch")
                    }
                    .buttonStyle(.am(.pri)).disabled(acting)
                }
                if !showOpenPrimary {
                    Button { Task { await openInCursor() } } label: {
                        Label("Open in Cursor", systemImage: "macwindow")
                    }
                    .buttonStyle(.am(.ghost)).disabled(acting)
                }
            }
            .padding(.horizontal, 6)
        }
        if let d = drivenID, !closed {
            drivenPickerBar(d)
        } else if let sid = sessionID, !isCursorDesktopSession, !isClaudeDesktopSession, reachable {
            watchedControlBar(sid)
        } else if agentKey(agent) == "codex", capabilities?.wave5?.codexWakeEligible == true {
            HStack(spacing: 8) {
                if let tr = activeTransport { transportBadgeView(tr) }
                Button {
                    Task { await wakeCodexDesktop() }
                } label: {
                    Label("Wake Codex Desktop", systemImage: "bell.badge")
                }
                .buttonStyle(.am(.ghost)).disabled(acting)
                Spacer(minLength: 0)
            }
            .padding(.horizontal, 6)
        }
        deliveryDetails
        if let error {
            Text(error).font(.footnote).foregroundStyle(Tok.err).lineLimit(4).padding(.horizontal, 6)
        } else if let status {
            Text(status).font(.footnote).foregroundStyle(Tok.muted).lineLimit(3).padding(.horizontal, 6)
        }
    }

    @ViewBuilder
    private var composerAuxBars: some View {
        if !tray.isEmpty {
            AttachmentChips(tray: tray).padding(.horizontal, 4)
        }
        if busyCLI, let t = draftID, reachable {
            DoneBellChip(threadID: t).padding(.horizontal, 6)
        }
        DictationBar(dictation: dictation, text: $text)
        if bashMode || (focused && (text.isEmpty || histIdx >= 0)) {
            HStack(spacing: 8) {
                if bashMode {
                    Text("BASH").font(Typo.mono(11, .bold)).tracking(0.5)
                        .padding(.horizontal, 6).padding(.vertical, 2)
                        .background(Tok.needSoft, in: RoundedRectangle(cornerRadius: 4))
                        .foregroundStyle(Tok.need)
                    Text("in the terminal").font(.footnote).foregroundStyle(Tok.fg2).lineLimit(1)
                } else {
                    Text("Earlier prompts").font(.footnote).foregroundStyle(Tok.fg2).lineLimit(1)
                }
                Spacer()
                // Up and Down walk earlier ! commands like a shell; Down past the newest restores what was typed.
                Button { walkHistory(1) } label: { Image(systemName: "chevron.up") }
                    .buttonStyle(.am(.ghost)).accessibilityLabel("Older command")
                    .disabled(histIdx + 1 >= histList.count)
                Button { walkHistory(-1) } label: { Image(systemName: "chevron.down") }
                    .buttonStyle(.am(.ghost)).accessibilityLabel("Newer command")
                    .disabled(histIdx < 0)
                if bashMode, let onHistory {
                    Button(action: onHistory) { Image(systemName: "clock.arrow.circlepath") }
                        .buttonStyle(.am(.ghost)).accessibilityLabel("Command history")
                } else if !bashMode {
                    Button { showPrompts = true } label: { Image(systemName: "clock.arrow.circlepath") }
                        .buttonStyle(.am(.ghost)).accessibilityLabel("Earlier prompts")
                }
            }
            .padding(.horizontal, 6)
        }
        if !slashHits.isEmpty {
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    ForEach(slashHits, id: \.0) { c in
                        Button { text = "/\(c.0) " } label: {
                            HStack(spacing: 8) {
                                Text("/\(c.0)").font(Typo.mono(13.5, .semibold)).foregroundStyle(Tok.fg)
                                Text(c.1).font(.footnote).foregroundStyle(Tok.muted).lineLimit(1)
                                Spacer(minLength: 0)
                            }
                            .padding(.horizontal, 12).padding(.vertical, 8).contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                    }
                }
            }
            .frame(maxHeight: 180)
            .background(Tok.panel, in: RoundedRectangle(cornerRadius: 8))
            .overlay(RoundedRectangle(cornerRadius: 8).stroke(Tok.line, lineWidth: 1))
            .padding(.horizontal, 4)
            .task(id: agent + cwd) {
                guard skillCmds.isEmpty, !cwd.isEmpty,
                      let list = try? await api.skills(agent: agentKey(agent), cwd: cwd) else { return }
                skillCmds = list.compactMap { s in
                    let name = (s.insert ?? "/" + s.name).trimmingCharacters(in: CharacterSet(charactersIn: "/$ "))
                    return name.isEmpty ? nil : (name, s.description ?? "skill")
                }
            }
        }
        if text.isEmpty, clearedText == nil, focused || editingReplies, slashHits.isEmpty, reachable {
            SavedRepliesBar(text: $text, editing: $editingReplies)
        }
        if !text.isEmpty || clearedText != nil {
            HStack(spacing: 8) {
                Spacer()
                if text.isEmpty, let c = clearedText {
                    Button("Undo clear") { text = c; clearedText = nil }.buttonStyle(.am(.ghost))
                } else {
                    Button { copyToPasteboard(text) } label: { Label("Copy", systemImage: "doc.on.doc") }
                        .buttonStyle(.am(.ghost))
                    Button {
                        let c = text
                        clearedText = c; text = ""
                        Task { try? await Task.sleep(for: .seconds(5)); if clearedText == c { clearedText = nil } }
                    } label: { Label("Clear", systemImage: "xmark.circle") }
                        .buttonStyle(.am(.ghost))
                }
            }
            .font(.footnote).padding(.horizontal, 6)
        }
    }

    @ViewBuilder
    private var composerInputRow: some View {
        HStack(alignment: .bottom, spacing: 6) {
            // The peer proxy passes JSON only, so files cannot reach another Mac.
            if focused {
                Button { focused = false } label: {
                    Image(systemName: "keyboard.chevron.compact.down").amIcon(17, .medium)
                        .foregroundStyle(Tok.fg2).frame(width: 44, height: 44).contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel("Hide keyboard")
            } else if api.via == nil {
                AttachButton(tray: tray)
                    .disabled(!reachable || isCursorDesktopSession || isClaudeDesktopSession)
            }
            HStack(alignment: .bottom, spacing: 0) {
                TextField(placeholder, text: $text, axis: .vertical)
                    .font(bashMode ? Typo.mono(sizeClass, compact: 16, regular: 14.5) : Typo.ui(sizeClass, compact: 17, regular: 15))
                    .foregroundStyle(Tok.fg)
                    .lineLimit(1...(typeSize.isAccessibilitySize ? 3 : 6))
                    .focused($focused)
                    .disabled(!reachable)
                    .padding(.leading, isCompact ? 14 : 13).padding(.vertical, isCompact ? 10 : 9)
                    .frame(minHeight: isCompact ? 46 : 42)
                if reachable && (focused || !text.isEmpty) {
                    Button { focused = false; fullEditor = true } label: {
                        Image(systemName: "arrow.up.left.and.arrow.down.right").amIcon(14, .semibold)
                            .foregroundStyle(Tok.fg2).frame(width: isCompact ? 44 : 32, height: isCompact ? 46 : 42).contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Open full editor")
                }
                MicButton(dictation: dictation, text: $text, size: 40)
                    .disabled(!reachable)
                    .padding(.trailing, 2).padding(.bottom, isCompact ? 3 : 1)
            }
            .background(bashMode ? Tok.needSoft : Tok.canvas.opacity(0.55), in: RoundedRectangle(cornerRadius: Radius.box, style: .continuous))
            .overlay(RoundedRectangle(cornerRadius: Radius.box, style: .continuous)
                .stroke(bashMode ? Tok.need : focused ? Tok.accent : Tok.line, lineWidth: 1))
            if canStopNow { stopActionButton }
            primaryActionButton
        }
        .opacity(reachable ? 1 : 0.6)
    }

    private var composerLayout: some View {
        VStack(alignment: .leading, spacing: 6) {
            composerTopStatus
            composerQueueSections
            composerDesktopAndControls
            composerAuxBars
            composerInputRow
        }
        .padding(.horizontal, 10)
        .padding(.top, 10).padding(.bottom, 8)
        .glassSurface(cornerRadius: Radius.composer)
        .padding(.horizontal, 8)
        .padding(.bottom, 6)
        .background(Tok.canvas.opacity(0.001).ignoresSafeArea(edges: .bottom))
        .sensoryFeedback(.impact(weight: .medium), trigger: sentCount)
        .sensoryFeedback(.impact(weight: .medium), trigger: stopHaptic)
        .sensoryFeedback(.success, trigger: resumeHaptic)
        .sensoryFeedback(.selection, trigger: bashMode)
    }

    private var composerSheets: some View {
        composerLayout
            .sheet(isPresented: $fullEditor) {
                FullEditor(text: $text, title: placeholder, mono: bashMode, canSend: canSend) {
                    fullEditor = false
                    Task { await send() }
                }
                .amSheet()
            }
            .sheet(item: $slashPanel) { p in
                NavigationStack {
                    ScrollView {
                        VStack(alignment: .leading, spacing: 12) {
                            if p.menu { Text("A menu is open in the terminal. Answer it there.").font(.callout).foregroundStyle(.secondary) }
                            Text(p.text).font(.system(.footnote, design: .monospaced)).textSelection(.enabled)
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding()
                    }
                    .navigationTitle(p.command)
                    .navigationBarTitleDisplayMode(.inline)
                    .toolbar { ToolbarItem(placement: .confirmationAction) { Button("Done") { slashPanel = nil } } }
                }
                .presentationDetents([.medium, .large])
            }
            .sheet(isPresented: $showPrompts) {
                PromptHistorySheet(session: sessionID) { picked in
                    text = picked
                    histIdx = -1
                    focused = true
                }
            }
            .alert("Edit queued message", isPresented: Binding(get: { editingQueueItem != nil }, set: { if !$0 { editingQueueItem = nil } })) {
                TextField("Message", text: $editingQueueText)
                Button("Save") {
                    if let it = editingQueueItem {
                        let tk = editingQueueThread
                        let edited = editingQueueText.trimmingCharacters(in: .whitespacesAndNewlines)
                        editingQueueItem = nil
                        if !edited.isEmpty { Task { await saveDaemonQueueEdit(tk, item: it, text: edited) } }
                    }
                }
                Button("Cancel", role: .cancel) { editingQueueItem = nil }
            }
    }

    private var composerDraftBindings: some View {
        composerSheets
            .task(id: bashMode) { if bashMode { await loadHistory() } else if histBash { histIdx = -1 } }
            .task(id: focused) { if focused { await loadPrompts() } }
            .onChange(of: text) { _, _ in saveDraft() }
            .onReceive(NotificationCenter.default.publisher(for: .amFillComposer)) { n in
                guard reachable, let code = n.userInfo?["code"] as? String else { return }
                text = insertFor(code, lang: n.userInfo?["lang"] as? String ?? "", bash: bashCapable, cur: text)
                focused = true
            }
            .onChange(of: tray.ids) { _, _ in saveDraft() }
            // A status line is news, not state: the queue panel keeps what stays true.
            .task(id: status) {
                guard status != nil else { return }
                try? await Task.sleep(nanoseconds: 8_000_000_000)
                if !Task.isCancelled { status = nil }
            }
            .task(id: target) {
                await resetTargetState()
            }
    }

    private func resetTargetState() async {
        status = nil
        error = nil
        pane = nil
        queue = nil
        queueSeq += 1
        cursorIdle = false
        cursorNotFound = false
        cursorChat = api.via == nil ? sessionID.flatMap { store.cachedCursorChat($0) } : nil
        claudeDesk = nil
        claudeDeskNotFound = false
        cliAll = false
        daemonQueue = []
        receipts = []
        queuePaused = nil
        pickedModel = nil
        pickedMode = nil
        pickedEffort = nil
        pickedConfig = [:]
        capabilities = nil
        tray.threadID = drivenID
        #if DEBUG
        if DebugRoute.sample {
            let s = DebugRoute.screen ?? ""
            text = s.contains("bash") ? "!git status --short" : "Use the screenshot for the spacing."
            if s.contains("voice") { dictation.sample(s.contains("clean") ? .review : .listening); text = dictation.joined }
            if s.contains("status") {
                queue = try? JSONDecoder().decode(CLIQueueView.self, from: Data(#"{"supported":true,"reachable":true,"canRemove":false,"statusLine":["claude-opus-4-5 | ctx 42% | main* ~/agent-monitor-v3 | plan mode on"," 5h 42% resets 2h | wk 76% resets 50h"]}"#.utf8))
                credits = "Credits 12.40 of 50.00 USD (25%)"
                statusOpen = s.contains("open")
                text = ""
            } else if s.contains("slash") { text = "/" }
            if !s.contains("bash") && !s.contains("voice") && !s.contains("status") && !s.contains("slash") { tray.addSamples() }
            return
        }
        #endif
        restoreDraft()
    }

    private var composerPollingTasks: some View {
        composerDraftBindings
            // Only watched terminal sessions poll /pane and /cli-queue; desktop bridge chats skip both.
            .task(id: "\(sessionID ?? "")|\(isCursorDesktopSession)|\(isClaudeDesktopSession)") {
                #if DEBUG
                if DebugRoute.sample { return }
                #endif
                guard let sid = sessionID, !isCursorDesktopSession, !isClaudeDesktopSession else { return }
                await refreshLoop(sid)
            }
            .task(id: drivenID ?? "") {
                guard let d = drivenID else { return }
                if store.orchAgents == nil { await store.loadOrchAgents() }
                await loadDrivenQueue(d)
            }
            .task(id: "\(sessionID ?? "")|\(isClaudeDesktopSession)") {
                guard let sid = sessionID, isClaudeDesktopSession else { return }
                if claudeDesk == nil, let cached = store.cachedClaudeDeskChat(sid) { claudeDesk = cached }
                while !Task.isCancelled {
                    await loadClaudeDesk(sid)
                    await loadQueue(sid)
                    if claudeDeskNotFound { return }
                    try? await Task.sleep(nanoseconds: 15_000_000_000)
                }
            }
            .task(id: "\(capabilityID ?? "")|\(busyCLI)") {
                #if DEBUG
                if DebugRoute.sample { return }
                #endif
                await loadCapabilities()
            }
            .task(id: "\(sessionID ?? "")|\(cursorCliChat)|\(api.via ?? "")") {
                guard api.via == nil, let sid = sessionID, sid.hasPrefix("cursor:"), !cursorCliChat else { return }
                cursorStateGen += 1
                if cursorChat == nil, let cached = store.cachedCursorChat(sid) { cursorChat = cached }
                while !Task.isCancelled {
                    await loadCursor(sid)
                    await loadQueue(sid)
                    if cursorNotFound { return }
                    try? await Task.sleep(nanoseconds: 15_000_000_000)
                }
            }
    }

    var body: some View {
        composerPollingTasks
            .onReceive(NotificationCenter.default.publisher(for: .drivenQueueUpdated)) { n in
                guard let d = drivenID, (n.userInfo?["threadId"] as? String) == d else { return }
                if let qitems = n.userInfo?["items"] as? [DaemonQueueItem] {
                    daemonQueue = qitems.filter { $0.state != "sent" }
                    if let p = n.userInfo?["paused"] as? String { queuePaused = p.isEmpty ? nil : p }
                } else {
                    Task { await loadDrivenQueue(d) }
                }
            }
            .onReceive(NotificationCenter.default.publisher(for: .claudeDeskUpdated)) { n in
                guard isClaudeDesktopSession, let sid = sessionID else { return }
                let key = n.userInfo?["key"] as? String ?? ""
                guard key.isEmpty || key == sid else { return }
                if let st = n.userInfo?["state"] as? ClaudeDeskChatState {
                    claudeDeskNotFound = false
                    claudeDesk = st
                } else {
                    Task { await loadClaudeDesk(sid) }
                }
            }
            .onReceive(NotificationCenter.default.publisher(for: .cursorChatUpdated)) { n in
                guard api.via == nil, let sid = sessionID, sid.hasPrefix("cursor:"), !cursorCliChat else { return }
                let key = n.userInfo?["key"] as? String ?? ""
                guard key.isEmpty || key == sid else { return }
                if let state = n.userInfo?["state"] as? CursorChatState {
                    cursorStateGen += 1
                    cursorNotFound = false
                    cursorChat = state
                    if state.canSend { cursorIdle = false }
                } else {
                    Task { await loadCursor(sid) }
                }
            }
            .onReceive(NotificationCenter.default.publisher(for: .needsYouUpdated)) { _ in
                guard isCursorDesktopSession, let sid = sessionID else { return }
                let now = Date()
                guard now.timeIntervalSince(lastCursorNeedsRefresh) >= 0.4 else { return }
                lastCursorNeedsRefresh = now
                Task { await loadCursor(sid) }
            }
            .onChange(of: busyCLI) { _, _ in
                if isCursorDesktopSession, let sid = sessionID { Task { await loadCursor(sid) } }
                if isClaudeDesktopSession, let sid = sessionID { Task { await loadClaudeDesk(sid) } }
                if let d = drivenID { Task { await loadDrivenQueue(d) } }
            }
            .onChange(of: hasRunningSubagents) { _, _ in
                if isCursorDesktopSession, let sid = sessionID { Task { await loadCursor(sid) } }
            }
    }

    private var stopActionButton: some View {
        Button {
            stopHaptic += 1
            Task {
                if let d = drivenID { await stopDriven(d) }
                else if cursorDesktop, let sid = sessionID { await stopCursor(sid) }
                else if claudeDesktop, let sid = sessionID { await stopClaudeDesk(sid) }
                else { await pressStopKey() }
            }
        } label: {
            Image(systemName: "stop.fill").amIcon(14, .bold)
                .foregroundStyle(Tok.err)
                .frame(width: 36, height: 36)
                .background(Tok.err.opacity(0.15), in: Circle())
                .overlay(Circle().stroke(Tok.err.opacity(0.35), lineWidth: 1).frame(width: 36, height: 36))
                .frame(width: 44, height: 44)
                .contentShape(Circle())
        }
        .buttonStyle(.plain)
        .padding(.trailing, 8)
        .disabled(acting)
        .accessibilityLabel(drivenID != nil || cursorDesktop || claudeDesktop ? "Stop the turn" : (cursorCliChat || agentKey(agent) == "cursor") ? "Stop with Ctrl+C" : "Stop with Esc")
    }

    @ViewBuilder private var primaryActionButton: some View {
        if showOpenParentPrimary, let pid = cursorChat?.parentSessionId {
            Button { store.openThread(pid) } label: {
                HStack(spacing: 5) {
                    Image(systemName: "arrow.up.left.square").amIcon(13, .semibold)
                    Text("Open parent chat")
                        .font(Typo.ui(13, .semibold)).lineLimit(1)
                }
                .foregroundStyle(Tok.onAccent)
                .padding(.horizontal, 12).frame(height: 36)
                .background(Tok.accent, in: Capsule())
                .frame(minHeight: 44)
                .contentShape(Capsule())
            }
            .buttonStyle(.plain)
            .disabled(acting)
            .hoverEffect(.lift)
            .accessibilityLabel("Open parent chat")
        } else if showContinuePrimary {
            Button { Task { await continueInBackground() } } label: {
                HStack(spacing: 5) {
                    if acting {
                        ProgressView().controlSize(.small).tint(Tok.onAccent)
                    } else {
                        Image(systemName: "arrow.triangle.branch").amIcon(13, .semibold)
                    }
                    Text(acting ? "Starting…" : "Continue in background")
                        .font(Typo.ui(13, .semibold)).lineLimit(1)
                }
                .foregroundStyle(Tok.onAccent)
                .padding(.horizontal, 12).frame(height: 36)
                .background(Tok.accent, in: Capsule())
                .frame(minHeight: 44)
                .contentShape(Capsule())
            }
            .buttonStyle(.plain)
            .disabled(acting)
            .hoverEffect(.lift)
            .accessibilityLabel("Continue in background")
        } else if showOpenPrimary {
            Button { Task { await openInCursor() } } label: {
                HStack(spacing: 5) {
                    if acting {
                        ProgressView().controlSize(.small).tint(Tok.onAccent)
                    } else {
                        Image(systemName: "macwindow").amIcon(13, .semibold)
                    }
                    Text("Open in Cursor")
                        .font(Typo.ui(13, .semibold)).lineLimit(1)
                }
                .foregroundStyle(Tok.onAccent)
                .padding(.horizontal, 12).frame(height: 36)
                .background(Tok.accent, in: Capsule())
                .frame(minHeight: 44)
                .contentShape(Capsule())
            }
            .buttonStyle(.plain)
            .disabled(acting)
            .hoverEffect(.lift)
            .accessibilityLabel("Open in Cursor")
        } else {
            Button { Task { await send() } } label: {
                HStack(spacing: 4) {
                    if sending { ProgressView().controlSize(.small).tint(Tok.panel) }
                    else { Text(actionLabel).font(.subheadline.weight(.semibold)).fixedSize() }
                }
                .foregroundStyle(canSend ? Tok.panel : Tok.muted)
                .padding(.horizontal, 12)
                .frame(minWidth: 52, minHeight: 36)
                .background((canSend || sending) ? Tok.fg : Tok.panel3, in: Capsule())
                .frame(minHeight: 44)
                .contentShape(Capsule())
            }
            .buttonStyle(.plain)
            .disabled(!canSend)
            .keyboardShortcut(.return, modifiers: .command)
            .hoverEffect(.lift)
            .accessibilityLabel(actionLabel)
        }
    }

    private func loadClaudeDesk(_ sid: String) async {
        do {
            let c = try await api.claudeDeskChat(sid)
            guard sid == sessionID else { return }
            claudeDeskNotFound = false
            claudeDesk = c
            if api.via == nil { store.cacheClaudeDeskChat(sid, c) }
        } catch let e as APIError where [403, 404, 405, 501].contains(e.status) {
            guard sid == sessionID else { return }
            claudeDeskNotFound = true
            claudeDesk = nil
        } catch {
            // Keep the last known state across transient network blips.
        }
    }

    private func updateReceipts(_ r: QueueResponse) {
        receipts = r.receipts ?? []
        for r in receipts {
            DraftStore.shared.reconcile(draftKey, id: r.id, state: r.state)
        }
    }

    private func loadDrivenQueue(_ d: String) async {
        guard let r = try? await api.threadQueue(d), d == drivenID, !Task.isCancelled else { return }
        updateReceipts(r)
        daemonQueue = (r.items ?? []).filter { $0.state != "sent" }
        queuePaused = (r.paused?.isEmpty == false) ? r.paused : nil
    }

    private func loadCursor(_ sid: String) async {
        let gen = cursorStateGen
        do {
            let c = try await api.cursorChat(sid)
            // Discard stale GET responses started before a newer WS push or session switch.
            guard gen == cursorStateGen, sid == sessionID else { return }
            cursorNotFound = false
            cursorChat = c
            if api.via == nil { store.cacheCursorChat(sid, c) }
            if c.canSend { cursorIdle = false }
        } catch let e as APIError where [403, 404, 405, 501].contains(e.status) {
            guard gen == cursorStateGen, sid == sessionID else { return }
            cursorNotFound = true
            cursorChat = nil
        } catch {
            // Keep the last known state across transient network blips.
        }
    }

    private func cursorResumeNeedItem(for sid: String) -> NeedsYouItem? {
        store.needsYouItems.first {
            $0.kind == "error" &&
            $0.promptKey?.hasPrefix("cursor-resume:") == true &&
            ($0.sessionId == sid || $0.threadId == sid || (draftID != nil && $0.threadId == draftID))
        }
    }

    private func cursorResumeAction(_ sid: String) async {
        acting = true
        defer { acting = false }
        let need = cursorResumeNeedItem(for: sid)
        let fallbackKey = "cursor-err:" + (sid.hasPrefix("cursor:") ? String(sid.dropFirst("cursor:".count)) : sid)
        let dropKey = need?.key ?? fallbackKey
        do {
            let already = try await api.cursorResume(sid, key: need?.promptKey)
            error = nil
            status = already ? "Already running in Cursor." : "Resumed in Cursor."
            store.dropNeedsYou(key: dropKey, promptKey: need?.promptKey)
            await store.loadNeedsYou()
            await loadCapabilities()
        } catch let e as APIError where e.status == 409 {
            error = nil
            status = "Already resolved."
            store.dropNeedsYou(key: dropKey, promptKey: need?.promptKey)
            await store.loadNeedsYou()
            await loadCapabilities()
        } catch {
            self.error = error.localizedDescription
            ToastCenter.shared.show("Could not resume: \(error.localizedDescription)", icon: "xmark.octagon")
            await store.restoreNeedsYou(key: dropKey, promptKey: need?.promptKey)
        }
        await loadCursor(sid)
    }

    private func cursorDismissStopAction(_ sid: String) async {
        acting = true
        defer { acting = false }
        let need = cursorResumeNeedItem(for: sid)
        let fallbackKey = "cursor-err:" + (sid.hasPrefix("cursor:") ? String(sid.dropFirst("cursor:".count)) : sid)
        let dropKey = need?.key ?? fallbackKey
        do {
            try await api.cursorDismissStop(sid)
            error = nil
            store.dropNeedsYou(key: dropKey, promptKey: need?.promptKey)
            await store.loadNeedsYou()
            await loadCapabilities()
        } catch {
            self.error = error.localizedDescription
            ToastCenter.shared.show("Could not dismiss: \(error.localizedDescription)", icon: "xmark.octagon")
            await store.restoreNeedsYou(key: dropKey, promptKey: need?.promptKey)
        }
        await loadCursor(sid)
    }

    private func cursorBar(_ c: CursorChatState) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            if c.listening {
                cursorRow("Cursor waits for your message", "End turn") { try await api.cursorRelease($0) }
            } else if c.stopped {
                HStack(spacing: 8) {
                    Text(c.stopReason.isEmpty ? "Cursor stopped" : "Cursor stopped · \(c.stopReason)")
                        .font(.caption).foregroundStyle(Tok.err).lineLimit(2)
                    Spacer(minLength: 4)
                    if c.canResume {
                        Button("Resume") {
                            guard let sid = sessionID else { return }
                            resumeHaptic += 1
                            Task { await cursorResumeAction(sid) }
                        }.buttonStyle(.am(.ghost)).disabled(acting)
                    }
                    Button("Dismiss") {
                        guard let sid = sessionID else { return }
                        Task { await cursorDismissStopAction(sid) }
                    }.buttonStyle(.am(.ghost)).disabled(acting)
                }
            }
            if !c.cursorQueued.isEmpty {
                let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
                let chatIdle = !cursorActive && !c.listening
                let allStale = chatIdle && c.cursorQueued.allSatisfy { $0.queuedAtMs > 0 && (nowMs - $0.queuedAtMs) > 120_000 }
                VStack(alignment: .leading, spacing: 4) {
                    Eyebrow(text: "\(allStale ? "Stale in Cursor" : "Queued in Cursor") · \(c.cursorQueued.count)")
                    ForEach(Array(c.cursorQueued.enumerated()), id: \.offset) { i, it in
                        let ageMs = it.queuedAtMs > 0 ? max(0, nowMs - it.queuedAtMs) : 0
                        let showAge = it.queuedAtMs > 0 && ageMs > 120_000
                        let isStale = showAge && chatIdle
                        VStack(alignment: .leading, spacing: 4) {
                            HStack(alignment: .firstTextBaseline, spacing: 8) {
                                Text(i == 0 ? "next" : "#\(i + 1)")
                                    .font(Typo.mono(11)).foregroundStyle(Tok.muted).fixedSize()
                                Text(it.text.isEmpty
                                     ? (it.images > 0 ? "(\(it.images) \(it.images == 1 ? "image" : "images"))" : "(empty)")
                                     : it.text)
                                    .font(Typo.mono(13)).foregroundStyle(Tok.fg)
                                    .lineLimit(3).truncationMode(.tail)
                                    .frame(maxWidth: .infinity, alignment: .leading)
                                    .textSelection(.enabled)
                                if it.images > 0 && !it.text.isEmpty {
                                    Text("\(it.images) img")
                                        .font(Typo.xs).foregroundStyle(Tok.muted).fixedSize()
                                }
                            }
                            if showAge {
                                Text(isStale ? "Stale in Cursor · queued \(formatQueueAge(ageMs)) ago" : "queued \(formatQueueAge(ageMs)) ago")
                                    .font(Typo.xs)
                                    .foregroundStyle(isStale ? Tok.need : Tok.muted)
                            }
                            HStack(spacing: 6) {
                                Spacer(minLength: 0)
                                Button("Steer") { Task { await cursorNativeAct("steer", index: i, text: it.text) } }
                                    .buttonStyle(.am(.ghost)).disabled(acting)
                                Button("Send now") { Task { await cursorNativeAct("send_now", index: i, text: it.text) } }
                                    .buttonStyle(.am(.ghost)).disabled(acting)
                                Button("Remove") { Task { await cursorNativeAct("remove", index: i, text: it.text) } }
                                    .buttonStyle(.am(.ghost)).disabled(acting)
                            }
                        }
                        .padding(.horizontal, 10).padding(.vertical, 6)
                        .background(Tok.panel3, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                        .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke((isStale ? Tok.need : Tok.run).opacity(0.35), lineWidth: 1))
                    }
                }
            }
            if !c.queued.isEmpty {
                VStack(alignment: .leading, spacing: 4) {
                    HStack {
                        Eyebrow(text: "Queued in agent-monitor · \(c.queued.count)")
                        Spacer()
                        Button("Clear") {
                            guard let sid = sessionID else { return }
                            Task {
                                acting = true
                                defer { acting = false }
                                do { try await api.cursorClear(sid); error = nil } catch { self.error = error.localizedDescription }
                                await loadCursor(sid)
                            }
                        }
                        .buttonStyle(.am(.ghost)).disabled(acting)
                    }
                    ForEach(Array(c.queued.enumerated()), id: \.offset) { i, body in
                        HStack(spacing: 6) {
                            Text(i == 0 && c.cursorQueued.isEmpty ? "next" : "#\(i + 1)")
                                .font(Typo.mono(11)).foregroundStyle(Tok.muted).fixedSize()
                            Text(body)
                                .font(Typo.mono(13)).foregroundStyle(Tok.fg)
                                .lineLimit(3).truncationMode(.tail)
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .textSelection(.enabled)
                            Button {
                                guard let sid = sessionID else { return }
                                Task {
                                    acting = true
                                    defer { acting = false }
                                    do {
                                        try await api.cursorRemove(sid, index: i, text: body)
                                        text = text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? body : "\(text)\n\(body)"
                                        focused = true
                                        error = nil
                                    } catch { self.error = error.localizedDescription }
                                    await loadCursor(sid)
                                }
                            } label: {
                                Image(systemName: "pencil").font(.caption2.weight(.semibold)).foregroundStyle(Tok.fg2)
                                    .frame(width: 32, height: 32).contentShape(Rectangle())
                            }
                            .buttonStyle(.plain).disabled(acting)
                            .accessibilityLabel("Edit queued message")
                            Button {
                                guard let sid = sessionID else { return }
                                Task {
                                    acting = true
                                    defer { acting = false }
                                    do { try await api.cursorRemove(sid, index: i, text: body); error = nil } catch { self.error = error.localizedDescription }
                                    await loadCursor(sid)
                                }
                            } label: {
                                Image(systemName: "xmark").font(.caption2.weight(.semibold)).foregroundStyle(Tok.muted)
                                    .frame(width: 32, height: 32).contentShape(Rectangle())
                            }
                            .buttonStyle(.plain).disabled(acting)
                            .accessibilityLabel("Remove queued message")
                        }
                        .padding(.horizontal, 10).padding(.vertical, 6)
                        .background(Tok.panel3, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                        .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke(Tok.line2, lineWidth: 1))
                        .contextMenu {
                            Button("Edit") {
                                guard let sid = sessionID else { return }
                                Task {
                                    acting = true
                                    defer { acting = false }
                                    do {
                                        try await api.cursorRemove(sid, index: i, text: body)
                                        text = text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? body : "\(text)\n\(body)"
                                        error = nil
                                    } catch { self.error = error.localizedDescription }
                                    await loadCursor(sid)
                                }
                            }
                            Button("Remove", role: .destructive) {
                                guard let sid = sessionID else { return }
                                Task {
                                    acting = true
                                    defer { acting = false }
                                    do { try await api.cursorRemove(sid, index: i, text: body); error = nil } catch { self.error = error.localizedDescription }
                                    await loadCursor(sid)
                                }
                            }
                        }
                    }
                }
            }
            if !c.listening && c.canSend && !cursorDirectReady && (c.deliveryMode == "running-queue" || cursorActive) {
                Text(c.subagentRunning || hasRunningSubagents
                     ? "Subagent running · messages queue for the next turn"
                     : "Turn running · messages queue for the next turn")
                    .font(.caption).foregroundStyle(Tok.muted)
            }
            if let pct = contextPercent {
                HStack(spacing: 6) {
                    contextBadgeView(pct)
                    Spacer(minLength: 0)
                }
            }
        }
        .padding(.horizontal, 6)
    }

    private func formatQueueAge(_ ms: Int64) -> String {
        let mins = max(1, ms / 60_000)
        if mins < 60 { return "\(mins)m" }
        let hours = mins / 60
        if hours < 24 { return "\(hours)h" }
        return "\(hours / 24)d"
    }

    private func cursorNativeAct(_ action: String, index: Int, text: String) async {
        guard let sid = sessionID else { return }
        acting = true
        defer { acting = false }
        do {
            try await api.cursorNativeQueue(sid, action: action, index: index, text: text)
            error = nil
            status = action == "remove" ? "Removed from Cursor queue." : action == "steer" ? "Steered in Cursor." : "Sent now in Cursor."
        } catch {
            self.error = error.localizedDescription
        }
        await loadCursor(sid)
    }

    private func claudeDeskBar(_ cd: ClaudeDeskChatState) -> some View {
        let chips = [cd.model, cd.effort, cd.mode].filter { !$0.isEmpty }
        return VStack(alignment: .leading, spacing: 6) {
            if !chips.isEmpty || contextPercent != nil || claudeDeskSendBlocked {
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: 6) {
                        ForEach(chips, id: \.self) { chip in
                            Text(chip)
                                .font(Typo.mono(11)).foregroundStyle(Tok.fg2)
                                .padding(.horizontal, 8).padding(.vertical, 3)
                                .background(Tok.panel2, in: Capsule())
                        }
                        if let pct = contextPercent { contextBadgeView(pct) }
                        Button {
                            guard let sid = sessionID else { return }
                            let body = text.trimmingCharacters(in: .whitespacesAndNewlines)
                            Task {
                                acting = true
                                defer { acting = false }
                                do {
                                    try await api.claudeDeskOpen(sid, text: body)
                                    error = nil
                                    status = "Opened in Claude Desktop on the Mac."
                                } catch { self.error = error.localizedDescription }
                            }
                        } label: {
                            Label("Open", systemImage: "macwindow")
                        }
                        .buttonStyle(.am(.ghost)).disabled(acting)
                    }
                }
            }
            if !cd.queued.isEmpty {
                VStack(alignment: .leading, spacing: 4) {
                    HStack {
                        Eyebrow(text: "Queued in Claude Desktop · \(cd.queued.count)")
                        Spacer()
                        Button("Clear") {
                            guard let sid = sessionID else { return }
                            Task {
                                acting = true
                                defer { acting = false }
                                do { try await api.claudeDeskClear(sid); error = nil } catch { self.error = error.localizedDescription }
                                await loadClaudeDesk(sid)
                            }
                        }
                        .buttonStyle(.am(.ghost)).disabled(acting)
                    }
                    ForEach(Array(cd.queued.enumerated()), id: \.offset) { i, body in
                        HStack(spacing: 8) {
                            Text(i == 0 ? "next" : "#\(i + 1)")
                                .font(Typo.mono(11)).foregroundStyle(Tok.muted).fixedSize()
                            Text(body)
                                .font(Typo.mono(13)).foregroundStyle(Tok.fg)
                                .lineLimit(2).truncationMode(.tail)
                                .frame(maxWidth: .infinity, alignment: .leading)
                        }
                        .padding(.horizontal, 10).padding(.vertical, 6)
                        .background(Tok.panel3, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                        .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke(Tok.line2, lineWidth: 1))
                    }
                }
            }
        }
        .padding(.horizontal, 6)
    }

    private func daemonQueueBox(_ threadKey: String) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            if queuePaused == "terminal" {
                Label("Queue paused while this session runs in a terminal.", systemImage: "pause.circle")
                    .font(.caption).foregroundStyle(Tok.need)
                    .padding(.horizontal, 6)
            }
            if !daemonQueue.isEmpty {
                Eyebrow(text: "Queued · \(daemonQueue.count)")
                ForEach(Array(daemonQueue.enumerated()), id: \.element.id) { i, it in
                    VStack(alignment: .leading, spacing: 4) {
                        HStack(alignment: .firstTextBaseline, spacing: 8) {
                            Text(i == 0 ? "next" : "#\(i + 1)")
                                .font(Typo.mono(11)).foregroundStyle(Tok.muted).fixedSize()
                            Text(it.text.isEmpty ? "(attachment)" : it.text)
                                .font(Typo.mono(13)).foregroundStyle(Tok.fg)
                                .lineLimit(3).truncationMode(.tail)
                                .frame(maxWidth: .infinity, alignment: .leading)
                        }
                        if it.uncertain == true {
                            Text("Delivery unknown. Check the transcript before you remove this item.").font(.caption).foregroundStyle(Tok.need)
                        }
                        HStack(spacing: 6) {
                            Spacer(minLength: 0)
                            let canSteer = busyCLI && (capabilities?.canSteer ?? (drivenID != nil))
                            Button(canSteer || it.mode == "steer" ? "Steer" : "Send now") {
                                Task { await daemonQueueSendNow(threadKey, item: it, steer: canSteer) }
                            }
                            .buttonStyle(.am(.ghost)).disabled(acting || it.uncertain == true)
                            Button("Edit") {
                                editingQueueThread = threadKey
                                editingQueueText = it.text
                                editingQueueItem = it
                            }
                            .buttonStyle(.am(.ghost)).disabled(acting || it.uncertain == true)
                            Button("Remove") {
                                Task { await daemonQueueRemove(threadKey, item: it) }
                            }
                            .buttonStyle(.am(.ghost)).disabled(acting)
                        }
                    }
                    .padding(.horizontal, 10).padding(.vertical, 6)
                    .background(Tok.panel3, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                    .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke(Tok.run.opacity(0.35), lineWidth: 1))
                }
            }
        }
        .padding(.horizontal, 4)
    }

    private func daemonQueueSendNow(_ threadKey: String, item: DaemonQueueItem, steer: Bool = false) async {
        acting = true
        defer { acting = false }
        do {
            try await api.queueSendNow(threadKey, itemID: item.id, steer: steer)
            error = nil
            status = steer ? "Steered into the running turn." : "Sent now."
        } catch { self.error = error.localizedDescription }
        if let d = drivenID { await loadDrivenQueue(d) } else if let sid = sessionID { await loadQueue(sid) }
    }

    private func saveDaemonQueueEdit(_ threadKey: String, item: DaemonQueueItem, text newText: String) async {
        acting = true
        defer { acting = false }
        do {
            try await api.queueEdit(threadKey, itemID: item.id, text: newText)
            error = nil
            status = "Queued message updated."
        } catch { self.error = error.localizedDescription }
        if let d = drivenID { await loadDrivenQueue(d) } else if let sid = sessionID { await loadQueue(sid) }
    }

    private func daemonQueueRemove(_ threadKey: String, item: DaemonQueueItem) async {
        acting = true
        defer { acting = false }
        do {
            try await api.queueDelete(threadKey, itemID: item.id)
            error = nil
        } catch { self.error = error.localizedDescription }
        if let d = drivenID { await loadDrivenQueue(d) } else if let sid = sessionID { await loadQueue(sid) }
    }

    private var contextPercent: Int? {
        guard let pct = capabilities?.context?.percent, pct > 0 else { return nil }
        return Int(pct.rounded())
    }

    private func contextBadgeView(_ pct: Int) -> some View {
        let tint: Color = pct >= 85 ? Tok.err : pct >= 70 ? Tok.need : Tok.fg2
        return HStack(spacing: 4) {
            Image(systemName: "gauge.with.needle").font(.caption2)
            Text("ctx \(pct)%").monospacedDigit()
        }
        .font(Typo.xs.weight(.medium))
        .foregroundStyle(tint)
        .padding(.horizontal, 8).padding(.vertical, 5)
        .background(pct >= 85 ? Tok.errSoft : pct >= 70 ? Tok.needSoft : Tok.panel2, in: Capsule())
        .overlay(Capsule().stroke(tint.opacity(0.28), lineWidth: 0.75))
    }

    private func loadCapabilities() async {
        guard let id = capabilityID, !id.isEmpty else { return }
        if let cap = try? await api.threadCapabilities(id), id == capabilityID, !Task.isCancelled {
            capabilities = cap
        }
    }

    private var drivenModelChoices: [ModelOption] {
        let key = agentKey(agent)
        var base: [ModelOption] = []
        if let capOpts = capabilities?.controls?.model?.options, !capOpts.isEmpty {
            base = capOpts.map { ModelOption(id: $0, label: $0) }
        } else if key == "claude", let login = store.claudeLogins.first(where: { (profile ?? "").isEmpty ? $0.isDefault : $0.name == profile }), !login.models.isEmpty {
            base = login.models
        } else if let info = store.orchAgents?.first(where: { $0.id == agent || agentKey($0.id) == key }), let rows = info.modelRows {
            base = rows
        }
        let cur = pickedModel ?? capabilities?.controls?.model?.current ?? model ?? ""
        if !cur.isEmpty && !base.contains(where: { $0.id == cur }) {
            base.insert(ModelOption(id: cur, label: cur), at: 0)
        }
        return base
    }

    private func modeDisplayLabel(_ id: String) -> String {
        switch id {
        case "read-only": return "Read only"
        case "workspace-write": return "Workspace write"
        case "danger-full-access": return "Full access"
        case "build": return "Build"
        case "agent": return "Agent"
        case "plan": return ["cursor", "opencode"].contains(agentKey(agent)) ? "Plan" : "Plan first"
        case "ask": return "Ask"
        case "manual": return "Ask each time"
        case "acceptEdits": return "Accept edits"
        case "auto": return "Auto"
        default: return id
        }
    }

    private var drivenModeChoices: [(id: String, label: String)] {
        if let cap = capabilities?.controls?.mode {
            if cap.supported == false { return [] }
            if !cap.options.isEmpty { return cap.options.map { ($0, modeDisplayLabel($0)) } }
        }
        let key = agentKey(agent)
        if key == "pi" { return [] }
        if key == "opencode" { return [("build", "Build"), ("plan", "Plan")] }
        if key == "codex" { return [("read-only", "Read only"), ("workspace-write", "Workspace write")] }
        if key == "cursor" { return [("agent", "Agent"), ("plan", "Plan"), ("ask", "Ask")] }
        return [("manual", "Ask each time"), ("acceptEdits", "Accept edits"), ("plan", "Plan first"), ("auto", "Auto")]
    }

    private var drivenEffortChoices: [String] {
        if let cap = capabilities?.controls?.effort {
            if cap.supported == false { return [] }
            if !cap.options.isEmpty { return cap.options }
        }
        let key = agentKey(agent)
        if key == "claude" { return ["off", "low", "medium", "high", "xhigh", "max"] }
        if key == "codex" { return ["none", "minimal", "low", "medium", "high", "xhigh", "max"] }
        if key == "opencode" { return ["low", "medium", "high", "max"] }
        if key == "pi" { return ["off", "minimal", "low", "medium", "high", "xhigh"] }
        return []
    }

    private func drivenPickerBar(_ d: String) -> some View {
        let modelSup = capabilities?.controls?.model?.supported != false
        let modeSup = capabilities?.controls?.mode?.supported != false
        let effortSup = capabilities?.controls?.effort?.supported != false
        let hasModel = modelSup && (!drivenModelChoices.isEmpty || !(pickedModel ?? capabilities?.controls?.model?.current ?? model ?? "").isEmpty)
        let hasMode = modeSup && (!drivenModeChoices.isEmpty || !(pickedMode ?? capabilities?.controls?.mode?.current ?? drivenMode ?? "").isEmpty)
        let hasEffort = effortSup && (!drivenEffortChoices.isEmpty || !(pickedEffort ?? capabilities?.controls?.effort?.current ?? drivenEffort ?? "").isEmpty)
        let extraConfigs = capabilities?.wave5?.extraModelConfig ?? []
        return ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 6) {
                if let tr = activeTransport { transportBadgeView(tr) }
                if hasModel { modelMenuChip(d) }
                if hasMode { modeMenuChip(d) }
                if hasEffort { effortMenuChip(d) }
                ForEach(extraConfigs) { opt in configMenuChip(d, opt: opt) }
                if let pct = contextPercent { contextBadgeView(pct) }
            }
            .padding(.horizontal, 6)
        }
    }

    private func transportBadgeView(_ tr: Wave5Transport) -> some View {
        HStack(spacing: 4) {
            Image(systemName: tr.icon).font(.caption2)
            Text(tr.label).lineLimit(1)
        }
        .font(Typo.xs.weight(.medium))
        .foregroundStyle(tr.native ? Tok.accent : Tok.muted)
        .padding(.horizontal, 8).padding(.vertical, 5)
        .background(tr.native ? Tok.accent.opacity(0.11) : Tok.panel2, in: Capsule())
        .overlay(Capsule().stroke(tr.native ? Tok.accent.opacity(0.28) : Tok.lineHair, lineWidth: 0.75))
    }

    @ViewBuilder
    private func configMenuChip(_ d: String, opt: AcpConfigOption) -> some View {
        let pending = pickedConfig[opt.id]
        let validPending = pending.flatMap { v in opt.choices.contains(where: { $0.value == v }) ? v : nil }
        let cur = validPending ?? opt.current
        let curLabel = opt.choices.first(where: { $0.value == cur })?.label ?? cur
        Menu {
            ForEach(opt.choices) { ch in
                Button {
                    Task { await setDrivenConfig(d, opt: opt, value: ch.value) }
                } label: {
                    if ch.value == cur { Label(ch.label, systemImage: "checkmark") } else { Text(ch.label) }
                }
            }
        } label: {
            pickerChipLabel("\(opt.displayName): \(curLabel)")
        }
        .disabled(acting)
    }

    private func setDrivenConfig(_ d: String, opt: AcpConfigOption, value: String) async {
        acting = true
        defer { acting = false }
        let prev = pickedConfig[opt.id]
        pickedConfig[opt.id] = value
        do {
            try await api.drivenConfig(d, configId: opt.id, value: value)
            error = nil
            status = "\(opt.displayName) set to \(value)."
            await loadCapabilities()
            pickedConfig.removeValue(forKey: opt.id)
        } catch {
            pickedConfig[opt.id] = prev
            self.error = error.localizedDescription
        }
    }

    private func pickerChipLabel(_ text: String, icon: String? = nil, editable: Bool = true) -> some View {
        HStack(spacing: 4) {
            if let icon { Image(systemName: icon).font(.caption2) }
            Text(text).lineLimit(1)
            if editable { Image(systemName: "chevron.down").font(.caption2) }
        }
        .font(Typo.xs.weight(.medium)).foregroundStyle(Tok.fg2)
        .padding(.horizontal, 9).padding(.vertical, 5)
        .background(Tok.panel2, in: Capsule())
        .overlay(Capsule().stroke(Tok.lineHair, lineWidth: 0.75))
    }

    @ViewBuilder
    private func modelMenuChip(_ d: String) -> some View {
        let curModel = pickedModel ?? capabilities?.controls?.model?.current ?? model ?? ""
        let modelLabel = drivenModelChoices.first(where: { $0.id == curModel })?.shown ?? (curModel.isEmpty ? "Default model" : curModel)
        let editable = capabilities?.controls?.model?.editable != false && !drivenModelChoices.isEmpty
        if editable {
            Menu {
                ForEach(drivenModelChoices, id: \.id) { m in
                    Button {
                        Task { await setDrivenModel(d, model: m.id) }
                    } label: {
                        if m.id == curModel { Label(m.shown, systemImage: "checkmark") } else { Text(m.shown) }
                    }
                }
            } label: {
                pickerChipLabel(modelLabel)
            }
            .disabled(acting)
        } else {
            pickerChipLabel(modelLabel, editable: false)
        }
    }

    @ViewBuilder
    private func modeMenuChip(_ d: String) -> some View {
        let key = agentKey(agent)
        let fallbackMode = key == "codex" ? "read-only" : key == "cursor" ? "agent" : key == "opencode" ? "build" : key == "pi" ? "" : "manual"
        let curMode = pickedMode ?? capabilities?.controls?.mode?.current ?? drivenMode ?? fallbackMode
        let modeLabel = drivenModeChoices.first(where: { $0.id == curMode })?.label ?? modeDisplayLabel(curMode)
        let editable = capabilities?.controls?.mode?.editable != false && !drivenModeChoices.isEmpty
        if editable {
            Menu {
                ForEach(drivenModeChoices, id: \.id) { m in
                    Button {
                        Task { await setDrivenMode(d, mode: m.id) }
                    } label: {
                        if m.id == curMode { Label(m.label, systemImage: "checkmark") } else { Text(m.label) }
                    }
                }
            } label: {
                pickerChipLabel(modeLabel)
            }
            .disabled(acting)
        } else if !modeLabel.isEmpty {
            pickerChipLabel(modeLabel, editable: false)
        }
    }

    @ViewBuilder
    private func effortMenuChip(_ d: String) -> some View {
        let curEffort = pickedEffort ?? capabilities?.controls?.effort?.current ?? drivenEffort ?? ""
        let label = curEffort.isEmpty ? "Effort" : curEffort.capitalized
        let editable = capabilities?.controls?.effort?.editable != false && !drivenEffortChoices.isEmpty
        if editable {
            Menu {
                ForEach(drivenEffortChoices, id: \.self) { level in
                    Button {
                        Task { await setDrivenEffort(d, effort: level) }
                    } label: {
                        if level == curEffort { Label(level.capitalized, systemImage: "checkmark") } else { Text(level.capitalized) }
                    }
                }
            } label: {
                pickerChipLabel(label, icon: "dial.medium")
            }
            .disabled(acting)
        } else if !curEffort.isEmpty {
            pickerChipLabel(label, icon: "dial.medium", editable: false)
        }
    }

    private func setDrivenModel(_ d: String, model m: String) async {
        acting = true
        defer { acting = false }
        let prev = pickedModel
        pickedModel = m
        do {
            try await api.drivenModel(d, model: m)
            error = nil
            status = "Model set to \(m)."
            await loadCapabilities()
        } catch {
            pickedModel = prev
            self.error = error.localizedDescription
        }
    }

    private func setDrivenMode(_ d: String, mode m: String) async {
        acting = true
        defer { acting = false }
        let prev = pickedMode
        pickedMode = m
        do {
            try await api.drivenMode(d, mode: m)
            error = nil
            status = "Mode set to \(drivenModeChoices.first(where: { $0.id == m })?.label ?? m)."
            await loadCapabilities()
        } catch {
            pickedMode = prev
            self.error = error.localizedDescription
        }
    }

    private func setDrivenEffort(_ d: String, effort level: String) async {
        acting = true
        defer { acting = false }
        let prev = pickedEffort
        pickedEffort = level
        do {
            try await api.drivenEffort(d, effort: level)
            error = nil
            status = "Effort set to \(level)."
            await loadCapabilities()
        } catch {
            pickedEffort = prev
            self.error = error.localizedDescription
        }
    }

    @ViewBuilder private func watchedControlBar(_ sid: String) -> some View {
        let mode = agentKey(agent) == "claude" ? (session?.mode ?? "") : ""
        let capModel = capabilities?.controls?.model?.supported == true ? (capabilities?.controls?.model?.current ?? "") : ""
        let capMode = mode.isEmpty && capabilities?.controls?.mode?.supported == true ? (capabilities?.controls?.mode?.current ?? "") : ""
        let capEffort = capabilities?.controls?.effort?.supported == true ? (capabilities?.controls?.effort?.current ?? "") : ""
        let tr = activeTransport
        if tr != nil || !mode.isEmpty || !capModel.isEmpty || !capMode.isEmpty || !capEffort.isEmpty || (busyCLI && pane?.sendable == true) || contextPercent != nil {
            ScrollView(.horizontal, showsIndicators: false) {
                HStack(spacing: 6) {
                    if let tr { transportBadgeView(tr) }
                    if !mode.isEmpty, pane?.sendable == true {
                        Button {
                            Task {
                                acting = true
                                defer { acting = false }
                                do {
                                    try await api.keys(sid, ["BTab"])
                                    error = nil
                                    status = "Sent Shift+Tab to cycle permission mode."
                                } catch { self.error = error.localizedDescription }
                            }
                        } label: {
                            HStack(spacing: 4) {
                                Image(systemName: "shield").font(.caption2)
                                Text(mode).lineLimit(1)
                            }
                            .font(Typo.xs.weight(.medium)).foregroundStyle(Tok.fg2)
                            .padding(.horizontal, 9).padding(.vertical, 5)
                            .background(Tok.panel2, in: Capsule())
                            .overlay(Capsule().stroke(Tok.lineHair, lineWidth: 0.75))
                        }
                        .buttonStyle(.plain).disabled(acting)
                        .accessibilityLabel("Cycle Claude permission mode")
                    }
                    if !capModel.isEmpty { pickerChipLabel(capModel, editable: false) }
                    if !capMode.isEmpty { pickerChipLabel(modeDisplayLabel(capMode), editable: false) }
                    if !capEffort.isEmpty { pickerChipLabel(capEffort.capitalized, icon: "dial.medium", editable: false) }
                    if let pct = contextPercent { contextBadgeView(pct) }
                    if busyCLI, pane?.sendable == true {
                        Button("Ctrl+C") {
                            Task {
                                acting = true
                                defer { acting = false }
                                do {
                                    try await api.cancel(sid, signal: "sigint")
                                    error = nil
                                    status = "Ctrl+C sent."
                                } catch { self.error = error.localizedDescription }
                            }
                        }
                        .buttonStyle(.am(.ghost)).disabled(acting)
                        if agentKey(agent) == "claude" {
                            Button("Ctrl+B") {
                                Task {
                                    acting = true
                                    defer { acting = false }
                                    do {
                                        try await api.keys(sid, ["C-b"])
                                        error = nil
                                        status = "Sent Ctrl+B to background the running task."
                                    } catch { self.error = error.localizedDescription }
                                }
                            }
                            .buttonStyle(.am(.ghost)).disabled(acting)
                        }
                    }
                }
                .padding(.horizontal, 6)
            }
        }
    }

    private func cursorRow(_ label: String, _ button: String, _ call: @escaping (String) async throws -> Void) -> some View {
        HStack(spacing: 8) {
            Text(label).font(.caption).foregroundStyle(Tok.fg2).lineLimit(1)
            Spacer()
            Button(button) {
                guard let sid = sessionID else { return }
                Task {
                    acting = true
                    defer { acting = false }
                    do { try await call(sid); error = nil } catch { self.error = error.localizedDescription }
                    await loadCursor(sid)
                }
            }
            .buttonStyle(.am(.ghost)).disabled(acting)
        }
    }

    private func continueInBackground() async {
        guard let sid = sessionID else { return }
        let body = text.trimmingCharacters(in: .whitespacesAndNewlines)
        acting = true
        defer { acting = false }
        do {
            let tid = try await api.cursorContinueACP(sid, text: body)
            if text.trimmingCharacters(in: .whitespacesAndNewlines) == body {
                text = ""
                DraftStore.shared.clear(draftKey)
            }
            error = nil
            store.openThread(tid)
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func openInCursor() async {
        guard let sid = sessionID else { return }
        let body = text.trimmingCharacters(in: .whitespacesAndNewlines)
        acting = true
        defer { acting = false }
        do {
            let plain = try await api.cursorOpen(sid, text: body)
            error = nil
            status = !body.isEmpty && !plain
                ? "Opened in Cursor on the Mac. Your text is on the Mac clipboard."
                : "Opened in Cursor on the Mac."
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func openInClaudeDesktop() async {
        guard let sid = sessionID else { return }
        let body = text.trimmingCharacters(in: .whitespacesAndNewlines)
        acting = true
        defer { acting = false }
        do {
            try await api.claudeDeskOpen(sid, text: body)
            error = nil
            status = "Opened in Claude Desktop on the Mac."
        } catch {
            self.error = error.localizedDescription
        }
    }

    /// This session's ! commands newest first, then other sessions' recent ones; kept 20 s.
    private func loadHistory() async {
        guard let sid = sessionID, Date().timeIntervalSince(histAt) > 20 else { return }
        async let mine = try? api.sessionCommands(sid)
        async let all = try? api.recentCommands()
        let byNew = { (x: [CmdItem]) in x.sorted { $0.at > $1.at }.map(\.cmd) }
        var seen = Set<String>()
        hist = (byNew(await mine ?? []) + byNew(await all ?? [])).filter { !$0.isEmpty && seen.insert($0).inserted }
        histAt = Date()
    }

    /// The list Up and Down walk: ! commands in bash mode, else earlier prompts.
    private var histList: [String] { (histIdx >= 0 ? histBash : bashMode) ? hist.map { "!" + $0 } : promptHist }

    private func loadPrompts() async {
        guard Date().timeIntervalSince(promptAt) > 20 else { return }
        async let mine = try? api.prompts(session: sessionID, limit: 100)
        async let all = try? api.prompts(limit: 300)
        var seen = Set<String>()
        let mineList = sessionID == nil ? [] : (await mine ?? [])
        promptHist = (mineList + (await all ?? [])).map(\.text).filter { seen.insert($0).inserted }
        promptAt = Date()
    }

    private func walkHistory(_ step: Int) {
        if histIdx == -1 { histBash = bashMode }
        let list = histList
        let next = histIdx + step
        guard next >= -1, next < list.count else { return }
        if histIdx == -1 { histTyped = text }
        histIdx = next
        text = next == -1 ? histTyped : list[next]
    }

    private func restoreDraft() {
        let key = draftKey
        guard restoredKey != key else { return }
        if let d = DraftStore.shared.get(key) {
            text = d.text
            tray.clear()
            tray.restore(d.attachments)
        } else {
            text = ""
            tray.clear()
        }
        restoredKey = key
    }

    private func saveDraft() {
        guard restoredKey == draftKey else { return }
        DraftStore.shared.set(draftKey, text: text, attachments: tray.uploadedList)
    }

    private var placeholder: String {
        if !reachable { return closed ? "Thread closed" : "Type in the terminal on the Mac" }
        if isCursorDesktopSession && cursorChat == nil { return "Checking Cursor chat…" }
        if isClaudeDesktopSession && claudeDesk == nil { return "Checking Claude Desktop…" }
        if claudeDesktop { return claudeDeskActive ? "Queue a message for Claude Desktop" : "Message Claude Desktop" }
        if showOpenParentPrimary { return "Subagents do not accept direct messages" }
        if showContinuePrimary { return "Optional message to continue in background" }
        if showOpenPrimary { return "Optional text to open in Cursor" }
        if cursorDesktop {
            return (cursorActive && !(cursorChat?.listening ?? false) && !cursorDirectReady)
                ? "Queue a message for Cursor"
                : "Message the Cursor chat"
        }
        if bashCapable && busyCLI == false { return "Message \(agentName(agent)), or ! for bash" }
        if drivenID != nil {
            if capabilities?.canSend == false { return "Cannot send right now" }
            if busyCLI && capabilities?.canQueue == false && capabilities?.canSteer == true { return "Steer \(agentName(agent))" }
            return busyCLI && capabilities?.canQueue != false ? "Queue a message for \(agentName(agent))" : "Message \(agentName(agent))"
        }
        return busyCLI ? "Queue a message" : "Message \(agentName(agent))"
    }

    // Queued messages and running ! commands above the composer, oldest first.
    private func queueTitle(_ qi: [CLIQueueItem]) -> String {
        qi.allSatisfy { $0.kind == "bash" } ? "Terminal · \(qi.count)" : "\(cliName) queue · \(qi.count)"
    }

    private func queueLabel(_ it: CLIQueueItem, _ i: Int) -> some View {
        let bash = it.kind == "bash"
        let state = bash ? (it.status == "waiting" ? "WAITING" : "RUNNING") : "QUEUED"
        return HStack(spacing: 6) {
            Text(state).font(Typo.ui(11, .semibold)).tracking(0.5)
            if !bash { Text(i == 0 ? "next" : "#\(i + 1)").font(Typo.mono(11)) }
            Text(bash ? "in the terminal" : "in \(cliName)")
        }
        .font(Typo.xs)
        .foregroundStyle(Tok.muted)
    }

    /// One compact line per queued item, so the chat keeps its room; at most three show.
    private func queueBox(_ q: CLIQueueView, _ qi: [CLIQueueItem]) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack {
                Eyebrow(text: queueTitle(qi))
                Spacer()
                if q.supported && qi.contains(where: { $0.kind != "bash" }) {
                    Button("Send now") { Task { await act("send-now", nil) } }
                        .buttonStyle(.am(.ghost))
                        .disabled(acting || !q.reachable)
                }
            }
            let shown = queueExpanded ? qi : Array(qi.prefix(3))
            ForEach(Array(shown.enumerated()), id: \.element.id) { i, it in
              VStack(alignment: .leading, spacing: 4) {
                HStack(spacing: 8) {
                    queueLabel(it, shown[..<i].filter { $0.kind != "bash" }.count)
                        .fixedSize()
                    Text(it.text.isEmpty ? "(no text, for example an image)" : it.text)
                        .font(Typo.mono(13))
                        .foregroundStyle(Tok.fg)
                        .lineLimit(queueExpanded ? 4 : 1).truncationMode(.tail)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    if it.kind != "bash" && q.canRemove {
                        Button { Task { await act("edit", it.id) } } label: {
                            Image(systemName: "pencil").font(.caption2.weight(.semibold)).foregroundStyle(Tok.fg2)
                                .frame(width: 36, height: 36).contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .disabled(acting)
                        .accessibilityLabel("Edit queued message")
                    }
                    if it.kind == "bash" || q.canRemove {
                        // A sent ! command is only forgotten here; a queued message is removed from the CLI queue.
                        Button { Task { await act(it.kind == "bash" ? "forget" : "remove", it.id) } } label: {
                            Image(systemName: "xmark").font(.caption2.weight(.semibold)).foregroundStyle(Tok.muted)
                                .frame(width: 36, height: 36).contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .disabled(acting)
                        .accessibilityLabel("Remove")
                    }
                }
                if let live = it.live, !live.isEmpty {
                    Text(live).font(Typo.mono(11.5)).foregroundStyle(Tok.fg2)
                        .lineLimit(4).frame(maxWidth: .infinity, alignment: .leading)
                        .textSelection(.enabled)
                }
              }
                .padding(.horizontal, 10).padding(.vertical, 6)
                .background(Tok.panel3, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke(Tok.run.opacity(0.35), lineWidth: 1))
                .contextMenu {
                    Text(it.text)
                    if it.kind != "bash" {
                        if q.canRemove {
                            Button("Edit") { Task { await act("edit", it.id) } }.disabled(acting)
                            Button("Remove", role: .destructive) { Task { await act("remove", it.id) } }.disabled(acting)
                        } else {
                            Text(removeWhy(q, count: qi.count))
                        }
                    }
                }
            }
            if qi.count > 3 {
                Button(queueExpanded ? "Show fewer" : "Show all \(qi.count) queued") {
                    withAnimation(.snappy) { queueExpanded.toggle() }
                }
                .buttonStyle(.plain)
                .font(Typo.xs.weight(.medium))
                .foregroundStyle(Tok.accent)
            }
            if (q.hidden ?? 0) > 0 || cliAll {
                Button(cliAll ? "Hide system notices" : "Show \(q.hidden ?? 0) hidden") {
                    cliAll.toggle()
                    if let sid = sessionID { Task { await loadQueue(sid) } }
                }
                .buttonStyle(.plain)
                .font(Typo.xs.weight(.medium))
                .foregroundStyle(Tok.muted)
            }
            if let note = q.note, !note.isEmpty {
                Text(note).font(Typo.ui(12.5)).foregroundStyle(Tok.fg2)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.horizontal, 10).padding(.vertical, 7)
                    .overlay(RoundedRectangle(cornerRadius: 8).stroke(Tok.line2, style: StrokeStyle(lineWidth: 1, dash: [3, 3])))
            }
        }
        .padding(.horizontal, 4)
    }

    private func removeWhy(_ q: CLIQueueView, count: Int) -> String {
        if !q.reachable { return q.removeWhy ?? "agent-monitor cannot reach this terminal." }
        if count > 1 {
            return "Remove works only when exactly one message is queued: \(cliName) gives queued messages back only all at once."
        }
        return q.removeWhy ?? "Remove is not available now."
    }

    // MARK: actions

    private func stopDriven(_ id: String) async {
        acting = true
        defer { acting = false }
        let cascade = drivenStatus == "waiting" || hasRunningSubagents
        do {
            try await api.drivenInterrupt(id, cascade: cascade)
            ToastCenter.shared.show(cascade ? "Stopped thread and subagents" : "Stopped", icon: "stop.circle")
        } catch {
            self.error = "Could not stop: \(error.localizedDescription)"
        }
    }

    private func stopCursor(_ sid: String) async {
        acting = true
        defer { acting = false }
        do {
            try await api.cursorStop(sid)
            error = nil
            status = "Stop sent to Cursor."
        } catch {
            self.error = "Could not stop Cursor: \(error.localizedDescription)"
        }
        await loadCursor(sid)
    }

    private func stopClaudeDesk(_ sid: String) async {
        acting = true
        defer { acting = false }
        do {
            try await api.claudeDeskStop(sid)
            error = nil
            status = "Stop sent to Claude Desktop."
        } catch {
            self.error = "Could not stop Claude Desktop: \(error.localizedDescription)"
        }
        await loadClaudeDesk(sid)
    }

    private func send() async {
        var refreshSid: String?
        guard !sending else { return }
        let originalKey = draftKey
        sending = true
        await dictation.settle(into: $text)
        sending = false
        guard restoredKey == originalKey, canSend else { return }
        let body = text.trimmingCharacters(in: .whitespacesAndNewlines)
        let ids = tray.ids
        let key = draftKey
        guard !body.isEmpty || !ids.isEmpty, !sending else { return }
        sending = true
        defer { sending = false }
        let position = sendPosition()
        if capabilities?.generation == nil { await loadCapabilities() }
        guard restoredKey == key, text.trimmingCharacters(in: .whitespacesAndNewlines) == body, ids == tray.ids else { return }
        guard let generation = capabilities?.generation, !generation.isEmpty else {
            error = "Cannot verify the controller. Check the connection and daemon version before sending."
            return
        }
        do {
            // A side question, /model hook, and ! command never wait: none starts a turn in this thread.
            let lowerBody = body.lowercased()
            let isModelSlash = ids.isEmpty && (lowerBody == "/model" || lowerBody.hasPrefix("/model ") || lowerBody.hasPrefix("/model\t"))
            let now = ids.isEmpty && (body.hasPrefix("!") || (body.hasPrefix("/side ") && body.count > 6))
            let allowQueue = capabilities?.canQueue ?? true
            let allowSteer = capabilities?.canSteer ?? false
            let useQueue = drivenID != nil && !now && (busyCLI || drivenStatus == "waiting" || !daemonQueue.isEmpty)
                && (allowQueue || !daemonQueue.isEmpty || !allowSteer)
            let command = DraftStore.shared.prepareSend(key, text: text, attachments: tray.uploadedList, useQueue: useQueue)
            let commandId = command.id
            if let d = drivenID, isModelSlash {
                let arg = String(body.dropFirst(6)).trimmingCharacters(in: .whitespacesAndNewlines)
                if arg.isEmpty {
                    status = "Use /model <name> or tap the model pill to switch models."
                } else {
                    try await api.drivenModel(d, model: arg)
                    status = "Model switched to \(arg)."
                }
            } else if let d = drivenID, now {
                try await api.drivenSend(d, text: body, attachments: [], commandId: commandId, generation: generation)
                status = body.hasPrefix("/side ") ? "Side question sent: a read-only agent answers it." : nil
            } else if let d = drivenID, command.useQueue {
                // Queue while working when supported; direct steer runs below when canQueue is false.
                try await api.drivenQueue(d, text: body, attachments: ids, commandId: commandId, generation: generation)
                status = "Queued: it goes when the turn ends."
            } else if let d = drivenID {
                try await api.drivenSend(d, text: body, attachments: ids, commandId: commandId, generation: generation)
                status = (busyCLI && allowSteer) ? "Steered into the running turn." : nil
            } else if let sid = sessionID, claudeDesktop {
                if isModelSlash {
                    error = "Claude Desktop bridge sessions cannot switch models via /model. Switch the model in Claude Desktop."
                    return
                }
                guard ids.isEmpty else {
                    error = "Claude Desktop takes text only from the phone. Remove the files and send again."
                    return
                }
                let queued = try await api.claudeDeskSend(sid, text: body, commandId: commandId, generation: generation)
                status = queued && claudeDesk?.deliveryMode == "queue-until-unlock"
                    ? "Queued until you unlock the Mac."
                    : (queued ? "Queued in Claude Desktop." : "Sent to Claude Desktop.")
                NotificationCenter.default.post(name: .chatSent, object: nil,
                                                userInfo: ["sid": sid, "text": body, "position": position, "queued": queued, "destination": "Claude Desktop"])
                refreshSid = sid
                await loadClaudeDesk(sid)
            } else if isClaudeDesktopSession {
                return
            } else if let sid = sessionID, cursorDesktop {
                if isModelSlash {
                    error = "Cursor Desktop bridge sessions cannot switch models via /model. Switch the model in Cursor."
                    return
                }
                guard ids.isEmpty else {
                    error = "Cursor takes text only from the phone. Remove the files and send again."
                    return
                }
                let queued = try await api.cursorSend(sid, text: body, commandId: commandId, generation: generation)
                status = queued ? "Queued. Cursor gets it when this turn ends." : "Sent to Cursor."
                NotificationCenter.default.post(name: .chatSent, object: nil,
                                                userInfo: ["sid": sid, "text": body, "position": position, "queued": queued, "destination": "Cursor"])
                cursorIdle = false
                refreshSid = sid
                await loadCursor(sid)
            } else if isCursorDesktopSession {
                // Initial cursorChat state is still loading; never fall back to tmux cliSendFull.
                return
            } else if let sid = sessionID {
                let sent = try await api.cliSendFull(sid, text: body, attachments: ids, commandId: commandId, generation: generation)
                let viaLabel = Wave5Transport.info(for: sent.transport)?.label
                if sent.transport == "codex-wake-pending" {
                    status = "Codex queued the message. Open the thread on your Mac. Do not resend."
                } else if sent.queued {
                    status = viaLabel.map { "\(cliName) queued the message via \($0)." } ?? "\(cliName) is busy and queued the message."
                } else if let viaLabel, Wave5Transport.info(for: sent.transport)?.native == true {
                    status = "Sent via \(viaLabel)."
                } else {
                    status = nil
                }
                if !body.isEmpty, !body.hasPrefix("/"), !body.hasPrefix("!") {
                    NotificationCenter.default.post(name: .chatSent, object: nil,
                                                    userInfo: ["sid": sid, "text": body, "position": position, "queued": sent.queued || busyCLI])
                }
                if !sent.panel.isEmpty {
                    slashPanel = SlashPanel(command: String(body.split(separator: " ").first ?? ""), text: sent.panel, menu: sent.menu)
                }
                refreshSid = sid
            }
            guard restoredKey == key else { return }
            // Keep text typed while the send was in flight.
            histIdx = -1
            histAt = .distantPast
            if text.trimmingCharacters(in: .whitespacesAndNewlines) == body {
                text = ""
                tray.clear()
                DraftStore.shared.clear(key)
            } else if restoredKey == key {
                tray.clear()
                saveDraft()
            }
            sentCount += 1
            error = nil
            // The box clears first; the queue refresh must not hold the sent text on screen.
            if let refreshSid { await loadQueue(refreshSid) }
            if let d = drivenID {
                await loadCapabilities()
                await loadDrivenQueue(d)
            }
        } catch {
            guard restoredKey == key else { return }
            status = nil
            self.error = error.localizedDescription
            if let e = error as? APIError {
                if e.status == 409 && e.message.contains("Control changed") {
                    await loadCapabilities()
                } else if e.status == 402, let block = e.spendBlock {
                    onSpendBlock?(block)
                } else if !ids.isEmpty && (e.status == 400 || e.status == 415) {
                    self.error = "This daemon did not take the attachments (\(e.message)). Update agent-monitor on the Mac, or send text only."
                } else if e.status == 409 && cursorDesktop {
                    cursorIdle = true
                    if let sid = sessionID { await loadCursor(sid) }
                }
            }
            // Only an explicit failure or cancellation receipt releases the draft for another attempt.
            if let d = drivenID { await loadDrivenQueue(d) } else if let sid = sessionID { await loadQueue(sid) }
        }
    }

    private func wakeCodexDesktop() async {
        let key = draftKey
        guard !acting, !sending, restoredKey == key else { return }
        guard tray.isEmpty else {
            error = "Use Send for attachments."
            return
        }
        let raw = nativeID.isEmpty ? ((sessionID ?? "").split(separator: ":", maxSplits: 1).last.map(String.init) ?? "") : nativeID
        guard !raw.isEmpty else {
            status = "Open this thread in Codex Desktop on your Mac."
            ToastCenter.shared.show("Open in Codex Desktop on your Mac", icon: "macwindow")
            return
        }
        let body = text.trimmingCharacters(in: .whitespacesAndNewlines)
        acting = true
        defer { acting = false }
        do {
            if capabilities?.generation == nil { await loadCapabilities() }
            guard restoredKey == key, tray.isEmpty, text.trimmingCharacters(in: .whitespacesAndNewlines) == body else { return }
            guard let generation = capabilities?.generation, !generation.isEmpty else {
                error = "Refresh the thread to verify the controller."
                return
            }
            let command = DraftStore.shared.prepareSend(key, text: text, attachments: [], useQueue: false)
            let res = try await api.codexDesktopWake(threadId: raw, message: body.isEmpty ? "Continue." : body,
                                                     commandId: command.id, generation: generation)
            guard restoredKey == key else { return }
            guard res.ok == true else {
                let msg = res.error?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
                error = msg.isEmpty ? "Codex Desktop did not confirm wake. Your text stays in the box." : msg
                status = nil
                return
            }
            if !body.isEmpty && text.trimmingCharacters(in: .whitespacesAndNewlines) == body {
                text = ""
                DraftStore.shared.clear(draftKey)
            }
            if res.transport == "codex-wake-pending" {
                error = nil
                status = "Codex queued the message. Open the thread on your Mac. Do not resend."
                return
            }
            let via = Wave5Transport.info(for: res.transport)?.label ?? "Codex Wake"
            error = nil
            status = "Woke Codex Desktop via \(via)."
            ToastCenter.shared.show("Woke Codex Desktop", icon: "bell.badge.fill")
            await loadCapabilities()
        } catch {
            self.error = error.localizedDescription
            status = nil
        }
    }

    private func pressStopKey() async {
        guard let sessionID else { return }
        acting = true
        defer { acting = false }
        do {
            if cursorCliChat || agentKey(agent) == "cursor" {
                try await api.cancel(sessionID)
                status = "Ctrl+C sent. Cursor stops its turn."
            } else {
                try await api.keys(sessionID, ["Escape"])
                status = "Esc sent. \(cliName) stops its turn."
            }
            error = nil
        } catch {
            self.error = error.localizedDescription
        }
    }

    @discardableResult
    private func act(_ action: String, _ id: String?) async -> Bool {
        guard let sessionID else { return false }
        acting = true
        defer { acting = false }
        var ok = false
        do {
            let edited = try await api.cliQueueAction(sessionID, action: action, itemID: id)
            error = nil
            ok = true
            switch action {
            case "send-now": status = "\(cliName) stops the turn and sends the queue."
            case "edit":
                if let edited, !edited.isEmpty {
                    text = text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? edited : "\(text)\n\(edited)"
                    focused = true
                }
                status = "Moved back to the input box."
            case "forget", "clear-draft": status = "Cleared."
            default: status = "Removed from the queue."
            }
        } catch {
            self.error = error.localizedDescription
        }
        await loadQueue(sessionID)
        return ok
    }

    /// A failed poll keeps the last queue; an older reply never overwrites a newer one.
    private func loadQueue(_ sid: String) async {
        guard sid == sessionID else { return }
        queueSeq += 1
        let seq = queueSeq
        let tid = draftID ?? sid
        if isCursorDesktopSession || isClaudeDesktopSession {
            if let r = try? await api.threadQueue(tid, session: sid),
               seq == queueSeq, !Task.isCancelled { updateReceipts(r) }
            return
        }
        if let r = try? await api.threadQueue(tid, session: sid, cliAll: cliAll), seq == queueSeq, !Task.isCancelled {
            updateReceipts(r)
            if var c = r.cli {
                if c.statusLine == nil { c.statusLine = r.statusLine }
                if c.activity == nil { c.activity = r.activity }
                if c.activityDetail == nil { c.activityDetail = r.activityDetail }
                queue = c
            } else if let q = try? await api.cliQueue(sid, cliAll: cliAll), seq == queueSeq {
                queue = q
            }
            daemonQueue = (r.items ?? []).filter { $0.state != "sent" }
            queuePaused = (r.paused?.isEmpty == false) ? r.paused : nil
            return
        }
        guard let q = try? await api.cliQueue(sid, cliAll: cliAll), seq == queueSeq else { return }
        queue = q
    }

    /// Queue every 5 s, pane reachability every 15 s, while the chat is visible.
    private func refreshLoop(_ sid: String) async {
        var n = 0
        var paneAt = Date.distantPast
        while !Task.isCancelled {
            if store.threadPush && api.pushes ? paneAt.timeIntervalSinceNow < -60 : n % 3 == 0 {
                paneAt = Date()
                pane = try? await api.watchedPane(sid)
            }
            if n % 12 == 0, let u = try? await api.usageLimits() {
                credits = u.agents?.first { $0.agent == agentKey(agent) && ($0.profile ?? "") == (profile ?? "") }?.creditsLine
            }
            let mark = store.threadWake.mark()
            await loadQueue(sid)
            n += 1
            // A running turn or ! command refreshes faster.
            let live = queue?.activity?.isEmpty == false || queue?.activityDetail?.isEmpty == false || (queue?.items?.contains { $0.kind == "bash" && $0.status == "running" } ?? false)
            if store.threadPush && api.pushes {
                await store.threadWake.wait([api.pushKey(sid)], ["queue"], seconds: 15, since: mark)
                try? await Task.sleep(nanoseconds: 1_000_000_000)
            } else {
                try? await Task.sleep(nanoseconds: live ? 1_500_000_000 : 5_000_000_000)
            }
        }
    }
}

// MARK: - Terminal question

// A question or plan that Claude Code shows in its pane with no held approval;
// answered by keys the daemon sends to the pane (POST /api/session/{id}/answer).
struct TermQuestionCard: View {
    var api: APIClient = .shared
    @Environment(AppStore.self) private var store
    let sessionID: String
    /// From the needs-you list: the card then shows that question and does not poll.
    var item: NeedsYouItem? = nil
    var agent: String = "claude"

    private var who: String { agentName(item?.agent ?? agent) }

    @State private var polled: TermQuestion?
    private var q: TermQuestion? { item?.question ?? polled }
    @State private var picked: [Int: [Int]] = [:]
    @State private var other: [Int: String] = [:]
    @State private var feedback = ""
    @State private var busy = false
    @State private var sentFor: String?
    @State private var error: String?
    @State private var sentAtLocal: Int64 = 0
    @State private var showScreen = false
    @State private var answered = 0
    /// The question the user chose to answer again after it was not taken.
    @State private var reopened: String?

    var body: some View {
        Group {
            // A held approval for this session already shows its own card.
            if let q, q.shown, item != nil || store.approvals(forSession: sessionID).isEmpty {
                card(q)
            }
        }
        .sheet(isPresented: $showScreen) { TerminalScreen(sessionID: sessionID) }
        .sensoryFeedback(.success, trigger: answered)
        // A new question must not inherit the choices, text or error of the one before it.
        .onChange(of: q?.toolUseId) { _, _ in
            picked = [:]; other = [:]; feedback = ""; error = nil; sentFor = nil; reopened = nil
        }
        .task(id: sessionID) {
            guard item == nil else { return }
            while !Task.isCancelled {
                if let q = try? await api.termQuestion(sessionID) { polled = q }
                if store.threadPush && api.pushes {
                    await store.threadWake.wait([api.pushKey(sessionID)], ["question"], seconds: 20)
                } else {
                    try? await Task.sleep(nanoseconds: 3_000_000_000)
                }
            }
        }
    }

    private func card(_ q: TermQuestion) -> some View {
        let sent = reopened != (q.toolUseId ?? "?") && ((q.sentAt ?? 0) > 0 || (sentFor != nil && sentFor == q.toolUseId))
        let canSend = item?.answerable ?? (q.sendable && q.onScreen)
        let why = item?.why ?? q.why
        let off = busy || sent || !canSend
        return VStack(alignment: .leading, spacing: 10) {
            if let item {
                HStack(spacing: 6) {
                    AgentGlyph(agent: item.agent ?? "claude", size: 14)
                    Text(item.project).font(Typo.ui(14, .semibold)).foregroundStyle(Tok.fg).lineLimit(1)
                    Spacer()
                    Text(relativeTime(item.at)).font(Typo.xs).foregroundStyle(Tok.muted)
                }
            }
            HStack(spacing: 8) {
                Pill(text: "Needs you", tone: .need)
                Text(q.isPlan ? "Plan ready in the terminal" : q.reviewTab == true ? "Review answers in the terminal" : "\(who) asks in the terminal")
                    .font(Typo.ui(13, .medium)).foregroundStyle(Tok.fg)
            }
            if q.isPlan {
                planBody(q, off: off)
            } else if q.reviewTab == true {
                reviewBody(q, off: off)
            } else {
                questionsBody(q, off: off)
            }
            if sent {
                Text("Sent to the terminal. This card closes when \(who) takes the answer.")
                    .font(Typo.ui(12.5)).foregroundStyle(Tok.ok)
                SentLate(sentAt: q.sentAt ?? sentAtLocal, retry: { reopened = q.toolUseId ?? "?"; sentFor = nil }, look: { showScreen = true })
            } else if !canSend {
                Text(whyText(why))
                    .font(Typo.ui(12.5)).foregroundStyle(Tok.fg2)
            }
            if let error { Text(error).font(Typo.ui(12.5)).foregroundStyle(Tok.err) }
        }
        .askCard()
    }

    private func reviewBody(_ q: TermQuestion, off: Bool) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("The terminal is on the final review step. Submit or cancel your answers.")
                .font(.subheadline).foregroundStyle(Tok.fg2)
            ActionRow {
                Button("Submit answers") {
                    send(q, TermAnswerBody(action: "submit", submit: true))
                }
                .buttonStyle(.am(.allow, big: true, full: true))
                Button("Cancel") {
                    send(q, TermAnswerBody(action: "cancel", cancel: true))
                }
                .buttonStyle(.am(.normal, big: true, full: true))
            }
            .disabled(off)
            if q.chatOption == true {
                Button("Chat about this") {
                    send(q, TermAnswerBody(action: "chat", chat: true))
                }
                .buttonStyle(.am(.ghost, big: true, full: true))
                .disabled(off)
            }
        }
    }

    private func questionsBody(_ q: TermQuestion, off: Bool) -> some View {
        let qs = q.questions ?? []
        let step = min(q.step ?? 0, max(qs.count - 1, 0))
        let rest = qs.count - step
        let single = rest == 1 && !(qs.last?.multiSelect ?? false) && !(qs.last?.options.isEmpty ?? true)
        return VStack(alignment: .leading, spacing: 12) {
            ForEach(Array(qs.enumerated()), id: \.offset) { i, x in
                let multi = x.multiSelect ?? false
                let done = i < step
                VStack(alignment: .leading, spacing: 6) {
                    HStack(alignment: .firstTextBaseline, spacing: 8) {
                        if let h = x.header, !h.isEmpty { Pill(text: h) }
                        Text(x.question).font(.body.weight(.semibold)).foregroundStyle(done ? Tok.muted : Tok.fg)
                    }
                    if done {
                        Label("Answered in the terminal", systemImage: "checkmark.circle")
                            .font(Typo.sm).foregroundStyle(Tok.muted)
                    } else {
                    ForEach(Array(x.options.enumerated()), id: \.offset) { j, o in
                        let on = (picked[i] ?? []).contains(j)
                        Button {
                            var cur = picked[i] ?? []
                            if multi {
                                if on { cur.removeAll { $0 == j } } else { cur.append(j); cur.sort() }
                            } else {
                                cur = [j]
                                other[i] = ""
                                DraftStore.shared.clear(termKey(q, i))
                            }
                            picked[i] = cur
                            if single { submit(q) }
                        } label: {
                            AskOption(label: o.label, detail: o.description, preview: o.preview, on: on, multi: multi)
                        }
                        .buttonStyle(.plain)
                        .disabled(off)
                    }
                    if x.allowOther || x.options.isEmpty {
                        let binding = Binding(
                            get: { other[i] ?? (x.isSecret == true ? "" : DraftStore.shared.text(termKey(q, i))) },
                            set: { v in
                                other[i] = v
                                if x.isSecret != true { DraftStore.shared.set(termKey(q, i), text: v) }
                                if !multi && !v.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { picked[i] = [] }
                            })
                        if x.isSecret == true {
                            SecureField("Other: enter secret", text: binding)
                                .textInputAutocapitalization(.never)
                                .autocorrectionDisabled()
                                .amField()
                                .disabled(off)
                                .onSubmit { submit(q) }
                        } else {
                            VoiceField(placeholder: multi ? "Other: add your own answer" : "Other: type or say an answer",
                                       text: binding, disabled: off) { submit(q) }
                        }
                    }
                    }
                }
            }
            let typed = other.values.contains { !$0.trimmingCharacters(in: .whitespaces).isEmpty }
            if !single || typed {
                let done = answers(q).compactMap { $0 }.count
                Button { submit(q) } label: {
                    Text(rest > 1 ? "Send (\(done)/\(rest))" : "Send")
                }
                .buttonStyle(.am(.pri, big: true, full: true))
                .disabled(off || done < rest)
            }
            if q.chatOption == true {
                Button("Chat about this") {
                    send(q, TermAnswerBody(action: "chat", chat: true))
                }
                .buttonStyle(.am(.ghost, big: true, full: true))
                .disabled(off)
            }
        }
    }

    private func termKey(_ q: TermQuestion, _ i: Int) -> String { "term:\(sessionID):\(q.toolUseId ?? ""):\(i)" }

    /// Answers for the questions from the terminal's current step on; earlier ones were answered there.
    private func answers(_ q: TermQuestion) -> [TermAnswer?] {
        (q.questions ?? []).enumerated().dropFirst(q.step ?? 0).map { i, x in
            let saved = x.isSecret == true ? "" : DraftStore.shared.text(termKey(q, i))
            let t = (other[i] ?? saved).trimmingCharacters(in: .whitespacesAndNewlines)
            let p = picked[i] ?? []
            if x.multiSelect ?? false {
                guard !p.isEmpty || !t.isEmpty else { return nil }
                return TermAnswer(options: p.isEmpty ? nil : p, text: t.isEmpty ? nil : t)
            }
            if !t.isEmpty { return TermAnswer(text: t) }
            return p.first.map { TermAnswer(option: $0) }
        }
    }

    private func submit(_ q: TermQuestion) {
        let a = answers(q)
        guard !a.isEmpty, a.allSatisfy({ $0 != nil }) else { return }
        send(q, TermAnswerBody(answers: a.compactMap { $0 }))
    }

    private func planBody(_ q: TermQuestion, off: Bool) -> some View {
        let opts = q.planOptions ?? []
        let fb = opts.first { $0.feedback ?? false }
        return VStack(alignment: .leading, spacing: 8) {
            PlanBox(text: q.plan ?? "(empty plan)")
            if fb != nil {
                TextField("What should change in the plan?", text: $feedback, axis: .vertical)
                    .lineLimit(1...4)
                    .amField()
                    .disabled(off)
            }
            ForEach(opts, id: \.n) { o in
                let isFb = o.feedback ?? false
                Button {
                    send(q, TermAnswerBody(text: isFb ? feedback : nil, planOption: o.n))
                } label: { Text(o.label) }
                .buttonStyle(.am(o.n == 1 ? .allow : .normal, big: true, full: true))
                .disabled(off || (isFb && feedback.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty))
            }
        }
    }

    private func send(_ q: TermQuestion, _ body: TermAnswerBody) {
        guard !busy else { return }
        var b = body
        b.toolUseId = q.toolUseId
        busy = true
        Task {
            defer { busy = false }
            do {
                try await api.answerTerm(sessionID, b)
                DraftStore.shared.clear(prefix: "term:\(sessionID):\(q.toolUseId ?? ""):")
                sentFor = q.toolUseId
                sentAtLocal = Int64(Date().timeIntervalSince1970 * 1000)
                answered += 1
                reopened = nil
                error = nil
            } catch let e as APIError where e.status == 409 {
                error = "Answered elsewhere."
            } catch let e as APIError where e.status == 422 {
                error = "Not sent. " + whyText(e.message)
            } catch {
                self.error = error.localizedDescription
            }
            if item != nil { await store.loadNeedsYou() } else { polled = try? await api.termQuestion(sessionID) }
        }
    }
}

/// The daemon's reason as a sentence; without one, the terminal is the place to answer.
func whyText(_ why: String?) -> String {
    let w = (why ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
    guard let first = w.first else { return "Answer it in the terminal." }
    return first.uppercased() + w.dropFirst() + (w.hasSuffix(".") ? "" : ".")
}

/// Built-in slash commands of the supported agents, with a short label.
func agentSlashCommands(_ agent: String) -> [(String, String)] {
    switch agentKey(agent) {
    case "claude":
        return [("model", "Switch the model"), ("compact", "Compact the conversation"), ("clear", "Clear the conversation"), ("context", "Show context use"),
                ("cost", "Show the session cost"), ("usage", "Show plan usage"), ("review", "Review a pull request"),
                ("init", "Write a CLAUDE.md"), ("todos", "Show the todo list"), ("exit", "Exit the session")]
    case "codex":
        return [("model", "Switch the model"), ("compact", "Compact the conversation"), ("new", "Start a new chat"), ("diff", "Show the git diff"),
                ("init", "Write an AGENTS.md"), ("exit", "Exit the session")]
    case "cursor":
        return [("model", "Select the model"), ("plan", "Plan mode"), ("ask", "Ask mode (read-only Q&A)"), ("summarize", "Summarize to reduce context"),
                ("context", "Show context use"), ("clear", "Start a new chat"), ("resume", "Resume a recent chat"), ("fork", "Fork the chat"),
                ("rewind", "Jump back to an earlier message"), ("mcp", "Manage MCP servers"), ("changes", "Review the changes"), ("jobs", "Show active tasks"),
                ("usage", "Show plan usage"), ("auto-review", "Toggle Auto-review"), ("run-everything", "Toggle Run Everything"), ("sandbox", "Sandbox settings"),
                ("max-mode", "Toggle Max mode"), ("fast", "Toggle Fast mode")]
    case "opencode":
        return [("model", "Switch the model"), ("compact", "Summarize and compact the session"), ("new", "Start a new session"), ("undo", "Revert the last message"),
                ("redo", "Restore a reverted message"), ("models", "List available models"), ("agents", "Switch agent mode"),
                ("diff", "Show session file changes"), ("init", "Create AGENTS.md"), ("share", "Share the session"), ("help", "Show available commands")]
    case "pi":
        return [("compact", "Compact session context"), ("tree", "Show session tree"), ("fork", "Fork from an earlier message"),
                ("model", "Switch provider and model"), ("thinking", "Set thinking effort level"), ("new", "Start a new session"),
                ("resume", "Switch to another session"), ("settings", "Show Pi settings"), ("clear", "Clear the conversation")]
    default:
        return []
    }
}

/// The screen a Claude slash command drew in the terminal; it never reaches the transcript.
struct SlashPanel: Identifiable {
    let id = UUID()
    let command: String
    let text: String
    let menu: Bool
}

extension Notification.Name {
    /// A message the composer typed into a terminal; the chat shows it as pending until the transcript has it.
    static let chatSent = Notification.Name("am.chatSent")
}

/// After 20 s with the answer not taken: look at the terminal; after 90 s (the daemon's resend lock) answer again.
/// The composer text in a full-height editor, for long prompts.
private struct FullEditor: View {
    @Binding var text: String
    let title: String
    let mono: Bool
    let canSend: Bool
    let onSend: () -> Void
    @Environment(\.dismiss) private var dismiss
    @FocusState private var focused: Bool

    var body: some View {
        NavigationStack {
            TextEditor(text: $text)
                .font(mono ? .body.monospaced() : .body)
                .foregroundStyle(Tok.fg)
                .scrollContentBackground(.hidden)
                .padding(.horizontal, 12)
                .focused($focused)
                .overlay(alignment: .topLeading) {
                    if text.isEmpty {
                        Text(title).foregroundStyle(Tok.muted).padding(.horizontal, 17).padding(.top, 8).allowsHitTesting(false)
                    }
                }
                .background(Tok.bg)
                .navigationTitle("Message")
                .navigationBarTitleDisplayMode(.inline)
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) { Button("Done") { dismiss() } }
                    ToolbarItem(placement: .confirmationAction) {
                        Button("Send", action: onSend).disabled(!canSend)
                    }
                }
                .onAppear { focused = true }
        }
    }
}

private struct SentLate: View {
    let sentAt: Int64
    let retry: () -> Void
    let look: () -> Void
    var body: some View {
        TimelineView(.periodic(from: .now, by: 5)) { tl in
            let age = tl.date.timeIntervalSince1970 * 1000 - Double(sentAt)
            if sentAt > 0, age > 20_000 {
                HStack(spacing: 8) {
                    Text("Not taken yet.").font(Typo.ui(12.5)).foregroundStyle(Tok.fg2)
                    Spacer()
                    Button("Terminal", action: look).buttonStyle(.am(.ghost))
                    if age > 90_000 { Button("Answer again", action: retry).buttonStyle(.am(.ghost)) }
                }
                .onAppear { AccessibilityNotification.Announcement("The agent did not take the answer yet").post() }
            }
        }
    }
}

/// Ends text editing in any view, for a tap outside the composer.
@MainActor func hideKeyboard() {
    UIApplication.shared.sendAction(#selector(UIResponder.resignFirstResponder), to: nil, from: nil, for: nil)
}
