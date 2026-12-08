import SwiftUI

// Usage for every agent (GET /api/usage/limits): one foldable row each with a one-line summary;
// open, it shows the plan windows and the tokens per model in each window.
struct UsageStrip: View {
    static let order = ["claude", "codex", "opencode", "cursor", "pi"]
    @State private var usage: [AgentUsage] = []
    @State private var machines = 1
    @State private var loaded = false
    @State private var loadedAt: Date?
    @State private var failed = false
    @Environment(AppStore.self) private var store

    /// One row per subscription, in agent order; an agent with no reading anywhere keeps one row.
    private var rows: [UsageGroup] {
        // A machine's row with no data is noise when the same agent has a row with data.
        func empty(_ a: AgentUsage) -> Bool { a.installed != false && !a.hasReading && !a.hasModels && !a.hasLocal && a.credits == nil }
        let all = UsageGroup.group(usage)
        let groups = all.filter { g in !empty(g.a) || !all.contains { $0.a.agent == g.a.agent && !empty($0.a) } }
        var out: [UsageGroup] = []
        for k in Self.order {
            let g = groups.filter { agentKey($0.a.agent) == k }
            out += g.isEmpty ? [UsageGroup(id: k, a: AgentUsage(agent: k), machines: [])] : g
        }
        out += groups.filter { !Self.order.contains(agentKey($0.a.agent)) }
        return out
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if !loaded {
                ProgressView().frame(maxWidth: .infinity).padding(.vertical, 8)
            } else {
                if failed && !usage.isEmpty {
                    RefreshFailedBanner { Task { await load() } }.padding(.bottom, 6)
                }
                UpdatedAgo(date: loadedAt).padding(.bottom, 4)
                let split = Set(rows.map { $0.a.agent }.filter { a in rows.filter { $0.a.agent == a }.count > 1 })
                ForEach(Array(rows.enumerated()), id: \.element.id) { i, g in
                    if i > 0 { Rectangle().fill(Tok.line).frame(height: 0.5) }
                    AgentUsageRow(a: g.a, who: machines > 1 || split.contains(g.a.agent) ? g.who(many: machines > 1) : nil,
                                  login: split.contains(g.a.agent) && agentKey(g.a.agent) == "claude" ? (g.a.profile ?? "default") : nil, key: g.id)
                }
            }
        }
        .task(id: store.resumeTick) {
            while !Task.isCancelled {
                #if DEBUG
                if DebugRoute.sample { usage = Self.samples(); machines = 2; loaded = true; return }
                #endif
                await load()
                try? await Task.sleep(nanoseconds: 60_000_000_000)
            }
        }
    }

    private func load() async {
        if let f = try? await APIClient.shared.get("/api/fleet/usage", as: FleetUsage.self) {
            let main = f.machines?.first { $0.isSelf }?.name
            usage = (f.agents ?? []).map { a in
                var a = a
                if a.machine != nil, a.machine == main { a.machine = "main Mac" }
                return a
            }
            machines = max(f.machines?.count ?? 1, 1)
            loadedAt = Date(); failed = false
        } else if let u = try? await APIClient.shared.usageLimits() {
            usage = u.agents ?? []
            machines = 1
            loadedAt = Date(); failed = false
        } else {
            failed = true
        }
        loaded = true
    }

    #if DEBUG
    static func samples() -> [AgentUsage] {
        let h: Int64 = 3_600_000
        let now = Int64(Date().timeIntervalSince1970 * 1000)
        func m(_ model: String, _ w: String, _ i: Int64, _ o: Int64, _ c: Double, _ n: Int) -> ModelUsage {
            ModelUsage(model: model, window: w, inTokens: i, outTokens: o, cacheRead: i * 12, cacheWrite: i / 3, costUsd: c, messages: n)
        }
        func acct(_ k: String, _ label: String, _ org: String) -> UsageAccount { UsageAccount(key: k, label: label, org: org) }
        func win(_ k: String, _ l: String, _ p: Double, _ h: Int64) -> UsageWindow { UsageWindow(key: k, label: l, usedPercent: p, resetsAt: now + h * 3_600_000 / 1) }
        var c1 = AgentUsage(agent: "claude", plan: "max_20x", installed: true,
                            windows: [win("5h", "5 hours", 42, 2), win("weekly", "Week", 76, 50)],
                            models: [m("claude-opus-4-5", "5h", 1_200_000, 84_000, 9.42, 61), m("claude-sonnet-4-5", "5h", 90_000, 8_000, 0.41, 9),
                                     m("claude-opus-4-5", "weekly", 18_400_000, 1_100_000, 141.2, 820)],
                            credits: .object(["spent": .number(12), "limit": .number(50), "currency": .string("USD")]))
        c1.account = acct("a1", "a***@example.com", "Studio One"); c1.machine = "main Mac"; c1.measuredAt = now - 120_000
        var c1b = c1; c1b.machine = "build Mac"; c1b.measuredAt = now - 900_000
        var c2 = AgentUsage(agent: "claude", plan: "team", installed: true,
                            windows: [win("5h", "5 hours", 63, 1), win("weekly", "Week", 88, 30), win("weekly_opus", "Week (Opus)", 100, 30)],
                            models: [m("claude-opus-4-5", "weekly", 6_400_000, 400_000, 52.3, 310)],
                            credits: .object(["spent": .number(95), "limit": .number(100), "currency": .string("USD"), "capReached": .bool(false)]))
        c2.account = acct("a2", "t***@example.org", "Team Two"); c2.profile = "work"; c2.machine = "main Mac"; c2.stale = true; c2.measuredAt = now - 7 * h
        var cx = AgentUsage(agent: "codex", plan: "pro", installed: true,
                            windows: [win("5h", "5 hours", 12, 4), win("weekly", "Week", 31, 90)],
                            models: [m("gpt-5-codex", "weekly", 4_100_000, 210_000, 0, 96)], credits: .object(["balance": .number(42)]))
        cx.account = acct("a3", "c***@example.com", "Studio One"); cx.machine = "main Mac"
        return [
            c1, c1b, c2, cx,
            AgentUsage(agent: "opencode", installed: true, models: [m("anthropic/claude-sonnet-4-5", "weekly", 520_000, 41_000, 2.3, 30)]),
            AgentUsage(agent: "cursor", note: "Cursor keeps usage on its servers.", installed: true),
            AgentUsage(agent: "pi", installed: false),
        ]
    }
    #endif
}

private struct AgentUsageRow: View {
    let a: AgentUsage
    var who: String? = nil
    var login: String? = nil
    @AppStorage private var open: Bool
    @Environment(\.dynamicTypeSize) private var typeSize
    private var ax: Bool { typeSize.isAccessibilitySize }

    init(a: AgentUsage, who: String? = nil, login: String? = nil, key: String? = nil) {
        self.a = a
        self.who = who
        self.login = login
        let k = "usage.open." + (key.map { $0.contains("acct:") ? $0 : agentKey(a.agent) } ?? agentKey(a.agent))
        #if DEBUG
        if let s = DebugRoute.screen, s.hasPrefix("usage") { UserDefaults.standard.set(s.contains("open"), forKey: k) }
        #endif
        _open = AppStorage(wrappedValue: false, k)
    }

    private func planLabel(_ p: String) -> String {
        let s = p.replacingOccurrences(of: "_", with: " ").capitalized
        return s.replacingOccurrences(of: #"(\d)X\b"#, with: "$1x", options: .regularExpression)
    }

    private var notInstalled: Bool { a.installed == false }
    /// The percent summary goes under the name when the title row has a login chip or three windows.
    private var below: Bool { a.hasReading && (ax || login != nil || a.windows.filter { $0.usedPercent != nil }.count > 2) }
    /// Under the name: organisation or account, plan, and the credits spend when the card has one.
    private var subline: String {
        var parts: [String] = []
        if let who, !who.isEmpty { parts.append(who) }
        if let p = a.plan, !p.isEmpty { parts.append(planLabel(p)) }
        if let sp = spend { parts.append(String(format: "%.0f of %.0f%@ credits", sp.spent, sp.limit, sp.currency.isEmpty ? "" : " " + sp.currency)) }
        return parts.joined(separator: " · ")
    }
    private var hasData: Bool { a.hasReading || a.hasModels || a.hasLocal }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Button { if hasData || a.note != nil { withAnimation(.snappy) { open.toggle() } } } label: {
                HStack(spacing: 8) {
                    AgentGlyph(agent: a.agent, size: 15)
                    Text(agentName(a.agent)).font(.subheadline.weight(.semibold)).foregroundStyle(notInstalled ? Tok.muted : Tok.fg)
                        .lineLimit(ax ? 2 : 1)
                    if let login {
                        Text(login).font(.caption2.weight(.medium)).foregroundStyle(Tok.fg2).lineLimit(1).fixedSize()
                            .padding(.horizontal, 6).padding(.vertical, 2)
                            .overlay(RoundedRectangle(cornerRadius: 5).stroke(Tok.line, lineWidth: 1))
                    }
                    Spacer(minLength: 6)
                    if !below { summary.lineLimit(1).minimumScaleFactor(0.7) }
                    if a.stale == true, !below { Text("old").font(.caption2).foregroundStyle(Tok.need) }
                    if !notInstalled, hasData || a.note != nil {
                        Image(systemName: "chevron.right").font(.caption2.weight(.semibold)).foregroundStyle(Tok.muted)
                            .rotationEffect(.degrees(open ? 90 : 0))
                    }
                }
                .frame(minHeight: 40)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityValue(open ? "Expanded" : "Collapsed")
            if below {
                ViewThatFits(in: .horizontal) {
                    HStack(spacing: 8) {
                        summary.lineLimit(1)
                        if a.stale == true { Text("old reading").font(.caption2).foregroundStyle(Tok.need) }
                    }
                    VStack(alignment: .leading, spacing: 2) {
                        summary
                        if a.stale == true { Text("old reading").font(.caption2).foregroundStyle(Tok.need) }
                    }
                }
                .padding(.leading, 23).padding(.top, -8).padding(.bottom, subline.isEmpty && !open ? 8 : 0)
            }
            if !subline.isEmpty {
                Text(subline).font(.caption).foregroundStyle(Tok.muted).lineLimit(ax ? 5 : 2).padding(.leading, 23).padding(.top, -8).padding(.bottom, open ? 0 : 8)
            }
            if open {
                VStack(alignment: .leading, spacing: 12) {
                    if a.hasReading {
                        ViewThatFits(in: .horizontal) {
                            HStack(alignment: .top, spacing: 16) { ForEach(a.windows, id: \.key) { meter($0) } }
                            VStack(spacing: 12) { ForEach(a.windows, id: \.key) { meter($0) } }
                        }
                    }
                    ForEach(["5h", "weekly"], id: \.self) { w in
                        let ms = (a.models ?? []).filter { $0.window == w }.sorted { ($0.costUsd ?? 0, $0.inTokens ?? 0) > ($1.costUsd ?? 0, $1.inTokens ?? 0) }
                        if !ms.isEmpty { models(w, ms) }
                    }
                    if !a.hasModels, a.hasLocal {
                        ForEach(a.local ?? [], id: \.key) { l in
                            let t = l.tokens
                            HStack {
                                Text(windowName(l.key)).foregroundStyle(Tok.fg2)
                                Spacer()
                                Text("\(compactCount(t.input + t.cacheCreate)) in · \(compactCount(t.output)) out").monospacedDigit()
                            }
                            .font(.footnote)
                        }
                    }
                    if let sp = spend { creditsBar(sp) }
                    if let c = credits { Text(c).font(.footnote).foregroundStyle(Tok.fg2) }
                    if let al = a.alert, !al.isEmpty { Text(al).font(.footnote.weight(.medium)).foregroundStyle(Tok.err) }
                    if let at = a.measuredAt, at > 0 {
                        Text((a.stale == true ? "Old reading, " : "Reading ") + ago(at))
                            .font(.caption2).foregroundStyle(Tok.muted)
                    }
                    if let n = a.note, !n.isEmpty { Text(n).font(.caption).foregroundStyle(Tok.muted) }
                }
                .padding(.leading, 23)
                .padding(.bottom, 8)
                .transition(.opacity)
            }
        }
    }

    /// The closed row's right side: plan percents, else this window's tokens, else a state.
    @ViewBuilder private var summary: some View {
        if notInstalled {
            Text("Not installed").font(.caption).foregroundStyle(Tok.muted)
        } else if a.hasReading {
            (ax ? AnyLayout(VStackLayout(alignment: .leading, spacing: 0)) : AnyLayout(HStackLayout(spacing: 8))) {
                ForEach(a.windows.filter { $0.usedPercent != nil }, id: \.key) { w in
                    let p = w.usedPercent ?? 0
                    Text("\(shortName(w)) \(Int(p))%")
                        .foregroundStyle(p >= 90 ? Tok.err : p >= 70 ? Tok.need : Tok.fg2)
                }
            }
            .font(.caption.monospacedDigit().weight(.medium))
        } else if let t = topTokens {
            Text(t).font(.caption.monospacedDigit()).foregroundStyle(Tok.fg2)
        } else {
            Text(a.installed == true ? "No reading yet" : "No reading").font(.caption).foregroundStyle(Tok.muted)
        }
    }

    private var topTokens: String? {
        let ms = a.models ?? []
        if !ms.isEmpty {
            let w = ms.contains { $0.window == "5h" } ? "5h" : "weekly"
            let n = ms.filter { $0.window == w }.reduce(Int64(0)) { $0 + ($1.inTokens ?? 0) + ($1.outTokens ?? 0) }
            return "\(compactCount(n)) tok \(w == "5h" ? "5h" : "wk")"
        }
        if let l = a.local?.first(where: { $0.tokens.total > 0 }) { return "\(compactCount(l.tokens.total)) tok" }
        return nil
    }

    /// credits: {unlimited?, balance? (number or string), hasCredits?, spendUsd?}; shown only when present.
    private var credits: String? {
        guard case .object(let o)? = a.credits else { return nil }
        if case .bool(true)? = o["unlimited"] { return "Credits: unlimited" }
        switch o["balance"] {
        case .number(let n)?: return "Credits: " + String(format: n == n.rounded() ? "%.0f" : "%.2f", n)
        case .string(let b)? where !b.isEmpty: return "Credits: \(b)"
        default: break
        }
        if case .bool(true)? = o["hasCredits"] { return "Has credits" }
        return nil
    }

    private func windowName(_ key: String) -> String { key == "5h" ? "5 hours" : "Week" }
    private func windowTitle(_ w: UsageWindow) -> String { w.key == "5h" || w.key == "weekly" ? windowName(w.key) : w.label }
    private func shortName(_ w: UsageWindow) -> String {
        switch w.key {
        case "5h": return "5h"
        case "weekly": return "wk"
        default: return w.label.replacingOccurrences(of: "Week (", with: "").replacingOccurrences(of: ")", with: "")
        }
    }

    /// credits with spent and limit: a spend limit in major units of its currency.
    private var spend: (spent: Double, limit: Double, currency: String, percent: Double, reached: Bool)? {
        guard case .object(let o)? = a.credits, case .number(let sp)? = o["spent"], case .number(let li)? = o["limit"] else { return nil }
        var cur = ""
        if case .string(let c)? = o["currency"], !c.isEmpty { cur = c }
        var pct = li > 0 ? sp / li * 100 : 0
        if case .number(let p)? = o["percent"] { pct = p }
        var reached = false
        if case .bool(true)? = o["capReached"] { reached = true }
        return (sp, li, cur, pct, reached)
    }

    private func creditsBar(_ c: (spent: Double, limit: Double, currency: String, percent: Double, reached: Bool)) -> some View {
        let tint = c.reached || c.percent >= 90 ? Tok.err : c.percent >= 70 ? Tok.need : Tok.ok
        return VStack(alignment: .leading, spacing: 4) {
            HStack {
                Text("Usage credits").foregroundStyle(Tok.fg2)
                Spacer()
                Text("\(Int(c.percent))%").monospacedDigit().foregroundStyle(Tok.fg)
            }
            .font(.footnote)
            ProgressView(value: min(max(c.percent, 0), 100), total: 100).tint(tint)
            Text(String(format: "%.2f of %.2f%@ spent", c.spent, c.limit, c.currency.isEmpty ? "" : " " + c.currency)).font(.caption2).foregroundStyle(Tok.muted)
        }
        .accessibilityElement(children: .combine)
    }

    private func meter(_ w: UsageWindow) -> some View {
        let p = w.usedPercent ?? 0
        let tint = p >= 90 ? Tok.err : p >= 70 ? Tok.need : Tok.ok
        return VStack(alignment: .leading, spacing: 4) {
            HStack {
                Text(windowTitle(w)).foregroundStyle(Tok.fg2).lineLimit(1).minimumScaleFactor(0.75)
                Spacer(minLength: 4)
                Text(w.usedPercent.map { "\(Int($0))%" } ?? "-").monospacedDigit().foregroundStyle(Tok.fg)
            }
            .font(.footnote)
            ProgressView(value: min(max(p, 0), 100), total: 100).tint(tint)
            if let r = w.resetsAt, r > 0 {
                Text("Resets in " + resetIn(r)).font(.caption2).foregroundStyle(Tok.muted)
            }
        }
        .frame(maxWidth: .infinity)
        .accessibilityElement(children: .combine)
    }

    private func models(_ w: String, _ ms: [ModelUsage]) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(windowName(w)).font(.caption.weight(.semibold)).foregroundStyle(Tok.muted)
            if ax {
                ForEach(ms, id: \.model) { m in
                    VStack(alignment: .leading, spacing: 0) {
                        Text(modelName(m.model)).font(.footnote.weight(.medium)).foregroundStyle(Tok.fg)
                        Text("\(compactCount(m.inTokens ?? 0)) in · \(compactCount(m.outTokens ?? 0)) out" + ((m.costUsd ?? 0) > 0 ? String(format: " · $%.2f", m.costUsd ?? 0) : ""))
                            .font(.caption.monospacedDigit()).foregroundStyle(Tok.fg2)
                    }
                    .accessibilityElement(children: .combine)
                }
            } else {
            Grid(alignment: .leading, horizontalSpacing: 10, verticalSpacing: 3) {
                ForEach(ms, id: \.model) { m in
                    GridRow {
                        Text(modelName(m.model)).font(.footnote.weight(.medium)).foregroundStyle(Tok.fg).lineLimit(1)
                        Text("\(compactCount(m.inTokens ?? 0)) in").gridColumnAlignment(.trailing)
                        Text("\(compactCount(m.outTokens ?? 0)) out").gridColumnAlignment(.trailing)
                        Text((m.costUsd ?? 0) > 0 ? String(format: "$%.2f", m.costUsd ?? 0) : "").gridColumnAlignment(.trailing)
                    }
                    .font(.caption.monospacedDigit())
                    .foregroundStyle(Tok.fg2)
                    .accessibilityElement(children: .combine)
                }
            }
            }
        }
    }

    private func ago(_ at: Int64) -> String {
        let mins = max(0, Int((Date().timeIntervalSince1970 - Double(at) / 1000) / 60))
        if mins < 60 { return "\(mins) m ago" }
        let h = mins / 60
        return h < 48 ? "\(h) h ago" : "\(h / 24) d ago"
    }

    private func resetIn(_ at: Int64) -> String {
        let mins = max(0, Int((Double(at) / 1000 - Date().timeIntervalSince1970) / 60))
        if mins < 60 { return "\(mins) m" }
        let h = mins / 60
        if h < 24 { return "\(h) h \(mins % 60) m" }
        return "\(h / 24) d \(h % 24) h"
    }
}

/// "claude-opus-4-5-20251101" to "Opus 4.5"; other names pass through without a provider prefix.
func modelName(_ raw: String) -> String {
    let m = raw.split(separator: "/").last.map(String.init) ?? raw
    let l = m.lowercased()
    for fam in ["opus", "fable", "sonnet", "haiku"] where l.contains(fam) {
        let tail = l.components(separatedBy: fam).last ?? ""
        let nums = tail.split(separator: "-").filter { $0.allSatisfy(\.isNumber) && $0.count <= 2 }.prefix(2)
        return fam.capitalized + (nums.isEmpty ? "" : " " + nums.joined(separator: "."))
    }
    return m
}
