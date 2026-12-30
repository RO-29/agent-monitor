import SwiftUI

struct SettingsView: View {
    @Environment(AppStore.self) private var store
    @State private var pairLink = ""
    @State private var pairing = false
    @State private var pairMsg: (String, Bool)?
    @State private var healthMsg: (String, Bool)?
    @State private var checking = false
    @State private var savedToken = PairLink.mask(Config.password)
    @State private var pairedHaptic = 0
    @AppStorage("voice.cleanup") private var voiceCleanup = VoiceCleanup.always.rawValue
    @AppStorage(ReaderMode.storageKey) private var readerModeRaw = ReaderMode.calm.rawValue
    @AppStorage(ReaderMode.prevStorageKey) private var readerPrevModeRaw = ReaderMode.calm.rawValue
    @AppStorage(kAppLockKey) private var appLock = false
    @AppStorage(AgentsGlance.liveKey) private var liveOn = true
    @State private var bioOn = Bio.enabled
    @State private var bioBusy = false
    @State private var bioMsg: String?
    @State private var cursorHold = 30
    @State private var cursorHoldLoaded = false
    @State private var autoResumeOnReboot = true
    @State private var resumeMaxSessions = 15
    @State private var resumeBusy = false
    @State private var resumeMsg: String?
    @State private var showResumeSheet = false
    @State private var activeResumeJob: ResumeJob?

    var body: some View {
        @Bindable var store = store
        NavigationStack(path: $store.settingsPath) {
            Form {
                Section {
                    HStack {
                        Text("Status")
                        Spacer()
                        ConnectionChip(showLabel: true)
                    }
                    NavigationLink(value: SettingsRoute.server) {
                        LabeledContent("Server") {
                            Text(hostLabel).font(.subheadline.monospaced()).lineLimit(2).truncationMode(.middle).multilineTextAlignment(.trailing)
                        }
                    }
                    LabeledContent("Token") {
                        Text(savedToken).font(.subheadline.monospaced())
                    }
                    NavigationLink(value: SettingsRoute.machines) {
                        LabeledContent("Other machines") {
                            Text(store.machines.isEmpty ? "None" : "\(store.machines.count)").font(.subheadline)
                        }
                    }
                    Button { Task { await checkHealth() } } label: {
                        HStack {
                            Text("Test connection")
                            Spacer()
                            if checking { ProgressView() }
                        }
                    }
                    .disabled(checking)
                    if let (m, ok) = healthMsg {
                        Label(m, systemImage: ok ? "checkmark.circle.fill" : "exclamationmark.triangle.fill")
                            .font(.footnote).foregroundStyle(ok ? Tok.ok : Tok.err)
                    }
                    if let err = store.lastError {
                        Label(err, systemImage: "exclamationmark.triangle.fill").font(.footnote).foregroundStyle(Tok.err)
                    }
                } header: {
                    header("Connection")
                }
                .listRowBackground(Tok.panel)

                Section {
                    TextField("Paste the pair link from your Mac", text: $pairLink, axis: .vertical)
                        .font(.subheadline.monospaced())
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                        .lineLimit(1...3)
                    Button {
                        if let s = UIPasteboard.general.string { pairLink = s }
                    } label: { Label("Paste from clipboard", systemImage: "doc.on.clipboard") }
                    Button { Task { await pair() } } label: {
                        HStack {
                            Text(pairing ? "Pairing" : "Pair this phone").fontWeight(.semibold)
                            Spacer()
                            if pairing { ProgressView() }
                        }
                    }
                    .disabled(pairing || pairLink.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    if let (m, ok) = pairMsg {
                        Label(m, systemImage: ok ? "checkmark.circle.fill" : "exclamationmark.triangle.fill")
                            .font(.footnote).foregroundStyle(ok ? Tok.ok : Tok.err)
                    }
                } header: {
                    header("Pair")
                } footer: {
                    Text("On the Mac, open Settings, Devices, add this phone and copy its pair link. The link works once, for 5 minutes.")
                }
                .listRowBackground(Tok.panel)

                Section {
                    Toggle(isOn: $appLock) {
                        Label { Text("Lock with Face ID") } icon: {
                            Image(systemName: "faceid").font(.footnote.weight(.semibold)).foregroundStyle(Tok.onAccent)
                                .frame(width: 28, height: 28).background(Tok.accent, in: RoundedRectangle(cornerRadius: 7))
                        }
                    }
                    Toggle(isOn: Binding(get: { bioOn }, set: { on in Task { await setBio(on) } })) {
                        Label { Text("Face ID for approvals") } icon: {
                            Image(systemName: "checkmark.shield").font(.footnote.weight(.semibold)).foregroundStyle(Tok.onAccent)
                                .frame(width: 28, height: 28).background(Tok.ok, in: RoundedRectangle(cornerRadius: 7))
                        }
                    }
                    .disabled(bioBusy || (!Bio.available && !bioOn))
                    if let bioMsg { Text(bioMsg).font(.footnote).foregroundStyle(Tok.err) }
                } header: {
                    header("Security")
                } footer: {
                    Text(Bio.available || bioOn
                         ? "With Face ID for approvals, the Mac accepts an approval or a settings change from this phone only with a Face ID signature from this phone. A copied token cannot approve. Allow and Yes on a notification open the app first."
                         : "This phone has no Face ID set up, so Face ID for approvals is not available.")
                }
                .listRowBackground(Tok.panel)

                Section {
                    Toggle(isOn: Binding(
                        get: { autoResumeOnReboot },
                        set: { newVal in
                            let prev = autoResumeOnReboot
                            autoResumeOnReboot = newVal
                            Task { await updateResumeSettings(auto: newVal, revertAuto: prev) }
                        }
                    )) {
                        Label { Text("Auto-resume on Mac restart") } icon: {
                            Image(systemName: "arrow.clockwise.circle").font(.footnote.weight(.semibold)).foregroundStyle(Tok.onAccent)
                                .frame(width: 28, height: 28).background(Tok.accent, in: RoundedRectangle(cornerRadius: 7))
                        }
                    }
                    .disabled(resumeBusy)
                    .task {
                        if let rs = try? await APIClient.shared.resumeSettings() {
                            autoResumeOnReboot = rs.autoResumeOnReboot
                            resumeMaxSessions = max(1, min(50, rs.maxSessions))
                        }
                    }
                    Stepper(value: Binding(
                        get: { resumeMaxSessions },
                        set: { newVal in
                            let prev = resumeMaxSessions
                            resumeMaxSessions = newVal
                            Task { await updateResumeSettings(maxCount: newVal, revertMax: prev) }
                        }
                    ), in: 1...50) {
                        LabeledContent("Max sessions per batch") {
                            Text("\(resumeMaxSessions)").font(.subheadline.monospacedDigit())
                        }
                    }
                    .disabled(resumeBusy)
                    Button {
                        showResumeSheet = true
                    } label: {
                        Label("Resume stopped sessions", systemImage: "play.circle")
                    }
                    if let resumeMsg {
                        Text(resumeMsg).font(.footnote).foregroundStyle(Tok.err)
                    }
                } header: {
                    header("Session restore")
                } footer: {
                    Text("Restores open terminal CLI sessions (Claude Code, Codex CLI, Cursor CLI, OpenCode, Pi) in tmux panes after a Mac restart. Desktop apps are excluded.")
                }
                .listRowBackground(Tok.panel)

                Section {
                    Stepper(value: $cursorHold, in: 0...55) {
                        LabeledContent("Cursor waits for a message after a turn (minutes)") {
                            Text(cursorHold == 0 ? "Off" : "\(cursorHold)").font(.subheadline.monospacedDigit())
                        }
                    }
                    .task { cursorHold = await APIClient.shared.approvalCursorHoldMin(); cursorHoldLoaded = true }
                    .onChange(of: cursorHold) { _, v in
                        guard cursorHoldLoaded else { return }
                        Task { try? await APIClient.shared.setApprovalCursorHoldMin(v) }
                    }
                } header: {
                    header("Approvals")
                } footer: {
                    Text("After a Cursor turn ends, the Mac keeps the chat open for your message for this long. 0 turns it off.")
                }
                .listRowBackground(Tok.panel)

                Section {
                    Toggle(isOn: $liveOn) {
                        Label { Text("Live Activity") } icon: {
                            Image(systemName: "rectangle.inset.topright.filled").font(.footnote.weight(.semibold)).foregroundStyle(Tok.onAccent)
                                .frame(width: 28, height: 28).background(Tok.run, in: RoundedRectangle(cornerRadius: 7))
                        }
                    }
                    .onChange(of: liveOn) { _, _ in Task { await AgentsGlance.live(store.glance()) } }
                } header: {
                    header("Lock screen")
                } footer: {
                    Text("Shows how many agents wait and work on the lock screen and in the Dynamic Island. It updates while the app runs, and it shows as old after 15 minutes without an update. Add the Agents widget from the home screen.")
                }
                .listRowBackground(Tok.panel)

                Section {
                    UsageStrip()
                } header: {
                    header("Usage")
                } footer: {
                    Text("Plan windows come from each agent. Tokens per model are counted from this Mac's transcripts.")
                }
                .listRowBackground(Tok.panel)

                Section {
                    NavigationLink(value: SettingsRoute.alerts) {
                        row("Alerts", "bell.badge", Tok.err, badge: 0, total: nil)
                    }
                    NavigationLink(value: SettingsRoute.commands) {
                        row("History", "clock.arrow.circlepath", Tok.need, badge: 0, total: nil)
                    }
                    NavigationLink(value: SettingsRoute.storage) {
                        row("Storage", "externaldrive", Tok.codex, badge: 0, total: nil)
                    }
                    Picker(selection: Binding(
                        get: { ReaderMode(rawValue: readerModeRaw) ?? .calm },
                        set: { next in
                            if next == .focus {
                                let cur = ReaderMode(rawValue: readerModeRaw) ?? .calm
                                if cur != .focus { readerPrevModeRaw = cur.rawValue }
                            } else {
                                readerPrevModeRaw = next.rawValue
                            }
                            readerModeRaw = next.rawValue
                        }
                    )) {
                        ForEach(ReaderMode.allCases) { mode in
                            Text(mode.label).tag(mode)
                        }
                    } label: {
                        Label { Text("Reading mode") } icon: {
                            Image(systemName: "text.book.closed").font(.footnote.weight(.semibold)).foregroundStyle(Tok.onAccent)
                                .frame(width: 28, height: 28).background(Tok.sub, in: RoundedRectangle(cornerRadius: 7))
                        }
                    }
                    Picker(selection: $voiceCleanup) {
                        ForEach(VoiceCleanup.allCases) { Text($0.label).tag($0.rawValue) }
                    } label: {
                        Label { Text("Clean up dictation") } icon: {
                            Image(systemName: "wand.and.stars").font(.footnote.weight(.semibold)).foregroundStyle(Tok.onAccent)
                                .frame(width: 28, height: 28).background(Tok.accent, in: RoundedRectangle(cornerRadius: 7))
                        }
                    }
                } header: {
                    header("Phone")
                } footer: {
                    Text("Clean up sends dictated text to the Mac, which removes filler words and fixes punctuation. You see the result before it goes anywhere.")
                }
                .listRowBackground(Tok.panel)

                Section {
                    NavigationLink(value: SettingsRoute.rules) {
                        row("Suggested rules", "checkmark.shield", Tok.ok, badge: 0, total: nil)
                    }
                    NavigationLink(value: SettingsRoute.agents) {
                        row("Agents", "cpu", Tok.run, badge: store.attentionCount, total: store.sessionsByID.count)
                    }
                    NavigationLink(value: SettingsRoute.mcp) {
                        row("MCP servers", "server.rack", Tok.accent, badge: 0, total: nil)
                    }
                    NavigationLink(value: SettingsRoute.talks) {
                        row("Talks", "bubble.left.and.bubble.right", Tok.sub, badge: store.pendingTalks.count, total: store.talksByID.count)
                    }
                    NavigationLink(value: SettingsRoute.panes) {
                        row("Panes", "rectangle.split.3x1", Tok.codex, badge: 0, total: store.panesByID.count)
                    }
                } header: {
                    header("Advanced")
                } footer: {
                    Text("Rules the audit log suggests, raw agent sessions, agent to agent talks and the tmux panes the daemon can drive.")
                }
                .listRowBackground(Tok.panel)

                Section {
                    LabeledContent("Version", value: Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "-")
                    LabeledContent("Build", value: Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String ?? "-")
                } header: {
                    header("About")
                }
                .listRowBackground(Tok.panel)
            }
            .scrollContentBackground(.hidden)
            .background(Tok.bg)
            .navigationTitle("Settings")
            .navigationDestination(for: SettingsRoute.self) { r in
                switch r {
                case .server: ServerSettingsView(savedToken: $savedToken)
                case .agents: SessionsView()
                case .talks: TalksView()
                case .panes: PanesView()
                case .alerts: AlertSettingsView()
                case .storage: StorageSettingsView()
                case .commands: HistoryView()
                case .machines: MachinesSettingsView()
                case .rules: RuleSuggestionsView()
                case .mcp: McpServersView()
                }
            }
            .sensoryFeedback(.success, trigger: pairedHaptic)
            .sheet(isPresented: $showResumeSheet) {
                ResumeAllSheet(activeJob: $activeResumeJob)
            }
        }
    }

    private var hostLabel: String {
        URL(string: Config.serverURL)?.host.map { h in
            URL(string: Config.serverURL)?.port.map { "\(h):\($0)" } ?? h
        } ?? Config.serverURL
    }

    private func setBio(_ on: Bool) async {
        bioBusy = true
        bioMsg = nil
        do {
            if on { try await APIClient.shared.bioEnroll() } else { try await APIClient.shared.bioRemove() }
        } catch {
            bioMsg = error.localizedDescription
        }
        bioOn = Bio.enabled
        bioBusy = false
    }

    private func updateResumeSettings(auto: Bool? = nil, revertAuto: Bool? = nil, maxCount: Int? = nil, revertMax: Int? = nil) async {
        resumeBusy = true
        resumeMsg = nil
        defer { resumeBusy = false }
        do {
            let saved = try await APIClient.shared.saveResumeSettings(autoResumeOnReboot: auto, maxSessions: maxCount)
            autoResumeOnReboot = saved.autoResumeOnReboot
            resumeMaxSessions = max(1, min(50, saved.maxSessions))
        } catch {
            if let revertAuto { autoResumeOnReboot = revertAuto }
            if let revertMax { resumeMaxSessions = revertMax }
            resumeMsg = error.localizedDescription
        }
    }

    private func header(_ s: String) -> some View {
        Text(s).font(.subheadline.weight(.semibold)).foregroundStyle(Tok.muted).textCase(nil)
    }

    private func row(_ title: String, _ icon: String, _ color: Color, badge: Int, total: Int?) -> some View {
        HStack(spacing: 12) {
            Image(systemName: icon)
                .font(.footnote.weight(.semibold))
                .foregroundStyle(Tok.onAccent)
                .frame(width: 28, height: 28)
                .background(color, in: RoundedRectangle(cornerRadius: 7))
            Text(title)
            Spacer()
            if badge > 0 {
                Text("\(badge)").font(.footnote.weight(.semibold)).monospacedDigit()
                    .foregroundStyle(Tok.need)
                    .padding(.horizontal, 7).padding(.vertical, 2)
                    .background(Tok.needSoft, in: Capsule())
            }
            if let total { Text("\(total)").monospacedDigit().foregroundStyle(Tok.muted) }
        }
    }

    private func pair() async {
        pairing = true
        defer { pairing = false }
        do {
            let base: String
            let token: String
            switch try PairLink.parse(pairLink) {
            case .token(let t, let b):
                token = t
                base = b ?? Config.serverURL.trimmingCharacters(in: .whitespaces)
            case .code(let code, let b):
                guard let u = URL(string: b) else { throw PairLink.Failure(message: "Bad server address in the link.") }
                token = try await APIClient.redeemPairCode(code, base: u)
                base = b
            }
            Config.serverURL = base
            Config.password = token
            savedToken = PairLink.mask(token)
            pairLink = ""
            pairMsg = ("Paired with \(base). Token \(savedToken) saved.", true)
            pairedHaptic += 1
            store.connect()
        } catch {
            pairMsg = (error.localizedDescription, false)
        }
    }

    private func checkHealth() async {
        checking = true; defer { checking = false }
        do {
            let info = try await APIClient.shared.healthInfo()
            guard info.ok else {
                healthMsg = ("The daemon reported unhealthy.", false)
                return
            }
            if let v = info.apiVersion {
                healthMsg = ("The daemon answers (API v\(v)).", true)
            } else {
                healthMsg = ("The daemon answers.", true)
            }
        } catch {
            healthMsg = ("Failed: \(error.localizedDescription)", false)
        }
    }
}

/// Manual server address and token, for setups without a pair link.
struct ServerSettingsView: View {
    @Environment(AppStore.self) private var store
    @Binding var savedToken: String
    @State private var serverURL = Config.serverURL
    @State private var tokenDraft = ""
    @State private var confirmForget = false
    @State private var pendingHost: String?

    var body: some View {
        Form {
            Section {
                TextField("http://host:7777", text: $serverURL)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    .keyboardType(.URL)
                    .font(.body.monospaced())
            } header: {
                Text("Server URL")
            } footer: {
                Text("The daemon address on your Tailscale network. The default is \(Config.defaultServer).")
            }
            .listRowBackground(Tok.panel)
            Section {
                LabeledContent("Saved", value: savedToken)
                SecureField("New device token or password", text: $tokenDraft)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
            } header: {
                Text("Token")
            }
            .listRowBackground(Tok.panel)
            Section {
                Button("Save and reconnect") { save(serverURL) }
                    .fontWeight(.semibold)
                Button("Reset to the default") {
                    serverURL = Config.defaultServer
                    save(Config.defaultServer)
                }
                Button("Forget the token", role: .destructive) { confirmForget = true }
                    .disabled(savedToken == PairLink.mask(""))
            }
            .listRowBackground(Tok.panel)
        }
        .scrollContentBackground(.hidden)
        .background(Tok.bg)
        .navigationTitle("Server")
        .navigationBarTitleDisplayMode(.inline)
        .confirmationDialog("Forget the saved token?", isPresented: $confirmForget, titleVisibility: .visible) {
            Button("Forget", role: .destructive) {
                Config.password = ""
                savedToken = PairLink.mask("")
                store.connect()
            }
        } message: {
            Text("The phone stops reaching a daemon that needs a token until you pair again.")
        }
        .confirmationDialog("New server address", isPresented: Binding(get: { pendingHost != nil }, set: { if !$0 { pendingHost = nil } }),
                            titleVisibility: .visible, presenting: pendingHost) { url in
            Button("Switch and forget the token", role: .destructive) { apply(url, keepToken: false) }
            Button("Keep the token") { apply(url, keepToken: true) }
            Button("Cancel", role: .cancel) { serverURL = Config.serverURL }
        } message: { url in
            Text("The saved token belongs to \(Config.hostKey(Config.serverURL)). Keep it only if \(Config.hostKey(url)) is the same Mac.")
        }
    }

    private func save(_ raw: String) {
        let url = raw.trimmingCharacters(in: .whitespaces)
        let newToken = !tokenDraft.trimmingCharacters(in: .whitespaces).isEmpty
        if !newToken, !Config.password.isEmpty, Config.hostKey(url) != Config.hostKey(Config.serverURL) {
            pendingHost = url
            return
        }
        apply(url, keepToken: true)
    }

    // A token goes only to the host it was saved for, unless the person keeps it on purpose.
    private func apply(_ url: String, keepToken: Bool) {
        Config.serverURL = url
        if !keepToken {
            Config.password = ""
            savedToken = PairLink.mask("")
        }
        let t = tokenDraft.trimmingCharacters(in: .whitespaces)
        if !t.isEmpty {
            Config.password = t
            tokenDraft = ""
            savedToken = PairLink.mask(t)
        }
        store.connect()
    }
}
