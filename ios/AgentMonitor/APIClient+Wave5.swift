import Foundation

// Wave 5 native-driving API endpoints (matches cmd/agent-monitor/wave5_api.go and orch_api.go).
extension APIClient {
    // MARK: Claude
    func claudeDaemonRoster() async throws -> ClaudeDaemonRosterResponse {
        try await get("/api/claude/daemon-roster", as: ClaudeDaemonRosterResponse.self)
    }

    func claudeCowork() async throws -> ClaudeCoworkResponse {
        try await get("/api/claude/cowork", as: ClaudeCoworkResponse.self)
    }

    @discardableResult
    func claudeDeeplink(kind: String, sessionId: String? = nil, folder: String? = nil, prompt: String? = nil, open: Bool = true) async throws -> ClaudeDeepLinkResponse {
        var body: [String: Any] = ["kind": kind, "open": open]
        if let sessionId, !sessionId.isEmpty { body["sessionId"] = sessionId }
        if let folder, !folder.isEmpty { body["folder"] = folder }
        if let prompt, !prompt.isEmpty { body["prompt"] = prompt }
        let data = try await post("/api/claude/deeplink", body: body)
        return try JSONDecoder().decode(ClaudeDeepLinkResponse.self, from: data)
    }

    // MARK: Codex
    func codexHooksStatus() async throws -> CodexHooksStatusResponse {
        try await get("/api/codex-hooks/status", as: CodexHooksStatusResponse.self)
    }

    func codexHooksResolve(id: String, allow: Bool, message: String? = nil) async throws {
        var body: [String: Any] = ["id": id, "allow": allow]
        if let message, !message.isEmpty { body["message"] = message }
        try await post("/api/codex-hooks/resolve", body: body)
    }

    @discardableResult
    func codexHooksQueueFollowup(sessionId: String, prompt: String) async throws -> CodexFollowupResponse {
        let data = try await post("/api/codex-hooks/followup", body: ["sessionId": sessionId, "prompt": prompt])
        guard let res = try? JSONDecoder().decode(CodexFollowupResponse.self, from: data) else {
            throw APIError(message: "Unexpected response from Codex follow-up. Your draft was kept.")
        }
        guard res.ok == true else {
            let msg = res.error?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            throw APIError(message: msg.isEmpty ? "Codex did not confirm the follow-up. Your draft was kept." : msg)
        }
        return res
    }

    func codexHooksClearFollowup(sessionId: String) async throws {
        try await delete("/api/codex-hooks/followup?sessionId=\(encQuery(sessionId))")
    }

    @discardableResult
    func codexDesktopWake(threadId: String, message: String, commandId: String, generation: String) async throws -> CodexWakeResponse {
        let data = try await post("/api/codex-desktop/wake", body: ["threadId": threadId, "message": message, "commandId": commandId], timeout: 30, generation: generation)
        guard let res = try? JSONDecoder().decode(CodexWakeResponse.self, from: data) else {
            throw APIError(message: "Unexpected response from Codex Desktop wake. Your draft was kept.")
        }
        guard res.ok == true, res.threadId == threadId else {
            let msg = res.error?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            throw APIError(message: msg.isEmpty ? "Codex Desktop did not confirm wake. Your draft was kept." : msg)
        }
        return res
    }

    func codexBridgeStatus() async throws -> CodexBridgeStatusResponse {
        try await get("/api/codex-bridge/status", as: CodexBridgeStatusResponse.self)
    }

    func codexBridgeAction(
        socketPath: String,
        action: CodexBridgeAction,
        threadId: String? = nil,
        turnId: String? = nil,
        text: String? = nil,
        requestId: Any? = nil,
        decision: String? = nil,
        allow: Bool? = nil
    ) async throws {
        var body: [String: Any] = ["socketPath": socketPath, "action": action.rawValue]
        if let threadId, !threadId.isEmpty { body["threadId"] = threadId }
        if let turnId, !turnId.isEmpty { body["turnId"] = turnId }
        if let text, !text.isEmpty { body["text"] = text }
        if let requestId { body["requestId"] = requestId }
        if let decision, !decision.isEmpty { body["decision"] = decision }
        if let allow { body["allow"] = allow }
        try await post("/api/codex-bridge/action", body: body, timeout: 30)
    }

    // MARK: Cursor Daemon
    func cursorDaemonStatus(probe: Bool = true) async throws -> CursorDaemonStatusResponse {
        try await get("/api/cursor-daemon/status\(probe ? "" : "?probe=0")", as: CursorDaemonStatusResponse.self)
    }

    func cursorDaemonStart() async throws {
        try await post("/api/cursor-daemon/start", body: [:], timeout: 30)
    }

    func cursorDaemonStop() async throws {
        try await post("/api/cursor-daemon/stop", body: [:], timeout: 20)
    }

    func cursorDaemonQueue(sessionId: String) async throws -> CursorDaemonQueueResponse {
        try await get("/api/cursor-daemon/queue?sessionId=\(encQuery(sessionId))", as: CursorDaemonQueueResponse.self)
    }

    func cursorDaemonQueueAction(sessionId: String, action: String, turnId: String? = nil, hold: Bool? = nil, turnIds: [String]? = nil, text: String? = nil) async throws {
        var body: [String: Any] = ["sessionId": sessionId, "action": action]
        if let turnId, !turnId.isEmpty { body["turnId"] = turnId }
        if let hold { body["hold"] = hold }
        if let turnIds { body["turnIds"] = turnIds }
        if let text, !text.isEmpty { body["text"] = text }
        try await post("/api/cursor-daemon/queue", body: body, timeout: 20)
    }

    func cursorDaemonInteractions(sessionId: String? = nil) async throws -> CursorDaemonInteractionsResponse {
        let q = sessionId.flatMap { $0.isEmpty ? nil : "?sessionId=\(encQuery($0))" } ?? ""
        return try await get("/api/cursor-daemon/interactions\(q)", as: CursorDaemonInteractionsResponse.self)
    }

    @discardableResult
    func cursorDaemonRespond(body: [String: Any]) async throws -> CursorDaemonRespondResponse {
        let data = try await post("/api/cursor-daemon/respond", body: body, timeout: 20)
        return try JSONDecoder().decode(CursorDaemonRespondResponse.self, from: data)
    }

    func cursorDaemonRestoreCheckpoints(sessionId: String, baseTurnCount: Int, dryRun: Bool) async throws -> CursorDaemonRestoreResponse {
        let data = try await post("/api/cursor-daemon/checkpoints/restore", body: [
            "sessionId": sessionId,
            "baseTurnCount": baseTurnCount,
            "dryRun": dryRun,
        ], timeout: 30)
        return try JSONDecoder().decode(CursorDaemonRestoreResponse.self, from: data)
    }

    // MARK: OpenCode P1
    func opencodeVcs(id: String? = nil) async throws -> OpenCodeVcsResponse {
        let q = id.flatMap { $0.isEmpty ? nil : "?id=\(encQuery($0))" } ?? ""
        return try await get("/api/opencode/vcs\(q)", as: OpenCodeVcsResponse.self)
    }

    func opencodeDiff(id: String) async throws -> OpenCodeDiffResponse {
        try await get("/api/opencode/session/\(enc(id))/diff", as: OpenCodeDiffResponse.self)
    }

    func opencodeTodos(id: String) async throws -> OpenCodeTodoResponse {
        try await get("/api/opencode/session/\(enc(id))/todo", as: OpenCodeTodoResponse.self)
    }

    func opencodeChildren(id: String) async throws -> OpenCodeChildrenResponse {
        try await get("/api/opencode/session/\(enc(id))/children", as: OpenCodeChildrenResponse.self)
    }

    func opencodeRename(id: String, title: String) async throws {
        try await patch("/api/opencode/session/\(enc(id))", body: ["title": title])
    }

    func opencodeCommand(id: String, command: String, arguments: String? = nil) async throws {
        var body: [String: Any] = ["command": command]
        if let arguments, !arguments.isEmpty { body["arguments"] = arguments }
        try await post("/api/opencode/session/\(enc(id))/command", body: body, timeout: 30)
    }

    // MARK: Pi P1
    func piAction(id: String, action: String, body: [String: Any] = [:]) async throws {
        try await post("/api/pi/session/\(enc(id))/\(enc(action))", body: body, timeout: 30)
    }

    // MARK: Driven ACP config options
    func drivenConfig(_ id: String, configId: String, value: String) async throws {
        try await post("/api/orch/threads/\(enc(id))/config", body: ["configId": configId, "value": value])
    }
}
