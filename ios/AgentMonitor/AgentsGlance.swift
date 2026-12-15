import ActivityKit
import Foundation
import Security
import WidgetKit

/// The Live Activity's data; AgentMonitorWidgets has the same type, and ActivityKit matches it by name.
struct AgentsActivity: ActivityAttributes {
    struct ContentState: Codable, Hashable {
        var working: Int
        var waiting: Int
        var oldestName: String
        var oldestSince: Date?
        var background: Int?
        var bgName: String?
        var bgSince: Date?
        var approvalId: String? = nil
        var approvalTitle: String? = nil
        var stopped: Int? = nil
        var stoppedSessionId: String? = nil
        var stoppedTitle: String? = nil
        var liveStep: String? = nil
        var activeAgent: String? = nil
        var activeTargetId: String? = nil
        var activeIsDriven: Bool? = nil
    }
    var machine: String
}

/// Counts for the home screen widget and the Live Activity, written while the app runs.
enum AgentsGlance {
    static let liveKey = "liveActivityOn"
    private static var last: AgentsActivity.ContentState?
    private static var lastWrite = Date.distantPast

    static func publish(_ s: AgentsActivity.ContentState) {
        // Write on a change, and once a minute so the widget can tell an old count from a fresh one.
        if s != last || Date().timeIntervalSince(lastWrite) > 60, let data = try? JSONEncoder().encode(GlanceSnapshot(state: s, at: Date())) {
            GlanceStore.write(data)
            if s != last { WidgetCenter.shared.reloadAllTimelines() }
            last = s
            lastWrite = Date()
        }
        Task { await live(s) }
    }

    /// One Live Activity while any agent works, waits, stopped, or runs a background task.
    @MainActor static func live(_ s: AgentsActivity.ContentState) async {
        let on = UserDefaults.standard.object(forKey: liveKey) as? Bool ?? true
        let current = Activity<AgentsActivity>.activities
        let content = ActivityContent(state: s, staleDate: Date().addingTimeInterval(15 * 60))
        if !on || (s.working == 0 && s.waiting == 0 && (s.background ?? 0) == 0 && (s.stopped ?? 0) == 0) {
            for a in current { await a.end(content, dismissalPolicy: .immediate) }
            return
        }
        if let a = current.first {
            if a.content.state != s { await a.update(content) }
            return
        }
        guard ActivityAuthorizationInfo().areActivitiesEnabled else { return }
        _ = try? Activity.request(attributes: AgentsActivity(machine: "agent-monitor"), content: content)
    }
}

extension AppStore {
    func glance() -> AgentsActivity.ContentState {
        let workingList = threads(in: .working)
        let oldest = needsYouItems.min { $0.at < $1.at }
        let name = oldest.map { $0.title ?? (($0.cwd ?? "") as NSString).lastPathComponent } ?? ""
        let bg = sessionsByID.values.filter { $0.state != .completed && $0.state != .abandoned }.flatMap { $0.bgRunning ?? [] }
        let firstApproval = needsYouItems
            .filter { ($0.kind == "approval" && $0.approval != nil) || ($0.kind == "prompt" && $0.answerable && !($0.sessionId ?? "").isEmpty) }
            .min { $0.at < $1.at }
        let firstApprovalID: String? = firstApproval.flatMap { it in
            if it.kind == "approval" { return it.approval?.id }
            return AnswerCore.promptTargetID(for: it)
        }
        let firstApprovalTitle: String? = firstApproval.map { it in
            if let t = it.title, !t.isEmpty { return t }
            if let s = it.approval?.summary, !s.isEmpty { return s }
            if let m = it.message, !m.isEmpty {
                let first = m.split(separator: "\n").first.map(String.init) ?? m
                let trimmed = first.trimmingCharacters(in: .whitespacesAndNewlines)
                if !trimmed.isEmpty { return trimmed }
            }
            return name
        }
        let stoppedAll = needsYouItems.filter { $0.kind == "error" }
        let resumable = stoppedAll
            .filter { $0.answerable && $0.promptKey?.hasPrefix("cursor-resume:") == true }
            .min { $0.at < $1.at }
        let firstStopped = resumable ?? stoppedAll.min { $0.at < $1.at }
        let longest = bg.min { $0.startedAt < $1.startedAt }
        let active = workingList.first { $0.machine == nil } ?? workingList.first
        let activeTarget: String? = active.flatMap { t in
            guard t.machine == nil else { return nil }
            if t.isDriven { return (t.drivenId?.isEmpty == false ? t.drivenId : nil) ?? t.id }
            return t.latestSession
        }
        let step = active.map { ($0.liveActivity?.isEmpty == false ? $0.liveActivity! : $0.name) }
        return .init(
            working: workingList.count,
            waiting: max(needsYouThreadCount, firstApprovalID == nil ? 0 : 1),
            oldestName: name,
            oldestSince: oldest.map { Date(timeIntervalSince1970: TimeInterval($0.at) / 1000) },
            background: bg.isEmpty ? nil : bg.count,
            bgName: longest.map { $0.label.isEmpty ? $0.tool : $0.label },
            bgSince: longest.map { Date(timeIntervalSince1970: TimeInterval($0.startedAt) / 1000) },
            approvalId: firstApprovalID,
            approvalTitle: firstApprovalTitle,
            stopped: stoppedAll.isEmpty ? nil : stoppedAll.count,
            stoppedSessionId: resumable.flatMap { $0.sessionId ?? $0.threadId },
            stoppedTitle: firstStopped?.displayTitle,
            liveStep: step,
            activeAgent: active?.agent,
            activeTargetId: activeTarget,
            activeIsDriven: active?.machine == nil ? active?.isDriven : nil
        )
    }
}

/// A small Keychain item both the app and the widget can read: free Apple accounts have no App Groups.
enum GlanceStore {
    private static var group: String? { Bundle.main.object(forInfoDictionaryKey: "AMKeychainGroup") as? String }
    private static func base() -> [String: Any] {
        var q: [String: Any] = [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: "agent-monitor.glance", kSecAttrAccount as String: "glance"]
        if let g = group, !g.hasPrefix("$"), !g.hasPrefix(".") { q[kSecAttrAccessGroup as String] = g }
        return q
    }
    static func read() -> Data? {
        var q = base()
        q[kSecReturnData as String] = true
        var out: AnyObject?
        return SecItemCopyMatching(q as CFDictionary, &out) == errSecSuccess ? out as? Data : nil
    }
    static func write(_ data: Data) {
        let attrs: [String: Any] = [kSecValueData as String: data, kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlock]
        if SecItemUpdate(base() as CFDictionary, attrs as CFDictionary) == errSecItemNotFound {
            SecItemAdd(base().merging(attrs) { $1 } as CFDictionary, nil)
        }
    }
}

/// What the widget shows: the counts and when the app wrote them.
struct GlanceSnapshot: Codable {
    var state: AgentsActivity.ContentState
    var at: Date
}
