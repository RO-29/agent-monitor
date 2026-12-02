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
    }
    var machine: String
}

private let needColor = Color(red: 0.94, green: 0.68, blue: 0.29)
private let runColor = Color(red: 0.30, green: 0.76, blue: 0.85)

struct GlanceEntry: TimelineEntry {
    let date: Date
    let state: AgentsActivity.ContentState
    let updated: Date?
}

struct GlanceProvider: TimelineProvider {
    func placeholder(in context: Context) -> GlanceEntry {
        GlanceEntry(date: .now, state: .init(working: 2, waiting: 1, oldestName: "api-server", oldestSince: .now.addingTimeInterval(-240)), updated: .now)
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

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 14) {
                count(e.state.waiting, "wait", needColor)
                count(e.state.working, "work", runColor)
            }
            if e.state.waiting > 0, let id = e.state.approvalId {
                Text(e.state.approvalTitle ?? e.state.oldestName).font(.caption.weight(.semibold)).lineLimit(1)
                answerButtons(id, compact: family == .systemSmall)
            } else if e.state.waiting > 0, !e.state.oldestName.isEmpty {
                VStack(alignment: .leading, spacing: 1) {
                    Text(e.state.oldestName).font(.caption.weight(.semibold)).lineLimit(1)
                    if let t = e.state.oldestSince { Text(t, style: .relative).font(.caption2).foregroundStyle(.secondary) }
                }
            } else if e.state.working == 0 {
                Text("All agents idle").font(.caption).foregroundStyle(.secondary)
            }
            Spacer(minLength: 0)
            if let u = e.updated {
                (Text("Updated ") + Text(u, style: .relative) + Text(" ago")).font(.caption2).foregroundStyle(.tertiary).lineLimit(1)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .widgetURL(URL(string: "agentmonitor://approvals"))
    }

    private func count(_ n: Int, _ label: String, _ c: Color) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            Text("\(n)").font(.system(size: 30, weight: .bold, design: .rounded)).foregroundStyle(n > 0 ? c : .secondary)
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
        .description("How many agents wait for you and how many work.")
        .supportedFamilies([.systemSmall, .systemMedium])
    }
}

struct AgentsLiveActivity: Widget {
    var body: some WidgetConfiguration {
        ActivityConfiguration(for: AgentsActivity.self) { ctx in
            VStack(alignment: .leading, spacing: 8) {
                HStack(spacing: 16) {
                    label(ctx.state.waiting, "waiting", needColor)
                    label(ctx.state.working, "working", runColor)
                    Spacer()
                    if ctx.state.waiting > 0, let t = ctx.state.oldestSince {
                        VStack(alignment: .trailing, spacing: 1) {
                            Text(ctx.state.oldestName).font(.caption.weight(.semibold)).lineLimit(1)
                            Text(t, style: .relative).font(.caption2).foregroundStyle(.secondary)
                        }
                    }
                }
                if ctx.state.waiting > 0, let id = ctx.state.approvalId {
                    HStack(spacing: 8) {
                        Text(ctx.state.approvalTitle ?? ctx.state.oldestName).font(.caption).lineLimit(1)
                        Spacer(minLength: 4)
                        answerButtons(id, compact: false)
                    }
                }
                bgRow(ctx.state)
            }
            .padding(14)
            .widgetURL(URL(string: "agentmonitor://approvals"))
        } dynamicIsland: { ctx in
            DynamicIsland {
                DynamicIslandExpandedRegion(.leading) { label(ctx.state.waiting, "waiting", needColor) }
                DynamicIslandExpandedRegion(.trailing) { label(ctx.state.working, "working", runColor) }
                DynamicIslandExpandedRegion(.bottom) {
                    if ctx.state.waiting > 0, let id = ctx.state.approvalId {
                        HStack(spacing: 8) {
                            Text(ctx.state.approvalTitle ?? ctx.state.oldestName).font(.caption).lineLimit(1)
                            Spacer(minLength: 4)
                            answerButtons(id, compact: true)
                        }
                    } else if ctx.state.waiting > 0 { Text(ctx.state.oldestName).font(.caption).lineLimit(1) }
                    bgRow(ctx.state)
                }
            } compactLeading: {
                Text("\(ctx.state.waiting)").foregroundStyle(ctx.state.waiting > 0 ? needColor : .secondary).bold()
            } compactTrailing: {
                Text("\(ctx.state.working)").foregroundStyle(runColor)
            } minimal: {
                Text("\(ctx.state.waiting > 0 ? ctx.state.waiting : ctx.state.working)").foregroundStyle(ctx.state.waiting > 0 ? needColor : runColor)
            }
            .widgetURL(URL(string: "agentmonitor://approvals"))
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
