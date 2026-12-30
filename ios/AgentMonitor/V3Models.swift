import Foundation

// Codable mirrors of the newer daemon payloads: approvals.go, notify.go, ops.go (ThreadV3),
// orch_store.go (OItem/ORun), watched_items.go, cli_queue.go and term_question.go.

/// Decodes an array element by element and skips the ones that do not decode.
struct Lossy<T: Decodable>: Decodable {
    var value: T?
    init(from decoder: Decoder) throws { value = try? T(from: decoder) }
}

// MARK: - Hook approvals

struct ApprovalOption: Hashable {
    var id: String? = nil
    var label: String
    var description: String?
    var preview: String? = nil

    var choiceID: String { (id?.isEmpty == false ? id! : nil) ?? label }
}

struct ApprovalPlanTodo: Hashable {
    var content: String
    var status: String? = nil
}

struct ApprovalPlanPhase: Hashable {
    var name: String
    var todos: [ApprovalPlanTodo]
}

struct ApprovalQuestion: Hashable {
    var question: String
    var header: String?
    var multiSelect: Bool
    var options: [ApprovalOption]
    var id: String? = nil
    var isOther: Bool? = nil
    var isSecret: Bool? = nil
    var placeholder: String? = nil
    var prefill: String? = nil

    var key: String { (id?.isEmpty == false ? id! : nil) ?? question }
    var allowOther: Bool { isOther != false }
    var isMultiline: Bool { header?.lowercased() == "editor" }
}

/// An ACP agent's permission option (allow_once, allow_always, reject_once, reject_always).
struct PermOption: Codable, Hashable, Identifiable {
    var optionId: String
    var name: String
    var kind: String
    var id: String { optionId }
    var allows: Bool { kind.hasPrefix("allow") }
}

func humanToolName(_ raw: String) -> String {
    guard raw.hasPrefix("mcp__") else { return raw }
    let parts = raw.dropFirst(5).components(separatedBy: "__").filter { !$0.isEmpty }
    guard let server = parts.first else { return raw }
    let tool = parts.dropFirst().joined(separator: " ").replacingOccurrences(of: "_", with: " ")
    return tool.isEmpty ? server : "\(server): \(tool)"
}

struct Approval: Codable, Identifiable, Hashable {
    var id: String
    var agent: String
    var sessionId: String
    var cwd: String
    var kind: String            // permission | question | plan
    var toolName: String
    var input: [String: JSONValue]?
    var summary: String
    var risk: String
    var riskReason: String
    var suggestions: [JSONValue]?
    var questions: [JSONValue]?
    var plan: String?
    var createdAt: Int64
    var holdUntil: Int64
    /// A held request whose agent has a terminal: "Answer in terminal" releases it there.
    var passable: Bool?
    var state: String
    var decidedAt: Int64?
    var decidedBy: String?
    var message: String?
    var alwaysOk: Bool?
    var group: String?
    var groupPattern: String?
    var drivenId: String?
    var options: [PermOption]?
    var source: String?
    var sentAt: Int64?
    var choice: String?
    var notes: [String]? = nil
    var rootId: String? = nil
    var toolUseId: String? = nil
    var allowedPrompts: [String]? = nil
    var planOptions: [String]? = nil

    var isPending: Bool { state == "pending" }
    var project: String { (cwd as NSString).lastPathComponent }
    var canAlways: Bool { kind == "permission" && alwaysOk == true && ["low", "medium"].contains(risk) }
    var highRisk: Bool { kind == "permission" && risk == "high" }
    var canWindow: Bool { !isWave5Approval && kind == "permission" && ["low", "medium"].contains(risk) && !sessionId.isEmpty }
    func needsConfirm(_ b: DecideBody) -> Bool {
        b.behavior == "allow" && kind == "permission" &&
            (risk != "low" || b.always == true || b.forMinutes != nil || b.applySuggestions == true)
    }
    var terminalShown: Bool { source == "terminal-shown" }
    /// A card decision was typed into the terminal and waits for the terminal to confirm it.
    var sentToTerminal: Bool { terminalShown && (sentAt ?? 0) > 0 }

    var isWave5Approval: Bool {
        id.hasPrefix("codex-hook:") || id.hasPrefix("codex-bridge:") || id.hasPrefix("cursor-daemon:")
    }

    var wave5ProviderLabel: String? {
        if id.hasPrefix("codex-hook:") { return "Codex Permission" }
        if id.hasPrefix("codex-bridge:") { return "Codex Bridge" }
        if id.hasPrefix("cursor-daemon:") {
            let rawKind: String = {
                if case .string(let s)? = input?["kind"] { return s }
                return ""
            }()
            let sub: String = {
                switch rawKind {
                case "askQuestionInteractionQuery": return "AskQuestion"
                case "createPlanRequestQuery": return "CreatePlan"
                case "switchModeRequestQuery": return "SwitchMode"
                case "mcpAuthRequestQuery": return "McpAuth"
                case "execApproval": return "ExecApproval"
                case "mcpElicitation": return "McpElicitation"
                default: return toolName.isEmpty ? "Interaction" : toolName
                }
            }()
            return "Cursor Daemon: \(sub)"
        }
        return nil
    }

    var isProjectPlan: Bool {
        if case .bool(true)? = input?["isProject"] { return true }
        if case .bool(true)? = input?["is_project"] { return true }
        return false
    }

    var planUri: String? {
        if case .string(let s)? = input?["planUri"], !s.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            return s.trimmingCharacters(in: .whitespacesAndNewlines)
        }
        if case .string(let s)? = input?["plan_uri"], !s.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            return s.trimmingCharacters(in: .whitespacesAndNewlines)
        }
        return nil
    }

    var parsedPlanPhases: [ApprovalPlanPhase] {
        guard case .array(let rawPhases)? = input?["phases"] else { return [] }
        var out: [ApprovalPlanPhase] = []
        for ph in rawPhases {
            guard case .object(let obj) = ph else { continue }
            let name: String = {
                if case .string(let s)? = obj["name"], !s.isEmpty { return s }
                if case .string(let s)? = obj["title"], !s.isEmpty { return s }
                return "Phase \(out.count + 1)"
            }()
            var todos: [ApprovalPlanTodo] = []
            if case .array(let rawTodos)? = obj["todos"] {
                for td in rawTodos {
                    switch td {
                    case .string(let s) where !s.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty:
                        todos.append(ApprovalPlanTodo(content: s.trimmingCharacters(in: .whitespacesAndNewlines)))
                    case .object(let to):
                        let content: String = {
                            if case .string(let s)? = to["content"] { return s }
                            if case .string(let s)? = to["text"] { return s }
                            return ""
                        }().trimmingCharacters(in: .whitespacesAndNewlines)
                        let status: String? = {
                            if case .string(let s)? = to["status"], !s.isEmpty { return s }
                            return nil
                        }()
                        if !content.isEmpty { todos.append(ApprovalPlanTodo(content: content, status: status)) }
                    default:
                        break
                    }
                }
            }
            if !name.isEmpty || !todos.isEmpty {
                out.append(ApprovalPlanPhase(name: name, todos: todos))
            }
        }
        return out
    }

    /// Tool name for people: `mcp__ch-us-staging__run_query` reads "ch-us-staging: run query".
    var displayTool: String { humanToolName(toolName) }

    /// Second line of an approval card heading; the same verbs as the web card.
    var headline: String {
        let who = agentName(agent)
        switch kind {
        case "question": return "\(who) asks"
        case "plan": return "\(who) has a plan ready"
        default:
            if ["Bash", "shell", "shell_command", "exec_command", "local_shell", "unified_exec", "container.exec", "exec"].contains(toolName) {
                return "\(who) wants to run"
            }
            if ["Edit", "MultiEdit", "Write", "NotebookEdit", "StrReplace", "apply_patch", "ApplyPatch", "Delete"].contains(toolName) {
                return "\(who) wants to edit a file"
            }
            return "\(who) wants to use \(displayTool)"
        }
    }

    var command: String? {
        guard let v = input?["command"] ?? input?["cmd"] else { return nil }
        let s = v.display
        return s.isEmpty ? nil : s
    }

    var planText: String {
        if let p = plan, !p.isEmpty { return p }
        if case .string(let s)? = input?["plan"] { return s }
        return summary
    }

    /// Readable summary of Claude permission suggestions for "Always (Claude rule)".
    var suggestionTexts: [String] {
        (suggestions ?? []).compactMap { v in
            switch v {
            case .string(let s): return s.isEmpty ? nil : s
            case .object(let o):
                if case .array(let rules)? = o["rules"] {
                    let parts: [String] = rules.compactMap { r in
                        guard case .object(let ro) = r else { return nil }
                        let tn: String = { if case .string(let s)? = ro["toolName"] { return s }; return "" }()
                        let rc: String = { if case .string(let s)? = ro["ruleContent"] { return s }; return "" }()
                        return rc.isEmpty ? (tn.isEmpty ? nil : tn) : (tn.isEmpty ? rc : "\(tn)(\(rc))")
                    }
                    if !parts.isEmpty { return parts.joined(separator: ", ") }
                }
                if case .array(let dirs)? = o["directories"] {
                    let ds: [String] = dirs.compactMap { if case .string(let s) = $0, !s.isEmpty { return "directory \(s)" }; return nil }
                    if !ds.isEmpty { return ds.joined(separator: ", ") }
                }
                if case .string(let m)? = o["mode"], !m.isEmpty { return "mode \(m)" }
                let tn: String = { if case .string(let s)? = o["toolName"] { return s }; return "" }()
                let rc: String = { if case .string(let s)? = o["ruleContent"] { return s }; return "" }()
                if !tn.isEmpty || !rc.isEmpty { return rc.isEmpty ? tn : (tn.isEmpty ? rc : "\(tn)(\(rc))") }
                let d = v.display
                return d.isEmpty ? nil : d
            default:
                let d = v.display
                return d.isEmpty ? nil : d
            }
        }
    }

    /// Pre-authorized prompts carried on ExitPlanMode approvals.
    var parsedAllowedPrompts: [String] {
        if let ap = allowedPrompts, !ap.isEmpty { return ap }
        guard case .array(let arr)? = input?["allowedPrompts"] else { return [] }
        return arr.compactMap { v in
            switch v {
            case .string(let s): return s.isEmpty ? nil : s
            case .object(let o):
                if case .string(let p)? = o["prompt"], !p.isEmpty { return p }
                return v.display
            default: return v.display
            }
        }
    }

    /// Human preview of the rule that "Always allow" adds (mirrors WsApproval alwaysRule).
    var alwaysRuleSummary: String {
        if case .array(let arr)? = input?["offeredAllowlistEntries"] {
            let entries = arr.compactMap { v -> String? in
                if case .string(let s) = v, !s.isEmpty { return s }
                return nil
            }
            if !entries.isEmpty {
                return "Cursor allowlist: \(entries.joined(separator: ", "))"
            }
        }
        let shellTools = ["Bash", "shell", "shell_command", "exec_command", "local_shell", "unified_exec", "container.exec", "exec"]
        let writeTools = ["Edit", "MultiEdit", "Write", "NotebookEdit", "StrReplace", "apply_patch", "ApplyPatch", "Delete"]
        var pat = ""
        if shellTools.contains(toolName) {
            var keep: [String] = []
            for tok in summary.split(whereSeparator: \.isWhitespace).map(String.init) {
                if keep.count == 3 || tok.hasPrefix("-") || tok.rangeOfCharacter(from: CharacterSet(charactersIn: "/=$'\"&|;")) != nil { break }
                keep.append(tok)
            }
            pat = keep.isEmpty ? summary : "\(keep.joined(separator: " "))*"
        } else if writeTools.contains(toolName), summary.hasPrefix("/"), !summary.contains(" ") {
            let dir = (summary as NSString).deletingLastPathComponent
            pat = "\(dir.isEmpty ? "/" : dir)/*"
        }
        let loc = project.isEmpty ? cwd : project
        let cond = pat.isEmpty ? " with any input" : " when the input matches \"\(pat)\""
        return "allow \(agentName(agent)) \(displayTool)\(cond), in \(loc) and below"
    }

    var parsedQuestions: [ApprovalQuestion] {
        let rawList: [JSONValue]
        if let qs = questions, !qs.isEmpty {
            rawList = qs
        } else if case .array(let arr)? = input?["questions"] {
            rawList = arr
        } else {
            rawList = []
        }
        return rawList.compactMap { q in
            guard case .object(let o) = q, case .string(let text)? = o["question"] else { return nil }
            var header: String?
            if case .string(let h)? = o["header"] { header = h }
            var multi = false
            if case .bool(let b)? = o["multiSelect"] { multi = b }
            var qid: String?
            if case .string(let s)? = o["id"], !s.isEmpty { qid = s }
            var isOther: Bool?
            if case .bool(let b)? = o["isOther"] { isOther = b }
            var isSecret: Bool?
            if case .bool(let b)? = o["isSecret"] { isSecret = b }
            var placeholder: String?
            if case .string(let s)? = o["placeholder"], !s.isEmpty { placeholder = s }
            var prefill: String?
            if case .string(let s)? = o["prefill"], !s.isEmpty { prefill = s }
            var opts: [ApprovalOption] = []
            if case .array(let arr)? = o["options"] {
                for x in arr {
                    guard case .object(let oo) = x, case .string(let label)? = oo["label"] else { continue }
                    var oid: String?
                    if case .string(let s)? = oo["id"], !s.isEmpty { oid = s }
                    var d: String?
                    if case .string(let s)? = oo["description"] { d = s }
                    var prev: String?
                    if case .string(let s)? = oo["preview"], !s.isEmpty { prev = s }
                    opts.append(ApprovalOption(id: oid, label: label, description: d, preview: prev))
                }
            }
            return ApprovalQuestion(question: text, header: header, multiSelect: multi, options: opts,
                                    id: qid, isOther: isOther, isSecret: isSecret, placeholder: placeholder, prefill: prefill)
        }
    }

    var inputPairs: [(String, String)] {
        (input ?? [:]).sorted { $0.key < $1.key }.map { ($0.key, $0.value.display) }
    }
}

// Resilient decoder: only `id` is required so schema drift never drops approvals via Lossy.
extension Approval {
    private enum CodingKeys: String, CodingKey {
        case id, agent, sessionId, cwd, kind, toolName, input, summary, risk, riskReason
        case suggestions, questions, plan, createdAt, holdUntil, passable, state
        case decidedAt, decidedBy, message, alwaysOk, group, groupPattern, drivenId
        case options, source, sentAt, choice, notes, rootId, toolUseId, allowedPrompts, planOptions
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id)
        agent = (try? c.decodeIfPresent(String.self, forKey: .agent)) ?? ""
        sessionId = (try? c.decodeIfPresent(String.self, forKey: .sessionId)) ?? ""
        cwd = (try? c.decodeIfPresent(String.self, forKey: .cwd)) ?? ""
        kind = (try? c.decodeIfPresent(String.self, forKey: .kind)) ?? "permission"
        toolName = (try? c.decodeIfPresent(String.self, forKey: .toolName)) ?? ""
        input = try? c.decodeIfPresent([String: JSONValue].self, forKey: .input)
        summary = (try? c.decodeIfPresent(String.self, forKey: .summary)) ?? ""
        risk = (try? c.decodeIfPresent(String.self, forKey: .risk)) ?? "high"
        riskReason = (try? c.decodeIfPresent(String.self, forKey: .riskReason)) ?? ""
        suggestions = try? c.decodeIfPresent([JSONValue].self, forKey: .suggestions)
        questions = try? c.decodeIfPresent([JSONValue].self, forKey: .questions)
        plan = try? c.decodeIfPresent(String.self, forKey: .plan)
        createdAt = (try? c.decodeIfPresent(Int64.self, forKey: .createdAt)) ?? 0
        holdUntil = (try? c.decodeIfPresent(Int64.self, forKey: .holdUntil)) ?? 0
        passable = try? c.decodeIfPresent(Bool.self, forKey: .passable)
        state = (try? c.decodeIfPresent(String.self, forKey: .state)) ?? "pending"
        decidedAt = try? c.decodeIfPresent(Int64.self, forKey: .decidedAt)
        decidedBy = try? c.decodeIfPresent(String.self, forKey: .decidedBy)
        message = try? c.decodeIfPresent(String.self, forKey: .message)
        alwaysOk = try? c.decodeIfPresent(Bool.self, forKey: .alwaysOk)
        group = try? c.decodeIfPresent(String.self, forKey: .group)
        groupPattern = try? c.decodeIfPresent(String.self, forKey: .groupPattern)
        drivenId = try? c.decodeIfPresent(String.self, forKey: .drivenId)
        options = (try? c.decodeIfPresent([Lossy<PermOption>].self, forKey: .options))?.compactMap(\.value)
        source = try? c.decodeIfPresent(String.self, forKey: .source)
        sentAt = try? c.decodeIfPresent(Int64.self, forKey: .sentAt)
        choice = try? c.decodeIfPresent(String.self, forKey: .choice)
        notes = try? c.decodeIfPresent([String].self, forKey: .notes)
        rootId = try? c.decodeIfPresent(String.self, forKey: .rootId)
        toolUseId = try? c.decodeIfPresent(String.self, forKey: .toolUseId)
        allowedPrompts = try? c.decodeIfPresent([String].self, forKey: .allowedPrompts)
        planOptions = try? c.decodeIfPresent([String].self, forKey: .planOptions)
    }
}

struct ApprovalsResponse: Decodable {
    var pending: [Approval]?

    private enum K: String, CodingKey { case pending }
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: K.self)
        pending = try c.decodeIfPresent([Lossy<Approval>].self, forKey: .pending)?.compactMap(\.value)
    }
}

/// POST /api/approvals/{id}/decide body (approvalDecision in approvals.go).
struct DecideBody: Encodable {
    var behavior: String
    var message: String?
    var interrupt: Bool?
    var updatedInput: [String: JSONValue]?
    var always: Bool?
    var answers: [String: String]?
    var surface: String? = "ios"
    var optionId: String?
    /// Also allows the session's later low and medium requests for this many minutes.
    var forMinutes: Int?
    var applySuggestions: Bool? = nil
    var alwaysScope: String? = nil
    var planMode: String? = nil
    // Carried locally for direct /api/cursor-daemon/respond; excluded from /decide JSON.
    var cursorAnswers: [CursorDaemonAskAnswer]? = nil

    private enum CodingKeys: String, CodingKey {
        case behavior, message, interrupt, updatedInput, always, answers, surface, optionId
        case forMinutes, applySuggestions, alwaysScope, planMode
    }

    static func allow() -> DecideBody { DecideBody(behavior: "allow") }
    static func deny(_ msg: String? = nil, interrupt: Bool = false) -> DecideBody {
        DecideBody(behavior: "deny", message: msg, interrupt: interrupt ? true : nil)
    }
}

// MARK: - Alerts (notification centre)

struct AlertItem: Codable, Identifiable, Hashable {
    var id: String
    var kind: String            // needs-you | finished | error | spend
    var subkind: String?
    var title: String
    var body: String?
    var threadId: String?
    var sessionId: String?
    var approvalId: String?
    var promptKey: String?
    var url: String?
    var at: Int64
    var read: Bool?
    var count: Int?
    var quiet: Bool?
    var atMac: Bool?
    var resolved: Bool?         // every approval it was about has ended
    var prompt: Bool?           // about a terminal prompt: the banner offers Yes and No
    var highRisk: Bool? = nil
    var hasOptions: Bool? = nil

    var isRead: Bool { read ?? false }
    var isAlert: Bool { kind == "needs-you" || kind == "error" || kind == "spend" }
}

extension AlertItem {
    private enum CodingKeys: String, CodingKey {
        case id, kind, subkind, title, body, threadId, sessionId, approvalId, promptKey, url
        case at, read, count, quiet, atMac, resolved, prompt, highRisk, hasOptions
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id)
        kind = (try? c.decodeIfPresent(String.self, forKey: .kind)) ?? "needs-you"
        subkind = try? c.decodeIfPresent(String.self, forKey: .subkind)
        title = (try? c.decodeIfPresent(String.self, forKey: .title)) ?? ""
        body = try? c.decodeIfPresent(String.self, forKey: .body)
        threadId = try? c.decodeIfPresent(String.self, forKey: .threadId)
        sessionId = try? c.decodeIfPresent(String.self, forKey: .sessionId)
        approvalId = try? c.decodeIfPresent(String.self, forKey: .approvalId)
        promptKey = try? c.decodeIfPresent(String.self, forKey: .promptKey)
        url = try? c.decodeIfPresent(String.self, forKey: .url)
        at = (try? c.decodeIfPresent(Int64.self, forKey: .at)) ?? 0
        read = try? c.decodeIfPresent(Bool.self, forKey: .read)
        count = try? c.decodeIfPresent(Int.self, forKey: .count)
        quiet = try? c.decodeIfPresent(Bool.self, forKey: .quiet)
        atMac = try? c.decodeIfPresent(Bool.self, forKey: .atMac)
        resolved = try? c.decodeIfPresent(Bool.self, forKey: .resolved)
        prompt = try? c.decodeIfPresent(Bool.self, forKey: .prompt)
        highRisk = try? c.decodeIfPresent(Bool.self, forKey: .highRisk)
        hasOptions = try? c.decodeIfPresent(Bool.self, forKey: .hasOptions)
    }
}

struct AlertsResponse: Decodable {
    var items: [AlertItem]?
    var unread: Int?

    private enum K: String, CodingKey { case items, unread }
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: K.self)
        items = try c.decodeIfPresent([Lossy<AlertItem>].self, forKey: .items)?.compactMap(\.value)
        unread = try c.decodeIfPresent(Int.self, forKey: .unread)
    }
}

// MARK: - Threads (Workspace)

struct V3ThreadMark: Codable, Hashable {
    var pinned: Bool?
    var settledAt: Int64?
    var snoozedUntil: Int64?
}

struct V3Thread: Decodable, Identifiable, Hashable {
    var id: String
    var title: String
    var cwd: String
    var ref: String?
    var tools: [String]?
    var sessions: [String]?
    var state: AgentState
    var phase: String? = nil
    var startedAt: Int64
    var lastAt: Int64
    var turns: Int?
    var attention: Bool?
    var model: String?
    var parentThread: String?
    var childCount: Int?
    var childAttention: Int?
    var approvals: Int?
    var liveActivity: String?
    var display: String?
    var repo: String?
    var outcomeLine: String?
    var drivenId: String?
    var kind: String?
    var status: String?
    var group: String?   // a driven thread's server group (settle and snooze included)
    /// Claude config dir name of the newest session ("work" for ~/.claude-work); nil for the default login.
    var profile: String?
    /// Set on a thread of another machine: its name, this Mac's grant there, and its id on that machine.
    var machine: String?
    var level: String?
    var peerID: String?
    var mark: V3ThreadMark? = nil
    var handover: String? = nil
    var terminalSession: String? = nil
    var pinned: Bool? = nil
    var settledAt: Int64? = nil
    var snoozedUntil: Int64? = nil
    var liveStatus: String? = nil
    var liveName: String? = nil
    var claudeUdsReady: Bool? = nil
    var canAct: Bool { machine == nil || level == "control" || level == "full" }

    var isPinned: Bool { pinned == true || mark?.pinned == true }
    var activeSnoozeUntil: Int64? {
        let u = snoozedUntil ?? mark?.snoozedUntil ?? 0
        return u > Int64(Date().timeIntervalSince1970 * 1000) ? u : nil
    }
    var isMarkedSettled: Bool { (settledAt ?? mark?.settledAt ?? 0) > 0 }

    var sessionIDs: [String] { sessions ?? [] }
    var latestSession: String? { sessions?.last }
    var isDriven: Bool { kind == "driven" }
    var agent: String { tools?.first ?? (latestSession?.components(separatedBy: ":").first ?? "claude") }
    var name: String {
        if let d = display, !d.isEmpty { return d }
        if !title.isEmpty { return title }
        return (cwd as NSString).lastPathComponent
    }
    var repoName: String {
        if cwd.range(of: #"^/(?:private/)?var/folders/[^/]+/[^/]+/T(?:/|$)"#, options: .regularExpression) != nil {
            return ""
        }
        if let r = repo, !r.isEmpty, r != "/" { return r }
        let clean = cwd.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        if clean.isEmpty { return "" }
        return (cwd as NSString).lastPathComponent
    }
    var workspaceDisplayName: String {
        repoName.isEmpty ? "No Repo" : repoName
    }
}

extension V3Thread {
    private enum CodingKeys: String, CodingKey {
        case id, title, cwd, ref, tools, sessions, state, phase, startedAt, lastAt, turns
        case attention, model, parentThread, childCount, childAttention, approvals
        case liveActivity, display, repo, outcomeLine, drivenId, kind, status, group
        case profile, machine, level, peerID, mark, handover, terminalSession
        case pinned, settledAt, snoozedUntil, liveStatus, liveName, claudeUdsReady
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id)
        title = (try? c.decodeIfPresent(String.self, forKey: .title)) ?? ""
        cwd = (try? c.decodeIfPresent(String.self, forKey: .cwd)) ?? ""
        ref = try? c.decodeIfPresent(String.self, forKey: .ref)
        tools = try? c.decodeIfPresent([String].self, forKey: .tools)
        sessions = try? c.decodeIfPresent([String].self, forKey: .sessions)
        state = (try? c.decodeIfPresent(AgentState.self, forKey: .state)) ?? .unknown
        phase = try? c.decodeIfPresent(String.self, forKey: .phase)
        startedAt = (try? c.decodeIfPresent(Int64.self, forKey: .startedAt)) ?? 0
        lastAt = (try? c.decodeIfPresent(Int64.self, forKey: .lastAt)) ?? 0
        turns = try? c.decodeIfPresent(Int.self, forKey: .turns)
        attention = try? c.decodeIfPresent(Bool.self, forKey: .attention)
        model = try? c.decodeIfPresent(String.self, forKey: .model)
        parentThread = try? c.decodeIfPresent(String.self, forKey: .parentThread)
        childCount = try? c.decodeIfPresent(Int.self, forKey: .childCount)
        childAttention = try? c.decodeIfPresent(Int.self, forKey: .childAttention)
        approvals = try? c.decodeIfPresent(Int.self, forKey: .approvals)
        liveActivity = try? c.decodeIfPresent(String.self, forKey: .liveActivity)
        display = try? c.decodeIfPresent(String.self, forKey: .display)
        repo = try? c.decodeIfPresent(String.self, forKey: .repo)
        outcomeLine = try? c.decodeIfPresent(String.self, forKey: .outcomeLine)
        drivenId = try? c.decodeIfPresent(String.self, forKey: .drivenId)
        kind = try? c.decodeIfPresent(String.self, forKey: .kind)
        status = try? c.decodeIfPresent(String.self, forKey: .status)
        group = try? c.decodeIfPresent(String.self, forKey: .group)
        profile = try? c.decodeIfPresent(String.self, forKey: .profile)
        machine = try? c.decodeIfPresent(String.self, forKey: .machine)
        level = try? c.decodeIfPresent(String.self, forKey: .level)
        peerID = try? c.decodeIfPresent(String.self, forKey: .peerID)
        mark = try? c.decodeIfPresent(V3ThreadMark.self, forKey: .mark)
        handover = try? c.decodeIfPresent(String.self, forKey: .handover)
        terminalSession = try? c.decodeIfPresent(String.self, forKey: .terminalSession)
        pinned = try? c.decodeIfPresent(Bool.self, forKey: .pinned)
        settledAt = try? c.decodeIfPresent(Int64.self, forKey: .settledAt)
        snoozedUntil = try? c.decodeIfPresent(Int64.self, forKey: .snoozedUntil)
        liveStatus = try? c.decodeIfPresent(String.self, forKey: .liveStatus)
        liveName = try? c.decodeIfPresent(String.self, forKey: .liveName)
        claudeUdsReady = try? c.decodeIfPresent(Bool.self, forKey: .claudeUdsReady)
    }
}

struct ThreadsResponse: Decodable {
    var threads: [V3Thread]?
    var threadOf: [String: String]?
    var older: Int?
    var cutoff: Int64?

    private enum K: String, CodingKey { case threads, threadOf, older, cutoff }
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: K.self)
        threads = try c.decodeIfPresent([Lossy<V3Thread>].self, forKey: .threads)?.compactMap(\.value)
        threadOf = try c.decodeIfPresent([String: String].self, forKey: .threadOf)
        older = try? c.decodeIfPresent(Int.self, forKey: .older)
        cutoff = try? c.decodeIfPresent(Int64.self, forKey: .cutoff)
    }
}

enum ThreadGroup: String, CaseIterable, Identifiable {
    case need, working, ready, settled
    var id: String { rawValue }
    var label: String {
        switch self {
        case .need: return "Needs you"
        case .working: return "Working"
        case .ready: return "Ready"
        case .settled: return "Done"
        }
    }
    var empty: String {
        switch self {
        case .need: return "Nothing waiting on you"
        case .working: return "Nothing running"
        case .ready: return "Nothing to review"
        case .settled: return "Nothing done yet"
        }
    }
}

// MARK: - Watched session items

struct WFile: Codable, Hashable {
    var path: String
    var kind: String
    var add: Int
    var del: Int
}

struct WItem: Codable, Identifiable, Hashable {
    var id: String
    var runId: String
    var kind: String            // user | agent | reasoning | command | fileChange | mcp | web | plan | error | other
    var status: String
    var text: String
    var command: String?
    var exitCode: Int?
    var output: String?
    var files: [WFile]?
    var by: String?
    var bg: Bool?
    var startedAt: Int64
    var endedAt: Int64?
    var `repeat`: Int?
    var attachments: [OAttachment]?
    /// A tool call that a Code Mode script made: the script item's id.
    var parentId: String?
    /// Set on the client: this scheduled turn stands for this many identical runs, the first at wakeSince.
    var wakeRuns: Int?
    var wakeSince: Int64?

    var failed: Bool { status == "failed" || (exitCode ?? 0) != 0 }

    /// Orders items by timestamp, then arrival index, then numeric ID (so @t2 sorts before @t10).
    static func inOrder(_ a: WItem, _ b: WItem, order: [String: Int] = [:]) -> Bool {
        if a.startedAt != b.startedAt { return a.startedAt < b.startedAt }
        if let oa = order[a.id], let ob = order[b.id], oa != ob { return oa < ob }
        let cmp = a.id.compare(b.id, options: .numeric)
        if cmp != .orderedSame { return cmp == .orderedAscending }
        return a.id < b.id
    }
}

extension WItem {
    private enum CodingKeys: String, CodingKey {
        case id, runId, kind, status, text, command, exitCode, output, files, by, bg
        case startedAt, endedAt, `repeat`, attachments, parentId, wakeRuns, wakeSince
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id)
        runId = (try? c.decodeIfPresent(String.self, forKey: .runId)) ?? ""
        kind = (try? c.decodeIfPresent(String.self, forKey: .kind)) ?? "other"
        status = (try? c.decodeIfPresent(String.self, forKey: .status)) ?? ""
        text = (try? c.decodeIfPresent(String.self, forKey: .text)) ?? ""
        command = try? c.decodeIfPresent(String.self, forKey: .command)
        exitCode = try? c.decodeIfPresent(Int.self, forKey: .exitCode)
        output = try? c.decodeIfPresent(String.self, forKey: .output)
        files = (try? c.decodeIfPresent([Lossy<WFile>].self, forKey: .files))?.compactMap(\.value)
        by = try? c.decodeIfPresent(String.self, forKey: .by)
        bg = try? c.decodeIfPresent(Bool.self, forKey: .bg)
        startedAt = (try? c.decodeIfPresent(Int64.self, forKey: .startedAt)) ?? 0
        endedAt = try? c.decodeIfPresent(Int64.self, forKey: .endedAt)
        `repeat` = try? c.decodeIfPresent(Int.self, forKey: .`repeat`)
        attachments = (try? c.decodeIfPresent([Lossy<OAttachment>].self, forKey: .attachments))?.compactMap(\.value)
        parentId = try? c.decodeIfPresent(String.self, forKey: .parentId)
        wakeRuns = try? c.decodeIfPresent(Int.self, forKey: .wakeRuns)
        wakeSince = try? c.decodeIfPresent(Int64.self, forKey: .wakeSince)
    }
}

enum WakeFold {
    /// Back-to-back runs of one scheduled task with the same answer show as the newest run plus a count.
    static func fold(_ items: [WItem]) -> [WItem] {
        var runs: [[WItem]] = []
        for it in items {
            if let last = runs.last?.last, last.runId == it.runId { runs[runs.count - 1].append(it) } else { runs.append([it]) }
        }
        var out: [[WItem]] = []
        for r in runs {
            if let prev = out.last, let w = wake(r), let pw = wake(prev), w.text == pw.text,
               !r.contains(where: { $0.status == "started" }), let a = answer(r), a == answer(prev) {
                var cur = r
                if let i = cur.firstIndex(where: { $0.id == w.id }) {
                    cur[i].wakeRuns = (pw.wakeRuns ?? 1) + 1
                    cur[i].wakeSince = pw.wakeSince ?? pw.startedAt
                }
                out[out.count - 1] = cur
            } else {
                out.append(r)
            }
        }
        return out.flatMap { $0 }
    }

    /// "Scheduled task: X watch (long instructions…)" reads as "Scheduled task: X watch".
    static func title(_ t: String) -> String {
        guard let head = t.range(of: ": ") else { return t }
        let body = t[head.upperBound...]
        var short = Substring(body)
        for sep in [" (", ". "] {
            if let r = short.range(of: sep), short.distance(from: short.startIndex, to: r.lowerBound) >= 8 { short = short[..<r.lowerBound] }
        }
        return String(t[..<head.upperBound]) + (short.count > 80 ? String(short.prefix(80)) + "…" : String(short))
    }

    private static func wake(_ r: [WItem]) -> WItem? { r.first { $0.kind == "user" && $0.by == "schedule" } }
    private static func answer(_ r: [WItem]) -> String? {
        let t = r.last { $0.kind == "agent" }?.text.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        return t.isEmpty ? nil : t
    }
}

struct WRun: Codable, Identifiable, Hashable {
    var id: String
    var index: Int
    var prompt: String
    var status: String
    var startedAt: Int64
    var endedAt: Int64?
}

struct WatchedItems: Decodable {
    var id: String
    var agent: String?
    var items: [WItem]? { lossyItems?.compactMap(\.value) }
    private var lossyItems: [Lossy<WItem>]?
    var runs: [WRun]?
    var cursor: Int64
    var more: Bool?
    var earlier: Int64?
    var reset: Bool?
    var missing: Bool?

    private enum CodingKeys: String, CodingKey {
        case id, agent, runs, cursor, more, earlier, reset, missing
        case lossyItems = "items"
    }
}

struct WatchedPane: Decodable {
    var registered: Bool?
    var sendable: Bool?
    var live: Bool?
    var agentId: String?
    var paneId: String?
}

// MARK: - Claude Code queue

struct CLIQueueItem: Codable, Identifiable, Hashable {
    var id: String
    var text: String
    var at: Int64
    var kind: String
    /// For a ! command agent-monitor sent: "waiting" or "running" until its result is in the transcript.
    var status: String?
    /// A running ! command's output as the terminal shows it now.
    var live: String?
}

struct CLIQueueView: Decodable {
    var agent: String?
    var supported: Bool
    var items: [CLIQueueItem]?
    var hidden: Int?
    var reachable: Bool
    var note: String?
    var canRemove: Bool
    var removeWhy: String?
    /// Text typed in the terminal's input box and not sent yet.
    var draft: String?
    /// The agent terminal's footer (model, context, mode).
    var statusLine: [String]?
    /// The agent's working line while a turn runs ("Thinking… (12s)").
    var activity: String?
    /// Live ongoing tool block read from the pane above the working line.
    var activityDetail: [String]?
}

// MARK: - Terminal question (a question or plan shown in the Claude Code pane)

struct DaemonQueueItem: Codable, Identifiable, Hashable {
    var uncertain: Bool?
    var id: String
    var threadId: String
    var text: String
    var attachments: [String]?
    var session: String?
    var createdAt: Int64
    var state: String
    var error: String?
    var mode: String?
}

struct DeliveryReceipt: Decodable, Identifiable {
    let id: String
    let state: String
    let mode: String
    let updatedAt: Int64
}

struct QueueResponse: Decodable {
    var receipts: [DeliveryReceipt]?
    var items: [DaemonQueueItem]?
    var paused: String?
    var terminal: [String]?
    var cli: CLIQueueView?
    var statusLine: [String]?
    var activity: String?
    var activityDetail: [String]?
}

typealias DrivenQueueItem = DaemonQueueItem
typealias DrivenQueueView = QueueResponse

struct TermOption: Codable, Hashable {
    var label: String
    var description: String?
    var preview: String? = nil
}

struct TermQuestionItem: Codable, Hashable {
    var question: String
    var header: String?
    var multiSelect: Bool?
    var options: [TermOption]
    var id: String? = nil
    var isOther: Bool? = nil
    var isSecret: Bool? = nil

    var allowOther: Bool { isOther != false }
}

struct TermPlanOption: Codable, Hashable {
    var n: Int
    var label: String
    var feedback: Bool?
}

struct TermQuestion: Decodable {
    var pending: Bool
    var tool: String?
    var toolUseId: String?
    var questions: [TermQuestionItem]?
    var plan: String?
    var planOptions: [TermPlanOption]?
    var held: Bool?
    var sendable: Bool
    var onScreen: Bool
    var why: String?
    var sentAt: Int64?
    /// The question the terminal shows now; earlier ones were answered there.
    var step: Int?
    var reviewTab: Bool? = nil
    var chatOption: Bool? = nil

    var isPlan: Bool { tool == "ExitPlanMode" }
    var shown: Bool { pending && !(held ?? false) && (!(questions ?? []).isEmpty || isPlan || reviewTab == true) }
}

struct TermAnswer: Encodable {
    var option: Int?
    var options: [Int]?
    var text: String?
}

struct TermAnswerBody: Encodable {
    var toolUseId: String?
    var answers: [TermAnswer]?
    var text: String?
    var planOption: Int?
    var action: String? = nil
    var submit: Bool? = nil
    var cancel: Bool? = nil
    var chat: Bool? = nil
}

// MARK: - Subagents (children.go)

struct SessionChild: Decodable, Identifiable, Hashable {
    var key: String
    var kind: String            // subagent | agent | talk
    var agent: String
    var sessionId: String?
    var name: String?
    var subagentType: String?
    var description: String?
    var command: String?
    var model: String?
    var status: String          // running | completed | failed | killed | stopped
    var background: Bool?
    var startedAt: Int64
    var endedAt: Int64?
    var agentId: String?
    var prompt: String?
    var hasTranscript: Bool?
    var id: String { key }

    var title: String {
        for s in [description, name, command] { if let s, !s.isEmpty { return s } }
        return subagentType ?? kind
    }
}

struct SessionChildren: Decodable {
    var id: String
    var count: Int?
    var children: [SessionChild] { lossy?.compactMap(\.value) ?? [] }
    private var lossy: [Lossy<SessionChild>]?
    private enum CodingKeys: String, CodingKey { case id, count, lossy = "children" }
}

struct ResolvedSession: Decodable {
    var resolved: Bool
    var id: String?
    var threadId: String?
    var agent: String?
    var title: String?
    var cwd: String?
}

// MARK: - Plan usage windows (usage_limits.go)

struct UsageWindow: Decodable, Hashable {
    var key: String
    var label: String
    var usedPercent: Double?
    var resetsAt: Int64?
    var expired: Bool?
}

/// Tokens counted from this Mac's transcripts for one window; not the plan limit.
struct UsageLocal: Decodable, Hashable {
    var key: String
    var label: String?
    var from: Int64?
    var aligned: Bool?
    var tokens: TokenUsage
    var costUsd: Double?
    var costEstimated: Bool?
    var messages: Int?
}

/// Tokens one model used in one window, from this Mac's transcripts.
struct ModelUsage: Decodable, Hashable {
    var model: String
    var window: String
    var inTokens: Int64?
    var outTokens: Int64?
    var cacheRead: Int64?
    var cacheWrite: Int64?
    var costUsd: Double?
    var messages: Int?
}

struct AgentUsage: Decodable, Hashable {
    var agent: String
    var plan: String?
    var note: String?
    var installed: Bool?
    var windows: [UsageWindow] = []
    var local: [UsageLocal]?
    var models: [ModelUsage]?
    var credits: JSONValue?
    /// A reached cap, shown as a red line.
    var alert: String?
    /// The plan reading is older than one hour.
    var stale: Bool?
    /// When the plan reading was taken, ms.
    var measuredAt: Int64?
    /// The subscription (hashed key, masked email, organisation) and, in fleet readings, the machine.
    var account: UsageAccount?
    var machine: String?
    /// The Claude login this card reads; nil for the default one.
    var profile: String?
    var hasReading: Bool { windows.contains { $0.usedPercent != nil } }
    var hasLocal: Bool { (local ?? []).contains { $0.tokens.total + $0.tokens.cacheRead + $0.tokens.cacheCreate > 0 } }
    var hasModels: Bool { !(models ?? []).isEmpty }

    init(agent: String, plan: String? = nil, note: String? = nil, installed: Bool? = nil, windows: [UsageWindow] = [],
         local: [UsageLocal]? = nil, models: [ModelUsage]? = nil, credits: JSONValue? = nil) {
        self.agent = agent; self.plan = plan; self.note = note; self.installed = installed
        self.windows = windows; self.local = local; self.models = models; self.credits = credits
    }

    private enum K: String, CodingKey { case agent, plan, note, installed, windows, local, models, credits, alert, stale, measuredAt, account, machine, profile }
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: K.self)
        agent = try c.decode(String.self, forKey: .agent)
        plan = try? c.decodeIfPresent(String.self, forKey: .plan)
        note = try? c.decodeIfPresent(String.self, forKey: .note)
        installed = try? c.decodeIfPresent(Bool.self, forKey: .installed)
        windows = (try? c.decodeIfPresent([Lossy<UsageWindow>].self, forKey: .windows))?.compactMap(\.value) ?? []
        local = (try? c.decodeIfPresent([Lossy<UsageLocal>].self, forKey: .local))?.compactMap(\.value)
        models = (try? c.decodeIfPresent([Lossy<ModelUsage>].self, forKey: .models))?.compactMap(\.value)
        credits = try? c.decodeIfPresent(JSONValue.self, forKey: .credits)
        alert = try? c.decodeIfPresent(String.self, forKey: .alert)
        stale = try? c.decodeIfPresent(Bool.self, forKey: .stale)
        measuredAt = try? c.decodeIfPresent(Int64.self, forKey: .measuredAt)
        account = try? c.decodeIfPresent(UsageAccount.self, forKey: .account)
        machine = try? c.decodeIfPresent(String.self, forKey: .machine)
        profile = try? c.decodeIfPresent(String.self, forKey: .profile)
    }
}

struct UsageAccount: Decodable, Hashable {
    var key: String
    var label: String?
    var org: String?
}

/// One subscription across machines: its newest reading and the machines that use it.
struct UsageGroup: Identifiable {
    var id: String
    var a: AgentUsage
    var machines: [String]

    func who(many: Bool) -> String {
        let org = a.account?.org ?? ""
        let acct = org.isEmpty ? (a.account?.label ?? "") : org
        let whereText = many && !machines.isEmpty ? "on " + machines.joined(separator: ", ") : ""
        return [acct, whereText].filter { !$0.isEmpty }.joined(separator: " · ")
    }

    /// Groups by agent and account; a reading with no account groups by agent and machine.
    static func group(_ list: [AgentUsage]) -> [UsageGroup] {
        let installed = Set(list.filter { $0.installed != false }.map(\.agent))
        var out: [UsageGroup] = []
        for a in list {
            if a.installed == false, installed.contains(a.agent) { continue }
            // The account key differs between machines, so the organisation and masked email identify the subscription.
            let named = [a.account?.org, a.account?.label].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: "/")
            let key = a.agent + "|" + (a.account.map { "acct:" + (named.isEmpty ? $0.key : named) } ?? (a.installed == false ? "off" : "m:" + (a.machine ?? "")))
            func fresh(_ u: AgentUsage) -> Int64 { u.hasReading || u.credits != nil ? max(u.measuredAt ?? 1, 1) : 0 }
            if let i = out.firstIndex(where: { $0.id == key }) {
                if let m = a.machine, !out[i].machines.contains(m) { out[i].machines.append(m) }
                if fresh(a) > fresh(out[i].a) {
                    var n = a
                    n.local = out[i].a.local
                    n.models = out[i].a.models
                    n.profile = n.profile ?? out[i].a.profile
                    out[i].a = n
                }
            } else {
                out.append(UsageGroup(id: key, a: a, machines: a.machine.map { [$0] } ?? []))
            }
        }
        return out
    }
}

struct FleetUsage: Decodable {
    var machines: [FleetMachine]?
    var agents: [AgentUsage]?
}

struct UsageLimits: Decodable {
    var agents: [AgentUsage]?
}

/// GET /api/orch/git?cwd= for a watched session's folder (read only).
struct OGitFile: Decodable, Hashable {
    var path: String
    var status: String
    var add: Int?
    var del: Int?
}

/// GET /api/orch/git/diff: one patch per changed file.
struct ODiffFile: Decodable, Hashable {
    var path: String
    var status: String?
    var add: Int?
    var del: Int?
    var binary: Bool?
    var patch: String?
    var truncated: Bool?
}

struct ODiff: Decodable {
    var files: [ODiffFile]?
    var truncated: Bool?
}

struct OGit: Decodable, Hashable {
    var isRepo: Bool?
    var branch: String?
    var head: String?
    var upstream: String?
    var ahead: Int?
    var behind: Int?
    var dirty: Int?
    var defaultBranch: String?
    var files: [OGitFile]?
}

// MARK: - Orchestrator (orch_api.go, orch_uploads.go, host_registry.go)

/// An uploaded file as the daemon returns it from POST /api/orch/uploads.
struct OAttachment: Codable, Hashable, Identifiable {
    var id: String
    var mime: String
    var name: String?
    var size: Int64?
    var url: String
}

struct OAgentInfo: Decodable, Hashable, Identifiable {
    var id: String
    var name: String
    var kind: String            // claude | codex | acp
    var installed: Bool
    var version: String?
    var modelRows: [ModelOption]?
    var canTerminal: Bool { kind == "claude" || kind == "codex" || id == "cursor" || id == "cursor-agent" }
}

/// The driven thread fields the phone reads.
struct ODriven: Decodable, Hashable {
    var id: String
    var agent: String
    var title: String?
    var cwd: String?
    var status: String
    var parentId: String?
    var children: [String]?
    var error: String?
    /// The CLI session this thread continued ("Continue here"); its earlier turns show above the driven ones.
    var nativeId: String?
    var createdAt: Int64?
    var model: String? = nil
    var effort: String? = nil
    var permissionMode: String? = nil
    var sandbox: String? = nil
    var profile: String? = nil
    var updatedAt: Int64? = nil
    var pinned: Bool? = nil
    var settledAt: Int64? = nil
    var snoozedUntil: Int64? = nil
    /// The daemon's activeStatus (orch_groups.go): a waiting child still runs.
    static func active(_ s: String?) -> Bool { s == "starting" || s == "running" || s == "waiting" }
}

struct ODrivenDetail: Decodable {
    var thread: ODriven
    var items: [WItem] { lossy?.compactMap(\.value) ?? [] }
    /// The event seq at the snapshot; the stream resumes after it. Older daemons omit it.
    var seq: Int64?
    /// Child threads this one started (delegate_task or a fan-out).
    var children: [ODriven]?
    private var lossy: [Lossy<WItem>]?
    private enum CodingKeys: String, CodingKey { case thread, seq, children, lossy = "items" }
}

/// One event from GET /api/orch/stream (orch_hub.go): thread.updated, item.started, item.completed, item.delta and others.
struct OEvent: Decodable {
    var seq: Int64
    var threadId: String
    var type: String
    var data: Payload?

    struct Payload: Decodable {
        var thread: ODriven?
        var item: WItem?
        var itemId: String?
        var text: String?
        var field: String?
        var items: [DaemonQueueItem]?
        var paused: String?
        private enum K: String, CodingKey { case thread, item, itemId, text, field, items, paused }
        init(from decoder: Decoder) throws {
            let c = try decoder.container(keyedBy: K.self)
            thread = try? c.decodeIfPresent(ODriven.self, forKey: .thread)
            item = try? c.decodeIfPresent(WItem.self, forKey: .item)
            itemId = try? c.decodeIfPresent(String.self, forKey: .itemId)
            text = try? c.decodeIfPresent(String.self, forKey: .text)
            field = try? c.decodeIfPresent(String.self, forKey: .field)
            items = (try? c.decodeIfPresent([Lossy<DaemonQueueItem>].self, forKey: .items))?.compactMap(\.value)
            paused = try? c.decodeIfPresent(String.self, forKey: .paused)
        }
    }
}

struct OTerminalStart: Decodable {
    var session: String
    var hostId: String
    var attach: String
}

struct OHostInfo: Decodable {
    var hostId: String
    var agentId: String?
    /// A first-run question on the host screen, such as the folder trust dialog; set only before the session links.
    var prompt: OHostPrompt?
    var screenTail: [String]?
}

struct OHostPrompt: Decodable, Equatable {
    struct Option: Decodable, Equatable { var id: String; var label: String }
    var kind: String
    var agent: String
    var folder: String?
    var title: String?
    var text: String
    var options: [Option]
}

extension WItem {
    func withID(_ id: String) -> WItem {
        var x = self
        x.id = id
        return x
    }
}

// MARK: - Needs you (GET /api/needs-you): the one list every surface draws

struct NeedsYouItem: Decodable, Identifiable {
    var kind: String            // approval | mcp | question | prompt | error
    var key: String
    var sessionId: String?
    var threadId: String?       // a driven thread for "error" items; the resumed thread for a Resume start menu
    var agent: String?
    var cwd: String?
    var title: String?
    var at: Int64
    var answerable: Bool
    var why: String?
    var approval: Approval?
    var mcp: PermissionRequest?
    var question: TermQuestion?
    var message: String?
    var promptKey: String?
    /// A menu on the terminal screen, answered with one of its options.
    var menu: OHostPrompt?
    /// Built on the phone from the older endpoints when the daemon has no /api/needs-you.
    var legacy: Bool?
    var subagent: String? = nil
    var subagentSessionId: String? = nil
    var queueIndex: Int? = nil
    var queueTotal: Int? = nil

    var id: String {
        if let pk = promptKey, !pk.isEmpty {
            if pk.hasPrefix("cursor-wait:") || pk.hasPrefix("claude-wait:") || pk.hasPrefix("cursor-resume:") {
                return pk
            }
            return "\(key)#\(pk)"
        }
        return key
    }
    var project: String { ((cwd ?? "") as NSString).lastPathComponent }
    /// The web panel's title rule: the session title, then the project, then "<Agent> session".
    var displayTitle: String {
        if let t = title, !t.isEmpty { return t }
        return project.isEmpty ? "\(agentName(agent ?? "")) session" : project
    }
}

extension NeedsYouItem {
    private enum CodingKeys: String, CodingKey {
        case kind, key, sessionId, threadId, agent, cwd, title, at, answerable, why
        case approval, mcp, question, message, promptKey, menu, legacy
        case subagent, subagentSessionId, queueIndex, queueTotal
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        key = try c.decode(String.self, forKey: .key)
        kind = (try? c.decodeIfPresent(String.self, forKey: .kind)) ?? "approval"
        sessionId = try? c.decodeIfPresent(String.self, forKey: .sessionId)
        threadId = try? c.decodeIfPresent(String.self, forKey: .threadId)
        agent = try? c.decodeIfPresent(String.self, forKey: .agent)
        cwd = try? c.decodeIfPresent(String.self, forKey: .cwd)
        title = try? c.decodeIfPresent(String.self, forKey: .title)
        at = (try? c.decodeIfPresent(Int64.self, forKey: .at)) ?? 0
        answerable = (try? c.decodeIfPresent(Bool.self, forKey: .answerable)) ?? false
        why = try? c.decodeIfPresent(String.self, forKey: .why)
        approval = try? c.decodeIfPresent(Approval.self, forKey: .approval)
        mcp = try? c.decodeIfPresent(PermissionRequest.self, forKey: .mcp)
        question = try? c.decodeIfPresent(TermQuestion.self, forKey: .question)
        message = try? c.decodeIfPresent(String.self, forKey: .message)
        promptKey = try? c.decodeIfPresent(String.self, forKey: .promptKey)
        menu = try? c.decodeIfPresent(OHostPrompt.self, forKey: .menu)
        legacy = try? c.decodeIfPresent(Bool.self, forKey: .legacy)
        subagent = try? c.decodeIfPresent(String.self, forKey: .subagent)
        subagentSessionId = try? c.decodeIfPresent(String.self, forKey: .subagentSessionId)
        queueIndex = try? c.decodeIfPresent(Int.self, forKey: .queueIndex)
        queueTotal = try? c.decodeIfPresent(Int.self, forKey: .queueTotal)
    }
}

struct NeedsYouResponse: Decodable {
    var items: [NeedsYouItem]?
    var count: Int?

    private enum K: String, CodingKey { case items, count }
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: K.self)
        items = try c.decodeIfPresent([Lossy<NeedsYouItem>].self, forKey: .items)?.compactMap(\.value)
        count = try c.decodeIfPresent(Int.self, forKey: .count)
    }
}

extension AgentUsage {
    /// One line for the thread status area, e.g. "Credits 12.40 of 50.00 USD (25%)"; nil with no reading.
    var creditsLine: String? {
        guard case .object(let o)? = credits else { return nil }
        if case .number(let sp)? = o["spent"], case .number(let li)? = o["limit"] {
            var cur = ""
            if case .string(let c)? = o["currency"], !c.isEmpty { cur = " " + c }
            var pct = li > 0 ? sp / li * 100 : 0
            if case .number(let p)? = o["percent"] { pct = p }
            let capped: Bool = { if case .bool(true)? = o["capReached"] { return true }; return false }()
            return String(format: "Credits %.2f of %.2f%@ (%d%%)", sp, li, cur, Int(pct)) + (capped ? ", cap reached" : "")
        }
        if case .bool(true)? = o["unlimited"] { return "Credits: unlimited" }
        switch o["balance"] {
        case .number(let n)?: return "Credits: " + String(format: n == n.rounded() ? "%.0f" : "%.2f", n)
        case .string(let b)? where !b.isEmpty: return "Credits: \(b)"
        default: return nil
        }
    }
}

// MARK: - Thread capabilities (GET /api/thread/{id}/capabilities)

struct ControlCapability: Decodable, Hashable {
    var supported: Bool = false
    var editable: Bool = false
    var current: String? = nil
    var options: [String] = []

    private enum K: String, CodingKey { case supported, editable, current, options }

    init(supported: Bool = false, editable: Bool = false, current: String? = nil, options: [String] = []) {
        self.supported = supported
        self.editable = editable
        self.current = current
        self.options = options
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        supported = (try? c.decodeIfPresent(Bool.self, forKey: .supported)) ?? false
        editable = (try? c.decodeIfPresent(Bool.self, forKey: .editable)) ?? false
        current = try? c.decodeIfPresent(String.self, forKey: .current)
        if let strs = try? c.decodeIfPresent([String].self, forKey: .options) {
            options = strs
        } else if let objs = try? c.decodeIfPresent([ModelOption].self, forKey: .options) {
            options = objs.map(\.id)
        } else {
            options = []
        }
    }
}

struct ThreadControlsCapability: Decodable, Hashable {
    var model: ControlCapability? = nil
    var mode: ControlCapability? = nil
    var effort: ControlCapability? = nil
}

struct ThreadContextCapability: Decodable, Hashable {
    var used: Int64? = nil
    var window: Int64? = nil
    var percent: Double? = nil
    var source: String? = nil

    private enum K: String, CodingKey { case used, window, percent, usedPct, source }

    init(used: Int64? = nil, window: Int64? = nil, percent: Double? = nil, source: String? = nil) {
        self.used = used
        self.window = window
        self.percent = percent
        self.source = source
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        used = try? c.decodeIfPresent(Int64.self, forKey: .used)
        window = try? c.decodeIfPresent(Int64.self, forKey: .window)
        percent = (try? c.decodeIfPresent(Double.self, forKey: .percent))
            ?? (try? c.decodeIfPresent(Double.self, forKey: .usedPct))
        source = try? c.decodeIfPresent(String.self, forKey: .source)
    }
}

struct ThreadUsageCapability: Decodable, Hashable {
    var fiveHourPct: Double? = nil
    var sevenDayPct: Double? = nil
    var profile: String? = nil
}

struct ThreadDegradedCapability: Decodable, Hashable {
    var code: String? = nil
    var message: String? = nil
    var actionLabel: String? = nil
    var action: String? = nil
}

struct ThreadCapabilities: Decodable, Hashable {
    var generation: String?
    var controller: String?
    var machine: String?
    var nativeId: String?
    var observedAt: String?
    var reasons: [String: String]?
    var threadId: String? = nil
    var kind: String? = nil
    var agent: String? = nil
    var cwd: String? = nil
    var cwdExists: Bool? = nil
    var cwdFallback: String? = nil
    var canSend: Bool? = nil
    var canStop: Bool? = nil
    var canResume: Bool? = nil
    var canQueue: Bool? = nil
    var canSteer: Bool? = nil
    var canFork: Bool? = nil
    var canRevert: Bool? = nil
    var canReview: Bool? = nil
    var canCompact: Bool? = nil
    var canContinueIn: [String]? = nil
    var controls: ThreadControlsCapability? = nil
    var context: ThreadContextCapability? = nil
    var usage: ThreadUsageCapability? = nil
    var degraded: ThreadDegradedCapability? = nil
    var wave5: ThreadWave5Cap? = nil

    private enum K: String, CodingKey {
        case generation, controller, machine, nativeId, observedAt, reasons
        case threadId, kind, agent, cwd, cwdExists, cwdFallback
        case canSend, canStop, canResume, canQueue, canSteer, canFork, canRevert, canReview, canCompact, canContinueIn
        case controls, context, usage, degraded, wave5
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        generation = try? c.decode(String.self, forKey: .generation)
        controller = try? c.decode(String.self, forKey: .controller)
        machine = try? c.decode(String.self, forKey: .machine)
        nativeId = try? c.decode(String.self, forKey: .nativeId)
        observedAt = try? c.decode(String.self, forKey: .observedAt)
        reasons = try? c.decode([String: String].self, forKey: .reasons)
        threadId = try? c.decodeIfPresent(String.self, forKey: .threadId)
        kind = try? c.decodeIfPresent(String.self, forKey: .kind)
        agent = try? c.decodeIfPresent(String.self, forKey: .agent)
        cwd = try? c.decodeIfPresent(String.self, forKey: .cwd)
        cwdExists = try? c.decodeIfPresent(Bool.self, forKey: .cwdExists)
        cwdFallback = try? c.decodeIfPresent(String.self, forKey: .cwdFallback)
        canSend = try? c.decodeIfPresent(Bool.self, forKey: .canSend)
        canStop = try? c.decodeIfPresent(Bool.self, forKey: .canStop)
        canResume = try? c.decodeIfPresent(Bool.self, forKey: .canResume)
        canQueue = try? c.decodeIfPresent(Bool.self, forKey: .canQueue)
        canSteer = try? c.decodeIfPresent(Bool.self, forKey: .canSteer)
        canFork = try? c.decodeIfPresent(Bool.self, forKey: .canFork)
        canRevert = try? c.decodeIfPresent(Bool.self, forKey: .canRevert)
        canReview = try? c.decodeIfPresent(Bool.self, forKey: .canReview)
        canCompact = try? c.decodeIfPresent(Bool.self, forKey: .canCompact)
        if let arr = try? c.decodeIfPresent([String].self, forKey: .canContinueIn) {
            canContinueIn = arr
        } else if let ok = try? c.decodeIfPresent(Bool.self, forKey: .canContinueIn), ok {
            canContinueIn = ["acp"]
        } else {
            canContinueIn = nil
        }
        controls = try? c.decodeIfPresent(ThreadControlsCapability.self, forKey: .controls)
        context = try? c.decodeIfPresent(ThreadContextCapability.self, forKey: .context)
        usage = try? c.decodeIfPresent(ThreadUsageCapability.self, forKey: .usage)
        degraded = try? c.decodeIfPresent(ThreadDegradedCapability.self, forKey: .degraded)
        wave5 = try? c.decodeIfPresent(ThreadWave5Cap.self, forKey: .wave5)
    }
}

// MARK: - Now overview (GET /api/v3/now)

struct NowBar: Decodable, Hashable {
    var from: Int64
    var to: Int64
    var kind: String
}

struct NowLane: Decodable, Hashable, Identifiable {
    var threadId: String
    var drivenId: String? = nil
    var display: String
    var agent: String
    var bars: [NowBar]? = nil
    var id: String { threadId }
}

struct NowResponse: Decodable {
    var needsYou: Int? = nil
    var running: Int? = nil
    var doneToday: Int? = nil
    var spendToday: Double? = nil
    var errorsPerHour: Int? = nil
    var lanes: [NowLane]? = nil
    var from: Int64? = nil
    var to: Int64? = nil
}
