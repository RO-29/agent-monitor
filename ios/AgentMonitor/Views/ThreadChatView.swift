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
    let threadID: String
    private var fullscreen: Bool { store.chatFullscreen }

    @State private var items: [String: WItem] = [:]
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
    @State private var feedError: String?
    @State private var earlierBusy = false
    @State private var expanded: Set<String> = []
    @State private var showDetails = false
    @State private var showLinked = false
    @State private var showThreadSearch = false
    @State private var jump: SearchJump?
    @State private var kids: [SessionChild] = []
    @State private var driven: ODriven?
    @State private var drivenKids: [ODriven] = []
    @State private var atBottom = true
    /// When the bottom marker last left the screen; a composer that grows pushes it out without a scroll.
    @State private var bottomLeftAt = Date.distantPast
    @State private var atTop = true
    @State private var selecting = false
    @State private var selected: Set<String> = []
    @State private var includeReplies = true
    @State private var showHistory = false
    @State private var showScreen = false
    @State private var confirmEnd = false
    /// Messages sent from the app that the transcript does not show yet.
    @State private var pending: [PendingMsg] = []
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
    /// A thread on another machine goes through the primary server's proxy at its grant level.
    private var peer: String? { thread?.machine }
    private var api: APIClient { .peer(peer) }
    private var drivenID: String? {
        // A peer's orchestrator stream is not proxied: its thread opens by session.
        if peer != nil { return nil }
        if let t = thread, t.isDriven { return (t.drivenId?.isEmpty == false ? t.drivenId : nil) ?? t.id }
        return threadID.hasPrefix("ot_") ? threadID : nil
    }
    /// Messages go to the newest session; an id with no thread row is taken as a session id.
    private var sessionID: String? { thread?.latestSession ?? (threadID.contains(":") ? threadID : nil) }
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
    private var title: String { renamed ?? thread?.name ?? driven?.title ?? session?.headline ?? (hostID != nil ? hostTitle : "Thread") }
    private var agent: String { thread?.agent ?? driven?.agent ?? session?.tool ?? "claude" }
    private var asks: [Approval] {
        if let t = thread { return store.approvals(forThread: t) }
        if let d = drivenID { return store.approvals.filter { $0.drivenId == d } }
        return sessionID.map { store.approvals(forSession: $0) } ?? []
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
        let ord = merged.sorted { $0.startedAt == $1.startedAt ? $0.id < $1.id : $0.startedAt < $1.startedAt }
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
            HStack(spacing: 6) {
                Image(systemName: open ? "chevron.down" : "chevron.right").font(.caption2)
                Text("Script ran \(kids.count) \(kids.count == 1 ? "tool call" : "tool calls")" + (failed > 0 ? " · \(failed) failed" : ""))
                    .font(.footnote)
            }
            .foregroundStyle(failed > 0 ? Tok.err : Tok.muted)
        }
        .buttonStyle(.plain)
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
        .background(Tok.panel)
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
                ToolbarItem(placement: .principal) { titleView }
                ToolbarItem(placement: .topBarTrailing) {
                    Button { setFullscreen(true) } label: { Image(systemName: "arrow.up.left.and.arrow.down.right") }
                        .accessibilityLabel("Read full screen")
                }
                ToolbarItem(placement: .topBarTrailing) { threadMenu }
            }
        }
        .toolbarBackground(Tok.panel, for: .navigationBar)
        .toolbar(.hidden, for: .tabBar)
        .toolbar(fullscreen ? .hidden : .visible, for: .navigationBar)
        .statusBarHidden(fullscreen)
        .overlay(alignment: .top) { if fullscreen { exitStrip } }
        .sheet(isPresented: $showScreen) { if let sid = sessionID { TerminalScreen(sessionID: sid) } }
        .sheet(isPresented: $showHistory) {
            if let sid = sessionID {
                CommandHistorySheet(sessionID: sid, run: canRunBash ? { cmd in await runBash(sid, cmd) } : nil)
                    .presentationDetents([.medium, .large])
                    .amSheet()
            }
        }
        .sheet(isPresented: $showDetails) {
            ThreadDetailsSheet(thread: thread, session: session, sessionID: sessionID, edited: editedFiles,
                               linkedCount: linked.count) { openLinkedPage() }
                .presentationDetents([.medium, .large])
                .amSheet()
        }
        .sheet(isPresented: $showLinked) {
            LinkedAgentsSheet(thread: thread, sessionID: drivenID == nil ? sessionID : nil,
                              drivenChildren: driven?.children ?? [], drivenParent: driven?.parentId, kids: kids) { id in
                store.workspacePath.append(store.resolveThreadID(id))
            } onOpenPage: { openLinkedPage() }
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

    private var userIDs: [String] { sorted.filter { $0.kind == "user" }.map(\.id) }
    private var canRunBash: Bool { drivenID == nil && ["claude", "codex"].contains(agentKey(agent)) }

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
    @discardableResult fileprivate func refreshFind() -> Int {
        let h = scanFind()
        if h != findHitIDs { findHitIDs = h }
        return h.count
    }

    private func scanFind() -> [String] {
        let q = findText.trimmingCharacters(in: .whitespaces)
        guard finding, q.count >= 2 else { return [] }
        return scriptTree.top.filter { it in
            [it.text, it.command ?? "", it.output ?? ""].contains { $0.range(of: q, options: [.caseInsensitive, .diacriticInsensitive]) != nil }
        }.map(\.id)
    }

    fileprivate var lastLen: Int { sorted.last.map { $0.text.count + ($0.output?.count ?? 0) } ?? 0 }

    fileprivate func onFindText(_ proxy: ScrollViewProxy) {
        let h = scanFind()
        findHitIDs = h
        findAt = max(h.count - 1, 0)
        if let id = h.last { withAnimation { proxy.scrollTo(id, anchor: .center) } }
    }
    fileprivate func clampFind(_ n: Int) { if findAt >= n { findAt = max(n - 1, 0) } }
    fileprivate func follow(_ proxy: ScrollViewProxy) {
        if atBottom || Date().timeIntervalSince(bottomLeftAt) < 0.5 { proxy.scrollTo("bottom", anchor: .bottom) }
    }
    fileprivate var findState: (on: Bool, text: String, at: Int, hits: Int) { (finding, findText, findAt, findHits.count) }
    fileprivate var findBarView: some View { findBar }
    fileprivate var chatAPI: APIClient { api }

    fileprivate func jump(_ proxy: ScrollViewProxy) {
        guard findHits.indices.contains(findAt) else { return }
        withAnimation { proxy.scrollTo(findHits[findAt], anchor: .center) }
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

    private var threadMenu: some View {
        let n = linked.count
        return Menu {
            Button { showLinked = true } label: {
                Label(n == 0 ? "Linked Agents" : "Linked Agents (\(n))", systemImage: "point.3.connected.trianglepath.dotted")
            }
            Button { openLinkedPage() } label: {
                Label("Open Linked Agents as Page", systemImage: "arrow.up.left.and.arrow.down.right")
            }
            Divider()
            Button { withAnimation(.snappy) { selecting = true; selected = [] } } label: {
                Label("Select Messages", systemImage: "checkmark.circle")
            }
            Button { setFullscreen(true) } label: { Label("Read Full Screen", systemImage: "arrow.up.left.and.arrow.down.right") }
            Button { withAnimation(.snappy) { finding = true } } label: { Label("Find in Chat", systemImage: "magnifyingglass") }
            DoneBellItem(threadID: threadID)
            if sessionID != nil, canRunBash, peer == nil {
                Button { showHistory = true } label: { Label("Command History", systemImage: "clock.arrow.circlepath") }
                Button { showScreen = true } label: { Label("Terminal Screen", systemImage: "terminal") }
            }
            if let sid = sessionID, canRunBash, peer == nil {
                if sessionLive {
                    Button(role: .destructive) { confirmEnd = true } label: { Label("End Session", systemImage: "stop.circle") }
                } else {
                    Button { Task { await resume(sid) } } label: { Label("Resume in Terminal", systemImage: "play.circle") }
                }
            }
            if peer == nil, drivenID != nil || session != nil {
                Button { renameText = title; renaming = true } label: { Label("Rename", systemImage: "pencil") }
            }
            Divider()
            Button { showDetails = true } label: { Label("Thread Details", systemImage: "info.circle") }
        } label: {
            Image(systemName: "ellipsis.circle")
        }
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
        .accessibilityLabel("Thread actions")
        .accessibilityValue(n == 0 ? "No linked agents" : "\(n) linked agents")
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
        do {
            try await api.resumeSession(sid)
            ToastCenter.shared.show("Resumed in a terminal", icon: "play.circle")
        } catch { ToastCenter.shared.show("Could not resume: \(error.localizedDescription)", icon: "xmark.octagon") }
        await store.loadThreads()
    }

    /// Two-line title: thread name, then a status dot with the agent and repo.
    /// Ms of the last thing the agent wrote; a working agent silent for minutes may be stuck.
    private var lastActive: Int64 { session?.lastActivityAt ?? thread?.lastAt ?? 0 }

    private var titleView: some View {
        TimelineView(.periodic(from: .now, by: 30)) { tl in titleBody(now: tl.date) }
            .frame(maxWidth: 270)
            .accessibilityElement(children: .combine)
    }

    private func titleBody(now: Date) -> some View {
        let quietMin = running && lastActive > 0 ? Int((now.timeIntervalSince1970 * 1000 - Double(lastActive)) / 60_000) : 0
        let work = quietMin >= 2 ? "Working · quiet \(quietMin) m" : "Working"
        let status: (String, Color)? = !asks.isEmpty ? ("Needs you", Tok.need) : running ? (work, quietMin >= 2 ? Tok.need : Tok.run) : nil
        return VStack(spacing: 1) {
            Text(title).font(.headline).foregroundStyle(Tok.fg).lineLimit(1).minimumScaleFactor(0.85)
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

    private func chat(_ target: ChatTarget) -> some View {
        ScrollViewReader { proxy in
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 14) {
                    Color.clear.frame(height: 1).id("top")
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
                    }
                    let tree = scriptTree
                    let firstID = sorted.first?.id
                    let curHit = finding && findHits.indices.contains(findAt) ? findHits[findAt] : nil
                    ForEach(tree.top) { it in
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
                        .padding(.top, it.kind == "user" && it.id != firstID ? 12 : 0)
                    }
                    ForEach(pending) { p in
                        PendingBubble(msg: p).onTapGesture { withAnimation { pending.removeAll { $0.id == p.id } } }
                            .accessibilityAddTraits(.isButton)
                            .accessibilityHint("Hides this message until the transcript shows it")
                    }
                    if running {
                        HStack(spacing: 10) { WorkingPulse(); Text("Working").font(.subheadline) }
                            .foregroundStyle(Tok.muted)
                            .padding(.leading, 4)
                            .accessibilityElement(children: .combine)
                    }
                    if let e = driven?.error, !e.isEmpty, driven?.status == "error" {
                        InlineError(message: e)
                    }
                    ForEach(asks) { a in HookApprovalCard(a: a, showHeader: false) }
                    // The card polls /question itself and shows only while a question is open in the terminal.
                    if let rh = resumeHostID { HostWaitCard(hostID: rh, resumed: true) }
                    if case .watched(let sid) = target, asks.isEmpty, agent == "claude", hostID == nil {
                        TermQuestionCard(api: api, sessionID: sid)
                    }
                    if loaded, let feedError {
                        InlineError(message: feedError)
                    }
                    Color.clear.frame(height: 1).id("bottom")
                        .onAppear { atBottom = true }
                        .onDisappear { atBottom = false; bottomLeftAt = Date() }
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 16)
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
                guard let sid = n.userInfo?["sid"] as? String, sid == sessionID, let text = n.userInfo?["text"] as? String else { return }
                pending.append(PendingMsg(text: text, queued: n.userInfo?["queued"] as? Bool ?? false))
                settlePending() // a poll may have brought the message before this notice
                withAnimation { proxy.scrollTo("bottom", anchor: .bottom) }
            }
            .onChange(of: items.count) { _, _ in settlePending() }
            // A Resume terminal waiting on its start menu: bring the card into view.
            .onChange(of: resumeHostID) { _, new in
                if new != nil { withAnimation { proxy.scrollTo("bottom", anchor: .bottom) } }
            }
            // A new request scrolls into view only for a reader at the bottom; others get the jump button.
            .onChange(of: asks.count) { old, new in
                if new > old, atBottom || Date().timeIntervalSince(bottomLeftAt) < 0.5 { withAnimation { proxy.scrollTo("bottom", anchor: .bottom) } }
            }
            .environment(\.canFillComposer, true)
            .overlay(alignment: .topTrailing) {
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
            .overlay(alignment: .bottomTrailing) {
                Group {
                    if !atBottom && loaded {
                        Button {
                            withAnimation { proxy.scrollTo("bottom", anchor: .bottom) }
                        } label: {
                            Image(systemName: "arrow.down")
                                .font(.body.weight(.semibold))
                                .foregroundStyle(Tok.fg)
                                .frame(width: 44, height: 44)
                                .background(.regularMaterial, in: Circle())
                                .overlay(Circle().stroke(Tok.line, lineWidth: 0.5))
                                .shadow(color: .black.opacity(0.12), radius: 6, y: 2)
                        }
                        .padding(.trailing, 16).padding(.bottom, 12)
                        .transition(.scale.combined(with: .opacity))
                        .accessibilityLabel("Scroll to the latest message")
                    }
                }
                .animation(.snappy, value: atBottom)
            }
            .task(id: jump) { if let jump { await jumpTo(jump, target, proxy) } }
            .safeAreaInset(edge: .bottom, spacing: 0) {
                if selecting {
                    selectBar
                } else if !fullscreen, let p = peer, thread?.canAct == false {
                    Label("View only on \(p). Ask its owner for Full access to answer or send.", systemImage: "eye")
                        .font(.footnote).foregroundStyle(Tok.fg2)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(12)
                        .background(Tok.panel, in: RoundedRectangle(cornerRadius: 8))
                        .padding(.horizontal, 12).padding(.bottom, 8)
                } else if !fullscreen {
                    VStack(spacing: 6) {
                    RunningWorkBar(api: api, sessionID: drivenID == nil ? sessionID : nil, kids: drivenID == nil ? kids : [],
                                   drivenKids: drivenID == nil ? [] : drivenKids,
                                   bgRuns: drivenID == nil ? session?.bgRunning ?? [] : []) { store.workspacePath.append(store.resolveThreadID($0)) }
                    Composer(target: target, agent: agent,
                             busyCLI: running || session?.state == .awaitingPermission,
                             model: session?.model ?? thread?.model, profile: thread?.profile, cwd: session?.cwd ?? thread?.cwd ?? driven?.cwd ?? "",
                             nativeID: session?.sessionId ?? String((sessionID ?? "").split(separator: ":", maxSplits: 1).last ?? ""),
                             closed: driven?.status == "closed",
                             onHistory: canRunBash && sessionID != nil ? { showHistory = true } : nil,
                             draftID: threadID, api: api)
                    // The queue panel or an error makes the composer taller: keep a reader who was at the bottom there.
                    .background(GeometryReader { g in
                        Color.clear.onChange(of: g.size.height) { old, new in
                            guard new != old, atBottom || Date().timeIntervalSince(bottomLeftAt) < 0.5 else { return }
                            // No slide: rows that come and go one by one (Working, Alert, mode line) made the chat bounce.
                            var t = Transaction(); t.disablesAnimations = true
                            withTransaction(t) { proxy.scrollTo("bottom", anchor: .bottom) }
                        }
                    })
                    }
                }
            }
            .task(id: target) {
                switch target {
                case .watched(let sid): await feedLoop(sid)
                case .driven(let id): await drivenLoop(id)
                }
            }
            // Back from the background: read now, not at the next 20 s safety read.
            .onChange(of: scenePhase) { _, p in if p == .active { store.threadWake.wakeAll() } }
        }
    }

    // MARK: pending sends

    /// Drops each pending message once a user item with its text appears in the transcript.
    private func settlePending() {
        guard !pending.isEmpty else { return }
        let users = items.values.filter { $0.kind == "user" }
        pending.removeAll { p in
            // Wide window: the send can take a while, and the phone and Mac clocks can differ.
            let since = Int64(p.at.timeIntervalSince1970 * 1000) - 120_000
            return users.contains { $0.startedAt >= since && PendingMsg.norm($0.text).hasPrefix(PendingMsg.norm(p.text)) }
        }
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
        if first || (r.reset ?? false) {
            items = [:]
            earlier = r.earlier
        }
        for it in r.items ?? [] { items[it.id] = it }
        if first || !(r.items ?? []).isEmpty { reindex() }
        cursor = r.cursor
        loaded = true
    }

    /// First read retries every 2 s (a new session writes its transcript late); then reads after the cursor.
    private func feedLoop(_ sid: String) async {
        items = [:]; prior = [:]; priorSID = nil; cursor = 0; earlier = nil; loaded = false; feedError = nil
        reindex()
        pending = []; newMark = nil; markSet = false
        #if DEBUG
        if DebugRoute.sample { items = DebugRoute.sampleItems(); reindex(); loaded = true; return }
        #endif
        // A host terminal has no transcript until its agent links a session; HostWaitCard covers that time.
        if hostID != nil { loaded = true; return }
        while !Task.isCancelled && !loaded {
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
            if store.threadPush && api.pushes && delay == 2 {
                await store.threadWake.wait([api.pushKey(sid)], ["items"], seconds: 20)
            } else {
                try? await Task.sleep(nanoseconds: delay * 1_000_000_000)
            }
            if Task.isCancelled { return }
            if scenePhase != .active { continue }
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
        guard priorSID == nil, let native = t.nativeId, !native.isEmpty, ["claude", "codex"].contains(t.agent) else { return }
        let sid = "\(t.agent):\(native)"
        guard let r = try? await api.watchedItems(sid) else { return }
        let cut = t.createdAt ?? .max
        var next: [String: WItem] = [:]
        for it in r.items ?? [] where it.startedAt < cut { next["prior:" + it.id] = it.withID("prior:" + it.id) }
        // Keep the session even when this page holds only later turns: Load earlier reaches the older ones.
        guard !next.isEmpty || r.earlier != nil else { return }
        prior = next
        reindex()
        priorSID = sid
        earlier = r.earlier
    }

    private func drivenLoop(_ id: String) async {
        items = [:]; prior = [:]; priorSID = nil; earlier = nil; loaded = false; feedError = nil
        reindex()
        pending = []; newMark = nil; markSet = false; drivenKids = []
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
                do {
                    for try await ev in api.orchStream(after: after) {
                        if ev.threadId == id {
                            applyEvent(ev)
                            wait = 1
                        } else if ev.type == "thread.updated", let t = ev.data?.thread, t.parentId == id {
                            if let i = drivenKids.firstIndex(where: { $0.id == t.id }) {
                                if drivenKids[i] != t { drivenKids[i] = t }
                            } else {
                                drivenKids.append(t)
                            }
                        }
                    }
                } catch let e as APIError where e.status == 404 || e.status == 405 || e.status == 501 {
                    hasStream = false
                } catch {
                    if Task.isCancelled { return }
                }
                if hasStream {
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
        for it in d.items { next[it.id] = it }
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
            if items[it.id] != it { items[it.id] = it; reindex() }
        case "item.delta":
            guard let iid = d.itemId, let text = d.text, var x = items[iid] else { return }
            if d.field == "output" { x.output = String(((x.output ?? "") + text).suffix(8192)) } else { x.text += text }
            items[iid] = x
            patchItem(x)
        default:
            break
        }
    }

    /// Scrolls to the message a search hit names, loading earlier pages until it is in the chat.
    private func jumpTo(_ j: SearchJump, _ target: ChatTarget, _ proxy: ScrollViewProxy) async {
        guard case .watched(let sid) = target, j.session.split(separator: ":").last == sid.split(separator: ":").last else {
            ToastCenter.shared.show("That message is in an earlier session of this thread")
            return
        }
        for _ in 0..<15 {
            guard let first = sortedItems.first, first.startedAt > j.ts, earlier != nil else { break }
            await loadEarlier(sid)
        }
        guard let hit = sortedItems.min(by: { abs($0.startedAt - j.ts) < abs($1.startedAt - j.ts) }) else { return }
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
                for it in r.items ?? [] where it.startedAt < cut && prior["prior:" + it.id] == nil { prior["prior:" + it.id] = it.withID("prior:" + it.id) }
                reindex()
            } else {
                for it in r.items ?? [] where items[it.id] == nil { items[it.id] = it }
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

// MARK: - One chat item

struct PendingMsg: Identifiable {
    let id = UUID()
    let text: String
    let queued: Bool
    let at = Date()
    static func norm(_ s: String) -> String { s.split(whereSeparator: \.isWhitespace).joined(separator: " ") }
}

/// A sent message the transcript does not show yet: where it is, and a warning when it does not arrive.
struct PendingBubble: View {
    let msg: PendingMsg
    var body: some View {
        TimelineView(.periodic(from: .now, by: 5)) { ctx in
            let late = ctx.date.timeIntervalSince(msg.at) > (msg.queued ? 600 : 90)
            VStack(alignment: .trailing, spacing: 4) {
                Text(msg.text)
                    .font(.body).foregroundStyle(Tok.fg).lineSpacing(2)
                    .padding(.horizontal, 14).padding(.vertical, 10)
                    .background(Tok.panel3.opacity(0.6), in: UnevenRoundedRectangle(topLeadingRadius: 14, bottomLeadingRadius: 14, bottomTrailingRadius: 4, topTrailingRadius: 14))
                    .overlay(UnevenRoundedRectangle(topLeadingRadius: 14, bottomLeadingRadius: 14, bottomTrailingRadius: 4, topTrailingRadius: 14)
                        .stroke(late ? Tok.err : Tok.line, style: StrokeStyle(lineWidth: 1, dash: [4, 3])))
                Label(late ? "Not in the transcript yet. Check the terminal. Tap to hide." : msg.queued ? "Queued in the terminal" : "Sent to the terminal",
                      systemImage: late ? "exclamationmark.triangle" : msg.queued ? "tray.and.arrow.down" : "paperplane")
                    .font(.caption2).foregroundStyle(late ? Tok.err : Tok.muted)
            }
            .frame(maxWidth: .infinity, alignment: .trailing)
            .padding(.leading, 40)
        }
    }
}

/// The line above the first message that arrived since the last visit.
struct NewLine: View {
    var body: some View {
        HStack(spacing: 8) {
            Rectangle().fill(Tok.accent).frame(height: 1)
            Text("New").font(.caption.weight(.semibold)).foregroundStyle(Tok.accent)
            Rectangle().fill(Tok.accent).frame(height: 1)
        }
        .padding(.vertical, 4)
        .accessibilityLabel("New messages start here")
    }
}

/// Pulsing run dot (`.d-run`).
struct WorkingPulse: View {
    @State private var on = false
    var body: some View {
        StatusDot(color: Tok.run, size: 7)
            .background(Circle().fill(Tok.runSoft).scaleEffect(on ? 2.2 : 1.2))
            .onAppear { withAnimation(.easeInOut(duration: 0.8).repeatForever()) { on = true } }
    }
}

struct ChatItemView: View {
    let item: WItem
    let expanded: Bool
    var agent = "claude"
    var selecting = false
    var selected = false
    let toggle: () -> Void
    var onSelect: () -> Void = {}

    private var running: Bool { ["started", "running", "inProgress"].contains(item.status) }
    private var dur: Int64 { item.endedAt.map { max(0, $0 - item.startedAt) } ?? 0 }

    var body: some View {
        switch item.kind {
        case "user" where item.by == "schedule":
            Text(WakeFold.title(item.text) + (item.wakeRuns.map { n in " · \(n) runs since \(Date(timeIntervalSince1970: Double(item.wakeSince ?? item.startedAt) / 1000).formatted(date: .omitted, time: .shortened)), same answer" } ?? ""))
                .font(.caption).foregroundStyle(Tok.muted).lineLimit(1)
                .frame(maxWidth: .infinity, alignment: .leading)
        case "user":
            let note = FileNote.split(item.text)
            let att = (item.attachments ?? []) + note.files
            let shown = note.text
            HStack(alignment: .center, spacing: 10) {
            if selecting {
                Image(systemName: selected ? "checkmark.circle.fill" : "circle")
                    .font(.title2)
                    .foregroundStyle(selected ? Tok.accent : Tok.line2)
                    .frame(width: 32)
                    .transition(.move(edge: .leading).combined(with: .opacity))
            }
            VStack(alignment: .trailing, spacing: 4) {
                if !att.isEmpty {
                    ForEach(att.filter { $0.mime.hasPrefix("image/") && $0.mime != "image/heic" }) { a in
                        OpenAttachment(att: a) { UploadThumb(att: a) }.allowsHitTesting(!selecting)
                    }
                    ForEach(att.filter { !$0.mime.hasPrefix("image/") || $0.mime == "image/heic" }) { a in
                        OpenAttachment(att: a) {
                            Label(a.name ?? "Attachment", systemImage: attachmentIcon(a.mime))
                                .font(.footnote.weight(.medium)).foregroundStyle(Tok.fg2).lineLimit(1)
                                .padding(.horizontal, 10).padding(.vertical, 6)
                                .background(Tok.panel2, in: Capsule())
                                .overlay(Capsule().stroke(Tok.line, lineWidth: 0.5))
                        }
                        .allowsHitTesting(!selecting)
                    }
                }
                if !shown.isEmpty {
                    Text(shown)
                        .font(.body)
                        .foregroundStyle(Tok.fg)
                        .lineSpacing(2)
                        .textSelection(.enabled)
                        .padding(.horizontal, 14).padding(.vertical, 10)
                        .background(Tok.panel3, in: UnevenRoundedRectangle(topLeadingRadius: 14, bottomLeadingRadius: 14, bottomTrailingRadius: 4, topTrailingRadius: 14))
                        .overlay(UnevenRoundedRectangle(topLeadingRadius: 14, bottomLeadingRadius: 14, bottomTrailingRadius: 4, topTrailingRadius: 14).stroke(Tok.line, lineWidth: 0.5))
                        .contextMenu { CopyMenuItems(markdown: shown) }
                    if !selecting {
                        HStack(spacing: 4) {
                            Image(systemName: "person.fill").font(.caption2).foregroundStyle(Tok.fg2)
                                .accessibilityLabel("You")
                            Text(clock(item.startedAt)).font(.caption2.monospacedDigit()).foregroundStyle(Tok.muted)
                            CopyButton(markdown: shown)
                        }
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .trailing)
            .padding(.leading, selecting ? 0 : 40)
            }
            .contentShape(Rectangle())
            .onTapGesture { if selecting { onSelect() } }
            .accessibilityAddTraits(selecting && selected ? .isSelected : [])
        case "agent":
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 5) {
                    AgentGlyph(agent: agent, size: 11)
                    Text(agentName(agent)).font(.caption.weight(.medium)).foregroundStyle(Tok.fg2)
                    Text(clock(item.startedAt)).font(.caption2.monospacedDigit()).foregroundStyle(Tok.muted)
                }
                .accessibilityElement(children: .combine)
                FoldedProse(text: item.text, size: 17)
                    .contextMenu { CopyMenuItems(markdown: item.text) }
                if !selecting && !item.text.isEmpty {
                    HStack(spacing: 2) {
                        CopyButton(markdown: item.text)
                        Menu {
                            CopyMenuItems(markdown: item.text)
                        } label: {
                            Image(systemName: "ellipsis").font(.footnote.weight(.medium)).foregroundStyle(Tok.muted)
                                .frame(width: 32, height: 32).contentShape(Rectangle())
                        }
                        .accessibilityLabel("More copy options")
                    }
                    .padding(.leading, -8)
                }
            }
            .padding(.vertical, 2)
            .opacity(selecting ? 0.55 : 1)
        case "error":
            Text((item.text.isEmpty ? "Error" : item.text) + ((item.`repeat` ?? 0) > 1 ? "  ×\(item.`repeat`!) · last \(relativeTime(item.endedAt ?? item.startedAt))" : ""))
                .font(.subheadline).foregroundStyle(Tok.err)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, 12).padding(.vertical, 9)
                .background(Tok.errSoft, in: RoundedRectangle(cornerRadius: 8))
                .overlay(RoundedRectangle(cornerRadius: 8).stroke(Tok.err.opacity(0.4), lineWidth: 1))
        case "reasoning":
            thinking
        case "plan":
            if let todos = parseTodos(item.text) { todoBox(todos) } else { toolLine }
        default:
            toolLine
        }
    }

    // Glyph, colour, label and right-hand meta, as DrivenChat.tsx renders a `.witem` row.
    private var row: (icon: String, color: Color, label: String, detail: String, meta: String) {
        let first = item.text.trimmingCharacters(in: .whitespacesAndNewlines).components(separatedBy: "\n").first ?? ""
        let name = item.command ?? ""
        let failIcon = ("✗", Tok.err)
        switch item.kind {
        case "command":
            let (i, c) = running ? ("●", Tok.run) : item.failed ? failIcon : ("✓", Tok.muted)
            let cmd = (name.isEmpty ? item.text : name).components(separatedBy: "\n").first ?? ""
            let meta = running ? "running" : item.failed ? "exit \(item.exitCode.map(String.init) ?? "?")" : dur > 0 ? fmtDuration(dur) : ""
            return (i, c, "", cmd, meta)
        case "fileChange":
            let fs = item.files ?? []
            let add = fs.reduce(0) { $0 + $1.add }, del = fs.reduce(0) { $0 + $1.del }
            let what = fs.count == 1 ? (fs[0].path as NSString).lastPathComponent : "\(fs.count) files"
            return ("±", Tok.need, item.status == "declined" ? "Edit declined" : "Edited", what, "+\(add) -\(del)")
        case "mcp":
            let parts = name.components(separatedBy: "__")
            let label = parts.count >= 3 && parts[0] == "mcp" ? "\(parts[1]) · \(parts[2...].joined(separator: "__"))" : (name.isEmpty ? "MCP" : name)
            return item.failed ? (failIcon.0, failIcon.1, label, first, "") : ("◆", Tok.accent, label, first, "")
        case "web":
            let fetch = name.lowercased().contains("fetch") || first.hasPrefix("http")
            return (fetch ? "↗" : "⌕", item.failed ? Tok.err : Tok.run, fetch ? "Fetch" : "Web search", first, "")
        default:
            if running { return ("●", Tok.run, name.isEmpty ? "Step" : name, first, "running") }
            if item.failed { return ("✗", Tok.err, name.isEmpty ? "Step" : name, first, item.status == "declined" ? "declined" : "") }
            switch name {
            case "Task", "Agent": return ("↳", Tok.claude, "Subagent", first, "")
            case "Read": return ("○", Tok.muted, "Read", first, "")
            case "Grep", "Glob": return ("⌕", Tok.muted, "Search", first, "")
            default: return ("·", Tok.muted, name.isEmpty ? "Step" : name, first == name ? "" : first, "")
            }
        }
    }

    /// What VoiceOver reads for a tool row: kind, state and the line, never the glyph.
    private func spokenRow(_ r: (icon: String, color: Color, label: String, detail: String, meta: String)) -> String {
        let kind = item.kind == "command" ? "Command" : item.kind == "fileChange" ? "File edit" : r.label.isEmpty ? "Step" : r.label
        let state = running ? "running" : item.failed ? "failed" : "done"
        return [kind, state, r.detail, r.meta == "running" ? "" : r.meta].filter { !$0.isEmpty }.joined(separator: ", ")
    }

    private var detail: String {
        var parts: [String] = []
        if item.kind == "command", let c = item.command, c.contains("\n") || c.count > 60 { parts.append("$ " + c) }
        if item.kind != "command", item.kind != "fileChange", !item.text.isEmpty { parts.append(item.text) }
        if let fs = item.files, !fs.isEmpty {
            parts.append(fs.map { "\($0.kind == "add" ? "new " : $0.kind == "delete" ? "deleted " : "")\($0.path)  +\($0.add) -\($0.del)" }.joined(separator: "\n"))
        }
        if let o = item.output?.trimmingCharacters(in: .whitespacesAndNewlines), !o.isEmpty { parts.append(o) }
        return parts.joined(separator: "\n\n")
    }

    /// A shell command this row ran: Bash or a ! command.
    private var copyableCommand: String? {
        guard item.kind == "command" else { return nil }
        let c = (item.command?.isEmpty == false ? item.command! : item.text).trimmingCharacters(in: .whitespacesAndNewlines)
        return c.isEmpty ? nil : c
    }

    private var isSubagent: Bool { item.kind != "command" && ["Task", "Agent"].contains(item.command ?? "") }

    @ViewBuilder private var copyMenu: some View {
        if let c = copyableCommand {
            Button { copyToPasteboard(cleanCommand(c), label: "Command copied") } label: { Label("Copy Command", systemImage: "terminal") }
        }
        if let o = item.output?.trimmingCharacters(in: .whitespacesAndNewlines), !o.isEmpty {
            Button { copyToPasteboard(o) } label: { Label("Copy Output", systemImage: "doc.on.doc") }
            Button { copyToPasteboard(isSubagent ? SlackFormat.toSlack(o) : "```\n\(o)\n```", label: "Copied for Slack") } label: {
                Label("Copy Output for Slack", systemImage: "number.square")
            }
            if let c = copyableCommand {
                Button { copyToPasteboard("```\n$ \(cleanCommand(c))\n\(o)\n```", label: "Copied as Markdown") } label: {
                    Label("Copy Command and Output", systemImage: "text.badge.plus")
                }
            }
            Button { Share.present([o]) } label: { Label("Share Output…", systemImage: "square.and.arrow.up") }
        }
        if item.kind != "command", !item.text.isEmpty {
            Button { copyToPasteboard(item.text) } label: { Label("Copy", systemImage: "doc.on.doc") }
        }
        if let fs = item.files, !fs.isEmpty {
            Button { copyToPasteboard(fs.map(\.path).joined(separator: "\n")) } label: { Label("Copy Paths", systemImage: "folder") }
        }
    }

    private var toolLine: some View {
        let r = row
        return VStack(alignment: .leading, spacing: 2) {
            Button(action: toggle) {
                HStack(spacing: 8) {
                    Text(r.icon).font(.footnote.weight(.bold)).foregroundStyle(r.color).frame(width: 16)
                        .accessibilityHidden(true)
                    HStack(spacing: 5) {
                        if !r.label.isEmpty { Text(r.label).font(.footnote.weight(.semibold)) }
                        if !r.detail.isEmpty {
                            Text(r.detail).font(item.kind == "command" || item.kind == "fileChange" ? .footnote.monospaced() : .footnote)
                        }
                    }
                    .lineLimit(1)
                    .truncationMode(.tail)
                    Spacer(minLength: 4)
                    if !r.meta.isEmpty {
                        Text(r.meta).font(.caption.monospaced()).foregroundStyle(item.failed ? Tok.err : Tok.muted)
                    }
                    Image(systemName: "chevron.right")
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(Tok.muted.opacity(0.7))
                        .rotationEffect(.degrees(expanded ? 90 : 0))
                }
                .foregroundStyle(item.failed ? Tok.err : Tok.fg2)
                .padding(.horizontal, 8)
                .frame(minHeight: 34)
                .contentShape(Rectangle())
            }
            .buttonStyle(RowPress())
            .accessibilityLabel(spokenRow(r))
            .accessibilityValue(expanded ? "Expanded" : "Collapsed")
            .background(isSubagent ? Tok.subSoft : .clear, in: RoundedRectangle(cornerRadius: Radius.row))
            .contextMenu { copyMenu }
            if expanded, isSubagent, let o = item.output, !o.isEmpty {
                VStack(alignment: .leading, spacing: 6) {
                    if !item.text.isEmpty {
                        Text(item.text).font(.footnote).foregroundStyle(Tok.fg2).lineLimit(6)
                    }
                    FoldedProse(text: o, size: 15)
                    HStack { Spacer(); CopyButton(markdown: o) }
                }
                .padding(12)
                .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Radius.box))
                .overlay(alignment: .leading) { Rectangle().fill(Tok.sub).frame(width: 3).clipShape(RoundedRectangle(cornerRadius: 2)) }
                .overlay(RoundedRectangle(cornerRadius: Radius.box).stroke(Tok.line, lineWidth: 1))
                .contextMenu { CopyMenuItems(markdown: o) }
                .padding(.leading, 24)
            } else if expanded {
                ScrollView {
                    Text(detail.isEmpty ? "No output" : detail)
                        .font(.caption.monospaced())
                        .foregroundStyle(Tok.fg)
                        .lineSpacing(2)
                        .textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.horizontal, 10).padding(.vertical, 8)
                }
                .frame(maxHeight: 320)
                .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Radius.row))
                .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
                .overlay(alignment: .topTrailing) {
                    Menu { copyMenu } label: {
                        Image(systemName: "doc.on.doc")
                            .font(.footnote.weight(.semibold))
                            .foregroundStyle(Tok.fg2)
                            .frame(width: 36, height: 36)
                            .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 8))
                    } primaryAction: {
                        if let c = copyableCommand { copyToPasteboard(cleanCommand(c), label: "Command copied") }
                        else { copyToPasteboard(detail) }
                    }
                    .padding(4)
                    .accessibilityLabel(copyableCommand == nil ? "Copy" : "Copy command")
                    .accessibilityHint("Long-press for output and Slack")
                }
                .padding(.leading, 32)
                .padding(.bottom, 4)
            }
        }
    }

    // `.wthink`: a quiet left rule; the claude-coloured star; the text opens below.
    private var thinking: some View {
        let first = item.text.trimmingCharacters(in: .whitespacesAndNewlines).components(separatedBy: "\n").first ?? ""
        return VStack(alignment: .leading, spacing: 2) {
            Button(action: toggle) {
                HStack(spacing: 8) {
                    Text("✻").font(.footnote).foregroundStyle(running ? Tok.run : Tok.claude).frame(width: 16)
                        .accessibilityHidden(true)
                    (Text(running ? "Thinking " : "Thought ").foregroundStyle(Tok.muted)
                        + Text(expanded ? "" : first).foregroundStyle(Tok.fg2))
                        .font(.footnote).italic().lineLimit(1)
                    Spacer(minLength: 4)
                    Image(systemName: "chevron.right")
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(Tok.muted.opacity(0.7))
                        .rotationEffect(.degrees(expanded ? 90 : 0))
                }
                .padding(.horizontal, 8)
                .frame(minHeight: 34)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityValue(expanded ? "Expanded" : "Collapsed")
            if expanded {
                Text(item.text.isEmpty ? "No text" : item.text)
                    .font(.subheadline).foregroundStyle(Tok.fg2).lineSpacing(3)
                    .textSelection(.enabled)
                    .padding(.leading, 30).padding(.trailing, 12).padding(.bottom, 8)
            }
        }
        .overlay(alignment: .leading) { Rectangle().fill(Tok.line2).frame(width: 2) }
    }

    // `.wtodo`: the TodoWrite checklist.
    private func todoBox(_ todos: [Todo]) -> some View {
        let done = todos.filter { $0.status == "completed" }.count
        return VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 8) {
                Text("☰").foregroundStyle(Tok.muted).accessibilityHidden(true)
                Text("Plan").foregroundStyle(Tok.fg2)
                Spacer()
                Text("\(done)/\(todos.count) done").font(Typo.mono(11.5)).foregroundStyle(Tok.muted)
            }
            .font(Typo.ui(12.5, .semibold))
            ForEach(Array(todos.enumerated()), id: \.offset) { _, t in
                HStack(alignment: .firstTextBaseline, spacing: 8) {
                    ZStack {
                        RoundedRectangle(cornerRadius: 4)
                            .fill(t.status == "completed" ? Tok.ok : .clear)
                        RoundedRectangle(cornerRadius: 4)
                            .stroke(t.status == "completed" ? Tok.ok : t.status == "in_progress" ? Tok.run : Tok.line2, lineWidth: 1.5)
                        if t.status == "completed" {
                            Text("✓").font(Typo.ui(9, .bold)).foregroundStyle(Tok.panel)
                        } else if t.status == "in_progress" {
                            Circle().fill(Tok.run).frame(width: 5, height: 5)
                        }
                    }
                    .frame(width: 14, height: 14)
                    .alignmentGuide(.firstTextBaseline) { $0[.bottom] - 3 }
                    Text(t.content)
                        .font(Typo.ui(13, t.status == "in_progress" ? .semibold : .regular))
                        .foregroundStyle(t.status == "completed" ? Tok.muted : Tok.fg)
                        .strikethrough(t.status == "completed", color: Tok.muted)
                }
            }
        }
        .padding(.horizontal, 10).padding(.top, 6).padding(.bottom, 8)
        .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
    }
}

struct Todo { var content: String; var status: String }

/// "14:05" for a unix-millis time today, else "Mar 3".
func clock(_ ms: Int64) -> String {
    guard ms > 0 else { return "" }
    let d = Date(timeIntervalSince1970: Double(ms) / 1000)
    return Calendar.current.isDateInToday(d) ? d.formatted(date: .omitted, time: .shortened) : d.formatted(.dateTime.month(.abbreviated).day())
}

/// A TodoWrite payload ({todos:[...]} or an array) or a markdown checklist; nil when the text is prose.
func parseTodos(_ text: String) -> [Todo]? {
    let t = text.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !t.isEmpty else { return nil }
    if t.hasPrefix("{") || t.hasPrefix("["), let data = t.data(using: .utf8), let j = try? JSONSerialization.jsonObject(with: data) {
        let arr = (j as? [Any]) ?? ((j as? [String: Any])?["todos"] as? [Any]) ?? ((j as? [String: Any])?["plan"] as? [Any])
        if let arr, !arr.isEmpty {
            return arr.map { x in
                if let s = x as? String { return Todo(content: s, status: "pending") }
                let o = x as? [String: Any] ?? [:]
                let st = o["status"] as? String ?? ""
                let status = st == "completed" ? "completed" : (st == "in_progress" || st == "inProgress") ? "in_progress" : "pending"
                let c = (o["status"] as? String == "in_progress" ? o["activeForm"] as? String : nil)
                    ?? o["content"] as? String ?? o["step"] as? String ?? o["text"] as? String ?? ""
                return Todo(content: c, status: status)
            }
        }
    }
    let lines = t.components(separatedBy: "\n").map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
    let re = try? NSRegularExpression(pattern: #"^(?:[-*]|\d+[.)])\s+(?:\[([ xX~>])\]\s*)?(.+)$"#)
    guard lines.count >= 2, let re else { return nil }
    var out: [Todo] = []
    for l in lines {
        let ns = l as NSString
        guard let m = re.firstMatch(in: l, range: NSRange(location: 0, length: ns.length)) else { return nil }
        let box = m.range(at: 1).location == NSNotFound ? " " : ns.substring(with: m.range(at: 1)).lowercased()
        out.append(Todo(content: ns.substring(with: m.range(at: 2)),
                        status: box == "x" ? "completed" : (box == "~" || box == ">") ? "in_progress" : "pending"))
    }
    return out
}

/// Two-finger tap toggles full screen; in full screen a long scroll up brings the bars back (iOS 18 and later).
struct FullscreenGestures: ViewModifier {
    @Binding var fullscreen: Bool
    @State private var anchor: CGFloat?
    @State private var dragging = false

    func body(content: Content) -> some View {
        if #available(iOS 18.0, *) {
            content
                .gesture(TwoFingerTap { withAnimation(.snappy) { fullscreen.toggle() } })
                .onScrollPhaseChange { _, phase in
                    dragging = phase == .interacting || phase == .decelerating
                    if !dragging { anchor = nil }
                }
                .onScrollGeometryChange(for: CGFloat.self) { $0.contentOffset.y } action: { old, new in
                    // Only a scroll the reader drives counts; layout shifts from hiding the bars do not.
                    guard fullscreen, dragging else { anchor = nil; return }
                    if new > old { anchor = new; return }
                    if let a = anchor, a - new > 160 { withAnimation(.snappy) { fullscreen = false }; anchor = nil }
                }
        } else {
            content
        }
    }
}

@available(iOS 18.0, *)
struct TwoFingerTap: UIGestureRecognizerRepresentable {
    let action: () -> Void
    func makeUIGestureRecognizer(context: Context) -> UITapGestureRecognizer {
        let g = UITapGestureRecognizer()
        g.numberOfTouchesRequired = 2
        g.cancelsTouchesInView = false
        return g
    }
    func handleUIGestureRecognizerAction(_ recognizer: UITapGestureRecognizer, context: Context) {
        if recognizer.state == .ended { action() }
    }
}

/// The chip icon for an attachment's type.
func attachmentIcon(_ mime: String) -> String {
    if mime.hasPrefix("image/") { return "photo" }
    if mime.hasPrefix("video/") { return "film" }
    if mime.hasPrefix("audio/") { return "waveform" }
    if mime.contains("zip") || mime.contains("compressed") || mime.contains("rar") || mime.contains("tar") || mime.contains("gzip") { return "doc.zipper" }
    if mime.contains("spreadsheet") || mime.contains("excel") || mime == "text/csv" { return "tablecells" }
    return "doc"
}

/// Find in Chat and streaming follow, kept apart so the chat body stays small enough for the type checker.
private struct FindFollow: ViewModifier {
    let view: ThreadChatView
    let proxy: ScrollViewProxy
    func body(content: Content) -> some View {
        let f = view.findState
        content
            .onChange(of: f.text) { _, _ in view.onFindText(proxy) }
            .onChange(of: f.at) { _, _ in view.jump(proxy) }
            .onChange(of: f.hits) { _, n in view.clampFind(n) }
            // A streamed reply grows one item: follow its text, not only new ids.
            .onChange(of: view.lastLen) { _, _ in view.follow(proxy); if f.on { view.refreshFind() } }
            .onChange(of: f.on) { _, _ in view.refreshFind() }
            .safeAreaInset(edge: .top, spacing: 0) { if f.on { view.findBarView } }
            .environment(\.chatAPI, view.chatAPI)
    }
}

/// Thread menu item: alert once when this thread's turn ends, even with "Finished" alerts off.
struct DoneBellItem: View {
    @Environment(AppStore.self) private var store
    let threadID: String
    var body: some View {
        let on = store.doneWatchTick >= 0 && DoneWatch.has(threadID)
        Button {
            DoneWatch.set(threadID, !on)
            store.doneWatchTick += 1
        } label: {
            Label(on ? "Stop Alert When Done" : "Alert Me When Done", systemImage: on ? "bell.slash" : "bell.badge")
        }
    }
}

/// Composer chip: the same bell, shown while the agent works.
struct DoneBellChip: View {
    @Environment(AppStore.self) private var store
    let threadID: String
    var body: some View {
        let on = store.doneWatchTick >= 0 && DoneWatch.has(threadID)
        Button {
            DoneWatch.set(threadID, !on)
            store.doneWatchTick += 1
        } label: {
            Label(on ? "Alert when done: on" : "Alert me when done", systemImage: on ? "bell.fill" : "bell")
                .font(.footnote.weight(.medium))
                .foregroundStyle(on ? Tok.accent : Tok.fg2)
                .frame(minHeight: 44)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .sensoryFeedback(.selection, trigger: on)
        .accessibilityValue(on ? "On" : "Off")
    }
}

/// Last item read per thread, in one UserDefaults entry kept to the 500 newest threads.
enum ChatSeen {
    private static let key = "chat.seenAll"
    static func get(_ id: String) -> Int64 {
        if let v = (UserDefaults.standard.dictionary(forKey: key)?[id] as? Double) { return Int64(v) }
        return Int64(UserDefaults.standard.double(forKey: "chat.seen:" + id)) // before the single entry
    }
    static func set(_ id: String, _ at: Int64) {
        var all = UserDefaults.standard.dictionary(forKey: key) as? [String: Double] ?? [:]
        all[id] = Double(at)
        if all.count > 500 {
            for (k, _) in all.sorted(by: { $0.value < $1.value }).prefix(all.count - 500) { all[k] = nil }
        }
        UserDefaults.standard.set(all, forKey: key)
        UserDefaults.standard.removeObject(forKey: "chat.seen:" + id)
    }
}

/// A terminal waiting on a first-run menu: the menu's own options, then the thread once the agent links.
struct HostWaitCard: View {
    @Environment(AppStore.self) private var store
    let hostID: String
    /// Started by Resume for the thread on screen: on link, stay here instead of opening the thread again.
    var resumed = false
    @State private var prompt: OHostPrompt?
    @State private var tail: [String] = []
    @State private var answering = false
    @State private var error: String?
    @State private var gone = false

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            if let p = prompt {
                Label(p.kind == "trust" ? "\(agentName(p.agent)) asks whether you trust this folder" : (p.title ?? "\(agentName(p.agent)) asks a question"),
                      systemImage: p.kind == "trust" ? "lock.shield" : "questionmark.circle")
                    .font(.headline).foregroundStyle(Tok.fg)
                if let f = p.folder {
                    Text(f).font(.caption.monospaced()).foregroundStyle(Tok.muted).lineLimit(1).truncationMode(.head)
                }
                if let error {
                    Label(error, systemImage: "exclamationmark.triangle.fill").font(.caption).foregroundStyle(Tok.err)
                }
                VStack(spacing: 8) {
                    // Deny-like options go last and red, whatever order the terminal lists them in.
                    ForEach(p.options.filter { !isDeny($0) } + p.options.filter(isDeny), id: \.id) { o in
                        Button { Task { await answer(o.id) } } label: { Text(o.label).multilineTextAlignment(.center) }
                            .buttonStyle(.am(isDeny(o) ? .deny : .allow, big: true, full: true))
                    }
                }
                .disabled(answering)
            } else {
                HStack(spacing: 8) {
                    if !gone { ProgressView() }
                    Text(gone ? "This terminal closed before the agent started." : "Starting. The thread opens when the agent links its session.")
                        .font(.subheadline).foregroundStyle(Tok.muted)
                }
                if !tail.isEmpty {
                    Text(tail.suffix(12).joined(separator: "\n"))
                        .font(.caption.monospaced()).foregroundStyle(Tok.fg2)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(10)
                        .background(Tok.panel2, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                }
            }
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(prompt != nil ? Tok.needSoft : Tok.panel, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke(prompt != nil ? Tok.need : Tok.line, lineWidth: 1))
        .task(id: hostID) { await poll() }
    }

    private func isDeny(_ o: OHostPrompt.Option) -> Bool {
        let l = o.label.lowercased()
        return o.id == "deny" || o.id == "cancel" || l.hasPrefix("no") || l.contains("exit") || l.contains("cancel")
    }

    private func poll() async {
        while !Task.isCancelled {
            do {
                let h = try await APIClient.shared.hostInfo(hostID)
                gone = false
                if let aid = h.agentId, !aid.isEmpty {
                    await store.loadThreads()
                    if resumed { await store.loadNeedsYou() } else { store.openThread(aid) }
                    return
                }
                if !answering, h.prompt != prompt { prompt = h.prompt; error = nil }
                tail = h.screenTail ?? []
            } catch let e as APIError where e.status == 404 {
                gone = true; prompt = nil
            } catch {}
            try? await Task.sleep(nanoseconds: 1_500_000_000)
        }
    }

    private func answer(_ option: String) async {
        answering = true
        defer { answering = false }
        do {
            try await APIClient.shared.answerHost(hostID, option: option)
            prompt = nil
            await store.loadNeedsYou()
        } catch {
            self.error = error.localizedDescription
        }
    }
}
