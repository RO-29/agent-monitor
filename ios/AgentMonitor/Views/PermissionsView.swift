import SwiftUI

// Every request that waits for you (/api/needs-you), oldest first, one card each; the home feed shows it on top.
// An older daemon has no such list; AppStore then builds the same items from the older endpoints.
struct NeedsCards: View {
    @Environment(AppStore.self) private var store
    @State private var errors: [String: String] = [:]
    @State private var working: Set<String> = []

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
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
                PermissionCard(req: req, working: working.contains(req.id), error: errors[it.key],
                               onRespond: { allow in await respondMCP(req, key: it.key, allow: allow) })
            }
        case "question":
            if let sid = it.sessionId { TermQuestionCard(sessionID: sid, item: it) }
        case "error":
            let isCursorStopped = it.promptKey?.hasPrefix("cursor-resume:") == true
            if isCursorStopped, let sid = it.sessionId ?? it.threadId, !sid.isEmpty {
                ErrorNeedCard(
                    item: it,
                    working: working.contains(it.key),
                    error: errors[it.key],
                    canResume: it.answerable,
                    onResume: it.answerable ? { await resumeCursor(it, sid) } : nil,
                    onOpen: { store.openThread(store.threadOf[sid] ?? sid) },
                    onDismiss: { await dismissCursorStop(it, sid) }
                )
            } else if let tid = it.threadId ?? it.sessionId, !tid.isEmpty {
                ErrorNeedCard(
                    item: it,
                    working: working.contains(it.key),
                    error: errors[it.key],
                    onOpen: { store.openThread(store.threadOf[tid] ?? tid) },
                    onDismiss: { await dismiss(it, tid) }
                )
            }
        default:
            if let sid = it.sessionId {
                // The older daemon sends no question items, so its card polls for one as before.
                if it.legacy == true, ["claude", "codex", "cursor"].contains(agentKey(it.agent ?? "")) { TermQuestionCard(sessionID: sid, agent: it.agent ?? "claude") }
                PromptNeedCard(item: it)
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
            RoundedRectangle(cornerRadius: Radius.card, style: .continuous).stroke(Tok.accent, lineWidth: 2.5)
                .allowsHitTesting(false)
        }
    }

    // MARK: responders

    private func respondMCP(_ req: PermissionRequest, key: String, allow: Bool) async {
        working.insert(req.id); defer { working.remove(req.id) }
        do {
            try await APIClient.shared.respondPermission(req.id, allow: allow)
            store.dropPermission(req.id)
            errors.removeValue(forKey: key)
        } catch let e as APIError where e.status == 409 || e.status == 404 {
            // 404: the request is gone (answered on another surface, or its caller ended).
            errors.removeValue(forKey: key)
            store.dropPermission(req.id)
            ToastCenter.shared.show("Answered elsewhere.")
        } catch {
            errors[key] = error.localizedDescription
            store.unsuppressNeedsYou(key: key)
            await store.loadNeedsYou()
        }
    }

    private func dismiss(_ it: NeedsYouItem, _ tid: String) async {
        working.insert(it.key); defer { working.remove(it.key) }
        do {
            try await APIClient.shared.drivenSettle(tid)
            errors.removeValue(forKey: it.key)
            store.dropNeedsYou(key: it.key)
        } catch {
            errors[it.key] = error.localizedDescription
            store.unsuppressNeedsYou(key: it.key, promptKey: it.promptKey)
        }
        await store.loadNeedsYou()
    }

    private func resumeCursor(_ it: NeedsYouItem, _ sid: String) async {
        working.insert(it.key); defer { working.remove(it.key) }
        do {
            let already = try await APIClient.shared.cursorResume(sid, key: it.promptKey)
            errors.removeValue(forKey: it.key)
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
            ToastCenter.shared.show(already ? "Already running in Cursor" : "Resumed in Cursor", icon: "play.circle.fill")
        } catch let e as APIError where e.status == 409 {
            errors.removeValue(forKey: it.key)
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
            ToastCenter.shared.show("Already resolved", icon: "checkmark.circle")
        } catch {
            errors[it.key] = error.localizedDescription
            store.unsuppressNeedsYou(key: it.key, promptKey: it.promptKey)
        }
        await store.loadNeedsYou()
    }

    private func dismissCursorStop(_ it: NeedsYouItem, _ sid: String) async {
        working.insert(it.key); defer { working.remove(it.key) }
        do {
            try await APIClient.shared.cursorDismissStop(sid)
            errors.removeValue(forKey: it.key)
            store.dropNeedsYou(key: it.key, promptKey: it.promptKey)
        } catch {
            errors[it.key] = error.localizedDescription
            store.unsuppressNeedsYou(key: it.key, promptKey: it.promptKey)
        }
        await store.loadNeedsYou()
    }
}

/// Self-contained prompt card used both in NeedsCards and inline inside ThreadChatView.
struct PromptNeedCard: View {
    @Environment(AppStore.self) private var store
    let item: NeedsYouItem
    var showHeader = true
    var api: APIClient = .shared

    @State private var working = false
    @State private var error: String?
    @State private var status: String?

    private var sid: String { item.sessionId ?? "" }
    private var cursorWait: Bool { (item.promptKey ?? "").hasPrefix("cursor-wait:") }
    private var claudeWait: Bool { (item.promptKey ?? "").hasPrefix("claude-wait:") }
    private var waitingOnly: Bool { api.via == nil && store.sessionsByID[sid]?.state == .awaitingInput }

    var body: some View {
        SessionApprovalCard(
            item: item,
            showHeader: showHeader,
            waitingOnly: waitingOnly,
            api: api,
            working: working,
            error: error,
            status: status,
            onKeys: { keys in await sendKeys(keys) },
            onAnswer: { yes in await answerPrompt(yes: yes) },
            onChoice: cursorWait ? { choice in await answerChoice(choice) } : nil,
            onReply: { text in await replyPane(text: text) },
            onDismiss: { await dismissPrompt() },
            onOption: { opt in await answerOption(opt) },
            onOpenCursor: cursorWait ? { await openInCursor() } : nil,
            onOpenClaudeDesk: claudeWait ? { await openInClaudeDesktop() } : nil
        )
        .onChange(of: item.promptKey) { _, _ in error = nil; status = nil }
    }

    private func dropItem() {
        if api.via == nil { store.dropNeedsYou(key: item.key, promptKey: item.promptKey) }
    }

    private func restoreItem() {
        if api.via == nil { store.unsuppressNeedsYou(key: item.key, promptKey: item.promptKey) }
    }

    private func sendKeys(_ keys: [String]) async {
        guard !sid.isEmpty else { return }
        working = true; defer { working = false }
        do { try await api.keys(sid, keys); error = nil }
        catch { self.error = error.localizedDescription; restoreItem() }
        await store.loadNeedsYou()
    }

    private func answerPrompt(yes: Bool) async {
        guard !sid.isEmpty else { return }
        working = true; defer { working = false }
        do {
            try await api.answerPrompt(sid, yes: yes, key: item.promptKey)
            error = nil; status = nil
            dropItem()
        } catch let e as APIError where e.status == 409 || e.status == 404 {
            error = nil; status = nil
            dropItem()
            ToastCenter.shared.show("Answered elsewhere.")
        } catch {
            self.error = error.localizedDescription
            restoreItem()
        }
        await store.loadNeedsYou()
    }

    private func answerChoice(_ choice: String) async {
        guard !sid.isEmpty else { return }
        working = true; defer { working = false }
        do {
            try await api.answerPrompt(sid, answer: choice, key: item.promptKey)
            error = nil; status = nil
            dropItem()
        } catch let e as APIError where e.status == 409 || e.status == 404 {
            error = nil; status = nil
            dropItem()
            ToastCenter.shared.show("Answered elsewhere.")
        } catch {
            self.error = error.localizedDescription
            restoreItem()
        }
        await store.loadNeedsYou()
    }

    private func answerOption(_ option: String) async {
        guard !sid.isEmpty else { return }
        working = true; defer { working = false }
        do {
            try await api.answerPromptOption(sid, option: option, key: item.promptKey)
            error = nil; status = nil
            dropItem()
        } catch let e as APIError where e.status == 409 || e.status == 404 {
            error = nil; status = nil
            dropItem()
            ToastCenter.shared.show("Answered elsewhere.")
        } catch {
            self.error = error.localizedDescription
            restoreItem()
        }
        await store.loadNeedsYou()
    }

    private func dismissPrompt() async {
        guard !sid.isEmpty else { return }
        working = true; defer { working = false }
        do {
            try await api.dismissPrompt(sid, key: item.promptKey)
            error = nil; status = nil
            dropItem()
        } catch let e as APIError where e.status == 409 || e.status == 404 {
            error = nil; status = nil
            dropItem()
        } catch {
            self.error = error.localizedDescription
            restoreItem()
        }
        await store.loadNeedsYou()
    }

    private func replyPane(text: String) async {
        guard !sid.isEmpty else { return }
        working = true; defer { working = false }
        do {
            try await api.replyViaPane(sid, text: text)
            error = nil; status = nil
            dropItem()
        } catch {
            self.error = error.localizedDescription
            restoreItem()
        }
        await store.loadNeedsYou()
    }

    private func openInCursor() async {
        guard !sid.isEmpty else { return }
        working = true; defer { working = false }
        do {
            try await api.cursorOpen(sid)
            error = nil
            status = "Opened in Cursor on the Mac."
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func openInClaudeDesktop() async {
        guard !sid.isEmpty else { return }
        working = true; defer { working = false }
        do {
            try await api.claudeDeskOpen(sid)
            error = nil
            status = "Opened in Claude Desktop on the Mac."
        } catch {
            self.error = error.localizedDescription
        }
    }
}

// MARK: - MCP permission request card

struct PermissionCard: View {
    let req: PermissionRequest
    let working: Bool
    var error: String? = nil
    let onRespond: (Bool) async -> Void
    @State private var confirmHigh = false
    @State private var allowTick = 0
    @State private var denyTick = 0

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
                Button { denyTick += 1; Task { await onRespond(false) } } label: {
                    Label("Deny", systemImage: "xmark").frame(maxWidth: .infinity)
                }
                .buttonStyle(.am(.deny))

                Button {
                    if high { confirmHigh = true }
                    else { allowTick += 1; Task { await onRespond(true) } }
                } label: {
                    Label("Allow", systemImage: "checkmark").frame(maxWidth: .infinity)
                }
                .buttonStyle(.am(.allow))
            }
            .disabled(working)
            .overlay { if working { ProgressView() } }
            if let error { Text(error).font(Typo.ui(12.5)).foregroundStyle(Tok.err) }
        }
        .askCard(high ? Tok.err : Tok.need)
        .sensoryFeedback(.success, trigger: allowTick)
        .sensoryFeedback(.warning, trigger: denyTick)
        .confirmationDialog("High-risk request", isPresented: $confirmHigh, titleVisibility: .visible) {
            Button("Allow", role: .destructive) { allowTick += 1; Task { await onRespond(true) } }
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
    var showHeader = true
    /// Older daemon only: the session ended its turn and waits for a reply.
    var waitingOnly = false
    var api: APIClient = .shared
    let working: Bool
    var error: String? = nil
    var status: String? = nil
    let onKeys: ([String]) async -> Void
    let onAnswer: (Bool) async -> Void
    var onChoice: ((String) async -> Void)? = nil
    let onReply: (String) async -> Void
    var onDismiss: (() async -> Void)? = nil
    var onOption: ((String) async -> Void)? = nil
    var onOpenCursor: (() async -> Void)? = nil
    var onOpenClaudeDesk: (() async -> Void)? = nil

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
    /// "cursor-wait:" and "claude-wait:" come from desktop apps rather than a tmux terminal.
    private var cursorWait: Bool { (item.promptKey ?? "").hasPrefix("cursor-wait:") }
    private var claudeWait: Bool { (item.promptKey ?? "").hasPrefix("claude-wait:") }
    private var isDesktopWait: Bool { cursorWait || claudeWait }
    private var isCursorPrompt: Bool { cursorWait || agentKey(item.agent ?? "") == "cursor" }
    private var who: String { agentName(item.agent ?? "") }
    private var accent: Color { waitingOnly ? Tok.accent : Tok.need }
    private var hasMenu: Bool { item.answerable && !(item.menu?.options.isEmpty ?? true) && onOption != nil }
    private var staleDays: Int {
        let ms = Int64(Date().timeIntervalSince1970 * 1000) - item.at
        return item.at > 0 && ms > 86_400_000 ? Int(ms / 86_400_000) : 0
    }
    private var parsedPrompt: (subagent: String?, isCmd: Bool, isEdit: Bool, body: String) {
        var raw = (item.message ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        var sub = item.subagent?.trimmingCharacters(in: .whitespacesAndNewlines)
        if sub?.isEmpty == true { sub = nil }
        if isCursorPrompt, raw.hasPrefix("["), let close = raw.firstIndex(of: "]") {
            let tag = String(raw[raw.index(after: raw.startIndex)..<close]).trimmingCharacters(in: .whitespaces)
            let after = raw[raw.index(after: close)...].trimmingCharacters(in: .whitespaces)
            if !tag.isEmpty && !after.isEmpty {
                if sub == nil { sub = tag }
                raw = after
            }
        }
        if raw.hasPrefix("Run command:") {
            let rest = String(raw.dropFirst("Run command:".count)).trimmingCharacters(in: .whitespacesAndNewlines)
            return (sub, true, false, rest.isEmpty ? raw : rest)
        }
        if isCursorPrompt && raw.hasPrefix("Edit ") {
            return (sub, false, true, raw)
        }
        return (sub, false, false, raw)
    }
    private var isPlanPrompt: Bool {
        let low = parsedPrompt.body.lowercased()
        return low.hasPrefix("plan:")
            || low == "review plan"
            || low.hasPrefix("review plan\n")
            || low.contains("approve plan")
            || low.contains("accept plan")
    }
    private var answerLabels: (yes: String, no: String) {
        if claudeWait { return ("Allow", "Deny") }
        guard isCursorPrompt else { return ("Yes", "No") }
        let p = parsedPrompt
        if p.isCmd { return ("Run", "Skip") }
        if p.isEdit { return ("Apply", "Reject") }
        return ("Approve", "Reject")
    }
    private var queueBadge: String? {
        guard let total = item.queueTotal, total > 1, let idx = item.queueIndex, idx > 0 else { return nil }
        return "#\(idx) of \(total)"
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
        let parsed = parsedPrompt
        VStack(alignment: .leading, spacing: 10) {
            if showHeader {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    AgentGlyph(agent: item.agent ?? "", size: 14)
                    Text(heading).font(Typo.ui(14, .semibold)).foregroundStyle(Tok.fg)
                        .lineLimit(hasMenu ? 2 : 3).multilineTextAlignment(.leading)
                    Spacer()
                    if let badge = queueBadge {
                        Text(badge).font(Typo.xs).foregroundStyle(Tok.need)
                    }
                    Text(staleDays > 0 ? "Stale, \(staleDays)d" : relativeTime(item.at)).font(Typo.xs).foregroundStyle(Tok.muted)
                }
            }

            if !hasMenu {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    Circle().fill(accent).frame(width: 6, height: 6)
                        .alignmentGuide(.firstTextBaseline) { $0[.bottom] + 2 }
                    let subLabel = parsed.subagent.map { " [\($0)]" } ?? ""
                    let statusText = waitingOnly
                        ? "\(who) is waiting on you"
                        : isCursorPrompt
                            ? (parsed.isCmd ? "Cursor\(subLabel) wants to run" : parsed.isEdit ? "Cursor\(subLabel) wants to edit" : isPlanPrompt ? "Cursor\(subLabel) has a plan ready" : "Cursor\(subLabel) waits for your approval")
                            : claudeWait
                                ? (parsed.body.lowercased().contains("input") ? "Claude Desktop waits for your input" : "Claude Desktop waits for your approval")
                                : "\(who) asks in the terminal"
                    Text(statusText)
                        .font(Typo.ui(12, .medium)).foregroundStyle(accent).lineLimit(3)
                    if !showHeader, let badge = queueBadge {
                        Spacer()
                        Text(badge).font(Typo.xs).foregroundStyle(Tok.need)
                    }
                }
            }

            if !item.answerable {
                if !parsed.body.isEmpty { promptBox(parsed.body, mono: parsed.isCmd) }
                if let w = item.why, !w.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                    Text(whyText(w)).font(Typo.ui(12.5)).foregroundStyle(Tok.fg2)
                } else if !isCursorPrompt && !claudeWait {
                    Text(whyText(item.legacy == true ? "Answer it in the terminal: agent-monitor cannot reach this session" : nil))
                        .font(Typo.ui(12.5)).foregroundStyle(Tok.fg2)
                }
                if !waitingOnly {
                    let fallback = isCursorPrompt
                        ? "Respond in Cursor on your Mac."
                        : claudeWait
                            ? "Respond in Claude Desktop on your Mac."
                            : "Open the terminal on the Mac to answer."
                    Text(fallback)
                        .font(Typo.ui(12.5, .medium)).foregroundStyle(Tok.fg)
                }
                if (cursorWait && onOpenCursor != nil) || (claudeWait && onOpenClaudeDesk != nil) || (onDismiss != nil && !waitingOnly) {
                    HStack(spacing: Tok.s2) {
                        if cursorWait, let onOpenCursor {
                            Button { Task { await onOpenCursor() } } label: {
                                Label("Open in Cursor", systemImage: "macwindow").lineLimit(1).frame(maxWidth: .infinity)
                            }.buttonStyle(.am(.ghost, full: true)).disabled(working)
                        }
                        if claudeWait, let onOpenClaudeDesk {
                            Button { Task { await onOpenClaudeDesk() } } label: {
                                Label("Open in Claude Desktop", systemImage: "macwindow").lineLimit(1).frame(maxWidth: .infinity)
                            }.buttonStyle(.am(.ghost, full: true)).disabled(working)
                        }
                        if let onDismiss, !waitingOnly {
                            Button { Task { await onDismiss() } } label: {
                                Text("Dismiss").lineLimit(1).frame(maxWidth: .infinity)
                            }.buttonStyle(.am(full: true)).disabled(working)
                        }
                    }
                }
            } else {
                // The bottom of the terminal: the prompt and its numbered options.
                if let menu = item.menu, !menu.options.isEmpty, let onOption {
                    menuButtons(menu, onOption)
                    promptBox(capture.isEmpty ? (parsed.body.isEmpty ? "…" : parsed.body) : cleanTail(capture, 16), mono: parsed.isCmd || !capture.isEmpty, limit: showScreen ? nil : 4)
                    Button(showScreen ? "Hide screen" : "Show screen") { withAnimation(.snappy) { showScreen.toggle() } }
                        .font(Typo.ui(12, .medium)).foregroundStyle(Tok.fg2)
                        .frame(minHeight: 44, alignment: .leading)
                } else {
                promptBox(capture.isEmpty ? (parsed.body.isEmpty ? "…" : parsed.body) : cleanTail(capture, 16), mono: parsed.isCmd || !capture.isEmpty)

                // A digit picks and confirms an option, so no Enter follows it.
                if !isDesktopWait {
                    optionButtons
                        .disabled(working)
                        .sensoryFeedback(.impact(weight: .medium), trigger: tapped)
                }

                let labels = answerLabels
                HStack(spacing: Tok.s2) {
                    if !isDesktopWait {
                    Button { movedCursor = true; Task { await onKeys(["Up"]) } } label: { Image(systemName: "chevron.up").frame(minWidth: 44, minHeight: 44) }
                        .buttonStyle(.am()).accessibilityLabel("Up")
                    Button { movedCursor = true; Task { await onKeys(["Down"]) } } label: { Image(systemName: "chevron.down").frame(minWidth: 44, minHeight: 44) }
                        .buttonStyle(.am()).accessibilityLabel("Down")
                    }
                    Button {
                        tapped += 1
                        let m = movedCursor; movedCursor = false
                        Task { if m { await onKeys(["Enter"]) } else { await onAnswer(true) } }
                    } label: {
                        Label(labels.yes, systemImage: "checkmark").lineLimit(1).frame(maxWidth: .infinity, minHeight: 44)
                    }.buttonStyle(.am(.allow))
                    Button {
                        tapped += 1
                        movedCursor = false
                        Task { await onAnswer(false) }
                    } label: {
                        Label(labels.no, systemImage: "xmark").lineLimit(1).frame(maxWidth: .infinity, minHeight: 44)
                    }.buttonStyle(.am(.deny))
                }
                .disabled(working)

                if cursorWait, let onChoice {
                    let hasQueue = (item.queueTotal ?? 0) > 1
                    VStack(spacing: Tok.s2) {
                        if isPlanPrompt {
                            HStack(spacing: Tok.s2) {
                                Button { tapped += 1; Task { await onChoice("accept_plan") } } label: {
                                    Label("Accept Plan", systemImage: "checkmark.seal").lineLimit(1).frame(maxWidth: .infinity)
                                }.buttonStyle(.am(.normal, full: true))
                                if hasQueue {
                                    Button { tapped += 1; Task { await onChoice("accept_all") } } label: {
                                        Text("Accept All").lineLimit(1).frame(maxWidth: .infinity)
                                    }.buttonStyle(.am(.normal, full: true))
                                }
                            }
                        } else {
                            HStack(spacing: Tok.s2) {
                                if parsed.isCmd {
                                    Button { tapped += 1; Task { await onChoice("allowlist") } } label: {
                                        Text("Allowlist").lineLimit(1).frame(maxWidth: .infinity)
                                    }.buttonStyle(.am(.normal, full: true))
                                }
                                Button { tapped += 1; Task { await onChoice("always") } } label: {
                                    Text("Always").lineLimit(1).frame(maxWidth: .infinity)
                                }.buttonStyle(.am(.normal, full: true))
                                if hasQueue && !parsed.isCmd {
                                    Button { tapped += 1; Task { await onChoice("accept_all") } } label: {
                                        Text("Accept All").lineLimit(1).frame(maxWidth: .infinity)
                                    }.buttonStyle(.am(.normal, full: true))
                                }
                            }
                            if hasQueue && parsed.isCmd {
                                Button { tapped += 1; Task { await onChoice("accept_all") } } label: {
                                    Text("Accept All").lineLimit(1).frame(maxWidth: .infinity)
                                }.buttonStyle(.am(.normal, full: true))
                            }
                        }
                    }
                    .disabled(working)
                }

                if isDesktopWait, (cursorWait && onOpenCursor != nil) || (claudeWait && onOpenClaudeDesk != nil) || onDismiss != nil {
                    HStack(spacing: Tok.s2) {
                        if cursorWait, let onOpenCursor {
                            Button { Task { await onOpenCursor() } } label: {
                                Label("Open in Cursor", systemImage: "macwindow").lineLimit(1).frame(maxWidth: .infinity)
                            }.buttonStyle(.am(.ghost, full: true))
                        }
                        if claudeWait, let onOpenClaudeDesk {
                            Button { Task { await onOpenClaudeDesk() } } label: {
                                Label("Open in Claude Desktop", systemImage: "macwindow").lineLimit(1).frame(maxWidth: .infinity)
                            }.buttonStyle(.am(.ghost, full: true))
                        }
                        if let onDismiss {
                            Button { Task { await onDismiss() } } label: {
                                Text("Dismiss").lineLimit(1).frame(maxWidth: .infinity)
                            }.buttonStyle(.am(.ghost, full: true))
                        }
                    }
                    .disabled(working)
                }
                }

                // Free text answers "No, and tell the agent what to do instead".
                if !isDesktopWait {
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

            if let status { Text(status).font(Typo.ui(12.5)).foregroundStyle(Tok.muted) }
            if let error { Text(error).font(Typo.ui(12.5)).foregroundStyle(Tok.err) }
        }
        .overlay(alignment: .topTrailing) { if working { ProgressView().padding(6) } }
        .askCard(accent)
        .sensoryFeedback(.impact(weight: .medium), trigger: tapped)
        .task(id: sid) { if item.answerable && !sid.isEmpty && !isDesktopWait { await pollCapture() } }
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
            if let v = try? await api.paneView(sid, lines: 16), v.ok {
                capture = (v.content ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            }
            try? await Task.sleep(nanoseconds: 2_000_000_000)
        }
    }
}

// MARK: - Failed or stopped session card

/// Stopped or errored session card with optional one-tap Resume, Open, and Dismiss.
struct ErrorNeedCard: View {
    let item: NeedsYouItem
    let working: Bool
    var error: String? = nil
    var canResume: Bool = false
    var onResume: (() async -> Void)? = nil
    let onOpen: () -> Void
    let onDismiss: () async -> Void
    var showOpen: Bool = true

    @State private var resumeTick = 0
    @State private var dismissTick = 0

    private var lines: [Substring] { (item.message ?? "").split(separator: "\n", maxSplits: 1, omittingEmptySubsequences: false) }
    private var cause: String { lines.first.map(String.init) ?? "" }
    private var rest: String { lines.count > 1 ? String(lines[1]).trimmingCharacters(in: .whitespacesAndNewlines) : "" }

    private var headerRow: some View {
        HStack(alignment: .top, spacing: 10) {
            AgentGlyph(agent: item.agent ?? "", size: 18)
                .frame(width: 32, height: 32)
                .background(Tok.panel3, in: Circle())
            VStack(alignment: .leading, spacing: 2) {
                Text(item.displayTitle).font(.headline).foregroundStyle(Tok.fg).lineLimit(2).multilineTextAlignment(.leading)
                (Text("\(agentName(item.agent ?? "")) stopped").foregroundStyle(Tok.err)
                    + Text(" · " + relativeTime(item.at)).foregroundStyle(Tok.muted))
                    .font(.subheadline.weight(.medium)).lineLimit(2)
            }
            Spacer(minLength: 0)
        }
        .contentShape(Rectangle())
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            if showOpen {
                Button(action: onOpen) { headerRow }
                    .buttonStyle(.plain)
            } else {
                headerRow
            }
            if !cause.isEmpty {
                Text(cause).font(Typo.ui(13.5, .medium)).foregroundStyle(Tok.err)
            }
            if !canResume, let why = item.why, !why.isEmpty {
                Text(why).font(Typo.ui(12.5)).foregroundStyle(Tok.fg2)
            }
            if !rest.isEmpty {
                DisclosureGroup {
                    AskPre(text: rest, lines: 12).padding(.top, 6)
                } label: {
                    Text("Details").font(Typo.ui(12, .medium)).foregroundStyle(Tok.fg2)
                }
                .tint(Tok.muted)
            }
            if let onResume, canResume {
                VStack(spacing: Tok.s2) {
                    Button {
                        resumeTick += 1
                        Task { await onResume() }
                    } label: {
                        Label("Resume", systemImage: "play.fill")
                    }
                    .buttonStyle(.am(.allow, big: true, full: true))
                    if showOpen {
                        ActionRow {
                            Button(action: onOpen) { Text("Open") }
                                .buttonStyle(.am(.normal, big: true, full: true))
                            Button {
                                dismissTick += 1
                                Task { await onDismiss() }
                            } label: { Text("Dismiss") }
                                .buttonStyle(.am(.deny, big: true, full: true))
                        }
                    } else {
                        Button {
                            dismissTick += 1
                            Task { await onDismiss() }
                        } label: { Text("Dismiss") }
                            .buttonStyle(.am(.deny, big: true, full: true))
                    }
                }
                .disabled(working)
            } else {
                if showOpen {
                    ActionRow {
                        Button(action: onOpen) { Text("Open") }
                            .buttonStyle(.am(.allow, big: true, full: true))
                        Button {
                            dismissTick += 1
                            Task { await onDismiss() }
                        } label: { Text("Dismiss") }
                            .buttonStyle(.am(.deny, big: true, full: true))
                    }
                    .disabled(working)
                } else {
                    Button {
                        dismissTick += 1
                        Task { await onDismiss() }
                    } label: { Text("Dismiss") }
                        .buttonStyle(.am(.deny, big: true, full: true))
                        .disabled(working)
                }
            }
            if let error { Text(error).font(Typo.ui(12.5)).foregroundStyle(Tok.err) }
        }
        .overlay(alignment: .topTrailing) { if working { ProgressView().padding(6) } }
        .askCard(Tok.err)
        .sensoryFeedback(.success, trigger: resumeTick)
        .sensoryFeedback(.warning, trigger: dismissTick)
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
