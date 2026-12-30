import SwiftUI

// The task board (/api/board/tasks): the same list as the Tasks page on the Mac.
struct BAttempt: Codable, Identifiable, Hashable {
    var id: String
    var threadId: String?
    var startedAt: Int64
    var endedAt: Int64?
    var status: String
    var result: String?
    var costUsd: Double?
}

struct BTask: Codable, Identifiable, Hashable {
    var id: String
    var title: String
    var body: String?
    var labels: [String]?
    var after: [String]?
    var status: String
    var claimer: String?
    var result: String?
    var cwd: String?
    var agent: String?
    var threadId: String?
    var createdAt: Int64
    var updatedAt: Int64
    var blocked: Bool?
    var attempts: [BAttempt]?
    var stopping: Bool?
    var requireReview: Bool?

    /// The column the Mac page shows this task in.
    var lane: String {
        switch status {
        case "open": return blocked == true ? "wait" : "ready"
        case "claimed": return "work"
        case "review": return "review"
        case "done", "failed", "cancelled": return status
        default: return "unknown"
        }
    }
}

struct BEvent: Codable, Hashable {
    var seq: Int64
    var at: Int64
    var who: String
    var kind: String
    var text: String?
}

private struct BList: Decodable { var tasks: [BTask]?; var paused: Bool? }
private struct BOne: Decodable { var task: BTask; var events: [BEvent]?; var paused: Bool? }
private struct BCreate: Encodable { var title: String; var body: String; var cwd: String; var agent: String; var after: [String]; var requireReview: Bool }
private struct BText: Encodable { var text: String }

extension APIClient {
    fileprivate func boardList() async throws -> BList { try await get("/api/board/tasks", as: BList.self) }
    func boardTasks() async throws -> [BTask] { try await boardList().tasks ?? [] }
    func boardPause(_ paused: Bool) async throws {
        _ = try await post("/api/board/pause", body: ["paused": paused])
    }
    fileprivate func boardTask(_ id: String) async throws -> BOne { try await get("/api/board/tasks/\(enc(id))", as: BOne.self) }
    func boardCreate(title: String, body: String, cwd: String, agent: String, after: [String], requireReview: Bool = false) async throws {
        try await postJSON("/api/board/tasks", BCreate(title: title, body: body, cwd: cwd, agent: agent, after: after, requireReview: requireReview))
    }
    func boardAct(_ id: String, _ action: String, text: String = "") async throws {
        try await postJSON("/api/board/tasks/\(enc(id))/\(action)", BText(text: text))
    }
}

private let lanes: [(key: String, title: String)] = [
    ("review", "Needs review"), ("failed", "Failed"), ("cancelled", "Cancelled"), ("unknown", "Check status"), ("work", "Working"), ("ready", "Ready"), ("wait", "Waiting"), ("done", "Done"),
]

private func laneColor(_ lane: String) -> Color {
    switch lane {
    case "review": return Tok.need
    case "failed": return Tok.err
    case "work": return Tok.run
    case "ready": return Tok.accent
    case "done": return Tok.ok
    default: return Tok.muted
    }
}

struct TasksSheet: View {
    @Environment(AppStore.self) private var store
    @Environment(\.dismiss) private var dismiss
    @Environment(\.scenePhase) private var phase
    @State private var tasks: [BTask]?
    @State private var error: String?
    @State private var loadedAt: Date?
    @State private var showNew = false
    @State private var paused: Bool?
    @State private var changingPause = false
    @State private var pauseError: String?
    @State private var allDone = false
    @State private var path: [BTask] = []

    var body: some View {
        NavigationStack(path: $path) {
            List {
                if let error {
                    if tasks != nil {
                        RefreshFailedBanner { Task { await reload() } }.listRowBackground(Tok.bg)
                    } else {
                        Text(error).font(.footnote).foregroundStyle(Tok.err).listRowBackground(Tok.bg)
                    }
                }
                if let paused {
                    Section {
                        Button {
                            changingPause = true
                            Task {
                                defer { changingPause = false }
                                do {
                                    try await APIClient.shared.boardPause(!paused)
                                    pauseError = nil
                                    await reload()
                                } catch { pauseError = error.localizedDescription }
                            }
                        } label: {
                            Label(paused ? "Resume task starts" : "Pause task starts",
                                  systemImage: paused ? "play.circle" : "pause.circle")
                        }
                        .disabled(changingPause)
                        if let pauseError { Text(pauseError).foregroundStyle(Tok.err) }
                    } footer: {
                        Text(paused ? "New task starts are paused. Running tasks continue." : "Pause blocks manual and automatic agent starts on this Mac.")
                    }
                }
                if let tasks, !tasks.isEmpty { UpdatedAgo(date: loadedAt).listRowBackground(Tok.bg) }
                if let tasks, tasks.isEmpty {
                    VStack(spacing: 8) {
                        Text("No tasks").font(.headline)
                        Text("Add a task. Give it a folder and an agent, and the Mac starts that agent when the task is ready.")
                            .font(.subheadline).foregroundStyle(Tok.muted).multilineTextAlignment(.center)
                        Button("New task") { showNew = true }.buttonStyle(AMButton(kind: .accent, big: true)).padding(.top, 4)
                    }
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 12)
                    .listRowBackground(Tok.bg)
                }
                ForEach(lanes, id: \.key) { lane in
                    let rows = (tasks ?? []).filter { $0.lane == lane.key }.sorted { $0.updatedAt > $1.updatedAt }
                    if !rows.isEmpty {
                        Section {
                            ForEach(lane.key == "done" && !allDone ? Array(rows.prefix(5)) : rows) { t in
                                NavigationLink(value: t) { TaskRow(task: t) }
                                    .listRowBackground(Tok.panel)
                            }
                            if lane.key == "done" && rows.count > 5 && !allDone {
                                Button("Show \(rows.count - 5) more") { allDone = true }
                                    .font(.subheadline).listRowBackground(Tok.panel)
                            }
                        } header: {
                            HStack(spacing: 6) {
                                Circle().fill(laneColor(lane.key)).frame(width: 7, height: 7)
                                Text(lane.title)
                                Text("\(rows.count)").foregroundStyle(Tok.muted)
                            }
                        }
                    }
                }
            }
            .scrollContentBackground(.hidden)
            .background(Tok.bg)
            .overlay { if tasks == nil && error == nil { ProgressView() } }
            .navigationTitle("Tasks")
            .navigationBarTitleDisplayMode(.inline)
            .navigationDestination(for: BTask.self) { t in TaskDetail(id: t.id, initial: t, tasks: tasks ?? [], onChange: reload) }
            .toolbar {
                ToolbarItem(placement: .topBarLeading) { Button("Done") { dismiss() } }
                ToolbarItem(placement: .topBarTrailing) {
                    Button { showNew = true } label: { Image(systemName: "plus") }.accessibilityLabel("New task")
                        .dynamicTypeSize(...DynamicTypeSize.xxxLarge)
                }
            }
            .refreshable { await reload() }
            .sheet(isPresented: $showNew, onDismiss: { store.taskDraft = nil }) {
                NewTaskForm(tasks: tasks ?? [], draft: store.taskDraft) { await reload() }
                    .amSheet()
            }
            .onAppear { if store.taskDraft != nil { showNew = true } }
            .onChange(of: store.taskDraft) { _, d in if d != nil { showNew = true } }
            .onChange(of: store.openTaskID) { _, id in if id != nil { Task { await reload() } } }
        }
        // The socket sends {kind:"board"} on each change; a slow read covers a missed event.
        .task(id: "\(store.boardTick)|\(phase == .active)|\(store.resumeTick)") {
            guard phase == .active else { return }
            await reload()
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 60_000_000_000)
                if Task.isCancelled { return }
                await reload()
            }
        }
    }

    private func reload() async {
        do {
            let list = try await APIClient.shared.boardList()
            tasks = list.tasks ?? []
            paused = list.paused
            error = nil
            loadedAt = Date()
            if let id = store.openTaskID, let t = tasks?.first(where: { $0.id == id }) {
                store.openTaskID = nil
                path = [t]
            }
        } catch {
            if !Task.isCancelled { self.error = error.localizedDescription }
        }
    }
}

private struct TaskRow: View {
    let task: BTask

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(task.title).font(.body.weight(.medium)).lineLimit(2)
            HStack(spacing: 6) {
                if let cwd = task.cwd, !cwd.isEmpty {
                    ProjectGlyph(name: (cwd as NSString).lastPathComponent, cwd: cwd, size: 12)
                    Text((cwd as NSString).lastPathComponent).lineLimit(1)
                }
                if let a = task.agent, !a.isEmpty { Text(a) }
                if task.stopping == true { Text("Stopping").foregroundStyle(Tok.need) }
                if task.requireReview == true { Image(systemName: "person.badge.shield.checkmark").accessibilityLabel("Review required") }
                Spacer(minLength: 0)
                Text(ago(task.updatedAt))
            }
            .font(.caption).foregroundStyle(Tok.muted)
            if let r = task.result, !r.isEmpty, ["review", "failed", "done", "cancelled"].contains(task.lane) {
                Text(r).font(.caption).foregroundStyle(Tok.fg2).lineLimit(2)
            }
        }
        .padding(.vertical, 2)
    }
}

private func ago(_ ms: Int64) -> String {
    let s = max(0, Int(Date().timeIntervalSince1970) - Int(ms / 1000))
    if s < 60 { return "now" }
    if s < 3600 { return "\(s / 60)m" }
    if s < 86400 { return "\(s / 3600)h" }
    return "\(s / 86400)d"
}

private struct TaskDetail: View {
    @Environment(AppStore.self) private var store
    let id: String
    let initial: BTask
    let tasks: [BTask]
    let onChange: () async -> Void
    @State private var task: BTask?
    @State private var paused = true
    @State private var evidence = ""
    private var manualClaim: Bool { t.status == "claimed" && (t.threadId ?? "").isEmpty && t.claimer != "starting" }
    @State private var events: [BEvent] = []
    @State private var note = ""
    @State private var busy = false
    @State private var confirmCancel = false
    @State private var error: String?

    private var t: BTask { task ?? tasks.first { $0.id == id } ?? initial }
    private var children: [BTask] { tasks.filter { $0.after?.contains(id) == true } }
    private var blockers: [BTask] { tasks.filter { t.after?.contains($0.id) == true && $0.status != "done" } }

    @ViewBuilder private var history: some View {
        if t.requireReview == true { Label("A person must approve completion.", systemImage: "person") }
        if !blockers.isEmpty {
            Section("Waiting for") {
                ForEach(blockers) { row in NavigationLink(value: row) { Text(row.title + " · " + row.status) } }
            }
        }
        if !children.isEmpty {
            Section("Dependent tasks") {
                ForEach(children) { row in
                    NavigationLink(value: row) { Text(row.title + " · " + (row.blocked == true ? "blocked" : row.status)) }
                }
            }
        }
        if let attempts = t.attempts, !attempts.isEmpty {
            Section("Attempts") {
                ForEach(attempts.reversed()) { attempt in
                    VStack(alignment: .leading, spacing: 4) {
                        Text(attempt.status.capitalized + " · " + ago(attempt.startedAt) + " ago")
                        if let cost = attempt.costUsd { Text(cost, format: .currency(code: "USD")) }
                        if let result = attempt.result { Text(result).textSelection(.enabled) }
                        if let tid = attempt.threadId, !tid.isEmpty {
                            Button("Open attempt") { store.showTasks = false; store.workspacePath = [tid] }
                        }
                    }.font(.subheadline)
                }
            }
        }
    }

    var body: some View {
        List {
            Section {
                VStack(alignment: .leading, spacing: 6) {
                    Text(t.title).font(.title3.weight(.semibold))
                    HStack(spacing: 6) {
                        Circle().fill(laneColor(t.lane)).frame(width: 7, height: 7)
                        Text(t.stopping == true ? "stopping" : t.blocked == true ? "waiting" : t.status)
                        if let cwd = t.cwd, !cwd.isEmpty { Text("· " + (cwd as NSString).lastPathComponent) }
                        if let a = t.agent, !a.isEmpty { Text("· " + a) }
                    }
                    .font(.caption).foregroundStyle(Tok.muted)
                }
                if let b = t.body, !b.isEmpty { Text(b).font(.subheadline).textSelection(.enabled) }
            }
            .listRowBackground(Tok.panel)
            history
            if let r = t.result, !r.isEmpty {
                Section("Result") { Text(r).font(.subheadline).textSelection(.enabled) }.listRowBackground(Tok.panel)
            }
            Section {
                if let tid = t.threadId, !tid.isEmpty {
                    Button { store.showTasks = false; store.workspacePath = [tid] } label: {
                        Label("Open thread", systemImage: "bubble.left.and.text.bubble.right")
                    }
                }
                if t.lane == "ready" && !(t.cwd ?? "").isEmpty {
                    Button { act("start") } label: { Label(paused ? "Starts paused" : "Start now", systemImage: "play.fill") }
                        .disabled(paused)
                }
                if (t.status == "review" || ((t.status == "open" || manualClaim) && t.requireReview != true)) && t.blocked != true {
                    Button { act("complete") } label: { Label(t.status == "review" ? "Accept" : "Mark done", systemImage: "checkmark.circle") }
                }
                if manualClaim && t.requireReview == true && t.blocked != true {
                    TextField("Result for review", text: $evidence, axis: .vertical)
                    Button("Submit for review") { act("complete", text: evidence) }
                        .disabled(evidence.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                }
                if ["review", "done", "failed", "cancelled"].contains(t.status) {
                    Button { act("reopen") } label: { Label("Reopen", systemImage: "arrow.uturn.backward") }
                }
                if ["open", "claimed", "review"].contains(t.status) {
                    Button(role: .destructive) { confirmCancel = true } label: { Label("Cancel task", systemImage: "xmark.circle") }
                }
            }
            .disabled(busy || t.stopping == true)
            .listRowBackground(Tok.panel)
            Section("Note") {
                TextField("Add a note", text: $note, axis: .vertical).lineLimit(1...5)
                Button("Post note") { act("post", text: note) }
                    .disabled(busy || note.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
            .listRowBackground(Tok.panel)
            if let error { Text(error).font(.footnote).foregroundStyle(Tok.err).listRowBackground(Tok.bg) }
            if !events.isEmpty {
                Section("Activity") {
                    ForEach(events.reversed(), id: \.seq) { e in
                        VStack(alignment: .leading, spacing: 2) {
                            HStack {
                                Text(e.kind).font(.caption.weight(.semibold))
                                Text(e.who).font(.caption).foregroundStyle(Tok.muted).lineLimit(1)
                                Spacer()
                                Text(ago(e.at)).font(.caption).foregroundStyle(Tok.muted)
                            }
                            if let x = e.text, !x.isEmpty { Text(x).font(.caption).foregroundStyle(Tok.fg2).lineLimit(6) }
                        }
                    }
                }
                .listRowBackground(Tok.panel)
            }
        }
        .scrollContentBackground(.hidden)
        .background(Tok.bg)
        .navigationTitle("Task")
        .navigationBarTitleDisplayMode(.inline)
        .task(id: store.boardTick) { await load() }
        .confirmationDialog("Cancel this task?", isPresented: $confirmCancel, titleVisibility: .visible) {
            Button("Cancel task", role: .destructive) { act("cancel") }
            if t.status == "claimed" && !(t.threadId ?? "").isEmpty {
                Button("Stop the agent and its child threads", role: .destructive) { act("cancel-tree") }
            }
            Button("Keep", role: .cancel) {}
        } message: {
            Text("This leaves dependent tasks on the board.")
        }
    }

    private func load() async {
        guard let r = try? await APIClient.shared.boardTask(id) else { return }
        paused = r.paused ?? false
        task = r.task
        events = r.events ?? []
    }

    private func act(_ action: String, text: String = "") {
        busy = true
        Task {
            do {
                try await APIClient.shared.boardAct(id, action, text: text)
                if action == "post" { note = "" }
                error = nil
            } catch {
                self.error = error.localizedDescription
            }
            await load()
            await onChange()
            busy = false
        }
    }
}

private struct NewTaskForm: View {
    @Environment(AppStore.self) private var store
    @Environment(\.dismiss) private var dismiss
    let tasks: [BTask]
    let draft: TaskDraft?
    let onSaved: () async -> Void
    @State private var requireReview = false
    @State private var after: Set<String> = []
    @State private var title = ""
    @State private var body_ = ""
    @State private var cwd = ""
    @State private var agent = ""
    @State private var busy = false
    @State private var error: String?

    /// Folders of recent local threads, newest first.
    private var folders: [String] {
        var seen = Set<String>()
        let first = (draft?.cwd).map { $0.isEmpty ? [] : [$0] } ?? []
        if let f = first.first { seen.insert(f) }
        return first + store.threads.sorted { $0.lastAt > $1.lastAt }.compactMap { t in
            guard t.machine == nil, !t.cwd.isEmpty, seen.insert(t.cwd).inserted else { return nil }
            return t.cwd
        }.prefix(15).map { $0 }
    }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    TextField("Title", text: $title)
                    Toggle("Require human review", isOn: $requireReview)
                    TextField("Details for the agent (optional)", text: $body_, axis: .vertical).lineLimit(3...8)
                }
                Section {
                    Picker("Folder", selection: $cwd) {
                        Text("None").tag("")
                        ForEach(folders, id: \.self) { f in Text((f as NSString).lastPathComponent).tag(f) }
                    }
                    Picker("Agent", selection: $agent) {
                        Text("None (a person or an agent claims it)").tag("")
                        Text("Claude").tag("claude")
                        Text("Codex").tag("codex")
                    }
                    .disabled(cwd.isEmpty)
                } footer: {
                    Text(agent.isEmpty ? "With no agent, the task waits on the board until someone claims it."
                         : "The Mac starts \(agent) in this folder when the task is ready.")
                }
                let open = tasks.filter { ["open", "claimed", "review"].contains($0.status) }.sorted { $0.updatedAt > $1.updatedAt }
                if !open.isEmpty {
                    Section {
                        ForEach(open) { t in
                            Toggle(isOn: Binding(get: { after.contains(t.id) }, set: { on in
                                if on { after.insert(t.id) } else { after.remove(t.id) }
                            })) { Text(t.title).lineLimit(2) }
                        }
                    } header: { Text("Waits for") } footer: {
                        Text("The task becomes ready when every chosen task is done.")
                    }
                }
                if let error { Text(error).foregroundStyle(Tok.err) }
            }
            .scrollContentBackground(.hidden)
            .background(Tok.bg)
            .onAppear {
                guard let d = draft, title.isEmpty else { return }
                title = d.title; body_ = d.body
                cwd = d.cwd
            }
            .navigationTitle("New task")
            .navigationBarTitleDisplayMode(.inline)
            .onChange(of: cwd) { _, c in
                if c.isEmpty { agent = "" } else if agent.isEmpty { agent = "claude" }
            }
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("Cancel") { dismiss() } }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Add") { save() }
                        .disabled(busy || title.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                }
            }
        }
    }

    private func save() {
        busy = true
        Task {
            do {
                try await APIClient.shared.boardCreate(title: title, body: body_, cwd: cwd, agent: cwd.isEmpty ? "" : agent, after: Array(after), requireReview: requireReview)
                await onSaved()
                dismiss()
            } catch {
                self.error = error.localizedDescription
            }
            busy = false
        }
    }
}
