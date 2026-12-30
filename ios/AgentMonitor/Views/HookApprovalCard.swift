import SwiftUI

// One hook approval (approvals.go): a tool permission, an AskUserQuestion question,
// or an ExitPlanMode plan. Decisions go to POST /api/approvals/{id}/decide.
struct HookApprovalCard: View {
    @Environment(AppStore.self) private var store
    let a: Approval
    var showHeader = true
    /// The needs-you item's title (the session title), as the web card uses.
    var title: String? = nil
    /// Non-empty when shown on a parent thread for a descendant subagent approval.
    var fromTitle: String? = nil
    var onOpen: (() -> Void)? = nil
    @State private var decided: String?
    private var isFirstCard: Bool { store.needsYouItems.first?.key == a.id }

    @State private var error: String?
    @State private var denyOpen = false
    @State private var denyMsg = ""
    @State private var picked: [String: [String]] = [:]
    @State private var other: [String: String] = [:]
    @State private var planMode = ""
    @State private var showInput = false
    @State private var groupOpen = false
    @State private var groupBusy = false
    @State private var confirmPending: (body: DecideBody, label: String)?

    /// Pending requests that one Always rule would cover, this one included.
    private var sameGroup: [Approval] {
        guard let g = a.group, a.isPending else { return [] }
        return store.approvalsByID.values.filter { $0.group == g && $0.isPending && !$0.highRisk && !$0.sentToTerminal && store.pendingDecisions[$0.id] == nil }
            .sorted { $0.createdAt < $1.createdAt }
    }

    private var locked: Bool { a.sentToTerminal || store.pendingDecisions[a.id] != nil }
    private var accent: Color { a.highRisk ? Tok.err : Tok.need }

    var body: some View {
        VStack(alignment: .leading, spacing: 9) {
            if let from = fromTitle, !from.isEmpty {
                Label("Subagent: \(from)", systemImage: "point.3.connected.trianglepath.dotted")
                    .font(Typo.xs.weight(.semibold))
                    .foregroundStyle(Tok.accent)
                    .lineLimit(1)
            }
            if showHeader { header }
            if a.sentToTerminal {
                sentToTerminalBody
            } else {
                if a.terminalShown {
                    HStack(spacing: 6) {
                        Image(systemName: "terminal").font(.caption2)
                        Text("Also shown in the terminal")
                    }
                    .font(Typo.sm).foregroundStyle(Tok.fg2)
                }
                if let p = store.pendingDecisions[a.id] {
                    // The same 3 s Undo as the Home card, the web and the Mac panel.
                    DecisionBar(p: p) { withAnimation(.snappy) { store.undoDecision(a.id) } }
                } else {
                    switch a.kind {
                    case "question": questionBody
                    case "plan": planBody
                    default: permissionBody
                    }
                }
                if denyOpen && a.kind != "plan" { denyBox }
            }
            if let error = error ?? store.decisionErrors[a.id] {
                Text(error).font(Typo.ui(12.5)).foregroundStyle(Tok.err)
            }
        }
        .askCard(accent)
        .onAppear(perform: restoreDrafts)
        .sensoryFeedback(trigger: decided) { _, new in
            switch new {
            case "allow": return .success
            case "deny": return .warning
            case "error": return .error
            default: return nil
            }
        }
        .confirmationDialog(
            "Confirm this permission?",
            isPresented: Binding(get: { confirmPending != nil }, set: { if !$0 { confirmPending = nil } }),
            titleVisibility: .visible
        ) {
            if let pending = confirmPending {
                Button("Confirm \(pending.label)", role: .destructive) {
                    confirmPending = nil
                    commitSend(pending.body, label: pending.label)
                }
            }
            Button("Cancel", role: .cancel) { confirmPending = nil }
        } message: {
            Text(highRiskConfirmMessage)
        }
    }

    private var highRiskConfirmMessage: String {
        let target = a.command ?? a.summary
        if !a.riskReason.isEmpty {
            return "\(a.riskReason)\n\n\(target)"
        }
        return target
    }

    private var sentToTerminalBody: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 6) {
                Image(systemName: "checkmark.circle.fill").foregroundStyle(Tok.ok)
                Text("Sent to the terminal").font(Typo.ui(13, .semibold)).foregroundStyle(Tok.fg)
            }
            Text(a.command ?? a.summary)
                .font(Typo.mono(12)).foregroundStyle(Tok.fg2).lineLimit(2)
        }
    }

    // MARK: header

    @ViewBuilder private var header: some View {
        let h = ApprovalHeading(a: a, title: (title?.isEmpty == false ? title : nil) ?? store.approvalTitle(a), tint: accent)
        if let onOpen {
            Button(action: onOpen) { h.contentShape(Rectangle()) }
                .buttonStyle(.plain)
                .accessibilityHint("Opens the thread")
        } else {
            h
        }
    }

    // MARK: permission

    private var permissionBody: some View {
        VStack(alignment: .leading, spacing: 9) {
            HStack(spacing: Tok.s2) {
                RiskBadge(risk: a.risk)
                Text(a.displayTool).font(Typo.mono(12, .medium)).foregroundStyle(Tok.fg2).lineLimit(1)
            }
            if !a.riskReason.isEmpty && a.risk != "low" {
                (Text("Why \(a.risk) risk: ").bold() + Text(a.riskReason))
                    .font(Typo.ui(12.5))
                    .foregroundStyle(a.risk == "high" ? Tok.err : Tok.fg2)
                    .padding(.horizontal, 10).padding(.vertical, 6)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Tok.panel, in: RoundedRectangle(cornerRadius: Radius.row))
                    .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(a.risk == "high" ? Tok.err.opacity(0.5) : Tok.line, lineWidth: 1))
            }
            let diff = EditDiff.lines(tool: a.toolName, input: a.input)
            if let diff {
                EditDiffView(lines: diff)
            }
            AskPre(text: a.command ?? a.summary, lines: diff == nil ? 12 : 2)
                .contextMenu {
                    Button { UIPasteboard.general.string = a.command ?? a.summary } label: { Label("Copy", systemImage: "doc.on.doc") }
                }
            if let opts = a.options, !opts.isEmpty {
                // ACP agents offer their own option list; keep secondary deny and terminal controls.
                VStack(spacing: Tok.s2) {
                    ForEach(opts) { o in
                        Button {
                            var b = DecideBody(behavior: o.allows ? "allow" : "deny")
                            b.optionId = o.optionId
                            send(b)
                        } label: { Text(o.name) }
                        .buttonStyle(.am(o.allows ? .allow : .deny, big: true, full: true))
                        .disabled(locked)
                    }
                    Button { withAnimation(.snappy) { denyOpen.toggle() } } label: {
                        Text("Deny with reason…")
                    }
                    .buttonStyle(.am(.ghost, big: true, full: true))
                    .disabled(locked)
                }
            } else {
                ActionRow {
                    Button { send(.allow()) } label: { Label("Allow once", systemImage: "checkmark") }
                    .buttonStyle(.am(.allow, big: true, full: true))
                    .keyboardShortcut(isFirstCard ? KeyboardShortcut("y", modifiers: .command) : nil)
                    .hoverEffect(.highlight)
                    Button { withAnimation(.snappy) { denyOpen.toggle() } } label: { Label("Deny", systemImage: "xmark") }
                        .buttonStyle(.am(.deny, big: true, full: true))
                        .keyboardShortcut(isFirstCard ? KeyboardShortcut("d", modifiers: .command) : nil)
                        .hoverEffect(.highlight)
                }
                .disabled(locked)
            }
            if let notes = a.notes?.filter({ !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }), !notes.isEmpty {
                VStack(alignment: .leading, spacing: 4) {
                    ForEach(Array(notes.enumerated()), id: \.offset) { _, note in
                        HStack(alignment: .firstTextBaseline, spacing: 6) {
                            Image(systemName: "info.circle").font(.caption2).foregroundStyle(Tok.fg2)
                            Text(note).font(Typo.ui(12.5)).foregroundStyle(Tok.fg2)
                        }
                    }
                }
                .padding(.horizontal, 10).padding(.vertical, 6)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Tok.panel, in: RoundedRectangle(cornerRadius: Radius.row))
                .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
            }
            if !a.inputPairs.isEmpty {
                DisclosureGroup(isExpanded: $showInput) {
                    VStack(spacing: Tok.s1) {
                        ForEach(a.inputPairs.prefix(12), id: \.0) { p in MetaRow(label: p.0, value: p.1, mono: true) }
                    }
                    .padding(.top, 6)
                } label: {
                    Text("Full input").font(Typo.ui(12, .medium)).foregroundStyle(Tok.fg2)
                }
                .tint(Tok.muted)
            }
            if a.options == nil || a.options?.isEmpty == true {
                if sameGroup.count > 1 { groupBox }
                if a.canWindow {
                    Button { send(DecideBody(behavior: "allow", forMinutes: 10)) } label: {
                        Text("Allow this session for 10 min")
                    }
                    .buttonStyle(.am(.normal, big: true, full: true))
                    .disabled(locked)
                }
                if a.agent == "claude", ["low", "medium"].contains(a.risk), !a.suggestionTexts.isEmpty {
                    let preview = a.suggestionTexts.joined(separator: "; ")
                    VStack(alignment: .leading, spacing: 4) {
                        Button {
                            var b = DecideBody.allow()
                            b.always = true
                            b.alwaysScope = "claude"
                            b.applySuggestions = true
                            send(b)
                        } label: {
                            Text("Always (Claude rule)")
                        }
                        .buttonStyle(.am(.normal, big: true, full: true))
                        .disabled(locked)
                        Text("Claude rule: \(preview)")
                            .font(Typo.mono(11.5)).foregroundStyle(Tok.muted).lineLimit(3)
                    }
                }
                if a.canAlways {
                    VStack(alignment: .leading, spacing: 4) {
                        Button { send(DecideBody(behavior: "allow", always: true)) } label: {
                            Text("Always allow")
                        }
                        .buttonStyle(.am(.normal, big: true, full: true))
                        .disabled(locked)
                        Text("Rule: \(a.alwaysRuleSummary)")
                            .font(Typo.xs).foregroundStyle(Tok.muted).lineLimit(2)
                    }
                }
            }
            if a.passable == true {
                Button { send(DecideBody(behavior: "terminal")) } label: {
                    Label("Answer in terminal", systemImage: "terminal")
                }
                .buttonStyle(.am(.ghost, big: true, full: true))
                .disabled(locked)
                .accessibilityHint("The agent shows its own prompt in its terminal on the Mac")
            }
        }
    }

    // MARK: question

    private var questionBody: some View {
        let qs = a.parsedQuestions
        let single = qs.count == 1 && !qs[0].multiSelect && !qs[0].options.isEmpty
        let typed = other.values.contains { !$0.trimmingCharacters(in: .whitespaces).isEmpty }
        return VStack(alignment: .leading, spacing: Tok.s3) {
            if qs.isEmpty { Text(a.summary).font(Typo.prose).foregroundStyle(Tok.fg) }
            ForEach(qs, id: \.key) { q in
                VStack(alignment: .leading, spacing: 7) {
                    QuestionTitle(q: q)
                    VStack(spacing: 5) {
                        ForEach(Array(q.options.enumerated()), id: \.offset) { idx, o in
                            optionButton(q, o, index: idx, single: single)
                        }
                    }
                    if q.allowOther || q.options.isEmpty {
                        let binding = Binding(
                            get: { other[q.key] ?? "" },
                            set: { v in
                                other[q.key] = v
                                if !q.multiSelect && !v.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                                    picked[q.key] = []
                                }
                                if q.isSecret != true { DraftStore.shared.set(draftKey(q.key), text: v) }
                            })
                        let hint = (q.placeholder?.isEmpty == false ? q.placeholder! : nil)
                            ?? (q.options.isEmpty ? "Type or say an answer" : "Other: type or say an answer")
                        if q.isSecret == true {
                            SecureField(q.placeholder ?? (q.options.isEmpty ? "Enter secret" : "Other: enter secret"), text: binding)
                                .textInputAutocapitalization(.never)
                                .autocorrectionDisabled()
                                .amField()
                                .disabled(locked)
                                .onSubmit { submitAnswers(qs) }
                        } else if q.isMultiline {
                            TextField(q.placeholder ?? "Type your response", text: binding, axis: .vertical)
                                .lineLimit(4...10)
                                .amField()
                                .disabled(locked)
                        } else {
                            VoiceField(placeholder: hint, text: binding, disabled: locked) {
                                submitAnswers(qs)
                            }
                        }
                    }
                }
            }
            ActionRow {
                if !single || typed {
                    Button { submitAnswers(qs) } label: { Text(qs.count > 1 ? "Send (\(answers(qs).count)/\(qs.count))" : "Send") }
                        .buttonStyle(.am(.pri, big: true, full: true))
                        .disabled(answers(qs).isEmpty)
                }
                Button { send(.deny("The user declined to answer.")) } label: { Text("Decline") } // the web's Decline
                    .buttonStyle(.am(.deny, big: true, full: true))
            }
            .disabled(locked)
            if a.passable == true {
                Button { send(DecideBody(behavior: "terminal")) } label: {
                    Label("Answer in terminal", systemImage: "terminal")
                }
                .buttonStyle(.am(.ghost, big: true, full: true))
                .disabled(locked)
            }
        }
    }

    private func optionToken(_ o: ApprovalOption, index: Int) -> String {
        if let id = o.id, !id.isEmpty { return "id:\(id)" }
        return "idx:\(index):\(o.label)"
    }

    private func selectedOptions(_ q: ApprovalQuestion) -> [ApprovalOption] {
        let tokens = picked[q.key] ?? []
        return tokens.compactMap { tok in
            q.options.enumerated().first(where: { optionToken($0.element, index: $0.offset) == tok })?.element
        }
    }

    private func optionButton(_ q: ApprovalQuestion, _ o: ApprovalOption, index: Int, single: Bool) -> some View {
        let tok = optionToken(o, index: index)
        let on = (picked[q.key] ?? []).contains(tok)
        return Button {
            var cur = picked[q.key] ?? []
            if q.multiSelect {
                if on { cur.removeAll { $0 == tok } } else { cur.append(tok) }
            } else {
                cur = [tok]
                other[q.key] = ""
                DraftStore.shared.clear(draftKey(q.key))
            }
            picked[q.key] = cur
            if single { submitAnswers(a.parsedQuestions) }
        } label: {
            AskOption(label: o.label, detail: o.description, preview: o.preview, on: on, multi: q.multiSelect)
        }
        .buttonStyle(.plain)
        .disabled(locked)
    }

    /// Answers keyed by question id (or text); multi-select joins picked labels and typed Other text.
    private func answers(_ qs: [ApprovalQuestion]) -> [String: String] {
        var out: [String: String] = [:]
        for q in qs {
            let t = (other[q.key] ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            let chosen = selectedOptions(q)
            if q.multiSelect {
                var p = chosen.map(\.label)
                if !t.isEmpty { p.append(t) }
                if !p.isEmpty { out[q.key] = p.joined(separator: ", ") }
            } else if !t.isEmpty {
                out[q.key] = t
            } else if let first = chosen.first {
                out[q.key] = first.label
            }
        }
        return out
    }

    private func structuredCursorAnswers(_ qs: [ApprovalQuestion]) -> [CursorDaemonAskAnswer] {
        var out: [CursorDaemonAskAnswer] = []
        for q in qs {
            let t = (other[q.key] ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            let chosen = (!q.multiSelect && !t.isEmpty) ? [] : selectedOptions(q)
            let ids = chosen.map(\.choiceID)
            if !ids.isEmpty || !t.isEmpty {
                out.append(CursorDaemonAskAnswer(questionId: q.key, selectedOptionIds: ids, freeformText: t.isEmpty ? nil : t))
            }
        }
        return out
    }

    private func submitAnswers(_ qs: [ApprovalQuestion]) {
        let out = answers(qs)
        guard !out.isEmpty else { return }
        var b = DecideBody.allow()
        b.answers = out
        b.cursorAnswers = structuredCursorAnswers(qs)
        send(b)
    }

    // MARK: plan

    private var planChoices: [(id: String, label: String)] {
        if let opts = a.planOptions, !opts.isEmpty {
            return opts.map { ($0, $0) }
        }
        return [("manual", "Manual edits"), ("acceptEdits", "Auto-accept edits"), ("auto", "Auto mode")]
    }

    private var activePlanMode: String {
        planMode.isEmpty ? (planChoices.first?.id ?? "manual") : planMode
    }

    private var planBody: some View {
        VStack(alignment: .leading, spacing: 9) {
            if let opts = a.options, !opts.isEmpty {
                VStack(spacing: Tok.s2) {
                    ForEach(opts) { o in
                        Button {
                            var b = DecideBody(behavior: o.allows ? "allow" : "deny")
                            b.optionId = o.optionId
                            if !o.allows { b.message = trimmed(denyMsg) }
                            if o.allows && a.agent == "claude" { b.updatedInput = a.input ?? [:] }
                            send(b)
                        } label: { Text(o.name) }
                        .buttonStyle(.am(o.allows ? .allow : .normal, big: true, full: true))
                        .disabled(locked)
                    }
                    if !opts.contains(where: { !$0.allows }) {
                        Button { send(.deny(trimmed(denyMsg) ?? "Keep planning. Do not start yet.")) } label: { Text("Keep planning") }
                            .buttonStyle(.am(.ghost, big: true, full: true))
                            .disabled(locked)
                    }
                }
            } else {
                ActionRow {
                    Button {
                        var b = DecideBody.allow()
                        if a.agent == "claude" {
                            b.updatedInput = a.input ?? [:]
                        } else if let uri = a.planUri {
                            b.updatedInput = ["planUri": .string(uri)]
                        }
                        b.planMode = activePlanMode
                        send(b)
                    } label: { Text("Approve plan") }
                        .buttonStyle(.am(.allow, big: true, full: true))
                    Button { send(.deny(trimmed(denyMsg) ?? "Keep planning. Do not start yet.")) } label: { Text("Keep planning") }
                        .buttonStyle(.am(.normal, big: true, full: true))
                }
                .disabled(locked)
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: 6) {
                        ForEach(planChoices, id: \.id) { c in
                            let on = activePlanMode == c.id
                            Button { planMode = c.id } label: {
                                Text(c.label)
                                    .font(Typo.xs.weight(.semibold))
                                    .padding(.horizontal, 10).padding(.vertical, 6)
                                    .foregroundStyle(on ? Tok.onAccent : Tok.fg2)
                                    .background(on ? Tok.accent : Tok.panel2, in: Capsule())
                            }
                            .buttonStyle(.plain)
                            .disabled(locked)
                        }
                    }
                }
            }
            if a.isProjectPlan || a.planUri != nil {
                HStack(spacing: 6) {
                    if a.isProjectPlan { Pill(text: "Project plan") }
                    if let uri = a.planUri {
                        Text(uri).font(Typo.mono(11)).foregroundStyle(Tok.muted).lineLimit(1).truncationMode(.middle)
                    }
                }
            }
            PlanBox(text: a.planText)
            let phases = a.parsedPlanPhases
            if !phases.isEmpty {
                VStack(alignment: .leading, spacing: 8) {
                    Text("Phases (\(phases.count))").font(Typo.xs.weight(.semibold)).foregroundStyle(Tok.fg2)
                    ForEach(Array(phases.enumerated()), id: \.offset) { idx, ph in
                        VStack(alignment: .leading, spacing: 3) {
                            Text("\(idx + 1). \(ph.name)").font(Typo.ui(13, .semibold)).foregroundStyle(Tok.fg)
                            ForEach(Array(ph.todos.enumerated()), id: \.offset) { _, td in
                                HStack(alignment: .firstTextBaseline, spacing: 6) {
                                    Text("•").foregroundStyle(Tok.muted)
                                    Text(td.content).font(Typo.ui(12.5)).foregroundStyle(Tok.fg2)
                                    if let st = td.status, !st.isEmpty {
                                        Text("(\(st))").font(Typo.xs).foregroundStyle(Tok.muted)
                                    }
                                }
                            }
                        }
                    }
                }
                .padding(.horizontal, 10).padding(.vertical, 8)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Tok.panel, in: RoundedRectangle(cornerRadius: Radius.row))
                .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
            }
            let prompts = a.parsedAllowedPrompts
            if !prompts.isEmpty {
                VStack(alignment: .leading, spacing: 4) {
                    Text("Requested permissions").font(Typo.xs.weight(.semibold)).foregroundStyle(Tok.fg2)
                    ForEach(Array(prompts.enumerated()), id: \.offset) { _, p in
                        Text("• \(p)").font(Typo.mono(12)).foregroundStyle(Tok.fg)
                    }
                }
                .padding(.horizontal, 10).padding(.vertical, 8)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Tok.panel, in: RoundedRectangle(cornerRadius: Radius.row))
                .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
            }
            TextField("Optional: what should change in the plan?",
                      text: Binding(get: { denyMsg }, set: { denyMsg = $0; DraftStore.shared.set(draftKey("deny"), text: $0) }),
                      axis: .vertical)
                .lineLimit(1...4)
                .amField()
            if a.passable == true {
                Button { send(DecideBody(behavior: "terminal")) } label: {
                    Label("Answer in terminal", systemImage: "terminal")
                }
                .buttonStyle(.am(.ghost, big: true, full: true))
                .disabled(locked)
            }
        }
    }

    // MARK: deny

    private var denyBox: some View {
        VStack(alignment: .leading, spacing: Tok.s2) {
            TextField(a.kind == "plan" ? "What should change in the plan?" : "Tell the agent why (optional)",
                      text: Binding(get: { denyMsg }, set: { denyMsg = $0; DraftStore.shared.set(draftKey("deny"), text: $0) }),
                      axis: .vertical)
                .lineLimit(1...4)
                .amField()
            ActionRow {
                Button { send(.deny(trimmed(denyMsg))) } label: {
                    Text(a.kind == "plan" ? "Send" : "Deny")
                }
                .buttonStyle(.am(.deny, big: true, full: true))
                if (a.agent == "claude" || a.agent == "codex") && a.kind == "permission" {
                    Button { send(.deny(trimmed(denyMsg), interrupt: true)) } label: { Text("Deny and stop") }
                        .buttonStyle(.am(.deny, big: true, full: true))
                }
            }
            .disabled(locked)
        }
    }

    private func draftKey(_ field: String) -> String { "ask:\(a.id):\(field)" }

    private func restoreDrafts() {
        for q in a.parsedQuestions where q.isSecret != true && other[q.key] == nil {
            let t = DraftStore.shared.text(draftKey(q.key))
            if !t.isEmpty {
                other[q.key] = t
            } else if let pre = q.prefill, !pre.isEmpty {
                other[q.key] = pre
            }
        }
        if denyMsg.isEmpty {
            denyMsg = DraftStore.shared.text(draftKey("deny"))
            if !denyMsg.isEmpty { denyOpen = true }
        }
    }

    private func trimmed(_ s: String) -> String? {
        let t = s.trimmingCharacters(in: .whitespacesAndNewlines)
        return t.isEmpty ? nil : t
    }

    @ViewBuilder private var groupBox: some View {
        let list = sameGroup
        if groupOpen {
            VStack(alignment: .leading, spacing: 6) {
                Text("\(list.count) requests match \(a.groupPattern ?? a.toolName) in \(a.project). Each one is allowed once; no rule is added.")
                    .font(.footnote).foregroundStyle(Tok.fg2)
                ForEach(list, id: \.id) { x in
                    Text(x.summary).font(.caption.monospaced()).lineLimit(2).foregroundStyle(Tok.fg)
                }
                HStack {
                    Button("Allow all \(list.count)") { Task { await allowGroup(list) } }
                        .buttonStyle(.am(.allow))
                    Button("Cancel") { groupOpen = false }.buttonStyle(.am(.ghost))
                }
                .disabled(groupBusy)
            }
            .padding(10)
            .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Radius.row))
        } else {
            Button("Allow these \(list.count)…") { groupOpen = true }
                .buttonStyle(.am(.normal, big: true, full: true))
                .disabled(locked)
        }
    }

    private func allowGroup(_ list: [Approval]) async {
        groupBusy = true
        defer { groupBusy = false; groupOpen = false }
        var failed = 0
        for x in list {
            do { try await store.decide(x, .allow()) } catch { failed += 1 }
        }
        ToastCenter.shared.show(failed == 0 ? "Allowed \(list.count) requests" : "\(list.count - failed) allowed, \(failed) not",
                                icon: failed == 0 ? "checkmark.circle.fill" : "exclamationmark.triangle.fill")
    }

    private func send(_ body: DecideBody) {
        guard !locked, store.pendingDecisions[a.id] == nil else { return }
        let label = decisionLabel(body)
        if a.needsConfirm(body) {
            confirmPending = (body, label)
            return
        }
        commitSend(body, label: label)
    }

    private func commitSend(_ body: DecideBody, label: String) {
        guard !locked, store.pendingDecisions[a.id] == nil else { return }
        DraftStore.shared.clear(prefix: "ask:\(a.id):")
        error = nil
        denyOpen = false
        decided = body.behavior == "allow" ? "allow" : "deny"
        withAnimation(.snappy) { store.queueDecision(a, body, label: label) }
    }

    private func decisionLabel(_ b: DecideBody) -> String {
        if let ans = b.answers, !ans.isEmpty {
            if a.parsedQuestions.contains(where: { $0.isSecret == true }) { return "Answered" }
            return ans.values.sorted().joined(separator: ", ")
        }
        switch (a.kind, b.behavior) {
        case ("plan", "allow"): return "Approve plan"
        case ("plan", _): return "Keep planning"
        case ("question", _): return "Decline"
        case (_, "allow"): return b.applySuggestions == true ? "Always (Claude rule)" : b.always == true ? "Always allow" : "Allow once"
        case (_, "terminal"): return "Answer in terminal"
        default: return "Deny"
        }
    }
}
