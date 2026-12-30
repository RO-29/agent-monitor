import Foundation

struct SpendBlock: Decodable, Equatable {
    var error: String?
    var spent: Double
    var limit: Double
    var scope: String?
}

struct APIError: LocalizedError {
    let message: String
    var status: Int = 0
    var rawBody: Data? = nil
    var errorDescription: String? { message }

    var spendBlock: SpendBlock? {
        guard status == 402, let rawBody else { return nil }
        return try? JSONDecoder().decode(SpendBlock.self, from: rawBody)
    }
}

/// Thin async wrapper over the daemon's REST endpoints. Reads Config.baseURL on
/// every call so a Settings change takes effect without a restart.
struct APIClient {
    static let shared = APIClient()
    /// Set for another machine; nil means the primary server in Config.
    var machine: Machine? = nil
    /// A peer of the primary server, reached through its /api/m/<name> proxy.
    var via: String? = nil

    /// The primary server or one of its peers: this app's socket carries their thread events.
    var pushes: Bool { machine == nil }
    /// The key thread events use for id: "@<peer>:<id>" for a peer.
    func pushKey(_ id: String) -> String { via.map { "@\($0):\(id)" } ?? id }

    static func peer(_ name: String?) -> APIClient { name.map { APIClient(via: $0) } ?? .shared }

    /// One shared session, so requests reuse connections instead of a new handshake each time.
    static let sharedSession: URLSession = {
        let cfg = URLSessionConfiguration.default
        cfg.timeoutIntervalForRequest = 15
        cfg.waitsForConnectivity = false
        return URLSession(configuration: cfg)
    }()
    var session: URLSession { Self.sharedSession }

    func url(_ path: String) throws -> URL {
        let prefix = via.map { "/api/m/" + ($0.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed.subtracting(CharacterSet(charactersIn: "/"))) ?? $0) } ?? ""
        guard let base = machine?.baseURL ?? Config.baseURL, let u = URL(string: base.absoluteString + prefix + path) else {
            throw APIError(message: "Bad server URL")
        }
        return u
    }

    // MARK: GET helpers

    /// Attaches the configured password as a Bearer token. Applied to every
    /// request so remote (tailnet/LAN) access to a password-protected daemon
    /// works; harmless when the daemon has no password set.
    static func authorize(_ req: inout URLRequest) {
        if let h = Config.authHeader {
            req.setValue(h, forHTTPHeaderField: "Authorization")
        }
    }

    /// Adds this client's token: the machine's own, or the primary one.
    func authorize(_ req: inout URLRequest) {
        if let machine {
            if let t = machine.token { req.setValue("Bearer \(t)", forHTTPHeaderField: "Authorization") }
        } else {
            Self.authorize(&req)
        }
    }

    func get<T: Decodable>(_ path: String, as: T.Type) async throws -> T {
        var req = URLRequest(url: try url(path))
        authorize(&req)
        let (data, resp) = try await session.data(for: req)
        try Self.check(resp, data)
        return try JSONDecoder().decode(T.self, from: data)
    }

    @discardableResult
    func post(_ path: String, body: [String: Any]? = nil, timeout: TimeInterval? = nil, generation: String? = nil) async throws -> Data {
        var req = URLRequest(url: try url(path))
        if let timeout { req.timeoutInterval = timeout }
        req.httpMethod = "POST"
        if let generation { req.setValue(generation, forHTTPHeaderField: "X-Agent-Generation") }
        authorize(&req)
        if let body {
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        let (data, resp) = try await perform(req)
        try Self.check(resp, data)
        return data
    }

    @discardableResult
    func patch(_ path: String, body: [String: Any]) async throws -> Data {
        var req = URLRequest(url: try url(path))
        req.httpMethod = "PATCH"
        authorize(&req)
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSONSerialization.data(withJSONObject: body)
        let (data, resp) = try await perform(req)
        try Self.check(resp, data)
        return data
    }

    @discardableResult
    func delete(_ path: String) async throws -> Data {
        var req = URLRequest(url: try url(path))
        req.httpMethod = "DELETE"
        authorize(&req)
        let (data, resp) = try await perform(req)
        try Self.check(resp, data)
        return data
    }

    /// A background write that never asks for Face ID; returns the HTTP status, 0 on a network error.
    func postQuiet(_ path: String, body: [String: Any]) async -> Int {
        guard var req = try? URLRequest(url: url(path)) else { return 0 }
        req.httpMethod = "POST"
        authorize(&req)
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try? JSONSerialization.data(withJSONObject: body)
        guard let (_, resp) = try? await session.data(for: req) else { return 0 }
        return (resp as? HTTPURLResponse)?.statusCode ?? 0
    }

    /// Sends a write; when the daemon asks for Face ID (428, "bio": true), signs it and sends it once more.
    func perform(_ req: URLRequest) async throws -> (Data, URLResponse) {
        let (data, resp) = try await session.data(for: req)
        guard machine == nil, via == nil, (resp as? HTTPURLResponse)?.statusCode == 428,
              let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any], obj["bio"] as? Bool == true else {
            return (data, resp)
        }
        guard Bio.enabled else {
            throw APIError(message: "The Mac asks for Face ID from this phone, but this phone has no Face ID key. Reset Face ID for this phone on the Mac in Settings, Devices, then turn it on again here.", status: 428)
        }
        var signed = req
        signed.setValue(try await Bio.header(for: req, reason: Bio.reason(for: req)), forHTTPHeaderField: "X-AM-Bio")
        return try await session.data(for: signed)
    }

    /// Plain words for daemon errors; Go file errors were shown raw ("file does not exist").
    static func plain(_ msg: String, _ status: Int) -> String {
        let m = msg.lowercased()
        if m.contains("no such file") || m.contains("file does not exist") {
            return "The file for this session is gone. The agent may have moved or deleted it."
        }
        if m.contains("permission denied") { return "agent-monitor cannot read this file (permission denied)." }
        if !msg.isEmpty { return msg }
        switch status {
        case 401, 403: return "This device is not allowed. Pair it again in Settings."
        case 404: return "Not found. The session may have ended."
        case 502, 503, 504: return "The Mac does not answer. Check that agent-monitor runs."
        default: return "The Mac returned an error (HTTP \(status))."
        }
    }

    static func check(_ resp: URLResponse, _ data: Data) throws {
        guard let http = resp as? HTTPURLResponse else { return }
        guard (200..<300).contains(http.statusCode) else {
            if let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
               let msg = obj["error"] as? String {
                throw APIError(message: plain(msg, http.statusCode), status: http.statusCode, rawBody: data)
            }
            throw APIError(message: plain("", http.statusCode), status: http.statusCode, rawBody: data)
        }
    }

    // MARK: Snapshots (hydrate on connect)

    // The daemon wraps list snapshots in an object keyed by kind (and omits the
    // key entirely when empty), so decode a wrapper with an optional array.
    private struct SessionsWrap: Decodable {
        var sessions: [Lossy<Session>]?
    }
    private struct PermsWrap: Decodable { var requests: [PermissionRequest]? }
    private struct TalksWrap: Decodable { var talks: [Talk]? }
    private struct PanesWrap: Decodable { var panes: [PaneRegistration]? }

    /// slim=1: ended or quiet sessions come without their event history (the full list is several MB).
    func sessions() async throws -> [Session] {
        let raw = try await get("/api/sessions?slim=1", as: SessionsWrap.self).sessions ?? []
        let decoded = raw.compactMap(\.value)
        if !raw.isEmpty && decoded.isEmpty {
            throw APIError(message: "Could not decode sessions snapshot.")
        }
        return decoded
    }
    func permissions() async throws -> [PermissionRequest] { try await get("/api/permissions", as: PermsWrap.self).requests ?? [] }
    func talks() async throws -> [Talk] { try await get("/api/talks", as: TalksWrap.self).talks ?? [] }
    func panes() async throws -> [PaneRegistration] { try await get("/api/panes", as: PanesWrap.self).panes ?? [] }
    func detail(_ id: String) async throws -> SessionDetail {
        // The daemon serves the transcript at /api/session/<id>/full.
        try await get("/api/session/\(enc(id))/full", as: SessionDetail.self)
    }

    // MARK: Session linkage (chains + spawn edges)

    struct ChainsResponse: Decodable {
        var chains: [Chain]?
        var chainOf: [String: String]?          // sessionId → chain key
        var spawnParent: [String: String]?      // childId → parentId
        var spawnChildren: [String: [SpawnChild]]?  // parentId → children
    }
    func chains() async throws -> ChainsResponse {
        try await get("/api/chains", as: ChainsResponse.self)
    }
    struct HealthResponse: Decodable, Equatable {
        var ok: Bool = true
        var apiVersion: Int? = nil
        var minClientVersion: String? = nil
        var features: [String] = []

        private enum K: String, CodingKey { case ok, apiVersion, minClientVersion, features }

        init(ok: Bool = true, apiVersion: Int? = nil, minClientVersion: String? = nil, features: [String] = []) {
            self.ok = ok
            self.apiVersion = apiVersion
            self.minClientVersion = minClientVersion
            self.features = features
        }

        init(from d: Decoder) throws {
            let c = try d.container(keyedBy: K.self)
            ok = (try? c.decodeIfPresent(Bool.self, forKey: .ok)) ?? true
            apiVersion = try? c.decodeIfPresent(Int.self, forKey: .apiVersion)
            minClientVersion = try? c.decodeIfPresent(String.self, forKey: .minClientVersion)
            if let arr = try? c.decodeIfPresent([String].self, forKey: .features) {
                features = arr
            } else if let map = try? c.decodeIfPresent([String: Bool].self, forKey: .features) {
                features = map.filter(\.value).map(\.key).sorted()
            } else {
                features = []
            }
        }
    }

    func healthInfo() async throws -> HealthResponse {
        var req = URLRequest(url: try url("/api/health"))
        authorize(&req)
        let (data, resp) = try await session.data(for: req)
        try Self.check(resp, data)
        if data.isEmpty { return HealthResponse(ok: true) }
        guard let decoded = try? JSONDecoder().decode(HealthResponse.self, from: data) else {
            throw APIError(message: "Unexpected response from /api/health.")
        }
        return decoded
    }

    func health() async throws -> Bool {
        try await healthInfo().ok
    }

    // MARK: Permission responses

    func respondPermission(_ id: String, allow: Bool, reason: String? = nil) async throws {
        var body: [String: Any] = ["behavior": allow ? "allow" : "deny"]
        if let reason, !reason.isEmpty { body["reason"] = reason }
        try await post("/api/permission/\(enc(id))/respond", body: body)
    }

    // MARK: Pane bridge

    func send(_ id: String, text: String, enter: Bool) async throws {
        _ = try await sendReturningTransport(id, text: text, enter: enter)
    }

    func sendReturningTransport(_ id: String, text: String, enter: Bool) async throws -> String? {
        struct R: Decodable { var transport: String? }
        let data = try await post("/api/session/send/\(enc(id))", body: ["text": text, "enter": enter])
        return (try? JSONDecoder().decode(R.self, from: data))?.transport
    }
    /// Answers the open terminal or desktop prompt; the daemon checks the prompt key first.
    func answerPrompt(_ id: String, answer: String, key: String?) async throws {
        var body: [String: Any] = ["answer": answer]
        if let key, !key.isEmpty { body["key"] = key }
        try await post("/api/session/prompt/\(enc(id))", body: body, timeout: 45)
    }
    func answerPrompt(_ id: String, yes: Bool, key: String?) async throws {
        try await answerPrompt(id, answer: yes ? "yes" : "no", key: key)
    }
    /// Picks a menu option on the open terminal prompt; the daemon moves the cursor and checks it first.
    func answerPromptOption(_ id: String, option: String, key: String?) async throws {
        var body: [String: Any] = ["answer": "option", "option": option]
        if let key, !key.isEmpty { body["key"] = key }
        try await post("/api/session/prompt/\(enc(id))", body: body, timeout: 45)
    }
    /// Clears a prompt card answered elsewhere; a prompt still on a watched screen comes back.
    func dismissPrompt(_ id: String, key: String? = nil) async throws {
        try await answerPrompt(id, answer: "dismiss", key: key)
    }
    func keys(_ id: String, _ keys: [String]) async throws {
        try await post("/api/session/keys/\(enc(id))", body: ["keys": keys])
    }
    struct SkillItem: Decodable { let name: String; let description: String?; let insert: String? }
    struct SkillList: Decodable { let skills: [SkillItem] }
    /// Skills and custom commands the agent loads in a folder; insert is the text to type ("/name").
    func skills(agent: String, cwd: String) async throws -> [SkillItem] {
        let q = "agent=\(enc(agent))&cwd=\(enc(cwd))"
        return try await get("/api/orch/skills?\(q)", as: SkillList.self).skills
    }
    /// Stops the turn and exits the agent; false when it still runs after the daemon's wait.
    func endSession(_ id: String) async throws -> Bool {
        let d = try await post("/api/session/end/\(enc(id))", timeout: 30)
        return ((try? JSONSerialization.jsonObject(with: d)) as? [String: Any])?["ended"] as? Bool ?? false
    }
    /// Resumes an ended session in a new terminal; prompt and attachments seed its first message.
    func resumeSession(_ id: String, prompt: String = "", attachments: [String] = []) async throws {
        var body: [String: Any] = ["prompt": prompt]
        if !attachments.isEmpty { body["attachments"] = attachments }
        _ = try await post("/api/session/resume/\(enc(id))", body: body)
    }
    func cancel(_ id: String, signal: String? = nil) async throws {
        let q = signal.flatMap { $0.isEmpty ? nil : "?signal=\(enc($0))" } ?? ""
        try await post("/api/session/cancel/\(enc(id))\(q)")
    }

    // MARK: Approve / reply a native TUI prompt over the pane bridge
    //
    // Interactive agents can't be driven without tmux, so answers to Claude's
    // terminal prompts are sent as the keystrokes a human would press in the
    // pane: option digits / Enter (Yes) / Escape (No) via keys(), and free
    // text via replyViaPane (answers an awaiting-input prompt).
    func replyViaPane(_ id: String, text: String) async throws {
        try await send(id, text: text, enter: true)
    }

    struct PaneView: Decodable {
        var ok: Bool
        var paneId: String?
        var content: String?
        var command: String?
        var error: String?
    }
    // plain=1 → the daemon strips ANSI escapes (iOS shows raw text, not colour).
    func paneView(_ id: String, lines: Int = 40) async throws -> PaneView {
        try await get("/api/session/pane-view/\(enc(id))?lines=\(lines)&plain=1", as: PaneView.self)
    }

    // MARK: Focus: "open this session's terminal on the Mac"

    struct FocusResult: Decodable {
        var ok: Bool
        var terminal: String?
        var sessionName: String?
        var paneId: String?
        var reason: String?
    }
    /// Asks the daemon to select the session's tmux pane and raise its hosting
    /// terminal app on the Mac. Works over the tailnet from the phone.
    func focus(_ id: String) async throws -> FocusResult {
        let data = try await post("/api/session/focus/\(enc(id))")
        return try JSONDecoder().decode(FocusResult.self, from: data)
    }

    // MARK: Panes registry

    func renamePane(_ agentId: String, alias: String) async throws {
        try await post("/api/pane/name/\(enc(agentId))", body: ["alias": alias])
    }

    // MARK: Talks

    func requestTalk(to recipient: String, message: String) async throws {
        try await post("/api/talk/request", body: ["toAgent": recipient, "message": message])
    }
    func respondTalk(_ id: String, allow: Bool, reason: String? = nil) async throws {
        var body: [String: Any] = ["behavior": allow ? "allow" : "deny"]
        if let reason, !reason.isEmpty { body["reason"] = reason }
        try await post("/api/talk/\(enc(id))/respond", body: body)
    }

    func place(_ sessionID: String) async throws -> SessionPlace {
        try await get("/api/session/\(enc(sessionID))/place", as: SessionPlace.self)
    }

    private static let pathSegmentAllowed = CharacterSet.urlPathAllowed.subtracting(CharacterSet(charactersIn: "/?#%"))
    private static let queryValueAllowed = CharacterSet(charactersIn: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~")

    func enc(_ s: String) -> String {
        s.addingPercentEncoding(withAllowedCharacters: Self.pathSegmentAllowed) ?? s
    }

    func encQuery(_ s: String) -> String {
        s.addingPercentEncoding(withAllowedCharacters: Self.queryValueAllowed) ?? s
    }
}
