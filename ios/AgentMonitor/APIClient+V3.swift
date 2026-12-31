import Foundation

// Newer daemon routes: hook approvals, alerts, threads, watched items, the Claude Code queue
// and terminal questions. Every request goes through get/post, which add Config.authHeader.
extension APIClient {
    @discardableResult
    func postJSON<B: Encodable>(_ path: String, _ body: B) async throws -> Data {
        var req = URLRequest(url: try url(path))
        req.httpMethod = "POST"
        authorize(&req)
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSONEncoder().encode(body)
        let (data, resp) = try await perform(req)
        try Self.check(resp, data)
        return data
    }

    /// A GET request for a long-lived stream (SSE), with the same auth header.
    func streamRequest(_ path: String) throws -> URLRequest {
        var req = URLRequest(url: try url(path))
        authorize(&req)
        req.setValue("text/event-stream", forHTTPHeaderField: "Accept")
        return req
    }

    // MARK: Hook approvals

    func approvals() async throws -> ApprovalsResponse {
        try await get("/api/approvals", as: ApprovalsResponse.self)
    }

    func decide(_ id: String, _ body: DecideBody) async throws -> Approval? {
        let data = try await postJSON("/api/approvals/\(enc(id))/decide", body)
        return try? JSONDecoder().decode(Approval.self, from: data)
    }

    // MARK: Alerts

    func alerts(limit: Int = 200) async throws -> AlertsResponse {
        try await get("/api/notify?limit=\(limit)", as: AlertsResponse.self)
    }

    func markAlertsRead(ids: [String]? = nil, all: Bool = false) async throws {
        var body: [String: Any] = [:]
        if let ids { body["ids"] = ids }
        if all { body["all"] = true }
        try await post("/api/notify/read", body: body)
    }

    // MARK: Threads


    func watchedItems(_ sessionID: String, after: Int64? = nil, before: Int64? = nil) async throws -> WatchedItems {
        var q = ""
        if let after { q = "?after=\(after)" } else if let before { q = "?before=\(before)" }
        return try await get("/api/session/\(enc(sessionID))/items\(q)", as: WatchedItems.self)
    }

    func watchedPane(_ sessionID: String) async throws -> WatchedPane {
        try await get("/api/session/\(enc(sessionID))/pane", as: WatchedPane.self)
    }

    // MARK: Claude Code queue

    /// Types the message into the CLI; answers whether the busy CLI queued it.
    func cliSend(_ sessionID: String, text: String) async throws -> Bool {
        struct R: Decodable { var queued: Bool? }
        let data = try await post("/api/session/\(enc(sessionID))/cli-queue/send", body: ["text": text])
        return (try? JSONDecoder().decode(R.self, from: data))?.queued ?? false
    }

    func cliQueue(_ sessionID: String, cliAll: Bool = false) async throws -> CLIQueueView {
        let q = cliAll ? "?all=1" : ""
        return try await get("/api/session/\(enc(sessionID))/cli-queue\(q)", as: CLIQueueView.self)
    }

    /// action is send-now, edit, remove, forget or clear-draft; returns edited text when action is edit.
    @discardableResult
    func cliQueueAction(_ sessionID: String, action: String, itemID: String? = nil) async throws -> String? {
        struct R: Decodable { var text: String? }
        var body: [String: Any] = [:]
        if let itemID { body["id"] = itemID }
        let data = try await post("/api/session/\(enc(sessionID))/cli-queue/\(action)", body: body)
        return (try? JSONDecoder().decode(R.self, from: data))?.text
    }

    func cliQueueEdit(_ sessionID: String, itemID: String? = nil) async throws -> String? {
        try await cliQueueAction(sessionID, action: "edit", itemID: itemID)
    }

    func markThread(ids: [String], pinned: Bool? = nil, settled: Bool? = nil, snoozedUntil: Int64? = nil) async throws {
        var body: [String: Any] = ["ids": ids]
        if let pinned { body["pinned"] = pinned }
        if let settled { body["settled"] = settled }
        if let snoozedUntil { body["snoozedUntil"] = snoozedUntil }
        try await post("/api/v3/mark", body: body)
    }

    // MARK: Needs you

    func needsYou() async throws -> NeedsYouResponse {
        try await get("/api/needs-you", as: NeedsYouResponse.self)
    }

    // MARK: Capabilities and Now overview

    func threadCapabilities(_ id: String) async throws -> ThreadCapabilities {
        try await get("/api/thread/\(enc(id))/capabilities", as: ThreadCapabilities.self)
    }

    func now() async throws -> NowResponse {
        try await get("/api/v3/now", as: NowResponse.self)
    }

    // MARK: Terminal question

    func termQuestion(_ sessionID: String) async throws -> TermQuestion {
        try await get("/api/session/\(enc(sessionID))/question", as: TermQuestion.self)
    }

    func answerTerm(_ sessionID: String, _ body: TermAnswerBody) async throws {
        try await postJSON("/api/session/\(enc(sessionID))/answer", body)
    }

    // MARK: Subagents and usage

    func children(_ sessionID: String) async throws -> SessionChildren {
        try await get("/api/session/\(enc(sessionID))/children", as: SessionChildren.self)
    }

    func usageLimits() async throws -> UsageLimits {
        try await get("/api/usage/limits", as: UsageLimits.self)
    }

    func cwdGit(_ cwd: String) async throws -> OGit {
        var c = URLComponents()
        c.queryItems = [URLQueryItem(name: "cwd", value: cwd)]
        let q = (c.percentEncodedQuery ?? "").replacingOccurrences(of: "+", with: "%2B")
        return try await get("/api/orch/git?" + q, as: OGit.self)
    }

    /// The work tree diff of a watched or driven folder; path "" means every changed file.
    func cwdDiff(_ cwd: String, path: String) async throws -> ODiff {
        var c = URLComponents()
        c.queryItems = [URLQueryItem(name: "cwd", value: cwd)] + (path.isEmpty ? [] : [URLQueryItem(name: "path", value: path)])
        let q = (c.percentEncodedQuery ?? "").replacingOccurrences(of: "+", with: "%2B")
        return try await get("/api/orch/git/diff?" + q, as: ODiff.self)
    }

    // MARK: Pairing

    /// Trades a single-use pair code for the device token, which the daemon returns only as the am_device cookie.
    static func redeemPairCode(_ code: String, base: URL) async throws -> String {
        guard let u = URL(string: base.absoluteString + "/api/devices/session") else { throw APIError(message: "Bad server URL") }
        var req = URLRequest(url: u)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSONSerialization.data(withJSONObject: ["code": code])
        let cfg = URLSessionConfiguration.ephemeral
        cfg.httpCookieStorage = nil
        cfg.httpShouldSetCookies = false
        cfg.timeoutIntervalForRequest = 15
        let (data, resp) = try await URLSession(configuration: cfg).data(for: req)
        guard let http = resp as? HTTPURLResponse else { throw APIError(message: "No HTTP response") }
        switch http.statusCode {
        case 200..<300: break
        case 401: throw APIError(message: "The pair code is used, expired (5 minutes) or not valid, or the device was revoked. Add the device again on the Mac and paste the new link.", status: 401)
        case 404: throw APIError(message: "This daemon does not support device pairing yet.", status: 404)
        default: try check(resp, data)
        }
        var fields: [String: String] = [:]
        for (k, v) in http.allHeaderFields { if let k = k as? String, let v = v as? String { fields[k] = v } }
        let cookies = HTTPCookie.cookies(withResponseHeaderFields: fields, for: u)
        guard let tok = cookies.first(where: { $0.name == "am_device" })?.value, tok.hasPrefix("amd_") else {
            throw APIError(message: "The daemon accepted the code but sent no device token.")
        }
        return tok
    }
}

// MARK: - Cursor desktop chats

struct CursorQueuedItem: Decodable, Identifiable, Equatable {
    var id: String
    var text: String
    var images: Int = 0
    var queuedAtMs: Int64 = 0

    private enum K: String, CodingKey { case id, text, images, queuedAtMs }
    init(id: String = "", text: String, images: Int = 0, queuedAtMs: Int64 = 0) {
        self.id = id.isEmpty ? "\(queuedAtMs)-\(text.prefix(24))" : id
        self.text = text
        self.images = images
        self.queuedAtMs = queuedAtMs
    }
    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        let rawText = (try? c.decode(String.self, forKey: .text)) ?? ""
        let rawImages = (try? c.decode(Int.self, forKey: .images)) ?? 0
        let rawMs = (try? c.decode(Int64.self, forKey: .queuedAtMs)) ?? 0
        let rawID = (try? c.decode(String.self, forKey: .id)) ?? ""
        self.init(id: rawID, text: rawText, images: rawImages, queuedAtMs: rawMs)
    }
}

struct CursorChatState: Decodable {
    var listening = false
    var listeningSince: Int64 = 0
    var queued: [String] = []
    var cursorQueued: [CursorQueuedItem] = []
    var bridge = false
    var officialBridge = false
    var extInstalled = false
    var deskAx = false
    var deskConnected = false
    var deskAxTrusted = false
    var cursorRunning: Bool? = nil
    var fullAuto = false
    var subagentRunning = false
    var deliveryMode = "idle"
    var approvalMode = "manual"
    var canContinueAcp = false
    var canSend = false
    var stopped = false
    var stopStatus = ""
    var stopReason = ""
    var stopDetail = ""
    var stopReqId = ""
    var stoppedAt: Int64 = 0
    var canResume = false
    var isSubagent = false
    var parentSessionId: String? = nil
    var parentTitle: String? = nil
    var archived = false
    var draft = false

    private enum K: String, CodingKey {
        case listening, listeningSince, queued, cursorQueued, bridge, officialBridge, extInstalled
        case deskAx, deskConnected, deskAxTrusted, cursorRunning, fullAuto, subagentRunning
        case deliveryMode, approvalMode, canContinueAcp, canSend
        case stopped, stopStatus, stopReason, stopDetail, stopReqId, stoppedAt, canResume
        case isSubagent, parentSessionId, parentTitle, archived, draft
    }
    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        listening = (try? c.decode(Bool.self, forKey: .listening)) ?? false
        listeningSince = (try? c.decode(Int64.self, forKey: .listeningSince)) ?? 0
        queued = (try? c.decode([String].self, forKey: .queued)) ?? []
        cursorQueued = (try? c.decode([CursorQueuedItem].self, forKey: .cursorQueued)) ?? []
        extInstalled = (try? c.decode(Bool.self, forKey: .extInstalled)) ?? false
        bridge = (try? c.decode(Bool.self, forKey: .bridge)) ?? false
        officialBridge = (try? c.decode(Bool.self, forKey: .officialBridge)) ?? false
        deskAx = (try? c.decode(Bool.self, forKey: .deskAx)) ?? false
        deskConnected = (try? c.decode(Bool.self, forKey: .deskConnected)) ?? false
        deskAxTrusted = (try? c.decode(Bool.self, forKey: .deskAxTrusted)) ?? false
        cursorRunning = try? c.decode(Bool.self, forKey: .cursorRunning)
        fullAuto = (try? c.decode(Bool.self, forKey: .fullAuto)) ?? false
        subagentRunning = (try? c.decode(Bool.self, forKey: .subagentRunning)) ?? false
        deliveryMode = (try? c.decode(String.self, forKey: .deliveryMode)) ?? (listening ? "hook-hold" : "idle")
        approvalMode = (try? c.decode(String.self, forKey: .approvalMode)) ?? (bridge ? "classic-ext" : "manual")
        canContinueAcp = (try? c.decode(Bool.self, forKey: .canContinueAcp)) ?? false
        canSend = (try? c.decode(Bool.self, forKey: .canSend)) ?? (listening || officialBridge || deskAx || subagentRunning)
        stopped = (try? c.decode(Bool.self, forKey: .stopped)) ?? false
        stopStatus = (try? c.decode(String.self, forKey: .stopStatus)) ?? ""
        stopReason = (try? c.decode(String.self, forKey: .stopReason)) ?? ""
        stopDetail = (try? c.decode(String.self, forKey: .stopDetail)) ?? ""
        stopReqId = (try? c.decode(String.self, forKey: .stopReqId)) ?? ""
        stoppedAt = (try? c.decode(Int64.self, forKey: .stoppedAt)) ?? 0
        canResume = (try? c.decode(Bool.self, forKey: .canResume)) ?? false
        isSubagent = (try? c.decode(Bool.self, forKey: .isSubagent)) ?? false
        parentSessionId = try? c.decode(String.self, forKey: .parentSessionId)
        parentTitle = try? c.decode(String.self, forKey: .parentTitle)
        archived = (try? c.decode(Bool.self, forKey: .archived)) ?? false
        draft = (try? c.decode(Bool.self, forKey: .draft)) ?? false
    }
}

extension APIClient {
    func cursorChat(_ sessionID: String) async throws -> CursorChatState {
        try await get("/api/cursor/chat/\(enc(sessionID))", as: CursorChatState.self)
    }

    /// Answers true when Cursor queued the message because its turn still runs; a 409 error means Cursor is idle.
    func cursorSend(_ sessionID: String, text: String, deliveryMode: String? = nil, commandId: String = UUID().uuidString, generation: String? = nil) async throws -> Bool {
        struct R: Decodable { var status: String? }
        var body: [String: Any] = ["text": text, "commandId": commandId]
        if let deliveryMode, !deliveryMode.isEmpty { body["deliveryMode"] = deliveryMode }
        let data = try await post("/api/cursor/chat/\(enc(sessionID))/send", body: body, timeout: 30, generation: generation)
        guard let status = try JSONDecoder().decode(R.self, from: data).status, status == "queued" || status == "sent" else {
            throw APIError(message: "Delivery unknown. Check the thread before you send again.")
        }
        return status == "queued"
    }

    func cursorStop(_ sessionID: String) async throws {
        try await post("/api/cursor/chat/\(enc(sessionID))/stop", body: [:], timeout: 30)
    }

    func cursorStopSubagents(_ sessionID: String) async throws {
        try await post("/api/cursor/chat/\(enc(sessionID))/stop-subagents", body: [:], timeout: 30)
    }

    func stopCursorChat(id: String) async throws {
        try await cursorStop(id)
    }

    func cursorResume(_ sessionID: String, key: String? = nil) async throws -> Bool {
        struct R: Decodable { var alreadyRunning: Bool? }
        var body: [String: Any] = [:]
        if let key, !key.isEmpty { body["key"] = key }
        let data = try await post("/api/cursor/chat/\(enc(sessionID))/resume", body: body, timeout: 30)
        return (try? JSONDecoder().decode(R.self, from: data))?.alreadyRunning ?? false
    }

    func cursorDismissStop(_ sessionID: String) async throws {
        try await post("/api/cursor/chat/\(enc(sessionID))/dismiss-stop", body: [:])
    }

    func cursorNativeQueue(_ sessionID: String, action: String, index: Int, text: String? = nil) async throws {
        var body: [String: Any] = ["action": action, "index": index]
        if let text { body["text"] = text }
        try await post("/api/cursor/chat/\(enc(sessionID))/native-queue", body: body, timeout: 30)
    }

    func cursorContinueACP(_ sessionID: String, text: String) async throws -> String {
        struct T: Decodable { var id: String }
        struct R: Decodable { var thread: T }
        let data = try await post("/api/cursor/chat/\(enc(sessionID))/continue-acp", body: ["text": text])
        return try JSONDecoder().decode(R.self, from: data).thread.id
    }

    @discardableResult
    func cursorOpen(_ sessionID: String, text: String = "") async throws -> Bool {
        struct R: Decodable { var plain: Bool? }
        let data = try await post("/api/cursor/chat/\(enc(sessionID))/open", body: ["text": text], timeout: 30)
        return (try? JSONDecoder().decode(R.self, from: data))?.plain ?? false
    }

    func cursorRemove(_ sessionID: String, index: Int, text: String? = nil) async throws {
        var body: [String: Any] = ["index": index]
        if let text { body["text"] = text }
        try await post("/api/cursor/chat/\(enc(sessionID))/remove", body: body)
    }

    func cursorClear(_ sessionID: String) async throws {
        try await post("/api/cursor/chat/\(enc(sessionID))/clear", body: [:])
    }

    func cursorRelease(_ sessionID: String) async throws {
        try await post("/api/cursor/chat/\(enc(sessionID))/release", body: [:])
    }

    func approvalCursorHoldMin() async -> Int {
        struct S: Decodable { var cursorHoldMin: Int? }
        return (try? await get("/api/approvals/settings", as: S.self))?.cursorHoldMin ?? 30
    }

    func setApprovalCursorHoldMin(_ v: Int) async throws {
        try await post("/api/approvals/settings", body: ["cursorHoldMin": v])
    }

    // MARK: - Claude Desktop chats

    func claudeDeskChat(_ sessionID: String) async throws -> ClaudeDeskChatState {
        try await get("/api/claude-desk/chat/\(enc(sessionID))", as: ClaudeDeskChatState.self)
    }

    /// Returns true when Claude Desktop queued the message while running.
    func claudeDeskSend(_ sessionID: String, text: String, commandId: String = UUID().uuidString, generation: String? = nil) async throws -> Bool {
        struct R: Decodable { var status: String? }
        let data = try await post("/api/claude-desk/chat/\(enc(sessionID))/send", body: ["text": text, "commandId": commandId], timeout: 30, generation: generation)
        guard let status = try JSONDecoder().decode(R.self, from: data).status, status == "queued" || status == "sent" else {
            throw APIError(message: "Delivery unknown. Check the thread before you send again.")
        }
        return status == "queued"
    }

    func claudeDeskStop(_ sessionID: String) async throws {
        try await post("/api/claude-desk/chat/\(enc(sessionID))/stop", body: [:], timeout: 30)
    }

    func claudeDeskOpen(_ sessionID: String, text: String = "") async throws {
        var body: [String: Any] = [:]
        if !text.isEmpty { body["text"] = text }
        try await post("/api/claude-desk/chat/\(enc(sessionID))/open", body: body, timeout: 30)
    }

    func claudeDeskClear(_ sessionID: String) async throws {
        try await post("/api/claude-desk/chat/\(enc(sessionID))/clear", body: [:])
    }

    // MARK: - Session restore and resume all

    func resumeCandidates(scope: String? = nil, hours: Int? = nil) async throws -> ResumeCandidatesResponse {
        var items: [URLQueryItem] = []
        if let scope, !scope.isEmpty { items.append(URLQueryItem(name: "scope", value: scope)) }
        if let hours, hours > 0 { items.append(URLQueryItem(name: "hours", value: String(hours))) }
        var path = "/api/v3/resume/candidates"
        if !items.isEmpty {
            var c = URLComponents()
            c.queryItems = items
            if let q = c.percentEncodedQuery { path += "?" + q }
        }
        return try await get(path, as: ResumeCandidatesResponse.self)
    }

    func resumeAll(scope: String? = nil, sessionIDs: [String]? = nil, hours: Int? = nil, maxSessions: Int? = nil) async throws -> ResumeJob {
        struct Body: Encodable {
            var scope: String?
            var sessionIds: [String]?
            var hours: Int?
            var maxSessions: Int?
        }
        let data = try await postJSON("/api/v3/resume/all", Body(scope: scope, sessionIds: sessionIDs, hours: hours, maxSessions: maxSessions))
        return try JSONDecoder().decode(ResumeJob.self, from: data)
    }

    func resumeStatus() async throws -> ResumeStatusResponse {
        try await get("/api/v3/resume/status", as: ResumeStatusResponse.self)
    }

    @discardableResult
    func cancelResumeAll() async throws -> ResumeJob? {
        let data = try await post("/api/v3/resume/cancel", body: [:])
        if let direct = try? JSONDecoder().decode(ResumeJob.self, from: data), !direct.id.isEmpty {
            return direct
        }
        struct Wrap: Decodable { var job: ResumeJob? }
        return (try? JSONDecoder().decode(Wrap.self, from: data))?.job
    }

    func dismissResumeBanner() async throws {
        try await post("/api/v3/resume/dismiss-banner", body: [:])
    }

    func resumeSettings() async throws -> ResumeSettings {
        struct S: Decodable { var resume: ResumeSettings? }
        return (try await get("/api/settings", as: S.self)).resume ?? ResumeSettings()
    }

    func saveResumeSettings(autoResumeOnReboot: Bool? = nil, maxSessions: Int? = nil, delaySec: Int? = nil) async throws -> ResumeSettings {
        struct Patch: Encodable {
            var autoResumeOnReboot: Bool?
            var maxSessions: Int?
            var delaySec: Int?
        }
        struct Req: Encodable { var resume: Patch }
        struct Resp: Decodable { var resume: ResumeSettings? }
        let data = try await postJSON("/api/settings", Req(resume: Patch(autoResumeOnReboot: autoResumeOnReboot, maxSessions: maxSessions, delaySec: delaySec)))
        return (try? JSONDecoder().decode(Resp.self, from: data))?.resume ?? ResumeSettings()
    }
}

struct ResumeSettings: Codable, Equatable {
    var autoResumeOnReboot = true
    var maxSessions = 15
    var delaySec = 8
    var staggerMs = 1500

    init(autoResumeOnReboot: Bool = true, maxSessions: Int = 15, delaySec: Int = 8, staggerMs: Int = 1500) {
        self.autoResumeOnReboot = autoResumeOnReboot
        self.maxSessions = maxSessions
        self.delaySec = delaySec
        self.staggerMs = staggerMs
    }

    private enum K: String, CodingKey {
        case autoResumeOnReboot, maxSessions, delaySec, staggerMs
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        autoResumeOnReboot = (try? c.decode(Bool.self, forKey: .autoResumeOnReboot)) ?? true
        maxSessions = (try? c.decode(Int.self, forKey: .maxSessions)) ?? 15
        delaySec = (try? c.decode(Int.self, forKey: .delaySec)) ?? 8
        staggerMs = (try? c.decode(Int.self, forKey: .staggerMs)) ?? 1500
    }
}

struct ResumeCandidate: Decodable, Identifiable, Equatable {
    var id: String { agentId }
    var agentId = ""
    var tool = ""
    var sessionId = ""
    var threadId = ""
    var title = ""
    var cwd = ""
    var repo = ""
    var branch = ""
    var model = ""
    var lastActivityAt: Int64 = 0
    var source = ""
    var eligible = false
    var reason = ""

    private enum K: String, CodingKey {
        case agentId, tool, sessionId, threadId, title, cwd, repo, branch, model, lastActivityAt, source, eligible, reason
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        agentId = (try? c.decode(String.self, forKey: .agentId)) ?? ""
        tool = (try? c.decode(String.self, forKey: .tool)) ?? ""
        sessionId = (try? c.decode(String.self, forKey: .sessionId)) ?? ""
        threadId = (try? c.decode(String.self, forKey: .threadId)) ?? ""
        title = (try? c.decode(String.self, forKey: .title)) ?? ""
        cwd = (try? c.decode(String.self, forKey: .cwd)) ?? ""
        repo = (try? c.decode(String.self, forKey: .repo)) ?? ""
        branch = (try? c.decode(String.self, forKey: .branch)) ?? ""
        model = (try? c.decode(String.self, forKey: .model)) ?? ""
        lastActivityAt = (try? c.decode(Int64.self, forKey: .lastActivityAt)) ?? 0
        source = (try? c.decode(String.self, forKey: .source)) ?? ""
        eligible = (try? c.decode(Bool.self, forKey: .eligible)) ?? false
        reason = (try? c.decode(String.self, forKey: .reason)) ?? ""
    }
}

struct ResumeBootInfo: Decodable, Equatable {
    var currentBootId = ""
    var currentBootSec: Int64 = 0
    var lastBootId = ""
    var lastBootCapturedAt: Int64 = 0
    var lastBootDetectedAt: Int64 = 0
    var lastBootCount = 0
    var unresumedLastBoot = 0
    var hasUnresumedLastBoot = false
    var bannerDismissed = false
    var autoResumedThisBoot = false
    var autoResumedAt: Int64 = 0

    init() {}

    private enum K: String, CodingKey {
        case currentBootId, currentBootSec, lastBootId, lastBootCapturedAt, lastBootDetectedAt
        case lastBootCount, unresumedLastBoot, hasUnresumedLastBoot, bannerDismissed
        case autoResumedThisBoot, autoResumedAt
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        currentBootId = (try? c.decode(String.self, forKey: .currentBootId)) ?? ""
        currentBootSec = (try? c.decode(Int64.self, forKey: .currentBootSec)) ?? 0
        lastBootId = (try? c.decode(String.self, forKey: .lastBootId)) ?? ""
        lastBootCapturedAt = (try? c.decode(Int64.self, forKey: .lastBootCapturedAt)) ?? 0
        lastBootDetectedAt = (try? c.decode(Int64.self, forKey: .lastBootDetectedAt)) ?? 0
        lastBootCount = (try? c.decode(Int.self, forKey: .lastBootCount)) ?? 0
        unresumedLastBoot = (try? c.decode(Int.self, forKey: .unresumedLastBoot)) ?? 0
        hasUnresumedLastBoot = (try? c.decode(Bool.self, forKey: .hasUnresumedLastBoot)) ?? false
        bannerDismissed = (try? c.decode(Bool.self, forKey: .bannerDismissed)) ?? false
        autoResumedThisBoot = (try? c.decode(Bool.self, forKey: .autoResumedThisBoot)) ?? false
        autoResumedAt = (try? c.decode(Int64.self, forKey: .autoResumedAt)) ?? 0
    }
}

struct ResumeCounts: Decodable, Equatable {
    var lastBootTotal = 0
    var lastBootEligible = 0
    var recentTotal = 0
    var recentEligible = 0

    init() {}

    private enum K: String, CodingKey { case lastBootTotal, lastBootEligible, recentTotal, recentEligible }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        lastBootTotal = (try? c.decode(Int.self, forKey: .lastBootTotal)) ?? 0
        lastBootEligible = (try? c.decode(Int.self, forKey: .lastBootEligible)) ?? 0
        recentTotal = (try? c.decode(Int.self, forKey: .recentTotal)) ?? 0
        recentEligible = (try? c.decode(Int.self, forKey: .recentEligible)) ?? 0
    }
}

struct ResumeJobItem: Decodable, Identifiable, Equatable {
    var id: String { agentId }
    var agentId = ""
    var tool = ""
    var sessionId = ""
    var threadId = ""
    var title = ""
    var cwd = ""
    var status = ""
    var readiness = ""
    var reason = ""
    var error = ""
    var hostId = ""
    var tmux = ""
    var attach = ""
    var startedAt: Int64 = 0
    var endedAt: Int64 = 0

    private enum K: String, CodingKey {
        case agentId, tool, sessionId, threadId, title, cwd, status, readiness, reason, error, hostId, tmux, attach, startedAt, endedAt
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        agentId = (try? c.decode(String.self, forKey: .agentId)) ?? ""
        tool = (try? c.decode(String.self, forKey: .tool)) ?? ""
        sessionId = (try? c.decode(String.self, forKey: .sessionId)) ?? ""
        threadId = (try? c.decode(String.self, forKey: .threadId)) ?? ""
        title = (try? c.decode(String.self, forKey: .title)) ?? ""
        cwd = (try? c.decode(String.self, forKey: .cwd)) ?? ""
        status = (try? c.decode(String.self, forKey: .status)) ?? ""
        readiness = (try? c.decode(String.self, forKey: .readiness)) ?? ""
        reason = (try? c.decode(String.self, forKey: .reason)) ?? ""
        error = (try? c.decode(String.self, forKey: .error)) ?? ""
        hostId = (try? c.decode(String.self, forKey: .hostId)) ?? ""
        tmux = (try? c.decode(String.self, forKey: .tmux)) ?? ""
        attach = (try? c.decode(String.self, forKey: .attach)) ?? ""
        startedAt = (try? c.decode(Int64.self, forKey: .startedAt)) ?? 0
        endedAt = (try? c.decode(Int64.self, forKey: .endedAt)) ?? 0
    }
}

struct ResumeJob: Decodable, Identifiable, Equatable {
    var id = ""
    var trigger = ""
    var scope = ""
    var status = ""
    var startedAt: Int64 = 0
    var finishedAt: Int64 = 0
    var total = 0
    var queued = 0
    var starting = 0
    var started = 0
    var skipped = 0
    var failed = 0
    var cancelled = 0
    var maxSessions = 0
    var truncated = 0
    var items: [ResumeJobItem] = []

    var processedCount: Int { started + skipped + failed + cancelled }
    var isRunning: Bool { status == "running" }

    private enum K: String, CodingKey {
        case id, trigger, scope, status, startedAt, finishedAt
        case total, queued, starting, started, skipped, failed, cancelled, maxSessions, truncated, items
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        id = (try? c.decode(String.self, forKey: .id)) ?? ""
        trigger = (try? c.decode(String.self, forKey: .trigger)) ?? ""
        scope = (try? c.decode(String.self, forKey: .scope)) ?? ""
        status = (try? c.decode(String.self, forKey: .status)) ?? ""
        startedAt = (try? c.decode(Int64.self, forKey: .startedAt)) ?? 0
        finishedAt = (try? c.decode(Int64.self, forKey: .finishedAt)) ?? 0
        total = (try? c.decode(Int.self, forKey: .total)) ?? 0
        queued = (try? c.decode(Int.self, forKey: .queued)) ?? 0
        starting = (try? c.decode(Int.self, forKey: .starting)) ?? 0
        started = (try? c.decode(Int.self, forKey: .started)) ?? 0
        skipped = (try? c.decode(Int.self, forKey: .skipped)) ?? 0
        failed = (try? c.decode(Int.self, forKey: .failed)) ?? 0
        cancelled = (try? c.decode(Int.self, forKey: .cancelled)) ?? 0
        maxSessions = (try? c.decode(Int.self, forKey: .maxSessions)) ?? 0
        truncated = (try? c.decode(Int.self, forKey: .truncated)) ?? 0
        items = (try? c.decode([ResumeJobItem].self, forKey: .items)) ?? []
    }
}

struct ResumeCandidatesResponse: Decodable, Equatable {
    var scope = "recent"
    var defaultScope = "recent"
    var hours = 24
    var boot = ResumeBootInfo()
    var settings = ResumeSettings()
    var counts = ResumeCounts()
    var candidates: [ResumeCandidate] = []
    var activeJob: ResumeJob?
    var lastBootRun: ResumeJob?

    private enum K: String, CodingKey {
        case scope, defaultScope, hours, boot, settings, counts, candidates, activeJob, lastBootRun
    }

    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        scope = (try? c.decode(String.self, forKey: .scope)) ?? "recent"
        defaultScope = (try? c.decode(String.self, forKey: .defaultScope)) ?? "recent"
        hours = (try? c.decode(Int.self, forKey: .hours)) ?? 24
        boot = (try? c.decode(ResumeBootInfo.self, forKey: .boot)) ?? ResumeBootInfo()
        settings = (try? c.decode(ResumeSettings.self, forKey: .settings)) ?? ResumeSettings()
        counts = (try? c.decode(ResumeCounts.self, forKey: .counts)) ?? ResumeCounts()
        candidates = (try? c.decode([ResumeCandidate].self, forKey: .candidates)) ?? []
        activeJob = try? c.decode(ResumeJob.self, forKey: .activeJob)
        lastBootRun = try? c.decode(ResumeJob.self, forKey: .lastBootRun)
    }
}

struct ResumeStatusResponse: Decodable, Equatable {
    var job: ResumeJob?
    var lastBootRun: ResumeJob?
}

typealias ClaudeDeskChatStatus = ClaudeDeskChatState

struct ClaudeDeskChatState: Decodable, Equatable {
    var sessionId = ""
    var bridgeReady = false
    var deskConnected = false
    var axTrusted = false
    var appRunning = false
    var running = false
    var canSend = false
    var deliveryMode = ""
    var queued: [String] = []
    var model = ""
    var effort = ""
    var mode = ""

    private enum K: String, CodingKey {
        case sessionId, bridgeReady, deskConnected, axTrusted, appRunning, running, canSend
        case deliveryMode, queued, model, effort, mode
    }
    init(from d: Decoder) throws {
        let c = try d.container(keyedBy: K.self)
        sessionId = (try? c.decode(String.self, forKey: .sessionId)) ?? ""
        bridgeReady = (try? c.decode(Bool.self, forKey: .bridgeReady)) ?? false
        deskConnected = (try? c.decode(Bool.self, forKey: .deskConnected)) ?? false
        axTrusted = (try? c.decode(Bool.self, forKey: .axTrusted)) ?? false
        appRunning = (try? c.decode(Bool.self, forKey: .appRunning)) ?? false
        running = (try? c.decode(Bool.self, forKey: .running)) ?? false
        canSend = (try? c.decode(Bool.self, forKey: .canSend)) ?? bridgeReady
        deliveryMode = (try? c.decode(String.self, forKey: .deliveryMode)) ?? ""
        queued = (try? c.decode([String].self, forKey: .queued)) ?? []
        model = (try? c.decode(String.self, forKey: .model)) ?? ""
        effort = (try? c.decode(String.self, forKey: .effort)) ?? ""
        mode = (try? c.decode(String.self, forKey: .mode)) ?? ""
    }
}
