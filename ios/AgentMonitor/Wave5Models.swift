import Foundation

// Codable models for Wave 5 native-driving capabilities, transports, and provider APIs.

struct AcpConfigChoice: Hashable, Identifiable {
    var value: String
    var label: String
    var id: String { value }
}

struct AcpConfigOption: Decodable, Hashable, Identifiable {
    var id: String
    var name: String? = nil
    var category: String? = nil
    var currentValue: String? = nil
    var value: String? = nil
    var options: JSONValue? = nil

    var displayName: String { (name?.isEmpty == false ? name! : nil) ?? id }
    var current: String {
        if let c = currentValue, !c.isEmpty { return c }
        if let v = value, !v.isEmpty { return v }
        return choices.first?.value ?? ""
    }

    var choices: [AcpConfigChoice] {
        var out: [AcpConfigChoice] = []
        var seen = Set<String>()
        func add(_ val: String, _ lbl: String? = nil) {
            let v = val.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !v.isEmpty, seen.insert(v).inserted else { return }
            let l = (lbl ?? v).trimmingCharacters(in: .whitespacesAndNewlines)
            out.append(AcpConfigChoice(value: v, label: l.isEmpty ? v : l))
        }
        func parseItem(_ item: JSONValue) {
            switch item {
            case .string(let s):
                add(s, s)
            case .object(let o):
                if case .array(let sub)? = o["options"] {
                    for s in sub { parseItem(s) }
                } else {
                    let v = (o["value"] ?? o["id"])?.display ?? ""
                    let l = (o["name"] ?? o["label"])?.display ?? v
                    add(v, l)
                }
            default:
                break
            }
        }
        if case .array(let arr)? = options {
            for item in arr { parseItem(item) }
        }
        let cur = (currentValue?.isEmpty == false ? currentValue! : value) ?? ""
        if !cur.isEmpty && !seen.contains(cur) {
            out.insert(AcpConfigChoice(value: cur, label: cur), at: 0)
        }
        return out
    }
}

struct CursorGlassHookCaps: Decodable, Hashable {
    var version: String? = nil
    var appPath: String? = nil
    var events: [String]? = nil
    var hasPreCompact: Bool? = nil
    var hasSessionStart: Bool? = nil
    var hasPostToolUseFailure: Bool? = nil
    var hasBeforeSubmitPrompt: Bool? = nil
}

struct CursorPersistSession: Decodable, Hashable {
    var socketPath: String
    var sessionName: String
    var chatId: String? = nil
    var workspaceHash: String? = nil
    var paneId: String? = nil
    var attached: Bool? = nil
}

struct ThreadWave5Cap: Decodable, Hashable {
    var claudeUdsReady: Bool? = nil
    var claudeLiveStatus: String? = nil
    var claudeLiveName: String? = nil
    var codexHooksActive: Bool? = nil
    var codexBridgeActive: Bool? = nil
    var codexWakeEligible: Bool? = nil
    var cursorDaemonLive: Bool? = nil
    var cursorGlassHooks: CursorGlassHookCaps? = nil
    var cursorPersist: [CursorPersistSession]? = nil
    var modelConfig: [AcpConfigOption]? = nil
    var opencodeVcsBranch: String? = nil
    var opencodeTodoCount: Int? = nil
    var transports: [String]? = nil

    private enum K: String, CodingKey {
        case claudeUdsReady, claudeLiveStatus, claudeLiveName
        case codexHooksActive, codexBridgeActive, codexWakeEligible
        case cursorDaemonLive, cursorGlassHooks, cursorPersist, modelConfig
        case opencodeVcsBranch, opencodeTodoCount, transports
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        claudeUdsReady = try? c.decodeIfPresent(Bool.self, forKey: .claudeUdsReady)
        claudeLiveStatus = try? c.decodeIfPresent(String.self, forKey: .claudeLiveStatus)
        claudeLiveName = try? c.decodeIfPresent(String.self, forKey: .claudeLiveName)
        codexHooksActive = try? c.decodeIfPresent(Bool.self, forKey: .codexHooksActive)
        codexBridgeActive = try? c.decodeIfPresent(Bool.self, forKey: .codexBridgeActive)
        codexWakeEligible = try? c.decodeIfPresent(Bool.self, forKey: .codexWakeEligible)
        cursorDaemonLive = try? c.decodeIfPresent(Bool.self, forKey: .cursorDaemonLive)
        cursorGlassHooks = try? c.decodeIfPresent(CursorGlassHookCaps.self, forKey: .cursorGlassHooks)
        cursorPersist = (try? c.decodeIfPresent([Lossy<CursorPersistSession>].self, forKey: .cursorPersist))?.compactMap(\.value)
        modelConfig = (try? c.decodeIfPresent([Lossy<AcpConfigOption>].self, forKey: .modelConfig))?.compactMap(\.value)
        opencodeVcsBranch = try? c.decodeIfPresent(String.self, forKey: .opencodeVcsBranch)
        opencodeTodoCount = try? c.decodeIfPresent(Int.self, forKey: .opencodeTodoCount)
        transports = try? c.decodeIfPresent([String].self, forKey: .transports)
    }

    /// ACP config options excluding model/mode/effort already shown as primary pickers.
    var extraModelConfig: [AcpConfigOption] {
        (modelConfig ?? []).filter { o in
            let k = o.id.lowercased()
            return k != "model" && k != "mode" && k != "effort" && k != "reasoning_effort" && !o.choices.isEmpty
        }
    }
}

// MARK: - Transport display helper

struct Wave5Transport: Hashable {
    var code: String
    var label: String
    var icon: String
    var native: Bool

    static func info(for raw: String?) -> Wave5Transport? {
        guard let raw else { return nil }
        let k = raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !k.isEmpty else { return nil }
        switch k {
        case "claude-uds": return Wave5Transport(code: k, label: "UDS Peer", icon: "bolt.horizontal.fill", native: true)
        case "codex-bridge": return Wave5Transport(code: k, label: "Codex Bridge", icon: "point.topleft.down.to.point.bottomright.curvepath", native: true)
        case "codex-hooks", "codex-hooks-followup": return Wave5Transport(code: k, label: "Codex Hooks", icon: "link.circle.fill", native: true)
        case "codex-desktop-wake": return Wave5Transport(code: k, label: "Codex Wake", icon: "bell.badge.fill", native: true)
        case "codex-desktop": return Wave5Transport(code: k, label: "Codex Desktop", icon: "desktopcomputer", native: true)
        case "cursor-daemon": return Wave5Transport(code: k, label: "Daemon RPC", icon: "cpu", native: true)
        case "acp": return Wave5Transport(code: k, label: "ACP", icon: "bolt.fill", native: true)
        case "pi-ext": return Wave5Transport(code: k, label: "Pi Ext", icon: "puzzlepiece.extension", native: true)
        case "opencode-http": return Wave5Transport(code: k, label: "OpenCode HTTP", icon: "network", native: true)
        case "tmux": return Wave5Transport(code: k, label: "Terminal", icon: "terminal", native: false)
        default: return Wave5Transport(code: k, label: raw, icon: "arrow.triangle.swap", native: true)
        }
    }

    static func active(agent: String, caps: ThreadCapabilities?, driven: Bool, claudeUdsReady: Bool, paneSendable: Bool) -> Wave5Transport? {
        let w5 = caps?.wave5
        let key = agentKey(agent)
        if w5?.codexBridgeActive == true { return info(for: "codex-bridge") }
        if w5?.codexHooksActive == true { return info(for: "codex-hooks") }
        if w5?.cursorDaemonLive == true { return info(for: "cursor-daemon") }
        if let list = w5?.transports {
            for t in list where t != "tmux" && t != "claude-uds" {
                if let m = info(for: t) { return m }
            }
        }
        if driven {
            if key == "cursor" || caps?.kind == "acp" { return info(for: "acp") }
            if key == "opencode" { return info(for: "opencode-http") }
            if key == "pi" { return info(for: "pi-ext") }
        }
        if key == "opencode", caps?.canSend == true { return info(for: "opencode-http") }
        if key == "pi", caps?.canSend == true { return info(for: "pi-ext") }
        if paneSendable || (!driven && key == "claude" && caps?.canSend == true && w5?.transports?.first == "tmux") { return info(for: "tmux") }
        return nil
    }
}

// MARK: - Claude responses

struct ClaudeDaemonWorker: Decodable, Identifiable, Hashable {
    var id: String
    var sessionId: String? = nil
    var pid: Int? = nil
    var cwd: String? = nil
    var name: String? = nil
    var status: String? = nil
    var alive: Bool? = nil
    var ptySockExists: Bool? = nil
    var messagingSockExists: Bool? = nil
}

struct ClaudeDaemonRosterResponse: Decodable {
    var workers: [ClaudeDaemonWorker]? = nil
    var count: Int? = nil
}

struct ClaudeCoworkSession: Decodable, Identifiable, Hashable {
    var sessionId: String
    var title: String? = nil
    var initialMessage: String? = nil
    var model: String? = nil
    var status: String? = nil
    var lifecycleState: String? = nil
    var lastToolName: String? = nil
    var id: String { sessionId }
}

struct ClaudeCoworkResponse: Decodable {
    var sessions: [ClaudeCoworkSession]? = nil
    var count: Int? = nil
}

struct ClaudeDeepLinkResponse: Decodable {
    var ok: Bool? = nil
    var url: String? = nil
    var opened: Bool? = nil
}

struct ClaudeDeepLinkSpec {
    var kind: String
    var sessionId: String?
    var folder: String?
}

// Matches BuildClaudeDeepLink validation in claude_cowork.go.
func buildClaudeDeepLink(sessionId: String?, folder: String?, needsInput: Bool) -> ClaudeDeepLinkSpec {
    let raw = (sessionId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
    let bare: String = {
        if let idx = raw.firstIndex(of: ":") { return String(raw[raw.index(after: idx)...]) }
        return raw
    }()
    let isUUID = UUID(uuidString: bare) != nil && bare.count == 36
    let isLocal = bare.range(of: #"^local_[A-Za-z0-9_-]{1,64}$"#, options: .regularExpression) != nil
    let cleanFolder = folder?.trimmingCharacters(in: .whitespacesAndNewlines)
    let f = (cleanFolder?.isEmpty == false) ? cleanFolder : nil
    if needsInput {
        return ClaudeDeepLinkSpec(kind: "code-needs-input", sessionId: (isUUID || isLocal) ? bare : nil, folder: f)
    }
    if isUUID { return ClaudeDeepLinkSpec(kind: "resume", sessionId: bare, folder: f) }
    if isLocal { return ClaudeDeepLinkSpec(kind: "code-continue", sessionId: bare, folder: f) }
    return ClaudeDeepLinkSpec(kind: "code-continue", sessionId: "last", folder: f)
}

// MARK: - Codex responses

struct CodexHooksStatus: Decodable, Hashable {
    var path: String? = nil
    var exists: Bool? = nil
    var validJson: Bool? = nil
    var installed: Bool? = nil
    var permissionRequest: Bool? = nil
    var stop: Bool? = nil
    var subagentStop: Bool? = nil
    var error: String? = nil
}

struct CodexHookSessionState: Decodable, Identifiable, Hashable {
    var sessionId: String
    var state: String? = nil
    var lastEvent: String? = nil
    var lastTool: String? = nil
    var consecutiveFollowups: Int? = nil
    var id: String { sessionId }
}

struct CodexBridgeMetadata: Decodable, Hashable {
    var pid: Int
    var childPid: Int? = nil
    var socketPath: String
    var threadId: String? = nil
}

enum CodexBridgeAction: String {
    case steer = "steer"
    case interrupt = "interrupt"
    case resolveApproval = "resolve_approval"
    case rpc = "rpc"
}

struct CodexFollowupResponse: Decodable {
    var ok: Bool? = nil
    var sessionId: String? = nil
    var queued: Int? = nil
    var error: String? = nil
}

struct CodexBridgePendingApproval: Decodable, Hashable {
    var key: String? = nil
    var requestId: JSONValue
    var method: String? = nil
    var threadId: String? = nil
    var turnId: String? = nil
}

struct CodexBridgeStatus: Decodable, Hashable {
    var pid: Int
    var socketPath: String
    var threadId: String? = nil
    var activeTurnId: String? = nil
    var pendingApprovals: [CodexBridgePendingApproval]? = nil
}

func codexBridgeIDKey(_ id: JSONValue) -> String {
    switch id {
    case .string(let s): return "s:\(s)"
    case .number(let n):
        if n.rounded() == n, n >= Double(Int64.min), n <= Double(Int64.max) { return "n:\(Int64(n))" }
        return "n:\(n)"
    default:
        if let data = try? JSONEncoder().encode(id), let raw = String(data: data, encoding: .utf8) {
            return "r:\(raw)"
        }
        return ""
    }
}

extension JSONValue {
    var anyValue: Any {
        switch self {
        case .string(let s): return s
        case .number(let n):
            if n.rounded() == n, n >= Double(Int64.min), n <= Double(Int64.max) { return Int64(n) }
            return n
        case .bool(let b): return b
        case .object(let o): return o.mapValues(\.anyValue)
        case .array(let a): return a.map(\.anyValue)
        case .null: return NSNull()
        }
    }
}

struct CodexBridgeEntry: Decodable, Identifiable, Hashable {
    var meta: CodexBridgeMetadata
    var status: CodexBridgeStatus? = nil
    var error: String? = nil
    var id: String { meta.socketPath }
}

struct CodexHooksStatusResponse: Decodable {
    var hooks: CodexHooksStatus? = nil
    var pendingCount: Int? = nil
    var sessions: [CodexHookSessionState]? = nil
    var bridges: [CodexBridgeMetadata]? = nil
}

struct CodexBridgeStatusResponse: Decodable {
    var bridgeDir: String? = nil
    var bridges: [CodexBridgeEntry]? = nil
    var count: Int? = nil
}

struct CodexWakeResponse: Decodable {
    var ok: Bool? = nil
    var threadId: String? = nil
    var transport: String? = nil
    var error: String? = nil
}

// MARK: - Cursor daemon responses

struct CursorDaemonCapabilities: Decodable, Hashable {
    var methodCount: Int? = nil
    var hasQueueControls: Bool? = nil
    var hasBasicQueueControls: Bool? = nil
    var hasWatchTurns: Bool? = nil
    var hasMemoryService: Bool? = nil
}

struct CursorDaemonRuntime: Decodable, Hashable {
    var appName: String? = nil
    var version: String? = nil
    var capabilities: CursorDaemonCapabilities? = nil
}

struct CursorDaemonStatusResponse: Decodable {
    var runtime: CursorDaemonRuntime? = nil
    var running: Bool = false
    var managedSocket: String? = nil
    var capabilities: CursorDaemonCapabilities? = nil
    var pendingInteractionsCount: Int? = nil
    var persistSessions: [CursorPersistSession]? = nil
    var glassHooks: CursorGlassHookCaps? = nil
}

struct CursorDaemonQueueTurn: Decodable, Identifiable, Hashable {
    var turnId: String? = nil
    var action: JSONValue? = nil
    var id: String { turnId ?? (action?.display ?? UUID().uuidString) }
}

struct CursorDaemonQueueResponse: Decodable {
    var sessionId: String? = nil
    var turns: [CursorDaemonQueueTurn]? = nil
}

struct CursorDaemonAskAnswer: Hashable {
    var questionId: String
    var selectedOptionIds: [String]
    var freeformText: String?

    var dict: [String: Any] {
        var row: [String: Any] = ["questionId": questionId]
        if !selectedOptionIds.isEmpty { row["selectedOptionIds"] = selectedOptionIds }
        if let t = freeformText, !t.isEmpty { row["freeformText"] = t }
        return row
    }
}

struct CursorDaemonCreatePlanArgs: Decodable {
    var planUri: String? = nil
}

struct CursorDaemonCreatePlanQuery: Decodable {
    var args: CursorDaemonCreatePlanArgs? = nil
}

struct CursorDaemonInteractionQuery: Decodable {
    var id: UInt32? = nil
    var askQuestionInteractionQuery: JSONValue? = nil
    var createPlanRequestQuery: CursorDaemonCreatePlanQuery? = nil
    var switchModeRequestQuery: JSONValue? = nil
    var mcpAuthRequestQuery: JSONValue? = nil
    var webSearchRequestQuery: JSONValue? = nil
    var webFetchRequestQuery: JSONValue? = nil
}

struct CursorDaemonExecApproval: Decodable {
    var offeredAllowlistEntries: [String]? = nil
}

struct CursorDaemonPendingInteraction: Decodable {
    var interactionId: String
    var turnId: String? = nil
    var interactionQuery: CursorDaemonInteractionQuery? = nil
    var execApproval: CursorDaemonExecApproval? = nil
    var mcpElicitation: JSONValue? = nil

    var inferredKind: String {
        if execApproval != nil { return "execApproval" }
        if mcpElicitation != nil { return "mcpElicitation" }
        if let q = interactionQuery {
            if q.askQuestionInteractionQuery != nil { return "askQuestionInteractionQuery" }
            if q.createPlanRequestQuery != nil { return "createPlanRequestQuery" }
            if q.switchModeRequestQuery != nil { return "switchModeRequestQuery" }
            if q.mcpAuthRequestQuery != nil { return "mcpAuthRequestQuery" }
            if q.webSearchRequestQuery != nil { return "webSearchRequestQuery" }
            if q.webFetchRequestQuery != nil { return "webFetchRequestQuery" }
        }
        return ""
    }
}

struct CursorDaemonRespondResponse: Decodable {
    struct ResultBody: Decodable {
        var status: String? = nil
    }
    var ok: Bool? = nil
    var result: ResultBody? = nil
    var status: String? = nil

    var resolvedStatus: String? { result?.status ?? status }
}

enum CursorDaemonResponseVerdict {
    case accepted
    case elsewhere
    case rejected
}

func classifyCursorDaemonStatus(_ status: String?) -> CursorDaemonResponseVerdict {
    switch (status ?? "").trimmingCharacters(in: .whitespacesAndNewlines) {
    case "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ACCEPTED":
        return .accepted
    case "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ALREADY_RESOLVED",
         "AGENT_HOST_INTERACTION_RESPONSE_STATUS_NOT_FOUND":
        return .elsewhere
    default:
        return .rejected
    }
}

struct CursorDaemonInteractionsResponse: Decodable {
    struct Entry: Decodable {
        var sessionId: String
        var kind: String? = nil
        var interaction: CursorDaemonPendingInteraction
    }
    var bySession: [String: [CursorDaemonPendingInteraction]]? = nil
    var pending: [Entry]? = nil
    var count: Int? = nil
}

struct CursorDaemonRestoreResult: Decodable, Hashable {
    var paths: [String]? = nil
    var turnInProgress: Bool? = nil
    var importedTurnCount: Int? = nil
}

struct CursorDaemonRestoreResponse: Decodable {
    var ok: Bool? = nil
    var result: CursorDaemonRestoreResult? = nil
}

// MARK: - OpenCode P1 responses

struct OpenCodeDiffItem: Decodable, Identifiable, Hashable {
    var file: String
    var additions: Int? = nil
    var deletions: Int? = nil
    var id: String { file }
}

struct OpenCodeDiffResponse: Decodable {
    var diffs: [OpenCodeDiffItem]? = nil
}

struct OpenCodeTodoItem: Decodable, Identifiable, Hashable {
    var id: String? = nil
    var content: String
    var status: String? = nil
    var priority: String? = nil
    var stableID: String { (id?.isEmpty == false ? id! : nil) ?? content }
}

struct OpenCodeTodoResponse: Decodable {
    var todos: [OpenCodeTodoItem]? = nil
}

struct OpenCodeChildItem: Decodable, Identifiable, Hashable {
    var id: String
    var title: String? = nil
    var status: JSONValue? = nil

    var statusText: String? {
        switch status {
        case .string(let s):
            let t = s.trimmingCharacters(in: .whitespacesAndNewlines)
            return t.isEmpty ? nil : t
        case .object(let o):
            if case .string(let t)? = o["type"] {
                let clean = t.trimmingCharacters(in: .whitespacesAndNewlines)
                return clean.isEmpty ? nil : clean
            }
            return nil
        default:
            return nil
        }
    }
}

struct OpenCodeChildrenResponse: Decodable {
    var children: [OpenCodeChildItem]? = nil
}

struct OpenCodeVcsResponse: Decodable {
    var ok: Bool? = nil
    var vcs: JSONValue? = nil

    var branch: String? {
        switch vcs {
        case .string(let s): return s.isEmpty ? nil : s
        case .object(let o):
            if case .string(let b)? = o["branch"], !b.isEmpty { return b }
            return nil
        default: return nil
        }
    }
}
