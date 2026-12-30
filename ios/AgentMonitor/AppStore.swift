import Foundation
import Observation
import UIKit

enum AppTab: Hashable {
    case now, threads, approvals, settings
}

/// Screens pushed inside the Settings tab.
enum SettingsRoute: Hashable {
    case server, agents, talks, panes, alerts, storage, commands, machines, rules, mcp
}

enum ConnectionState: Equatable {
    case connecting
    case connected
    case disconnected(String)

    var label: String {
        switch self {
        case .connecting: return "Connecting…"
        case .connected: return "Live"
        case .disconnected(let why): return why.isEmpty ? "Offline" : "Offline · \(why)"
        }
    }
}

/// Single source of truth for the whole app. Hydrated over REST on connect,
/// then kept live by WebSocket events.
@MainActor
@Observable
final class AppStore {
    var sessionsByID: [String: Session] = [:]
    var permissionsByID: [String: PermissionRequest] = [:]
    var talksByID: [String: Talk] = [:]
    var panesByID: [String: PaneRegistration] = [:]

    // Session linkage: computed by the daemon at /api/chains.
    var chains: [Chain] = []
    var chainOf: [String: String] = [:]              // sessionId → chain key
    var spawnParent: [String: String] = [:]          // childId → parentId
    var spawnChildren: [String: [SpawnChild]] = [:]   // parentId → children

    // Hook approvals (/api/approvals), pending only; kept live by approval events on /ws.
    var approvalsByID: [String: Approval] = [:] { didSet { recomputeNeedThreads() } }

    // The daemon's one "needs you" list; nil until loaded, and nil on an older daemon (404).
    var needsYouList: [NeedsYouItem]? { didSet { recomputeNeedThreads() } }
    /// When the needs-you list last loaded; the Threads tab says so when it is old.
    var needsYouAt: Date?
    var needsYouSupported: Bool?
    private var needsYouTotal = 0
    private var needsYouPoll: Task<Void, Never>?
    private var needsYouSoon: Task<Void, Never>?
    private var appActive = true
    /// Thread ids that hold a needs-you item, with their parents.
    private(set) var needThreads: Set<String> = []

    // Other machines (Settings, Machines): each one's needs-you list and last error, keyed by machine id.
    var machines: [Machine] = Machines.all
    var remoteNeeds: [String: [NeedsYouItem]] = [:]
    var remoteDown: [String: String] = [:]
    /// When each machine first failed in the current outage.
    var remoteDownSince: [String: Date] = [:]
    /// When each machine last answered.
    var remoteOKAt: [String: Date] = [:]
    /// Bumped when a "tell me when done" bell turns off by itself, so views redraw it.
    var doneWatchTick = 0
    @ObservationIgnored var remoteSeen: Set<String> = []
    @ObservationIgnored var remotePoll: Task<Void, Never>?
    #if DEBUG
    /// Replaces the daemon list for simulator screenshots.
    var debugNeedsYou: [NeedsYouItem]? { didSet { recomputeNeedThreads() } }
    #endif

    // One-tap decisions from the home cards, keyed by approval id so they outlive a recycled row.
    var pendingDecisions: [String: PendingDecision] = [:]
    var decisionErrors: [String: String] = [:]
    var approvalSheet: String?
    /// The approval a tapped notification points at; Approvals scrolls to it and tints it.
    var focusApproval: String?
    /// Chat read full screen; kept until the app quits.
    var chatFullscreen = false
    /// Pending cross-session search jump consumed when the target session loads.
    var pendingSearchJump: SearchJump?
    /// A thread id from a notification tap that the thread list did not know yet; re-resolved after each load.
    private var pendingOpen: String?
    private var decisionTimers: [String: Task<Void, Never>] = [:]

    // Workspace threads (/api/v3/threads) and the session id -> thread id map.
    var threads: [V3Thread] = [] { didSet { recomputeNeedThreads() } }
    var threadOf: [String: String] = [:] { didSet { recomputeNeedThreads() } }
    var threadsError: String?
    /// Threads left out of the recent load, and the older pages loaded so far (merged into `threads`).
    var olderCount = 0
    var loadingOlder = false
    private var olderLoaded: [V3Thread] = []
    /// True after the first thread list load that succeeded; before it, an empty list means "not loaded yet".
    var threadsLoaded = false
    /// Threads on the primary server's peers (ids "@<machine>:<id>") and every machine with its status.
    var peerThreads: [V3Thread] = []
    var fleetMachines: [FleetMachine] = []
    /// "" shows every machine; else only threads of that machine.
    var machineFilter: String = UserDefaults.standard.string(forKey: "threads.machine") ?? "" {
        didSet { UserDefaults.standard.set(machineFilter, forKey: "threads.machine") }
    }

    // Notification centre (/api/notify), newest first.
    var alerts: [AlertItem] = []
    var alertsError: String?

    // Navigation state shared by tabs, so an alert can open a thread.
    var tab: AppTab = .threads
    /// The Needs you tab shows the recent alerts instead of the waiting requests.
    var needsRecent = false
    var workspacePath: [String] = []
    var resolvedTitles: [String: String] = [:]
    /// iPad: the Needs you inspector; the tick scrolls the phone list to Needs you.
    var showNeedsInspector = true
    var needsScrollTick = 0
    var settingsPath: [SettingsRoute] = []
    // The home feed is the one screen; these open as sheets over it.
    var showSettings = false
    var showSearch = false
    var showAlerts = false
    var showTasks = false
    /// Prefill for the new-task form, set by "Add as task" on a thread.
    var taskDraft: TaskDraft?
    /// A task a tapped alert asks the Tasks sheet to open.
    var openTaskID: String?
    /// Tasks whose agent stopped and that wait for a person to look at the result.
    var reviewTasks = 0
    /// Counts "login" and "secret" events, so those cards reload at once instead of polling fast.
    var cardsTick = 0
    /// Per-session Cursor desktop state pushed over /ws, so only the matching composer refreshes.
    @ObservationIgnored private var cursorChats: [String: CursorChatState] = [:]
    @ObservationIgnored private var claudeDeskChats: [String: ClaudeDeskChatState] = [:]

    func cachedCursorChat(_ sid: String) -> CursorChatState? { cursorChats[sid] }
    func cacheCursorChat(_ sid: String, _ state: CursorChatState) { cursorChats[sid] = state }
    func cachedClaudeDeskChat(_ sid: String) -> ClaudeDeskChatState? { claudeDeskChats[sid] }
    func cacheClaudeDeskChat(_ sid: String, _ state: ClaudeDeskChatState) { claudeDeskChats[sid] = state }

    // New thread sheet, reachable from every tab; `newThreadFolder` preselects a folder.
    var showNewThread = false
    var newThreadFolder: String?

    // Agents the daemon can start (GET /api/orch/agents); nil until loaded.
    var orchAgents: [OAgentInfo]?
    /// Config dir of each Claude login that is not the default one, by profile name (GET /api/claude/profiles).
    var claudeDirs: [String: String] = [:]
    /// Every Claude login with its masked account label (GET /api/claude/profiles); the new-thread form offers a choice from two on.
    var claudeLogins: [ClaudeLogin] = []

    var connection: ConnectionState = .disconnected("")
    var lastError: String?

    private var live: LiveConnection?
    private var alertStream: Task<Void, Never>?
    private var lastAlertID: Int64 = 0
    private var threadsReload: Task<Void, Never>?
    private var lastThreadsLoad = Date.distantPast
    private let streamSession: URLSession = {
        let cfg = URLSessionConfiguration.default
        cfg.timeoutIntervalForRequest = 60   // the daemon sends a heartbeat every 15 s
        cfg.timeoutIntervalForResource = 24 * 3600
        return URLSession(configuration: cfg)
    }()

    // Notification gating: don't alert for approvals that already existed when we
    // (re)connected: only genuinely new ones. `notifiedApprovals` also dedupes
    // perm-add replays on reconnect and repeated awaiting upserts.
    private var notifsReady = false
    private var notifiedApprovals: Set<String> = []

    // MARK: Derived views

    var sessions: [Session] {
        sessionsByID.values.sorted { a, b in
            // Attention first, then most-recently-active.
            if a.state.needsAttention != b.state.needsAttention {
                return a.state.needsAttention
            }
            return a.lastActivityAt > b.lastActivityAt
        }
    }

    var attentionCount: Int {
        guard usesNeedsYou else { return sessionsByID.values.filter { $0.state.needsAttention }.count }
        return Set(needsYouItems.filter { $0.kind == "prompt" || $0.kind == "question" }.compactMap(\.sessionId)).count
    }

    var permissions: [PermissionRequest] {
        permissionsByID.values.sorted { $0.createdAt > $1.createdAt }
    }

    var pendingTalks: [Talk] {
        talksByID.values.filter { $0.isPending }.sorted { $0.createdAt > $1.createdAt }
    }

    var talks: [Talk] {
        talksByID.values.sorted { $0.createdAt > $1.createdAt }
    }

    var panes: [PaneRegistration] {
        panesByID.values.sorted { $0.lastSeenAt > $1.lastSeenAt }
    }


    /// Sessions parked waiting for a human: a native TUI permission prompt or a
    /// reply. These surface in the Approvals tab alongside MCP requests; answered
    /// over the tmux pane bridge. Most-recently-active first.
    var awaitingSessions: [Session] {
        let held = Set(approvalsByID.values.map { $0.sessionId })
        return sessionsByID.values
            .filter { s in
                guard (s.state == .awaitingPermission || s.state == .awaitingInput) && !held.contains(s.id) else { return false }
                if s.tool == "cursor", let p = s.transcriptPath, p.hasPrefix("cursordb:") || p.hasPrefix("cursorhost:") || p.contains("/subagents/") {
                    return false
                }
                return true
            }
            .sorted { $0.lastActivityAt > $1.lastActivityAt }
    }

    /// The Approvals badge: the daemon's `count`, or the older sources on a daemon without /api/needs-you.
    var approvalsCount: Int {
        #if DEBUG
        if let d = debugNeedsYou { return d.count }
        #endif
        if needsYouList != nil { return needsYouTotal }
        return approvals.count + permissionsByID.count + awaitingSessions.count
    }

    /// Total items waiting for attention across local and remote machines.
    var needsYouCount: Int { approvalsCount + remoteNeedCount }

    var usesNeedsYou: Bool {
        #if DEBUG
        if debugNeedsYou != nil { return true }
        #endif
        return needsYouList != nil
    }

    /// What the Approvals tab draws, oldest first.
    var needsYouItems: [NeedsYouItem] {
        #if DEBUG
        if let d = debugNeedsYou { return d }
        #endif
        return needsYouList ?? legacyNeedsYou
    }

    /// The older daemon's sources in the same shape: hook approvals, MCP requests, waiting sessions.
    private var legacyNeedsYou: [NeedsYouItem] {
        var out = approvals.map {
            NeedsYouItem(kind: "approval", key: $0.id, sessionId: $0.sessionId, agent: $0.agent, cwd: $0.cwd,
                         at: $0.createdAt, answerable: true, approval: $0, legacy: true)
        }
        out += permissions.map {
            NeedsYouItem(kind: "mcp", key: "perm:" + $0.id, sessionId: $0.sessionId, cwd: $0.cwd,
                         at: $0.createdAt, answerable: true, mcp: $0, legacy: true)
        }
        out += awaitingSessions.map {
            NeedsYouItem(kind: "prompt", key: "tp:" + $0.id, sessionId: $0.id, agent: $0.tool, cwd: $0.cwd, title: $0.headline,
                         at: $0.lastActivityAt, answerable: hasPane($0.id), message: $0.permissionMessage ?? $0.lastMessage, legacy: true)
        }
        return out.sorted { $0.at < $1.at }
    }

    /// The thread an item belongs to.
    func threadID(of it: NeedsYouItem) -> String? {
        if it.kind == "approval", let a = approvalsByID[it.key] ?? it.approval { return threadID(of: a) }
        if let tid = it.threadId, !tid.isEmpty { return resolveThreadID(tid) }
        guard let sid = it.sessionId, !sid.isEmpty else { return nil }
        return threadOf[sid] ?? sid
    }

    func needsYouItem(forThread t: V3Thread) -> NeedsYouItem? {
        let sids = Set(t.sessionIDs)
        return needsYouItems.first {
            threadID(of: $0) == t.id
                || sids.contains($0.sessionId ?? "")
                || sids.contains($0.subagentSessionId ?? "")
        }
    }

    private func recomputeNeedThreads() {
        guard usesNeedsYou else { if !needThreads.isEmpty { needThreads = [] }; return }
        var ids = Set(needsYouItems.compactMap { threadID(of: $0) })
        let sids = Set(needsYouItems.compactMap(\.sessionId) + needsYouItems.compactMap(\.subagentSessionId))
        for t in threads where !sids.isDisjoint(with: t.sessionIDs) { ids.insert(t.id) }
        for t in threads where ids.contains(t.id) { if let p = t.parentThread, !p.isEmpty { ids.insert(p) } }
        if ids != needThreads { needThreads = ids }
    }

    // MARK: Hook approvals, threads, alerts (derived)

    var approvals: [Approval] {
        approvalsByID.values.filter { $0.isPending }.sorted { $0.createdAt < $1.createdAt }
    }

    func thread(_ id: String) -> V3Thread? { threads.first { $0.id == id } ?? peerThreads.first { $0.id == id } }

    /// Thread id an approval belongs to: a driven thread, else the thread of its session.
    func threadID(of a: Approval) -> String {
        if let d = a.drivenId, !d.isEmpty, let t = threads.first(where: { $0.drivenId == d || $0.id == d }) { return t.id }
        return threadOf[a.sessionId] ?? a.sessionId
    }

    /// Descendant driven ids of a driven thread (direct and nested subagents).
    func descendantDrivenIDs(of rootID: String) -> Set<String> {
        var ids: Set<String> = [rootID]
        var grew = true
        while grew {
            grew = false
            for x in threads where x.isDriven {
                let xid = (x.drivenId?.isEmpty == false ? x.drivenId! : x.id)
                if let p = x.parentThread, ids.contains(p), !ids.contains(xid) {
                    ids.insert(xid)
                    ids.insert(x.id)
                    grew = true
                }
            }
        }
        return ids
    }

    func approval(byID id: String) -> Approval? {
        if let a = approvalsByID[id] { return a }
        return needsYouItems.first(where: { $0.kind == "approval" && ($0.approval?.id == id || $0.key == id) })?.approval
    }

    func approvals(forThread t: V3Thread) -> [Approval] {
        let sids = Set(t.sessionIDs)
        let drivenRoot = t.isDriven ? ((t.drivenId?.isEmpty == false ? t.drivenId! : t.id)) : nil
        let drivenSet = drivenRoot.map { descendantDrivenIDs(of: $0) } ?? []
        var out = approvals.filter { a in
            if threadID(of: a) == t.id || sids.contains(a.sessionId) { return true }
            if let root = drivenRoot {
                if a.rootId == root || a.drivenId == root { return true }
                if let d = a.drivenId, drivenSet.contains(d) { return true }
            }
            return false
        }
        var seen = Set(out.map(\.id))
        for it in needsYouItems where it.kind == "approval" {
            guard let a = it.approval, a.isPending, !seen.contains(a.id) else { continue }
            let match = threadID(of: a) == t.id
                || sids.contains(a.sessionId)
                || (it.sessionId.map { sids.contains($0) } ?? false)
                || it.threadId == t.id
                || (drivenRoot != nil && (a.drivenId == drivenRoot || a.rootId == drivenRoot))
            if match {
                seen.insert(a.id)
                out.append(a)
            }
        }
        return out
    }

    func approvals(forSession sid: String) -> [Approval] {
        var out = approvals.filter { $0.sessionId == sid }
        var seen = Set(out.map(\.id))
        for it in needsYouItems where it.kind == "approval" {
            guard let a = it.approval, a.isPending, !seen.contains(a.id) else { continue }
            if a.sessionId == sid || it.sessionId == sid {
                seen.insert(a.id)
                out.append(a)
            }
        }
        return out
    }

    /// The live session state wins over the thread's indexed state.
    func liveState(_ t: V3Thread) -> AgentState {
        if let sid = t.latestSession, let s = sessionsByID[sid] { return s.state }
        return t.state
    }

    func group(of t: V3Thread) -> ThreadGroup {
        let today = Calendar.current.startOfDay(for: Date()).timeIntervalSince1970 * 1000
        let recent = Double(t.lastAt) >= today
        if t.machine != nil {
            if t.attention == true || t.state.needsAttention { return .need }
            if t.state == .running { return .working }
            return recent ? .ready : .settled
        }
        if t.isDriven, let g = t.group.flatMap(ThreadGroup.init(rawValue:)) {
            // The daemon's group knows settle and snooze; derive one only for an older daemon.
            if g != .need, !approvals(forThread: t).isEmpty { return .need }
            return g
        }
        if t.isDriven {
            // With the daemon list, a failed thread needs you only until it is dismissed (settled).
            let failed = usesNeedsYou ? needThreads.contains(t.id) : t.status == "error"
            if !approvals(forThread: t).isEmpty || t.status == "waiting" || failed { return .need }
            if t.status == "running" || t.status == "starting" { return .working }
            return recent && t.status != "closed" ? .ready : .settled
        }
        let st = liveState(t)
        // The daemon's phase is the one status; the rules below cover an older daemon.
        if let p = (t.latestSession.flatMap { sessionsByID[$0] }?.phase) ?? t.phase {
            if p == "needs-you" || !approvals(forThread: t).isEmpty || (usesNeedsYou && needThreads.contains(t.id)) { return .need }
            return p == "working" ? .working : p == "ready" ? .ready : .settled
        }
        if usesNeedsYou {
            // Only a real request counts; a session that ended its turn is ready, not waiting.
            if needThreads.contains(t.id) || !approvals(forThread: t).isEmpty { return .need }
            if st == .running { return .working }
            return recent ? .ready : .settled
        }
        // Live approvals from /ws win over the list's pending count, which lags by up to 30 s.
        if !approvals(forThread: t).isEmpty || t.attention == true
            || (t.childAttention ?? 0) > 0 || st.needsAttention { return .need }
        if st == .running { return .working }
        return recent ? .ready : .settled
    }

    /// Every top-level thread by group in one pass; the home feed reads this once per draw.
    func threadGroups() -> [ThreadGroup: [V3Thread]] {
        let selfName = fleetMachines.first { $0.isSelf }?.name ?? ""
        let only = fleetMachines.count > 1 && fleetMachines.contains { $0.name == machineFilter } ? machineFilter : ""
        var out: [ThreadGroup: [V3Thread]] = [:]
        for t in threads + peerThreads where (t.parentThread ?? "").isEmpty && (only.isEmpty || (t.machine ?? selfName) == only) {
            out[group(of: t), default: []].append(t)
        }
        for k in out.keys {
            out[k]?.sort {
                if $0.isPinned != $1.isPinned { return $0.isPinned }
                return $0.lastAt > $1.lastAt
            }
        }
        return out
    }

    func threads(in g: ThreadGroup) -> [V3Thread] {
        let selfName = fleetMachines.first { $0.isSelf }?.name ?? ""
        let only = fleetMachines.count > 1 && fleetMachines.contains { $0.name == machineFilter } ? machineFilter : ""
        return (threads + peerThreads).filter { $0.parentThread == nil || $0.parentThread == "" }
            .filter { only.isEmpty || ($0.machine ?? selfName) == only }
            .filter { group(of: $0) == g }
            .sorted {
                if $0.isPinned != $1.isPinned { return $0.isPinned }
                return $0.lastAt > $1.lastAt
            }
    }

    var needsYouThreadCount: Int { threads(in: .need).count }

    var alertsUnread: Int { alerts.filter { !$0.isRead }.count }

    enum SubagentDest {
        case thread(String)
        case claudeChild(SessionChild)
    }

    private var subagentNavSeq = 0

    func nextSubagentNavSeq() -> Int {
        subagentNavSeq += 1
        return subagentNavSeq
    }

    func isLatestSubagentNavSeq(_ seq: Int) -> Bool {
        seq == subagentNavSeq
    }

    /// Resolves a clicked [Name](<uuid-or-session-id>) link to a subagent thread or Claude child.
    func resolveSubagentTarget(_ rawID: String, preferredAgent: String? = nil, kids: [SessionChild] = [], peer: String? = nil, api: APIClient = .shared) async -> SubagentDest? {
        let raw = rawID.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !raw.isEmpty else { return nil }
        let low = raw.lowercased()
        let hasPrefix = raw.contains(":")
        func rawTail(_ s: String) -> String {
            guard let i = s.firstIndex(of: ":") else { return s }
            return String(s[s.index(after: i)...])
        }
        func peerWrap(_ id: String) -> String {
            guard let p = peer, !p.isEmpty, !id.hasPrefix("@") else { return id }
            return "@\(p):\(id)"
        }
        let tailLow = rawTail(raw).lowercased()

        for c in kids {
            if let sid = c.sessionId, !sid.isEmpty,
               sid.lowercased() == low || (!hasPrefix && rawTail(sid).lowercased() == low) {
                return .thread(peerWrap(sid))
            }
        }
        for c in kids {
            if let aid = c.agentId, !aid.isEmpty {
                let al = aid.lowercased()
                if al == low || al == tailLow || "agent-\(al)" == low || "agent-\(al)" == tailLow {
                    return .claudeChild(c)
                }
            }
        }

        var fallbackThread: String?
        if peer == nil {
            if hasPrefix {
                if let s = sessionsByID[raw] ?? sessionsByID[low] { return .thread(s.id) }
            } else {
                if let pref = preferredAgent, !pref.isEmpty,
                   let s = sessionsByID["\(pref):\(raw)"] ?? sessionsByID["\(pref):\(low)"] {
                    return .thread(s.id)
                }
                if let s = sessionsByID.values.first(where: {
                    $0.id.lowercased() == low || rawTail($0.id).lowercased() == low
                }) {
                    if preferredAgent == nil || preferredAgent?.isEmpty == true {
                        return .thread(s.id)
                    }
                    fallbackThread = s.id
                }
            }
        }
        let scopedThreads = peer == nil ? threads : peerThreads.filter { $0.machine == peer }
        if let t = scopedThreads.first(where: {
            $0.id.lowercased() == low
                || ($0.peerID?.lowercased() == low)
                || ($0.drivenId?.lowercased() == low)
                || (!hasPrefix && $0.sessionIDs.contains { rawTail($0).lowercased() == low })
        }) {
            if preferredAgent == nil || preferredAgent?.isEmpty == true || t.agent == preferredAgent {
                return .thread(t.id)
            }
            fallbackThread = fallbackThread ?? t.id
        }

        if let r = try? await api.resolveSession(raw, prefer: preferredAgent), r.resolved,
           let dest = (r.id?.isEmpty == false ? r.id : r.threadId), !dest.isEmpty {
            let wrapped = peerWrap(dest)
            if let title = r.title, !title.isEmpty {
                resolvedTitles[wrapped] = title
            }
            return .thread(wrapped)
        }
        if let fb = fallbackThread { return .thread(fb) }
        return nil
    }

    /// Maps an alert's threadId (a thread, a driven id, or a session id) to a thread id to open.
    func resolveThreadID(_ id: String) -> String {
        if thread(id) != nil { return id }
        if let t = threadOf[id] { return t }
        if let t = threads.first(where: { $0.drivenId == id }) { return t.id }
        return id
    }

    func openSubagentThread(_ id: String) {
        showNewThread = false
        showSettings = false
        showSearch = false
        showAlerts = false
        showTasks = false
        chatFullscreen = false
        approvalSheet = nil
        tab = .threads
        pendingOpen = nil
        workspacePath = [id]
    }

    func openThread(_ id: String) {
        showNewThread = false
        showSettings = false
        showSearch = false
        showAlerts = false
        showTasks = false
        chatFullscreen = false
        approvalSheet = nil
        tab = .threads
        let rid = resolveThreadID(id)
        pendingOpen = thread(rid) == nil ? id : nil
        workspacePath = [rid]
    }

    private var presenceTask: Task<Void, Never>?

    /// Tells the daemon the app is open, so Bark pushes wait while the app alerts by itself; it lapses after 90 s.
    func setForeground(_ active: Bool) {
        presenceTask?.cancel()
        appActive = active
        setRemoteForeground(active)
        if active {
            Task { await loadNeedsYou() }
            presenceTask = Task {
                while !Task.isCancelled {
                    _ = try? await APIClient.shared.post("/api/push/presence", body: ["active": true])
                    try? await Task.sleep(for: .seconds(30))
                }
            }
        } else {
            let bg = BackgroundTask("presence")
            Task { _ = try? await APIClient.shared.post("/api/push/presence", body: ["active": false]); bg.end() }
        }
    }

    /// Routes a tapped notification: a thread chat, or Approvals with that request in view.
    func open(_ route: NotifyRoute) {
        switch route {
        case .thread(let id): openThread(id)
        case .approvals(let id):
            showNewThread = false
            approvalSheet = nil
            focusApproval = id
            needsRecent = false
            tab = .approvals
        case .alerts:
            showNewThread = false
            approvalSheet = nil
            needsRecent = true
            tab = .approvals
        case .web(let u):
            UIApplication.shared.open(u)
        case .task(let id):
            showNewThread = false
            approvalSheet = nil
            openTaskID = id
            showTasks = true
        }
    }

    /// Does this session have a registered tmux pane we can drive? (agentId == session id)
    func hasPane(_ sessionID: String) -> Bool { panesByID[sessionID] != nil }

    /// The chain a session belongs to, or nil if it isn't linked to any other.
    func chain(for id: String) -> Chain? {
        guard let key = chainOf[id] else { return nil }
        return chains.first { $0.id == key }
    }

    // MARK: Lifecycle

    func start() {
        connect()
        startNeedsYouPoll()
    }

    // MARK: Needs you

    /// Polls /api/needs-you every 3 s while active and connected (30 s when the daemon pushes changes), and every 12 s while the live socket is down
    /// (REST can work when the socket does not); stops on a 404.
    private func startNeedsYouPoll() {
        needsYouPoll?.cancel()
        needsYouPoll = Task { [weak self] in
            var tick = 0
            while !Task.isCancelled {
                guard let self else { return }
                tick += 1
                let live = self.connection == .connected
                let due = live ? (!self.needsYouPush || tick % 10 == 0) : tick % 4 == 0
                if self.appActive, self.needsYouSupported != false, due { await self.loadNeedsYou() }
                try? await Task.sleep(nanoseconds: 3_000_000_000)
            }
        }
    }

    /// Load order: a response older than one already applied, or one that started before a local removal, is dropped.
    /// Set when the daemon announces needs-you events; the poll then runs every 30 s as a fallback.
    @ObservationIgnored private var needsYouPush = false
    /// The daemon sends {kind:"thread"} for open threads; loops then wait for it instead of polling.
    @ObservationIgnored private(set) var threadPush = false
    @ObservationIgnored let threadWake = ThreadWake()
    /// Bumped on each {kind:"board"} event; the Tasks screen reloads on it.
    var boardTick = 0
    /// Bumped on resume; Tasks and Usage reload on it.
    var resumeTick = 0
    /// Bumped on WS snapshot, thread push enable, or foreground resume so ViewingReport re-registers.
    var viewingEpoch = 0
    @ObservationIgnored private var needsYouSeq = 0
    @ObservationIgnored private var needsYouApplied = 0
    @ObservationIgnored private var needsYouRemovals = 0

    private struct SuppressedNeed {
        var at: Date
        var until: Date
        var promptKey: String?
    }
    @ObservationIgnored private var suppressedNeeds: [String: SuppressedNeed] = [:]

    private static func usesPromptKeyID(_ pk: String) -> Bool {
        pk.hasPrefix("cursor-wait:") || pk.hasPrefix("claude-wait:") || pk.hasPrefix("cursor-resume:")
    }

    static func needDropId(key: String, promptKey: String?) -> String {
        if let pk = promptKey, !pk.isEmpty, usesPromptKeyID(pk) { return "pk:\(pk)" }
        return "k:\(key)"
    }

    func loadNeedsYou() async {
        needsYouSeq += 1
        let mine = needsYouSeq, removals = needsYouRemovals, t0 = Date()
        do {
            let r = try await APIClient.shared.needsYou()
            guard mine > needsYouApplied, removals == needsYouRemovals else { return }
            needsYouApplied = mine
            let now = Date()
            let raw = r.items ?? []
            let byId = Dictionary(raw.map { (Self.needDropId(key: $0.key, promptKey: $0.promptKey), $0) }, uniquingKeysWith: { _, b in b })
            for (k, entry) in suppressedNeeds {
                let cur = byId[k]
                if now >= entry.until { suppressedNeeds.removeValue(forKey: k) }
                else if cur == nil, t0 >= entry.at { suppressedNeeds.removeValue(forKey: k) }
                else if let cur, let ep = entry.promptKey, !ep.isEmpty, let cp = cur.promptKey, !cp.isEmpty, cp != ep {
                    suppressedNeeds.removeValue(forKey: k)
                }
            }
            let items = raw.filter { it in
                guard let entry = suppressedNeeds[Self.needDropId(key: it.key, promptKey: it.promptKey)], now < entry.until else { return true }
                if let ep = entry.promptKey, !ep.isEmpty, let cp = it.promptKey, !cp.isEmpty, cp != ep { return true }
                return false
            }
            needsYouSupported = true
            notifyNeeds(items)
            needsYouList = items
            needsYouAt = now
            needsYouTotal = items.count < raw.count ? items.count : (r.count ?? items.count)
        } catch let e as APIError where e.status == 404 {
            guard mine > needsYouApplied else { return }
            needsYouSupported = false
            needsYouList = nil
        } catch {
            // Keep the last list through a network blip.
        }
    }

    /// Reloads the list shortly after a live event, so bursts make one request.
    private func soonNeedsYou() {
        guard needsYouSupported == true, needsYouSoon == nil else { return }
        needsYouSoon = Task { [weak self] in
            try? await Task.sleep(nanoseconds: 400_000_000)
            guard let self, !Task.isCancelled else { return }
            self.needsYouSoon = nil
            await self.loadNeedsYou()
        }
    }

    /// Removes an answered item at once; the next load confirms it.
    private func pruneNeedsYou(_ match: (NeedsYouItem) -> Bool) {
        guard let list = needsYouList else { return }
        needsYouRemovals += 1 // a load already on the way still holds the removed item
        let next = list.filter { !match($0) }
        if next.count != list.count {
            needsYouTotal = max(0, needsYouTotal - (list.count - next.count))
            needsYouList = next
        }
    }

    private static func isNotifiableNeed(_ it: NeedsYouItem) -> Bool {
        switch it.kind {
        case "prompt", "question", "approval": return true
        case "error": return it.promptKey?.hasPrefix("cursor-resume:") == true
        default: return false
        }
    }

    /// One alert per prompt, question, approval, or resumable Cursor stop; clears when the item leaves.
    private func notifyNeeds(_ items: [NeedsYouItem]) {
        let eligibleNow = items.filter(Self.isNotifiableNeed)
        let now = Set(eligibleNow.map { Self.needDropId(key: $0.key, promptKey: $0.promptKey) })
        let before = Set((needsYouList ?? []).filter(Self.isNotifiableNeed).map { Self.needDropId(key: $0.key, promptKey: $0.promptKey) })
        for id in before.subtracting(now) { clearApprovalNotification(id) }
        for it in eligibleNow {
            let dropID = Self.needDropId(key: it.key, promptKey: it.promptKey)
            let who = agentName(it.agent ?? "")
            let chatTarget = threadID(of: it) ?? it.sessionId
            switch it.kind {
            case "prompt", "question":
                guard let sid = it.sessionId, !sid.isEmpty else { continue }
                guard notifsReady, !notifiedApprovals.contains(dropID) else { continue }
                notifiedApprovals.insert(dropID)
                let dedupKey = (it.promptKey?.isEmpty == false ? it.promptKey! : it.key)
                if showsChat(chatTarget) || bannerShown(dedupKey) { continue }
                Notifier.shared.sessionAsk(
                    id: dropID,
                    sessionID: sid,
                    question: it.kind == "question",
                    title: it.kind == "question" ? "\(who) is asking" : "\(who) needs permission",
                    body: it.displayTitle,
                    promptKey: it.promptKey,
                    itemKind: it.kind
                )
            case "approval":
                guard let a = approvalsByID[it.key] ?? it.approval else { continue }
                guard notifsReady, !notifiedApprovals.contains(dropID) else { continue }
                notifiedApprovals.insert(dropID)
                if showsChat(chatTarget) || bannerShown(a.id) { continue }
                let title = a.kind == "question" ? "\(who) is asking"
                    : a.kind == "plan" ? "\(who) has a plan ready"
                    : "\(who) needs approval"
                let body = a.summary.isEmpty ? it.displayTitle : a.summary
                if !a.highRisk, a.kind == "permission", (a.options ?? []).isEmpty {
                    Notifier.shared.permissionAsk(id: dropID, title: title, body: body, approvalID: a.id, itemKind: "approval")
                } else {
                    Notifier.shared.approvalAsk(id: dropID, title: title, body: body, approvalID: a.id, itemKind: "approval")
                }
            case "error":
                guard let sid = it.sessionId ?? it.threadId, !sid.isEmpty else { continue }
                guard notifsReady, !notifiedApprovals.contains(dropID) else { continue }
                notifiedApprovals.insert(dropID)
                let dedupKey = (it.promptKey?.isEmpty == false ? it.promptKey! : it.key)
                if showsChat(chatTarget) || bannerShown(dedupKey) { continue }
                Notifier.shared.resumeAsk(
                    id: dropID,
                    sessionID: sid,
                    title: "\(who) stopped",
                    body: it.displayTitle,
                    promptKey: it.promptKey,
                    canResume: it.answerable
                )
            default:
                break
            }
        }
    }

    /// When the app went to the background; nil while it has not.
    var backgroundAt: Date?

    /// Back in the foreground: a short trip keeps the socket after a ping probe, and refreshes right away.
    func resume() {
        let away = backgroundAt.map { Date().timeIntervalSince($0) } ?? 0
        backgroundAt = nil
        resumeTick &+= 1
        viewingEpoch &+= 1
        setRemoteForeground(true)
        threadWake.wakeAll()
        if connection == .connected, live != nil, away < 30 {
            live?.probeOrReconnect()
            Task { await loadNeedsYou(); await refreshThreadsIfStale(5); await loadAlerts() }
        } else {
            connect()
        }
    }

    func connect() {
        // Items that came while away are already in Notification Center: hydrate marks them seen first.
        notifsReady = false
        live?.stop()
        if needsYouSupported == false { needsYouSupported = nil }
        connection = .connecting
        let conn = LiveConnection(
            onEvent: { [weak self] ev in self?.apply(ev) },
            onState: { [weak self] st in
                guard let self else { return }
                self.connection = st
                // A dropped socket sends no pushes; fall back to polling and wake waiting feeds now.
                if st != .connected { self.threadPush = false; self.needsYouPush = false; self.threadWake.wakeAll() }
            }
        )
        live = conn
        conn.start()
        Task {
            await hydrate()
            startAlertStream()
        }
    }

    /// Pull full snapshots via REST so initial state is complete regardless of
    /// what the socket replays.
    func hydrate() async {
        do {
            async let s = APIClient.shared.sessions()
            async let p = APIClient.shared.permissions()
            async let t = APIClient.shared.talks()
            async let pn = APIClient.shared.panes()
            let (sessions, perms, talks, panes) = try await (s, p, t, pn)
            // A full list: ended sessions go, so none lingers as "awaiting".
            sessionsByID = Dictionary(sessions.map { ($0.id, $0) }, uniquingKeysWith: { _, b in b })
            // A duplicate id from the daemon must not crash the app.
            permissionsByID = Dictionary(perms.map { ($0.id, $0) }, uniquingKeysWith: { _, b in b })
            talksByID = Dictionary(talks.map { ($0.id, $0) }, uniquingKeysWith: { _, b in b })
            panesByID = Dictionary(panes.map { ($0.id, $0) }, uniquingKeysWith: { _, b in b })
            lastError = nil
        } catch {
            lastError = error.localizedDescription
        }
        await fetchChains()
        await loadApprovals()
        await loadNeedsYou()
        await loadThreads()
        await loadAlerts()
        // Treat everything pending right now as already-seen so we only alert on
        // approvals that arrive *after* this point (avoids a burst on launch /
        // reconnect), then arm notifications.
        notifiedApprovals.formUnion(permissionsByID.keys)
        notifiedApprovals.formUnion(awaitingSessions.map { $0.id })
        notifiedApprovals.formUnion(needsYouItems.compactMap(\.sessionId))
        notifiedApprovals.formUnion(needsYouItems.map { Self.needDropId(key: $0.key, promptKey: $0.promptKey) })
        notifsReady = true
    }

    func loadApprovals() async {
        do {
            let r = try await APIClient.shared.approvals()
            var next = Dictionary((r.pending ?? []).map { ($0.id, $0) }, uniquingKeysWith: { _, b in b })
            #if DEBUG
            for (k, v) in approvalsByID where k.hasPrefix("sample-") { next[k] = v }
            #endif
            approvalsByID = next
            for (id, p) in pendingDecisions where p.phase == .waiting && next[id] == nil {
                decisionTimers.removeValue(forKey: id)?.cancel()
                pendingDecisions.removeValue(forKey: id)
            }
        } catch {
            // An older daemon has no /api/approvals; the other tabs still work.
        }
    }

    func loadThreads() async {
        lastThreadsLoad = Date()
        do {
            let r = try await APIClient.shared.threadsCompact()
            let recent = r.threads ?? []
            let ids = Set(recent.map(\.id))
            let keep = olderLoaded.filter { !ids.contains($0.id) }
            olderLoaded = keep
            threads = recent + keep
            threadOf = r.threadOf ?? [:]
            olderCount = max(0, (r.older ?? 0) - keep.count)
            #if DEBUG
            if DebugRoute.sample { threads.insert(DebugRoute.sampleThread, at: 0) }
            #endif
            threadsError = nil
            threadsLoaded = true
            if let p = pendingOpen, workspacePath.first.map({ $0 == p || $0 == resolveThreadID(p) }) == true {
                let rid = resolveThreadID(p)
                if thread(rid) != nil {
                    pendingOpen = nil
                    if workspacePath.first != rid { workspacePath[0] = rid }
                }
            }
        } catch {
            threadsError = error.localizedDescription
            #if DEBUG
            if DebugRoute.sample, thread(DebugRoute.sampleThread.id) == nil { threads.insert(DebugRoute.sampleThread, at: 0); threadsError = nil }
            #endif
        }
    }

    func loadOlderThreads() async {
        guard !loadingOlder, olderCount > 0 else { return }
        guard let before = threads.map(\.lastAt).min() else { return }
        loadingOlder = true
        defer { loadingOlder = false }
        do {
            let r = try await APIClient.shared.threadsOlder(before: before, limit: 200)
            let have = Set(threads.map(\.id))
            let page = (r.threads ?? []).filter { !have.contains($0.id) }
            olderLoaded += page
            threads += page
            if let m = r.threadOf { threadOf.merge(m) { _, new in new } }
            olderCount = page.isEmpty ? 0 : (r.older ?? 0)
        } catch {
            threadsError = error.localizedDescription
        }
    }

    /// The list is large (megabytes on a busy Mac), so events reload it at most every 15 s.
    private func soonThreads() {
        guard threadsReload == nil else { return }
        let wait = max(2.5, 15 - Date().timeIntervalSince(lastThreadsLoad))
        threadsReload = Task { [weak self] in
            try? await Task.sleep(nanoseconds: UInt64(wait * 1_000_000_000))
            guard let self, !Task.isCancelled else { return }
            self.threadsReload = nil
            await self.loadThreads()
        }
    }

    /// Reloads the thread list when it is older than `maxAge` seconds.
    func refreshThreadsIfStale(_ maxAge: TimeInterval = 15) async {
        if Date().timeIntervalSince(lastThreadsLoad) >= maxAge { await loadThreads() }
    }

    func applyDecision(_ a: Approval) {
        if a.isPending { approvalsByID[a.id] = a } else { dropApproval(a.id) }
    }

    func dropApproval(_ id: String) {
        if pendingDecisions[id]?.phase == .waiting {
            decisionTimers.removeValue(forKey: id)?.cancel()
            pendingDecisions.removeValue(forKey: id)
        }
        approvalsByID.removeValue(forKey: id)
        pruneNeedsYou { $0.kind == "approval" && $0.key == id }
        clearApprovalNotification(Self.needDropId(key: id, promptKey: nil))
    }

    private enum Wave5ApprovalError: LocalizedError {
        case answeredElsewhere
        case daemonRejected(String)
        case invalidID

        var errorDescription: String? {
            switch self {
            case .answeredElsewhere: return "Answered elsewhere."
            case .daemonRejected(let s): return "Cursor daemon did not accept response (\(s))."
            case .invalidID: return "Invalid approval id."
            }
        }
    }

    /// Sends a decision and applies the daemon's answer; the POST may finish after the app leaves the screen.
    func decide(_ a: Approval, _ body: DecideBody) async throws {
        let bg = BackgroundTask("decide \(a.id)")
        defer { bg.end() }
        if a.isWave5Approval {
            try await resolveWave5Approval(a, body)
            dropApproval(a.id)
            await loadNeedsYou()
            return
        }
        let r = try await APIClient.shared.decide(a.id, body)
        if let r { applyDecision(r) } else { dropApproval(a.id) }
    }

    // Routes Wave 5 approvals over JSON-body endpoints so slash IDs, structured answers, and receipt status stay intact.
    private func resolveWave5Approval(_ a: Approval, _ body: DecideBody) async throws {
        let allow = body.behavior == "allow"

        if a.id.hasPrefix("codex-hook:") {
            let permID = String(a.id.dropFirst("codex-hook:".count))
            guard !permID.isEmpty else { throw Wave5ApprovalError.invalidID }
            do {
                try await APIClient.shared.codexHooksResolve(id: permID, allow: allow, message: body.message)
                return
            } catch let e as APIError where e.status == 404 && e.localizedDescription.localizedCaseInsensitiveContains("codex hook permission request not found") {
                throw Wave5ApprovalError.answeredElsewhere
            }
        }

        if a.id.hasPrefix("codex-bridge:") {
            let rest = String(a.id.dropFirst("codex-bridge:".count))
            guard let sep = rest.firstIndex(of: ":"),
                  let pid = Int(String(rest[..<sep])), pid > 0 else {
                throw Wave5ApprovalError.invalidID
            }
            let reqKey = String(rest[rest.index(after: sep)...])
            guard !reqKey.isEmpty else { throw Wave5ApprovalError.invalidID }
            let st = try await APIClient.shared.codexBridgeStatus()
            for entry in st.bridges ?? [] {
                guard entry.meta.pid == pid, let bs = entry.status else { continue }
                for ap in bs.pendingApprovals ?? [] {
                    let key = (ap.key?.isEmpty == false ? ap.key! : nil) ?? codexBridgeIDKey(ap.requestId)
                    guard key == reqKey else { continue }
                    try await APIClient.shared.codexBridgeAction(
                        socketPath: entry.meta.socketPath,
                        action: .resolveApproval,
                        requestId: ap.requestId.anyValue,
                        decision: allow ? "accept" : "decline"
                    )
                    return
                }
            }
            throw Wave5ApprovalError.answeredElsewhere
        }

        if a.id.hasPrefix("cursor-daemon:") {
            let rest = String(a.id.dropFirst("cursor-daemon:".count))
            guard let sep = rest.firstIndex(of: ":") else { throw Wave5ApprovalError.invalidID }
            let sessID = String(rest[..<sep])
            let interID = String(rest[rest.index(after: sep)...])
            guard !sessID.isEmpty, !interID.isEmpty else { throw Wave5ApprovalError.invalidID }

            let list = try await APIClient.shared.cursorDaemonInteractions(sessionId: sessID)
            let flatHit = list.pending?.first(where: { $0.sessionId == sessID && $0.interaction.interactionId == interID })
            guard let match = flatHit?.interaction ?? list.bySession?[sessID]?.first(where: { $0.interactionId == interID }) else {
                throw Wave5ApprovalError.answeredElsewhere
            }

            let rawKind = (flatHit?.kind?.isEmpty == false ? flatHit!.kind! : nil) ?? match.inferredKind
            let qid = match.interactionQuery?.id
            var payload: [String: Any] = ["sessionId": sessID, "interactionId": interID]
            if let qid { payload["queryId"] = Int(qid) }

            switch rawKind {
            case "askQuestionInteractionQuery":
                if allow {
                    let items: [[String: Any]]
                    if let structured = body.cursorAnswers, !structured.isEmpty {
                        items = structured.map(\.dict)
                    } else if let ans = body.answers, !ans.isEmpty {
                        items = ans.map { ["questionId": $0.key, "freeformText": $0.value] }
                    } else {
                        items = []
                    }
                    payload["kind"] = "ask_question"
                    payload["approved"] = true
                    payload["answers"] = items
                } else {
                    let reason = (body.message?.isEmpty == false ? body.message! : nil) ?? "The user declined to answer."
                    var resp: [String: Any] = [
                        "askQuestionInteractionResponse": [
                            "result": ["rejected": ["reason": reason]]
                        ]
                    ]
                    if let qid { resp["id"] = Int(qid) }
                    payload["response"] = resp
                }
            case "createPlanRequestQuery":
                payload["kind"] = "create_plan"
                payload["approved"] = allow
                if allow, let uri = a.planUri ?? match.interactionQuery?.createPlanRequestQuery?.args?.planUri, !uri.isEmpty {
                    payload["planUri"] = uri
                }
                if !allow {
                    payload["reason"] = (body.message?.isEmpty == false ? body.message! : nil) ?? "User rejected plan"
                }
            case "switchModeRequestQuery":
                payload["kind"] = "switch_mode"
                payload["approved"] = allow
                if !allow {
                    payload["reason"] = (body.message?.isEmpty == false ? body.message! : nil) ?? "User rejected mode switch"
                }
            case "mcpAuthRequestQuery":
                payload["kind"] = "mcp_auth"
                payload["approved"] = allow
                if !allow {
                    payload["reason"] = (body.message?.isEmpty == false ? body.message! : nil) ?? "User rejected MCP auth"
                }
            case "webSearchRequestQuery":
                payload["kind"] = "web_search"
                payload["approved"] = allow
                if !allow {
                    payload["reason"] = (body.message?.isEmpty == false ? body.message! : nil) ?? "User rejected web search"
                }
            case "webFetchRequestQuery":
                payload["kind"] = "web_fetch"
                payload["approved"] = allow
                if !allow {
                    payload["reason"] = (body.message?.isEmpty == false ? body.message! : nil) ?? "User rejected web fetch"
                }
            case "mcpElicitation":
                payload["mcpElicitationResponse"] = ["action": allow ? "ACTION_ACCEPT" : "ACTION_DECLINE"]
            default:
                payload["kind"] = "exec_approval"
                payload["approved"] = allow
                if let msg = body.message, !msg.isEmpty { payload["reason"] = msg }
                if allow, body.always == true, let entries = match.execApproval?.offeredAllowlistEntries, !entries.isEmpty {
                    payload["allowlist"] = entries
                }
            }

            let resp: CursorDaemonRespondResponse
            do {
                resp = try await APIClient.shared.cursorDaemonRespond(body: payload)
            } catch let e as APIError where e.status == 409 {
                throw Wave5ApprovalError.answeredElsewhere
            }
            switch classifyCursorDaemonStatus(resp.resolvedStatus) {
            case .accepted:
                return
            case .elsewhere:
                throw Wave5ApprovalError.answeredElsewhere
            case .rejected:
                throw Wave5ApprovalError.daemonRejected(resp.resolvedStatus ?? "unspecified")
            }
        }

        throw Wave5ApprovalError.invalidID
    }

    static let undoWindow: TimeInterval = 3

    /// Holds a decision for the undo window before posting; Undo cancels it cleanly.
    func queueDecision(_ a: Approval, _ body: DecideBody, label: String) {
        guard pendingDecisions[a.id] == nil else { return }
        decisionErrors[a.id] = nil
        pendingDecisions[a.id] = PendingDecision(approval: a, body: body, label: label, start: Date())
        let id = a.id
        let ns = UInt64(Self.undoWindow * 1_000_000_000)
        decisionTimers[id]?.cancel()
        decisionTimers[id] = Task { [weak self] in
            try? await Task.sleep(nanoseconds: ns)
            guard !Task.isCancelled else { return }
            self?.flushDecision(id)
        }
    }

    func undoDecision(_ id: String) {
        guard pendingDecisions[id]?.phase == .waiting else { return }
        decisionTimers.removeValue(forKey: id)?.cancel()
        pendingDecisions.removeValue(forKey: id)
    }

    /// Posts a held decision now: when its time runs out, its card leaves the screen, or the app leaves the foreground.
    func flushDecision(_ id: String) {
        guard var p = pendingDecisions[id], p.phase == .waiting else { return }
        decisionTimers.removeValue(forKey: id)?.cancel()
        p.phase = .sending
        pendingDecisions[id] = p
        #if DEBUG
        if id.hasPrefix("sample-") {
            Task {
                try? await Task.sleep(nanoseconds: 600_000_000)
                finishDecision(id, ok: true, behavior: p.body.behavior)
            }
            return
        }
        #endif
        Task {
            do {
                try await decide(p.approval, p.body)
                finishDecision(id, ok: true, behavior: p.body.behavior)
            } catch Wave5ApprovalError.answeredElsewhere {
                decisionErrors[id] = "Answered elsewhere."
                finishDecision(id, ok: false, behavior: p.body.behavior)
                dropApproval(id)
                await loadApprovals()
                await loadNeedsYou()
            } catch let e as APIError where e.status == 409 {
                decisionErrors[id] = "Answered elsewhere."
                finishDecision(id, ok: false, behavior: p.body.behavior)
                dropApproval(id)
                await loadApprovals()
                await loadNeedsYou()
            } catch {
                decisionErrors[id] = error.localizedDescription
                finishDecision(id, ok: false, behavior: p.body.behavior)
                await restoreNeedsYou(key: id)
            }
        }
    }

    func flushPendingDecisions() {
        for id in pendingDecisions.keys { flushDecision(id) }
    }

    private func finishDecision(_ id: String, ok: Bool, behavior: String) {
        let haptic = UINotificationFeedbackGenerator()
        if ok {
            pendingDecisions[id]?.phase = .sent
            haptic.notificationOccurred(behavior == "allow" ? .success : .warning)
            Task {
                try? await Task.sleep(nanoseconds: 2_000_000_000)
                if pendingDecisions[id]?.phase == .sent { pendingDecisions.removeValue(forKey: id) }
            }
        } else {
            pendingDecisions.removeValue(forKey: id)
            haptic.notificationOccurred(.error)
        }
    }

    /// Folders of recent threads, newest first (NewThread.tsx useRecentFolders).
    func recentFolders(_ n: Int = 12) -> [String] {
        var seen: [String: Int64] = [:]
        for t in threads where !t.cwd.isEmpty { seen[t.cwd] = max(seen[t.cwd] ?? 0, t.lastAt) }
        return seen.sorted { $0.value > $1.value }.prefix(n).map(\.key)
    }

    func newThread(in folder: String? = nil) {
        newThreadFolder = folder
        showNewThread = true
    }

    func loadOrchAgents() async {
        if let a = try? await APIClient.shared.orchAgents(), !a.isEmpty { orchAgents = a }
        struct Profiles: Decodable { struct P: Decodable { var name: String; var dir: String; var account: String?; var `default`: Bool?; var models: [ModelOption]? }; var profiles: [P]? }
        if let r = try? await APIClient.shared.get("/api/claude/profiles", as: Profiles.self) {
            let rows = r.profiles ?? []
            claudeLogins = rows.map { ClaudeLogin(name: $0.name, dir: $0.dir, account: $0.account ?? "", isDefault: $0.default == true || $0.name.isEmpty, models: $0.models ?? []) }
            claudeDirs = Dictionary(rows.filter { !$0.name.isEmpty }.map { ($0.name, $0.dir) }, uniquingKeysWith: { a, _ in a })
        }
    }

    /// Child threads of a thread row (parentThread links).
    func childThreads(of id: String) -> [V3Thread] {
        threads.filter { $0.parentThread == id }.sorted { $0.lastAt > $1.lastAt }
    }

    // MARK: Alerts

    func loadAlerts() async {
        do {
            let r = try await APIClient.shared.alerts()
            let list = (r.items ?? []).sorted { $0.at > $1.at }
            alerts = list
            settleDoneWatches(list)
            // Banners for alerts answered or read elsewhere while the app slept.
            for a in list where a.isRead || (a.resolved ?? false) { Notifier.shared.clearAlert(id: a.id) }
            lastAlertID = max(lastAlertID, list.compactMap { Int64($0.id) }.max() ?? 0)
            alertsError = nil
        } catch {
            alertsError = error.localizedDescription
        }
    }

    func markAlertsRead(_ ids: [String]) async {
        let unread = ids.filter { id in alerts.contains { $0.id == id && !$0.isRead } }
        guard !unread.isEmpty else { return }
        for i in alerts.indices where unread.contains(alerts[i].id) { alerts[i].read = true }
        try? await APIClient.shared.markAlertsRead(ids: unread)
    }

    func markAllAlertsRead() async {
        for i in alerts.indices { alerts[i].read = true }
        try? await APIClient.shared.markAlertsRead(all: true)
    }

    private func receiveAlert(_ a: AlertItem) {
        if let n = Int64(a.id) { lastAlertID = max(lastAlertID, n) }
        if let i = alerts.firstIndex(where: { $0.id == a.id }) {
            alerts[i] = a
            if a.isRead || (a.resolved ?? false) { Notifier.shared.clearAlert(id: a.id) }
            return
        }
        alerts.insert(a, at: 0)
        if alerts.count > 300 { alerts.removeLast(alerts.count - 300) }
        // Alert only for fresh needs-you items; a reconnect replays older ones.
        let fresh = Int64(Date().timeIntervalSince1970 * 1000) - a.at < 120_000
        let looking = showsChat(a.threadId)
        let canShow = !(a.quiet ?? false) && !(a.atMac ?? false) && !(a.resolved ?? false) && fresh && !looking
        // The bell is spent only when its banner shows or the user already looks at the chat.
        let watched = (canShow || (fresh && looking)) && a.kind == "finished" && takeDoneWatch(a.threadId)
        let dedupKey = (a.promptKey?.isEmpty == false ? a.promptKey : nil)
            ?? (a.approvalId?.isEmpty == false ? a.approvalId : nil)
            ?? (a.sessionId?.isEmpty == false ? a.sessionId : nil)
            ?? a.threadId
        if canShow, !((a.kind == "needs-you" || a.subkind == "cursor-stopped") && bannerShown(dedupKey)) {
            var kind = NotifyKind.from(alertKind: a.kind)
            if kind == .needsYou, let t = a.threadId, approvals.contains(where: { threadID(of: $0) == resolveThreadID(t) && $0.kind == "question" }) {
                kind = .question
            }
            var allowQuickAction = false
            if a.subkind == "approval", let aid = a.approvalId, !aid.isEmpty {
                if a.highRisk == true || a.hasOptions == true {
                    allowQuickAction = false
                } else if let ap = approvals.first(where: { $0.id == aid }) {
                    allowQuickAction = !ap.highRisk && ap.kind == "permission" && (ap.options ?? []).isEmpty
                } else if a.highRisk == false && a.hasOptions == false {
                    allowQuickAction = true
                }
            }
            Notifier.shared.alert(
                id: a.id,
                kind: kind,
                title: a.title,
                body: a.body ?? "",
                threadId: a.threadId,
                url: a.url,
                prompt: a.prompt ?? false,
                force: watched,
                sessionId: a.sessionId,
                approvalId: a.approvalId,
                promptKey: a.promptKey,
                subkind: a.subkind,
                allowQuickAction: allowQuickAction
            )
        }
    }

    /// Follows GET /api/notify/stream (SSE) and reconnects with ?after= the last seen id.
    func startAlertStream() {
        alertStream?.cancel()
        alertStream = Task { [weak self] in
            var attempt = 0
            while !Task.isCancelled {
                guard let self else { return }
                let began = Date()
                do {
                    try await self.readAlertStream()
                    // A stream that closes at once must not reconnect every 2 s for ever.
                    attempt = Date().timeIntervalSince(began) > 5 ? 0 : attempt + 1
                } catch let e as APIError where e.status == 404 {
                    return  // an older daemon without the notification centre
                } catch {
                    attempt += 1
                }
                if Task.isCancelled { return }
                let delay = min(Double(max(attempt, 1)) * 2, 30)
                try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            }
        }
    }

    private func readAlertStream() async throws {
        let req = try APIClient.shared.streamRequest("/api/notify/stream?after=\(lastAlertID)")
        let (bytes, resp) = try await streamSession.bytes(for: req)
        if let http = resp as? HTTPURLResponse, !(200..<300).contains(http.statusCode) {
            throw APIError(message: "HTTP \(http.statusCode)", status: http.statusCode)
        }
        // Each event is one "data:" line of JSON, so the blank separator lines are not needed.
        for try await line in bytes.lines {
            if Task.isCancelled { return }
            guard line.hasPrefix("data:") else { continue }
            let json = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
            guard let d = json.data(using: .utf8),
                  let a = try? JSONDecoder().decode(AlertItem.self, from: d) else { continue }
            receiveAlert(a)
        }
    }

    /// True while the app is open on this chat: a banner about it would repeat what is on screen.
    private func showsChat(_ id: String?) -> Bool {
        guard let id, appActive, tab == .threads, let open = workspacePath.last else { return false }
        return open == resolveThreadID(id)
    }

    /// The daemon's alert and the app's own needs-you check can both see one prompt; one banner per session per 20 s.
    private var bannerAt: [String: Date] = [:]
    private func bannerShown(_ id: String?) -> Bool {
        guard let id else { return false }
        if let t = bannerAt[id], Date().timeIntervalSince(t) < 20 { return true }
        bannerAt[id] = Date()
        return false
    }

    /// Fire a distinct-tune notification for a new approval ask, once per id.
    private func maybeNotifyApproval(id: String, title: String, body: String, session: Bool = false, question: Bool = false) {
        guard notifsReady, !notifiedApprovals.contains(id) else { return }
        notifiedApprovals.insert(id)
        if session && (showsChat(id) || bannerShown(id)) { return }
        if session {
            Notifier.shared.sessionAsk(sessionID: id, question: question, title: title, body: body,
                                       itemKind: question ? "question" : "prompt")
        } else {
            Notifier.shared.permissionAsk(id: id, title: title, body: body, itemKind: "mcp")
        }
    }

    private func clearApprovalNotification(_ id: String) {
        notifiedApprovals.remove(id)
        Notifier.shared.clear(id: id)
    }

    /// Refresh the linkage graph. Chains aren't pushed over the socket (they're
    /// derived from the whole session set), so recompute on hydrate and on demand.
    func fetchChains() async {
        guard let r = try? await APIClient.shared.chains() else { return }
        chains = r.chains ?? []
        chainOf = r.chainOf ?? [:]
        spawnParent = r.spawnParent ?? [:]
        spawnChildren = r.spawnChildren ?? [:]
    }

    func loadReviewTasks() async {
        guard let t = try? await APIClient.shared.boardTasks() else { return }
        reviewTasks = t.filter { $0.status == "review" }.count
    }

    // MARK: Event application

    private func apply(_ ev: WSEvent) {
        switch ev {
        case .snapshot(let list):
            sessionsByID = Dictionary(list.map { ($0.id, $0) }, uniquingKeysWith: { _, b in b })
            needsYouPush = false
            threadPush = false
            viewingEpoch &+= 1
            threadWake.wakeAll()
            Task { await loadApprovals() }
            Task { await loadReviewTasks() }
            soonThreads()
            soonNeedsYou()
        case .upsert(let s):
            let prev = sessionsByID[s.id]
            sessionsByID[s.id] = s
            let awaiting = s.state == .awaitingPermission || s.state == .awaitingInput
            soonThreads()
            if prev?.state != s.state { soonNeedsYou() }
            // With /api/needs-you the list raises the alerts; a held hook approval raises its own.
            let held = approvalsByID.values.contains { $0.sessionId == s.id }
            if needsYouSupported == true {
                if !awaiting { clearApprovalNotification(s.id) }
            } else if awaiting, prev?.state != s.state, !held {
                maybeNotifyApproval(
                    id: s.id,
                    title: s.state == .awaitingPermission ? "\(agentName(s.tool)) needs permission" : "\(agentName(s.tool)) is asking",
                    body: s.headline, session: true, question: s.state == .awaitingInput)
            } else if !awaiting {
                clearApprovalNotification(s.id)
            }
        case .remove(let id):
            sessionsByID.removeValue(forKey: id)
            clearApprovalNotification(id)
            pruneNeedsYou { $0.sessionId == id && $0.kind != "approval" }
            soonThreads()

        case .approval(let a):
            applyDecision(a)
            soonNeedsYou()
        case .approvalDone(let a):
            dropApproval(a.id)
            soonNeedsYou()

        case .permAdd(let r):
            permissionsByID[r.id] = r
            let where_ = r.cwd.map { " · \(($0 as NSString).lastPathComponent)" } ?? ""
            maybeNotifyApproval(id: r.id, title: "Approval needed", body: "\(humanToolName(r.toolName))\(where_)")
            soonNeedsYou()
        case .permRemove(let id):
            permissionsByID.removeValue(forKey: id)
            pruneNeedsYou { $0.key == "perm:" + id }
            clearApprovalNotification(id)

        case .paneRegister(let r), .paneName(let r):
            panesByID[r.agentId] = r
        case .paneForget(let id):
            panesByID.removeValue(forKey: id)

        case .talkRequest(let t), .talkResolved(let t):
            talksByID[t.id] = t

        case .cursor(let key, let state):
            if !key.isEmpty, let state { cursorChats[key] = state }
            var info: [String: Any] = ["key": key]
            if let state { info["state"] = state }
            NotificationCenter.default.post(name: .cursorChatUpdated, object: nil, userInfo: info)
        case .claudeDesk(let key, let state):
            if !key.isEmpty, let state { claudeDeskChats[key] = state }
            var info: [String: Any] = ["key": key]
            if let state { info["state"] = state }
            NotificationCenter.default.post(name: .claudeDeskUpdated, object: nil, userInfo: info)
        case .unknown(let kind):
            if kind == "login" || kind == "secret" { cardsTick &+= 1 }
            if kind == "claude-desk" {
                NotificationCenter.default.post(name: .claudeDeskUpdated, object: nil)
            }
            if kind == "board" {
                boardTick &+= 1
                Task { await loadReviewTasks() }
            }
        case .needsYou(let threads):
            needsYouPush = true
            if threads {
                let was = threadPush
                threadPush = true
                if !was { viewingEpoch &+= 1 }
            }
            soonNeedsYou()
            NotificationCenter.default.post(name: .needsYouUpdated, object: nil)
        case .thread(let id, let machine, let parts):
            threadWake.fire(machine.map { "@\($0):\(id)" } ?? id, parts)
        }
    }

    // MARK: Optimistic local removals (server also broadcasts, this hides lag)

    func dropPermission(_ id: String) {
        permissionsByID.removeValue(forKey: id)
        pruneNeedsYou { $0.key == "perm:" + id }
    }

    /// Drops an answered item at once and suppresses resurrection until cleared or ttl elapses.
    func dropNeedsYou(key: String, promptKey: String? = nil, ttl: TimeInterval = 8) {
        let now = Date()
        let isPK = promptKey.map { Self.usesPromptKeyID($0) } ?? false
        let cur = isPK
            ? needsYouList?.first(where: { $0.promptKey == promptKey })
            : needsYouList?.first(where: { $0.key == key })
        if let promptKey, !promptKey.isEmpty, let curPK = cur?.promptKey, !curPK.isEmpty, curPK != promptKey { return }
        let pk = promptKey ?? cur?.promptKey
        let sid = Self.needDropId(key: key, promptKey: pk)
        suppressedNeeds[sid] = SuppressedNeed(at: now, until: now + ttl, promptKey: pk)
        if let pk, Self.usesPromptKeyID(pk) {
            pruneNeedsYou { $0.promptKey == pk }
        } else {
            pruneNeedsYou { $0.key == key }
        }
    }

    /// Clears optimistic suppression for a failed action so the next load shows the item.
    func unsuppressNeedsYou(key: String, promptKey: String? = nil) {
        let sid = Self.needDropId(key: key, promptKey: promptKey)
        suppressedNeeds.removeValue(forKey: sid)
        suppressedNeeds.removeValue(forKey: "k:\(key)")
        if let pk = promptKey, !pk.isEmpty {
            suppressedNeeds.removeValue(forKey: "pk:\(pk)")
        }
        needsYouRemovals += 1
    }

    /// Clears optimistic suppression for a failed action and immediately reloads needs-you.
    func restoreNeedsYou(key: String, promptKey: String? = nil) async {
        unsuppressNeedsYou(key: key, promptKey: promptKey)
        await loadNeedsYou()
    }
}

extension Notification.Name {
    static let cursorChatUpdated = Notification.Name("am.cursorChatUpdated")
    static let claudeDeskUpdated = Notification.Name("am.claudeDeskUpdated")
    static let drivenQueueUpdated = Notification.Name("am.drivenQueueUpdated")
    static let needsYouUpdated = Notification.Name("am.needsYouUpdated")
}

struct TaskDraft: Identifiable, Equatable {
    let id = UUID()
    var title: String
    var body: String
    var cwd: String
}

/// Waits until an open thread changes or a time limit passes.
@MainActor
final class ThreadWake {
    private var gen: UInt64 = 0
    private var allGen: UInt64 = 0
    private var seen: [String: UInt64] = [:]
    private var waiters: [UUID: (ids: Set<String>, parts: Set<String>, cont: CheckedContinuation<Void, Never>)] = [:]

    func mark() -> UInt64 { gen }

    func fire(_ id: String, _ parts: [String]) {
        gen &+= 1
        if seen.count > 256 { seen.removeAll(keepingCapacity: true) }
        for p in parts { seen["\(id)\0\(p)"] = gen }
        for (k, w) in waiters where w.ids.contains(id) && !w.parts.isDisjoint(with: parts) { resume(k) }
    }

    func wait(_ ids: [String], _ parts: Set<String>, seconds: Double, since: UInt64? = nil) async {
        if let since {
            if allGen > since { return }
            for id in ids {
                for p in parts where (seen["\(id)\0\(p)"] ?? 0) > since { return }
            }
        }
        let key = UUID()
        let timer = Task { @MainActor in
            try? await Task.sleep(nanoseconds: UInt64(seconds * 1_000_000_000))
            self.resume(key)
        }
        await withTaskCancellationHandler {
            await withCheckedContinuation { c in waiters[key] = (Set(ids), parts, c) }
        } onCancel: {
            Task { @MainActor in self.resume(key) }
        }
        timer.cancel()
    }

    func wakeAll() {
        gen &+= 1
        allGen = gen
        for k in Array(waiters.keys) { resume(k) }
    }

    private func resume(_ k: UUID) { waiters.removeValue(forKey: k)?.cont.resume() }
}

struct PendingDecision {
    enum Phase { case waiting, sending, sent }
    var approval: Approval
    var body: DecideBody
    var label: String
    var start: Date
    var phase: Phase = .waiting
}

/// UIKit background time so a POST started just before the app is suspended still completes.
@MainActor
final class BackgroundTask {
    private var id: UIBackgroundTaskIdentifier = .invalid

    init(_ name: String) {
        id = UIApplication.shared.beginBackgroundTask(withName: name) { [weak self] in self?.end() }
    }

    func end() {
        guard id != .invalid else { return }
        UIApplication.shared.endBackgroundTask(id)
        id = .invalid
    }
}

/// One selectable model of an agent or Claude login (id goes to --model).
struct ModelOption: Hashable, Decodable {
    var id: String
    var label: String?
    var source: String?
    var status: String?
    var shown: String { (label?.isEmpty == false ? label : nil) ?? id }
}

struct ClaudeLogin: Hashable, Identifiable {
    var name: String
    var dir: String
    var account: String
    var isDefault: Bool
    var models: [ModelOption] = []
    var id: String { dir }
    var label: String { [isDefault ? "default" : name, account].filter { !$0.isEmpty }.joined(separator: " · ") }
}
