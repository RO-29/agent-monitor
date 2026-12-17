import SwiftUI

/// Mobile mission-control overview backed by AppStore and GET /api/v3/now.
struct NowTabView: View {
    @Environment(AppStore.self) private var store
    @Environment(\.scenePhase) private var scenePhase

    @State private var now: NowResponse?
    @State private var resumeResp: ResumeCandidatesResponse?
    @State private var activeResumeJob: ResumeJob?
    @State private var showResumeSheet = false
    @State private var resumeSheetScope: String?
    @State private var busyIDs: Set<String> = []
    @State private var stopTick = 0
    @State private var resumeTick = 0

    private var unresumedBootCount: Int {
        resumeResp?.boot.unresumedLastBoot ?? 0
    }
    private var showRebootBanner: Bool {
        guard let r = resumeResp else { return false }
        return r.boot.hasUnresumedLastBoot && !r.boot.bannerDismissed && unresumedBootCount > 0 && activeResumeJob?.isRunning != true
    }

    private var workingThreads: [V3Thread] { store.threads(in: .working) }
    private var stoppedItems: [NeedsYouItem] {
        store.needsYouItems.filter { $0.kind == "error" }
    }
    private var doneCount: Int {
        if let d = now?.doneToday { return d }
        let today = Calendar.current.startOfDay(for: Date()).timeIntervalSince1970 * 1000
        return store.threads.filter { ($0.parentThread ?? "").isEmpty && Double($0.lastAt) >= today && $0.state != .running }.count
    }

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 16) {
                    summaryStrip
                    if let job = activeResumeJob, job.isRunning { resumeProgressBanner(job) }
                    if showRebootBanner { rebootRestoreBanner }
                    if store.needsYouCount > 0 { needsHero }
                    if !stoppedItems.isEmpty { stoppedSection }
                    activeSection
                    spendQuotaSection
                    quickLaunchSection
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 12)
            }
            .background(Tok.bg)
            .navigationTitle("Now")
            .toolbar {
                ToolbarItem(placement: .topBarLeading) { ConnectionChip(onlyWhenDown: true) }
                ToolbarItem(placement: .topBarTrailing) {
                    Button { store.showTasks = true } label: {
                        Image(systemName: store.reviewTasks > 0 ? "checklist.checked" : "checklist")
                            .overlay(alignment: .topTrailing) {
                                if store.reviewTasks > 0 { Circle().fill(Tok.need).frame(width: 7, height: 7).offset(x: 3, y: -2) }
                            }
                    }
                    .accessibilityLabel("Tasks")
                }
                ToolbarItem(placement: .topBarTrailing) { ComposeButton() }
            }
            .refreshable {
                await refreshAll()
            }
            .task(id: scenePhase == .active) {
                guard scenePhase == .active else { return }
                while !Task.isCancelled {
                    await loadNow()
                    try? await Task.sleep(for: .seconds(10))
                }
            }
            .sensoryFeedback(.impact(weight: .medium), trigger: stopTick)
            .sensoryFeedback(.success, trigger: resumeTick)
            .sheet(isPresented: $showResumeSheet) {
                ResumeAllSheet(initialScope: resumeSheetScope, activeJob: $activeResumeJob) {
                    Task { await loadNow() }
                }
            }
        }
    }

    private var summaryStrip: some View {
        HStack(spacing: 10) {
            Button { store.needsRecent = false; store.tab = .approvals } label: {
                metricTile(value: "\(store.needsYouCount)", label: "Needs you",
                           tint: store.needsYouCount > 0 ? Tok.need : Tok.muted)
            }
            .buttonStyle(.plain)

            Button { store.tab = .threads } label: {
                metricTile(value: "\(workingThreads.count)", label: "Working",
                           tint: workingThreads.isEmpty ? Tok.muted : Tok.run)
            }
            .buttonStyle(.plain)

            metricTile(value: "\(doneCount)", label: "Done today", tint: Tok.ok)
        }
    }

    private func metricTile(value: String, label: String, tint: Color) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(value)
                .font(.title2.weight(.bold).monospacedDigit())
                .foregroundStyle(tint)
            Text(label)
                .font(.caption.weight(.medium))
                .foregroundStyle(Tok.fg2)
                .lineLimit(1)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, 12)
        .padding(.vertical, 12)
        .glassSurface(cornerRadius: Radius.card)
    }

    private var needsHero: some View {
        let first = store.needsYouItems.first
        return VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: 8) {
                StatusDot(color: Tok.need, size: 8)
                Text("\(store.needsYouCount) \(store.needsYouCount == 1 ? "agent needs you" : "agents need you")")
                    .font(.headline)
                    .foregroundStyle(Tok.fg)
                Spacer()
                Image(systemName: "chevron.right")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(Tok.muted)
            }
            if let first {
                HStack(spacing: 8) {
                    AgentGlyph(agent: first.agent ?? "", size: 15)
                    Text(first.displayTitle)
                        .font(.subheadline.weight(.medium))
                        .foregroundStyle(Tok.fg2)
                        .lineLimit(1)
                    Spacer(minLength: 4)
                    Text(relativeTime(first.at))
                        .font(.caption.monospacedDigit())
                        .foregroundStyle(Tok.muted)
                }
            }
            Button {
                store.needsRecent = false
                store.tab = .approvals
            } label: {
                Label("Review in Needs you", systemImage: "bell.badge")
            }
            .buttonStyle(.am(.pri, big: false, full: true))
        }
        .padding(14)
        .glassSurface(cornerRadius: Radius.card, border: Tok.need.opacity(0.45))
    }

    private var stoppedSection: some View {
        VStack(alignment: .leading, spacing: 10) {
            Eyebrow(text: "Stopped · \(stoppedItems.count)", color: Tok.err)
            ForEach(stoppedItems) { it in
                stoppedCard(it)
            }
        }
    }

    private func stoppedCard(_ it: NeedsYouItem) -> some View {
        let isCursor = it.promptKey?.hasPrefix("cursor-resume:") == true
        let targetID = it.sessionId ?? it.threadId ?? ""
        let busy = busyIDs.contains(it.key)
        let cause = (it.message ?? "").components(separatedBy: "\n").first ?? "Stopped with an error"
        return VStack(alignment: .leading, spacing: 10) {
            HStack(alignment: .top, spacing: 10) {
                AgentGlyph(agent: it.agent ?? "", size: 16)
                    .frame(width: 30, height: 30)
                    .background(Tok.errSoft, in: Circle())
                VStack(alignment: .leading, spacing: 2) {
                    Text(it.displayTitle).font(.subheadline.weight(.semibold)).foregroundStyle(Tok.fg).lineLimit(1)
                    Text(cause).font(.caption).foregroundStyle(Tok.err).lineLimit(2)
                }
                Spacer(minLength: 4)
                Text(relativeTime(it.at)).font(.caption.monospacedDigit()).foregroundStyle(Tok.muted)
            }
            HStack(spacing: 8) {
                if isCursor, it.answerable, !targetID.isEmpty {
                    Button {
                        resumeTick += 1
                        Task { await resumeStopped(it, sid: targetID) }
                    } label: {
                        Label("Resume", systemImage: "play.fill")
                    }
                    .buttonStyle(.am(.allow, full: true))
                    .disabled(busy)
                }
                Button {
                    if !targetID.isEmpty { store.openThread(store.threadOf[targetID] ?? targetID) }
                } label: {
                    Label("Open", systemImage: "arrow.up.right")
                }
                .buttonStyle(.am(.normal, full: true))
                .disabled(targetID.isEmpty)
            }
        }
        .padding(14)
        .glassSurface(cornerRadius: Radius.card, border: Tok.err.opacity(0.4))
    }

    private var activeSection: some View {
        VStack(alignment: .leading, spacing: 10) {
            Eyebrow(text: "Active agents · \(workingThreads.count)")
            if workingThreads.isEmpty {
                HStack(spacing: 10) {
                    Image(systemName: "moon.stars")
                        .foregroundStyle(Tok.muted)
                    Text("No agents running right now.")
                        .font(.subheadline)
                        .foregroundStyle(Tok.muted)
                    Spacer()
                }
                .padding(14)
                .glassSurface(cornerRadius: Radius.card)
            } else {
                ForEach(workingThreads) { t in
                    activeCard(t)
                }
            }
        }
    }

    private func activeCard(_ t: V3Thread) -> some View {
        let busy = busyIDs.contains(t.id)
        return VStack(alignment: .leading, spacing: 10) {
            HStack(alignment: .top, spacing: 10) {
                ZStack {
                    AgentGlyph(agent: t.agent, size: 16)
                }
                .frame(width: 30, height: 30)
                .background(Tok.runSoft, in: Circle())
                VStack(alignment: .leading, spacing: 3) {
                    HStack(spacing: 6) {
                        WorkingPulse()
                        Text(t.name)
                            .font(.subheadline.weight(.semibold))
                            .foregroundStyle(Tok.fg)
                            .lineLimit(1)
                    }
                    Text(t.liveActivity?.isEmpty == false ? t.liveActivity! : t.repoName)
                        .font(.caption)
                        .foregroundStyle(Tok.fg2)
                        .lineLimit(1)
                }
                Spacer(minLength: 4)
                Text(relativeTime(t.lastAt))
                    .font(.caption.monospacedDigit())
                    .foregroundStyle(Tok.muted)
            }
            HStack(spacing: 8) {
                if t.machine == nil {
                    Button {
                        stopTick += 1
                        Task { await stopWorking(t) }
                    } label: {
                        Label("Stop", systemImage: "stop.fill")
                    }
                    .buttonStyle(.am(.deny, full: true))
                    .disabled(busy)
                }
                Button { store.openThread(t.id) } label: {
                    Label("Open", systemImage: "bubble.left")
                }
                .buttonStyle(.am(.normal, full: true))
            }
        }
        .padding(14)
        .glassSurface(cornerRadius: Radius.card, border: Tok.run.opacity(0.32))
    }

    private var spendQuotaSection: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Eyebrow(text: "Spend and Quota")
                Spacer()
                if let spend = now?.spendToday {
                    Text(String(format: "$%.2f today", spend))
                        .font(.footnote.weight(.semibold).monospacedDigit())
                        .foregroundStyle(Tok.fg)
                }
                if let errs = now?.errorsPerHour, errs > 0 {
                    Text("\(errs) err/hr")
                        .font(.caption.weight(.semibold).monospacedDigit())
                        .foregroundStyle(Tok.err)
                        .padding(.horizontal, 7)
                        .padding(.vertical, 2)
                        .background(Tok.errSoft, in: Capsule())
                }
            }
            UsageStrip()
                .padding(14)
                .glassSurface(cornerRadius: Radius.card)
        }
    }

    private func resumeProgressBanner(_ job: ResumeJob) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text("Resuming sessions (\(job.processedCount) of \(job.total))")
                    .font(.subheadline.weight(.semibold).monospacedDigit())
                    .foregroundStyle(Tok.fg)
                Spacer()
                Button("View") { showResumeSheet = true }
                    .font(.footnote.weight(.semibold))
            }
            ProgressView(value: Double(job.processedCount), total: Double(max(1, job.total)))
                .tint(Tok.run)
        }
        .padding(14)
        .glassSurface(cornerRadius: Radius.card, border: Tok.run.opacity(0.4))
    }

    private var rebootRestoreBanner: some View {
        let count = unresumedBootCount
        let busy = busyIDs.contains("resume-boot")
        return VStack(alignment: .leading, spacing: 10) {
            Text("\(count) terminal \(count == 1 ? "session was" : "sessions were") open before Mac restart")
                .font(.subheadline.weight(.semibold))
                .foregroundStyle(Tok.fg)
            Text("Restore stopped CLI sessions in tmux panes without sending a prompt.")
                .font(.caption)
                .foregroundStyle(Tok.fg2)
            HStack(spacing: 8) {
                Button {
                    Task { await quickResumeLastBoot() }
                } label: {
                    Label(busy ? "Starting..." : "Resume all \(count)", systemImage: "play.fill")
                }
                .buttonStyle(.am(.pri, full: true))
                .disabled(busy)

                Button("Review") {
                    resumeSheetScope = "last-boot"
                    showResumeSheet = true
                }
                .buttonStyle(.am(.normal))

                Button("Dismiss") {
                    Task { await dismissRebootBanner() }
                }
                .buttonStyle(.am(.ghost))
            }
        }
        .padding(14)
        .glassSurface(cornerRadius: Radius.card, border: Tok.accent.opacity(0.45))
    }

    private var quickLaunchSection: some View {
        let folders = store.recentFolders(6)
        return VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: 8) {
                Button { store.newThread() } label: {
                    Label("New Thread", systemImage: "square.and.pencil")
                }
                .buttonStyle(.am(.accent, big: true, full: true))

                Button {
                    resumeSheetScope = nil
                    showResumeSheet = true
                } label: {
                    Label("Resume All", systemImage: "arrow.clockwise")
                }
                .buttonStyle(.am(.normal, big: true, full: true))
            }

            if !folders.isEmpty {
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: 8) {
                        ForEach(folders, id: \.self) { folder in
                            Button { store.newThread(in: folder) } label: {
                                HStack(spacing: 5) {
                                    Image(systemName: "folder")
                                        .font(.caption2)
                                    Text((folder as NSString).lastPathComponent)
                                        .font(.footnote.weight(.medium))
                                        .lineLimit(1)
                                }
                                .foregroundStyle(Tok.fg2)
                                .padding(.horizontal, 11)
                                .padding(.vertical, 7)
                                .glassSurface(cornerRadius: Radius.chip)
                            }
                            .buttonStyle(.plain)
                        }
                    }
                }
            }
        }
    }

    private func loadNow() async {
        if let res = try? await APIClient.shared.now() { now = res }
        if let rc = try? await APIClient.shared.resumeCandidates() {
            resumeResp = rc
            if let aj = rc.activeJob { activeResumeJob = aj }
        }
        if let st = try? await APIClient.shared.resumeStatus() {
            if let j = st.job { activeResumeJob = j }
        }
    }

    private func quickResumeLastBoot() async {
        busyIDs.insert("resume-boot"); defer { busyIDs.remove("resume-boot") }
        do {
            let job = try await APIClient.shared.resumeAll(scope: "last-boot")
            activeResumeJob = job
            resumeSheetScope = "last-boot"
            showResumeSheet = true
        } catch {
            ToastCenter.shared.show("Resume failed: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func dismissRebootBanner() async {
        do {
            try await APIClient.shared.dismissResumeBanner()
            await loadNow()
        } catch {
            ToastCenter.shared.show("Could not dismiss: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }

    private func refreshAll() async {
        await loadNow()
        await store.loadThreads()
        await store.loadApprovals()
        await store.loadNeedsYou()
    }

    private func resumeStopped(_ it: NeedsYouItem, sid: String) async {
        busyIDs.insert(it.key); defer { busyIDs.remove(it.key) }
        do {
            let already = try await APIClient.shared.cursorResume(sid, key: it.promptKey)
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
            ToastCenter.shared.show(already ? "Already running in Cursor" : "Resumed in Cursor", icon: "play.circle.fill")
        } catch let e as APIError where e.status == 409 {
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
            ToastCenter.shared.show("Already resolved", icon: "checkmark.circle")
        } catch {
            store.unsuppressNeedsYou(key: it.key, promptKey: it.promptKey)
            ToastCenter.shared.show("Could not resume: \(error.localizedDescription)", icon: "xmark.octagon")
        }
        await store.loadNeedsYou()
    }

    private func stopWorking(_ t: V3Thread) async {
        busyIDs.insert(t.id); defer { busyIDs.remove(t.id) }
        do {
            if t.isDriven {
                let id = (t.drivenId?.isEmpty == false ? t.drivenId! : nil) ?? t.id
                try await APIClient.shared.drivenInterrupt(id, cascade: true)
            } else if let sid = t.latestSession {
                let s = store.sessionsByID[sid]
                if sid.hasPrefix("cursor:"), !store.hasPane(sid), !(s?.transcriptPath?.isEmpty == false && !(s?.transcriptPath?.hasPrefix("cursordb:") ?? true)) {
                    try await APIClient.shared.cursorStop(sid)
                } else if s?.entrypoint == "claude-desktop" || s?.entrypoint == "local-agent" {
                    try await APIClient.shared.claudeDeskStop(sid)
                } else {
                    try await APIClient.shared.cancel(sid)
                }
            }
            ToastCenter.shared.show("Stop sent", icon: "stop.circle")
            await store.loadThreads()
            await loadNow()
        } catch {
            ToastCenter.shared.show("Could not stop: \(error.localizedDescription)", icon: "xmark.octagon")
        }
    }
}
