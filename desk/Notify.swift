// Native notifications from the daemon's /api/notify/stream.
import Cocoa
import LocalAuthentication
import UserNotifications

struct NotifyItem: Decodable {
    let id: String
    let kind: String
    let subkind: String?
    let title: String
    let body: String?
    let threadId: String?
    let sessionId: String?
    let approvalId: String?
    let promptKey: String?
    let url: String?
    let quiet: Bool?
    let resolved: Bool?
    let count: Int?
    let highRisk: Bool?
    let hasOptions: Bool?
}

struct PendingApprovals: Decodable { let pending: [PendingApproval] }

struct PendingQuestion: Decodable {
    let id: String?
    let question: String?
    let prompt: String?
    let text: String?

    private enum CodingKeys: String, CodingKey { case id, question, prompt, text }
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        if let s = try? c.decode(String.self, forKey: .id) {
            id = s
        } else if let n = try? c.decode(Int.self, forKey: .id) {
            id = String(n)
        } else {
            id = nil
        }
        question = try? c.decode(String.self, forKey: .question)
        prompt = try? c.decode(String.self, forKey: .prompt)
        text = try? c.decode(String.self, forKey: .text)
    }
}

struct PendingApprovalInput: Decodable {
    let questions: [PendingQuestion]?

    private enum CodingKeys: String, CodingKey { case questions }
    init(from decoder: Decoder) throws {
        if let c = try? decoder.container(keyedBy: CodingKeys.self) {
            questions = try? c.decode([PendingQuestion].self, forKey: .questions)
        } else {
            questions = nil
        }
    }
}

private struct PendingOption: Decodable {}

struct PendingApproval: Decodable {
    private let options: [PendingOption]?
    let state: String?
    var simple: Bool { state == "pending" && kind == "permission" && risk == "low" && (options ?? []).isEmpty && effectiveQuestions.isEmpty }
    let id: String
    let kind: String?
    let agent: String?
    let toolName: String?
    let summary: String?
    let risk: String?
    let sessionId: String?
    let drivenId: String?
    let rootId: String?
    let cwd: String?
    let questions: [PendingQuestion]?
    let input: PendingApprovalInput?

    var effectiveQuestions: [PendingQuestion] {
        if let qs = questions, !qs.isEmpty { return qs }
        return input?.questions ?? []
    }
}

// authorized adds the device token when the daemon is remote, and the per-boot local token when it is loopback.
func authorized(_ r: inout URLRequest) {
    if !kToken.isEmpty { r.setValue("Bearer " + kToken, forHTTPHeaderField: "Authorization") }
    let h = r.url?.host?.lowercased()
    guard h == "127.0.0.1" || h == "localhost" || h == "::1" else { return }
    let dir = ProcessInfo.processInfo.environment["AGENT_MONITOR_HOME"] ?? (NSHomeDirectory() + "/.agent-monitor")
    if let t = try? String(contentsOfFile: dir + "/local-token", encoding: .utf8).trimmingCharacters(in: .whitespacesAndNewlines), !t.isEmpty {
        r.setValue(t, forHTTPHeaderField: "X-AM-Local")
    }
}

func encodePathSegment(_ s: String) -> String {
    var allowed = CharacterSet.urlPathAllowed
    allowed.remove(charactersIn: "/?#")
    return s.addingPercentEncoding(withAllowedCharacters: allowed) ?? s
}

func shortProjectName(_ cwd: String?) -> String {
    guard let raw = cwd?.trimmingCharacters(in: .whitespacesAndNewlines), !raw.isEmpty else { return "" }
    let last = URL(fileURLWithPath: raw).lastPathComponent
    return last.isEmpty ? raw : last
}

// Extracts the raw Cursor composer id from a promptKey or cursor: prefixed session/thread id.
func extractCursorRawID(promptKey: String?, sessionId: String?, threadId: String?) -> String {
    if let pk = promptKey {
        for prefix in ["cursor-resume:", "cursor-wait:", "cursor-err:"] where pk.hasPrefix(prefix) {
            let rest = String(pk.dropFirst(prefix.count))
            if let colon = rest.firstIndex(of: ":") {
                let raw = String(rest[..<colon])
                if !raw.isEmpty { return raw }
            } else if !rest.isEmpty {
                return rest
            }
        }
    }
    for cand in [sessionId, threadId] {
        guard let s = cand?.trimmingCharacters(in: .whitespacesAndNewlines), !s.isEmpty else { continue }
        if s.hasPrefix("cursor:") { return String(s.dropFirst("cursor:".count)) }
        return s
    }
    return ""
}

func getDaemonJSON<T: Decodable>(_ path: String, timeout: TimeInterval = 6, completion: @escaping (T?) -> Void) {
    guard let u = URL(string: kBase + path) else {
        DispatchQueue.main.async { completion(nil) }
        return
    }
    var r = URLRequest(url: u, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: timeout)
    authorized(&r)
    URLSession.shared.dataTask(with: r) { d, resp, _ in
        let ok = (resp as? HTTPURLResponse).map { (200..<300).contains($0.statusCode) } ?? false
        let decoded = ok ? d.flatMap { try? JSONDecoder().decode(T.self, from: $0) } : nil
        DispatchQueue.main.async { completion(decoded) }
    }.resume()
}

func postDaemonJSON(_ path: String, body: [String: Any] = [:], timeout: TimeInterval = 10, completion: ((Bool) -> Void)? = nil) {
    guard let url = URL(string: kBase + path) else {
        DispatchQueue.main.async { completion?(false) }
        return
    }
    var r = URLRequest(url: url, timeoutInterval: timeout)
    r.httpMethod = "POST"
    r.setValue("application/json", forHTTPHeaderField: "Content-Type")
    authorized(&r)
    r.httpBody = try? JSONSerialization.data(withJSONObject: body)
    URLSession.shared.dataTask(with: r) { _, resp, _ in
        let ok = (resp as? HTTPURLResponse).map { (200..<300).contains($0.statusCode) } ?? false
        DispatchQueue.main.async { completion?(ok) }
    }.resume()
}

// NotifyStream reads the server-sent stream and reconnects with Last-Event-ID and a capped backoff.
final class NotifyStream: NSObject, URLSessionDataDelegate {
    private var session: URLSession?
    private var buffer = Data()
    private var lastId = ""
    private var delay: TimeInterval = 2
    private var stopped = true
    private let onItem: (NotifyItem) -> Void

    init(onItem: @escaping (NotifyItem) -> Void) {
        self.onItem = onItem
        super.init()
    }

    func start() {
        stopped = false
        if session == nil {
            let cfg = URLSessionConfiguration.default
            cfg.timeoutIntervalForRequest = 90
            cfg.timeoutIntervalForResource = 7 * 24 * 3600
            session = URLSession(configuration: cfg, delegate: self, delegateQueue: .main)
        }
        connect()
    }

    // stop cancels the request and breaks the session's strong reference to this delegate.
    func stop() {
        stopped = true
        session?.invalidateAndCancel()
        session = nil
        buffer.removeAll()
    }

    private func connect() {
        guard !stopped, let s = session, let url = URL(string: kBase + "/api/notify/stream") else { return }
        var r = URLRequest(url: url)
        r.setValue("text/event-stream", forHTTPHeaderField: "Accept")
        if !lastId.isEmpty { r.setValue(lastId, forHTTPHeaderField: "Last-Event-ID") }
        authorized(&r)
        buffer.removeAll()
        s.dataTask(with: r).resume()
    }

    func urlSession(_ s: URLSession, dataTask: URLSessionDataTask, didReceive response: URLResponse, completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        let ok = (response as? HTTPURLResponse)?.statusCode == 200
        if ok { delay = 2 }
        completionHandler(ok ? .allow : .cancel)
    }

    func urlSession(_ s: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        buffer.append(data)
        let sep = Data("\n\n".utf8)
        while let range = buffer.range(of: sep) {
            let chunk = buffer.subdata(in: buffer.startIndex..<range.lowerBound)
            buffer.removeSubrange(buffer.startIndex..<range.upperBound)
            parse(String(decoding: chunk, as: UTF8.self))
        }
    }

    private func parse(_ event: String) {
        var data = ""
        for line in event.split(separator: "\n") {
            if line.hasPrefix("id: ") { lastId = String(line.dropFirst(4)) }
            if line.hasPrefix("data: ") { data += line.dropFirst(6) }
        }
        guard let d = data.data(using: .utf8), !d.isEmpty, let item = try? JSONDecoder().decode(NotifyItem.self, from: d) else { return }
        onItem(item)
    }

    func urlSession(_ s: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        guard !stopped, s === session else { return }
        let wait = delay
        delay = min(60, delay * 2)
        DispatchQueue.main.asyncAfter(deadline: .now() + wait) { [weak self] in self?.connect() }
    }
}

// Notifier posts stream items as banners and opens the thread in the app on click.
final class Notifier: NSObject, UNUserNotificationCenterDelegate {
    static let defaultsKey = "ShowNotifications"
    static let approvalCategory = "AM_APPROVAL"
    static let stoppedCategory = "AM_STOPPED"
    static let questionCategory = "AM_QUESTION"
    private var stream: NotifyStream?
    private var authorizing = false
    var open: (String) -> Void = { _ in }
    var currentPath: () -> String? = { nil }
    var changed: () -> Void = {}

    // UNUserNotificationCenter needs a bundle id; an unbundled binary would crash.
    private var available: Bool { Bundle.main.bundleIdentifier != nil }

    var enabled: Bool {
        get { UserDefaults.standard.bool(forKey: Notifier.defaultsKey) }
        set {
            UserDefaults.standard.set(newValue, forKey: Notifier.defaultsKey)
            if newValue { authorize() } else if available { UNUserNotificationCenter.current().removeAllDeliveredNotifications() }
        }
    }

    override init() {
        UserDefaults.standard.register(defaults: [Notifier.defaultsKey: true])
        super.init()
    }

    func start() {
        authorize()
        guard stream == nil else { return }
        stream = NotifyStream { [weak self] item in
            self?.changed()
            self?.post(item)
        }
        stream?.start()
    }

    func stop() {
        stream?.stop()
        stream = nil
        if available { UNUserNotificationCenter.current().removeAllDeliveredNotifications() }
    }

    private func authorize() {
        guard available, enabled, !authorizing else { return }
        authorizing = true
        let c = UNUserNotificationCenter.current()
        c.delegate = self

        let allow = UNNotificationAction(identifier: "ALLOW", title: "Allow", options: [.authenticationRequired])
        let deny = UNNotificationAction(identifier: "DENY", title: "Deny", options: [.destructive])
        let approvalCat = UNNotificationCategory(identifier: Notifier.approvalCategory, actions: [allow, deny], intentIdentifiers: [], options: [])

        let resume = UNNotificationAction(identifier: "RESUME", title: "Resume", options: [])
        let dismiss = UNNotificationAction(identifier: "DISMISS", title: "Dismiss", options: [.destructive])
        let openAct = UNNotificationAction(identifier: "OPEN", title: "Open", options: [.foreground])
        let stoppedCat = UNNotificationCategory(identifier: Notifier.stoppedCategory, actions: [resume, dismiss, openAct], intentIdentifiers: [], options: [])

        let reply = UNTextInputNotificationAction(
            identifier: "REPLY",
            title: "Reply",
            options: [],
            textInputButtonTitle: "Send",
            textInputPlaceholder: "Type a reply..."
        )
        let questionCat = UNNotificationCategory(identifier: Notifier.questionCategory, actions: [reply, openAct], intentIdentifiers: [], options: [])

        c.setNotificationCategories([approvalCat, stoppedCat, questionCat])
        c.requestAuthorization(options: [.alert, .sound]) { _, _ in }
    }

    private func link(_ n: NotifyItem) -> String {
        if (n.count ?? 1) > 1 {
            if n.kind == "needs-you" { return "/needs" }
            if let u = n.url, !u.isEmpty { return u }
            if let t = n.threadId, !t.isEmpty { return "/w/" + encodePathSegment(t) }
            if let s = n.sessionId, !s.isEmpty { return "/w/" + encodePathSegment(s) }
            return "/needs"
        }
        if let t = n.threadId, !t.isEmpty { return "/w/" + encodePathSegment(t) }
        if let s = n.sessionId, !s.isEmpty { return "/w/" + encodePathSegment(s) }
        if let u = n.url, !u.isEmpty { return u }
        return n.kind == "needs-you" ? "/needs" : "/needs/recent"
    }

    private func isStoppedItem(_ n: NotifyItem) -> Bool {
        guard let sub = n.subkind?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() else { return false }
        return sub == "stopped" || sub == "cursor-stopped"
    }

    private func post(_ n: NotifyItem) {
        guard available, enabled else { return }
        let id = "n-" + n.id
        if n.resolved == true {
            UNUserNotificationCenter.current().removeDeliveredNotifications(withIdentifiers: [id])
            return
        }
        if n.quiet == true { return }
        let grouped = (n.count ?? 1) > 1
        let c = UNMutableNotificationContent()
        c.title = n.title
        c.body = n.body ?? ""
        c.sound = n.kind == "finished" ? nil : .default
        c.threadIdentifier = grouped ? n.kind : (n.threadId ?? n.sessionId ?? n.kind)
        var info: [AnyHashable: Any] = ["link": link(n)]
        if !grouped {
            if let sid = n.sessionId, !sid.isEmpty { info["sessionId"] = sid }
            if let tid = n.threadId, !tid.isEmpty { info["threadId"] = tid }
            if let pk = n.promptKey, !pk.isEmpty { info["promptKey"] = pk }
        }
        c.userInfo = info
        let show = { UNUserNotificationCenter.current().add(UNNotificationRequest(identifier: id, content: c, trigger: nil)) }

        // Grouped notices open the Needs you list instead of exposing actions for one arbitrary item.
        if grouped { return show() }

        let sub = (n.subkind ?? "").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let sid = (n.sessionId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let aid = (n.approvalId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)

        if isStoppedItem(n) {
            guard !sid.isEmpty else { return show() }
            let raw = extractCursorRawID(promptKey: n.promptKey, sessionId: sid, threadId: n.threadId)
            if !raw.isEmpty {
                c.categoryIdentifier = Notifier.stoppedCategory
                c.userInfo["rawId"] = raw
            }
            return show()
        }

        if sub == "question" {
            if !aid.isEmpty {
                c.categoryIdentifier = Notifier.questionCategory
                c.userInfo["approval"] = aid
                return show()
            }
            guard !sid.isEmpty else { return show() }
            pendingApprovalsFor(sid) { mine in
                if mine.count > 1 { return show() }
                if mine.count == 1 {
                    if (mine[0].kind ?? "").lowercased() == "question" {
                        c.categoryIdentifier = Notifier.questionCategory
                        c.userInfo["approval"] = mine[0].id
                    }
                    return show()
                }
                c.categoryIdentifier = Notifier.questionCategory
                show()
            }
            return
        }

        if (sub == "approval" || sub == "permission") && !aid.isEmpty && !sid.isEmpty {
            if n.highRisk == false && n.hasOptions == false {
                pendingApprovalsFor(sid) { list in
                    if list.contains(where: { $0.id == aid && $0.simple }) {
                        c.categoryIdentifier = Notifier.approvalCategory
                        c.userInfo["approval"] = aid
                        c.userInfo["simpleRequest"] = true
                    }
                    show()
                }
                return
            }
            return show()
        }

        show()
    }

    private func pendingApprovalsFor(_ thread: String, _ done: @escaping ([PendingApproval]) -> Void) {
        getDaemonJSON("/api/approvals", timeout: 5) { (res: PendingApprovals?) in
            let list = res?.pending ?? []
            done(list.filter { thread == $0.sessionId || thread == $0.drivenId || thread == $0.rootId })
        }
    }

    private func reviewDecision(_ id: String, session: String, link: String, allow: Bool) {
        pendingApprovalsFor(session) { [weak self] list in
            guard let self else { return }
            guard let request = list.first(where: { $0.id == id }), request.simple,
                  let tool = request.toolName, !tool.isEmpty else {
                self.decisionUnavailable(link)
                return
            }
            if allow {
                TouchIDGate.confirm("allow \(tool) once for \(request.agent ?? "this agent")") { [weak self] ok in
                    if ok { self?.decide(id, "allow", link: link) }
                }
            } else {
                self.decide(id, "deny", link: link)
            }
        }
    }

    private func decisionUnavailable(_ link: String) {
        changed()
        open(link)
        let alert = NSAlert()
        alert.messageText = "Check the approval in Agent Monitor"
        alert.informativeText = "Desk could not confirm the decision. Check whether the request is still pending before you try again."
        alert.runModal()
    }

    private func decide(_ id: String, _ behavior: String, link: String) {
        var body: [String: Any] = ["behavior": behavior, "surface": "mac"]
        if behavior == "deny" { body["message"] = "Denied from a notification." }
        postDaemonJSON("/api/approvals/\(encodePathSegment(id))/decide", body: body) { [weak self] ok in
            if ok { self?.changed() } else { self?.decisionUnavailable(link) }
        }
    }

    private func postCursorAction(rawId: String, action: String) {
        postDaemonJSON("/api/cursor/chat/\(encodePathSegment(rawId))/\(action)", body: [:]) { [weak self] ok in
            if !ok { NSSound.beep() }
            self?.changed()
        }
    }

    private func questionAnswerKey(_ q: PendingQuestion) -> String {
        for cand in [q.id, q.question, q.prompt, q.text] {
            if let s = cand?.trimmingCharacters(in: .whitespacesAndNewlines), !s.isEmpty { return s }
        }
        return "0"
    }

    private func sendQuestionReply(text: String, approval: String, sessionId: String, threadId: String, promptKey: String, link: String) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { NSSound.beep(); return }

        if !approval.isEmpty {
            // Inspect the pending approval first so missing or multi-question prompts open the app UI.
            getDaemonJSON("/api/approvals", timeout: 5) { [weak self] (res: PendingApprovals?) in
                guard let self = self else { return }
                guard let match = res?.pending.first(where: { $0.id == approval }) else {
                    self.open(link)
                    return
                }
                let qs = match.effectiveQuestions
                guard qs.count == 1 else {
                    self.open(link)
                    return
                }
                let key = self.questionAnswerKey(qs[0])
                TouchIDGate.confirm("reply to an agent question") { [weak self] ok in
                    guard ok else { return }
                    let body: [String: Any] = ["behavior": "allow", "answers": [key: trimmed], "surface": "mac"]
                    postDaemonJSON("/api/approvals/\(encodePathSegment(approval))/decide", body: body) { ok in
                        if !ok { NSSound.beep() }
                        self?.changed()
                    }
                }
            }
            return
        }

        let target = !sessionId.isEmpty ? sessionId : threadId
        guard !target.isEmpty else { NSSound.beep(); return }

        if promptKey.hasPrefix("claude-wait:") || target.hasPrefix("claude:local_") {
            postDaemonJSON("/api/claude-desk/chat/\(encodePathSegment(target))/send", body: ["text": trimmed]) { [weak self] ok in
                if !ok { NSSound.beep() }
                self?.changed()
            }
            return
        }

        if target.hasPrefix("cursor:") || promptKey.hasPrefix("cursor-") {
            let raw = extractCursorRawID(promptKey: promptKey, sessionId: sessionId, threadId: threadId)
            postDaemonJSON("/api/cursor/chat/\(encodePathSegment(raw))/send", body: ["text": trimmed]) { [weak self] ok in
                if !ok { NSSound.beep() }
                self?.changed()
            }
            return
        }

        if target.hasPrefix("ot_") {
            postDaemonJSON("/api/session/send/\(encodePathSegment(target))", body: ["text": trimmed, "enter": true]) { [weak self] ok in
                if !ok { NSSound.beep() }
                self?.changed()
            }
            return
        }

        // Try structured terminal question answer first, then fall back to raw terminal text input.
        postDaemonJSON("/api/session/\(encodePathSegment(target))/answer", body: ["text": trimmed]) { [weak self] ok in
            if ok {
                self?.changed()
                return
            }
            postDaemonJSON("/api/session/send/\(encodePathSegment(target))", body: ["text": trimmed, "enter": true]) { ok2 in
                if !ok2 { NSSound.beep() }
                self?.changed()
            }
        }
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse, withCompletionHandler done: @escaping () -> Void) {
        let info = response.notification.request.content.userInfo
        let link = info["link"] as? String ?? "/needs/recent"
        let approval = info["approval"] as? String ?? ""
        let rawId = info["rawId"] as? String ?? ""
        let sessionId = info["sessionId"] as? String ?? ""
        let threadId = info["threadId"] as? String ?? ""
        let promptKey = info["promptKey"] as? String ?? ""
        DispatchQueue.main.async {
            switch response.actionIdentifier {
            case "ALLOW", "DENY":
                guard info["simpleRequest"] as? Bool == true, !approval.isEmpty, !sessionId.isEmpty else {
                    self.open(link)
                    return
                }
                self.reviewDecision(approval, session: sessionId, link: link, allow: response.actionIdentifier == "ALLOW")
            case "RESUME" where !rawId.isEmpty:
                self.postCursorAction(rawId: rawId, action: "resume")
            case "DISMISS" where !rawId.isEmpty:
                self.postCursorAction(rawId: rawId, action: "dismiss-stop")
            case "REPLY":
                if let textResp = response as? UNTextInputNotificationResponse {
                    self.sendQuestionReply(text: textResp.userText, approval: approval, sessionId: sessionId, threadId: threadId, promptKey: promptKey, link: link)
                } else {
                    self.open(link)
                }
            case "OPEN":
                self.open(link)
            default:
                self.open(link)
            }
        }
        done()
    }

    // In the foreground, a banner for the thread already on screen is noise.
    func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent n: UNNotification, withCompletionHandler done: @escaping (UNNotificationPresentationOptions) -> Void) {
        let link = n.request.content.userInfo["link"] as? String
        DispatchQueue.main.async {
            let onScreen = NSApp.isActive && link != nil && self.currentPath() == link
            done(onScreen ? [] : [.banner, .list, .sound])
        }
    }
}
