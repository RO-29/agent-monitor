import Foundation

// Orchestrator routes: agents, new threads (driven or in a terminal), driven chat, uploads and subagent transcripts.
extension APIClient {
    func orchAgents() async throws -> [OAgentInfo] {
        var req = URLRequest(url: try url("/api/orch/agents"))
        authorize(&req)
        let (data, resp) = try await session.data(for: req)
        try Self.check(resp, data)
        struct Wrap: Decodable { var agents: [Lossy<OAgentInfo>]? }
        if let arr = try? JSONDecoder().decode([Lossy<OAgentInfo>].self, from: data) { return arr.compactMap(\.value) }
        return (try JSONDecoder().decode(Wrap.self, from: data).agents ?? []).compactMap(\.value)
    }

    /// POST /api/models/probe: one real CLI call with the model under the login; status is verified, denied, limited or error.
    func probeModel(profile: String, model: String) async throws -> String {
        struct R: Decodable { var status: String }
        let data = try await post("/api/models/probe", body: ["agent": "claude", "profile": profile.isEmpty ? "default" : profile, "model": model], timeout: 90)
        return try JSONDecoder().decode(R.self, from: data).status
    }

    /// POST /api/orch/threads; returns the new driven thread id.
    func createThread(_ body: [String: Any]) async throws -> String {
        struct R: Decodable { struct T: Decodable { var id: String }; var thread: T }
        let data = try await post("/api/orch/threads", body: body)
        return try JSONDecoder().decode(R.self, from: data).thread.id
    }

    /// POST /api/orch/continue; returns the new driven thread id, or nil when resumed in a terminal.
    func continueIn(sessionId: String, targetAgent: String, cwd: String? = nil, model: String? = nil, mode: String? = nil, followUp: String? = nil) async throws -> String? {
        struct R: Decodable { struct T: Decodable { var id: String }; var thread: T? }
        var body: [String: Any] = ["sessionId": sessionId, "targetAgent": targetAgent]
        if let cwd, !cwd.trimmingCharacters(in: .whitespaces).isEmpty {
            body["cwd"] = cwd.trimmingCharacters(in: .whitespaces)
        }
        if let model, !model.trimmingCharacters(in: .whitespaces).isEmpty {
            body["model"] = model.trimmingCharacters(in: .whitespaces)
        }
        if let mode, !mode.trimmingCharacters(in: .whitespaces).isEmpty {
            body["mode"] = mode.trimmingCharacters(in: .whitespaces)
        }
        if let followUp, !followUp.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            let trimmed = followUp.trimmingCharacters(in: .whitespacesAndNewlines)
            body["followUp"] = trimmed
            body["prompt"] = trimmed
        }
        do {
            let data = try await post("/api/orch/continue", body: body)
            return try JSONDecoder().decode(R.self, from: data).thread?.id
        } catch let e as APIError where e.status == 409 && e.message == "live" {
            throw APIError(message: "The terminal still owns this session. Exit it there first, then try again.", status: 409)
        }
    }

    func startTerminal(_ body: [String: Any]) async throws -> OTerminalStart {
        let data = try await post("/api/orch/terminal", body: body)
        return try JSONDecoder().decode(OTerminalStart.self, from: data)
    }

    func hostInfo(_ hostID: String) async throws -> OHostInfo {
        try await get("/api/hosts/\(enc(hostID))", as: OHostInfo.self)
    }

    /// Picks an option of the prompt the host shows, for example "trust" or "cancel".
    func answerHost(_ hostID: String, option: String) async throws {
        _ = try await post("/api/hosts/\(enc(hostID))/answer", body: ["option": option])
    }

    func drivenDetail(_ id: String) async throws -> ODrivenDetail {
        try await get("/api/orch/threads/\(enc(id))", as: ODrivenDetail.self)
    }

    /// Server-sent events after `after`, for every driven thread; ends when the connection drops.
    func orchStream(after: Int64) -> AsyncThrowingStream<OEvent, Error> {
        AsyncThrowingStream { cont in
            let task = Task {
                do {
                    var req = URLRequest(url: try url("/api/orch/stream?after=\(after)"))
                    req.setValue("text/event-stream", forHTTPHeaderField: "Accept")
                    authorize(&req)
                    let cfg = URLSessionConfiguration.default
                    // The daemon sends a heartbeat every 15 s, so 45 s of silence means a dead link.
                    cfg.timeoutIntervalForRequest = 45
                    cfg.timeoutIntervalForResource = 24 * 3600
                    let s = URLSession(configuration: cfg)
                    defer { s.invalidateAndCancel() }
                    let (bytes, resp) = try await s.bytes(for: req)
                    if let http = resp as? HTTPURLResponse, !(200..<300).contains(http.statusCode) {
                        throw APIError(message: "HTTP \(http.statusCode)", status: http.statusCode)
                    }
                    for try await line in bytes.lines {
                        guard line.hasPrefix("data:") else { continue }
                        let json = line.dropFirst(5).drop { $0 == " " }
                        if let ev = try? JSONDecoder().decode(OEvent.self, from: Data(json.utf8)) { cont.yield(ev) }
                    }
                    cont.finish()
                } catch {
                    cont.finish(throwing: error)
                }
            }
            cont.onTermination = { _ in task.cancel() }
        }
    }

    func drivenSend(_ id: String, text: String, attachments: [String]) async throws {
        var body: [String: Any] = ["text": text]
        if !attachments.isEmpty { body["attachments"] = attachments }
        try await post("/api/orch/threads/\(enc(id))/messages", body: body)
    }

    /// Stops the running turn of a driven thread; cascade stops subagents too.
    func drivenInterrupt(_ id: String, cascade: Bool = false) async throws {
        try await post("/api/orch/threads/\(enc(id))/interrupt", body: cascade ? ["cascade": true] : nil)
    }

    func drivenMode(_ id: String, mode: String) async throws {
        try await post("/api/orch/threads/\(enc(id))/mode", body: ["mode": mode, "value": mode])
    }

    func drivenSetMode(thread: String, mode: String) async throws {
        try await drivenMode(thread, mode: mode)
    }

    func drivenModel(_ id: String, model: String) async throws {
        try await post("/api/orch/threads/\(enc(id))/model", body: ["model": model, "value": model])
    }

    func drivenSetModel(thread: String, model: String) async throws {
        try await drivenModel(thread, model: model)
    }

    func drivenEffort(_ id: String, effort: String) async throws {
        try await post("/api/orch/threads/\(enc(id))/effort", body: ["effort": effort])
    }

    func drivenCompact(_ id: String) async throws {
        try await post("/api/orch/threads/\(enc(id))/compact", body: [:])
    }

    func drivenClose(_ id: String) async throws {
        try await post("/api/orch/threads/\(enc(id))/close", body: [:])
    }

    func drivenAllowOnce(_ id: String) async throws {
        try await post("/api/orch/threads/\(enc(id))/allow-once", body: [:])
    }

    func drivenUnblockSpend(thread: String) async throws {
        try await drivenAllowOnce(thread)
    }

    /// Adds a message to a driven thread's queue: it goes when the running turn ends.
    func drivenQueue(_ id: String, text: String, attachments: [String]) async throws {
        var body: [String: Any] = ["text": text]
        if !attachments.isEmpty { body["attachments"] = attachments }
        try await post("/api/queue/\(enc(id))", body: body)
    }

    func drivenQueue(thread: String) async throws -> DrivenQueueView {
        try await threadQueue(thread)
    }

    func threadQueue(_ threadID: String, session: String? = nil, cliAll: Bool = false) async throws -> QueueResponse {
        var items: [URLQueryItem] = []
        if let session, !session.isEmpty { items.append(URLQueryItem(name: "session", value: session)) }
        if cliAll { items.append(URLQueryItem(name: "cliAll", value: "1")) }
        var c = URLComponents()
        c.queryItems = items.isEmpty ? nil : items
        let q = (c.percentEncodedQuery ?? "").replacingOccurrences(of: "+", with: "%2B")
        return try await get("/api/queue/\(enc(threadID))" + (q.isEmpty ? "" : "?" + q), as: QueueResponse.self)
    }

    func queueSendNow(_ threadID: String, itemID: String, steer: Bool = false) async throws {
        try await post("/api/queue/\(enc(threadID))/\(enc(itemID))/send-now", body: steer ? ["steer": true] : [:])
    }

    func drivenQueueSendNow(thread: String, id: String, steer: Bool = false) async throws {
        try await queueSendNow(thread, itemID: id, steer: steer)
    }

    func queueDelete(_ threadID: String, itemID: String) async throws {
        try await delete("/api/queue/\(enc(threadID))/\(enc(itemID))")
    }

    func drivenQueueRemove(thread: String, id: String) async throws {
        try await queueDelete(thread, itemID: id)
    }

    func queueEdit(_ threadID: String, itemID: String, text: String) async throws {
        try await patch("/api/queue/\(enc(threadID))/\(enc(itemID))", body: ["text": text])
    }

    func drivenQueueEdit(thread: String, id: String, text: String) async throws {
        try await queueEdit(thread, itemID: id, text: text)
    }

    /// Renames a driven thread.
    func drivenRename(_ id: String, title: String) async throws {
        try await post("/api/orch/threads/\(enc(id))/rename", body: ["title": title])
    }

    /// Saves the user's title for a watched session (store id such as claude:<uuid>).
    func sessionRename(_ id: String, title: String) async throws {
        try await post("/api/session-title", body: ["id": id, "title": title])
    }

    /// Settles or unsettles a driven thread.
    func drivenSettle(_ id: String, settled: Bool = true) async throws {
        try await post("/api/orch/threads/\(enc(id))/settle", body: ["settled": settled])
    }

    func drivenPin(_ id: String, pinned: Bool) async throws {
        try await post("/api/orch/threads/\(enc(id))/pin", body: ["pinned": pinned])
    }

    func drivenSnooze(_ id: String, until: Int64) async throws {
        try await post("/api/orch/threads/\(enc(id))/snooze", body: ["until": until])
    }

    /// Types the message into the CLI with optional upload ids; answers whether the busy CLI queued it.
    func cliSend(_ sessionID: String, text: String, attachments: [String]) async throws -> Bool {
        try await cliSendFull(sessionID, text: text, attachments: attachments).queued
    }

    struct CLISent { var queued: Bool; var panel: String; var menu: Bool; var transport: String? = nil }

    /// As cliSend, plus the panel a Claude slash command drew (/usage); menu means it waits in the terminal.
    func cliSendFull(_ sessionID: String, text: String, attachments: [String]) async throws -> CLISent {
        struct R: Decodable { var queued: Bool?; var panel: String?; var menu: Bool?; var transport: String? }
        var body: [String: Any] = ["text": text]
        if !attachments.isEmpty { body["attachments"] = attachments }
        let data = try await post("/api/session/\(enc(sessionID))/cli-queue/send", body: body)
        let r = try? JSONDecoder().decode(R.self, from: data)
        return CLISent(queued: r?.queued ?? false, panel: r?.panel ?? "", menu: r?.menu ?? false, transport: r?.transport)
    }

    func subagentItems(_ sessionID: String, agentID: String, after: Int64?) async throws -> WatchedItems {
        let q = after.map { "?after=\($0)" } ?? ""
        return try await get("/api/session/\(enc(sessionID))/children/\(enc(agentID))/items\(q)", as: WatchedItems.self)
    }

    func resolveSession(_ id: String, prefer: String? = nil) async throws -> ResolvedSession {
        let q = (prefer?.isEmpty == false) ? "?prefer=\(enc(prefer!))" : ""
        return try await get("/api/session/\(enc(id))/resolve\(q)", as: ResolvedSession.self)
    }

    /// all=1 keeps child threads, which the daemon drops otherwise; the home list filters them out.
    func threadsCompact() async throws -> ThreadsResponse {
        try await get(threadsPath([("compact", "1"), ("all", "1"), ("days", "30")]), as: ThreadsResponse.self)
    }

    /// One page of threads older than `before` (ms), newest first.
    func threadsOlder(before: Int64, limit: Int) async throws -> ThreadsResponse {
        try await get(threadsPath([("compact", "1"), ("all", "1"), ("before", String(before)), ("limit", String(limit))]), as: ThreadsResponse.self)
    }

    private func threadsPath(_ items: [(String, String)]) -> String {
        var c = URLComponents()
        c.path = "/api/v3/threads"
        c.queryItems = items.map { URLQueryItem(name: $0.0, value: $0.1) }
        return c.string ?? "/api/v3/threads"
    }

    /// Multipart POST /api/orch/uploads with progress; threadId only for a driven thread (ot_...).
    func upload(data: Data, name: String, mime: String, threadID: String?, progress: @escaping @Sendable (Double) -> Void) async throws -> OAttachment {
        var req = URLRequest(url: try url("/api/orch/uploads"))
        req.httpMethod = "POST"
        req.timeoutInterval = 120
        authorize(&req)
        let boundary = "am-\(UUID().uuidString)"
        req.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
        var body = Data()
        func line(_ s: String) { body.append(Data((s + "\r\n").utf8)) }
        if let t = threadID, t.hasPrefix("ot_") {
            line("--\(boundary)")
            line("Content-Disposition: form-data; name=\"threadId\"")
            line("")
            line(t)
        }
        let safe = name.replacingOccurrences(of: "\"", with: "'").replacingOccurrences(of: "\r", with: "").replacingOccurrences(of: "\n", with: "")
        line("--\(boundary)")
        line("Content-Disposition: form-data; name=\"file\"; filename=\"\(safe)\"")
        line("Content-Type: \(mime)")
        line("")
        body.append(data)
        line("")
        line("--\(boundary)--")
        let (resp, http) = try await session.upload(for: req, from: body, delegate: UploadProgress(progress))
        do {
            try Self.check(http, resp)
        } catch let e as APIError {
            throw Self.uploadError(e, mime: mime)
        }
        struct Wrap: Decodable { var upload: OAttachment? }
        if let w = try? JSONDecoder().decode(Wrap.self, from: resp), let u = w.upload { return u }
        return try JSONDecoder().decode(OAttachment.self, from: resp)
    }

    /// Older daemons take only images up to 10 MB; say so plainly.
    static func uploadError(_ e: APIError, mime: String) -> APIError {
        switch e.status {
        case 404, 405:
            return APIError(message: "This daemon cannot take attachments. Update agent-monitor on the Mac.", status: e.status)
        case 415:
            return APIError(message: "This daemon accepts only PNG, JPEG, WebP and GIF images. Update agent-monitor on the Mac to send PDFs and text files.", status: e.status)
        case 400 where !mime.hasPrefix("image/"):
            return APIError(message: "This daemon accepts only PNG, JPEG, WebP and GIF images. Update agent-monitor on the Mac to send PDFs and text files.", status: e.status)
        case 413:
            return APIError(message: "The file is too large for this daemon. \(e.message)", status: e.status)
        default:
            return e
        }
    }
}

private final class UploadProgress: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    let onProgress: @Sendable (Double) -> Void
    init(_ f: @escaping @Sendable (Double) -> Void) { onProgress = f }
    func urlSession(_ session: URLSession, task: URLSessionTask, didSendBodyData bytesSent: Int64, totalBytesSent: Int64, totalBytesExpectedToSend: Int64) {
        guard totalBytesExpectedToSend > 0 else { return }
        onProgress(Double(totalBytesSent) / Double(totalBytesExpectedToSend))
    }
}
