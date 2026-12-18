import SwiftUI
import UIKit

private struct BgOutputResponse: Decodable {
    var text: String?
    var source: String?
    var redirectedTo: [String]?
    var done: Bool?
    var status: String?
    var summary: String?
}

/// "2 tasks run in the background": a tap on a task shows its live output.
struct BgRunsCard: View {
    let api: APIClient
    let sessionID: String
    let runs: [BgRun]
    @State private var open: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 8) {
                WorkingPulse()
                Text(runs.count == 1 ? "1 task runs in the background" : "\(runs.count) tasks run in the background")
                    .font(.subheadline.weight(.medium))
            }
            .foregroundStyle(Tok.fg2)
            ForEach(runs) { r in
                Button {
                    withAnimation(.snappy) { open = open == r.id ? nil : r.id }
                } label: {
                    HStack(spacing: 8) {
                        Image(systemName: r.tool == "Bash" ? "terminal" : "person.2").foregroundStyle(Tok.run).frame(width: 20)
                        Text(r.label.isEmpty ? r.tool : r.label).font(.subheadline).foregroundStyle(Tok.fg).lineLimit(2).multilineTextAlignment(.leading)
                        Spacer(minLength: 4)
                        Text(Self.since(r.startedAt)).font(.caption.monospacedDigit()).foregroundStyle(Tok.muted)
                        Image(systemName: open == r.id ? "chevron.down" : "chevron.right").font(.caption).foregroundStyle(Tok.muted)
                    }
                    .frame(minHeight: 44)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityHint(open == r.id ? "Hides its output" : "Shows its output")
                if open == r.id { BgOutputView(api: api, sessionID: sessionID, task: r.task) }
            }
        }
        .padding(12)
        .background(Tok.panel, in: RoundedRectangle(cornerRadius: 10))
        .overlay(RoundedRectangle(cornerRadius: 10).stroke(Tok.line, lineWidth: 1))
    }

    static func since(_ ms: Int64) -> String {
        let s = max(0, Int(Date().timeIntervalSince1970) - Int(ms / 1000))
        return s < 60 ? "\(s)s" : s < 3600 ? "\(s / 60)m" : "\(s / 3600)h"
    }
}

/// The last lines a task wrote; polls every 2 s while shown, and stops when the task ends.
struct BgOutputView: View {
    let api: APIClient
    let sessionID: String
    let task: String?
    @State private var text: String?
    @State private var source: String?
    @State private var redirectedTo: [String] = []
    @State private var error: String?
    @State private var askStop = false
    @State private var stopNote: String?
    @State private var end: (status: String, summary: String)?
    @State private var activeKey = ""
    @Environment(\.dynamicTypeSize) private var typeSize

    private var taskKey: String { "\(sessionID)|\(task ?? "")" }

    private var emptyMessage: String {
        if redirectedTo.isEmpty { return "No output yet." }
        return "No output yet. Redirected to \(redirectedTo.joined(separator: ", "))."
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if task == nil {
                note("The agent has not reported this task's id yet, so its output is not available.")
            } else if let error {
                note(redirectedTo.isEmpty ? error : "\(error) Redirected to \(redirectedTo.joined(separator: ", ")).")
                if let end {
                    Text("Ended: \(end.status)\(end.summary.isEmpty ? "" : " · " + end.summary)")
                        .font(.caption).foregroundStyle(end.status == "completed" ? Tok.muted : Tok.err)
                }
            } else if let text {
                if let source, !source.isEmpty, !text.isEmpty {
                    Text("Output from \(source)")
                        .font(.caption).foregroundStyle(Tok.muted)
                }
                ScrollViewReader { proxy in
                    ScrollView {
                        Text(text.isEmpty ? emptyMessage : text)
                            .font(Typo.mono(11.5)).foregroundStyle(Tok.fg).textSelection(.enabled)
                            .frame(maxWidth: .infinity, alignment: .leading)
                        Color.clear.frame(height: 1).id("end")
                    }
                    .frame(maxHeight: 260)
                    .onAppear { proxy.scrollTo("end", anchor: .bottom) }
                    .onChange(of: text) { _, _ in proxy.scrollTo("end", anchor: .bottom) }
                }
                .padding(8)
                .background(Tok.panel2, in: RoundedRectangle(cornerRadius: 8))
                .overlay(RoundedRectangle(cornerRadius: 8).stroke(Tok.line, lineWidth: 1))
                if let end {
                    Text("Ended: \(end.status)\(end.summary.isEmpty ? "" : " · " + end.summary)")
                        .font(.caption).foregroundStyle(end.status == "completed" ? Tok.muted : Tok.err)
                } else if task?.hasPrefix("b") == true { stopRow }
            } else {
                note("Loading output…")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .task(id: taskKey) {
            let currentKey = taskKey
            activeKey = currentKey
            text = nil
            source = nil
            redirectedTo = []
            error = nil
            end = nil
            askStop = false
            stopNote = nil
            guard let task else { return }
            var comps = URLComponents()
            comps.path = "/api/bg/output"
            comps.queryItems = [
                URLQueryItem(name: "session", value: sessionID),
                URLQueryItem(name: "task", value: task),
            ]
            let path = comps.string ?? "/api/bg/output"
            while !Task.isCancelled {
                do {
                    let r = try await api.get(path, as: BgOutputResponse.self)
                    guard !Task.isCancelled, activeKey == currentKey else { return }
                    let t = (r.text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
                    if t != text { text = t }
                    if r.source != source { source = r.source }
                    let redirs = r.redirectedTo ?? []
                    if redirs != redirectedTo { redirectedTo = redirs }
                    error = nil
                    if r.done == true {
                        end = (r.status ?? "completed", r.summary ?? "")
                        return
                    }
                } catch let e as APIError {
                    guard !Task.isCancelled, activeKey == currentKey else { return }
                    self.error = e.localizedDescription
                    if let body = e.rawBody, let d = try? JSONDecoder().decode(BgOutputResponse.self, from: body) {
                        if let redirs = d.redirectedTo, redirs != redirectedTo { redirectedTo = redirs }
                        if d.done == true {
                            end = (d.status ?? "completed", d.summary ?? "")
                            return
                        }
                    }
                } catch {
                    guard !Task.isCancelled, activeKey == currentKey else { return }
                    self.error = error.localizedDescription
                }
                try? await Task.sleep(for: .seconds(2))
            }
        }
    }

    @ViewBuilder private var stopRow: some View {
        VStack(alignment: .leading, spacing: 6) {
            if askStop {
                Text("Stop this command?").font(.footnote).foregroundStyle(Tok.muted)
                if typeSize.isAccessibilitySize {
                    VStack(alignment: .leading, spacing: 8) {
                        Button("Stop it", role: .destructive) { Task { await stop() } }.buttonStyle(.am(.deny))
                        Button("Keep it") { askStop = false }.buttonStyle(.am(.normal))
                    }
                } else {
                    HStack(spacing: 8) {
                        Button("Stop it", role: .destructive) { Task { await stop() } }.buttonStyle(.am(.deny))
                        Button("Keep it") { askStop = false }.buttonStyle(.am(.normal))
                    }
                }
            } else {
                HStack(spacing: 8) {
                    Button("Stop") { askStop = true }.buttonStyle(.am(.normal))
                    if let stopNote { Text(stopNote).font(.caption).foregroundStyle(Tok.muted) }
                }
            }
            if askStop, let stopNote { Text(stopNote).font(.caption).foregroundStyle(Tok.muted) }
        }
    }

    private func stop() async {
        let reqKey = taskKey
        askStop = false
        stopNote = "Stopping…"
        do {
            _ = try await api.post("/api/bg/stop", body: ["session": sessionID, "task": task ?? ""])
            guard activeKey == reqKey else { return }
            stopNote = "Stopped. The agent gets a notice."
            UINotificationFeedbackGenerator().notificationOccurred(.success)
        } catch {
            guard activeKey == reqKey else { return }
            stopNote = error.localizedDescription
        }
    }

    private func note(_ s: String) -> some View {
        Text(s).font(.caption).foregroundStyle(Tok.muted)
    }
}

private struct ThreadSearchHit: Decodable, Identifiable {
    var id: Int64
    var session: String
    var ts: Int64
    var kind: String
    var snippet: String
}

private struct ThreadSearchResult: Decodable {
    var total: Int
    var hits: [ThreadSearchHit]
}

/// The server's search over every session of one thread, including what the chat has not loaded.
struct ThreadSearchSheet: View {
    let api: APIClient
    let threadID: String
    let query: String
    var onPick: ((String, Int64) -> Void)?
    @Environment(\.dismiss) private var dismiss
    @State private var result: ThreadSearchResult?
    @State private var error: String?

    var body: some View {
        NavigationStack {
            List {
                if let error {
                    Text(error).font(.subheadline).foregroundStyle(Tok.err)
                } else if let result {
                    if result.hits.isEmpty {
                        Text("No message in this thread holds \u{201C}\(query)\u{201D}.").font(.subheadline).foregroundStyle(Tok.muted)
                    }
                    ForEach(result.hits) { h in
                        Button { onPick?(h.session, h.ts) } label: {
                            VStack(alignment: .leading, spacing: 4) {
                                Text(Self.plain(h.snippet)).font(.subheadline).foregroundStyle(Tok.fg).lineLimit(6).multilineTextAlignment(.leading)
                                Text("\(h.kind) · \(relativeTime(h.ts))").font(.caption).foregroundStyle(Tok.muted)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .padding(.vertical, 4)
                            .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .accessibilityHint("Shows this message in the chat")
                    }
                } else {
                    HStack(spacing: 8) { ProgressView(); Text("Searching every session of this thread").foregroundStyle(Tok.muted) }
                }
            }
            .listStyle(.plain)
            .navigationTitle(result.map { "\($0.total) in this thread" } ?? "Search this thread")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } } }
        }
        .task {
            let q = "thread:\(threadID) \(query)"
            do {
                result = try await api.get("/api/search?limit=50&q=\(q.addingPercentEncoding(withAllowedCharacters: .alphanumerics) ?? q)", as: ThreadSearchResult.self)
            } catch {
                self.error = error.localizedDescription
            }
        }
    }

    static func plain(_ s: String) -> String {
        s.replacingOccurrences(of: "<mark>", with: "").replacingOccurrences(of: "</mark>", with: "")
    }
}

/// A search hit to scroll to; the id makes a second tap on the same hit run again.
struct SearchJump: Equatable {
    var session: String
    var ts: Int64
    var id = UUID()
}

/// Tells the Mac which thread is on screen, every 30 s and on reconnect/resume, so pushes stay active.
struct ViewingReport: ViewModifier {
    let api: APIClient
    let ids: [String]
    let local: Bool
    @Environment(AppStore.self) private var store
    @Environment(\.scenePhase) private var phase
    private static let client = "iphone-" + (UIDevice.current.identifierForVendor?.uuidString.prefix(8).description ?? "x")

    func body(content: Content) -> some View {
        content
            .task(id: "\(ids)|\(phase == .active)|\(store.viewingEpoch)|\(store.resumeTick)") {
                guard local else { return }
                guard phase == .active else { await send([]); return }
                while !Task.isCancelled {
                    // An older Mac does not know this route; stop rather than ask again every 30 s.
                    let code = await send(ids)
                    if code == 404 || code == 428 || code == 403 { return }
                    try? await Task.sleep(for: .seconds(30))
                }
            }
            .onDisappear { if local { Task { await send([]) } } }
    }

    @discardableResult private func send(_ list: [String]) async -> Int {
        await api.postQuiet("/api/viewing", body: ["client": Self.client, "ids": list])
    }
}

/// A session on another machine with background tasks, read through the primary server's peer link.
struct PeerBgItem: Identifiable {
    var machine: String
    var session: String
    var title: String
    var runs: [BgRun]
    var id: String { machine + "/" + session }

    private struct Running: Decodable {
        struct Item: Decodable { var session: String; var title: String?; var cwd: String?; var runs: [BgRun] }
        var running: [Item]
    }

    static func load(_ machines: [FleetMachine]) async -> [PeerBgItem] {
        var out: [PeerBgItem] = []
        for m in machines where !m.isSelf && m.online {
            guard let r = try? await APIClient.peer(m.name).get("/api/bg/running", as: Running.self) else { continue }
            for it in r.running where !it.runs.isEmpty {
                let name = (it.title?.isEmpty == false ? it.title : nil) ?? (it.cwd as NSString?)?.lastPathComponent ?? it.session
                out.append(PeerBgItem(machine: m.name, session: it.session, title: name, runs: it.runs))
            }
        }
        return out
    }
}
