// CursorAXBridge: signed Accessibility driver for Cursor desktop (Glass and Classic) over loopback.
import ApplicationServices
import Cocoa

private let kCursorBundleID = "com.todesktop.230313mzl4w4u92"

private struct BridgePollReq: Encodable {
    let appId: String
    let axTrusted: Bool
    let cursorRunning: Bool
    let wait: Int
}

private struct BridgeOp: Decodable {
    let id: String
    let op: String
    let composerId: String?
    let title: String?
    let text: String?
}

private struct BridgePollResp: Decodable {
    let ops: [BridgeOp]?
}

private struct BridgeResultReq: Encodable {
    let id: String
    let ok: Bool
    let error: String?
}

final class CursorAXBridge {
    private let appID = UUID().uuidString
    private let queue = DispatchQueue(label: "dev.agentmonitor.cursor-ax", qos: .userInitiated)
    private let session: URLSession = {
        let c = URLSessionConfiguration.ephemeral
        c.timeoutIntervalForRequest = 35
        c.timeoutIntervalForResource = 40
        return URLSession(configuration: c)
    }()
    private var running = false
    private var activeTask: URLSessionDataTask?

    static var isTrusted: Bool { AXIsProcessTrusted() }

    static func promptAccessibility() {
        let opts = [kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary
        _ = AXIsProcessTrustedWithOptions(opts)
        if !AXIsProcessTrusted(), let u = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility") {
            NSWorkspace.shared.open(u)
        }
    }

    func start() {
        let h = kHost.lowercased()
        guard h == "127.0.0.1" || h == "localhost" || h == "::1" else { return }
        queue.async {
            guard !self.running else { return }
            self.running = true
            self.pollLoop()
        }
    }

    func stop() {
        queue.async {
            self.running = false
            self.activeTask?.cancel()
            self.activeTask = nil
        }
    }

    private func cursorApp() -> NSRunningApplication? {
        NSRunningApplication.runningApplications(withBundleIdentifier: kCursorBundleID).first
    }

    private func pollLoop() {
        guard running, let u = URL(string: kBase + "/api/desk/bridge/poll") else { return }
        var req = URLRequest(url: u, timeoutInterval: 35)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        authorized(&req)
        let body = BridgePollReq(
            appId: appID,
            axTrusted: AXIsProcessTrusted(),
            cursorRunning: cursorApp() != nil,
            wait: 25
        )
        req.httpBody = try? JSONEncoder().encode(body)

        let task = session.dataTask(with: req) { [weak self] data, resp, _ in
            guard let self else { return }
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            if (200..<300).contains(code),
               let data,
               let out = try? JSONDecoder().decode(BridgePollResp.self, from: data),
               let ops = out.ops, !ops.isEmpty {
                self.runBatch(ops, index: 0) {
                    self.scheduleNext(delay: 0.05)
                }
                return
            }
            let delay: TimeInterval = (200..<300).contains(code) ? 0.1 : 3.0
            self.scheduleNext(delay: delay)
        }
        activeTask = task
        task.resume()
    }

    private func runBatch(_ ops: [BridgeOp], index: Int, done: @escaping () -> Void) {
        guard index < ops.count else { done(); return }
        let op = ops[index]
        self.execute(op) { [weak self] ok, err in
            guard let self else { return }
            self.postResult(id: op.id, ok: ok, error: err) {
                self.runBatch(ops, index: index + 1, done: done)
            }
        }
    }

    private func scheduleNext(delay: TimeInterval) {
        queue.asyncAfter(deadline: .now() + delay) { [weak self] in
            guard let self, self.running else { return }
            self.pollLoop()
        }
    }

    private func postResult(id: String, ok: Bool, error: String?, done: @escaping () -> Void) {
        guard let u = URL(string: kBase + "/api/desk/bridge/result") else { done(); return }
        var req = URLRequest(url: u, timeoutInterval: 8)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        authorized(&req)
        req.httpBody = try? JSONEncoder().encode(BridgeResultReq(id: id, ok: ok, error: error))
        session.dataTask(with: req) { _, _, _ in done() }.resume()
    }

    private func execute(_ op: BridgeOp, done: @escaping (Bool, String?) -> Void) {
        queue.async {
            guard AXIsProcessTrusted() else {
                done(false, "Accessibility permission is disabled for agent-monitor.app")
                return
            }
            guard let app = self.cursorApp() else {
                done(false, "Cursor desktop is not running")
                return
            }
            let appEl = AXUIElementCreateApplication(app.processIdentifier)
            // Ask Chromium/Electron to expose its accessibility tree even when VoiceOver is off.
            AXUIElementSetAttributeValue(appEl, "AXManualAccessibility" as CFString, kCFBooleanTrue)
            AXUIElementSetAttributeValue(appEl, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)

            let title = (op.title ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            switch op.op {
            case "open":
                app.activate(options: [])
                if !title.isEmpty {
                    _ = self.selectChat(appEl: appEl, title: title)
                }
                done(true, nil)
            case "send":
                let text = op.text ?? ""
                guard !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                    done(false, "text required")
                    return
                }
                if let err = self.performSend(appEl: appEl, pid: app.processIdentifier, title: title, text: text) {
                    done(false, err)
                } else {
                    done(true, nil)
                }
            case "accept":
                if let err = self.performApproval(appEl: appEl, title: title, accept: true) {
                    done(false, err)
                } else {
                    done(true, nil)
                }
            case "reject":
                if let err = self.performApproval(appEl: appEl, title: title, accept: false) {
                    done(false, err)
                } else {
                    done(true, nil)
                }
            default:
                done(false, "unknown Cursor bridge op: \(op.op)")
            }
        }
    }

    // MARK: Operations

    private func performSend(appEl: AXUIElement, pid: pid_t, title: String, text: String) -> String? {
        guard let win = resolveChatWindow(appEl: appEl, title: title) else {
            return title.isEmpty
                ? "could not find an open Cursor chat window"
                : "could not verify active Cursor chat \"\(title)\""
        }
        guard let composer = findComposer(in: win) else {
            return "could not find the Cursor composer input"
        }
        AXUIElementSetAttributeValue(composer, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        let setErr = AXUIElementSetAttributeValue(composer, kAXValueAttribute as CFString, text as CFTypeRef)
        guard setErr == .success else {
            return "Cursor refused Accessibility text input (code \(setErr.rawValue))"
        }
        Thread.sleep(forTimeInterval: 0.12)
        let readBack = axString(composer, kAXValueAttribute)
        if readBack.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            return "Cursor composer stayed empty after setting text"
        }
        if let sendBtn = findSendButton(in: win) {
            if axPress(sendBtn) { return nil }
        }
        // Fallback: send Return directly to Cursor's PID while the composer holds AX focus.
        if axBool(composer, kAXFocusedAttribute) {
            postReturnKey(pid: pid)
            return nil
        }
        return "could not press the Send button in Cursor"
    }

    private func performApproval(appEl: AXUIElement, title: String, accept: Bool) -> String? {
        guard let win = resolveChatWindow(appEl: appEl, title: title) else {
            return title.isEmpty
                ? "could not find an open Cursor chat window"
                : "could not verify active Cursor chat \"\(title)\""
        }
        guard let btn = findApprovalButton(in: win, accept: accept) else {
            return accept
                ? "no active Approve/Run button found in Cursor"
                : "no active Reject/Skip button found in Cursor"
        }
        return axPress(btn) ? nil : "Cursor rejected Accessibility button press"
    }

    // MARK: Chat targeting (fail-closed)

    private func resolveChatWindow(appEl: AXUIElement, title: String) -> AXUIElement? {
        let wins = cursorWindows(appEl)
        guard !wins.isEmpty else { return nil }
        if title.isEmpty {
            return wins.count == 1 ? wins[0] : nil
        }
        let needle = normalize(title)
        for w in wins {
            if windowShowsChat(w, needle: needle) { return w }
        }
        if selectChat(appEl: appEl, title: title) {
            Thread.sleep(forTimeInterval: 0.25)
            for w in cursorWindows(appEl) {
                if windowShowsChat(w, needle: needle) { return w }
            }
        }
        return nil
    }

    private func selectChat(appEl: AXUIElement, title: String) -> Bool {
        let needle = normalize(title)
        let wins = cursorWindows(appEl)
        for w in wins {
            if clickSidebarMatch(in: w, needle: needle) { return true }
        }
        for w in wins {
            if let search = findAgentSearchInput(in: w) {
                AXUIElementSetAttributeValue(search, kAXFocusedAttribute as CFString, kCFBooleanTrue)
                if AXUIElementSetAttributeValue(search, kAXValueAttribute as CFString, title as CFTypeRef) == .success {
                    Thread.sleep(forTimeInterval: 0.25)
                    let ok = clickSidebarMatch(in: w, needle: needle)
                    _ = AXUIElementSetAttributeValue(search, kAXValueAttribute as CFString, "" as CFTypeRef)
                    if ok { return true }
                }
            }
        }
        return false
    }

    private func windowShowsChat(_ win: AXUIElement, needle: String) -> Bool {
        if matchesTitle(axString(win, kAXTitleAttribute), needle: needle) { return true }
        var matched = false
        axWalk(win, maxNodes: 1500) { el, role, title, desc in
            if role == "AXHeading" || role == "AXStaticText" || role == "AXTab" {
                let val = axString(el, kAXValueAttribute)
                if matchesTitle(title, needle: needle) || matchesTitle(desc, needle: needle) || matchesTitle(val, needle: needle) {
                    // Require selected state when matched inside a list/tab, or visible heading text.
                    if role == "AXHeading" || axBool(el, kAXSelectedAttribute) || axBool(el, "AXFocused") {
                        matched = true
                        return false
                    }
                    if let parent = axParent(el), axBool(parent, kAXSelectedAttribute) {
                        matched = true
                        return false
                    }
                }
            }
            return true
        }
        return matched
    }

    private func clickSidebarMatch(in win: AXUIElement, needle: String) -> Bool {
        var exact: AXUIElement?
        var fuzzy: AXUIElement?
        axWalk(win, maxNodes: 2000) { el, role, title, desc in
            guard role == "AXButton" || role == "AXRow" || role == "AXCell" || role == "AXStaticText" || role == "AXGroup" else {
                return true
            }
            let val = role == "AXStaticText" ? axString(el, kAXValueAttribute) : ""
            for cand in [title, desc, val] {
                let n = normalize(cand)
                if n.isEmpty { continue }
                if n == needle {
                    exact = el
                    return false
                }
                if fuzzy == nil && needle.count >= 6 && (n.hasPrefix(needle) || needle.hasPrefix(n)) {
                    fuzzy = el
                }
            }
            return true
        }
        guard let target = exact ?? fuzzy else { return false }
        return pressSelfOrAncestor(target)
    }

    private func findAgentSearchInput(in win: AXUIElement) -> AXUIElement? {
        var found: AXUIElement?
        axWalk(win, maxNodes: 1200) { el, role, title, desc in
            guard role == "AXTextField" else { return true }
            let ph = axString(el, kAXPlaceholderValueAttribute)
            let joined = normalize("\(title) \(desc) \(ph)")
            if joined.contains("search") && (joined.contains("agent") || joined.contains("chat") || joined.contains("thread")) {
                found = el
                return false
            }
            return true
        }
        return found
    }

    // MARK: Element finders

    private func findComposer(in win: AXUIElement) -> AXUIElement? {
        var best: AXUIElement?
        var bestScore = -1
        axWalk(win, maxNodes: 2500) { el, role, title, desc in
            guard role == "AXTextArea" || role == "AXTextField" else { return true }
            guard axSettable(el, kAXValueAttribute) else { return true }
            let ph = axString(el, kAXPlaceholderValueAttribute)
            let help = axString(el, kAXHelpAttribute)
            let label = normalize("\(title) \(desc) \(ph) \(help)")
            if label.contains("search") || label.contains("find") || label.contains("filter") || label.contains("terminal") {
                return true
            }
            var score = role == "AXTextArea" ? 10 : 1
            for kw in ["follow", "plan", "build", "ask", "anything", "message", "agent", "prompt", "chat", "type"] {
                if label.contains(kw) { score += 20 }
            }
            // Prefer inputs lower in the window (composer sits at the bottom of the agent pane).
            if let frame = axFrame(el) {
                if frame.width < 120 || frame.height < 18 { return true }
                score += Int(min(frame.origin.y / 100.0, 15.0))
            }
            if score > bestScore {
                bestScore = score
                best = el
            }
            return true
        }
        return bestScore >= 10 ? best : nil
    }

    private func findSendButton(in win: AXUIElement) -> AXUIElement? {
        var best: AXUIElement?
        var bestScore = -1
        axWalk(win, maxNodes: 2500) { el, role, title, desc in
            guard role == "AXButton", axBool(el, kAXEnabledAttribute) else { return true }
            let help = axString(el, kAXHelpAttribute)
            let label = normalize("\(title) \(desc) \(help)")
            if label.isEmpty || label.contains("stop") || label.contains("cancel") || label.contains("voice") {
                return true
            }
            var score = -1
            if label == "send" || label == "send now" || label == "submit" {
                score = 30
            } else if label.contains("send now") || label.contains("send message") || label.contains("queue message") || label.hasPrefix("send ") {
                score = 20
            }
            if score > bestScore {
                bestScore = score
                best = el
            }
            return true
        }
        return best
    }

    private func findApprovalButton(in win: AXUIElement, accept: Bool) -> AXUIElement? {
        let allowExact: Set<String> = ["run", "run command", "approve", "allow", "accept", "confirm", "continue", "yes"]
        let rejectExact: Set<String> = ["reject", "skip", "deny", "cancel", "decline", "refuse", "no"]
        let denyWords = ["all", "auto", "always", "allowlist", "search", "settings", "terminal", "file", "tab"]
        let want = accept ? allowExact : rejectExact

        var match: AXUIElement?
        axWalk(win, maxNodes: 2500) { el, role, title, desc in
            guard role == "AXButton", axBool(el, kAXEnabledAttribute) else { return true }
            let t = normalize(title)
            let d = normalize(desc)
            for cand in [t, d] where !cand.isEmpty {
                if denyWords.contains(where: { cand.contains($0) }) { continue }
                if want.contains(cand) {
                    match = el
                    return false
                }
            }
            return true
        }
        return match
    }

    // MARK: AX primitives

    private func cursorWindows(_ appEl: AXUIElement) -> [AXUIElement] {
        var out: [AXUIElement] = []
        if let focused = axAttr(appEl, kAXFocusedWindowAttribute) {
            out.append(focused as! AXUIElement)
        }
        if let arr = axAttr(appEl, kAXWindowsAttribute) as? [AXUIElement] {
            for w in arr where !out.contains(where: { CFEqual($0, w) }) {
                out.append(w)
            }
        }
        return out
    }

    private func axWalk(_ root: AXUIElement, maxNodes: Int, visit: (AXUIElement, String, String, String) -> Bool) {
        var queue: [AXUIElement] = [root]
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < maxNodes {
            let el = queue[idx]
            idx += 1
            seen += 1
            let role = axString(el, kAXRoleAttribute)
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            if !visit(el, role, title, desc) { return }
            for c in axChildren(el) {
                queue.append(c)
            }
        }
    }

    private func axAttr(_ el: AXUIElement, _ attr: String) -> AnyObject? {
        var ref: CFTypeRef?
        guard AXUIElementCopyAttributeValue(el, attr as CFString, &ref) == .success else { return nil }
        return ref
    }

    private func axString(_ el: AXUIElement, _ attr: String) -> String {
        (axAttr(el, attr) as? String) ?? ""
    }

    private func axBool(_ el: AXUIElement, _ attr: String) -> Bool {
        (axAttr(el, attr) as? NSNumber)?.boolValue ?? false
    }

    private func axSettable(_ el: AXUIElement, _ attr: String) -> Bool {
        var ok = DarwinBoolean(false)
        return AXUIElementIsAttributeSettable(el, attr as CFString, &ok) == .success && ok.boolValue
    }

    private func axChildren(_ el: AXUIElement) -> [AXUIElement] {
        (axAttr(el, kAXChildrenAttribute) as? [AXUIElement]) ?? []
    }

    private func axParent(_ el: AXUIElement) -> AXUIElement? {
        guard let p = axAttr(el, kAXParentAttribute) else { return nil }
        return (p as! AXUIElement)
    }

    private func axFrame(_ el: AXUIElement) -> CGRect? {
        guard let posVal = axAttr(el, kAXPositionAttribute),
              let szVal = axAttr(el, kAXSizeAttribute) else { return nil }
        var pos = CGPoint.zero
        var sz = CGSize.zero
        guard AXValueGetValue(posVal as! AXValue, .cgPoint, &pos),
              AXValueGetValue(szVal as! AXValue, .cgSize, &sz) else { return nil }
        return CGRect(origin: pos, size: sz)
    }

    private func axPress(_ el: AXUIElement) -> Bool {
        AXUIElementPerformAction(el, kAXPressAction as CFString) == .success
    }

    private func pressSelfOrAncestor(_ el: AXUIElement) -> Bool {
        var cur: AXUIElement? = el
        for _ in 0..<4 {
            guard let node = cur else { break }
            if axPress(node) { return true }
            cur = axParent(node)
        }
        return false
    }

    private func postReturnKey(pid: pid_t) {
        guard let src = CGEventSource(stateID: .hidSystemState),
              let down = CGEvent(keyboardEventSource: src, virtualKey: 36, keyDown: true),
              let up = CGEvent(keyboardEventSource: src, virtualKey: 36, keyDown: false) else { return }
        down.postToPid(pid)
        up.postToPid(pid)
    }

    private func normalize(_ s: String) -> String {
        s.lowercased().split(whereSeparator: \.isWhitespace).joined(separator: " ")
    }

    private func matchesTitle(_ cand: String, needle: String) -> Bool {
        let n = normalize(cand)
        if n.isEmpty || needle.isEmpty { return false }
        if n == needle { return true }
        return needle.count >= 6 && (n.contains(needle) || needle.contains(n))
    }
}
