import SwiftUI

// Contextual Wave 5 native-driving sheet for Claude, Codex, Cursor, OpenCode, and Pi threads.
struct Wave5ToolsSheet: View {
    let api: APIClient
    let agent: String
    let threadID: String
    let sessionID: String?
    let drivenID: String?
    let cwd: String
    let currentTitle: String
    let hasPendingApproval: Bool
    var onChanged: (() -> Void)? = nil

    @Environment(\.dismiss) private var dismiss
    @State private var caps: ThreadCapabilities?
    @State private var busy = false
    @State private var note: String?
    @State private var err: String?

    // Claude state
    @State private var cowork: [ClaudeCoworkSession] = []
    @State private var workers: [ClaudeDaemonWorker] = []

    // Codex state
    @State private var hooksStatus: CodexHooksStatusResponse?
    @State private var bridges: [CodexBridgeEntry] = []
    @State private var followupText = ""
    @State private var queuedFollowupCount: Int?
    @State private var wakeText = ""
    @State private var wakeID = UUID().uuidString
    @State private var steerTexts: [String: String] = [:]

    // Cursor daemon state
    @State private var daemon: CursorDaemonStatusResponse?
    @State private var queueTurns: [CursorDaemonQueueTurn] = []
    @State private var queueUnsupported = false
    @State private var baseTurnCount = 0
    @State private var restoreResult: CursorDaemonRestoreResult?
    @State private var restorePreviewTurn: Int?
    @State private var confirmStopDaemon = false
    @State private var confirmRestore = false

    // OpenCode state
    @State private var vcsBranch: String?
    @State private var todos: [OpenCodeTodoItem] = []
    @State private var diffs: [OpenCodeDiffItem] = []
    @State private var children: [OpenCodeChildItem] = []
    @State private var ocCommand = ""
    @State private var ocArgs = ""
    @State private var ocRename = ""

    // Pi state
    @State private var piRename = ""
    @State private var steeringMode = "one-at-a-time"
    @State private var followUpMode = "one-at-a-time"
    @State private var autoCompaction = true
    @State private var autoRetry = true
    @State private var revertingPi = false
    @State private var confirmPiNewSession = false
    @State private var confirmPiAbort = false

    private var key: String { agentKey(agent) }
    private var isDriven: Bool { drivenID != nil }
    private var capTargetID: String { drivenID ?? sessionID ?? threadID }
    private var rawSessionID: String {
        let s = sessionID ?? ""
        if let idx = s.firstIndex(of: ":") { return String(s[s.index(after: idx)...]) }
        return s
    }
    private var opencodeTargetID: String { drivenID ?? rawSessionID }
    private var piTargetID: String { drivenID ?? (rawSessionID.isEmpty ? (sessionID ?? threadID) : rawSessionID) }
    private var previewMatches: Bool { restoreResult != nil && restorePreviewTurn == baseTurnCount }

    private var sheetTitle: String {
        switch key {
        case "claude": return "Claude Native"
        case "codex": return "Codex Native"
        case "cursor": return "Cursor Daemon"
        case "opencode": return "OpenCode Tools"
        case "pi": return "Pi Controls"
        default: return "Native Controls"
        }
    }

    var body: some View {
        NavigationStack {
            List {
                if let err {
                    Section {
                        Text(err).font(.footnote).foregroundStyle(Tok.err)
                    }
                    .listRowBackground(Tok.panel)
                }
                if let note {
                    Section {
                        Text(note).font(.footnote).foregroundStyle(Tok.ok)
                    }
                    .listRowBackground(Tok.panel)
                }

                switch key {
                case "claude": claudeSections
                case "codex": codexSections
                case "cursor": cursorSections
                case "opencode": opencodeSections
                case "pi": piSections
                default:
                    Section {
                        Text("No native controls for \(agentName(agent)).").foregroundStyle(Tok.muted)
                    }
                    .listRowBackground(Tok.panel)
                }
            }
            .listStyle(.insetGrouped)
            .listSectionSpacing(.compact)
            .scrollContentBackground(.hidden)
            .background(Tok.bg)
            .navigationTitle(sheetTitle)
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button { Task { await refreshAll() } } label: { Image(systemName: "arrow.clockwise") }
                        .disabled(busy)
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Done") { dismiss() }
                }
            }
            .task { await refreshAll() }
            .onChange(of: baseTurnCount) { _, _ in
                restoreResult = nil
                restorePreviewTurn = nil
                confirmRestore = false
            }
            .confirmationDialog("Stop global Cursor daemon?", isPresented: $confirmStopDaemon, titleVisibility: .visible) {
                Button("Stop Global Daemon", role: .destructive) {
                    Task {
                        await runAction(nil) {
                            try await api.cursorDaemonStop()
                            return "Stopped agent-host-daemon."
                        }
                    }
                }
            } message: {
                Text("This stops the shared agent-host-daemon for all Cursor sessions and clears all pending interactions.")
            }
            .confirmationDialog("Restore workspace checkpoints?", isPresented: $confirmRestore, titleVisibility: .visible) {
                Button("Restore to Turn \(baseTurnCount)", role: .destructive) {
                    Task { await restoreCheckpoints(dryRun: false) }
                }
            } message: {
                let n = restoreResult?.paths?.count ?? 0
                Text(n > 0 ? "This overwrites \(n) workspace file(s) on disk to match turn \(baseTurnCount)." : "This restores workspace checkpoint state to turn \(baseTurnCount).")
            }
            .confirmationDialog("Start a new Pi session?", isPresented: $confirmPiNewSession, titleVisibility: .visible) {
                Button("Start New Session", role: .destructive) {
                    Task { _ = await runPi(piTargetID, action: "new-session", okMsg: "Started new Pi session.") }
                }
            } message: {
                Text("This resets the active Pi session context.")
            }
            .confirmationDialog("Abort active Pi turn?", isPresented: $confirmPiAbort, titleVisibility: .visible) {
                Button("Abort Turn", role: .destructive) {
                    Task {
                        if isDriven {
                            _ = await runPi(piTargetID, action: "command", body: ["kind": "abort"], okMsg: "Sent abort to Pi.")
                        } else {
                            _ = await runPi(piTargetID, action: "abort", okMsg: "Sent abort to Pi.")
                        }
                    }
                }
            }
        }
    }

    // MARK: - Claude

    @ViewBuilder private var claudeSections: some View {
        Section("Desktop Handoff") {
            if let live = caps?.wave5?.claudeLiveStatus, !live.isEmpty {
                LabeledContent("Live status", value: live)
            }
            if caps?.wave5?.claudeUdsReady == true {
                LabeledContent("UDS socket", value: "Live & peer ready")
            }
            Button {
                Task {
                    await runAction("Opening in Claude Desktop...") {
                        let spec = buildClaudeDeepLink(sessionId: sessionID, folder: cwd, needsInput: hasPendingApproval)
                        let r = try await api.claudeDeeplink(kind: spec.kind, sessionId: spec.sessionId, folder: spec.folder, open: true)
                        return r.opened == true ? "Opened in Claude Desktop." : "Prepared Claude Desktop link."
                    }
                }
            } label: {
                Label("Open in Claude Desktop", systemImage: "macwindow")
            }
            .disabled(busy)
        }
        .listRowBackground(Tok.panel)

        Section("Cowork Sessions (\(cowork.count))") {
            if cowork.isEmpty {
                Text("No active Cowork sessions.").font(.footnote).foregroundStyle(Tok.muted)
            } else {
                ForEach(cowork.prefix(10)) { s in
                    VStack(alignment: .leading, spacing: 3) {
                        Text(s.title ?? s.initialMessage ?? s.sessionId).font(.subheadline).foregroundStyle(Tok.fg).lineLimit(2)
                        HStack(spacing: 6) {
                            if let st = s.lifecycleState ?? s.status, !st.isEmpty {
                                Text(st).font(.caption).foregroundStyle(Tok.accent)
                            }
                            if let m = s.model, !m.isEmpty {
                                Text(m).font(.caption.monospaced()).foregroundStyle(Tok.muted)
                            }
                            if let t = s.lastToolName, !t.isEmpty {
                                Text(t).font(.caption.monospaced()).foregroundStyle(Tok.fg2)
                            }
                        }
                    }
                }
            }
        }
        .listRowBackground(Tok.panel)

        Section("Background Daemon Workers (\(workers.count))") {
            if workers.isEmpty {
                Text("No claude --bg workers running.").font(.footnote).foregroundStyle(Tok.muted)
            } else {
                ForEach(workers.prefix(12)) { w in
                    VStack(alignment: .leading, spacing: 3) {
                        HStack {
                            Text(w.name ?? w.id).font(.subheadline).foregroundStyle(Tok.fg).lineLimit(1)
                            Spacer()
                            if w.messagingSockExists == true {
                                Pill(text: "UDS")
                            }
                        }
                        HStack(spacing: 8) {
                            Text(w.status ?? (w.alive == true ? "alive" : "stopped")).font(.caption).foregroundStyle(Tok.muted)
                            if let pid = w.pid { Text("pid \(pid)").font(.caption.monospaced()).foregroundStyle(Tok.muted) }
                        }
                    }
                }
            }
        }
        .listRowBackground(Tok.panel)
    }

    // MARK: - Codex

    @ViewBuilder private var codexSections: some View {
        let installed = hooksStatus?.hooks?.installed == true
        let activeSess = hooksStatus?.sessions?.first(where: { $0.sessionId == rawSessionID })

        Section("Codex Hooks") {
            LabeledContent("Status") {
                Text(installed ? "Installed" : "Not installed")
                    .font(.subheadline.weight(.medium))
                    .foregroundStyle(installed ? Tok.ok : Tok.need)
            }
            if installed {
                let activeNames = [
                    hooksStatus?.hooks?.permissionRequest == true ? "PermissionRequest" : nil,
                    hooksStatus?.hooks?.stop == true ? "Stop" : nil,
                    hooksStatus?.hooks?.subagentStop == true ? "SubagentStop" : nil,
                ].compactMap { $0 }
                if !activeNames.isEmpty {
                    LabeledContent("Events", value: activeNames.joined(separator: ", "))
                }
            } else {
                VStack(alignment: .leading, spacing: 6) {
                    Text("Run on your Mac to install hooks:").font(.caption).foregroundStyle(Tok.muted)
                    Text("bash bin/install-codex-hooks.sh").font(.footnote.monospaced()).foregroundStyle(Tok.fg).textSelection(.enabled)
                    Button {
                        UIPasteboard.general.string = "bash bin/install-codex-hooks.sh"
                        note = "Copied setup command."
                    } label: {
                        Label("Copy install command", systemImage: "doc.on.doc")
                    }
                }
            }
            if let c = activeSess?.consecutiveFollowups, c > 0 {
                LabeledContent("Auto-followups sent", value: "\(c)")
            }
            if let q = queuedFollowupCount {
                LabeledContent("Pending followups", value: "\(q)")
            }
        }
        .listRowBackground(Tok.panel)

        if !rawSessionID.isEmpty {
            Section("Queued Stop Follow-up") {
                TextField("Message for next Stop hook", text: $followupText, axis: .vertical)
                    .lineLimit(1...3)
                HStack {
                    Button("Queue") {
                        let prompt = followupText.trimmingCharacters(in: .whitespacesAndNewlines)
                        guard !prompt.isEmpty else { return }
                        Task {
                            await runAction(nil) {
                                let res = try await api.codexHooksQueueFollowup(sessionId: rawSessionID, prompt: prompt)
                                guard res.ok == true else {
                                    throw APIError(message: res.error ?? "Codex did not confirm the follow-up. Your draft was kept.")
                                }
                                if followupText.trimmingCharacters(in: .whitespacesAndNewlines) == prompt {
                                    followupText = ""
                                }
                                queuedFollowupCount = res.queued
                                return "Queued Stop follow-up."
                            }
                        }
                    }
                    .disabled(busy || followupText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    Spacer()
                    Button("Clear", role: .destructive) {
                        Task {
                            await runAction(nil) {
                                try await api.codexHooksClearFollowup(sessionId: rawSessionID)
                                queuedFollowupCount = 0
                                return "Cleared queued follow-up."
                            }
                        }
                    }
                    .disabled(busy)
                }
            }
            .listRowBackground(Tok.panel)

            Section("Codex Desktop Wake") {
                TextField("Message to wake idle Desktop thread", text: $wakeText, axis: .vertical)
                    .lineLimit(1...3)
                    .onChange(of: wakeText) { _, _ in wakeID = UUID().uuidString }
                Button {
                    let msg = wakeText.trimmingCharacters(in: .whitespacesAndNewlines)
                    let payload = msg.isEmpty ? "Continue." : msg
                    Task {
                        await runAction(nil) {
                            let id = wakeID
                            let caps = try await api.threadCapabilities("codex:" + rawSessionID)
                            guard let generation = caps.generation, !generation.isEmpty, wakeID == id else {
                                throw APIError(message: "Refresh the thread before sending.")
                            }
                            let r = try await api.codexDesktopWake(threadId: rawSessionID, message: payload, commandId: id, generation: generation)
                            if wakeID == id { wakeID = UUID().uuidString }
                            guard r.ok == true else {
                                throw APIError(message: r.error ?? "Codex Desktop did not confirm wake. Your draft was kept.")
                            }
                            if !msg.isEmpty && wakeText.trimmingCharacters(in: .whitespacesAndNewlines) == msg {
                                wakeText = ""
                            }
                            if r.transport == "codex-wake-pending" { return "Queued. Open the thread on your Mac. Do not resend." }
                            let tr = Wave5Transport.info(for: r.transport)?.label ?? "Codex Wake"
                            return "Woke Desktop thread via \(tr)."
                        }
                    }
                } label: {
                    Label("Wake Desktop Thread", systemImage: "bell.badge")
                }
                .disabled(busy)
            }
            .listRowBackground(Tok.panel)
        }

        let matchedBridges = bridges.filter { b in
            guard !rawSessionID.isEmpty, b.status != nil else { return false }
            let liveTid = (b.status?.threadId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            if !liveTid.isEmpty { return liveTid == rawSessionID }
            return (b.meta.threadId ?? "").trimmingCharacters(in: .whitespacesAndNewlines) == rawSessionID
        }
        Section("Live Codex Bridges (\(matchedBridges.count))") {
            if matchedBridges.isEmpty {
                Text("No live codex-bridge attached to this thread.").font(.footnote).foregroundStyle(Tok.muted)
            } else {
                ForEach(matchedBridges) { b in
                    let tid = b.status?.threadId ?? b.meta.threadId
                    let turn = b.status?.activeTurnId
                    let sock = b.meta.socketPath
                    let draft = Binding(
                        get: { steerTexts[sock] ?? "" },
                        set: { steerTexts[sock] = $0 }
                    )
                    VStack(alignment: .leading, spacing: 6) {
                        HStack {
                            Text("pid \(b.meta.pid)").font(.subheadline.monospaced()).foregroundStyle(Tok.fg)
                            Spacer()
                            if let tid, !tid.isEmpty {
                                Text(String(tid.prefix(12))).font(.caption.monospaced()).foregroundStyle(Tok.muted)
                            }
                        }
                        if let turn, !turn.isEmpty {
                            Text("Active turn: \(turn)").font(.caption.monospaced()).foregroundStyle(Tok.accent)
                        }
                        TextField("Steer message", text: draft)
                            .textFieldStyle(.roundedBorder)
                        HStack {
                            Button("Steer") {
                                let t = (steerTexts[sock] ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
                                guard !t.isEmpty else { return }
                                Task {
                                    await runAction(nil) {
                                        try await api.codexBridgeAction(socketPath: sock, action: .steer, threadId: tid, turnId: turn, text: t)
                                        steerTexts[sock] = ""
                                        return "Sent steer via Codex Bridge."
                                    }
                                }
                            }
                            .disabled(busy || (steerTexts[sock] ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                            Spacer()
                            Button("Interrupt", role: .destructive) {
                                Task {
                                    await runAction(nil) {
                                        try await api.codexBridgeAction(socketPath: sock, action: .interrupt, threadId: tid, turnId: turn)
                                        return "Interrupted turn via Codex Bridge."
                                    }
                                }
                            }
                            .disabled(busy)
                        }
                    }
                    .padding(.vertical, 2)
                }
            }
        }
        .listRowBackground(Tok.panel)
    }

    // MARK: - Cursor Daemon

    @ViewBuilder private var cursorSections: some View {
        let running = daemon?.running == true
        let capInfo = daemon?.capabilities ?? daemon?.runtime?.capabilities
        let methodCount = capInfo?.methodCount ?? 0
        let queueSupported = !queueUnsupported && (capInfo?.hasQueueControls == true)

        Section("agent-host-daemon") {
            LabeledContent("Status") {
                Text(running ? "Running" : "Stopped")
                    .font(.subheadline.weight(.medium))
                    .foregroundStyle(running ? Tok.ok : Tok.muted)
            }
            if let rt = daemon?.runtime?.appName, !rt.isEmpty {
                LabeledContent("Runtime", value: [rt, daemon?.runtime?.version].compactMap { $0 }.joined(separator: " "))
            }
            if methodCount > 0 {
                LabeledContent("RPC surface", value: methodCount >= 75 ? "\(methodCount) methods (Grok Build)" : "\(methodCount) methods")
            }
            if let pending = daemon?.pendingInteractionsCount, pending > 0 {
                LabeledContent("Pending interactions", value: "\(pending)")
            }
            HStack {
                if running {
                    Button("Stop Global Daemon", role: .destructive) {
                        confirmStopDaemon = true
                    }
                    .disabled(busy)
                } else {
                    Button("Start Daemon") {
                        Task {
                            await runAction(nil) {
                                try await api.cursorDaemonStart()
                                return "Started agent-host-daemon."
                            }
                        }
                    }
                    .disabled(busy)
                }
            }
        }
        .listRowBackground(Tok.panel)

        if let d = drivenID, let extras = caps?.wave5?.extraModelConfig, !extras.isEmpty {
            Section("ACP Model Config") {
                ForEach(extras) { opt in
                    Picker(opt.displayName, selection: Binding(
                        get: { opt.current },
                        set: { val in
                            Task {
                                await runAction(nil) {
                                    try await api.drivenConfig(d, configId: opt.id, value: val)
                                    return "Set \(opt.displayName) to \(val)."
                                }
                            }
                        }
                    )) {
                        ForEach(opt.choices) { ch in
                            Text(ch.label).tag(ch.value)
                        }
                    }
                    .disabled(busy)
                }
            }
            .listRowBackground(Tok.panel)
        }

        if running && !rawSessionID.isEmpty {
            Section("Daemon Queue (\(queueTurns.count))") {
                if !queueSupported {
                    Text("Queue controls require the 75-method Grok Build daemon (disabled on 64-method Cursor).")
                        .font(.caption).foregroundStyle(Tok.muted)
                }
                if queueTurns.isEmpty {
                    Text("Queue is empty.").font(.footnote).foregroundStyle(Tok.muted)
                } else {
                    ForEach(queueTurns) { turn in
                        VStack(alignment: .leading, spacing: 4) {
                            Text(turn.turnId ?? turn.id).font(.caption.monospaced()).foregroundStyle(Tok.fg)
                            if let tid = turn.turnId, !tid.isEmpty {
                                HStack(spacing: 12) {
                                    Button("Hold") {
                                        Task { await queueAction(action: "hold", turnId: tid, hold: true) }
                                    }
                                    .disabled(busy || !queueSupported)
                                    Button("Release") {
                                        Task { await queueAction(action: "hold", turnId: tid, hold: false) }
                                    }
                                    .disabled(busy || !queueSupported)
                                    Spacer()
                                    Button("Cancel", role: .destructive) {
                                        Task { await queueAction(action: "cancel", turnId: tid) }
                                    }
                                    .disabled(busy || !queueSupported)
                                }
                                .font(.caption)
                            }
                        }
                    }
                }
            }
            .listRowBackground(Tok.panel)

            Section("Restore Checkpoints") {
                Stepper("Base turn count: \(baseTurnCount)", value: $baseTurnCount, in: 0...500)
                HStack {
                    Button("Preview") {
                        Task { await restoreCheckpoints(dryRun: true) }
                    }
                    .disabled(busy)
                    Spacer()
                    Button("Restore", role: .destructive) {
                        confirmRestore = true
                    }
                    .disabled(busy || !previewMatches)
                }
                if !previewMatches {
                    Text("Run Preview for turn \(baseTurnCount) before restoring.")
                        .font(.caption).foregroundStyle(Tok.muted)
                } else if let r = restoreResult {
                    let paths = r.paths ?? []
                    Text(paths.isEmpty ? "Preview for turn \(baseTurnCount): no file changes." : "Preview for turn \(baseTurnCount): \(paths.count) file(s): " + paths.prefix(5).joined(separator: ", "))
                        .font(.caption.monospaced()).foregroundStyle(Tok.fg2)
                }
            }
            .listRowBackground(Tok.panel)
        }
    }

    // MARK: - OpenCode P1

    @ViewBuilder private var opencodeSections: some View {
        let target = opencodeTargetID

        Section("Workspace") {
            if let branch = vcsBranch ?? caps?.wave5?.opencodeVcsBranch, !branch.isEmpty {
                LabeledContent("VCS branch") { Text(branch).font(.subheadline.monospaced()) }
            }
            HStack {
                TextField("New title", text: $ocRename)
                Button("Rename") {
                    let t = ocRename.trimmingCharacters(in: .whitespacesAndNewlines)
                    guard !t.isEmpty, !target.isEmpty else { return }
                    Task {
                        await runAction(nil) {
                            try await api.opencodeRename(id: target, title: t)
                            ocRename = ""
                            onChanged?()
                            return "Renamed OpenCode session."
                        }
                    }
                }
                .disabled(busy || target.isEmpty || ocRename.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .listRowBackground(Tok.panel)

        if !target.isEmpty {
            Section("Run Slash Command") {
                TextField("Command (without /)", text: $ocCommand)
                TextField("Arguments (optional)", text: $ocArgs)
                Button("Run Command") {
                    let cmd = ocCommand.trimmingCharacters(in: .whitespacesAndNewlines)
                    guard !cmd.isEmpty else { return }
                    Task {
                        await runAction(nil) {
                            try await api.opencodeCommand(id: target, command: cmd, arguments: ocArgs.trimmingCharacters(in: .whitespacesAndNewlines))
                            ocCommand = ""
                            ocArgs = ""
                            return "Ran /\(cmd)."
                        }
                    }
                }
                .disabled(busy || ocCommand.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
            .listRowBackground(Tok.panel)
        }

        Section("Todos (\(todos.count))") {
            if todos.isEmpty {
                Text("No OpenCode todos.").font(.footnote).foregroundStyle(Tok.muted)
            } else {
                ForEach(todos, id: \.stableID) { td in
                    HStack(alignment: .firstTextBaseline, spacing: 8) {
                        Text(td.content).font(.subheadline).foregroundStyle(Tok.fg)
                        Spacer()
                        if let st = td.status, !st.isEmpty {
                            Text(st).font(.caption).foregroundStyle(Tok.muted)
                        }
                    }
                }
            }
        }
        .listRowBackground(Tok.panel)

        Section("Diff (\(diffs.count))") {
            if diffs.isEmpty {
                Text("No file diffs reported.").font(.footnote).foregroundStyle(Tok.muted)
            } else {
                ForEach(diffs.prefix(20)) { d in
                    HStack {
                        Text(d.file).font(.footnote.monospaced()).lineLimit(1).truncationMode(.head)
                        Spacer()
                        if let add = d.additions, add > 0 { Text("+\(add)").font(.caption.monospaced()).foregroundStyle(Tok.ok) }
                        if let del = d.deletions, del > 0 { Text("-\(del)").font(.caption.monospaced()).foregroundStyle(Tok.err) }
                    }
                }
            }
        }
        .listRowBackground(Tok.panel)

        Section("Sub-sessions (\(children.count))") {
            if children.isEmpty {
                Text("No child sessions.").font(.footnote).foregroundStyle(Tok.muted)
            } else {
                ForEach(children) { ch in
                    HStack {
                        Text(ch.title ?? ch.id).font(.subheadline).lineLimit(1)
                        Spacer()
                        if let st = ch.statusText, !st.isEmpty { Text(st).font(.caption).foregroundStyle(Tok.muted) }
                    }
                }
            }
        }
        .listRowBackground(Tok.panel)
    }

    // MARK: - Pi P1

    @ViewBuilder private var piSections: some View {
        let target = piTargetID

        Section(isDriven ? "Session Actions (Driven)" : "Session Actions (Watched)") {
            if isDriven {
                Button {
                    Task { _ = await runPi(target, action: "clone", okMsg: "Cloned Pi session.") }
                } label: { Label("Clone Session", systemImage: "doc.on.doc") }
                    .disabled(busy)
            }
            Button {
                Task { await compactPi(target) }
            } label: { Label("Compact Context", systemImage: "arrow.down.right.and.arrow.up.left") }
                .disabled(busy)
            if isDriven {
                Button {
                    confirmPiNewSession = true
                } label: { Label("New Session", systemImage: "plus.circle") }
                    .disabled(busy)
            }
            Button(role: .destructive) {
                confirmPiAbort = true
            } label: { Label("Abort Turn", systemImage: "stop.circle") }
                .disabled(busy)
        }
        .listRowBackground(Tok.panel)

        Section("Rename") {
            HStack {
                TextField("Session name", text: $piRename)
                Button("Save") {
                    let n = piRename.trimmingCharacters(in: .whitespacesAndNewlines)
                    guard !n.isEmpty else { return }
                    Task {
                        if await runPi(target, action: "name", body: ["name": n], okMsg: "Renamed Pi session.") {
                            piRename = ""
                            onChanged?()
                        }
                    }
                }
                .disabled(busy || piRename.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .listRowBackground(Tok.panel)

        if isDriven {
            Section("Delivery Modes") {
                Picker("Steering mode", selection: $steeringMode) {
                    Text("One at a time").tag("one-at-a-time")
                    Text("All").tag("all")
                }
                .disabled(busy)
                .onChange(of: steeringMode) { oldVal, val in
                    guard !revertingPi else { return }
                    Task {
                        let ok = await runPi(target, action: "steering-mode", body: ["mode": val], okMsg: "Steering mode: \(val).")
                        if !ok {
                            revertingPi = true
                            steeringMode = oldVal
                            revertingPi = false
                        }
                    }
                }
                Picker("Follow-up mode", selection: $followUpMode) {
                    Text("One at a time").tag("one-at-a-time")
                    Text("All").tag("all")
                }
                .disabled(busy)
                .onChange(of: followUpMode) { oldVal, val in
                    guard !revertingPi else { return }
                    Task {
                        let ok = await runPi(target, action: "follow-up-mode", body: ["mode": val], okMsg: "Follow-up mode: \(val).")
                        if !ok {
                            revertingPi = true
                            followUpMode = oldVal
                            revertingPi = false
                        }
                    }
                }
            }
            .listRowBackground(Tok.panel)

            Section("Automation") {
                Toggle("Auto-compaction", isOn: $autoCompaction)
                    .disabled(busy)
                    .onChange(of: autoCompaction) { oldVal, val in
                        guard !revertingPi else { return }
                        Task {
                            let ok = await runPi(target, action: "auto-compaction", body: ["enabled": val], okMsg: "Auto-compaction \(val ? "on" : "off").")
                            if !ok {
                                revertingPi = true
                                autoCompaction = oldVal
                                revertingPi = false
                            }
                        }
                    }
                Toggle("Auto-retry", isOn: $autoRetry)
                    .disabled(busy)
                    .onChange(of: autoRetry) { oldVal, val in
                        guard !revertingPi else { return }
                        Task {
                            let ok = await runPi(target, action: "auto-retry", body: ["enabled": val], okMsg: "Auto-retry \(val ? "on" : "off").")
                            if !ok {
                                revertingPi = true
                                autoRetry = oldVal
                                revertingPi = false
                            }
                        }
                    }
            }
            .listRowBackground(Tok.panel)
        }
    }

    // MARK: - Helpers

    private func refreshAll() async {
        busy = true
        defer { busy = false }
        err = nil
        caps = try? await api.threadCapabilities(capTargetID)
        switch key {
        case "claude":
            async let c = api.claudeCowork()
            async let w = api.claudeDaemonRoster()
            cowork = (try? await c)?.sessions ?? []
            workers = (try? await w)?.workers ?? []
        case "codex":
            async let h = api.codexHooksStatus()
            async let b = api.codexBridgeStatus()
            hooksStatus = try? await h
            bridges = (try? await b)?.bridges ?? []
        case "cursor":
            daemon = try? await api.cursorDaemonStatus(probe: true)
            if daemon?.running == true, !rawSessionID.isEmpty {
                do {
                    let q = try await api.cursorDaemonQueue(sessionId: rawSessionID)
                    queueTurns = q.turns ?? []
                    queueUnsupported = false
                } catch let e as APIError where e.status == 501 {
                    queueTurns = []
                    queueUnsupported = true
                } catch {
                    queueTurns = []
                }
            }
        case "opencode":
            if ocRename.isEmpty { ocRename = currentTitle }
            let target = opencodeTargetID
            vcsBranch = (try? await api.opencodeVcs(id: target.isEmpty ? nil : target))?.branch
            if !target.isEmpty {
                var loadErrors: [String] = []
                do { todos = try await api.opencodeTodos(id: target).todos ?? [] } catch { todos = []; loadErrors.append("todos: \(error.localizedDescription)") }
                do { diffs = try await api.opencodeDiff(id: target).diffs ?? [] } catch { diffs = []; loadErrors.append("diff: \(error.localizedDescription)") }
                do { children = try await api.opencodeChildren(id: target).children ?? [] } catch { children = []; loadErrors.append("children: \(error.localizedDescription)") }
                if !loadErrors.isEmpty { err = loadErrors.joined(separator: "\n") }
            }
        case "pi":
            if piRename.isEmpty { piRename = currentTitle }
        default:
            break
        }
    }

    private func runAction(_ pendingMsg: String?, _ work: () async throws -> String) async {
        busy = true
        note = pendingMsg
        err = nil
        defer { busy = false }
        do {
            note = try await work()
            await refreshAll()
        } catch {
            note = nil
            err = error.localizedDescription
        }
    }

    private func queueAction(action: String, turnId: String, hold: Bool? = nil) async {
        guard !rawSessionID.isEmpty else { return }
        busy = true
        err = nil
        defer { busy = false }
        do {
            try await api.cursorDaemonQueueAction(sessionId: rawSessionID, action: action, turnId: turnId, hold: hold)
            note = "Updated queue (\(action))."
            await refreshAll()
        } catch let e as APIError where e.status == 501 {
            queueUnsupported = true
            err = "Queue control not supported by this daemon version."
        } catch {
            err = error.localizedDescription
        }
    }

    private func restoreCheckpoints(dryRun: Bool) async {
        guard !rawSessionID.isEmpty else { return }
        if !dryRun && !previewMatches {
            err = "Run Preview for turn \(baseTurnCount) before restoring."
            return
        }
        let targetTurn = baseTurnCount
        busy = true
        err = nil
        defer { busy = false }
        do {
            let res = try await api.cursorDaemonRestoreCheckpoints(sessionId: rawSessionID, baseTurnCount: targetTurn, dryRun: dryRun)
            if baseTurnCount == targetTurn {
                restoreResult = res.result
                restorePreviewTurn = targetTurn
            }
            note = dryRun ? "Checkpoint preview ready." : "Restored checkpoints."
        } catch {
            err = error.localizedDescription
        }
    }

    private func compactPi(_ id: String) async {
        if !isDriven {
            _ = await runPi(id, action: "compact", okMsg: "Compacted Pi context.")
            return
        }
        busy = true
        err = nil
        defer { busy = false }
        do {
            try await api.drivenCompact(id)
            note = "Compacted Pi context."
        } catch {
            err = error.localizedDescription
        }
    }

    @discardableResult
    private func runPi(_ id: String, action: String, body: [String: Any] = [:], okMsg: String) async -> Bool {
        busy = true
        err = nil
        defer { busy = false }
        do {
            try await api.piAction(id: id, action: action, body: body)
            note = okMsg
            return true
        } catch {
            err = error.localizedDescription
            return false
        }
    }
}
