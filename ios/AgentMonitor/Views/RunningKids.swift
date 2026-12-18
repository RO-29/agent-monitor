import SwiftUI
import UIKit

/// One subagent, child thread or background task, as one row of the running list.
struct RunningWorkItem: Identifiable, Hashable {
    enum Dest: Hashable { case transcript(SessionChild), bg(BgRun), thread(String), none }
    var id: String
    var badge: String
    var title: String
    var startedAt: Int64
    var endedAt: Int64?
    var status: String
    var isTask: Bool
    var dest: Dest

    var live: Bool { status == "running" || status == "waiting" }
    var statusText: String {
        switch status {
        case "running": return "Running"
        case "waiting": return "Waiting"
        case "completed": return "Done"
        case "failed": return "Failed"
        case "killed", "stopped": return "Stopped"
        default: return "Ended"
        }
    }
    var statusColor: Color {
        switch status {
        case "running": return Tok.run
        case "waiting": return Tok.need
        case "completed": return Tok.ok
        case "failed": return Tok.err
        default: return Tok.muted
        }
    }

    /// A start time before 2001 is missing data, not a real age.
    var hasStart: Bool { startedAt > 978_307_200_000 }
    func elapsed(_ now: Date) -> String {
        guard hasStart else { return "" }
        let end = live ? Int64(now.timeIntervalSince1970 * 1000) : (endedAt ?? 0)
        guard end >= startedAt else { return "" }
        return Self.format(Int((end - startedAt) / 1000))
    }
    static func format(_ s: Int) -> String {
        s < 60 ? "\(s)s" : s < 3600 ? "\(s / 60)m \(s % 60)s" : "\(s / 3600)h \(s / 60 % 60)m"
    }

    /// A subagent with an end time is not live, whatever its status field still says.
    static func from(_ c: SessionChild) -> RunningWorkItem {
        let ended = (c.endedAt ?? 0) > 0
        let status = c.status == "running" && ended ? "completed" : c.status
        let dest: Dest
        if let sid = c.sessionId, !sid.isEmpty {
            dest = .thread(sid)
        } else if (c.agentId ?? "").isEmpty == false && c.hasTranscript != false {
            dest = .transcript(c)
        } else {
            dest = .none
        }
        return RunningWorkItem(id: "k:" + c.key, badge: c.subagentType ?? (c.kind == "subagent" ? "Subagent" : c.agent), title: c.title,
                               startedAt: c.startedAt, endedAt: c.endedAt, status: status, isTask: false, dest: dest)
    }

    static func from(_ d: ODriven) -> RunningWorkItem {
        RunningWorkItem(id: "t:" + d.id, badge: agentName(d.agent), title: d.title ?? "Subagent",
                        startedAt: d.createdAt ?? 0, endedAt: nil, status: ODriven.active(d.status) ? d.status : "completed",
                        isTask: false, dest: .thread(d.id))
    }

    static func from(_ r: BgRun, ended: Int64?) -> RunningWorkItem {
        RunningWorkItem(id: "b:" + r.id, badge: r.tool == "Bash" ? "Command" : r.tool, title: r.label.isEmpty ? r.tool : r.label,
                        startedAt: r.startedAt, endedAt: ended, status: ended == nil ? "running" : "ended", isTask: true, dest: .bg(r))
    }
}

/// One pill above the composer for all running work; a tap opens the list in a sheet.
struct RunningWorkBar: View {
    let api: APIClient
    let sessionID: String?
    let kids: [SessionChild]
    let drivenKids: [ODriven]
    let bgRuns: [BgRun]
    var waitingParent = false
    var onStopAll: (() -> Void)? = nil
    var onSubagentURL: ((URL, @escaping () -> Void) -> OpenURLAction.Result)? = nil
    var onSheetDismiss: (() -> Void)? = nil
    let openThread: (String) -> Void

    @State private var showList = false
    @State private var keyboard = false
    @State private var seenBg: [String: BgRun] = [:]
    @State private var endedBg: [String: (run: BgRun, at: Int64)] = [:]
    @Environment(\.dynamicTypeSize) private var typeSize

    private var items: [RunningWorkItem] {
        var out = kids.map(RunningWorkItem.from) + drivenKids.map(RunningWorkItem.from)
        let agentIDs = Set(kids.compactMap(\.agentId))
        out += bgRuns.filter { !agentIDs.contains($0.id) && !agentIDs.contains($0.task ?? "") }.map { RunningWorkItem.from($0, ended: nil) }
        let liveIDs = Set(bgRuns.map(\.id))
        out += endedBg.values.filter { !liveIDs.contains($0.run.id) }.map { RunningWorkItem.from($0.run, ended: $0.at) }
        return out
    }

    var body: some View {
        let all = items
        let live = all.filter(\.live)
        // The sheet sits outside the if, so it stays open when the last item ends.
        Group {
            if !live.isEmpty { pill(live) }
        }
        .sheet(isPresented: $showList, onDismiss: onSheetDismiss) {
            RunningWorkSheet(api: api, sessionID: sessionID, items: all, openThread: openThread)
                .environment(\.openURL, OpenURLAction { url in
                    onSubagentURL?(url) { showList = false } ?? .systemAction
                })
                .presentationDetents([.medium, .large])
                .amSheet()
        }
        .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardWillShowNotification)) { _ in keyboard = true }
        .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardWillHideNotification)) { _ in keyboard = false }
        .onAppear {
            seenBg = Dictionary(bgRuns.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
            #if DEBUG
            if DebugRoute.screen?.contains("worksheet") == true { showList = true }
            #endif
        }
        .onChange(of: bgRuns) { _, now in
            let ids = Set(now.map(\.id))
            let at = Int64(Date().timeIntervalSince1970 * 1000)
            for (id, r) in seenBg where !ids.contains(id) { endedBg[id] = (r, at) }
            for r in now { endedBg[r.id] = nil }
            seenBg = Dictionary(now.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        }
    }

    private func summary(_ live: [RunningWorkItem]) -> String {
        let subs = live.filter { !$0.isTask }.count
        let tasks = live.count - subs
        if waitingParent && subs > 0 && tasks == 0 {
            return subs == 1 ? "Waiting on 1 subagent" : "Waiting on \(subs) subagents"
        }
        var parts: [String] = []
        if subs > 0 { parts.append(subs == 1 ? "1 subagent" : "\(subs) subagents") }
        if tasks > 0 { parts.append(tasks == 1 ? "1 task" : "\(tasks) tasks") }
        return parts.joined(separator: " · ") + " running"
    }

    private func pill(_ live: [RunningWorkItem]) -> some View {
        TimelineView(.periodic(from: .now, by: 1)) { ctx in
            let longest = live.filter(\.hasStart).min { $0.startedAt < $1.startedAt }?.elapsed(ctx.date) ?? ""
            HStack(spacing: 6) {
                Button { showList = true } label: {
                    HStack(spacing: 8) {
                        Image(systemName: "circle.fill").amIcon(7).foregroundStyle(waitingParent ? Tok.need : Tok.accent)
                            .symbolEffect(.pulse, options: .repeating)
                        // Keyboard open: a count only, so the chat keeps its room.
                        Text(keyboard ? "\(live.count) running" : summary(live))
                            .font(.footnote.weight(.semibold)).foregroundStyle(Tok.fg)
                            .lineLimit(typeSize.isAccessibilitySize ? 2 : 1).minimumScaleFactor(0.85)
                            .multilineTextAlignment(.leading)
                        if keyboard {
                            Image(systemName: "chevron.up").font(.caption2.weight(.semibold)).foregroundStyle(Tok.muted)
                        } else {
                            Spacer(minLength: 4)
                            if !longest.isEmpty {
                                Text(longest).font(.caption.monospacedDigit()).foregroundStyle(Tok.muted).lineLimit(1).fixedSize()
                            }
                            Image(systemName: "chevron.up").font(.caption2.weight(.semibold)).foregroundStyle(Tok.muted)
                        }
                    }
                    .padding(.horizontal, keyboard ? 10 : 12).padding(.vertical, keyboard ? 4 : 8)
                    .frame(minHeight: keyboard ? 28 : 36)
                    .frame(maxWidth: keyboard ? nil : .infinity, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                if let onStopAll, !keyboard {
                    Button { onStopAll() } label: {
                        Text("Stop")
                            .font(.caption.weight(.semibold))
                            .foregroundStyle(Tok.err)
                            .padding(.horizontal, 10).padding(.vertical, 5)
                            .background(Tok.err.opacity(0.14), in: Capsule())
                    }
                    .buttonStyle(.plain)
                    .padding(.trailing, 8)
                    .accessibilityLabel("Stop thread and subagents")
                }
            }
            .background(Tok.panel, in: RoundedRectangle(cornerRadius: Radius.card))
            .overlay(RoundedRectangle(cornerRadius: Radius.card).stroke(Tok.line, lineWidth: 1))
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, 16)
            .accessibilityLabel(summary(live) + (longest.isEmpty ? "" : ", the longest for \(longest)"))
            .accessibilityHint("Shows each one in a list")
        }
    }
}

/// Every running and recently finished subagent and background task of the chat.
struct RunningWorkSheet: View {
    let api: APIClient
    let sessionID: String?
    let items: [RunningWorkItem]
    let openThread: (String) -> Void
    @Environment(\.dismiss) private var dismiss
    @Environment(\.dynamicTypeSize) private var typeSize
    @State private var path: [RunningWorkItem.Dest] = []

    private var live: [RunningWorkItem] { items.filter(\.live).sorted { $0.startedAt < $1.startedAt } }
    private var done: [RunningWorkItem] {
        Array(items.filter { !$0.live }.sorted { ($0.endedAt ?? 0) > ($1.endedAt ?? 0) }.prefix(20))
    }

    var body: some View {
        NavigationStack(path: $path) {
            TimelineView(.periodic(from: .now, by: 1)) { ctx in
                List {
                    if live.isEmpty && done.isEmpty {
                        Text("Nothing runs now.").font(.subheadline).foregroundStyle(Tok.muted)
                    }
                    if !live.isEmpty {
                        Section("Running") { ForEach(live) { row($0, ctx.date) } }
                    }
                    if !done.isEmpty {
                        Section("Recently finished") { ForEach(done) { row($0, ctx.date) } }
                    }
                }
                .listStyle(.insetGrouped)
                .scrollContentBackground(.hidden)
            }
            .background(Tok.bg)
            .navigationTitle("Running work")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } } }
            .navigationDestination(for: RunningWorkItem.Dest.self) { d in
                switch d {
                case .transcript(let c):
                    if let sid = sessionID { SubagentTranscriptView(api: api, sessionID: sid, child: c) }
                case .bg(let r):
                    ScrollView {
                        if let sid = sessionID { BgOutputView(api: api, sessionID: sid, task: r.task).padding(16) }
                    }
                    .background(Tok.panel)
                    .navigationTitle(r.label.isEmpty ? r.tool : r.label)
                    .navigationBarTitleDisplayMode(.inline)
                case .thread, .none:
                    EmptyView()
                }
            }
        }
    }

    @ViewBuilder private func row(_ it: RunningWorkItem, _ now: Date) -> some View {
        let age = it.elapsed(now)
        let content = rowContent(it, age)
        switch it.dest {
        case .none:
            content
        case .thread(let id):
            Button { dismiss(); openThread(id) } label: { content }.buttonStyle(.plain)
        case .transcript, .bg:
            if sessionID != nil { NavigationLink(value: it.dest) { content } } else { content }
        }
    }

    private func rowContent(_ it: RunningWorkItem, _ age: String) -> some View {
        let badge = Text(it.badge).font(.caption2.weight(.medium)).foregroundStyle(Tok.fg2).lineLimit(1)
            .padding(.horizontal, 6).padding(.vertical, 2)
            .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Radius.chip))
        let status = Text(it.statusText).font(.caption.weight(.medium)).foregroundStyle(it.statusColor).lineLimit(1)
        let time = Text(age).font(.caption.monospacedDigit()).foregroundStyle(Tok.muted).lineLimit(1).fixedSize()
        return VStack(alignment: .leading, spacing: 4) {
            if typeSize.isAccessibilitySize {
                badge
                Text(it.title).font(.subheadline).foregroundStyle(Tok.fg).lineLimit(3)
                HStack(spacing: 8) { status; time }
            } else {
                HStack(spacing: 8) { badge; Spacer(minLength: 4); status; time }
                Text(it.title).font(.subheadline).foregroundStyle(Tok.fg).lineLimit(2)
            }
        }
        .frame(minHeight: 44, alignment: .leading)
        .contentShape(Rectangle())
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(it.badge), \(it.title), \(it.statusText)" + (age.isEmpty ? "" : ", \(age)"))
    }
}
