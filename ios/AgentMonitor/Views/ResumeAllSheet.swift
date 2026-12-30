import SwiftUI

/// Sheet to review stopped terminal CLI sessions, launch a batch resume, and watch progress.
struct ResumeAllSheet: View {
    @Environment(\.dismiss) private var dismiss

    var initialScope: String? = nil
    @Binding var activeJob: ResumeJob?
    var onFinished: (() -> Void)? = nil

    @State private var scope = "recent"
    @State private var scopeInitialized = false
    @State private var hours = 24
    @State private var resp: ResumeCandidatesResponse?
    @State private var selected: Set<String> = []
    @State private var loading = false
    @State private var submitting = false
    @State private var cancelling = false
    @State private var errorMsg: String?
    @State private var viewJobID = ""
    @State private var reqSeq = 0

    private var shownJob: ResumeJob? {
        guard let j = activeJob else { return nil }
        if j.isRunning || (!viewJobID.isEmpty && j.id == viewJobID) { return j }
        return nil
    }

    private var eligibleCandidates: [ResumeCandidate] {
        (resp?.candidates ?? []).filter { $0.eligible }
    }

    private var allEligibleSelected: Bool {
        !eligibleCandidates.isEmpty && eligibleCandidates.allSatisfy { selected.contains($0.agentId) }
    }

    private var scopeSynced: Bool {
        guard let r = resp else { return false }
        return r.scope == scope
    }

    var body: some View {
        NavigationStack {
            Group {
                if let job = shownJob {
                    progressBody(job)
                } else {
                    pickerBody
                }
            }
            .background(Tok.bg)
            .navigationTitle(shownJob == nil ? "Resume Sessions" : (shownJob?.isRunning == true ? "Resuming..." : "Restore Complete"))
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Close") { dismiss() }
                        .disabled(submitting)
                }
            }
        }
        .amFormSheet()
        .task {
            if activeJob?.isRunning == true, let id = activeJob?.id {
                viewJobID = id
            }
            await loadCandidates(explicitScope: initialScope)
        }
        .task(id: activeJob?.isRunning == true ? activeJob?.id : nil) {
            guard activeJob?.isRunning == true else { return }
            while !Task.isCancelled {
                try? await Task.sleep(for: .seconds(1))
                if let st = try? await APIClient.shared.resumeStatus(), let j = st.job {
                    activeJob = j
                    if !j.isRunning {
                        onFinished?()
                        break
                    }
                }
            }
        }
    }

    private var pickerBody: some View {
        VStack(spacing: 0) {
            VStack(spacing: 10) {
                Picker("Scope", selection: $scope) {
                    Text("Before restart (\(resp?.counts.lastBootEligible ?? 0))").tag("last-boot")
                    Text("Recent (\(resp?.counts.recentEligible ?? 0))").tag("recent")
                }
                .pickerStyle(.segmented)
                .onChange(of: scope) { _, next in
                    guard scopeInitialized, next != resp?.scope else { return }
                    selected.removeAll()
                    Task { await loadCandidates(explicitScope: next) }
                }

                HStack {
                    if scope == "recent" {
                        Picker("Window", selection: $hours) {
                            Text("6h").tag(6)
                            Text("24h").tag(24)
                            Text("3d").tag(72)
                            Text("7d").tag(168)
                        }
                        .pickerStyle(.menu)
                        .onChange(of: hours) { _, _ in
                            selected.removeAll()
                            Task { await loadCandidates(explicitScope: scope) }
                        }
                    }
                    Button {
                        if allEligibleSelected {
                            selected.removeAll()
                        } else {
                            selected = Set(eligibleCandidates.map(\.agentId))
                        }
                    } label: {
                        Text(allEligibleSelected ? "Clear all" : "Select all (\(eligibleCandidates.count))")
                            .font(.footnote.weight(.medium))
                    }
                    .disabled(loading || eligibleCandidates.isEmpty)
                    Spacer()
                    Text("\(selected.count) selected")
                        .font(.caption.monospacedDigit())
                        .foregroundStyle(Tok.muted)
                }

                if let errorMsg {
                    Label(errorMsg, systemImage: "exclamationmark.triangle.fill")
                        .font(.caption)
                        .foregroundStyle(Tok.err)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
            }
            .padding(.horizontal, 16)
            .padding(.vertical, 10)

            ScrollView {
                LazyVStack(spacing: 8) {
                    if loading {
                        ProgressView()
                            .padding(.top, 32)
                    } else if (resp?.candidates ?? []).isEmpty {
                        Text(scope == "last-boot"
                             ? "No open terminal CLI sessions were saved before the last Mac restart."
                             : "No stopped terminal CLI sessions found in this time window.")
                            .font(.subheadline)
                            .foregroundStyle(Tok.muted)
                            .multilineTextAlignment(.center)
                            .padding(24)
                    } else {
                        ForEach(resp?.candidates ?? []) { c in
                            candidateRow(c)
                        }
                    }
                }
                .padding(.horizontal, 16)
                .padding(.bottom, 16)
            }

            VStack(spacing: 8) {
                Button {
                    Task { await startResume() }
                } label: {
                    if submitting {
                        ProgressView()
                    } else {
                        Label("Resume \(selected.count) \(selected.count == 1 ? "session" : "sessions")", systemImage: "play.fill")
                    }
                }
                .buttonStyle(.am(.pri, big: true, full: true))
                .disabled(submitting || loading || !scopeSynced || selected.isEmpty)
            }
            .padding(16)
            .background(Tok.panel)
        }
    }

    private func candidateRow(_ c: ResumeCandidate) -> some View {
        let on = selected.contains(c.agentId)
        return Button {
            guard c.eligible else { return }
            if on { selected.remove(c.agentId) } else { selected.insert(c.agentId) }
        } label: {
            HStack(spacing: 10) {
                Image(systemName: c.eligible ? (on ? "checkmark.circle.fill" : "circle") : "minus.circle")
                    .foregroundStyle(c.eligible ? (on ? Tok.accent : Tok.muted) : Tok.muted)
                    .font(.title3)
                AgentGlyph(agent: c.tool, size: 15)
                VStack(alignment: .leading, spacing: 2) {
                    Text(c.title.isEmpty ? c.sessionId : c.title)
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(Tok.fg)
                        .lineLimit(1)
                    Text(c.repo.isEmpty ? c.cwd : "\(c.repo)\(c.branch.isEmpty ? "" : " · \(c.branch)")")
                        .font(.caption.monospaced())
                        .foregroundStyle(Tok.muted)
                        .lineLimit(1)
                }
                Spacer(minLength: 4)
                if c.eligible {
                    Text(relativeTime(c.lastActivityAt))
                        .font(.caption.monospacedDigit())
                        .foregroundStyle(Tok.muted)
                } else {
                    Text(reasonText(c.reason))
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(Tok.need)
                        .padding(.horizontal, 7)
                        .padding(.vertical, 3)
                        .background(Tok.needSoft, in: Capsule())
                }
            }
            .padding(12)
            .glassSurface(cornerRadius: Radius.row)
            .opacity(c.eligible ? 1.0 : 0.62)
        }
        .buttonStyle(.plain)
        .disabled(!c.eligible)
    }

    private func progressBody(_ job: ResumeJob) -> some View {
        VStack(spacing: 0) {
            VStack(alignment: .leading, spacing: 8) {
                HStack {
                    Text("\(job.processedCount) of \(job.total) processed")
                        .font(.subheadline.weight(.semibold).monospacedDigit())
                        .foregroundStyle(Tok.fg)
                    Spacer()
                    Text("\(job.started) launched · \(job.skipped) skipped · \(job.failed) failed\(job.cancelled > 0 ? " · \(job.cancelled) cancelled" : "")")
                        .font(.caption.monospacedDigit())
                        .foregroundStyle(Tok.fg2)
                }
                ProgressView(value: Double(job.processedCount), total: Double(max(1, job.total)))
                    .tint(job.failed > 0 ? Tok.need : Tok.accent)
            }
            .padding(16)

            ScrollView {
                LazyVStack(spacing: 8) {
                    ForEach(job.items) { it in
                        HStack(spacing: 10) {
                            AgentGlyph(agent: it.tool, size: 15)
                            VStack(alignment: .leading, spacing: 2) {
                                Text(it.title.isEmpty ? it.sessionId : it.title)
                                    .font(.subheadline.weight(.semibold))
                                    .foregroundStyle(Tok.fg)
                                    .lineLimit(1)
                                if !it.error.isEmpty {
                                    Text(it.error)
                                        .font(.caption)
                                        .foregroundStyle(Tok.err)
                                        .lineLimit(2)
                                } else if !it.reason.isEmpty {
                                    Text(reasonText(it.reason))
                                        .font(.caption)
                                        .foregroundStyle(Tok.muted)
                                        .lineLimit(1)
                                } else {
                                    Text(it.cwd)
                                        .font(.caption.monospaced())
                                        .foregroundStyle(Tok.muted)
                                        .lineLimit(1)
                                }
                            }
                            Spacer(minLength: 4)
                            statusPill(it.status == "started" && !it.readiness.isEmpty ? it.readiness : it.status)
                        }
                        .padding(12)
                        .glassSurface(cornerRadius: Radius.row)
                    }
                }
                .padding(.horizontal, 16)
                .padding(.bottom, 16)
            }

            HStack(spacing: 10) {
                if job.isRunning {
                    Button {
                        Task { await cancelResume() }
                    } label: {
                        Label(cancelling ? "Cancelling..." : "Cancel remaining", systemImage: "stop.circle")
                    }
                    .buttonStyle(.am(.deny, big: true, full: true))
                    .disabled(cancelling)
                } else {
                    Button {
                        viewJobID = ""
                        Task { await loadCandidates(explicitScope: scope) }
                    } label: {
                        Text("Back to list")
                    }
                    .buttonStyle(.am(.normal, big: true, full: true))
                    Button { dismiss() } label: {
                        Text("Done")
                    }
                    .buttonStyle(.am(.pri, big: true, full: true))
                }
            }
            .padding(16)
            .background(Tok.panel)
        }
    }

    private func statusPill(_ status: String) -> some View {
        let (label, fg, bg): (String, Color, Color) = switch status {
        case "started", "launched": ("Launched", Tok.run, Tok.runSoft)
        case "connected": ("Connected", Tok.run, Tok.runSoft)
        case "ready": ("Ready", Tok.ok, Tok.okSoft)
        case "unverified": ("Unverified", Tok.need, Tok.needSoft)
        case "starting": ("Starting...", Tok.run, Tok.runSoft)
        case "failed": ("Failed", Tok.err, Tok.errSoft)
        case "skipped": ("Skipped", Tok.need, Tok.needSoft)
        case "cancelled": ("Cancelled", Tok.need, Tok.needSoft)
        default: ("Queued", Tok.fg2, Tok.panel2)
        }
        return Text(label)
            .font(.caption2.weight(.semibold))
            .foregroundStyle(fg)
            .padding(.horizontal, 8)
            .padding(.vertical, 3)
            .background(bg, in: Capsule())
    }

    private func reasonText(_ r: String) -> String {
        switch r {
        case "already-running": return "Already running"
        case "starting": return "Starting"
        case "cwd-missing": return "Folder missing"
        case "desktop-session": return "Desktop app"
        case "unsupported-tool": return "Unsupported"
        case "driven-thread": return "Driven thread"
        case "internal-session": return "Internal session"
        case "subagent": return "Subagent"
        case "not-found": return "Not found"
        case "cancelled": return "Cancelled"
        default: return r
        }
    }

    private func loadCandidates(explicitScope: String?) async {
        reqSeq += 1
        let seq = reqSeq
        loading = true
        errorMsg = nil
        selected.removeAll()
        do {
            let res = try await APIClient.shared.resumeCandidates(scope: explicitScope, hours: hours)
            guard seq == reqSeq else { return }
            resp = res
            scope = res.scope
            scopeInitialized = true
            let cap = max(1, res.settings.maxSessions)
            selected = Set(res.candidates.filter(\.eligible).prefix(cap).map(\.agentId))
            if let aj = res.activeJob {
                activeJob = aj
                if aj.isRunning { viewJobID = aj.id }
            }
            loading = false
        } catch {
            guard seq == reqSeq else { return }
            errorMsg = error.localizedDescription
            loading = false
        }
    }

    private func startResume() async {
        guard !submitting, !loading, let r = resp, r.scope == scope, !selected.isEmpty else { return }
        submitting = true
        errorMsg = nil
        defer { submitting = false }
        let ids = r.candidates.filter { $0.eligible && selected.contains($0.agentId) }.map(\.agentId)
        let cap = min(50, max(r.settings.maxSessions, ids.count))
        do {
            let job = try await APIClient.shared.resumeAll(scope: r.scope, sessionIDs: ids, hours: r.hours, maxSessions: cap)
            activeJob = job
            viewJobID = job.id
            if !job.isRunning { onFinished?() }
        } catch {
            errorMsg = error.localizedDescription
        }
    }

    private func cancelResume() async {
        guard !cancelling else { return }
        cancelling = true
        defer { cancelling = false }
        do {
            if let j = try await APIClient.shared.cancelResumeAll() {
                activeJob = j
            }
            onFinished?()
        } catch {
            errorMsg = error.localizedDescription
        }
    }
}
