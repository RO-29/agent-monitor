import SwiftUI

/// Where a thread's messages go: a watched CLI session or a driven orchestrator thread.
enum ChatTarget: Hashable {
    case watched(String)
    case driven(String)
}

// A thread's chat. Watched sessions poll GET /api/session/{id}/items by cursor; driven threads follow
// /api/orch/stream after one GET /api/orch/threads/{id}. Pending approvals, a terminal question and the message box follow.
struct ThreadChatView: View {
    @Environment(AppStore.self) private var store
    @Environment(\.horizontalSizeClass) private var sizeClass
    @ScaledMetric(relativeTo: .subheadline) private var compactDotBaseline: CGFloat = 4.5
    let threadID: String
    private var isCompact: Bool { sizeClass == .compact }
    private var fullscreen: Bool { store.chatFullscreen }
    private var chromeHidden: Bool { fullscreen || focusReader }

    @AppStorage(ReaderMode.storageKey) private var readerModeRaw = ReaderMode.calm.rawValue
    @AppStorage(ReaderMode.prevStorageKey) private var readerPrevModeRaw = ReaderMode.calm.rawValue
    private var readerMode: ReaderMode { ReaderMode(rawValue: readerModeRaw) ?? .calm }
    private var readerPrevMode: ReaderMode {
        let prev = ReaderMode(rawValue: readerPrevModeRaw) ?? .calm
        return prev == .focus ? .calm : prev
    }
    private var focusReader: Bool { readerMode == .focus }

    @State private var showCompactScrubber = false
    @State private var openStepGroups: Set<String> = []
    @State private var focusAnswerIndex = 0

    @State private var items: [String: WItem] = [:]
    @State private var itemOrder: [String: Int] = [:]
    @State private var nextOrder = 0
    @State private var minOrder = 0
    @State private var sortedItems: [WItem] = []
    @State private var tree: (top: [WItem], kids: [String: [WItem]]) = ([], [:])
    @State private var renamed: String?
    @State private var renaming = false
    @State private var renameText = ""
    /// Turns of the CLI session a driven thread continued, before the thread existed.
    @State private var prior: [String: WItem] = [:]
    /// Code Mode scripts whose tool calls are shown.
    @State private var openScripts: Set<String> = []
    @State private var priorSID: String?
    @State private var cursor: Int64 = 0
    @State private var earlier: Int64?
    @State private var loaded = false
    @State private var transcriptMissing = false
    @State private var feedError: String?
    @State private var earlierBusy = false
    @State private var expanded: Set<String> = []
    @State private var showDetails = false
    @State private var showLinked = false
    @State private var showThreadSearch = false
    @State private var showWave5Tools = false
    @State private var showContinueIn = false
    @State private var jump: SearchJump?
    @State private var kids: [SessionChild] = []
    @State private var openedClaudeChild: SessionChild?
    @State private var pendingClaudeChild: SessionChild?
    @State private var driven: ODriven?
    @State private var drivenKids: [ODriven] = []
    @State private var drivenStreamTask: Task<Bool, Error>?
    @State private var drivenStreamID: UUID?
    @State private var drivenResync = false
    @State private var atBottom = true
    /// When the bottom marker last left the screen; a composer that grows pushes it out without a scroll.
    @State private var bottomLeftAt = Date.distantPast
    @State private var scrubUntil = Date.distantPast
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @State private var atTop = true
    @State private var selecting = false
    @State private var selected: Set<String> = []
    @State private var includeReplies = true
    @State private var showHistory = false
    @State private var showScreen = false
    @State private var confirmEnd = false
    @State private var confirmClose = false
    @State private var spendBlock: SpendBlock?
    @State private var allowOnceBusy = false
    @State private var stoppedBusy: Set<String> = []
    @State private var stoppedErrors: [String: String] = [:]
    /// Messages sent from the app that the transcript does not show yet.
    @State private var pending: [PendingMsg] = []
    @State private var matchedUserIDs = Set<String>()
    /// The first item that arrived after the last visit; a "New" line shows above it.
    @State private var newMark: String?
    @State private var markSet = false
    @State private var finding = false
    @State private var findText = ""
    @State private var findAt = 0
    @State private var findHitIDs: [String] = []
    @Environment(\.dynamicTypeSize) private var typeSize
    @Environment(\.scenePhase) private var scenePhase
    @FocusState private var findFocus: Bool
    private var sessionLive: Bool { [.running, .awaitingInput, .awaitingPermission, .idle].contains(session?.state ?? .unknown) }

    private var thread: V3Thread? { store.thread(threadID) }
    private var parsedPeerID: (machine: String, id: String)? {
        guard threadID.hasPrefix("@") else { return nil }
        let rest = threadID.dropFirst()
        guard let i = rest.firstIndex(of: ":") else { return nil }
        let m = String(rest[..<i]), id = String(rest[rest.index(after: i)...])
        return (!m.isEmpty && !id.isEmpty) ? (m, id) : nil
    }
    /// A thread on another machine goes through the primary server's proxy at its grant level.
    private var peer: String? { thread?.machine ?? parsedPeerID?.machine }
    private var api: APIClient { .peer(peer) }
    private var drivenID: String? {
        // A peer's orchestrator stream is not proxied: its thread opens by session.
        if peer != nil { return nil }
        if let t = thread, t.isDriven { return (t.drivenId?.isEmpty == false ? t.drivenId : nil) ?? t.id }
        return threadID.hasPrefix("ot_") ? threadID : nil
    }
    /// Messages go to the newest session; an id with no thread row is taken as a session id.
    private var sessionID: String? {
        if let s = thread?.latestSession { return s }
        if let p = parsedPeerID { return p.id.contains(":") ? p.id : nil }
        return threadID.contains(":") ? threadID : nil
    }
    private var target: ChatTarget? {
        if let d = drivenID { return .driven(d) }
        return sessionID.map { .watched($0) }
    }
    private var session: Session? { peer != nil ? nil : sessionID.flatMap { store.sessionsByID[$0] } }
    /// A terminal that the daemon started and whose agent has not linked a session yet.
    private var hostID: String? { thread == nil && threadID.hasPrefix("host:") ? String(threadID.dropFirst(5)) : nil }
    private var hostItem: NeedsYouItem? { store.needsYouItems.first { $0.sessionId == threadID } }
    /// A terminal started by Resume for this thread that waits on its start menu, for example "trust this folder".
    private var resumeHostID: String? {
        guard hostID == nil else { return nil }
        let it = store.needsYouItems.first { $0.kind == "prompt" && $0.threadId == threadID && ($0.sessionId ?? "").hasPrefix("host:") }
        return it?.sessionId.map { String($0.dropFirst(5)) }
    }
    private var hostTitle: String {
        let folder = ((hostItem?.cwd ?? "") as NSString).lastPathComponent
        let who = agentName(hostItem?.agent ?? "claude")
        return folder.isEmpty ? "Starting \(who)" : "\(who) in \(folder)"
    }
    private var title: String { renamed ?? thread?.name ?? driven?.title ?? session?.headline ?? store.resolvedTitles[threadID] ?? (hostID != nil ? hostTitle : "Thread") }
    private var agent: String {
        thread?.agent ?? driven?.agent ?? session?.tool
            ?? parsedPeerID.map { agentKey($0.id) }
            ?? (threadID.contains(":") ? agentKey(threadID) : "claude")
    }
    private var isCursorSubagentThread: Bool {
        if let p = thread?.parentThread, !p.isEmpty { return true }
        if let sid = sessionID, store.cachedCursorChat(sid)?.isSubagent == true { return true }
        return false
    }
    private var asks: [Approval] {
        if let t = thread { return store.approvals(forThread: t) }
        if let d = drivenID {
            let ids = store.descendantDrivenIDs(of: d)
            return store.approvals.filter { $0.drivenId == d || $0.rootId == d || ($0.drivenId.map { ids.contains($0) } ?? false) }
        }
        return sessionID.map { store.approvals(forSession: $0) } ?? []
    }

    private func approvalFromTitle(_ a: Approval) -> String? {
        guard let d = drivenID, let ad = a.drivenId, ad != d else { return nil }
        if let kid = drivenKids.first(where: { $0.id == ad }), let t = kid.title, !t.isEmpty { return t }
        if let th = store.threads.first(where: { $0.drivenId == ad || $0.id == ad }) { return th.name }
        return "Subagent"
    }
    /// Prompt cards (including Cursor desktop approvals) belonging to this open chat.
    private var sessionPrompts: [NeedsYouItem] {
        guard peer == nil, hostID == nil else { return [] }
        var sids = Set(thread?.sessionIDs ?? [])
        if let sid = sessionID { sids.insert(sid) }
        return store.needsYouItems.filter { it in
            guard it.kind == "prompt", !(it.sessionId ?? "").hasPrefix("host:") else { return false }
            if let sid = it.sessionId, sids.contains(sid) { return true }
            if let subSid = it.subagentSessionId, sids.contains(subSid) { return true }
            return it.threadId == threadID
        }
    }
    /// Stopped Cursor Desktop cards belonging to this open thread.
    private var cursorStoppedItems: [NeedsYouItem] {
        guard peer == nil, hostID == nil else { return [] }
        var sids = Set(thread?.sessionIDs ?? [])
        if let sid = sessionID { sids.insert(sid) }
        return store.needsYouItems.filter { it in
            guard it.kind == "error", it.promptKey?.hasPrefix("cursor-resume:") == true else { return false }
            if let sid = it.sessionId, sids.contains(sid) { return true }
            return it.threadId == threadID
        }
    }
    private var running: Bool {
        if peer != nil { return thread?.state == .running }
        // A "!" command runs outside the agent turn; Stop ends it too.
        if drivenID != nil {
            return driven?.status == "running" || driven?.status == "starting"
                || items.values.contains { $0.id.hasPrefix("ob_") && $0.status == "started" }
        }
        return session?.state == .running
    }
    private var sorted: [WItem] { sortedItems }
    /// Top rows and the tool calls of each Code Mode script, keyed by the script item's id.
    private var scriptTree: (top: [WItem], kids: [String: [WItem]]) { tree }

    /// Rebuilds the ordered list and the script tree; call after any change to the id set or order.
    private func reindex() {
        let merged = prior.isEmpty ? Array(items.values) : Array(items.values) + prior.values.filter { items[$0.id] == nil }
        let ord = merged.sorted { WItem.inOrder($0, $1, order: itemOrder) }
        let all = WakeFold.fold(ord)
        let ids = Set(all.map(\.id))
        var top: [WItem] = []
        var kids: [String: [WItem]] = [:]
        for it in all {
            if let p = it.parentId, ids.contains(p) { kids[p, default: []].append(it) } else { top.append(it) }
        }
        sortedItems = ord
        tree = (top, kids)
    }

    /// Streamed text changes one item in place, so no sort or fold runs per token.
    private func patchItem(_ x: WItem) {
        if let i = sortedItems.lastIndex(where: { $0.id == x.id }) { sortedItems[i] = x }
        if let i = tree.top.lastIndex(where: { $0.id == x.id }) {
            var y = x
            y.wakeRuns = tree.top[i].wakeRuns
            y.wakeSince = tree.top[i].wakeSince
            tree.top[i] = y
        } else if let p = x.parentId, var k = tree.kids[p], let j = k.lastIndex(where: { $0.id == x.id }) {
            k[j] = x
            tree.kids[p] = k
        }
    }
    /// "Script ran N tool calls": tap to show the calls, indented under the script.
    @ViewBuilder private func scriptCalls(_ id: String, _ kids: [WItem]) -> some View {
        let open = openScripts.contains(id) || kids.contains { $0.status == "started" }
        let failed = kids.filter(\.failed).count
        Button {
            withAnimation(.snappy(duration: 0.2)) {
                if openScripts.contains(id) { openScripts.remove(id) } else { openScripts.insert(id) }
            }
        } label: {
            HStack(alignment: .firstTextBaseline, spacing: 6) {
                Circle()
                    .fill(failed > 0 ? Tok.err : Tok.muted)
                    .frame(width: failed > 0 ? 4 : 3, height: failed > 0 ? 4 : 3)
                    .alignmentGuide(.firstTextBaseline) { $0.height / 2 + (isCompact ? compactDotBaseline : 3.5) }
                (Text("Script ran \(kids.count) \(kids.count == 1 ? "tool call" : "tool calls")").foregroundStyle(Tok.muted)
                    + Text(failed > 0 ? " · \(failed) failed" : "").foregroundStyle(Tok.err))
                    .font(Typo.ui(sizeClass, compact: 14.5, regular: 13))
                    .fixedSize(horizontal: false, vertical: true)
                Image(systemName: open ? "chevron.down" : "chevron.right")
                    .font(.caption2)
                    .foregroundStyle(Tok.muted)
            }
            .padding(.vertical, 4)
            .frame(minHeight: isCompact ? 44 : 36)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityValue(open ? "Expanded" : "Collapsed")
        .padding(.leading, 12)
        if open {
            VStack(alignment: .leading, spacing: 4) {
                ForEach(kids) { k in
                    ChatItemView(item: k, expanded: expanded.contains(k.id), agent: agent, selecting: false, selected: false) {
                        withAnimation(.snappy(duration: 0.2)) {
                            if expanded.contains(k.id) { expanded.remove(k.id) } else { expanded.insert(k.id) }
                        }
                    } onSelect: {}
                }
            }
            .padding(.leading, 12)
            .overlay(alignment: .leading) { Rectangle().fill(Tok.line).frame(width: 1) }
            .padding(.leading, 6)
        }
    }

    private var linked: LinkedAgents {
        .build(store: store, thread: thread, sessionID: drivenID == nil ? sessionID : nil, kids: kids,
               drivenChildren: driven?.children ?? [], drivenParent: driven?.parentId)
    }

    var body: some View {
        Group {
            if let target {
                chat(target)
            } else {
                ContentUnavailableView {
                    Label("No session to show", systemImage: "rectangle.on.rectangle.slash")
                } description: {
                    Text("This thread has no session the daemon can read.")
                }
            }
        }
        .background(Tok.canvas)
        .navigationTitle(title)
        .navigationBarTitleDisplayMode(.inline)
        .navigationBarBackButtonHidden(selecting)
        .toolbar {
            if selecting {
                ToolbarItem(placement: .topBarLeading) {
                    Button("Cancel") { withAnimation(.snappy) { selecting = false; selected = [] } }
                }
                ToolbarItem(placement: .principal) {
                    Text(selected.isEmpty ? "Select Messages" : "\(selected.count) Selected").font(.headline)
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button(selected.count == userIDs.count ? "None" : "All") {
                        selected = selected.count == userIDs.count ? [] : Set(userIDs)
                    }
                }
            } else {
                ToolbarItem(placement: .principal) {
                    Button { showDetails = true } label: { titleView }
                        .buttonStyle(.plain)
                        .accessibilityHint("Opens the thread details and actions")
                        .background { threadMenu.accessibilityHidden(true) }
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Menu {
                        Picker("Reading Mode", selection: Binding(
                            get: { readerMode },
                            set: { setReaderMode($0) }
                        )) {
                            ForEach(ReaderMode.allCases) { mode in
                                Label(mode.label, systemImage: mode.icon).tag(mode)
                            }
                        }
                    } label: {
                        Image(systemName: readerMode.icon)
                            .foregroundStyle(readerMode == .calm ? Tok.fg2 : Tok.accent)
                    }
                    .accessibilityLabel("Reading Mode: \(readerMode.label)")
                }
            }
        }
        .toolbarBackground(Tok.canvas, for: .navigationBar)
        .toolbar(.hidden, for: .tabBar)
        .toolbar(chromeHidden ? .hidden : .visible, for: .navigationBar)
        .statusBarHidden(fullscreen)
        .overlay(alignment: .top) { if fullscreen && !focusReader { exitStrip } }
        .environment(\.focusReader, focusReader)
        .environment(\.readerMode, readerMode)
        .sheet(isPresented: $showScreen) { if let sid = sessionID { TerminalScreen(sessionID: sid) } }
        .sheet(isPresented: $showHistory) {
            if let sid = sessionID {
                CommandHistorySheet(sessionID: sid, run: canRunBash ? { cmd in await runBash(sid, cmd) } : nil)
                    .presentationDetents([.medium, .large])
                    .amSheet()
            }
        }
        .navigationDestination(isPresented: $showDetails) {
            ThreadDetailsSheet(thread: thread, session: session, sessionID: sessionID, edited: editedFiles,
                               linkedCount: linked.count, actions: threadActions, pushed: true) { openLinkedPage() }
        }
        .sheet(isPresented: $showLinked, onDismiss: flushPendingClaudeChild) {
            LinkedAgentsSheet(thread: thread, sessionID: drivenID == nil ? sessionID : nil,
                              drivenChildren: driven?.children ?? [], drivenParent: driven?.parentId, kids: kids) { id in
                store.workspacePath.append(store.resolveThreadID(id))
            } onOpenPage: { openLinkedPage() }
            .environment(\.openURL, OpenURLAction { handleSubagentURL($0, beforeThread: { showLinked = false }, beforeChild: { showLinked = false }) })
            .presentationDetents([.medium, .large])
            .amSheet()
        }
        .sheet(isPresented: $showThreadSearch) {
            ThreadSearchSheet(api: api, threadID: threadID, query: findText.trimmingCharacters(in: .whitespaces)) { sid, ts in
                showThreadSearch = false
                jump = SearchJump(session: sid, ts: ts)
            }
                .presentationDetents([.medium, .large])
                .amSheet()
        }
        .sheet(isPresented: $showWave5Tools) {
            Wave5ToolsSheet(
                api: api,
                agent: agent,
                threadID: threadID,
                sessionID: sessionID,
                drivenID: drivenID,
                cwd: session?.cwd ?? thread?.cwd ?? "",
                currentTitle: title,
                hasPendingApproval: !asks.isEmpty,
                onChanged: { Task { await store.loadThreads() } }
            )
            .presentationDetents([.medium, .large])
            .amSheet()
        }
        .sheet(isPresented: $showContinueIn) {
            ContinueInSheet(
                api: api,
                sourceID: drivenID ?? sessionID ?? threadID,
                capTargetID: drivenID ?? sessionID ?? threadID,
                currentAgent: agentKey(agent),
                initialCwd: driven?.cwd ?? session?.cwd ?? thread?.cwd ?? "",
                onContinued: { newID in
                    Task { await store.loadThreads() }
                    if let newID {
                        let resolved = store.resolveThreadID(newID)
                        if store.workspacePath.last != resolved { store.workspacePath.append(resolved) }
                    }
                }
            )
            .presentationDetents([.medium, .large])
            .amSheet()
        }
        .sheet(item: $openedClaudeChild) { child in
            if let sid = sessionID {
                NavigationStack {
                    SubagentTranscriptView(api: api, sessionID: sid, child: child)
                        .toolbar { ToolbarItem(placement: .confirmationAction) { Button("Done") { openedClaudeChild = nil } } }
                }
                .environment(\.openURL, OpenURLAction { handleSubagentURL($0, beforeThread: { openedClaudeChild = nil }) })
                .presentationDetents([.medium, .large])
                .amSheet()
            }
        }
        .environment(\.openURL, OpenURLAction { handleSubagentURL($0) })
        .task(id: sessionID) { await kidsLoop() }
        .modifier(ViewingReport(api: .shared, ids: [threadID, sessionID].compactMap { $0 }.map { api.pushKey($0) }, local: true))
        #if DEBUG
        .onAppear {
            let s = DebugRoute.screen ?? ""
            if DebugRoute.wantsDetails { showDetails = true }
            if s.hasPrefix("linked:") { showLinked = true }
            if s.hasPrefix("history:") { showHistory = true }
            if s.hasPrefix("fullscreen:") { Task { try? await Task.sleep(nanoseconds: 1_500_000_000); setFullscreen(true) } }
            if s.hasPrefix("select:") {
                selecting = true
                Task { try? await Task.sleep(nanoseconds: 800_000_000); selected = Set(userIDs.prefix(1)) }
            }
        }
        #endif
    }

    private func handleSubagentURL(_ url: URL, beforeThread: (() -> Void)? = nil, beforeChild: (() -> Void)? = nil) -> OpenURLAction.Result {
        guard let targetID = MDParser.subagentTarget(from: url) else { return .systemAction }
        let seq = store.nextSubagentNavSeq()
        Task {
            guard let dest = await store.resolveSubagentTarget(targetID, preferredAgent: agent, kids: kids, peer: peer, api: api) else {
                if store.isLatestSubagentNavSeq(seq) {
                    ToastCenter.shared.show("Subagent not found", icon: "exclamationmark.circle")
                }
                return
            }
            guard store.isLatestSubagentNavSeq(seq) else { return }
            switch dest {
            case .thread(let tid):
                pendingClaudeChild = nil
                beforeThread?()
                if store.workspacePath.last != tid { store.workspacePath.append(tid) }
            case .claudeChild(let child):
                if let beforeChild {
                    pendingClaudeChild = child
                    beforeChild()
                } else {
                    openedClaudeChild = child
                }
            }
        }
        return .handled
    }

    private func flushPendingClaudeChild() {
        guard let next = pendingClaudeChild else { return }
        pendingClaudeChild = nil
        openedClaudeChild = next
    }

    private var runningBg: [BgRun] {
        #if DEBUG
        if DebugRoute.sample { return DebugRoute.sampleBg() }
        #endif
        return session?.bgRunning ?? []
    }

    private var userIDs: [String] { sorted.filter { $0.kind == "user" }.map(\.id) }
    private var cursorCliChat: Bool {
        session?.isCursorCliChat == true
    }
    private var canRunBash: Bool { drivenID == nil && ["claude", "codex"].contains(agentKey(agent)) }
    private var canTerminalTools: Bool { canRunBash || (drivenID == nil && cursorCliChat) }

    private func runBash(_ sid: String, _ cmd: String) async {
        do {
            _ = try await api.cliSend(sid, text: "!" + cmd, attachments: [])
            ToastCenter.shared.show("Sent to the terminal")
        } catch {
            ToastCenter.shared.show(error.localizedDescription, icon: "exclamationmark.triangle.fill")
        }
    }

    private func setFullscreen(_ on: Bool) {
        withAnimation(.snappy) { store.chatFullscreen = on }
    }

    private func setReaderMode(_ next: ReaderMode) {
        withAnimation(.snappy) {
            let current = readerMode
            if next == .focus {
                if current != .focus { readerPrevModeRaw = current.rawValue }
                readerModeRaw = ReaderMode.focus.rawValue
                focusAnswerIndex = max(agentAnswerIDs.count - 1, 0)
            } else {
                readerModeRaw = next.rawValue
                readerPrevModeRaw = next.rawValue
                showCompactScrubber = false
            }
        }
    }

    private func exitFocusReader() {
        setReaderMode(readerPrevMode)
    }

    private func toggleFocusReader() {
        if focusReader { exitFocusReader() } else { setReaderMode(.focus) }
    }

    private var agentAnswerIDs: [String] {
        scriptTree.top.filter { $0.kind == "agent" && !$0.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }.map(\.id)
    }

    private func focusExitStrip(proxy: ScrollViewProxy) -> some View {
        let answers = agentAnswerIDs
        let hasScrubber = scrubberTurns.count >= 2
        let clamped = answers.isEmpty ? 0 : min(max(focusAnswerIndex, 0), answers.count - 1)
        let btnH: CGFloat = isCompact ? 44 : 36
        let navW: CGFloat = isCompact ? 44 : 34
        return HStack(spacing: 8) {
            Button { exitFocusReader() } label: {
                Label("Exit Focus", systemImage: "book.closed")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(Tok.fg)
                    .padding(.horizontal, 14).frame(height: btnH)
                    .background(.regularMaterial, in: Capsule())
                    .overlay(Capsule().stroke(Tok.line2, lineWidth: 0.75))
            }
            .buttonStyle(.plain)
            .accessibilityLabel("Exit Focus Reader")
            if answers.count > 1 {
                HStack(spacing: 2) {
                    Button {
                        let next = max(clamped - 1, 0)
                        focusAnswerIndex = next
                        withAnimation(.snappy) { proxy.scrollTo(answers[next], anchor: .top) }
                    } label: {
                        Image(systemName: "chevron.up")
                            .font(.footnote.weight(.semibold))
                            .frame(width: navW, height: btnH)
                            .contentShape(Rectangle())
                    }
                    .disabled(clamped == 0)
                    .accessibilityLabel("Previous answer")
                    Text("\(clamped + 1)/\(answers.count)")
                        .font(.caption.monospacedDigit())
                        .foregroundStyle(Tok.muted)
                        .padding(.horizontal, 2)
                    Button {
                        let next = min(clamped + 1, answers.count - 1)
                        focusAnswerIndex = next
                        withAnimation(.snappy) { proxy.scrollTo(answers[next], anchor: .top) }
                    } label: {
                        Image(systemName: "chevron.down")
                            .font(.footnote.weight(.semibold))
                            .frame(width: navW, height: btnH)
                            .contentShape(Rectangle())
                    }
                    .disabled(clamped >= answers.count - 1)
                    .accessibilityLabel("Next answer")
                }
                .foregroundStyle(Tok.fg2)
                .padding(.horizontal, 6)
                .background(.regularMaterial, in: Capsule())
                .overlay(Capsule().stroke(Tok.line2, lineWidth: 0.75))
            }
            if hasScrubber {
                Button {
                    withAnimation(.snappy) { showCompactScrubber.toggle() }
                } label: {
                    Image(systemName: showCompactScrubber ? "xmark" : "slider.vertical.3")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(showCompactScrubber ? Tok.accent : Tok.fg2)
                        .frame(width: navW, height: btnH)
                        .background(.regularMaterial, in: Circle())
                        .overlay(Circle().stroke(showCompactScrubber ? Tok.accent.opacity(0.6) : Tok.line2, lineWidth: 0.75))
                }
                .buttonStyle(.plain)
                .accessibilityLabel(showCompactScrubber ? "Hide turn scrubber" : "Show turn scrubber")
            }
        }
        .padding(.top, 8)
        .frame(maxWidth: .infinity)
        .transition(.move(edge: .top).combined(with: .opacity))
    }

    /// In full screen: a tap on the top edge or the pill brings the bars back.
    private var exitStrip: some View {
        ZStack(alignment: .top) {
            Color.clear.frame(height: 28).contentShape(Rectangle())
                .onTapGesture { setFullscreen(false) }
                .ignoresSafeArea(edges: .top)
            Button { setFullscreen(false) } label: {
                Label("Show controls", systemImage: "chevron.down")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(Tok.fg2)
                    .padding(.horizontal, 12).frame(height: 32)
                    .background(.regularMaterial, in: Capsule())
                    .overlay(Capsule().stroke(Tok.line, lineWidth: 0.5))
            }
            .buttonStyle(.plain)
            .padding(.top, 4)
            .accessibilityLabel("Exit full screen")
        }
        .frame(maxWidth: .infinity)
        .transition(.move(edge: .top).combined(with: .opacity))
    }

    /// The selected prompts, with the replies up to the next prompt when asked, as one Markdown document.
    private var exportMarkdown: String {
        var out = ["# \(title)", ""]
        var take = false
        for it in sorted {
            if it.kind == "user" {
                take = selected.contains(it.id)
                if take { out += ["## You", "", FileNote.split(it.text).text, ""] }
                continue
            }
            guard take, includeReplies else { continue }
            if it.kind == "agent", !it.text.isEmpty { out += ["## \(agentName(agent))", "", it.text, ""] }
            if it.kind == "command", let c = (it.command?.isEmpty == false ? it.command : it.text), !c.isEmpty {
                out += ["```", "$ " + c, "```", ""]
            }
        }
        return out.joined(separator: "\n").trimmingCharacters(in: .whitespacesAndNewlines) + "\n"
    }

    private var selectBar: some View {
        VStack(spacing: 8) {
            Toggle("Include replies", isOn: $includeReplies).font(.subheadline).tint(Tok.accent)
            HStack(spacing: 8) {
                Button { copyToPasteboard(SlackFormat.toSlack(exportMarkdown), label: "Copied for Slack") } label: {
                    Label("Copy for Slack", systemImage: "number.square").frame(maxWidth: .infinity)
                }
                .buttonStyle(.am(.normal, big: true, full: true))
                Button { Share.markdownFile(exportMarkdown, name: title) } label: {
                    Label("Share .md", systemImage: "square.and.arrow.up").frame(maxWidth: .infinity)
                }
                .buttonStyle(.am(.pri, big: true, full: true))
            }
            .disabled(selected.isEmpty)
        }
        .padding(.horizontal, 16).padding(.top, 10).padding(.bottom, 8)
        .background {
            Rectangle().fill(.bar).overlay(alignment: .top) { Rectangle().fill(Tok.line).frame(height: 0.5) }
                .ignoresSafeArea(edges: .bottom)
        }
    }

    private func openLinkedPage() {
        store.workspacePath.append(LinkedAgentsPage.route(threadID))
    }

    /// Files the session edited, with summed line counts (filesOf in Side.tsx).
    private var editedFiles: [WFile] {
        var order: [String] = []
        var m: [String: WFile] = [:]
        for it in sorted where it.kind == "fileChange" && it.status != "declined" && it.status != "failed" {
            for f in it.files ?? [] {
                if var was = m[f.path] {
                    was.add += f.add
                    was.del += f.del
                    if was.kind != "add" { was.kind = f.kind }
                    m[f.path] = was
                } else {
                    order.append(f.path)
                    m[f.path] = f
                }
            }
        }
        return order.compactMap { m[$0] }
    }

    /// One trailing control for linked agents and details, so the title keeps its width; the badge counts linked agents.
    /// Items whose text holds the search words, oldest first; the newest is shown first.
    // Kept in state: the body, the bar and FindFollow all read it, and a long chat makes each scan slow.
    private var findHits: [String] { findHitIDs }
    @discardableResult func refreshFind() -> Int {
        let h = scanFind()
        if h != findHitIDs { findHitIDs = h }
        return h.count
    }

    private func itemMatchesQuery(_ it: WItem, query q: String) -> Bool {
        if it.text.range(of: q, options: [.caseInsensitive, .diacriticInsensitive]) != nil { return true }
        if let cmd = it.command, cmd.range(of: q, options: [.caseInsensitive, .diacriticInsensitive]) != nil { return true }
        if let out = it.output, out.range(of: q, options: [.caseInsensitive, .diacriticInsensitive]) != nil { return true }
        if let files = it.files, files.contains(where: { $0.path.range(of: q, options: [.caseInsensitive, .diacriticInsensitive]) != nil }) { return true }
        if let atts = it.attachments, atts.contains(where: { ($0.name ?? "").range(of: q, options: [.caseInsensitive, .diacriticInsensitive]) != nil }) { return true }
        return false
    }

    private func scanFind() -> [String] {
        let q = findText.trimmingCharacters(in: .whitespaces)
        guard finding, q.count >= 2 else { return [] }
        return scriptTree.top.filter { it in
            if itemMatchesQuery(it, query: q) { return true }
            if let kids = scriptTree.kids[it.id], kids.contains(where: { itemMatchesQuery($0, query: q) }) { return true }
            return false
        }.map(\.id)
    }

    var lastLen: Int { sorted.last.map { $0.text.count + ($0.output?.count ?? 0) } ?? 0 }
    /// Includes first ID, total count, last ID and last text length so paging older items always refreshes search.
    var searchCacheKey: String {
        "\(sorted.first?.id ?? "")|\(sorted.count)|\(sorted.last?.id ?? "")|\(lastLen)"
    }

    private func revealNestedMatchIfNeeded(_ id: String) {
        let q = findText.trimmingCharacters(in: .whitespaces)
        guard q.count >= 2, let kids = scriptTree.kids[id], kids.contains(where: { itemMatchesQuery($0, query: q) }) else { return }
        openScripts.insert(id)
    }

    func onFindText(_ proxy: ScrollViewProxy) {
        let h = scanFind()
        findHitIDs = h
        findAt = max(h.count - 1, 0)
        if let id = h.last {
            revealNestedMatchIfNeeded(id)
            withAnimation { proxy.scrollTo(id, anchor: .center) }
        }
    }
    func clampFind(_ n: Int) { if findAt >= n { findAt = max(n - 1, 0) } }
    func follow(_ proxy: ScrollViewProxy) {
        guard Date() >= scrubUntil else { return }
        if atBottom || Date().timeIntervalSince(bottomLeftAt) < 0.5 { proxy.scrollTo("bottom", anchor: .bottom) }
    }
    var findState: (on: Bool, text: String, at: Int, hits: Int) { (finding, findText, findAt, findHits.count) }
    var findBarView: some View { findBar }
    var chatAPI: APIClient { api }

    func jump(_ proxy: ScrollViewProxy) {
        guard findHits.indices.contains(findAt) else { return }
        let id = findHits[findAt]
        revealNestedMatchIfNeeded(id)
        withAnimation { proxy.scrollTo(id, anchor: .center) }
        AccessibilityNotification.Announcement("Match \(findAt + 1) of \(findHits.count)").post()
    }

    private var findBar: some View {
        let hits = findHits
        // At the accessibility text sizes the field gets its own row, so it does not shrink to a few letters.
        let layout = typeSize.isAccessibilitySize ? AnyLayout(VStackLayout(alignment: .leading, spacing: 8)) : AnyLayout(HStackLayout(spacing: 10))
        return layout {
            HStack(spacing: 6) {
                Image(systemName: "magnifyingglass").foregroundStyle(Tok.muted)
                TextField("Find in this chat", text: $findText)
                    .focused($findFocus)
                    .onAppear { findFocus = true }
                    .textInputAutocapitalization(.never).autocorrectionDisabled()
                    .submitLabel(.search)
                    .onSubmit { if !hits.isEmpty { findAt = (findAt - 1 + hits.count) % hits.count } }
            }
            .padding(.horizontal, 10).frame(minHeight: 36)
            .background(Tok.panel2, in: RoundedRectangle(cornerRadius: 8))
            HStack(spacing: 10) {
            Text(hits.isEmpty ? (findText.count >= 2 ? "0" : "") : "\(findAt + 1)/\(hits.count)")
                .font(.footnote.monospacedDigit()).foregroundStyle(Tok.muted)
            Button { findAt = (findAt - 1 + hits.count) % max(hits.count, 1) } label: { Image(systemName: "chevron.up").frame(width: 36, height: 44).contentShape(Rectangle()) }
                .disabled(hits.count < 2).accessibilityLabel("Earlier match")
            Button { findAt = (findAt + 1) % max(hits.count, 1) } label: { Image(systemName: "chevron.down").frame(width: 36, height: 44).contentShape(Rectangle()) }
                .disabled(hits.count < 2).accessibilityLabel("Later match")
            Button { showThreadSearch = true } label: { Image(systemName: "text.magnifyingglass").frame(width: 36, height: 44).contentShape(Rectangle()) }
                .disabled(findText.trimmingCharacters(in: .whitespaces).count < 2)
                .accessibilityLabel("Search every session of this thread")
            Button("Done") { withAnimation(.snappy) { finding = false; findText = ""; findAt = 0 } }
            }
        }
        .padding(.horizontal, 12).padding(.vertical, 8)
        .background(Tok.panel)
        .overlay(alignment: .bottom) { Divider() }
    }

    /// The thread's actions, listed in the details sheet that opens from the title.
    private var threadActions: [ThreadAction] {
        let n = linked.count
        var a: [ThreadAction] = [
            ThreadAction(title: focusReader ? "Exit Focus (\(readerPrevMode.label))" : "Focus Reader", icon: focusReader ? "book.closed" : "book.fill") { toggleFocusReader() },
            ThreadAction(title: readerMode == .calm ? "Switch to Technical Mode" : "Switch to Calm Mode", icon: readerMode == .calm ? "terminal" : "text.book.closed") {
                setReaderMode(readerMode == .calm ? .technical : .calm)
            },
            ThreadAction(title: "Read Full Screen", icon: "arrow.up.left.and.arrow.down.right") { setFullscreen(true) },
            ThreadAction(title: "Find in Chat", icon: "magnifyingglass") { withAnimation(.snappy) { finding = true } },
            ThreadAction(title: "Select Messages", icon: "checkmark.circle") { withAnimation(.snappy) { selecting = true; selected = [] } },
            ThreadAction(title: n == 0 ? "Linked Agents" : "Linked Agents (\(n))", icon: "point.3.connected.trianglepath.dotted") { showLinked = true },
        ]
        if sessionID != nil, canTerminalTools, peer == nil {
            a.append(ThreadAction(title: "Command History", icon: "clock.arrow.circlepath") { showHistory = true })
            a.append(ThreadAction(title: "Terminal Screen", icon: "terminal") { showScreen = true })
        }
        if peer == nil {
            let ak = agentKey(agent)
            if ak == "claude" {
                a.append(ThreadAction(title: "Open in Claude Desktop", icon: "macwindow") {
                    Task { await openClaudeDesktop() }
                })
                a.append(ThreadAction(title: "Claude Native Tools", icon: "bolt.horizontal") { showWave5Tools = true })
            } else if ak == "codex" {
                a.append(ThreadAction(title: "Codex Native Controls", icon: "link.circle") { showWave5Tools = true })
            } else if ak == "cursor" {
                a.append(ThreadAction(title: "Cursor Daemon & Controls", icon: "cpu") { showWave5Tools = true })
            } else if ak == "opencode" {
                a.append(ThreadAction(title: "OpenCode Tools", icon: "wrench.and.screwdriver") { showWave5Tools = true })
            } else if ak == "pi" {
                a.append(ThreadAction(title: "Pi Controls", icon: "slider.horizontal.3") { showWave5Tools = true })
            }
        }
        if peer == nil, drivenID != nil || sessionID != nil {
            a.append(ThreadAction(title: "Continue in...", icon: "arrow.triangle.branch") { showContinueIn = true })
        }
        if peer == nil, drivenID != nil || session != nil {
            a.append(ThreadAction(title: "Rename", icon: "pencil") { renameText = title; renaming = true })
        }
        if drivenID != nil, driven?.status != "closed", peer == nil {
            a.append(ThreadAction(title: "Close Thread", icon: "xmark.circle", destructive: true) { confirmClose = true })
        }
        if let sid = sessionID, canTerminalTools, peer == nil {
            if sessionLive {
                a.append(ThreadAction(title: "End Session", icon: "stop.circle", destructive: true) { confirmEnd = true })
            } else {
                a.append(ThreadAction(title: "Resume in Terminal", icon: "play.circle") { Task { await resume(sid) } })
            }
        }
        return a
    }

    private var threadMenu: some View {
        // The actions moved into the details sheet; this view only hosts their alert and dialog.
        Color.clear.frame(width: 1, height: 1)
        .alert("Rename", isPresented: $renaming) {
            TextField("Title", text: $renameText)
            Button("Cancel", role: .cancel) {}
            Button("Save") { Task { await rename() } }
        }
        .confirmationDialog("End this session?", isPresented: $confirmEnd, titleVisibility: .visible) {
            Button("End Session", role: .destructive) { if let sid = sessionID { Task { await end(sid) } } }
        } message: {
            Text("This stops the current turn and exits the agent. You can resume it later.")
        }
        .confirmationDialog("Close this thread?", isPresented: $confirmClose, titleVisibility: .visible) {
            Button("Close Thread", role: .destructive) { if let d = drivenID { Task { await closeDriven(d) } } }
        } message: {
            Text("Closing stops further messages to this driven thread.")
        }
    }

    private func openClaudeDesktop() async {
        let folder = session?.cwd ?? thread?.cwd ?? ""
        let spec = buildClaudeDeepLink(sessionId: sessionID, folder: folder, needsInput: !asks.isEmpty)
        do {
            let r = try await api.claudeDeeplink(
                kind: spec.kind,
                sessionId: spec.sessionId,
                folder: spec.folder,
                open: true
            )
            ToastCenter.shared.show(r.opened == true ? "Opened in Claude Desktop" : "Prepared Claude Desktop link", icon: "macwindow")
        } catch {
            ToastCenter.shared.show("Claude Desktop: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func closeDriven(_ id: String) async {
        do {
            try await api.drivenClose(id)
            ToastCenter.shared.show("Thread closed", icon: "xmark.circle")
            await store.loadThreads()
        } catch {
            ToastCenter.shared.show("Could not close: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func allowSpendOnce(_ id: String) async {
        allowOnceBusy = true
        defer { allowOnceBusy = false }
        do {
            try await api.drivenAllowOnce(id)
            spendBlock = nil
            ToastCenter.shared.show("One more turn allowed", icon: "checkmark.circle.fill")
        } catch {
            ToastCenter.shared.show("Could not allow turn: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func end(_ sid: String) async {
        do {
            let ended = try await api.endSession(sid)
            ToastCenter.shared.show(ended ? "Session ended" : "Exit sent; check the terminal", icon: ended ? "stop.circle" : "exclamationmark.circle")
        } catch { ToastCenter.shared.show("Could not end: \(error.localizedDescription)", icon: "xmark.octagon") }
        await store.loadThreads()
    }

    private func rename() async {
        let t = renameText.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !t.isEmpty, t != title else { return }
        let was = renamed
        renamed = t
        do {
            if let d = drivenID { try await api.drivenRename(d, title: t) } else if let sid = session?.id { try await api.sessionRename(sid, title: t) }
            await store.loadThreads()
        } catch {
            renamed = was
            ToastCenter.shared.show("Could not rename: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func resume(_ sid: String) async {
        let key = "chat:" + api.pushKey(threadID)
        let draft = DraftStore.shared.get(key)
        let prompt = draft?.text.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let files = draft?.attachments.map(\.id) ?? []
        do {
            try await api.resumeSession(sid, prompt: prompt, attachments: files)
            if !prompt.isEmpty || !files.isEmpty { DraftStore.shared.clear(key) }
            ToastCenter.shared.show("Resumed in a terminal", icon: "play.circle")
        } catch { ToastCenter.shared.show("Could not resume: \(error.localizedDescription)", icon: "xmark.octagon") }
        await store.loadThreads()
    }

    private func resumeCursorStopped(_ it: NeedsYouItem, _ sid: String) async {
        stoppedBusy.insert(it.key); defer { stoppedBusy.remove(it.key) }
        do {
            let already = try await api.cursorResume(sid, key: it.promptKey)
            stoppedErrors.removeValue(forKey: it.key)
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
            ToastCenter.shared.show(already ? "Already running in Cursor" : "Resumed in Cursor", icon: "play.circle.fill")
            NotificationCenter.default.post(name: .cursorChatUpdated, object: nil, userInfo: ["key": sid])
            await store.loadNeedsYou()
        } catch let e as APIError where e.status == 409 {
            stoppedErrors.removeValue(forKey: it.key)
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
            ToastCenter.shared.show("Already resolved", icon: "checkmark.circle")
            NotificationCenter.default.post(name: .cursorChatUpdated, object: nil, userInfo: ["key": sid])
            await store.loadNeedsYou()
        } catch {
            stoppedErrors[it.key] = error.localizedDescription
            await store.restoreNeedsYou(key: it.key, promptKey: it.promptKey)
        }
    }

    private func dismissCursorStopped(_ it: NeedsYouItem, _ sid: String) async {
        stoppedBusy.insert(it.key); defer { stoppedBusy.remove(it.key) }
        do {
            try await api.cursorDismissStop(sid)
            stoppedErrors.removeValue(forKey: it.key)
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
            NotificationCenter.default.post(name: .cursorChatUpdated, object: nil, userInfo: ["key": sid])
            await store.loadNeedsYou()
        } catch {
            stoppedErrors[it.key] = error.localizedDescription
            await store.restoreNeedsYou(key: it.key, promptKey: it.promptKey)
        }
    }

    /// Two-line title: thread name, then a status dot with the agent and repo.
    /// Ms of the last thing the agent wrote; a working agent silent for minutes may be stuck.
    private var lastActive: Int64 { session?.lastActivityAt ?? thread?.lastAt ?? 0 }

    private var titleView: some View {
        TimelineView(.periodic(from: .now, by: 30)) { tl in titleBody(now: tl.date) }
            .frame(maxWidth: 300)
            .contentShape(Rectangle())
            .accessibilityElement(children: .combine)
    }

    private func titleBody(now: Date) -> some View {
        let quietMin = running && lastActive > 0 ? Int((now.timeIntervalSince1970 * 1000 - Double(lastActive)) / 60_000) : 0
        let work = quietMin >= 2 ? "Working · quiet \(quietMin) m" : "Working"
        let hasRunningKids = drivenID == nil && kids.contains { $0.status == "running" && $0.endedAt == nil }
        let status: (String, Color)? = (!asks.isEmpty || !sessionPrompts.isEmpty || !cursorStoppedItems.isEmpty) ? ("Needs you", Tok.need) : running ? (work, quietMin >= 2 ? Tok.need : Tok.run) : hasRunningKids ? ("Working", Tok.run) : nil
        return VStack(spacing: 1) {
            HStack(spacing: 4) {
                Text(title).font(.headline).foregroundStyle(Tok.fg).lineLimit(1).minimumScaleFactor(0.85)
                Image(systemName: "chevron.right").font(.caption2.weight(.semibold)).foregroundStyle(Tok.muted)
            }
            HStack(spacing: 5) {
                if let status {
                    StatusDot(color: status.1, size: 7)
                    Text(status.0).foregroundStyle(status.1)
                    Text("·")
                }
                AgentGlyph(agent: agent, size: 11)
                Text(thread?.repoName ?? session?.project ?? ((driven?.cwd ?? "") as NSString).lastPathComponent).lineLimit(1)
                if let p = thread?.profile, !p.isEmpty {
                    Text(p).font(.caption2.weight(.semibold)).lineLimit(1)
                        .padding(.horizontal, 5).padding(.vertical, 1)
                        .foregroundStyle(Tok.fg2)
                        .overlay(RoundedRectangle(cornerRadius: Radius.chip).stroke(Tok.muted.opacity(0.6), lineWidth: 1))
                        .layoutPriority(1)
                        .accessibilityLabel("Claude login \(p)")
                }
            }
            .font(.caption.weight(.medium))
            .foregroundStyle(Tok.muted)
        }
    }

    private enum ChatDisplayRow: Identifiable {
        case item(WItem)
        case stepGroup(id: String, items: [WItem])

        var id: String {
            switch self {
            case .item(let it): return it.id
            case .stepGroup(let id, _): return id
            }
        }
    }

    private static func isStepKind(_ kind: String) -> Bool {
        kind != "user" && kind != "agent" && kind != "error" && kind != "plan"
    }

    private static func isItemRunning(_ it: WItem) -> Bool {
        ["started", "running", "inProgress"].contains(it.status)
    }

    private func buildDisplayRows(_ top: [WItem]) -> [ChatDisplayRow] {
        var rows: [ChatDisplayRow] = []
        var buf: [WItem] = []
        let minFold = focusReader ? 1 : 2
        func flush() {
            guard !buf.isEmpty else { return }
            if buf.count >= minFold {
                rows.append(.stepGroup(id: "grp:\(buf[0].id)", items: buf))
            } else {
                for x in buf { rows.append(.item(x)) }
            }
            buf.removeAll(keepingCapacity: true)
        }
        for it in top {
            if Self.isStepKind(it.kind) {
                buf.append(it)
            } else {
                flush()
                rows.append(.item(it))
            }
        }
        flush()
        return rows
    }

    @ViewBuilder private func chatItemsStack(_ target: ChatTarget) -> some View {
        let rowSpacing: CGFloat = switch readerMode {
        case .technical: isCompact ? 8 : 6
        case .calm: isCompact ? 14 : 11
        case .focus: isCompact ? 16 : 12
        }
        let maxColWidth: CGFloat = isCompact ? .infinity : (readerMode == .technical ? 760 : 680)
        LazyVStack(alignment: .leading, spacing: rowSpacing) {
            Color.clear.frame(height: focusReader ? 48 : 1).id("top")
                .onAppear { atTop = true }
                .onDisappear { atTop = false }
            if earlier != nil, let sid = earlierSID(target) {
                Button {
                    Task { await loadEarlier(sid) }
                } label: {
                    HStack(spacing: 6) {
                        if earlierBusy { ProgressView().controlSize(.small) } else { Image(systemName: "arrow.up.circle") }
                        Text("Load earlier turns")
                    }
                    .font(.subheadline.weight(.medium))
                    .frame(minHeight: 44)
                }
                .buttonStyle(.borderless)
                .tint(Tok.fg2)
                .frame(maxWidth: .infinity)
                .disabled(earlierBusy)
            }
            if let hostID {
                HostWaitCard(hostID: hostID)
            } else if !loaded {
                HStack(spacing: 8) {
                    ProgressView()
                    Text(feedError ?? "Loading the transcript").font(.subheadline).foregroundStyle(Tok.muted)
                }
                .frame(maxWidth: .infinity).padding(.top, 60)
            } else if sorted.isEmpty && transcriptMissing && feedError == nil {
                Label("Transcript file not found on the Mac.", systemImage: "doc.questionmark")
                    .font(.subheadline).foregroundStyle(Tok.muted)
                    .frame(maxWidth: .infinity).padding(.top, 48)
            }
            chatItemRows
            chatFooterCards(target)
            Color.clear.frame(height: 1).id("bottom")
                .onAppear { atBottom = true }
                .onDisappear {
                    atBottom = false
                    if Date() >= scrubUntil { bottomLeftAt = Date() }
                }
        }
        .padding(.horizontal, 16)
        .padding(.vertical, isCompact ? 16 : 18)
        .frame(maxWidth: maxColWidth, alignment: .leading)
        .frame(maxWidth: .infinity, alignment: .center)
    }

    @ViewBuilder private func singleItemRow(_ it: WItem, tree: (top: [WItem], kids: [String: [WItem]]), curHit: String?) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            if it.id == newMark { NewLine() }
            ChatItemView(item: it, expanded: expanded.contains(it.id), agent: agent,
                         selecting: selecting, selected: selected.contains(it.id)) {
                withAnimation(.snappy(duration: 0.2)) {
                    if expanded.contains(it.id) { expanded.remove(it.id) } else { expanded.insert(it.id) }
                }
            } onSelect: {
                if selected.contains(it.id) { selected.remove(it.id) } else { selected.insert(it.id) }
            }
            if let kids = tree.kids[it.id] { scriptCalls(it.id, kids) }
        }
        .id(it.id)
        .overlay {
            if curHit == it.id {
                RoundedRectangle(cornerRadius: 8).stroke(Tok.accent, lineWidth: 2).padding(-4)
            }
        }
    }

    @ViewBuilder private func stepGroupRow(id: String, items group: [WItem], tree: (top: [WItem], kids: [String: [WItem]]), curHit: String?) -> some View {
        let hasHit = curHit != nil && group.contains { $0.id == curHit }
        let hasRunning = group.contains { Self.isItemRunning($0) }
        let open = openStepGroups.contains(id) || hasHit || (hasRunning && !focusReader)
        let failed = group.filter(\.failed).count
        let startMs = group.map(\.startedAt).filter { $0 > 0 }.min() ?? 0
        let endMs = group.compactMap { $0.endedAt ?? ($0.startedAt > 0 ? $0.startedAt : nil) }.max() ?? 0
        let spanMs = (startMs > 0 && endMs > startMs) ? (endMs - startMs) : 0
        let verb = hasRunning ? "Working" : "Worked"
        let spanText = (!hasRunning && spanMs >= 1000) ? " \(fmtDuration(spanMs))" : ""
        let countText = "\(group.count) \(group.count == 1 ? "step" : "steps")"
        VStack(alignment: .leading, spacing: 4) {
            if !open, let nm = newMark, group.contains(where: { $0.id == nm }) { NewLine() }
            Button {
                withAnimation(.snappy(duration: 0.2)) {
                    if openStepGroups.contains(id) { openStepGroups.remove(id) } else { openStepGroups.insert(id) }
                }
            } label: {
                HStack(spacing: 7) {
                    if hasRunning {
                        WorkingPulse(size: isCompact ? 6 : 5)
                    } else {
                        Circle()
                            .fill(failed > 0 ? Tok.err : Tok.muted)
                            .frame(width: 5, height: 5)
                    }
                    (Text("\(verb)\(spanText) · \(countText)").foregroundStyle(Tok.muted)
                        + Text(failed > 0 ? " · \(failed) failed" : "").foregroundStyle(Tok.err))
                        .font(Typo.ui(sizeClass, compact: 14.5, regular: 13, .medium))
                        .lineLimit(1)
                    Spacer(minLength: 4)
                    Image(systemName: "chevron.right")
                        .font(.caption2)
                        .foregroundStyle(Tok.muted)
                        .rotationEffect(.degrees(open ? 90 : 0))
                }
                .padding(.horizontal, 10)
                .frame(minHeight: isCompact ? 44 : 34)
                .background(Tok.panel2.opacity(0.6), in: RoundedRectangle(cornerRadius: Radius.row, style: .continuous))
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("\(verb)\(spanText), \(countText)" + (failed > 0 ? ", \(failed) failed" : ""))
            .accessibilityValue(open ? "Expanded" : "Collapsed")
            if open {
                VStack(alignment: .leading, spacing: 4) {
                    ForEach(group) { it in
                        singleItemRow(it, tree: tree, curHit: curHit)
                    }
                }
                .padding(.leading, 10)
                .overlay(alignment: .leading) { Rectangle().fill(Tok.line).frame(width: 1) }
                .padding(.leading, 4)
            }
        }
        .id(id)
    }

    @ViewBuilder private var chatItemRows: some View {
        let tree = scriptTree
        let rows = buildDisplayRows(tree.top)
        let firstID = rows.first?.id
        let curHit = finding && findHits.indices.contains(findAt) ? findHits[findAt] : nil
        // Extra top padding above each new user turn varies by reading density mode.
        let turnPad: CGFloat = switch readerMode {
        case .technical: isCompact ? 12 : 14
        case .calm: isCompact ? 22 : 26
        case .focus: isCompact ? 24 : 30
        }
        ForEach(rows) { row in
            switch row {
            case .item(let it):
                singleItemRow(it, tree: tree, curHit: curHit)
                    .padding(.top, it.kind == "user" && row.id != firstID ? turnPad : 0)
            case .stepGroup(let id, let group):
                stepGroupRow(id: id, items: group, tree: tree, curHit: curHit)
            }
        }
        ForEach(pending) { p in
            PendingBubble(msg: p).onTapGesture { withAnimation { pending.removeAll { $0.id == p.id } } }
                .accessibilityAddTraits(.isButton)
                .accessibilityHint("Hides this message until the transcript shows it")
        }
    }

    @ViewBuilder private func chatFooterCards(_ target: ChatTarget) -> some View {
        if running {
            HStack(spacing: 8) { WorkingPulse(size: isCompact ? 7 : 5); Text("Working").font(Typo.ui(sizeClass, compact: 15, regular: 13)) }
                .foregroundStyle(Tok.muted)
                .padding(.leading, 4)
                .accessibilityElement(children: .combine)
        }
        if let e = driven?.error, !e.isEmpty, driven?.status == "error" {
            InlineError(message: e).id("err:thread")
        }
        if let d = drivenID, thread?.handover == "terminal" {
            HStack(spacing: 8) {
                Image(systemName: "terminal").foregroundStyle(Tok.accent)
                Text("Continued in a terminal. A message here takes the session back.")
                    .font(.footnote).foregroundStyle(Tok.fg2)
                Spacer(minLength: 4)
                if let native = driven?.nativeId, !native.isEmpty {
                    let sid = "\(driven?.agent ?? agent):\(native)"
                    Button("Open") { store.openThread(store.resolveThreadID(sid)) }
                        .buttonStyle(.am(.ghost))
                }
            }
            .padding(10)
            .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Radius.row))
            .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
            .id("handover-\(d)")
        }
        if let d = drivenID, let b = spendBlock, driven?.status != "closed" {
            VStack(alignment: .leading, spacing: 8) {
                Label(b.scope == "day" ? "Today's spend limit is reached" : "This thread reached its spend limit",
                      systemImage: "exclamationmark.triangle.fill")
                    .font(.subheadline.weight(.semibold)).foregroundStyle(Tok.err)
                Text(String(format: "$%.2f of $%.2f spent. agent-monitor holds new turns.", b.spent, b.limit))
                    .font(.footnote).foregroundStyle(Tok.fg2)
                Button {
                    Task { await allowSpendOnce(d) }
                } label: {
                    Text(allowOnceBusy ? "Allowing…" : "Allow this thread once more")
                }
                .buttonStyle(.am(.pri, big: true, full: true))
                .disabled(allowOnceBusy)
            }
            .padding(12)
            .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Radius.card))
            .overlay(RoundedRectangle(cornerRadius: Radius.card).stroke(Tok.err.opacity(0.45), lineWidth: 1))
        }
        ForEach(asks) { a in
            HookApprovalCard(a: a, showHeader: false, fromTitle: approvalFromTitle(a))
                .id("ask:\(a.id)")
        }
        let visiblePrompts = asks.isEmpty
            ? sessionPrompts
            : sessionPrompts.filter {
                let pk = $0.promptKey ?? ""
                return pk.hasPrefix("cursor-wait:") || pk.hasPrefix("claude-wait:")
            }
        ForEach(visiblePrompts) { it in
            PromptNeedCard(item: it, showHeader: false, api: api)
                .id("prompt:\(it.id)")
        }
        ForEach(cursorStoppedItems) { it in
            let sid = it.sessionId ?? it.threadId ?? sessionID ?? ""
            if !sid.isEmpty {
                ErrorNeedCard(
                    item: it,
                    working: stoppedBusy.contains(it.key),
                    error: stoppedErrors[it.key],
                    canResume: it.answerable,
                    onResume: it.answerable ? { await resumeCursorStopped(it, sid) } : nil,
                    onOpen: {},
                    onDismiss: { await dismissCursorStopped(it, sid) },
                    showOpen: false
                )
            }
        }
        // The card polls /question itself and shows only while a question is open in the terminal.
        if let rh = resumeHostID { HostWaitCard(hostID: rh, resumed: true) }
        if case .watched(let sid) = target, asks.isEmpty, ["claude", "codex", "cursor", "opencode", "pi"].contains(agentKey(agent)), hostID == nil {
            TermQuestionCard(api: api, sessionID: sid, agent: agent)
        }
        if loaded, let feedError {
            InlineError(message: feedError)
        }
    }

    @ViewBuilder private func chatBottomInset(_ target: ChatTarget, proxy: ScrollViewProxy) -> some View {
        if selecting {
            selectBar
        } else if !chromeHidden, let p = peer, thread?.canAct == false {
            Label("View only on \(p). Ask its owner for Full access to answer or send.", systemImage: "eye")
                .font(.footnote).foregroundStyle(Tok.fg2)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(12)
                .background(Tok.panel, in: RoundedRectangle(cornerRadius: 8))
                .padding(.horizontal, 12).padding(.bottom, 8)
        } else if !chromeHidden {
            VStack(spacing: 6) {
                RunningWorkBar(api: api, sessionID: drivenID == nil ? sessionID : nil, kids: drivenID == nil ? kids : [],
                               drivenKids: drivenID == nil ? [] : drivenKids,
                               bgRuns: drivenID == nil ? runningBg : [],
                               waitingParent: driven?.status == "waiting",
                               onStopAll: drivenID.map { id in
                                   {
                                       Task {
                                           do {
                                               try await api.drivenInterrupt(id, cascade: true)
                                               ToastCenter.shared.show("Stopped thread and subagents", icon: "stop.circle")
                                           } catch {
                                               ToastCenter.shared.show("Could not stop: \(error.localizedDescription)", icon: "xmark.octagon")
                                           }
                                       }
                                   }
                               } ?? (agentKey(agent) == "cursor" && !isCursorSubagentThread ? sessionID.map { sid in
                                   {
                                       Task {
                                           do {
                                               try await api.cursorStopSubagents(sid)
                                               ToastCenter.shared.show("Stopped running Cursor subagents", icon: "stop.circle")
                                           } catch {
                                               ToastCenter.shared.show("Could not stop subagents: \(error.localizedDescription)", icon: "xmark.octagon")
                                           }
                                       }
                                   }
                               } : nil),
                               onSubagentURL: { url, dismissSheet in
                                   handleSubagentURL(url, beforeThread: dismissSheet, beforeChild: dismissSheet)
                               },
                               onSheetDismiss: flushPendingClaudeChild) { id in
                    let dest = id.contains(":") ? id : store.resolveThreadID(id)
                    if store.workspacePath.last != dest { store.workspacePath.append(dest) }
                }
                Composer(target: target, agent: agent,
                         busyCLI: running || session?.state == .awaitingPermission,
                         hasRunningSubagents: drivenID != nil
                            ? drivenKids.contains { ODriven.active($0.status) }
                            : kids.contains { $0.status == "running" && $0.endedAt == nil },
                         model: driven?.model ?? session?.model ?? thread?.model, profile: driven?.profile ?? thread?.profile,
                         cwd: session?.cwd ?? thread?.cwd ?? driven?.cwd ?? "",
                         nativeID: session?.sessionId ?? String((sessionID ?? "").split(separator: ":", maxSplits: 1).last ?? ""),
                         closed: driven?.status == "closed",
                         drivenStatus: driven?.status,
                         drivenMode: driven.map {
                             switch agentKey($0.agent) {
                             case "codex": return $0.sandbox ?? "read-only"
                             case "opencode": return $0.permissionMode ?? "build"
                             case "pi": return ""
                             default: return $0.permissionMode ?? "manual"
                             }
                         },
                         drivenEffort: driven?.effort,
                         onSpendBlock: { spendBlock = $0 },
                         onHistory: canTerminalTools && sessionID != nil ? { showHistory = true } : nil,
                         draftID: threadID, api: api, sendPosition: { SendPosition(sorted) })
                // The queue panel or an error makes the composer taller: keep a reader who was at the bottom there.
                .background(GeometryReader { g in
                    Color.clear.onChange(of: g.size.height) { old, new in
                        guard new != old, Date() >= scrubUntil, atBottom || Date().timeIntervalSince(bottomLeftAt) < 0.5 else { return }
                        // No slide: rows that come and go one by one (Working, Alert, mode line) made the chat bounce.
                        var t = Transaction(); t.disablesAnimations = true
                        withTransaction(t) { proxy.scrollTo("bottom", anchor: .bottom) }
                    }
                })
            }
        }
    }

    private var scrubberTurns: [TurnScrubberEntry] {
        guard loaded && !finding && !selecting else { return [] }
        let visiblePrompts = asks.isEmpty
            ? sessionPrompts
            : sessionPrompts.filter {
                let pk = $0.promptKey ?? ""
                return pk.hasPrefix("cursor-wait:") || pk.hasPrefix("claude-wait:")
            }
        let threadErr = (driven?.status == "error") ? driven?.error : nil
        return TurnScrubberBuilder.build(
            top: scriptTree.top,
            kids: scriptTree.kids,
            running: running,
            threadError: threadErr,
            asks: asks,
            prompts: visiblePrompts
        )
    }

    @ViewBuilder private func turnScrubberOverlay(_ proxy: ScrollViewProxy) -> some View {
        let turns = scrubberTurns
        if turns.count >= 2 {
            let alwaysOn = sizeClass == .regular && !focusReader
            let showRail = alwaysOn || showCompactScrubber
            ZStack(alignment: .bottomTrailing) {
                if showRail {
                    TurnScrubberRail(turns: turns) { entry, isContinuous in
                        scrubUntil = Date().addingTimeInterval(0.75)
                        atBottom = false
                        bottomLeftAt = .distantPast
                        if isContinuous || reduceMotion {
                            proxy.scrollTo(entry.scrollId, anchor: .top)
                        } else {
                            withAnimation(.easeOut(duration: 0.14)) {
                                proxy.scrollTo(entry.scrollId, anchor: .top)
                            }
                        }
                    }
                    .padding(.top, focusReader ? 64 : 56)
                    .padding(.bottom, alwaysOn ? 56 : 64)
                    .transition(.opacity)
                }
                if !alwaysOn && !focusReader {
                    Button {
                        withAnimation(.snappy) { showCompactScrubber.toggle() }
                    } label: {
                        HStack(spacing: 5) {
                            Image(systemName: showCompactScrubber ? "xmark" : "slider.vertical.3")
                                .font(.caption.weight(.semibold))
                            if !showCompactScrubber {
                                Text("\(turns.count)")
                                    .font(.caption.monospacedDigit().weight(.semibold))
                            }
                        }
                        .foregroundStyle(showCompactScrubber ? Tok.accent : Tok.fg2)
                        .padding(.horizontal, showCompactScrubber ? 10 : 11)
                        .frame(minWidth: 36, minHeight: 36)
                        .background(.ultraThinMaterial, in: Capsule())
                        .overlay(Capsule().stroke(showCompactScrubber ? Tok.accent.opacity(0.6) : Tok.lineHair, lineWidth: 0.75))
                        .shadow(color: .black.opacity(0.12), radius: 6, y: 2)
                    }
                    .buttonStyle(.plain)
                    .frame(minWidth: 44, minHeight: 44)
                    .contentShape(Rectangle())
                    .padding(.trailing, 10)
                    .padding(.bottom, 10)
                    .accessibilityLabel(showCompactScrubber ? "Hide turn scrubber" : "Show turn scrubber, \(turns.count) turns")
                }
            }
        }
    }

    @ViewBuilder private func scrollTopButton(_ proxy: ScrollViewProxy) -> some View {
        Group {
            if !atTop && loaded {
                Button {
                    withAnimation { proxy.scrollTo("top", anchor: .top) }
                } label: {
                    Image(systemName: "arrow.up")
                        .font(.body.weight(.semibold))
                        .foregroundStyle(Tok.fg)
                        .frame(width: 40, height: 40)
                        .background(.regularMaterial, in: Circle())
                        .overlay(Circle().stroke(Tok.line, lineWidth: 0.5))
                        .shadow(color: .black.opacity(0.12), radius: 6, y: 2)
                }
                .padding(.trailing, 16).padding(.top, 10)
                .transition(.scale.combined(with: .opacity))
                .accessibilityLabel("Go to top")
            }
        }
        .animation(.snappy, value: atTop)
    }

    @ViewBuilder private func scrollBottomButton(_ proxy: ScrollViewProxy) -> some View {
        Group {
            if !atBottom && loaded {
                Button {
                    withAnimation(.snappy) { proxy.scrollTo("bottom", anchor: .bottom) }
                } label: {
                    Label("Jump to latest", systemImage: "arrow.down")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(Tok.fg)
                        .padding(.horizontal, 14)
                        .frame(height: 36)
                        .background(.ultraThinMaterial, in: Capsule())
                        .overlay(Capsule().stroke(Tok.lineHair, lineWidth: 0.75))
                        .shadow(color: .black.opacity(0.14), radius: 10, y: 4)
                }
                .buttonStyle(.plain)
                .padding(.bottom, 12)
                .transition(.move(edge: .bottom).combined(with: .opacity))
                .accessibilityLabel("Jump to latest message")
            }
        }
        .animation(.snappy, value: atBottom)
    }

    private func chatScroll(_ target: ChatTarget, proxy: ScrollViewProxy) -> some View {
        ScrollView {
            chatItemsStack(target)
        }
        .defaultScrollAnchor(.bottom)
        .modifier(FindFollow(view: self, proxy: proxy))
        .scrollDismissesKeyboard(.interactively)
        .simultaneousGesture(TapGesture().onEnded { hideKeyboard() })
        .modifier(FullscreenGestures(fullscreen: Binding(get: { store.chatFullscreen }, set: { store.chatFullscreen = $0 })))
        .onChange(of: sorted.last?.id) { _, _ in
            // Follow new output only while the reader is at the bottom.
            if atBottom { withAnimation { proxy.scrollTo("bottom", anchor: .bottom) } }
            markSeen()
            settlePending()
        }
        .onChange(of: atBottom) { _, _ in markSeen() }
        .onReceive(NotificationCenter.default.publisher(for: .chatSent)) { n in
            guard let sid = n.userInfo?["sid"] as? String, sid == sessionID,
                  let position = n.userInfo?["position"] as? SendPosition,
                  let text = n.userInfo?["text"] as? String else { return }
            pending.append(PendingMsg(position: position, text: text, queued: n.userInfo?["queued"] as? Bool ?? false,
                                      destination: n.userInfo?["destination"] as? String ?? "the terminal"))
            settlePending() // a poll may have brought the message before this notice
            withAnimation { proxy.scrollTo("bottom", anchor: .bottom) }
        }
        .onChange(of: items.count) { _, _ in settlePending() }
        // A Resume terminal waiting on its start menu: bring the card into view.
        .onChange(of: resumeHostID) { _, new in
            if new != nil { withAnimation { proxy.scrollTo("bottom", anchor: .bottom) } }
        }
    }

    private func chat(_ target: ChatTarget) -> some View {
        ScrollViewReader { proxy in
            chatScroll(target, proxy: proxy)
                .overlay(alignment: .top) { if focusReader { focusExitStrip(proxy: proxy) } }
                // A new request scrolls into view only for a reader at the bottom; others get the jump button.
                .onChange(of: asks.count) { old, new in
                    if new > old, atBottom || Date().timeIntervalSince(bottomLeftAt) < 0.5 { withAnimation { proxy.scrollTo("bottom", anchor: .bottom) } }
                }
                .onChange(of: sessionPrompts.count) { old, new in
                    if new > old, atBottom || Date().timeIntervalSince(bottomLeftAt) < 0.5 { withAnimation { proxy.scrollTo("bottom", anchor: .bottom) } }
                }
                .onChange(of: cursorStoppedItems.count) { old, new in
                    if new > old, atBottom || Date().timeIntervalSince(bottomLeftAt) < 0.5 { withAnimation { proxy.scrollTo("bottom", anchor: .bottom) } }
                }
                .environment(\.canFillComposer, true)
                .overlay(alignment: .trailing) { turnScrubberOverlay(proxy) }
                .overlay(alignment: .topTrailing) { scrollTopButton(proxy) }
                .overlay(alignment: .bottom) { scrollBottomButton(proxy) }
                .task(id: jump) { if let jump { await jumpTo(jump, target, proxy) } }
                .onChange(of: loaded) { _, isLoaded in
                    guard isLoaded, let pending = store.pendingSearchJump else { return }
                    let currentSID = earlierSID(target) ?? sessionID
                    if let currentSID, pending.session.split(separator: ":").last == currentSID.split(separator: ":").last {
                        store.pendingSearchJump = nil
                        jump = pending
                    }
                }
                .safeAreaInset(edge: .bottom, spacing: 0) {
                    chatBottomInset(target, proxy: proxy)
                }
                .task(id: target) {
                    switch target {
                    case .watched(let sid): await feedLoop(sid)
                    case .driven(let id): await drivenLoop(id)
                    }
                }
                // Back from the background: wake watched feeds and reconnect stalled driven streams at once.
                .onChange(of: scenePhase) { _, p in
                    if p == .active {
                        store.threadWake.wakeAll()
                        if drivenStreamTask != nil { drivenResync = true; drivenStreamTask?.cancel() }
                    }
                }
                .onChange(of: store.resumeTick) { _, _ in
                    store.threadWake.wakeAll()
                    if drivenStreamTask != nil { drivenResync = true; drivenStreamTask?.cancel() }
                }
        }
    }

    // MARK: pending sends

    /// Drops each pending message once a user item with its text appears in the transcript.
    private func settlePending() {
        guard !pending.isEmpty else { return }
        let users = sorted.filter { $0.kind == "user" }
        var matched = matchedUserIDs
        pending.removeAll { p in
            guard let event = users.first(where: {
                $0.startedAt >= p.position.latest && !p.position.ids.contains($0.id)
                    && !matched.contains($0.id) && PendingMsg.norm($0.text) == PendingMsg.norm(p.text)
            }) else { return false }
            matched.insert(event.id)
            return true
        }
        matchedUserIDs = pending.isEmpty ? [] : matched
    }

    // MARK: seen

    /// Sets the "New" line once from the last visit, then records what the reader has seen at the bottom.
    private func markSeen() {
        guard loaded, let last = sorted.last else { return }
        let seen = ChatSeen.get(threadID)
        if !markSet {
            markSet = true
            if seen > 0 { newMark = scriptTree.top.first { $0.startedAt > seen }?.id }
        }
        if atBottom, last.startedAt > seen { ChatSeen.set(threadID, last.startedAt) }
    }

    // MARK: feed

    private func apply(_ r: WatchedItems, first: Bool) {
        let reset = first || (r.reset ?? false)
        if reset {
            items = [:]
            itemOrder = [:]
            nextOrder = 0
            minOrder = 0
            earlier = r.earlier
        }
        let incoming = r.items ?? []
        for it in incoming {
            if itemOrder[it.id] == nil { itemOrder[it.id] = nextOrder; nextOrder += 1 }
            items[it.id] = it
        }
        if reset || !incoming.isEmpty { reindex() }
        if let m = r.missing { transcriptMissing = m } else if !incoming.isEmpty { transcriptMissing = false }
        cursor = r.cursor
        loaded = true
    }

    /// First read retries every 2 s (a new session writes its transcript late); then reads after the cursor.
    private func feedLoop(_ sid: String) async {
        items = [:]; itemOrder = [:]; nextOrder = 0; minOrder = 0; prior = [:]; priorSID = nil
        cursor = 0; earlier = nil; loaded = false; transcriptMissing = false; feedError = nil
        reindex()
        pending = []; matchedUserIDs = []; newMark = nil; markSet = false
        #if DEBUG
        if DebugRoute.sample { items = DebugRoute.sampleItems(); reindex(); loaded = true; return }
        #endif
        // A host terminal has no transcript until its agent links a session; HostWaitCard covers that time.
        if hostID != nil { loaded = true; return }
        var mark = store.threadWake.mark()
        while !Task.isCancelled && !loaded {
            mark = store.threadWake.mark()
            do {
                apply(try await api.watchedItems(sid), first: true)
                feedError = nil
            } catch let e as APIError where e.status == 404 || e.status == 501 {
                feedError = e.message
            } catch {
                if Task.isCancelled { return }
                feedError = error.localizedDescription
            }
            if !loaded { try? await Task.sleep(nanoseconds: 2_000_000_000) }
        }
        var delay: UInt64 = 2
        while !Task.isCancelled {
            if scenePhase != .active {
                try? await Task.sleep(nanoseconds: 250_000_000)
                continue
            }
            if store.threadPush && api.pushes && delay == 2 {
                await store.threadWake.wait([api.pushKey(sid)], ["items"], seconds: 20, since: mark)
            } else {
                try? await Task.sleep(nanoseconds: delay * 1_000_000_000)
            }
            if Task.isCancelled { return }
            if scenePhase != .active { continue }
            mark = store.threadWake.mark()
            do {
                apply(try await api.watchedItems(sid, after: cursor), first: false)
                feedError = nil
                delay = 2
            } catch {
                if !Task.isCancelled { feedError = error.localizedDescription }
                delay = min(delay * 2, 30)
            }
        }
    }

    /// Loads the driven thread once, then follows /api/orch/stream; a daemon without the stream is polled.
    private func earlierSID(_ target: ChatTarget) -> String? {
        if case .watched(let sid) = target { return sid }
        return priorSID
    }

    /// Reads the newest page of the continued CLI session, keeping only turns from before the thread was made.
    private func loadPrior(_ t: ODriven) async {
        guard priorSID == nil, let native = t.nativeId, !native.isEmpty, ["claude", "codex", "cursor"].contains(t.agent) else { return }
        let sid = "\(t.agent):\(native)"
        guard let r = try? await api.watchedItems(sid) else { return }
        let cut = t.createdAt ?? .max
        let kept = (r.items ?? []).filter { $0.startedAt < cut }
        var next: [String: WItem] = [:]
        minOrder -= kept.count
        for (i, it) in kept.enumerated() {
            let pid = "prior:" + it.id
            next[pid] = it.withID(pid)
            if itemOrder[pid] == nil { itemOrder[pid] = minOrder + i }
        }
        // Keep the session even when this page holds only later turns: Load earlier reaches the older ones.
        guard !next.isEmpty || r.earlier != nil else { return }
        prior = next
        reindex()
        priorSID = sid
        earlier = r.earlier
    }

    private func drivenLoop(_ id: String) async {
        items = [:]; itemOrder = [:]; nextOrder = 0; minOrder = 0; prior = [:]; priorSID = nil
        earlier = nil; loaded = false; transcriptMissing = false; feedError = nil
        reindex()
        pending = []; matchedUserIDs = []; newMark = nil; markSet = false; drivenKids = []
        var ownedStreamID: UUID?
        defer {
            if let ownedStreamID, drivenStreamID == ownedStreamID {
                drivenStreamTask?.cancel()
                drivenStreamTask = nil
                drivenStreamID = nil
            }
        }
        var hasStream = true
        var wait: UInt64 = 1
        while !Task.isCancelled {
            var seq: Int64?
            do {
                let d = try await api.drivenDetail(id)
                applyDetail(d)
                await loadPrior(d.thread)
                seq = d.seq
                feedError = nil
            } catch {
                if Task.isCancelled { return }
                feedError = error.localizedDescription
            }
            if hasStream, let after = seq {
                drivenResync = false
                let streamID = UUID()
                let streamTask = Task<Bool, Error> { @MainActor in
                    var saw = false
                    for try await ev in api.orchStream(after: after) {
                        if ev.threadId == id {
                            applyEvent(ev)
                            saw = true
                        } else if ev.type == "thread.updated", let t = ev.data?.thread, t.parentId == id {
                            if let i = drivenKids.firstIndex(where: { $0.id == t.id }) {
                                if drivenKids[i] != t { drivenKids[i] = t }
                            } else {
                                drivenKids.append(t)
                            }
                        }
                    }
                    return saw
                }
                ownedStreamID = streamID
                drivenStreamID = streamID
                drivenStreamTask = streamTask
                do {
                    let saw = try await withTaskCancellationHandler {
                        try await streamTask.value
                    } onCancel: {
                        streamTask.cancel()
                    }
                    if saw { wait = 1 }
                } catch let e as APIError where e.status == 404 || e.status == 405 || e.status == 501 {
                    hasStream = false
                } catch {
                    if Task.isCancelled { streamTask.cancel(); return }
                }
                if drivenStreamID == streamID {
                    drivenStreamTask = nil
                    drivenStreamID = nil
                }
                if hasStream {
                    if drivenResync {
                        drivenResync = false
                        wait = 1
                        continue
                    }
                    try? await Task.sleep(nanoseconds: wait * 1_000_000_000)
                    wait = min(wait * 2, 15)
                    continue
                }
            }
            let busy = ODriven.active(driven?.status) || drivenKids.contains { ODriven.active($0.status) }
            wait = busy ? 2 : min(max(wait, 5) * 2, 30)
            try? await Task.sleep(nanoseconds: wait * 1_000_000_000)
        }
    }

    // Assigns only what changed, so an idle poll does not re-render the list.
    private func applyDetail(_ d: ODrivenDetail) {
        if driven != d.thread { driven = d.thread }
        let k = d.children ?? []
        if k != drivenKids { drivenKids = k }
        var next: [String: WItem] = [:]
        for it in d.items {
            if itemOrder[it.id] == nil { itemOrder[it.id] = nextOrder; nextOrder += 1 }
            next[it.id] = it
        }
        if next != items { items = next; reindex() }
        loaded = true
    }

    private func applyEvent(_ ev: OEvent) {
        guard let d = ev.data else { return }
        switch ev.type {
        case "thread.updated":
            if let t = d.thread, t != driven { driven = t }
        case "item.started", "item.completed":
            guard var it = d.item else { return }
            // A re-sent started item has no text; keep what the deltas built.
            if ev.type == "item.started", it.text.isEmpty, let was = items[it.id] { it.text = was.text }
            if itemOrder[it.id] == nil { itemOrder[it.id] = nextOrder; nextOrder += 1 }
            if items[it.id] != it { items[it.id] = it; reindex() }
        case "item.delta":
            guard let iid = d.itemId, let text = d.text, var x = items[iid] else { return }
            if d.field == "output" { x.output = String(((x.output ?? "") + text).suffix(8192)) } else { x.text += text }
            items[iid] = x
            patchItem(x)
        case "queue.updated":
            var info: [String: Any] = ["threadId": ev.threadId]
            if let qitems = d.items { info["items"] = qitems }
            if let paused = d.paused { info["paused"] = paused }
            NotificationCenter.default.post(name: .drivenQueueUpdated, object: nil, userInfo: info)
        default:
            break
        }
    }

    /// Scrolls to the message a search hit names, loading earlier pages until it is in the chat.
    private func jumpTo(_ j: SearchJump, _ target: ChatTarget, _ proxy: ScrollViewProxy) async {
        let hitTail = j.session.split(separator: ":").last
        let activeSID: String? = {
            if case .watched(let sid) = target, sid.split(separator: ":").last == hitTail { return sid }
            if let psid = priorSID, psid.split(separator: ":").last == hitTail { return psid }
            return nil
        }()
        guard let loadSID = activeSID else {
            let matched = thread?.sessionIDs.first { $0.split(separator: ":").last == hitTail }
            let targetSID = matched ?? (j.session.contains(":") ? j.session : "\(agentKey(agent)):\(j.session)")
            let dest = peer.map { "@\($0):\(targetSID)" } ?? targetSID
            if !targetSID.isEmpty, dest != threadID, store.thread(dest) == nil {
                store.pendingSearchJump = SearchJump(session: targetSID, ts: j.ts)
                if store.workspacePath.last != dest { store.workspacePath.append(dest) }
            } else {
                let shortSID = String(hitTail ?? Substring(j.session)).prefix(8)
                ToastCenter.shared.show("Message is in earlier session \(shortSID)", icon: "clock.arrow.circlepath")
            }
            return
        }
        for _ in 0..<15 {
            guard let first = sortedItems.first, first.startedAt > j.ts, earlier != nil else { break }
            await loadEarlier(loadSID)
        }
        // Verify the target message is actually present in loaded history before scrolling.
        guard j.ts > 0, let first = sortedItems.first, first.startedAt <= j.ts + 5_000 else {
            ToastCenter.shared.show("Message not in loaded history", icon: "exclamationmark.circle")
            return
        }
        let candidate = sortedItems.first(where: { $0.startedAt == j.ts })
            ?? sortedItems.min(by: { abs($0.startedAt - j.ts) < abs($1.startedAt - j.ts) })
        guard let hit = candidate, abs(hit.startedAt - j.ts) <= 5_000 else {
            ToastCenter.shared.show("Message not in loaded history", icon: "exclamationmark.circle")
            return
        }
        let inLoadedStore = items[hit.id] != nil || prior[hit.id] != nil
        let inTree = scriptTree.top.contains(where: { $0.id == hit.id })
            || scriptTree.kids.values.contains(where: { $0.contains(where: { $0.id == hit.id }) })
        guard inLoadedStore && inTree else {
            ToastCenter.shared.show("Message not in loaded history", icon: "exclamationmark.circle")
            return
        }
        if let parent = hit.parentId { openScripts.insert(parent) }
        for row in buildDisplayRows(scriptTree.top) {
            if case .stepGroup(let gid, let group) = row, group.contains(where: { $0.id == hit.id || $0.id == hit.parentId }) {
                openStepGroups.insert(gid)
            }
        }
        try? await Task.sleep(for: .milliseconds(150))
        withAnimation { proxy.scrollTo(hit.id, anchor: .center) }
    }

    private func loadEarlier(_ sid: String) async {
        guard let before = earlier, !earlierBusy else { return }
        earlierBusy = true
        defer { earlierBusy = false }
        do {
            let r = try await api.watchedItems(sid, before: before)
            if sid == priorSID {
                let cut = driven?.createdAt ?? .max
                let added = (r.items ?? []).filter { $0.startedAt < cut && prior["prior:" + $0.id] == nil }
                minOrder -= added.count
                for (i, it) in added.enumerated() {
                    let pid = "prior:" + it.id
                    prior[pid] = it.withID(pid)
                    if itemOrder[pid] == nil { itemOrder[pid] = minOrder + i }
                }
                reindex()
            } else {
                let added = (r.items ?? []).filter { items[$0.id] == nil }
                minOrder -= added.count
                for (i, it) in added.enumerated() {
                    items[it.id] = it
                    if itemOrder[it.id] == nil { itemOrder[it.id] = minOrder + i }
                }
                reindex()
            }
            earlier = r.earlier
        } catch {
            feedError = error.localizedDescription
        }
    }

    /// Subagents for the toolbar badge and the running row: every 5 s while one runs, else every 20 s.
    private func kidsLoop() async {
        guard drivenID == nil, let sid = sessionID else { return }
        #if DEBUG
        if DebugRoute.sample { kids = DebugRoute.sampleKids(); return }
        #endif
        while !Task.isCancelled {
            if let r = try? await api.children(sid) { kids = r.children }
            let busy = kids.contains { $0.status == "running" }
            try? await Task.sleep(nanoseconds: busy ? 5_000_000_000 : 20_000_000_000)
        }
    }
}

