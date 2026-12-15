import AppIntents
import Foundation
import WidgetKit

/// Reads and answers approvals and prompts with the same APIClient and Config the app uses. Never logs the token.
enum AnswerCore {
    struct Waiting {
        var id: String
        var kind: String // "approval" | "prompt"
        var title: String
        var at: Int64
        var approval: Approval?
        var sessionId: String? = nil
        var promptKey: String? = nil
        var itemKey: String? = nil
        var hasMenu: Bool = false
    }

    static func isPromptID(_ id: String) -> Bool {
        id.hasPrefix("cursor-wait:") || id.hasPrefix("claude-wait:") || id.hasPrefix("tp:")
    }

    /// Encodes a prompt target ID with a prefix so expired prompts never fall through to /api/approvals.
    static func promptTargetID(for it: NeedsYouItem) -> String {
        if let pk = it.promptKey, !pk.isEmpty {
            if isPromptID(pk) { return pk }
            return it.key.hasPrefix("tp:") ? "\(it.key)#\(pk)" : "tp:\(it.key)#\(pk)"
        }
        return isPromptID(it.key) ? it.key : "tp:\(it.key)"
    }

    private static func matches(_ w: Waiting, target t: String) -> Bool {
        if w.id == t { return true }
        if let pk = w.promptKey, !pk.isEmpty {
            if pk == t { return true }
            if let k = w.itemKey, !k.isEmpty, "\(k)#\(pk)" == t { return true }
        }
        return false
    }

    /// Waiting approvals and answerable prompts, oldest first, plus the daemon's Needs you count.
    static func waiting() async throws -> (items: [Waiting], count: Int) {
        do {
            let r = try await APIClient.shared.needsYou()
            let items: [Waiting] = (r.items ?? []).compactMap { it -> Waiting? in
                if it.kind == "approval", let a = it.approval {
                    return Waiting(id: a.id, kind: "approval", title: it.title ?? title(a), at: it.at, approval: a)
                }
                if it.kind == "prompt", it.answerable, let sid = it.sessionId, !sid.isEmpty {
                    return Waiting(
                        id: promptTargetID(for: it),
                        kind: "prompt",
                        title: it.displayTitle,
                        at: it.at,
                        approval: nil,
                        sessionId: sid,
                        promptKey: it.promptKey,
                        itemKey: it.key,
                        hasMenu: !(it.menu?.options.isEmpty ?? true)
                    )
                }
                return nil
            }
            return (items.sorted { $0.at < $1.at }, r.count ?? (r.items ?? []).count)
        } catch {
            // An older daemon has no /api/needs-you: fall back to the hook approvals list.
            let p = try await APIClient.shared.approvals().pending ?? []
            let items = p.filter(\.isPending).map { Waiting(id: $0.id, kind: "approval", title: title($0), at: $0.createdAt, approval: $0) }
            return (items.sorted { $0.at < $1.at }, items.count)
        }
    }

    private static func title(_ a: Approval) -> String {
        let s = a.summary.isEmpty ? a.toolName : a.summary
        return s.isEmpty ? ((a.cwd as NSString).lastPathComponent) : s
    }

    private static func requiresApp(_ a: Approval) -> Bool {
        a.highRisk || a.kind == "question" || a.kind == "plan" || !(a.options ?? []).isEmpty
    }

    /// Answers `id`, or the oldest waiting approval or prompt when nil. Returns a short result line.
    static func answer(id: String?, allow: Bool) async -> String {
        guard Config.authHeader != nil else { return "No server login. Open Agent Monitor and sign in." }
        do {
            var target = id
            var match: Waiting?
            let list = try await waiting().items
            if let t = target {
                match = list.first(where: { matches($0, target: t) })
            } else {
                guard let first = list.first else { return "Nothing is waiting for you." }
                target = first.id
                match = first
            }
            guard let targetID = target else { return "Nothing is waiting for you." }
            let name = match?.title ?? ""
            if let m = match, m.kind == "prompt" {
                if allow && m.hasMenu {
                    return "Choice: open Agent Monitor to review and answer."
                }
                guard let sid = m.sessionId, !sid.isEmpty else {
                    return "Open Agent Monitor to review and answer this prompt."
                }
                do {
                    try await APIClient.shared.answerPrompt(sid, yes: allow, key: m.promptKey)
                } catch let e as APIError where e.status == 409 || e.status == 404 {
                    await refresh(answered: targetID)
                    return "That prompt is no longer waiting."
                }
                await refresh(answered: targetID)
                let verb = allow ? "Approved" : "Denied"
                return name.isEmpty ? "\(verb)." : "\(verb): \(name)"
            }
            if match == nil, isPromptID(targetID) {
                await refresh(answered: targetID)
                return "That prompt is no longer waiting."
            }
            let approval = match?.approval
            if allow, let a = approval, requiresApp(a) {
                let what = a.highRisk ? "High-risk request" : a.kind == "question" ? "Question" : a.kind == "plan" ? "Plan" : "Choice"
                return "\(what): open Agent Monitor to review and answer."
            }
            if allow, approval == nil {
                return "Open Agent Monitor to review and answer this request."
            }
            _ = try await APIClient.shared.decide(targetID, allow ? .allow() : .deny())
            await refresh(answered: targetID)
            let verb = allow ? "Approved" : "Denied"
            return name.isEmpty ? "\(verb)." : "\(verb): \(name)"
        } catch {
            return "Could not answer: \(error.localizedDescription)"
        }
    }

    /// Resumes a stopped Cursor session, or the oldest resumable stopped session when nil.
    static func resume(sessionID: String?) async -> String {
        guard Config.authHeader != nil else { return "No server login. Open Agent Monitor and sign in." }
        do {
            var sid = (sessionID ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            var title = ""
            var promptKey: String?
            if sid.isEmpty {
                let r = try await APIClient.shared.needsYou()
                let match = (r.items ?? [])
                    .filter { $0.kind == "error" && $0.answerable && $0.promptKey?.hasPrefix("cursor-resume:") == true }
                    .min { $0.at < $1.at }
                guard let m = match, let id = m.sessionId ?? m.threadId, !id.isEmpty else {
                    return "No stopped session can be resumed."
                }
                sid = id
                title = m.displayTitle
                promptKey = m.promptKey
            }
            do {
                let already = try await APIClient.shared.cursorResume(sid, key: promptKey)
                await refresh(resumed: sid)
                if already { return title.isEmpty ? "Already running in Cursor." : "Already running: \(title)" }
                return title.isEmpty ? "Resumed in Cursor." : "Resumed: \(title)"
            } catch let e as APIError where e.status == 409 {
                await refresh(resumed: sid)
                return "That stopped session is already resolved."
            }
        } catch {
            return "Could not resume: \(error.localizedDescription)"
        }
    }

    /// Stops an active run, or the newest running local thread when targetID is nil.
    static func stop(targetID: String?, isDriven: Bool) async -> String {
        guard Config.authHeader != nil else { return "No server login. Open Agent Monitor and sign in." }
        do {
            var id = (targetID ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            var driven = isDriven
            var title = ""
            if id.isEmpty {
                let list = try await APIClient.shared.threadsCompact().threads ?? []
                guard let running = list.first(where: { $0.machine == nil && $0.state == .running }) else {
                    return "No active run to stop."
                }
                driven = running.isDriven
                id = driven ? ((running.drivenId?.isEmpty == false ? running.drivenId! : nil) ?? running.id) : (running.latestSession ?? "")
                title = running.name
                guard !id.isEmpty else { return "No active run to stop." }
            }
            if driven || id.hasPrefix("ot_") {
                try await APIClient.shared.drivenInterrupt(id, cascade: true)
            } else {
                // Route stop by server capabilities so Cursor CLI and Claude Desktop do not misroute by prefix.
                let cap = try? await APIClient.shared.threadCapabilities(id)
                switch cap?.kind {
                case "driven":
                    let tid = (cap?.threadId?.isEmpty == false ? cap?.threadId : nil) ?? id
                    try await APIClient.shared.drivenInterrupt(tid, cascade: true)
                case "cursor-desktop":
                    let raw = id.hasPrefix("cursor:") ? String(id.dropFirst("cursor:".count)) : id
                    try await APIClient.shared.cursorStop(raw)
                case "claude-desktop":
                    try await APIClient.shared.claudeDeskStop(id)
                case "watched-cli", "cursor-cli":
                    try await APIClient.shared.cancel(id)
                default:
                    if id.hasPrefix("claude:local_") || id.hasPrefix("claude-desk:") {
                        try await APIClient.shared.claudeDeskStop(id)
                    } else {
                        try await APIClient.shared.cancel(id)
                    }
                }
            }
            await refresh(stoppedTarget: id)
            return title.isEmpty ? "Stop sent." : "Stopped: \(title)"
        } catch {
            return "Could not stop: \(error.localizedDescription)"
        }
    }

    /// Drops the answered approval from the widget snapshot, then reloads the widget timelines.
    private static func refresh(answered id: String) async {
        if let d = GlanceStore.read(), var snap = try? JSONDecoder().decode(GlanceSnapshot.self, from: d), snap.state.approvalId == id {
            snap.state.waiting = max(0, snap.state.waiting - 1)
            snap.state.approvalId = nil
            snap.state.approvalTitle = nil
            snap.at = Date()
            if let out = try? JSONEncoder().encode(snap) { GlanceStore.write(out) }
        }
        WidgetCenter.shared.reloadAllTimelines()
    }

    private static func refresh(resumed sid: String) async {
        if let d = GlanceStore.read(), var snap = try? JSONDecoder().decode(GlanceSnapshot.self, from: d), snap.state.stoppedSessionId == sid {
            let next = max(0, (snap.state.stopped ?? 1) - 1)
            snap.state.stopped = next > 0 ? next : nil
            snap.state.stoppedSessionId = nil
            snap.state.stoppedTitle = nil
            snap.at = Date()
            if let out = try? JSONEncoder().encode(snap) { GlanceStore.write(out) }
        }
        WidgetCenter.shared.reloadAllTimelines()
    }

    private static func refresh(stoppedTarget id: String) async {
        if let d = GlanceStore.read(), var snap = try? JSONDecoder().decode(GlanceSnapshot.self, from: d), snap.state.activeTargetId == id {
            snap.state.working = max(0, snap.state.working - 1)
            snap.state.activeTargetId = nil
            snap.state.activeIsDriven = nil
            snap.state.liveStep = nil
            snap.at = Date()
            if let out = try? JSONEncoder().encode(snap) { GlanceStore.write(out) }
        }
        WidgetCenter.shared.reloadAllTimelines()
    }
}

/// Set by OpenNeedsYouIntent; the app opens Needs you when it sees this.
enum IntentRoute {
    static let didSet = Notification.Name("am.intent.openNeedsYou")
    private static var pending = false
    static func request() { pending = true; NotificationCenter.default.post(name: didSet, object: nil) }
    static func consume() -> Bool { defer { pending = false }; return pending }
}

struct ApproveNextIntent: AppIntent {
    static var title: LocalizedStringResource = "Approve next"
    static var description = IntentDescription("Approves the oldest approval that waits in Needs you.")
    static var openAppWhenRun = false

    func perform() async throws -> some IntentResult & ProvidesDialog & ReturnsValue<String> {
        let msg = await AnswerCore.answer(id: nil, allow: true)
        return .result(value: msg, dialog: IntentDialog(stringLiteral: msg))
    }
}

struct DenyNextIntent: AppIntent {
    static var title: LocalizedStringResource = "Deny next"
    static var description = IntentDescription("Denies the oldest approval that waits in Needs you.")
    static var openAppWhenRun = false

    func perform() async throws -> some IntentResult & ProvidesDialog & ReturnsValue<String> {
        let msg = await AnswerCore.answer(id: nil, allow: false)
        return .result(value: msg, dialog: IntentDialog(stringLiteral: msg))
    }
}

struct NeedsYouCountIntent: AppIntent {
    static var title: LocalizedStringResource = "Needs you count"
    static var description = IntentDescription("Tells how many requests wait for you.")
    static var openAppWhenRun = false

    func perform() async throws -> some IntentResult & ProvidesDialog & ReturnsValue<Int> {
        guard Config.authHeader != nil else {
            return .result(value: 0, dialog: "No server login. Open Agent Monitor and sign in.")
        }
        do {
            let n = try await AnswerCore.waiting().count
            let text = n == 0 ? "Nothing is waiting for you." : (n == 1 ? "1 request waits for you." : "\(n) requests wait for you.")
            return .result(value: n, dialog: IntentDialog(stringLiteral: text))
        } catch {
            return .result(value: 0, dialog: IntentDialog(stringLiteral: "Could not read Needs you: \(error.localizedDescription)"))
        }
    }
}

struct OpenNeedsYouIntent: AppIntent {
    static var title: LocalizedStringResource = "Open Needs you"
    static var description = IntentDescription("Opens Agent Monitor on Needs you.")
    static var openAppWhenRun = true

    @MainActor func perform() async throws -> some IntentResult {
        IntentRoute.request()
        return .result()
    }
}

struct ResumeStoppedIntent: AppIntent {
    static var title: LocalizedStringResource = "Resume stopped session"
    static var description = IntentDescription("Resumes the oldest stopped Cursor session that can continue.")
    static var openAppWhenRun = false

    func perform() async throws -> some IntentResult & ProvidesDialog & ReturnsValue<String> {
        let msg = await AnswerCore.resume(sessionID: nil)
        return .result(value: msg, dialog: IntentDialog(stringLiteral: msg))
    }
}

struct StopActiveRunIntent: AppIntent {
    static var title: LocalizedStringResource = "Stop active run"
    static var description = IntentDescription("Stops the newest running agent turn on your Mac.")
    static var openAppWhenRun = false

    func perform() async throws -> some IntentResult & ProvidesDialog & ReturnsValue<String> {
        let msg = await AnswerCore.stop(targetID: nil, isDriven: false)
        return .result(value: msg, dialog: IntentDialog(stringLiteral: msg))
    }
}

struct AgentMonitorShortcuts: AppShortcutsProvider {
    static var appShortcuts: [AppShortcut] {
        AppShortcut(intent: ApproveNextIntent(), phrases: ["Approve next in \(.applicationName)", "Approve the next agent in \(.applicationName)"],
                    shortTitle: "Approve next", systemImageName: "checkmark.circle")
        AppShortcut(intent: DenyNextIntent(), phrases: ["Deny next in \(.applicationName)", "Deny the next agent in \(.applicationName)"],
                    shortTitle: "Deny next", systemImageName: "xmark.circle")
        AppShortcut(intent: ResumeStoppedIntent(), phrases: ["Resume stopped agent in \(.applicationName)", "Resume stopped session in \(.applicationName)"],
                    shortTitle: "Resume stopped", systemImageName: "play.circle")
        AppShortcut(intent: StopActiveRunIntent(), phrases: ["Stop active agent in \(.applicationName)", "Stop current run in \(.applicationName)"],
                    shortTitle: "Stop active run", systemImageName: "stop.circle")
        AppShortcut(intent: NeedsYouCountIntent(), phrases: ["How many need me in \(.applicationName)", "Needs you count in \(.applicationName)"],
                    shortTitle: "Needs you count", systemImageName: "number.circle")
        AppShortcut(intent: OpenNeedsYouIntent(), phrases: ["Open Needs you in \(.applicationName)", "Show what needs me in \(.applicationName)"],
                    shortTitle: "Open Needs you", systemImageName: "bell.badge")
    }
}
