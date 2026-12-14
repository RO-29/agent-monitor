import ActivityKit
import Security
import SwiftUI
import WidgetKit

// The same type as in the app; ActivityKit matches it by name.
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

private let needColor = Color(red: 0.96, green: 0.65, blue: 0.24)
private let runColor = Color(red: 0.22, green: 0.74, blue: 0.97)
private let errColor = Color(red: 0.95, green: 0.34, blue: 0.36)

private func agentSymbol(_ agent: String?) -> String {
    let raw = (agent ?? "").lowercased()
    if raw.contains("claude") { return "sparkle" }
    if raw.contains("codex") { return "terminal" }
    if raw.contains("cursor") { return "cursorarrow.rays" }
    return "cpu"
}

struct GlanceEntry: TimelineEntry {
    let date: Date
    let state: AgentsActivity.ContentState
    let updated: Date?
}

struct GlanceProvider: TimelineProvider {
    func placeholder(in context: Context) -> GlanceEntry {
        GlanceEntry(
            date: .now,
            state: .init(working: 2, waiting: 1, oldestName: "api-server", oldestSince: .now.addingTimeInterval(-240),
                         liveStep: "Running tests", activeAgent: "claude"),
            updated: .now
        )
    }
    func getSnapshot(in context: Context, completion: @escaping (GlanceEntry) -> Void) { completion(read()) }
    func getTimeline(in context: Context, completion: @escaping (Timeline<GlanceEntry>) -> Void) {
        completion(Timeline(entries: [read()], policy: .after(.now.addingTimeInterval(15 * 60))))
    }
    private func read() -> GlanceEntry {
        let snap = GlanceStore.read().flatMap { try? JSONDecoder().decode(GlanceSnapshot.self, from: $0) }
        return GlanceEntry(date: .now, state: snap?.state ?? .init(working: 0, waiting: 0, oldestName: "", oldestSince: nil), updated: snap?.at)
    }
}

struct GlanceView: View {
    let e: GlanceEntry
    @Environment(\.widgetFamily) private var family

    private var stoppedCount: Int { e.state.stopped ?? 0 }

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 12) {
                count(e.state.waiting, "wait", needColor)
                count(e.state.working, "work", runColor)
                if stoppedCount > 0 { count(stoppedCount, "stop", errColor) }
            }
            detailContent
            Spacer(minLength: 0)
            if let u = e.updated {
                (Text("Updated ") + Text(u, style: .relative) + Text(" ago"))
                    .font(.caption2).foregroundStyle(.tertiary).lineLimit(1)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .widgetURL(URL(string: "agentmonitor://approvals"))
    }

    @ViewBuilder private var detailContent: some View {
        let compact = family == .systemSmall
        if e.state.waiting > 0, let id = e.state.approvalId {
            Text(e.state.approvalTitle ?? e.state.oldestName).font(.caption.weight(.semibold)).lineLimit(1)
            answerButtons(id, compact: compact)
        } else if stoppedCount > 0, let sid = e.state.stoppedSessionId {
            Text(e.state.stoppedTitle ?? "Stopped session").font(.caption.weight(.semibold)).foregroundStyle(errColor).lineLimit(1)
            resumeButton(sid, compact: compact)
        } else if e.state.waiting > 0, !e.state.oldestName.isEmpty {
            VStack(alignment: .leading, spacing: 1) {
                Text(e.state.oldestName).font(.caption.weight(.semibold)).lineLimit(1)
                if let t = e.state.oldestSince { Text(t, style: .relative).font(.caption2).foregroundStyle(.secondary) }
            }
        } else if e.state.working > 0 {
            HStack(spacing: 5) {
                Image(systemName: agentSymbol(e.state.activeAgent)).font(.caption2).foregroundStyle(runColor)
                Text(e.state.liveStep ?? "Working").font(.caption.weight(.medium)).lineLimit(1)
            }
            if let tid = e.state.activeTargetId {
                stopButton(tid, isDriven: e.state.activeIsDriven ?? false, compact: compact)
            }
        } else {
            Text("All agents idle").font(.caption).foregroundStyle(.secondary)
        }
    }

    private func count(_ n: Int, _ label: String, _ c: Color) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            Text("\(n)").font(.system(size: 28, weight: .bold, design: .rounded)).foregroundStyle(n > 0 ? c : .secondary)
            Text(label).font(.caption2.weight(.medium)).foregroundStyle(.secondary)
        }
    }
}

struct AgentsWidget: Widget {
    var body: some WidgetConfiguration {
        StaticConfiguration(kind: "AgentsWidget", provider: GlanceProvider()) { e in
            GlanceView(e: e).containerBackground(.fill.tertiary, for: .widget)
        }
        .configurationDisplayName("Agents")
        .description("How many agents wait, work, or stopped.")
        .supportedFamilies([.systemSmall, .systemMedium])
    }
}

struct AgentsLiveActivity: Widget {
    var body: some WidgetConfiguration {
        ActivityConfiguration(for: AgentsActivity.self) { ctx in
            lockScreenView(ctx.state)
                .padding(14)
                .widgetURL(URL(string: "agentmonitor://approvals"))
        } dynamicIsland: { ctx in
            let stopped = ctx.state.stopped ?? 0
            return DynamicIsland {
                DynamicIslandExpandedRegion(.leading) {
                    if ctx.state.waiting > 0 || stopped == 0 {
                        label(ctx.state.waiting, "waiting", needColor)
                    } else {
                        label(stopped, "stopped", errColor)
                    }
                }
                DynamicIslandExpandedRegion(.trailing) {
                    HStack(spacing: 5) {
                        if ctx.state.working > 0 {
                            Image(systemName: agentSymbol(ctx.state.activeAgent))
                                .font(.caption).foregroundStyle(runColor)
                        }
                        label(ctx.state.working, "working", runColor)
                    }
                }
                DynamicIslandExpandedRegion(.bottom) {
                    VStack(alignment: .leading, spacing: 6) {
                        islandActionRow(ctx.state)
                        bgRow(ctx.state)
                    }
                }
            } compactLeading: {
                if ctx.state.waiting > 0 {
                    Text("\(ctx.state.waiting)").foregroundStyle(needColor).bold()
                } else if stopped > 0 {
                    Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(errColor)
                } else {
                    Image(systemName: agentSymbol(ctx.state.activeAgent)).foregroundStyle(runColor)
                }
            } compactTrailing: {
                if stopped > 0 && ctx.state.waiting > 0 {
                    Text("\(stopped)").foregroundStyle(errColor).bold()
                } else {
                    Text("\(ctx.state.working)").foregroundStyle(runColor).bold()
                }
            } minimal: {
                if ctx.state.waiting > 0 {
                    Text("\(ctx.state.waiting)").foregroundStyle(needColor).bold()
                } else if stopped > 0 {
                    Text("\(stopped)").foregroundStyle(errColor).bold()
                } else {
                    Text("\(ctx.state.working)").foregroundStyle(runColor).bold()
                }
            }
            .widgetURL(URL(string: "agentmonitor://approvals"))
        }
    }

    @ViewBuilder private func lockScreenView(_ s: AgentsActivity.ContentState) -> some View {
        let stopped = s.stopped ?? 0
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 14) {
                label(s.waiting, "waiting", needColor)
                label(s.working, "working", runColor)
                if stopped > 0 { label(stopped, "stopped", errColor) }
                Spacer()
                if s.waiting > 0, let t = s.oldestSince {
                    VStack(alignment: .trailing, spacing: 1) {
                        Text(s.oldestName).font(.caption.weight(.semibold)).lineLimit(1)
                        Text(t, style: .relative).font(.caption2).foregroundStyle(.secondary)
                    }
                } else if s.working > 0 {
                    Image(systemName: agentSymbol(s.activeAgent)).font(.subheadline).foregroundStyle(runColor)
                }
            }
            if s.waiting > 0, let id = s.approvalId {
                HStack(spacing: 8) {
                    Text(s.approvalTitle ?? s.oldestName).font(.caption).lineLimit(1)
                    Spacer(minLength: 4)
                    answerButtons(id, compact: false)
                }
            } else if stopped > 0, let sid = s.stoppedSessionId {
                HStack(spacing: 8) {
                    Text(s.stoppedTitle ?? "Stopped session").font(.caption.weight(.medium)).foregroundStyle(errColor).lineLimit(1)
                    Spacer(minLength: 4)
                    resumeButton(sid, compact: false)
                }
            } else if s.working > 0 {
                HStack(spacing: 8) {
                    Image(systemName: agentSymbol(s.activeAgent)).font(.caption).foregroundStyle(runColor)
                    Text(s.liveStep ?? "Working").font(.caption).foregroundStyle(.secondary).lineLimit(1)
                    Spacer(minLength: 4)
                    if let tid = s.activeTargetId {
                        stopButton(tid, isDriven: s.activeIsDriven ?? false, compact: false)
                    }
                }
            }
            bgRow(s)
        }
    }

    @ViewBuilder private func islandActionRow(_ s: AgentsActivity.ContentState) -> some View {
        let stopped = s.stopped ?? 0
        if s.waiting > 0, let id = s.approvalId {
            HStack(spacing: 8) {
                Text(s.approvalTitle ?? s.oldestName).font(.caption).lineLimit(1)
                Spacer(minLength: 4)
                answerButtons(id, compact: true)
            }
        } else if stopped > 0, let sid = s.stoppedSessionId {
            HStack(spacing: 8) {
                Text(s.stoppedTitle ?? "Stopped session").font(.caption.weight(.medium)).foregroundStyle(errColor).lineLimit(1)
                Spacer(minLength: 4)
                resumeButton(sid, compact: false)
            }
        } else if s.waiting > 0 {
            Text(s.oldestName).font(.caption).lineLimit(1)
        } else if s.working > 0 {
            HStack(spacing: 6) {
                Image(systemName: agentSymbol(s.activeAgent)).font(.caption).foregroundStyle(runColor)
                Text(s.liveStep ?? "Working").font(.caption).foregroundStyle(.secondary).lineLimit(1)
                Spacer(minLength: 4)
                if let tid = s.activeTargetId {
                    stopButton(tid, isDriven: s.activeIsDriven ?? false, compact: true)
                }
            }
        }
    }

    private func label(_ n: Int, _ s: String, _ c: Color) -> some View {
        HStack(spacing: 5) {
            Text("\(n)").font(.title3.weight(.bold)).foregroundStyle(n > 0 ? c : .secondary)
            Text(s).font(.caption).foregroundStyle(.secondary)
        }
    }
}

@main
struct AgentsWidgetBundle: WidgetBundle {
    var body: some Widget {
        AgentsWidget()
        AgentsLiveActivity()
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

/// "2 in background · Build all · 4:12": the longest running task, with a live timer.
@ViewBuilder private func bgRow(_ s: AgentsActivity.ContentState) -> some View {
    if let n = s.background, n > 0 {
        HStack(spacing: 6) {
            Image(systemName: "gearshape.2").foregroundStyle(runColor)
            Text(n == 1 ? "1 in background" : "\(n) in background").font(.caption.weight(.semibold))
            if let name = s.bgName { Text(name).font(.caption).foregroundStyle(.secondary).lineLimit(1) }
            Spacer(minLength: 4)
            if let t = s.bgSince { Text(t, style: .timer).font(.caption.monospacedDigit()).foregroundStyle(.secondary).multilineTextAlignment(.trailing).frame(maxWidth: 64) }
        }
    }
}

/// Approve and Deny for one approval; the intent runs in the app process and refreshes the timelines.
@ViewBuilder private func answerButtons(_ id: String, compact: Bool) -> some View {
    HStack(spacing: 6) {
        Button(intent: AnswerApprovalIntent(approvalID: id, allow: true)) {
            if compact { Image(systemName: "checkmark") } else { Label("Approve", systemImage: "checkmark") }
        }.tint(.green)
        Button(intent: AnswerApprovalIntent(approvalID: id, allow: false)) {
            if compact { Image(systemName: "xmark") } else { Label("Deny", systemImage: "xmark") }
        }.tint(.red)
    }
    .buttonStyle(.borderedProminent)
    .controlSize(.mini)
    .font(.caption2.weight(.semibold))
}

@ViewBuilder private func resumeButton(_ sessionID: String, compact: Bool) -> some View {
    Button(intent: ResumeSessionIntent(sessionID: sessionID)) {
        if compact { Image(systemName: "play.fill") } else { Label("Resume", systemImage: "play.fill") }
    }
    .tint(.green)
    .buttonStyle(.borderedProminent)
    .controlSize(.mini)
    .font(.caption2.weight(.semibold))
}

@ViewBuilder private func stopButton(_ targetID: String, isDriven: Bool, compact: Bool) -> some View {
    Button(intent: StopRunIntent(targetID: targetID, isDriven: isDriven)) {
        if compact { Image(systemName: "stop.fill") } else { Label("Stop", systemImage: "stop.fill") }
    }
    .tint(.red)
    .buttonStyle(.borderedProminent)
    .controlSize(.mini)
    .font(.caption2.weight(.semibold))
}
