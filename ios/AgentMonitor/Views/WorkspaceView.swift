import SwiftUI

// Home: what needs you first (answerable in one tap), then what is running, then recent threads.
struct WorkspaceView: View {
    @Environment(AppStore.self) private var store
    @State private var query = ""
    @State private var settledLimit = 100
    @State private var peerBg: [PeerBgItem] = []
    @State private var swipeHaptic = 0
    @Environment(\.horizontalSizeClass) private var sizeClass
    @SceneStorage("workspace.threadID") private var savedThread = ""
    @ScaledMetric(relativeTo: .body) private var bottomClearance: CGFloat = 150

    var body: some View {
        Group {
            if sizeClass == .regular { splitLayout } else { stackLayout }
        }
        .onChange(of: store.workspacePath.first) { _, id in
            if let id, LinkedAgentsPage.threadID(fromRoute: id) == nil { savedThread = id } else if id == nil { savedThread = "" }
        }
        .task {
            if store.workspacePath.isEmpty, !savedThread.isEmpty { store.workspacePath = [savedThread] }
        }
    }

    private var stackLayout: some View {
        @Bindable var store = store
        return NavigationStack(path: $store.workspacePath) {
            homeList
            .navigationDestination(for: String.self) { id in destination(id) }
        }
    }

    /// iPad: sidebar list, chat detail (workspacePath.first), Needs you inspector.
    private var splitLayout: some View {
        @Bindable var store = store
        let detailPath = Binding<[String]>(
            get: { Array(store.workspacePath.dropFirst()) },
            set: { if let f = store.workspacePath.first { store.workspacePath = [f] + $0 } }
        )
        return NavigationSplitView {
            homeList
        } detail: {
            NavigationStack(path: detailPath) {
                Group {
                    if let id = store.workspacePath.first {
                        destination(id).id(id)
                    } else {
                        ContentUnavailableView("Select a thread", systemImage: "bubble.left.and.text.bubble.right")
                            .background(Tok.bg)
                    }
                }
                .navigationDestination(for: String.self) { id in destination(id) }
            }
            .inspector(isPresented: $store.showNeedsInspector) {
                ScrollView { NeedsCards().padding(12) }
                    .background(Tok.bg)
                    .navigationTitle("Needs you")
                    .inspectorColumnWidth(min: 300, ideal: 360, max: 440)
            }
        }
    }

    @ViewBuilder private func destination(_ id: String) -> some View {
        if let tid = LinkedAgentsPage.threadID(fromRoute: id) {
            LinkedAgentsPage(threadID: tid)
        } else {
            ThreadChatView(threadID: id)
        }
    }

    private var homeList: some View {
        let groups = store.threadGroups()
        return Group {
            ScrollViewReader { proxy in
            List {
                if let err = store.threadsError {
                    Section { InlineError(message: err).listRowSeparator(.hidden) }
                        .listRowBackground(Tok.bg)
                }
                StaleNotice()
                ProfileExpiryBanner()
                if query.isEmpty { needsYou(groups[.need] ?? []).id("needs") }
                if query.isEmpty { backgroundSection }
                let searching = !query.isEmpty
                let working = filtered(groups[.working] ?? [])
                if !working.isEmpty {
                    FoldSection(ThreadGroup.working.label, key: "home.working", forceOpen: searching) {
                        Text("\(working.count)")
                    } content: {
                        ForEach(working) { t in row(t, .working) }
                    }
                }
                if searching {
                    let need = filtered(groups[.need] ?? [])
                    if !need.isEmpty {
                        FoldSection(ThreadGroup.need.label, key: "home.need", tint: Tok.need, forceOpen: true) {
                            Text("\(need.count)")
                        } content: {
                            ForEach(need) { t in row(t, .need) }
                        }
                    }
                }
                let ready = filtered(groups[.ready] ?? [])
                if !ready.isEmpty {
                    FoldSection(ThreadGroup.ready.label, key: "home.ready", forceOpen: searching) {
                        Text("\(ready.count)")
                    } content: {
                        ForEach(ready) { t in row(t, .ready) }
                    }
                }
                let settled = filtered(groups[.settled] ?? [])
                if !settled.isEmpty {
                    FoldSection(ThreadGroup.settled.label, key: "home.settled", foldedByDefault: true, forceOpen: searching) {
                        Text("\(settled.count)")
                    } content: {
                        ForEach(settled.prefix(settledLimit)) { t in row(t, .settled) }
                        if settled.count > settledLimit {
                            Button("Show older (\(settled.count - settledLimit) more)") { settledLimit += 100 }
                                .font(.subheadline.weight(.medium)).frame(minHeight: 44)
                                .listRowBackground(Tok.bg)
                        }
                    }
                }
                // In the list, not an overlay, so it never covers the Usage section.
                if !searching && store.threads.isEmpty && store.threadsError == nil && store.approvals.isEmpty {
                    Section {
                        if store.threadsLoaded {
                            ContentUnavailableView {
                                Label("No threads yet", systemImage: "bubble.left.and.text.bubble.right")
                            } description: {
                                Text("Agent sessions on the Mac appear here. Start one with the compose button.")
                            } actions: {
                                Button("New Thread") { store.newThread() }.buttonStyle(.borderedProminent)
                            }
                        } else {
                            HStack(spacing: 8) {
                                ProgressView()
                                Text("Loading threads").font(.footnote).foregroundStyle(Tok.muted)
                            }
                            .frame(maxWidth: .infinity)
                            .padding(.vertical, 12)
                        }
                    }
                    .listRowBackground(Tok.bg)
                    .listRowSeparator(.hidden)
                }
                if !searching && store.olderCount > 0 {
                    Section {
                        Button {
                            Task { await store.loadOlderThreads() }
                        } label: {
                            HStack(spacing: 8) {
                                if store.loadingOlder { ProgressView() }
                                Text("Show older threads (\(store.olderCount))")
                                Spacer(minLength: 8)
                                Image(systemName: "chevron.right").font(.footnote.weight(.semibold)).foregroundStyle(Tok.muted)
                                    .accessibilityHidden(true)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                        }
                        .disabled(store.loadingOlder)
                        .font(.subheadline.weight(.medium)).frame(minHeight: 44)
                    }
                    .listRowBackground(Tok.bg)
                }
                if searching {
                    MessageSearchRows(query: query)
                    Button { store.showSearch = true } label: {
                        Label("Search all transcripts", systemImage: "doc.text.magnifyingglass").frame(minHeight: 44)
                    }
                    .listRowBackground(Tok.bg)
                }
                if !searching {
                    RunStarterSection()
                        .listRowBackground(Tok.bg)
                        .listRowSeparator(.hidden)
                        .listRowInsets(EdgeInsets(top: 8, leading: 16, bottom: 8, trailing: 16))
                    FoldSection("Usage", key: "home.usage") {
                        UsageStrip()
                            .listRowBackground(Tok.bg)
                            .listRowSeparator(.hidden)
                    }
                }
            }
            .listStyle(.plain)
            // Room for the compose button (58 + 12) and the search field; scales with text size.
            .contentMargins(.bottom, bottomClearance, for: .scrollContent)
            .scrollContentBackground(.hidden)
            .background(Tok.bg)
            .onChange(of: store.needsScrollTick) { _, _ in withAnimation { proxy.scrollTo("needs", anchor: .top) } }
            .onChange(of: store.focusApproval) { _, id in
                if id != nil { withAnimation { proxy.scrollTo("needs", anchor: .top) } }
            }
            }
            .overlay(alignment: .bottomTrailing) {
                if (sizeClass == .regular || store.workspacePath.isEmpty) && query.isEmpty { composeFAB }
            }

            .searchable(text: $query, prompt: "Search threads")
            .navigationTitle(sizeClass == .regular ? "Agent Monitor" : "Threads")
            .sensoryFeedback(.impact(weight: .medium), trigger: swipeHaptic)
            .toolbar {
                ToolbarItem(placement: .topBarLeading) { ConnectionChip(onlyWhenDown: true) }
                if store.manyMachines {
                    ToolbarItem(placement: .topBarTrailing) { MachineFilterMenu() }
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button { store.showTasks = true } label: {
                        Image(systemName: store.reviewTasks > 0 ? "checklist.checked" : "checklist")
                            .overlay(alignment: .topTrailing) {
                                if store.reviewTasks > 0 { Circle().fill(Tok.need).frame(width: 7, height: 7).offset(x: 3, y: -2) }
                            }
                    }
                    .accessibilityLabel(store.reviewTasks > 0 ? "Tasks, \(store.reviewTasks) to review" : "Tasks")
                }
                if sizeClass == .regular {
                    ToolbarItem(placement: .topBarTrailing) {
                        Button { store.showAlerts = true } label: {
                            Image(systemName: store.alertsUnread > 0 ? "bell.badge" : "bell")
                        }
                        .accessibilityLabel(store.alertsUnread > 0 ? "Alerts, \(store.alertsUnread) unread" : "Alerts")
                    }
                    ToolbarItem(placement: .topBarTrailing) {
                        Button { store.showSettings = true } label: {
                            Image(systemName: store.pendingTalks.isEmpty ? "gearshape" : "gearshape.fill")
                        }
                        .accessibilityLabel("Settings")
                    }
                }
            }
            .refreshable {
                await store.loadFleet()
                await store.loadThreads()
                await store.loadApprovals()
            }
            .sheet(isPresented: Binding(get: { store.approvalSheet != nil }, set: { if !$0 { store.approvalSheet = nil } })) {
                if let id = store.approvalSheet {
                    ApprovalSheet(id: id)
                        .presentationDetents([.medium, .large])
                        .amSheet()
                }
            }
            .task {
                // Threads of the other machines: every 15 s while the list shows.
                while !Task.isCancelled {
                    await store.loadFleet()
                    peerBg = await PeerBgItem.load(store.fleetMachines)
                    try? await Task.sleep(nanoseconds: 15_000_000_000)
                }
            }
            .task {
                // Session events reload the list too; this catches what no event announces.
                while !Task.isCancelled {
                    await store.refreshThreadsIfStale(30)
                    try? await Task.sleep(nanoseconds: 30_000_000_000)
                }
            }
        }
    }

    private var composeFAB: some View {
        Button { store.newThread() } label: {
            Image(systemName: "square.and.pencil")
                .font(.title2.weight(.semibold))
                .foregroundStyle(Tok.onAccent)
                .frame(width: 58, height: 58)
                .background(Tok.accent, in: Circle())
                .shadow(color: .black.opacity(0.25), radius: 8, y: 4)
        }
        .padding(.trailing, 20)
        .padding(.bottom, 12)
        .hoverEffect(.lift)
        .accessibilityLabel("New thread")
    }

    /// Every waiting request as a card you answer here, then threads that wait with no card; hidden when nothing waits.
    /// Every running background task on this Mac, one card per session; the name opens the thread.
    @ViewBuilder private var backgroundSection: some View {
        let live = store.sessionsByID.values
            .filter { $0.state != .completed && $0.state != .abandoned && !($0.bgRunning ?? []).isEmpty }
            .sorted { ($0.bgRunning?.first?.startedAt ?? 0) < ($1.bgRunning?.first?.startedAt ?? 0) }
        if !live.isEmpty || !peerBg.isEmpty {
            FoldSection("Background", key: "home.bg.v2", foldedByDefault: true) {
                Text("\(live.reduce(0) { $0 + ($1.bgRunning?.count ?? 0) } + peerBg.reduce(0) { $0 + $1.runs.count })")
            } content: {
                ForEach(peerBg) { p in
                    VStack(alignment: .leading, spacing: 6) {
                        Text("\(p.title) · \(p.machine)").font(.footnote.weight(.semibold)).foregroundStyle(Tok.fg2).lineLimit(1)
                        BgRunsCard(api: .peer(p.machine), sessionID: p.session, runs: p.runs)
                    }
                    .listRowBackground(Tok.bg)
                    .listRowSeparator(.hidden)
                    .listRowInsets(EdgeInsets(top: 6, leading: 16, bottom: 6, trailing: 16))
                }
                ForEach(live) { s in
                    VStack(alignment: .leading, spacing: 6) {
                        Button { store.openThread(store.threadOf[s.id] ?? s.id) } label: {
                            Text(s.title ?? s.project).font(.footnote.weight(.semibold)).foregroundStyle(Tok.fg2).lineLimit(1)
                        }
                        .buttonStyle(.plain)
                        BgRunsCard(api: .shared, sessionID: s.id, runs: s.bgRunning ?? [])
                    }
                    .listRowBackground(Tok.bg)
                    .listRowSeparator(.hidden)
                    .listRowInsets(EdgeInsets(top: 6, leading: 16, bottom: 6, trailing: 16))
                }
            }
        }
    }

    @ViewBuilder private func needsYou(_ need: [V3Thread]) -> some View {
        let cardThreads = Set(store.needsYouItems.compactMap { store.threadID(of: $0) })
        let waiting = need.filter { store.approvals(forThread: $0).isEmpty && !cardThreads.contains($0.id) }
        let remote = store.remoteForHome.flatMap { m in store.remoteNeeds[m.id] ?? [] }.count
        let n = store.needsYouItems.count + waiting.count + remote
        if n > 0 {
            Section {
                NeedsCards()
                    .listRowBackground(Tok.bg)
                    .listRowSeparator(.hidden)
                    .listRowInsets(EdgeInsets(top: 6, leading: 16, bottom: 6, trailing: 16))
                ForEach(waiting) { t in row(t, .need) }
            } header: {
                Text("Needs you · \(n)")
                    .font(Typo.ui(sizeClass, compact: 14, regular: 12, sizeClass == .compact ? .semibold : .medium))
                    .foregroundStyle(Tok.need)
                    .textCase(nil)
            }
        }
    }

    private func row(_ t: V3Thread, _ g: ThreadGroup) -> some View {
        let resume = resumeCommand(tool: t.agent, sessionID: nativeID(t), cwd: t.cwd, configDir: store.claudeDirs[t.profile ?? ""])
        let selected = sizeClass == .regular && store.workspacePath.first == t.id
        return ThreadRow(t: t, group: g, selected: selected)
            .background {
                if sizeClass == .regular { Color.clear } else { NavigationLink(value: t.id) { EmptyView() }.opacity(0) }
            }
            .contentShape(Rectangle())
            .simultaneousGesture(TapGesture().onEnded { store.workspacePath = [t.id] }, including: sizeClass == .regular ? .all : .subviews)
            .hoverEffect(.highlight)
            .listRowSeparator(.hidden)
            .listRowBackground(
                Tok.bg.overlay(
                    RoundedRectangle(cornerRadius: 6, style: .continuous)
                        .fill(selected ? Tok.chipActive : Color.clear)
                        .padding(.horizontal, 8)
                        .padding(.vertical, 1)
                )
            )
            .listRowInsets(EdgeInsets(top: 0, leading: 16, bottom: 0, trailing: 16))
            .swipeActions(edge: .trailing) {
                if t.machine == nil {
                    if g == .working {
                        Button(role: .destructive) {
                            swipeHaptic += 1
                            Task { await stopThread(t) }
                        } label: {
                            Label("Stop", systemImage: "stop.fill")
                        }
                        .tint(Tok.err)
                    } else if let stopped = stoppedCursorItem(for: t) {
                        Button {
                            swipeHaptic += 1
                            Task { await resumeCursorThread(stopped) }
                        } label: {
                            Label("Resume", systemImage: "play.fill")
                        }
                        .tint(Tok.ok)
                    }
                    let settled = g == .settled && t.activeSnoozeUntil == nil && (t.isDriven || t.isMarkedSettled)
                    Button { Task { await toggleSettle(t, settle: !settled) } } label: {
                        Label(settled ? "Unsettle" : "Settle", systemImage: settled ? "arrow.uturn.backward" : "checkmark.circle")
                    }
                    .tint(Tok.muted)
                    Button { Task { await snoozeThread(t, hours: 1) } } label: {
                        Label(t.activeSnoozeUntil != nil ? "Unsnooze" : "Snooze 1h", systemImage: "moon.zzz")
                    }
                    .tint(Tok.need)
                    Button {
                        store.taskDraft = TaskDraft(title: t.name, body: "Follow-up of the thread \"\(t.name)\" (\(t.id)).", cwd: t.cwd)
                        store.showTasks = true
                    } label: { Label("Add as Task…", systemImage: "checklist") }
                }
                if let resume {
                    Button { copyToPasteboard(resume, label: "Resume command copied") } label: {
                        Label("Resume", systemImage: "terminal")
                    }
                    .tint(Tok.accent)
                }
            }
            .swipeActions(edge: .leading) {
                if t.machine == nil {
                    Button { Task { await togglePin(t) } } label: {
                        Label(t.isPinned ? "Unpin" : "Pin", systemImage: t.isPinned ? "pin.slash" : "pin")
                    }
                    .tint(Tok.accent)
                }
                Button { store.newThread(in: t.cwd) } label: { Label("New Here", systemImage: "square.and.pencil") }
                    .tint(Tok.ok)
            }
            .contextMenu {
                Button { store.workspacePath = [t.id] } label: { Label("Open", systemImage: "bubble.left") }
                if t.machine == nil {
                    let settled = g == .settled && t.activeSnoozeUntil == nil && (t.isDriven || t.isMarkedSettled)
                    Button { Task { await togglePin(t) } } label: {
                        Label(t.isPinned ? "Unpin" : "Pin", systemImage: t.isPinned ? "pin.slash" : "pin")
                    }
                    Button { Task { await toggleSettle(t, settle: !settled) } } label: {
                        Label(settled ? "Unsettle" : "Settle", systemImage: settled ? "arrow.uturn.backward" : "checkmark.circle")
                    }
                    if t.activeSnoozeUntil != nil {
                        Button { Task { await unsnoozeThread(t) } } label: { Label("Unsnooze", systemImage: "bell") }
                    } else {
                        Menu {
                            Button("1 hour") { Task { await snoozeThread(t, hours: 1) } }
                            Button("Tomorrow 9 AM") { Task { await snoozeThread(t, tomorrow9: true) } }
                        } label: { Label("Snooze", systemImage: "moon.zzz") }
                    }
                }
                Button { store.newThread(in: t.cwd) } label: { Label("New Thread in \(t.repoName)", systemImage: "square.and.pencil") }
                if let resume {
                    Button { copyToPasteboard(resume, label: "Resume command copied") } label: { Label("Copy Resume Command", systemImage: "terminal") }
                }
                if !t.cwd.isEmpty {
                    Button { copyToPasteboard(t.cwd, label: "Path copied") } label: { Label("Copy Folder Path", systemImage: "folder") }
                }
            } preview: {
                ThreadRow(t: t, group: g).environment(store).padding(8).frame(width: 340).background(Tok.bg)
            }
    }

    private func markIDs(_ t: V3Thread) -> [String] {
        Array(Set([t.id] + t.sessionIDs))
    }

    private func drivenKey(_ t: V3Thread) -> String {
        (t.drivenId?.isEmpty == false ? t.drivenId! : nil) ?? t.id
    }

    private func stoppedCursorItem(for t: V3Thread) -> NeedsYouItem? {
        let sids = Set(t.sessionIDs)
        return store.needsYouItems.first { it in
            it.kind == "error" && it.answerable && it.promptKey?.hasPrefix("cursor-resume:") == true
                && ((it.sessionId.map { sids.contains($0) } ?? false) || it.threadId == t.id)
        }
    }

    private func stopThread(_ t: V3Thread) async {
        do {
            if t.isDriven {
                try await APIClient.shared.drivenInterrupt(drivenKey(t), cascade: true)
            } else if let sid = t.latestSession {
                let s = store.sessionsByID[sid]
                if sid.hasPrefix("cursor:"), !store.hasPane(sid), s?.isCursorCliChat != true {
                    try await APIClient.shared.cursorStop(sid)
                } else if s?.entrypoint == "claude-desktop" || s?.entrypoint == "local-agent" {
                    try await APIClient.shared.claudeDeskStop(sid)
                } else {
                    try await APIClient.shared.cancel(sid)
                }
            }
            ToastCenter.shared.show("Stop sent", icon: "stop.circle")
            await store.loadThreads()
        } catch {
            ToastCenter.shared.show("Could not stop: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func resumeCursorThread(_ it: NeedsYouItem) async {
        guard let sid = it.sessionId ?? it.threadId, !sid.isEmpty else { return }
        do {
            let already = try await APIClient.shared.cursorResume(sid, key: it.promptKey)
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
            ToastCenter.shared.show(already ? "Already running in Cursor" : "Resumed in Cursor", icon: "play.circle.fill")
            await store.loadNeedsYou()
        } catch let e as APIError where e.status == 409 {
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
            ToastCenter.shared.show("Already resolved", icon: "checkmark.circle")
            await store.loadNeedsYou()
        } catch {
            ToastCenter.shared.show("Could not resume: \(error.localizedDescription)", icon: "xmark.octagon")
            await store.restoreNeedsYou(key: it.key, promptKey: it.promptKey)
        }
    }

    private func togglePin(_ t: V3Thread) async {
        let next = !t.isPinned
        do {
            if t.isDriven { try await APIClient.shared.drivenPin(drivenKey(t), pinned: next) }
            else { try await APIClient.shared.markThread(ids: markIDs(t), pinned: next) }
            ToastCenter.shared.show(next ? "Pinned" : "Unpinned", icon: next ? "pin.fill" : "pin.slash")
            await store.loadThreads()
        } catch {
            ToastCenter.shared.show("Could not update pin: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func toggleSettle(_ t: V3Thread, settle: Bool) async {
        do {
            if t.isDriven { try await APIClient.shared.drivenSettle(drivenKey(t), settled: settle) }
            else { try await APIClient.shared.markThread(ids: markIDs(t), settled: settle) }
            ToastCenter.shared.show(settle ? "Settled" : "Unsettled", icon: settle ? "checkmark.circle" : "arrow.uturn.backward")
            await store.loadThreads()
        } catch {
            ToastCenter.shared.show("Could not update thread: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func snoozeThread(_ t: V3Thread, hours: Int = 1, tomorrow9: Bool = false) async {
        if t.activeSnoozeUntil != nil && !tomorrow9 { await unsnoozeThread(t); return }
        let until: Int64
        if tomorrow9 {
            let cal = Calendar.current
            let base = cal.date(byAdding: .day, value: 1, to: Date()) ?? Date().addingTimeInterval(86400)
            let d = cal.date(bySettingHour: 9, minute: 0, second: 0, of: base) ?? base
            until = Int64(d.timeIntervalSince1970 * 1000)
        } else {
            until = Int64((Date().timeIntervalSince1970 + Double(hours) * 3600) * 1000)
        }
        do {
            if t.isDriven { try await APIClient.shared.drivenSnooze(drivenKey(t), until: until) }
            else { try await APIClient.shared.markThread(ids: markIDs(t), snoozedUntil: until) }
            ToastCenter.shared.show(tomorrow9 ? "Snoozed until tomorrow 9 AM" : "Snoozed for \(hours)h", icon: "moon.zzz")
            await store.loadThreads()
        } catch {
            ToastCenter.shared.show("Could not snooze: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func unsnoozeThread(_ t: V3Thread) async {
        do {
            if t.isDriven { try await APIClient.shared.drivenSnooze(drivenKey(t), until: 0) }
            else { try await APIClient.shared.markThread(ids: markIDs(t), snoozedUntil: 0) }
            ToastCenter.shared.show("Unsnoozed", icon: "bell")
            await store.loadThreads()
        } catch {
            ToastCenter.shared.show("Could not unsnooze: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func nativeID(_ t: V3Thread) -> String {
        String((t.latestSession ?? "").split(separator: ":", maxSplits: 1).last ?? "")
    }

    private func filtered(_ rows: [V3Thread]) -> [V3Thread] {
        let q = query.trimmingCharacters(in: .whitespaces).lowercased()
        guard !q.isEmpty else { return rows }
        return rows.filter { t in
            [t.name, t.repoName, t.ref ?? "", t.agent, t.machine ?? ""].contains { $0.lowercased().contains(q) }
        }
    }
}

/// Picks which machine's threads the list shows; only there with two or more machines.
struct MachineFilterMenu: View {
    @Environment(AppStore.self) private var store
    var body: some View {
        @Bindable var store = store
        Menu {
            Picker("Machine", selection: $store.machineFilter) {
                Text("All Machines").tag("")
                ForEach(store.fleetMachines) { m in
                    Text(m.isSelf ? "Main Mac" : m.online ? m.name : "\(m.name) (offline)").tag(m.name)
                }
            }
        } label: {
            Image(systemName: "desktopcomputer")
                .symbolVariant(store.machineFilter.isEmpty ? .none : .fill)
        }
        .accessibilityLabel(store.machineFilter.isEmpty ? "All machines" : "Only \(store.machineFilter)")
    }
}

/// The compose button every tab shows in its navigation bar.
struct ComposeButton: View {
    @Environment(AppStore.self) private var store
    var body: some View {
        Button { store.newThread() } label: {
            Image(systemName: "square.and.pencil").fontWeight(.semibold)
        }
        .accessibilityLabel("New thread")
    }
}

/// Error line for list sections.
struct InlineError: View {
    @Environment(AppStore.self) private var store: AppStore?
    let message: String
    private var unauthorized: Bool { message.lowercased() == "unauthorized" || message.contains("HTTP 401") || message.hasPrefix("This device is not allowed") }
    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Label(unauthorized ? "The daemon needs this phone's token." : message, systemImage: "exclamationmark.triangle.fill")
                .font(.footnote)
                .foregroundStyle(Tok.err)
            if unauthorized, let store {
                Button("Pair in Settings") { store.tab = .settings }
                    .font(.footnote.weight(.semibold))
                    .buttonStyle(.borderless)
                    .padding(.leading, 26)
            }
        }
        .padding(.vertical, 4)
    }
}

struct ThreadRow: View {
    @Environment(AppStore.self) private var store
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.horizontalSizeClass) private var sizeClass
    @ScaledMetric(relativeTo: .footnote) private var dotBaselineOffset: CGFloat = 4.5
    @ScaledMetric(relativeTo: .callout) private var compactDotBaselineOffset: CGFloat = 5.5
    @ScaledMetric(relativeTo: .body) private var compactDotWidth: CGFloat = 10
    let t: V3Thread
    let group: ThreadGroup
    var selected = false
    private var isCompact: Bool { sizeClass == .compact }

    private var dot: Color? {
        switch group {
        case .need: return Tok.need
        case .working: return Tok.run
        default: return t.isDriven && t.status == "error" ? Tok.err : nil
        }
    }

    /// One quiet line: what it waits for or does now, else the repo.
    private var subtitle: String {
        if group == .need, t.machine != nil {
            return t.state == .awaitingInput ? "Waiting for a reply" : "Needs you"
        }
        if group == .need {
            if let a = store.approvals(forThread: t).first { return a.kind == "permission" ? "Wants to run \(a.displayTool)" : a.summary }
            if t.isDriven && t.status == "error" { return "Stopped with an error" }
            if store.usesNeedsYou {
                let it = store.needsYouItem(forThread: t)
                switch it?.kind {
                case "mcp": return "Asks permission for a tool"
                case "question": return it?.question?.isPlan == true ? "Has a plan to review" : "Asks a question"
                case "prompt":
                    if it?.promptKey?.hasPrefix("claude-wait:") == true {
                        return "Asks in Claude Desktop"
                    }
                    return (it?.promptKey?.hasPrefix("cursor-wait:") == true || agentKey(it?.agent ?? "") == "cursor")
                        ? "Waits for approval in Cursor" : "Asks in the terminal"
                default: return "Needs you"
                }
            }
            let st = store.liveState(t)
            if st == .awaitingInput { return "Waiting for your reply" }
            return agentKey(t.agent) == "cursor" ? "Waits for approval in Cursor" : "Waiting in the terminal"
        }
        if group == .working, let l = t.liveActivity, !l.isEmpty { return l }
        let place = t.isDriven ? "Thread" : (t.latestSession.flatMap { store.sessionsByID[$0] }?.placeText ?? "")
        return place.isEmpty ? t.repoName : "\(place) · \(t.repoName)"
    }

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            ZStack {
                if let dot {
                    let dotSize: CGFloat = isCompact ? 7 : 5
                    if group == .working { WorkingPulse(size: dotSize) } else { StatusDot(color: dot, size: dotSize) }
                }
            }
            .frame(width: isCompact ? compactDotWidth : 8)
            .alignmentGuide(.firstTextBaseline) { $0.height / 2 + (isCompact ? compactDotBaselineOffset : dotBaselineOffset) }
            VStack(alignment: .leading, spacing: 2) {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    if t.isPinned {
                        Image(systemName: "pin.fill").font(.caption2).foregroundStyle(Tok.accent)
                            .accessibilityLabel("Pinned")
                    }
                    Text(t.name)
                        .font(isCompact
                              ? Typo.ui(16, group == .settled ? .regular : .medium)
                              : Typo.ui(13, group == .need ? .medium : .regular))
                        .foregroundStyle(selected || group == .need ? Tok.fg : Tok.fg2)
                        .lineLimit(isCompact
                                   ? (dynamicTypeSize.isAccessibilitySize ? nil : 2)
                                   : (dynamicTypeSize.isAccessibilitySize ? 2 : 1))
                    Spacer(minLength: 4)
                    Text(relativeTime(t.lastAt)).font(Typo.ui(sizeClass, compact: 14, regular: 12)).monospacedDigit().foregroundStyle(Tok.muted)
                }
                HStack(spacing: 5) {
                    AgentGlyph(agent: t.agent, size: isCompact ? 14 : 12)
                    ProjectGlyph(name: t.repoName, cwd: t.machine == nil ? t.cwd : nil, size: isCompact ? 14 : 12)
                    if let m = t.machine {
                        Text(m)
                            .font(.caption2.weight(.semibold))
                            .padding(.horizontal, 5).padding(.vertical, 1)
                            .foregroundStyle(Tok.accent)
                            .background(Tok.accentSoft, in: RoundedRectangle(cornerRadius: 4))
                            .accessibilityLabel("on \(m)")
                    }
                    if let p = t.profile, !p.isEmpty {
                        Text(p)
                            .font(.caption2.weight(.semibold))
                            .padding(.horizontal, 5).padding(.vertical, 1)
                            .foregroundStyle(Tok.fg2)
                            .overlay(RoundedRectangle(cornerRadius: 4).stroke(Tok.muted.opacity(0.6), lineWidth: 1))
                            .accessibilityLabel("Claude login \(p)")
                    }
                    if group == .working || group == .need, subtitle != t.repoName {
                        Text(t.repoName).foregroundStyle(Tok.muted)
                        Text("·").foregroundStyle(Tok.muted)
                    }
                    Text(subtitle)
                        .foregroundStyle(group == .need ? Tok.need : group == .working ? Tok.fg2 : Tok.muted)
                        .lineLimit(isCompact && dynamicTypeSize.isAccessibilitySize ? nil : 1)
                }
                .font(Typo.ui(sizeClass, compact: 14, regular: 12))
                .lineLimit(isCompact && dynamicTypeSize.isAccessibilitySize ? nil : 1)
            }
        }
        .padding(.vertical, isCompact ? 10 : 4)
        .frame(minHeight: isCompact ? 56 : 36)
        .contentShape(Rectangle())
        .accessibilityElement(children: .combine)
        .accessibilityValue(group.label)
    }
}

/// Home search, below the thread matches: prompts that hold the words, each opening its thread.
struct MessageSearchRows: View {
    @Environment(AppStore.self) private var store
    let query: String
    @State private var hits: [PromptRun] = []
    @State private var state = "idle"

    var body: some View {
        Section {
            if state == "idle" {
                Button { Task { await run() } } label: {
                    Label("Search messages for \u{201C}\(query)\u{201D}", systemImage: "text.magnifyingglass")
                        .frame(minHeight: 44)
                }
            } else if state == "busy" {
                HStack(spacing: 8) { ProgressView(); Text("Searching messages").foregroundStyle(Tok.muted) }.frame(minHeight: 44)
            } else if hits.isEmpty {
                Text(state == "error" ? "Could not search messages." : "No message holds \u{201C}\(query)\u{201D}.")
                    .font(.subheadline).foregroundStyle(Tok.muted).frame(minHeight: 44)
            } else {
                ForEach(hits) { h in
                    Button { if let s = h.sessionId { store.openThread(s) } } label: {
                        VStack(alignment: .leading, spacing: 3) {
                            Text(h.text).font(.subheadline).foregroundStyle(Tok.fg).lineLimit(3)
                            Text(((h.cwd ?? "") as NSString).lastPathComponent + (h.at.map { " · " + relativeTime($0) } ?? ""))
                                .font(.caption).foregroundStyle(Tok.muted)
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                    }
                    .disabled(h.sessionId == nil)
                }
            }
        } header: {
            Text("Messages")
        }
        .listRowBackground(Tok.bg)
        .onChange(of: query) { _, _ in state = "idle"; hits = [] }
    }

    private func run() async {
        state = "busy"
        let q = query
        do {
            let r = try await APIClient.shared.prompts(query: q, limit: 40)
            // The user typed on while this ran: these hits are for older words.
            guard q == query else { return }
            hits = r
            state = "done"
        } catch {
            if q == query { state = "error" }
        }
    }
}


/// "Last updated" when the list is old; its own 5 s clock redraws this row only, not the whole feed.
private struct StaleNotice: View {
    @Environment(AppStore.self) private var store
    @Environment(\.scenePhase) private var phase
    @State private var now = Date()
    @State private var activeAt = Date()

    var body: some View {
        Group {
            // Old rows must not look live; the first 10 s after a return give the poll time to run.
            if let at = store.needsYouAt, phase == .active, now.timeIntervalSince(at) > 15, now.timeIntervalSince(activeAt) > 10 {
                Label("Last updated \(at.formatted(.relative(presentation: .named)))", systemImage: "clock.arrow.circlepath")
                    .font(.footnote).foregroundStyle(Tok.muted)
            }
        }
        .listRowBackground(Tok.bg).listRowSeparator(.hidden)
        .task {
            while !Task.isCancelled {
                try? await Task.sleep(for: .seconds(5))
                now = Date()
            }
        }
        .onChange(of: phase) { _, p in if p == .active { activeAt = Date(); now = Date() } }
    }
}
