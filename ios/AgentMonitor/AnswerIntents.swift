import AppIntents
import Foundation
import WidgetKit

/// Reads and answers approvals with the same APIClient and Config (server, token) the app uses. Never logs the token.
enum AnswerCore {
    struct Waiting { var id: String; var title: String; var at: Int64; var approval: Approval }

    /// Waiting approvals, oldest first, plus the daemon's Needs you count.
    static func waiting() async throws -> (items: [Waiting], count: Int) {
        do {
            let r = try await APIClient.shared.needsYou()
            let items = (r.items ?? []).filter { $0.kind == "approval" && $0.approval != nil }.map(waiting)
            return (items.sorted { $0.at < $1.at }, r.count ?? (r.items ?? []).count)
        } catch {
            // An older daemon has no /api/needs-you: fall back to the hook approvals list.
            let p = try await APIClient.shared.approvals().pending ?? []
            let items = p.filter(\.isPending).map { Waiting(id: $0.id, title: title($0), at: $0.createdAt, approval: $0) }
            return (items.sorted { $0.at < $1.at }, items.count)
        }
    }

    private static func waiting(_ it: NeedsYouItem) -> Waiting {
        let a = it.approval!
        return Waiting(id: a.id, title: it.title ?? title(a), at: it.at, approval: a)
    }

    private static func title(_ a: Approval) -> String {
        let s = a.summary.isEmpty ? a.toolName : a.summary
        return s.isEmpty ? ((a.cwd as NSString).lastPathComponent) : s
    }

    private static func requiresApp(_ a: Approval) -> Bool {
        a.highRisk || a.kind == "question" || a.kind == "plan" || !(a.options ?? []).isEmpty
    }

    /// Answers `id`, or the oldest waiting approval when nil. Returns a short result line.
    static func answer(id: String?, allow: Bool) async -> String {
        guard Config.authHeader != nil else { return "No server login. Open Agent Monitor and sign in." }
        do {
            var target = id
            var name = ""
            var approval: Approval?
            let list = try await waiting().items
            if let t = target {
                if let match = list.first(where: { $0.id == t }) {
                    name = match.title
                    approval = match.approval
                }
            } else {
                guard let first = list.first else { return "Nothing is waiting for you." }
                target = first.id
                name = first.title
                approval = first.approval
            }
            if allow, let a = approval, requiresApp(a) {
                let what = a.highRisk ? "High-risk request" : a.kind == "question" ? "Question" : a.kind == "plan" ? "Plan" : "Choice"
                return "\(what): open Agent Monitor to review and answer."
            }
            if allow, approval == nil {
                return "Open Agent Monitor to review and answer this request."
            }
            _ = try await APIClient.shared.decide(target!, allow ? .allow() : .deny())
            await refresh(answered: target!)
            let verb = allow ? "Approved" : "Denied"
            return name.isEmpty ? "\(verb)." : "\(verb): \(name)"
        } catch {
            return "Could not answer: \(error.localizedDescription)"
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

struct AgentMonitorShortcuts: AppShortcutsProvider {
    static var appShortcuts: [AppShortcut] {
        AppShortcut(intent: ApproveNextIntent(), phrases: ["Approve next in \(.applicationName)", "Approve the next agent in \(.applicationName)"],
                    shortTitle: "Approve next", systemImageName: "checkmark.circle")
        AppShortcut(intent: DenyNextIntent(), phrases: ["Deny next in \(.applicationName)", "Deny the next agent in \(.applicationName)"],
                    shortTitle: "Deny next", systemImageName: "xmark.circle")
        AppShortcut(intent: NeedsYouCountIntent(), phrases: ["How many need me in \(.applicationName)", "Needs you count in \(.applicationName)"],
                    shortTitle: "Needs you count", systemImageName: "number.circle")
        AppShortcut(intent: OpenNeedsYouIntent(), phrases: ["Open Needs you in \(.applicationName)", "Show what needs me in \(.applicationName)"],
                    shortTitle: "Open Needs you", systemImageName: "bell.badge")
    }
}
