import SwiftUI

// Every request that waits for you (/api/needs-you), oldest first, one card each; the home feed shows it on top.
// An older daemon has no such list; AppStore then builds the same items from the older endpoints.
struct NeedsCards: View {
    @Environment(AppStore.self) private var store
    @State private var error: String?
    @State private var working: Set<String> = []

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            if let error { InlineError(message: error).padding(.horizontal, Tok.s1) }
            SecretCardsSection()
            LoginCardsSection()
            ForEach(store.needsYouItems) { it in
                card(it)
                    .id(focusID(it))
                    .overlay(focusRing(focusID(it)))
            }
            RemoteNeedsSection()
        }
        .task { await store.loadApprovals(); await store.loadNeedsYou() }
    }

    @ViewBuilder private func card(_ it: NeedsYouItem) -> some View {
        switch it.kind {
        case "approval":
            if let a = store.approvalsByID[it.key] ?? it.approval {
                HookApprovalCard(a: a, title: it.title, onOpen: { store.openThread(store.threadID(of: a)) })
            }
        case "mcp":
            if let req = it.mcp {
                PermissionCard(req: req, working: working.contains(req.id),
                               onRespond: { allow in await respondMCP(req, allow: allow) })
            }
        case "question":
            if let sid = it.sessionId { TermQuestionCard(sessionID: sid, item: it) }
        case "error":
            if let tid = it.threadId {
                ErrorNeedCard(item: it, working: working.contains(it.key),
                              onOpen: { store.openThread(tid) },
                              onDismiss: { await dismiss(it, tid) })
            }
        default:
            if let sid = it.sessionId {
                // The older daemon sends no question items, so its card polls for one as before.
                if it.legacy == true, agentKey(it.agent ?? "") == "claude" { TermQuestionCard(sessionID: sid) }
                SessionApprovalCard(
                    item: it,
                    waitingOnly: store.sessionsByID[sid]?.state == .awaitingInput,
                    working: working.contains(sid),
                    onKeys: { keys in await sendKeys(sid, keys) },
                    onAnswer: { yes in await answerPrompt(sid, yes: yes, key: it.promptKey) },
                    onReply: { text in await replyPane(sid, text: text) },
                    onDismiss: { await dismissPrompt(sid) },
                    onOption: { opt in await answerOption(sid, option: opt, key: it.promptKey) }
                )
            }
        }
    }

    /// Notification taps carry an approval id, an MCP request id or a session id.
    private func focusID(_ it: NeedsYouItem) -> String {
        switch it.kind {
        case "approval", "error": return it.key
        case "mcp": return it.mcp?.id ?? it.key
        default: return it.sessionId ?? it.key
        }
    }

    @ViewBuilder private func focusRing(_ id: String) -> some View {
        if store.focusApproval == id {
            RoundedRectangle(cornerRadius: 10, style: .continuous).stroke(Tok.accent, lineWidth: 2.5)
                .allowsHitTesting(false)
        }
    }

    // MARK: responders

    private func respondMCP(_ req: PermissionRequest, allow: Bool) async {
        working.insert(req.id); defer { working.remove(req.id) }
        do {
            try await APIClient.shared.respondPermission(req.id, allow: allow)
            store.dropPermission(req.id)
            error = nil
        } catch let e as APIError where e.status == 409 || e.status == 404 {
            // 404: the request is gone (answered on another surface, or its caller ended).
            error = "Answered elsewhere."
            store.dropPermission(req.id)
        } catch {
            self.error = error.localizedDescription
            await store.loadNeedsYou()
        }
    }

    private func dismiss(_ it: NeedsYouItem, _ tid: String) async {
        working.insert(it.key); defer { working.remove(it.key) }
        do { try await APIClient.shared.drivenSettle(tid); error = nil }
        catch { self.error = error.localizedDescription }
        await store.loadNeedsYou()
    }

    private func sendKeys(_ sid: String, _ keys: [String]) async {
        working.insert(sid); defer { working.remove(sid) }
        do { try await APIClient.shared.keys(sid, keys); error = nil }
        catch { self.error = error.localizedDescription }
        await store.loadNeedsYou()
    }

    private func answerPrompt(_ sid: String, yes: Bool, key: String?) async {
        working.insert(sid); defer { working.remove(sid) }
        do { try await APIClient.shared.answerPrompt(sid, yes: yes, key: key); error = nil }
        catch { self.error = error.localizedDescription }
        await store.loadNeedsYou()
    }

    private func answerOption(_ sid: String, option: String, key: String?) async {
        working.insert(sid); defer { working.remove(sid) }
        do { try await APIClient.shared.answerPromptOption(sid, option: option, key: key); error = nil }
        catch { self.error = error.localizedDescription }
        await store.loadNeedsYou()
    }

    private func dismissPrompt(_ sid: String) async {
        working.insert(sid); defer { working.remove(sid) }
        do { try await APIClient.shared.dismissPrompt(sid); error = nil }
        catch { self.error = error.localizedDescription }
        await store.loadNeedsYou()
    }

    private func replyPane(_ sid: String, text: String) async {
        working.insert(sid); defer { working.remove(sid) }
        do { try await APIClient.shared.replyViaPane(sid, text: text); error = nil }
        catch { self.error = error.localizedDescription }
        await store.loadNeedsYou()
    }
}

// MARK: - MCP permission request card

struct PermissionCard: View {
    let req: PermissionRequest
    let working: Bool
    let onRespond: (Bool) async -> Void
    @State private var confirmHigh = false

    private var sessionName: String {
        guard let c = req.cwd, !c.isEmpty else { return req.sessionId ?? "unknown" }
        return (c as NSString).lastPathComponent
    }
    /// The same rule as hook approvals and the web: allowing a high-risk call asks to confirm first.
    private var high: Bool { req.risk == "high" }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Text(humanToolName(req.toolName)).font(Typo.mono(13, .semibold)).foregroundStyle(Tok.fg)
                Spacer()
                Text(relativeTime(req.createdAt)).font(Typo.xs).foregroundStyle(Tok.muted)
            }

            HStack(spacing: Tok.s2) {
                if let r = req.risk, !r.isEmpty { RiskBadge(risk: r) }
                Text(sessionName).font(Typo.sm).foregroundStyle(Tok.muted)
            }
            if let why = req.riskReason, !why.isEmpty, req.risk != "low" {
                (Text("Why \(req.risk ?? "") risk: ").bold() + Text(why))
                    .font(Typo.ui(12.5)).foregroundStyle(high ? Tok.err : Tok.fg2)
            }

            if !req.inputPairs.isEmpty {
                VStack(spacing: Tok.s1) {
                    ForEach(req.inputPairs.prefix(8), id: \.0) { pair in
                        MetaRow(label: pair.0, value: pair.1, mono: true)
                    }
                }
                .padding(Tok.s2)
                .background(Tok.panel, in: RoundedRectangle(cornerRadius: Radius.row))
            .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
            }

            HStack(spacing: Tok.s3) {
                Button { Task { await onRespond(false) } } label: {
                    Label("Deny", systemImage: "xmark").frame(maxWidth: .infinity)
                }
                .buttonStyle(.am(.deny))

                Button { if high { confirmHigh = true } else { Task { await onRespond(true) } } } label: {
                    Label("Allow", systemImage: "checkmark").frame(maxWidth: .infinity)
                }
                .buttonStyle(.am(.allow))
            }
            .disabled(working)
            .overlay { if working { ProgressView() } }
        }
        .askCard(high ? Tok.err : Tok.need)
        .confirmationDialog("High-risk request", isPresented: $confirmHigh, titleVisibility: .visible) {
            Button("Allow", role: .destructive) { Task { await onRespond(true) } }
        } message: {
            Text(req.riskReason?.isEmpty == false ? req.riskReason! : "Allow this high-risk call?")
        }
    }
}

// MARK: - terminal prompt card

// A permission prompt shown in an agent's terminal with no agent-monitor request behind it.
// Shows the bottom of the terminal and answers with the keys a person would press there.
struct SessionApprovalCard: View {
    let item: NeedsYouItem
    /// Older daemon only: the session ended its turn and waits for a reply.
    var waitingOnly = false
    let working: Bool
    let onKeys: ([String]) async -> Void
    let onAnswer: (Bool) async -> Void
    let onReply: (String) async -> Void
    var onDismiss: (() async -> Void)? = nil
    var onOption: ((String) async -> Void)? = nil

    @State private var reply = ""
    @State private var capture = ""
    @State private var polling = true
    /// After Up or Down, Yes confirms the choice the user moved to, not choice 1.
    @State private var movedCursor = false
    @State private var tapped = 0
    @State private var showScreen = false
    @FocusState private var replyFocused: Bool

    private var canSend: Bool { !reply.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty && !working }
    private var sid: String { item.sessionId ?? "" }
    /// A "cursor-wait:" prompt has no terminal: only Yes and No answer it.
    private var cursorWait: Bool { (item.promptKey ?? "").hasPrefix("cursor-wait:") }
    private var who: String { agentName(item.agent ?? "") }
    private var accent: Color { waitingOnly ? Tok.accent : Tok.need }
    private var hasMenu: Bool { item.answerable && !(item.menu?.options.isEmpty ?? true) && onOption != nil }
    private var staleDays: Int {
        let ms = Int64(Date().timeIntervalSince1970 * 1000) - item.at
        return item.at > 0 && ms > 86_400_000 ? Int(ms / 86_400_000) : 0
    }
    /// Short heading for a menu card; the question itself shows on the terminal screen.
    private var heading: String {
        guard let m = item.menu, hasMenu else { return item.displayTitle }
        if m.kind == "trust" { return "Trust this folder?" }
        if let t = m.title, !t.isEmpty { return t }
        let first = m.text.split(whereSeparator: { ".?!\n".contains($0) }).first.map(String.init) ?? ""
        let t = first.trimmingCharacters(in: .whitespaces)
        return t.isEmpty ? item.displayTitle : t
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(alignment: .firstTextBaseline, spacing: 6) {
                AgentGlyph(agent: item.agent ?? "", size: 14)
                Text(heading).font(Typo.ui(14, .semibold)).foregroundStyle(Tok.fg)
                    .lineLimit(hasMenu ? 2 : 3).multilineTextAlignment(.leading)
                Spacer()
                Text(staleDays > 0 ? "Stale, \(staleDays)d" : relativeTime(item.at)).font(Typo.xs).foregroundStyle(Tok.muted)
            }

            if !hasMenu {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    Circle().fill(accent).frame(width: 6, height: 6)
                        .alignmentGuide(.firstTextBaseline) { $0[.bottom] + 2 }
                    Text(waitingOnly ? "\(who) is waiting on you" : "\(who) asks in the terminal")
                        .font(Typo.ui(12, .medium)).foregroundStyle(accent).lineLimit(3)
                }
            }

            if !item.answerable {
                if let msg = item.message, !msg.isEmpty { promptBox(msg, mono: false) }
                Text(whyText(item.why ?? (item.legacy == true ? "Answer it in the terminal: agent-monitor cannot reach this session" : nil)))
                    .font(Typo.ui(12.5)).foregroundStyle(Tok.fg2)
                if !waitingOnly {
                    Text("Open the terminal on the Mac to answer.").font(Typo.ui(12.5, .medium)).foregroundStyle(Tok.fg)
                }
                if let onDismiss, !waitingOnly {
                    Button { Task { await onDismiss() } } label: {
                        Text("Dismiss").lineLimit(1).frame(maxWidth: .infinity)
                    }.buttonStyle(.am(full: true)).disabled(working)
                }
            } else {
                // The bottom of the terminal: the prompt and its numbered options.
                if let menu = item.menu, !menu.options.isEmpty, let onOption {
                    menuButtons(menu, onOption)
                    promptBox(capture.isEmpty ? (item.message ?? "…") : cleanTail(capture, 16), mono: !capture.isEmpty, limit: showScreen ? nil : 4)
                    Button(showScreen ? "Hide screen" : "Show screen") { withAnimation(.snappy) { showScreen.toggle() } }
                        .font(Typo.ui(12, .medium)).foregroundStyle(Tok.fg2)
                        .frame(minHeight: 44, alignment: .leading)
                } else {
                promptBox(capture.isEmpty ? (item.message ?? "…") : cleanTail(capture, 16), mono: !capture.isEmpty)

                // A digit picks and confirms an option, so no Enter follows it.
                if !cursorWait {
                    optionButtons
                        .disabled(working)
                        .sensoryFeedback(.impact(weight: .medium), trigger: tapped)
                }

                HStack(spacing: Tok.s2) {
                    if !cursorWait {
                    Button { movedCursor = true; Task { await onKeys(["Up"]) } } label: { Image(systemName: "chevron.up").frame(minWidth: 44, minHeight: 44) }
                        .buttonStyle(.am()).accessibilityLabel("Up")
                    Button { movedCursor = true; Task { await onKeys(["Down"]) } } label: { Image(systemName: "chevron.down").frame(minWidth: 44, minHeight: 44) }
                        .buttonStyle(.am()).accessibilityLabel("Down")
                    }
                    Button { let m = movedCursor; movedCursor = false; Task { if m { await onKeys(["Enter"]) } else { await onAnswer(true) } } } label: {
                        Label("Yes", systemImage: "checkmark").lineLimit(1).frame(maxWidth: .infinity, minHeight: 44)
                    }.buttonStyle(.am(.allow))
                    Button { movedCursor = false; Task { await onAnswer(false) } } label: {
                        Label("No", systemImage: "xmark").lineLimit(1).frame(maxWidth: .infinity, minHeight: 44)
                    }.buttonStyle(.am(.deny))
                }
                .disabled(working)
                }

                // Free text answers "No, and tell the agent what to do instead".
                if !cursorWait {
                HStack(spacing: Tok.s2) {
                    TextField("Type a reply…", text: $reply, axis: .vertical)
                        .amField().lineLimit(1...4)
                        .focused($replyFocused)
                    Button {
                        let t = reply; reply = ""; replyFocused = false
                        Task { await onReply(t) }
                    } label: {
                        Image(systemName: "paperplane.fill").foregroundStyle(Tok.onAccent)
                            .frame(width: 44, height: 44)
                            .background(Tok.accent.opacity(canSend ? 1 : 0.25), in: RoundedRectangle(cornerRadius: Tok.r1))
                    }
                        .buttonStyle(.plain)
                        .disabled(!canSend)
                        .accessibilityLabel("Send reply")
                }
                }
            }
        }
        .overlay(alignment: .topTrailing) { if working { ProgressView().padding(6) } }
        .askCard(accent)
        .task(id: sid) { if item.answerable && !sid.isEmpty && !cursorWait { await pollCapture() } }
        .onChange(of: item.promptKey) { movedCursor = false } // a new prompt starts at choice 1
        .onDisappear { polling = false }
    }

    /// The menu's own choices; the daemon moves the cursor, checks it, then confirms.
    private func menuButtons(_ menu: OHostPrompt, _ pick: @escaping (String) async -> Void) -> some View {
        let ordered = menu.options.filter { !isDenyOption($0) } + menu.options.filter { isDenyOption($0) }
        return VStack(spacing: 6) {
            ForEach(Array(ordered.enumerated()), id: \.element.id) { i, o in
                Button { tapped += 1; Task { await pick(o.id) } } label: {
                    Text(o.label).lineLimit(3).frame(maxWidth: .infinity, alignment: .leading)
                }
                .buttonStyle(.am(isDenyOption(o) ? .deny : i == 0 ? .allow : .normal, big: true, full: true))
                .accessibilityLabel("Option \(i + 1): \(o.label)")
            }
        }
        .disabled(working)
        .sensoryFeedback(.impact(weight: .medium), trigger: tapped)
    }

    private func isDenyOption(_ o: OHostPrompt.Option) -> Bool {
        let l = o.label.lowercased()
        return o.id == "deny" || l.hasPrefix("no") || l.contains("exit") || l.contains("cancel")
    }

    /// The numbered choices on screen, with their words; plain 1 to 4 when the screen shows none.
    @ViewBuilder private var optionButtons: some View {
        let opts = terminalOptions(capture)
        if opts.isEmpty {
            HStack(spacing: Tok.s2) {
                ForEach(1...4, id: \.self) { n in
                    Button("\(n)") { tapped += 1; Task { await onKeys(["\(n)"]) } }
                        .font(Typo.mono(14, .semibold))
                        .buttonStyle(.am(big: true, full: true))
                        .accessibilityLabel("Option \(n)")
                }
            }
        } else {
            VStack(spacing: 6) {
                ForEach(opts, id: \.0) { n, label in
                    Button { tapped += 1; Task { await onKeys(["\(n)"]) } } label: {
                        HStack(alignment: .firstTextBaseline, spacing: Tok.s2) {
                            Text("\(n)").font(Typo.mono(14, .bold)).foregroundStyle(Tok.muted)
                            Text(label).frame(maxWidth: .infinity, alignment: .leading)
                        }
                    }
                    .buttonStyle(.am(big: true, full: true))
                    .accessibilityLabel("Option \(n): \(label)")
                }
            }
        }
    }

    private func promptBox(_ text: String, mono: Bool, limit: Int? = nil) -> some View {
        Text(text)
            .font(mono ? Typo.mono(11) : Typo.sm)
            .foregroundStyle(mono ? Tok.fg : Tok.fg2)
            .lineLimit(limit ?? (mono ? nil : 5))
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(Tok.s2)
            .background(Tok.panel, in: RoundedRectangle(cornerRadius: Radius.row))
            .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
    }

    // Strip ANSI/CSI escape sequences (defensive: the daemon's plain=1 already
    // removes them) and return the last `n` non-blank lines, i.e. the current
    // prompt at the bottom of the pane rather than the startup banner on top.
    private func cleanTail(_ s: String, _ n: Int) -> String {
        let stripped = s.replacingOccurrences(
            of: "\u{1B}\\[[0-9;?]*[ -/]*[@-~]", with: "", options: .regularExpression)
        var lines = stripped.split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        while let last = lines.last, last.trimmingCharacters(in: .whitespaces).isEmpty { lines.removeLast() }
        if lines.count > n { lines = Array(lines.suffix(n)) }
        return lines.joined(separator: "\n")
    }

    // Poll the live pane so the shown prompt tracks what Claude is displaying.
    private func pollCapture() async {
        polling = true
        while polling && !Task.isCancelled {
            if let v = try? await APIClient.shared.paneView(sid, lines: 16), v.ok {
                capture = (v.content ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            }
            try? await Task.sleep(nanoseconds: 2_000_000_000)
        }
    }
}

// MARK: - Failed driven thread

/// A driven thread that stopped with an error: the same card as the web panel, with Open and Dismiss.
struct ErrorNeedCard: View {
    let item: NeedsYouItem
    let working: Bool
    let onOpen: () -> Void
    let onDismiss: () async -> Void

    private var lines: [Substring] { (item.message ?? "").split(separator: "\n", maxSplits: 1, omittingEmptySubsequences: false) }
    private var cause: String { lines.first.map(String.init) ?? "" }
    private var rest: String { lines.count > 1 ? String(lines[1]).trimmingCharacters(in: .whitespacesAndNewlines) : "" }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Button(action: onOpen) {
                HStack(alignment: .top, spacing: 10) {
                    AgentGlyph(agent: item.agent ?? "", size: 18)
                        .frame(width: 32, height: 32)
                        .background(Tok.panel3, in: Circle())
                    VStack(alignment: .leading, spacing: 2) {
                        Text(item.displayTitle).font(.headline).foregroundStyle(Tok.fg).lineLimit(2).multilineTextAlignment(.leading)
                        (Text("\(agentName(item.agent ?? "")) stopped with an error").foregroundStyle(Tok.err)
                            + Text(" · " + relativeTime(item.at)).foregroundStyle(Tok.muted))
                            .font(.subheadline.weight(.medium)).lineLimit(2)
                    }
                    Spacer(minLength: 0)
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            Text(cause).font(Typo.ui(13.5, .medium)).foregroundStyle(Tok.err)
            if !rest.isEmpty {
                DisclosureGroup {
                    AskPre(text: rest, lines: 12).padding(.top, 6)
                } label: {
                    Text("Details").font(Typo.ui(12, .medium)).foregroundStyle(Tok.fg2)
                }
                .tint(Tok.muted)
            }
            ActionRow {
                Button(action: onOpen) { Text("Open") }
                    .buttonStyle(.am(.allow, big: true, full: true))
                Button { Task { await onDismiss() } } label: { Text("Dismiss") }
                    .buttonStyle(.am(.deny, big: true, full: true))
            }
            .disabled(working)
        }
        .askCard(Tok.err)
    }
}

/// Numbered choices at the bottom of a terminal prompt ("❯ 1. Yes", "  2. No, and tell Claude"), up to 9.
func terminalOptions(_ screen: String) -> [(Int, String)] {
    var out: [(Int, String)] = []
    for raw in screen.split(separator: "\n").suffix(14) {
        let line = raw.replacingOccurrences(of: "❯", with: " ").trimmingCharacters(in: .whitespaces)
        guard line.count > 3, let d = line.first, let n = Int(String(d)), n > 0,
              line.dropFirst().hasPrefix(". ") else { continue }
        let label = line.dropFirst(3).trimmingCharacters(in: .whitespaces)
        guard !label.isEmpty else { continue }
        if n == out.count + 1 { out.append((n, label)) } else if n == 1 { out = [(1, label)] }
    }
    return out.count >= 2 ? out : []
}
