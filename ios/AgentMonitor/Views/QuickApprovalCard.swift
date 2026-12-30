import SwiftUI

// A hook approval on the home list, answerable in one tap: Allow or Deny, an option, or Approve plan.
// Anything that needs typing opens the thread, where the full card lives.
struct QuickApprovalCard: View {
    @Environment(AppStore.self) private var store
    let a: Approval
    @State private var confirmPending: (body: DecideBody, label: String)?

    private var tint: Color { a.highRisk ? Tok.err : Tok.need }
    private var pending: PendingDecision? { store.pendingDecisions[a.id] }
    private var locked: Bool { pending != nil || a.sentToTerminal }

    var body: some View {
        VStack(alignment: .leading, spacing: Tok.s3) {
            Button(action: open) {
                ApprovalHeading(a: a, title: store.approvalTitle(a), tint: tint).contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityHint("Opens the thread")

            if a.sentToTerminal {
                VStack(alignment: .leading, spacing: 6) {
                    HStack(spacing: 6) {
                        Image(systemName: "checkmark.circle.fill").foregroundStyle(Tok.ok)
                        Text("Sent to the terminal").font(.subheadline.weight(.semibold)).foregroundStyle(Tok.fg)
                    }
                    Text(a.command ?? a.summary)
                        .font(.footnote.monospaced()).foregroundStyle(Tok.fg2).lineLimit(2)
                }
            } else if let p = pending {
                DecisionBar(p: p) { withAnimation(.snappy) { store.undoDecision(a.id) } }
            } else {
                switch a.kind {
                case "question": question
                case "plan": plan
                default:
                    if a.risk != "low" || !(a.options ?? []).isEmpty {
                        Text(a.command ?? a.summary).font(.footnote.monospaced()).lineLimit(4)
                        if !a.riskReason.isEmpty { Text(a.riskReason).font(.footnote).foregroundStyle(tint) }
                        Button("Review request", action: open).buttonStyle(.am(.normal, big: true, full: true))
                    } else {
                        permission
                    }
                }
            }
            if let error = store.decisionErrors[a.id] {
                Text(error).font(.footnote).foregroundStyle(Tok.err)
            }
        }
        .askCard(tint)
        .contextMenu {
            Button(action: open) { Label("Open Thread", systemImage: "bubble.left") }
            if let c = a.command {
                Button { copyToPasteboard(cleanCommand(c), label: "Command copied") } label: { Label("Copy Command", systemImage: "terminal") }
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
            let target = a.command ?? a.summary
            Text(a.riskReason.isEmpty ? target : "\(a.riskReason)\n\n\(target)")
        }
    }

    // MARK: kinds

    private var permission: some View {
        VStack(alignment: .leading, spacing: Tok.s3) {
            Text(a.command ?? a.summary)
                .font(.subheadline.monospaced())
                .foregroundStyle(Tok.fg)
                .lineLimit(4)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, Tok.s3).padding(.vertical, 10)
                .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Tok.r1, style: .continuous))
            ActionRow {
                Button { send(.allow(), label: "Allow once") } label: { Text("Allow once") }
                    .buttonStyle(.am(.allow, big: true, full: true))
                Button { send(.deny(), label: "Deny") } label: { Text("Deny") }
                    .buttonStyle(.am(.deny, big: true, full: true))
            }
            if let diff = EditDiff.lines(tool: a.toolName, input: a.input) {
                EditDiffView(lines: diff, limit: 16)
            }
            if let notes = a.notes?.filter({ !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }), !notes.isEmpty {
                VStack(alignment: .leading, spacing: 3) {
                    ForEach(Array(notes.enumerated()), id: \.offset) { _, note in
                        Label(note, systemImage: "info.circle")
                            .font(.footnote).foregroundStyle(Tok.fg2)
                    }
                }
            }
            if a.passable == true {
                Button { send(DecideBody(behavior: "terminal"), label: "Answer in terminal") } label: {
                    Label("Answer in terminal", systemImage: "terminal")
                }
                .buttonStyle(.am(.ghost, big: true, full: true))
            }
        }
    }

    /// The full card's question layout cut to two options; "Answer" opens the full card.
    @ViewBuilder private var question: some View {
        let qs = a.parsedQuestions
        if let q = qs.first {
            let oneTap = qs.count == 1 && !q.multiSelect
            VStack(alignment: .leading, spacing: 7) {
                QuestionTitle(q: q)
                ForEach(Array(q.options.prefix(2).enumerated()), id: \.offset) { _, o in
                    Button {
                        if oneTap {
                            var b = DecideBody.allow()
                            b.answers = [q.key: o.label]
                            b.cursorAnswers = [CursorDaemonAskAnswer(questionId: q.key, selectedOptionIds: [o.choiceID], freeformText: nil)]
                            send(b, label: o.label)
                        } else {
                            store.approvalSheet = a.id
                        }
                    } label: {
                        AskOption(label: o.label, detail: o.description, preview: o.preview, on: false, multi: q.multiSelect)
                    }
                    .buttonStyle(.plain)
                }
                Button { store.approvalSheet = a.id } label: {
                    Text(answerLabel(qs))
                }
                .buttonStyle(.am(.pri, big: true, full: true))
                .padding(.top, 5)
                if a.passable == true {
                    Button { send(DecideBody(behavior: "terminal"), label: "Answer in terminal") } label: {
                        Label("Answer in terminal", systemImage: "terminal")
                    }
                    .buttonStyle(.am(.ghost, big: true, full: true))
                }
            }
        } else {
            Text(a.summary).font(.body).foregroundStyle(Tok.fg)
            Button { store.approvalSheet = a.id } label: { Text("Answer") }
                .buttonStyle(.am(.pri, big: true, full: true))
        }
    }

    private func answerLabel(_ qs: [ApprovalQuestion]) -> String {
        let more = (qs.first?.options.count ?? 0) - 2
        if qs.count > 1 { return "Answer \(qs.count) questions" }
        return more > 0 ? "Answer: \(more) more option\(more == 1 ? "" : "s")" : "Answer"
    }

    private var plan: some View {
        VStack(alignment: .leading, spacing: Tok.s3) {
            ActionRow {
                Button {
                    var b = DecideBody.allow()
                    if a.agent == "claude" {
                        b.updatedInput = a.input ?? [:]
                    } else if let uri = a.planUri {
                        b.updatedInput = ["planUri": .string(uri)]
                    }
                    send(b, label: "Approve plan")
                } label: { Text("Approve") }
                    .buttonStyle(.am(.allow, big: true, full: true))
                Button(action: open) { Text("Read Plan") }
                    .buttonStyle(.am(.normal, big: true, full: true))
            }
            if a.isProjectPlan || !a.parsedPlanPhases.isEmpty {
                HStack(spacing: 6) {
                    if a.isProjectPlan { Pill(text: "Project plan") }
                    if !a.parsedPlanPhases.isEmpty {
                        Pill(text: "\(a.parsedPlanPhases.count) \(a.parsedPlanPhases.count == 1 ? "phase" : "phases")")
                    }
                }
            }
            Text(planPreview)
                .font(.subheadline).foregroundStyle(Tok.fg2)
                .lineLimit(5)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, Tok.s3).padding(.vertical, 10)
                .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Tok.r1, style: .continuous))
            ActionRow {
                Button { send(.deny("Keep planning. Do not start yet."), label: "Keep planning") } label: {
                    Text("Keep planning")
                }
                .buttonStyle(.am(.ghost, big: true, full: true))
                if a.passable == true {
                    Button { send(DecideBody(behavior: "terminal"), label: "Answer in terminal") } label: {
                        Label("Terminal", systemImage: "terminal")
                    }
                    .buttonStyle(.am(.ghost, big: true, full: true))
                }
            }
        }
    }

    private var planPreview: String {
        a.planText.components(separatedBy: "\n")
            .map { $0.trimmingCharacters(in: .whitespaces).trimmingCharacters(in: CharacterSet(charactersIn: "#")).trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }
            .joined(separator: "\n")
    }

    // MARK: actions

    private func open() { store.openThread(store.threadID(of: a)) }

    private func send(_ body: DecideBody, label: String) {
        guard !locked else { return }
        if a.needsConfirm(body) {
            confirmPending = (body, label)
            return
        }
        commitSend(body, label: label)
    }

    private func commitSend(_ body: DecideBody, label: String) {
        guard !locked else { return }
        withAnimation(.snappy) { store.queueDecision(a, body, label: label) }
    }
}

/// A question's title row, shared by the home card and the full card: header pill, question, "pick any".
struct QuestionTitle: View {
    let q: ApprovalQuestion

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: Tok.s2) {
            if let h = q.header, !h.isEmpty { Pill(text: h) }
            Text(q.question).font(.body.weight(.semibold)).foregroundStyle(Tok.fg)
            if q.multiSelect { Text("pick any").font(Typo.xs).foregroundStyle(Tok.muted) }
        }
    }
}

/// The full approval card in a sheet, opened by "Answer" on a home card; it closes once the approval is answered.
struct ApprovalSheet: View {
    @Environment(AppStore.self) private var store
    @Environment(\.dismiss) private var dismiss
    let id: String

    var body: some View {
        NavigationStack {
            ScrollView {
                if let a = store.approval(byID: id) {
                    HookApprovalCard(a: a, onOpen: {
                        dismiss()
                        store.openThread(store.threadID(of: a))
                    })
                    .padding(Tok.s4)
                }
            }
            .background(Tok.bg)
            .navigationTitle("Answer")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } } }
            .onChange(of: store.approval(byID: id) == nil) { _, gone in if gone { dismiss() } }
        }
    }
}

extension AppStore {
    /// Heading of an approval card: the thread title, else the folder, else the agent.
    func approvalTitle(_ a: Approval) -> String {
        thread(threadID(of: a))?.name ?? (a.project.isEmpty ? agentName(a.agent) : a.project)
    }
}

/// The heading both approval cards share: agent glyph, thread title on up to 2 lines, then "what it wants · age".
struct ApprovalHeading: View {
    let a: Approval
    let title: String
    let tint: Color

    var body: some View {
        HStack(alignment: .top, spacing: 10) {
            AgentGlyph(agent: a.agent, size: 18)
                .frame(width: 32, height: 32)
                .background(Tok.panel3, in: Circle())
            VStack(alignment: .leading, spacing: 2) {
                Text(title).font(.headline).foregroundStyle(Tok.fg).lineLimit(2).multilineTextAlignment(.leading)
                if let prov = a.wave5ProviderLabel {
                    Text(prov)
                        .font(Typo.xs.weight(.semibold))
                        .foregroundStyle(Tok.accent)
                        .padding(.horizontal, 7).padding(.vertical, 2)
                        .background(Tok.accent.opacity(0.12), in: Capsule())
                }
                (Text(a.headline).foregroundStyle(tint) + Text(" · " + relativeTime(a.createdAt)).foregroundStyle(Tok.muted))
                    .font(.subheadline.weight(.medium)).lineLimit(2)
            }
            .layoutPriority(1)
            Spacer(minLength: 0)
        }
    }
}

/// "Sending: <answer> · Undo" during the undo window, then "Sending" while the POST runs, then "Sent".
struct DecisionBar: View {
    let p: PendingDecision
    let undo: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: Tok.s2) {
            HStack(spacing: 10) {
                switch p.phase {
                case .sent: Image(systemName: "checkmark.circle.fill").foregroundStyle(Tok.ok)
                case .sending: ProgressView().controlSize(.small)
                case .waiting: Image(systemName: "clock").foregroundStyle(Tok.muted)
                }
                Text("\(p.phase == .sent ? "Sent" : "Sending"): \(p.label)")
                    .font(.body.weight(.medium)).foregroundStyle(Tok.fg).lineLimit(2)
                Spacer(minLength: 4)
                if p.phase == .waiting {
                    Button("Undo") { undo() }
                        .buttonStyle(.am(.normal, big: true))
                }
            }
            if p.phase == .waiting {
                ProgressView(timerInterval: p.start...p.start.addingTimeInterval(AppStore.undoWindow), countsDown: true) {
                    EmptyView()
                } currentValueLabel: { EmptyView() }
                .tint(Tok.muted)
            }
        }
        .accessibilityElement(children: .contain)
    }
}
