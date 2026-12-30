import SwiftUI

// Cross-agent handoff sheet ("Continue in...") matching HandoffModal.tsx.
struct ContinueInSheet: View {
    @Environment(AppStore.self) private var store
    @Environment(\.dismiss) private var dismiss

    let api: APIClient
    let sourceID: String
    let capTargetID: String
    let currentAgent: String
    let initialCwd: String
    let onContinued: (String?) -> Void

    @State private var caps: ThreadCapabilities?
    @State private var loadingCaps = true
    @State private var targetAgent = "claude"
    @State private var workDir = ""
    @State private var workDirTouched = false
    @State private var model = ""
    @State private var permMode = ""
    @State private var followUp = ""
    @State private var busy = false
    @State private var preview: APIClient.HandoffPreview?
    @State private var reviewedRequest: [String: String] = [:]
    @State private var showingPreview = false
    @State private var error: String?

    private static let defaultTargets = ["claude", "codex", "cursor", "opencode", "pi"]

    private var targets: [(id: String, label: String)] {
        let ids: [String]
        if let list = caps?.canContinueIn {
            ids = list
        } else {
            ids = Self.defaultTargets
        }
        return ids.map { id in
            let name = store.orchAgents?.first(where: { $0.id == id })?.name
            return (id: id, label: Self.labelFor(id, fallback: name))
        }
    }

    private static func labelFor(_ id: String, fallback: String?) -> String {
        switch id {
        case "claude": return "Claude"
        case "codex": return "Codex"
        case "cursor": return "Cursor"
        case "opencode": return "OpenCode"
        case "pi": return "Pi"
        case "hermes": return "Hermes"
        default: return (fallback?.isEmpty == false ? fallback! : agentName(id))
        }
    }

    private var sourceCwd: String {
        let c = caps?.cwd?.trimmingCharacters(in: .whitespaces) ?? ""
        return c.isEmpty ? initialCwd : c
    }

    private var cwdMissing: Bool { caps?.cwdExists == false }

    private var folderSuggestions: [String] {
        var out: [String] = []
        var seen = Set<String>()
        func add(_ p: String?) {
            let v = (p ?? "").trimmingCharacters(in: .whitespaces)
            guard !v.isEmpty, !seen.contains(v) else { return }
            seen.insert(v)
            out.append(v)
        }
        if !cwdMissing { add(sourceCwd) }
        add(caps?.cwdFallback)
        for f in store.recentFolders(12) { add(f) }
        return out
    }

    private var modelOptions: [ModelOption] {
        store.orchAgents?.first(where: { $0.id == targetAgent })?.modelRows ?? []
    }

    private var modeOptions: [(value: String, label: String)] {
        switch targetAgent {
        case "pi":
            return []
        case "opencode":
            return [("", "Default"), ("build", "Build"), ("plan", "Plan")]
        case "codex":
            return [("", "Default"), ("workspace-write", "Workspace write"), ("read-only", "Read only")]
        case "cursor", "cursor-agent":
            return [("", "Default"), ("agent", "Agent"), ("plan", "Plan"), ("ask", "Ask")]
        default:
            return [
                ("", "Default"),
                ("manual", "Ask each time"),
                ("acceptEdits", "Accept edits"),
                ("plan", "Plan first"),
                ("auto", "Auto"),
            ]
        }
    }

    private var targetLabel: String {
        targets.first(where: { $0.id == targetAgent })?.label ?? Self.labelFor(targetAgent, fallback: nil)
    }

    private var canSubmit: Bool {
        !busy && !loadingCaps && !targets.isEmpty && !(cwdMissing && workDir.trimmingCharacters(in: .whitespaces).isEmpty)
    }

    var body: some View {
        NavigationStack {
            Form {
                Section("Target agent") {
                    if targets.isEmpty {
                        Text("No target agents are available for this session.")
                            .font(.footnote)
                            .foregroundStyle(Tok.muted)
                    } else {
                        LazyVGrid(columns: [GridItem(.flexible(), spacing: 8), GridItem(.flexible(), spacing: 8)], spacing: 8) {
                            ForEach(targets, id: \.id) { t in
                                let on = t.id == targetAgent
                                Button {
                                    targetAgent = t.id
                                    model = ""
                                    permMode = ""
                                } label: {
                                    HStack(spacing: 8) {
                                        AgentGlyph(agent: t.id, size: 16)
                                        Text(t.label)
                                            .font(.subheadline.weight(.semibold))
                                            .foregroundStyle(Tok.fg)
                                            .lineLimit(2)
                                            .minimumScaleFactor(0.85)
                                            .multilineTextAlignment(.leading)
                                        Spacer(minLength: 0)
                                        if on {
                                            Image(systemName: "checkmark.circle.fill")
                                                .foregroundStyle(Tok.accent)
                                        }
                                    }
                                    .padding(.horizontal, 10)
                                    .frame(maxWidth: .infinity, minHeight: 42)
                                    .background(on ? Tok.accentSoft : Tok.panel2, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                                    .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke(on ? Tok.accent : Tok.line, lineWidth: on ? 1.5 : 1))
                                    .contentShape(Rectangle())
                                }
                                .buttonStyle(.plain)
                            }
                        }
                        .listRowInsets(EdgeInsets(top: 10, leading: 12, bottom: 10, trailing: 12))
                    }
                }
                .listRowBackground(Tok.panel)

                Section("Working directory") {
                    if cwdMissing {
                        VStack(alignment: .leading, spacing: 4) {
                            Label("Original folder no longer exists on disk", systemImage: "exclamationmark.triangle.fill")
                                .font(.footnote.weight(.semibold))
                                .foregroundStyle(Tok.need)
                            Text(sourceCwd.isEmpty ? "(none recorded)" : sourceCwd)
                                .font(.caption.monospaced())
                                .foregroundStyle(Tok.fg2)
                                .textSelection(.enabled)
                            Text("Choose an existing folder below to start a handoff thread there.")
                                .font(.caption)
                                .foregroundStyle(Tok.muted)
                        }
                        .padding(10)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .background(Tok.needSoft, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                        .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke(Tok.need.opacity(0.45), lineWidth: 1))
                    }
                    TextField("/path/to/folder", text: Binding(
                        get: { workDir },
                        set: { workDir = $0; workDirTouched = true }
                    ))
                        .font(.footnote.monospaced())
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                    if !folderSuggestions.isEmpty {
                        Menu {
                            ForEach(folderSuggestions, id: \.self) { folder in
                                Button {
                                    workDir = folder
                                    workDirTouched = true
                                } label: {
                                    Text(folder)
                                }
                            }
                        } label: {
                            Label("Choose recent folder", systemImage: "folder")
                                .font(.subheadline)
                                .foregroundStyle(Tok.accent)
                        }
                    }
                }
                .listRowBackground(Tok.panel)

                if !modelOptions.isEmpty || !modeOptions.isEmpty {
                    Section("Options") {
                        if !modelOptions.isEmpty {
                            Picker("Model", selection: $model) {
                                Text("Agent default").tag("")
                                ForEach(modelOptions, id: \.id) { m in
                                    Text(m.shown).tag(m.id)
                                }
                            }
                        }
                        if !modeOptions.isEmpty {
                            Picker("Mode", selection: $permMode) {
                                ForEach(modeOptions, id: \.value) { m in
                                    Text(m.label).tag(m.value)
                                }
                            }
                        }
                    }
                    .listRowBackground(Tok.panel)
                }

                Section("Follow-up prompt (optional)") {
                    TextField("Summarize what the next agent should focus on...", text: $followUp, axis: .vertical)
                        .lineLimit(3...8)
                }
                .listRowBackground(Tok.panel)

                if let error {
                    Section {
                        Text(error)
                            .font(.footnote)
                            .foregroundStyle(Tok.err)
                    }
                    .listRowBackground(Tok.errSoft)
                }
            }
            .scrollContentBackground(.hidden)
            .background(Tok.bg)
            .navigationTitle("Continue in...")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                        .disabled(busy)
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button {
                        Task { await preparePreview() }
                    } label: {
                        if busy || loadingCaps {
                            ProgressView()
                        } else {
                            Text("Preview")
                        }
                    }
                    .disabled(!canSubmit)
                }
            }
        }
        .sheet(isPresented: $showingPreview) {
            if let preview {
                NavigationStack {
                    List {
                        Section("From \(currentAgent) to \(preview.agent)") {
                            Text(preview.source).textSelection(.enabled)
                            if let machine = caps?.machine { Text(machine) }
                            Text(reviewedRequest["cwd"] ?? sourceCwd).textSelection(.enabled)
                            Text("Mode · " + (reviewedRequest["mode"] ?? "Agent default"))
                        }
                        Section(preview.nativeResume ? "Resume prompt" : "Context and prompt") {
                            Text(preview.prompt.isEmpty ? "Resume without a new prompt." : preview.prompt)
                                .font(.body.monospaced()).textSelection(.enabled)
                        }
                    }
                    .navigationTitle("Review handoff")
                    .navigationBarTitleDisplayMode(.inline)
                    .toolbar {
                        ToolbarItem(placement: .cancellationAction) { Button("Edit") { showingPreview = false }.disabled(busy) }
                        ToolbarItem(placement: .confirmationAction) {
                            Button(preview.nativeResume ? "Resume" : "Send") { Task { await submit(preview) } }.disabled(busy)
                        }
                    }
                    .interactiveDismissDisabled(busy)
                }
            }
        }
        .task {
            loadingCaps = true
            defer { loadingCaps = false }
            workDir = initialCwd
            let firstOther = targets.first(where: { $0.id != currentAgent })?.id ?? targets.first?.id ?? "claude"
            targetAgent = firstOther
            if store.orchAgents == nil {
                await store.loadOrchAgents()
            }
            do {
                let loaded = try await api.threadCapabilities(capTargetID)
                caps = loaded
                let updatedTargets = targets
                if !updatedTargets.contains(where: { $0.id == targetAgent }) {
                    targetAgent = updatedTargets.first(where: { $0.id != currentAgent })?.id ?? updatedTargets.first?.id ?? ""
                    model = ""
                    permMode = ""
                }
                if !workDirTouched {
                    if loaded.cwdExists == false, let fb = loaded.cwdFallback, !fb.isEmpty {
                        workDir = fb
                    } else if loaded.cwdExists == true, let c = loaded.cwd, !c.isEmpty {
                        workDir = c
                    } else if workDir.isEmpty {
                        workDir = loaded.cwd ?? loaded.cwdFallback ?? ""
                    }
                }
            } catch {
                // Keep default targets/initial cwd on older daemons without /capabilities.
            }
        }
    }

    private func preparePreview() async {
        let trimmedCwd = workDir.trimmingCharacters(in: .whitespaces)
        if cwdMissing && trimmedCwd.isEmpty {
            error = "Choose an existing working directory."
            return
        }
        // Only send cwd override when edited or replacing a missing folder so native resume stays intact.
        let sendCwd: String? = (workDirTouched || cwdMissing) ? (trimmedCwd.isEmpty ? nil : trimmedCwd) : nil
        busy = true
        error = nil
        defer { busy = false }
        do {
            var request = ["sessionId": sourceID, "targetAgent": targetAgent]
            request["cwd"] = sendCwd
            if !model.isEmpty { request["model"] = model }
            if !permMode.isEmpty { request["mode"] = permMode }
            let prompt = followUp.trimmingCharacters(in: .whitespacesAndNewlines)
            if !prompt.isEmpty { request["followUp"] = prompt }
            let result = try await api.previewHandoff(request)
            guard result.source == sourceID else {
                error = "The source session changed. Open the thread again."
                return
            }
            reviewedRequest = request
            preview = result
            showingPreview = true
        } catch let e as APIError where e.status == 405 {
            error = "Update Agent Monitor on the Mac to preview the handoff."
        } catch { self.error = error.localizedDescription }
    }

    private func submit(_ preview: APIClient.HandoffPreview) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        do {
            let newID = try await api.continueIn(reviewedRequest, expectedPrompt: preview.prompt)
            showingPreview = false
            ToastCenter.shared.show(newID != nil ? "Continued in \(targetLabel)" : "Continued in terminal", icon: "arrow.triangle.branch")
            dismiss()
            onContinued(newID)
        } catch {
            showingPreview = false
            self.error = error.localizedDescription
        }
    }
}
