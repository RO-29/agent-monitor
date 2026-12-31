// ClaudeAXBridge: macOS Accessibility driver for Claude Desktop over loopback.
import ApplicationServices
import Cocoa

private let kClaudeBundleID = "com.anthropic.claudefordesktop"
private let kClaudeWalkLimit = 15000
private let kClaudeApprovalWalkLimit = 30000
private let kClaudePollCardWalkLimit = 6000

private struct ClaudePendingCard: Encodable {
    let windowTitle: String
    let summary: String
    let buttons: [String]
}

private struct ClaudeBridgePollReq: Encodable {
    let appId: String
    let axTrusted: Bool
    let appRunning: Bool
    let screenLocked: Bool
    let proto: Int
    let wait: Int
    let pendingCard: ClaudePendingCard?
}

private struct ClaudeBridgeOp: Decodable {
    let id: String
    let op: String
    let sessionId: String?
    let title: String?
    let text: String?
    let label: String?
    let mode: String?
    let match: [String]?
    let requireMatch: Bool?
}

private struct ClaudeBridgePollResp: Decodable {
    let ops: [ClaudeBridgeOp]?
}

private struct ClaudeInspectWindow: Encodable {
    let title: String
    let hasComposer: Bool
    let composerLabel: String?
    let composerRole: String?
    let composerSettable: Bool
    let sendButton: String?
    let sendEnabled: Bool
    let stopButton: String?
    let approvalButtons: [String]
    let pendingCard: ClaudePendingCard?
    let webChildren: Int
}

private struct ClaudeInspectData: Encodable {
    let claudePid: Int32
    let windows: [ClaudeInspectWindow]
    let matchedChat: Bool
}

private struct ClaudeBridgeResultReq: Encodable {
    let id: String
    let ok: Bool
    let error: String?
    let data: ClaudeInspectData?
}

final class ClaudeAXBridge {
    private let appID = UUID().uuidString
    private let queue = DispatchQueue(label: "dev.agentmonitor.claude-ax", qos: .userInitiated)
    private let session: URLSession = {
        let c = URLSessionConfiguration.ephemeral
        c.timeoutIntervalForRequest = 35
        c.timeoutIntervalForResource = 40
        return URLSession(configuration: c)
    }()
    private var running = false
    private var activeTask: URLSessionDataTask?
    private var warmedPID: pid_t = 0
    private let statusLock = NSLock()
    private var loopActive = false
    private var lastPollOK = false

    static var isTrusted: Bool { AXIsProcessTrusted() }

    var isPolling: Bool {
        statusLock.lock(); defer { statusLock.unlock() }
        return loopActive
    }
    var isConnected: Bool {
        statusLock.lock(); defer { statusLock.unlock() }
        return loopActive && lastPollOK
    }
    var isAppRunning: Bool { claudeApp() != nil }

    func start() {
        let h = kHost.lowercased()
        guard h == "127.0.0.1" || h == "localhost" || h == "::1" else { return }
        queue.async {
            guard !self.running else { return }
            self.running = true
            self.statusLock.lock(); self.loopActive = true; self.statusLock.unlock()
            self.pollLoop()
        }
    }

    func stop() {
        queue.async {
            self.running = false
            self.statusLock.lock(); self.loopActive = false; self.lastPollOK = false; self.statusLock.unlock()
            self.activeTask?.cancel()
            self.activeTask = nil
        }
    }

    private func claudeApp() -> NSRunningApplication? {
        let apps = NSRunningApplication.runningApplications(withBundleIdentifier: kClaudeBundleID)
        return apps.first(where: { !$0.isTerminated && $0.activationPolicy == .regular }) ?? apps.first
    }

    // Enable Electron's Accessibility tree once per Claude Desktop PID.
    private func warmChromiumAX(app: NSRunningApplication) -> AXUIElement {
        let pid = app.processIdentifier
        let appEl = AXUIElementCreateApplication(pid)
        AXUIElementSetAttributeValue(appEl, "AXManualAccessibility" as CFString, kCFBooleanTrue)
        AXUIElementSetAttributeValue(appEl, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)
        if warmedPID != pid {
            warmedPID = pid
            Thread.sleep(forTimeInterval: 0.25)
        }
        return appEl
    }

    private func pollLoop() {
        guard running, let u = URL(string: kBase + "/api/claude-desk/bridge/poll") else { return }
        let trusted = AXIsProcessTrusted()
        let app = claudeApp()
        var pendingCard: ClaudePendingCard?
        let locked = desktopInputLocked()
        if trusted, !locked, let app {
            let appEl = warmChromiumAX(app: app)
            pendingCard = detectPendingCard(appEl: appEl)
        }
        var req = URLRequest(url: u, timeoutInterval: 35)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        authorized(&req)
        let body = ClaudeBridgePollReq(
            appId: appID,
            axTrusted: trusted,
            appRunning: app != nil,
            screenLocked: locked,
            proto: 1,
            wait: trusted && !locked ? 25 : 3,
            pendingCard: pendingCard
        )
        req.httpBody = try? JSONEncoder().encode(body)

        let task = session.dataTask(with: req) { [weak self] data, resp, _ in
            guard let self else { return }
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            self.statusLock.lock(); self.lastPollOK = (200..<300).contains(code); self.statusLock.unlock()
            if (200..<300).contains(code),
               let data,
               let out = try? JSONDecoder().decode(ClaudeBridgePollResp.self, from: data),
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

    private func runBatch(_ ops: [ClaudeBridgeOp], index: Int, done: @escaping () -> Void) {
        guard index < ops.count else { done(); return }
        let op = ops[index]
        self.execute(op) { [weak self] ok, err, inspect in
            guard let self else { return }
            self.postResult(id: op.id, ok: ok, error: err, data: inspect) {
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

    private func activateApp(_ app: NSRunningApplication, allWindows: Bool = false) {
        _ = app.activate(options: allWindows ? [.activateAllWindows] : [])
    }

    private func postResult(id: String, ok: Bool, error: String?, data: ClaudeInspectData?, done: @escaping () -> Void) {
        guard let u = URL(string: kBase + "/api/claude-desk/bridge/result") else { done(); return }
        var req = URLRequest(url: u, timeoutInterval: 8)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        authorized(&req)
        do {
            req.httpBody = try JSONEncoder().encode(ClaudeBridgeResultReq(id: id, ok: ok, error: error, data: data))
        } catch {
            NSLog("agent-monitor claude-ax: encode result %@ failed: %@", id, error.localizedDescription)
            done()
            return
        }
        session.dataTask(with: req) { _, resp, err in
            if let err {
                NSLog("agent-monitor claude-ax: post result %@ error: %@", id, err.localizedDescription)
            } else if let http = resp as? HTTPURLResponse, !(200..<300).contains(http.statusCode) {
                NSLog("agent-monitor claude-ax: post result %@ HTTP %d", id, http.statusCode)
            }
            done()
        }.resume()
    }

    private func execute(_ op: ClaudeBridgeOp, done: @escaping (Bool, String?, ClaudeInspectData?) -> Void) {
        queue.async {
            guard !desktopInputLocked() else {
                done(false, "Unlock the Mac to use desktop controls.", nil)
                return
            }
            guard AXIsProcessTrusted() else {
                done(false, "Accessibility permission is disabled for agent-monitor.app", nil)
                return
            }
            guard let app = self.claudeApp() else {
                done(false, "Claude Desktop is not running", nil)
                return
            }
            let appEl = self.warmChromiumAX(app: app)
            let title = (op.title ?? "").trimmingCharacters(in: .whitespacesAndNewlines)

            switch op.op {
            case "inspect":
                let info = self.performInspect(appEl: appEl, pid: app.processIdentifier, title: title)
                done(true, nil, info)
            case "open":
                app.unhide()
                self.activateApp(app, allWindows: true)
                if !title.isEmpty {
                    let wins = self.ensureWebTreesLoaded(appEl: appEl)
                    let needle = self.normalize(title)
                    if !wins.contains(where: { self.windowShowsChat($0, needle: needle) }) {
                        if self.selectSession(appEl: appEl, title: title) {
                            for _ in 0..<5 {
                                Thread.sleep(forTimeInterval: 0.12)
                                if self.claudeWindows(appEl).contains(where: { self.windowShowsChat($0, needle: needle) }) {
                                    break
                                }
                            }
                        }
                    }
                }
                done(true, nil, nil)
            case "send":
                let text = op.text ?? ""
                guard !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                    done(false, "text required", nil)
                    return
                }
                if let err = self.performSend(app: app, appEl: appEl, title: title, text: text) {
                    done(false, err, nil)
                } else {
                    done(true, nil, nil)
                }
            case "stop":
                if let err = self.performStop(app: app, appEl: appEl, title: title) {
                    done(false, err, nil)
                } else {
                    done(true, nil, nil)
                }
            case "accept":
                if let err = self.performApproval(
                    app: app, appEl: appEl, title: title, accept: true,
                    label: op.label, mode: op.mode, match: op.match ?? [], requireMatch: op.requireMatch ?? false
                ) {
                    done(false, err, nil)
                } else {
                    done(true, nil, nil)
                }
            case "reject":
                if let err = self.performApproval(
                    app: app, appEl: appEl, title: title, accept: false,
                    label: op.label, mode: op.mode, match: op.match ?? [], requireMatch: op.requireMatch ?? false
                ) {
                    done(false, err, nil)
                } else {
                    done(true, nil, nil)
                }
            default:
                done(false, "unknown Claude bridge op: \(op.op)", nil)
            }
        }
    }

    // MARK: Operations

    private func performInspect(appEl: AXUIElement, pid: pid_t, title: String) -> ClaudeInspectData {
        let wins = ensureWebTreesLoaded(appEl: appEl)
        let needle = normalize(title)
        var rows: [ClaudeInspectWindow] = []
        var matched = false
        for w in wins {
            let wt = axString(w, kAXTitleAttribute)
            let comp = findComposer(in: w)
            let send = findSendButton(in: w, requireEnabled: false)
            let stop = findStopButton(in: w, composer: comp)
            if !needle.isEmpty && windowShowsChat(w, needle: needle) { matched = true }
            let compLabel: String? = comp.map {
                normalize("\(axString($0, kAXTitleAttribute)) \(axString($0, kAXDescriptionAttribute)) \(axString($0, kAXPlaceholderValueAttribute))")
            }
            let sendLabel: String? = send.map {
                normalize("\(axString($0, kAXTitleAttribute)) \(axString($0, kAXDescriptionAttribute)) \(axString($0, kAXHelpAttribute))")
            }
            let stopLabel: String? = stop.map { buttonDisplayText($0) }
            let card = findPendingCard(in: w, composer: comp, maxNodes: kClaudeApprovalWalkLimit)
            rows.append(ClaudeInspectWindow(
                title: wt,
                hasComposer: comp != nil,
                composerLabel: compLabel,
                composerRole: comp.map { axString($0, kAXRoleAttribute) },
                composerSettable: comp.map { axSettable($0, kAXValueAttribute) } ?? false,
                sendButton: sendLabel,
                sendEnabled: send.map { axEnabled($0) } ?? false,
                stopButton: stopLabel,
                approvalButtons: card?.buttons ?? findApprovalButtonLabels(in: w, composer: comp, maxNodes: kClaudeApprovalWalkLimit),
                pendingCard: card,
                webChildren: webAreaChildCount(w)
            ))
        }
        return ClaudeInspectData(claudePid: pid, windows: rows, matchedChat: matched)
    }

    private func performSend(app: NSRunningApplication, appEl: AXUIElement, title: String, text: String) -> String? {
        let (win, err) = resolveWindow(app: app, appEl: appEl, title: title)
        guard let win else {
            return err ?? "could not find an open Claude Desktop window"
        }
        guard let composer = findComposer(in: win) else {
            return "could not find the Claude Desktop composer input"
        }
        let pid = app.processIdentifier
        var populated = false

        // Path 1: direct AXValue write without foregrounding or touching the clipboard.
        if axSettable(composer, kAXValueAttribute) {
            AXUIElementSetAttributeValue(composer, kAXFocusedAttribute as CFString, kCFBooleanTrue)
            if AXUIElementSetAttributeValue(composer, kAXValueAttribute as CFString, text as CFTypeRef) == .success {
                Thread.sleep(forTimeInterval: 0.14)
                let readBack = axString(composer, kAXValueAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !readBack.isEmpty && findSendButton(in: win, requireEnabled: true) != nil {
                    populated = true
                }
            }
        }

        // Path 2: Electron ProseMirror/contenteditable needs a real paste event to update React state.
        if !populated {
            guard pasteIntoComposer(app: app, pid: pid, composer: composer, text: text) else {
                return "could not insert text into the Claude Desktop composer"
            }
            Thread.sleep(forTimeInterval: 0.18)
        }

        if let sendBtn = findSendButton(in: win, requireEnabled: true), axPress(sendBtn) {
            return nil
        }
        if axBool(composer, kAXFocusedAttribute) {
            postKey(pid: pid, keyCode: 36, flags: [])
            return nil
        }
        activateApp(app)
        Thread.sleep(forTimeInterval: 0.08)
        AXUIElementSetAttributeValue(composer, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        postKey(pid: pid, keyCode: 36, flags: [])
        return nil
    }

    private func performStop(app: NSRunningApplication, appEl: AXUIElement, title: String) -> String? {
        let (win, err) = resolveWindow(app: app, appEl: appEl, title: title)
        guard let win else {
            return err ?? "could not find an open Claude Desktop window"
        }
        guard let btn = findStopButton(in: win, composer: findComposer(in: win)) else {
            return "no active Stop button found in Claude Desktop"
        }
        if axPress(btn) {
            return nil
        }
        activateApp(app)
        AXUIElementPerformAction(win, kAXRaiseAction as CFString)
        AXUIElementSetAttributeValue(win, kAXMainAttribute as CFString, kCFBooleanTrue)
        Thread.sleep(forTimeInterval: 0.12)
        if let fresh = findStopButton(in: win, composer: findComposer(in: win)) {
            if axPress(fresh) { return nil }
            if app.isActive, isFocusedWindow(appEl: appEl, win: win), let f = axFrame(fresh) {
                clickPoint(CGPoint(x: f.midX, y: f.midY))
                return nil
            }
        }
        return "Claude Desktop rejected Stop button press"
    }

    private func performApproval(
        app: NSRunningApplication,
        appEl: AXUIElement,
        title: String,
        accept: Bool,
        label: String?,
        mode: String?,
        match: [String],
        requireMatch: Bool
    ) -> String? {
        let (win, err) = resolveWindow(app: app, appEl: appEl, title: title)
        guard let win else {
            return err ?? "could not find an open Claude Desktop window"
        }
        let (btn, findErr) = findApprovalButton(
            in: win, accept: accept, label: label, mode: mode, match: match, requireMatch: requireMatch
        )
        guard let btn else {
            return findErr ?? (accept
                ? "no active Allow/Approve button found in Claude Desktop"
                : "no active Deny/Reject button found in Claude Desktop")
        }
        if axPress(btn) {
            return nil
        }
        activateApp(app)
        AXUIElementPerformAction(win, kAXRaiseAction as CFString)
        AXUIElementSetAttributeValue(win, kAXMainAttribute as CFString, kCFBooleanTrue)
        Thread.sleep(forTimeInterval: 0.14)
        let (fresh, retryErr) = findApprovalButton(
            in: win, accept: accept, label: label, mode: mode, match: match, requireMatch: requireMatch
        )
        guard let fresh else {
            return retryErr ?? "Claude Desktop rejected Accessibility button press"
        }
        if axPress(fresh) {
            return nil
        }
        if app.isActive, isFocusedWindow(appEl: appEl, win: win), let f = axFrame(fresh) {
            clickPoint(CGPoint(x: f.midX, y: f.midY))
            return nil
        }
        return "Claude Desktop rejected Accessibility button press"
    }

    private func pasteIntoComposer(app: NSRunningApplication, pid: pid_t, composer: AXUIElement, text: String) -> Bool {
        let item = NSPasteboardItem()
        guard item.setString(text, forType: .string) else { return false }
        let saved = savePasteboard()
        let pb = NSPasteboard.general
        pb.clearContents()
        guard pb.writeObjects([item]) else {
            restorePasteboard(saved, ifUnchangedFrom: pb.changeCount)
            return false
        }
        let stamp = pb.changeCount

        activateApp(app)
        Thread.sleep(forTimeInterval: 0.12)
        AXUIElementSetAttributeValue(composer, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        if !axBool(composer, kAXFocusedAttribute) {
            _ = axPress(composer)
            if !axBool(composer, kAXFocusedAttribute), app.isActive, let frame = axFrame(composer) {
                clickPoint(CGPoint(x: frame.midX, y: frame.midY))
            }
        }
        Thread.sleep(forTimeInterval: 0.08)
        postKey(pid: pid, keyCode: 9, flags: .maskCommand) // Cmd+V
        Thread.sleep(forTimeInterval: 0.25)
        restorePasteboard(saved, ifUnchangedFrom: stamp)
        return true
    }

    // MARK: Window and session targeting

    private func resolveWindow(app: NSRunningApplication, appEl: AXUIElement, title: String) -> (AXUIElement?, String?) {
        var wins = ensureWebTreesLoaded(appEl: appEl)
        if wins.isEmpty {
            app.unhide()
            activateApp(app, allWindows: true)
            for _ in 0..<4 {
                Thread.sleep(forTimeInterval: 0.20)
                wins = ensureWebTreesLoaded(appEl: appEl)
                if !wins.isEmpty { break }
            }
        }
        guard !wins.isEmpty else {
            return (nil, "could not find an open Claude Desktop window")
        }
        let loaded = wins.filter { webAreaChildCount($0) > 0 }
        let pool = loaded.isEmpty ? wins : loaded
        let needle = normalize(title)
        if !needle.isEmpty {
            if let hit = pool.first(where: { windowShowsChat($0, needle: needle) }) {
                return (hit, nil)
            }
            if selectSession(appEl: appEl, title: title) {
                for _ in 0..<5 {
                    Thread.sleep(forTimeInterval: 0.14)
                    let fresh = claudeWindows(appEl)
                    if let hit = fresh.first(where: { windowShowsChat($0, needle: needle) }) {
                        return (hit, nil)
                    }
                }
            }
            return (nil, "could not verify active Claude Desktop session \"\(title)\"")
        }
        if let withComp = pool.first(where: { findComposer(in: $0) != nil }) {
            return (withComp, nil)
        }
        return (pool.first, nil)
    }

    private func ensureWebTreesLoaded(appEl: AXUIElement) -> [AXUIElement] {
        var wins = claudeWindows(appEl)
        guard !wins.isEmpty else { return wins }
        let hasLoaded = wins.contains { webAreaChildCount($0) > 0 }
        let cold = wins.filter { w in
            guard webAreaChildCount(w) == 0 else { return false }
            return !hasLoaded || !isAuxiliaryEmptyWindow(w)
        }
        if cold.isEmpty { return wins }
        AXUIElementSetAttributeValue(appEl, "AXManualAccessibility" as CFString, kCFBooleanTrue)
        AXUIElementSetAttributeValue(appEl, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)
        for w in cold {
            AXUIElementSetAttributeValue(w, "AXManualAccessibility" as CFString, kCFBooleanTrue)
            AXUIElementSetAttributeValue(w, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)
        }
        Thread.sleep(forTimeInterval: 0.25)
        wins = claudeWindows(appEl)
        return wins
    }

    private func isAuxiliaryEmptyWindow(_ w: AXUIElement) -> Bool {
        let subrole = axString(w, kAXSubroleAttribute)
        if !subrole.isEmpty && subrole != "AXStandardWindow" { return true }
        if let f = axFrame(w), f.width < 200 || f.height < 200 { return true }
        return axString(w, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    private func selectSession(appEl: AXUIElement, title: String) -> Bool {
        let needle = normalize(title)
        guard !needle.isEmpty else { return false }
        for w in claudeWindows(appEl) {
            if clickSidebarMatch(in: w, needle: needle) { return true }
        }
        return false
    }

    private func windowShowsChat(_ win: AXUIElement, needle: String) -> Bool {
        if matchesTitle(axString(win, kAXTitleAttribute), needle: needle) { return true }
        var matched = false
        axWalk(win, maxNodes: kClaudeWalkLimit) { el, role, title, desc in
            if role == "AXHeading" || role == "AXStaticText" || role == "AXTab" || role == "AXButton" {
                let val = axString(el, kAXValueAttribute)
                if matchesTitle(title, needle: needle) || matchesTitle(desc, needle: needle) || matchesTitle(val, needle: needle) {
                    if role == "AXHeading" || axBool(el, kAXSelectedAttribute) || axBool(el, "AXFocused") {
                        matched = true
                        return false
                    }
                    var p = axParent(el)
                    for _ in 0..<3 {
                        guard let cur = p else { break }
                        if axBool(cur, kAXSelectedAttribute) {
                            matched = true
                            return false
                        }
                        p = axParent(cur)
                    }
                }
            }
            return true
        }
        return matched
    }

    private func clickSidebarMatch(in win: AXUIElement, needle: String) -> Bool {
        let winX = axFrame(win)?.origin.x ?? 0
        var sideExact: AXUIElement?
        var sideFuzzy: (el: AXUIElement, score: Int)?
        var otherExact: AXUIElement?
        var otherFuzzy: (el: AXUIElement, score: Int)?
        axWalk(win, maxNodes: kClaudeWalkLimit) { el, role, title, desc in
            guard role == "AXButton" || role == "AXRow" || role == "AXCell" || role == "AXStaticText" || role == "AXGroup" || role == "AXLink" || role == "AXTab" else {
                return true
            }
            let val = role == "AXStaticText" ? axString(el, kAXValueAttribute) : ""
            for cand in [title, desc, val] {
                let n = normalize(cand)
                if n.isEmpty { continue }
                let inSidebar = axFrame(el).map { ($0.origin.x - winX) < 360 } ?? false
                if n == needle {
                    if inSidebar {
                        sideExact = el
                        return false
                    }
                    if otherExact == nil { otherExact = el }
                    break
                }
                let trimmed = cand.trimmingCharacters(in: .whitespacesAndNewlines)
                let ellipsized = trimmed.hasSuffix("…") || trimmed.hasSuffix("...")
                let stem = ellipsized ? normalize(String(trimmed.dropLast(trimmed.hasSuffix("...") ? 3 : 1))) : n
                if ellipsized && stem.count >= 6 && needle.hasPrefix(stem) {
                    if inSidebar {
                        if sideFuzzy == nil || stem.count > sideFuzzy!.score { sideFuzzy = (el, stem.count) }
                    } else if otherFuzzy == nil || stem.count > otherFuzzy!.score {
                        otherFuzzy = (el, stem.count)
                    }
                }
            }
            return true
        }
        guard let target = sideExact ?? sideFuzzy?.el ?? otherExact ?? otherFuzzy?.el else { return false }
        return pressSelfOrAncestor(target)
    }

    // MARK: Element finders and pending card detection

    private static let approvalButtonRoles: Set<String> = ["AXButton", "AXMenuButton", "AXPopUpButton"]
    private static let allowPrimaryExact: Set<String> = [
        "allow once", "allow", "approve", "submit", "accept", "yes", "confirm", "continue", "run"
    ]
    private static let allowExtendedExact: Set<String> = [
        "allow for session", "allow for this session", "allow always"
    ]
    private static let allowAllExact: Set<String> = allowPrimaryExact.union(allowExtendedExact)
    private static let explicitAllowExact: Set<String> = [
        "allow once", "allow for session", "allow for this session", "allow always", "approve", "allow"
    ]
    private static let rejectStrongExact: Set<String> = [
        "deny", "reject", "don't allow", "do not allow", "decline", "skip"
    ]
    private static let rejectFallbackExact: Set<String> = ["cancel", "no"]
    private static let rejectAllExact: Set<String> = rejectStrongExact.union(rejectFallbackExact)
    private static let pairedRejectExact: Set<String> = [
        "deny", "reject", "don't allow", "do not allow", "decline", "cancel"
    ]
    private static let buttonDenyWords: Set<String> = ["settings", "preferences", "search", "sidebar", "tab", "help", "feedback"]
    private static let shortcutWords = ["enter", "return", "escape", "esc", "backspace", "cmd", "ctrl", "shift", "opt"]
    private static let walkLeafRoles: Set<String> = ["AXStaticText", "AXImage", "AXScrollBar", "AXSplitter", "AXMenuBar"]
    private static let containerBoundaryRoles: Set<String> = [
        "AXWebArea", "AXWindow", "AXScrollArea", "AXApplication",
        "AXToolbar", "AXDialog", "AXSheet", "AXTabGroup", "AXSplitGroup", "AXList"
    ]

    private func detectPendingCard(appEl: AXUIElement) -> ClaudePendingCard? {
        for w in claudeWindows(appEl) where webAreaChildCount(w) > 0 {
            if let card = findPendingCard(in: w, composer: nil, maxNodes: kClaudePollCardWalkLimit) {
                return card
            }
        }
        return nil
    }

    private func findPendingCard(in win: AXUIElement, composer: AXUIElement?, maxNodes: Int) -> ClaudePendingCard? {
        let wantAllow = Self.allowAllExact
        let wantReject = Self.rejectAllExact
        var allowHits: [(el: AXUIElement, label: String, cleaned: String)] = []
        var rejectHits: [(el: AXUIElement, label: String, cleaned: String)] = []
        axWalk(win, maxNodes: maxNodes) { el, role, title, desc in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            if let lbl = matchingApprovalLabel(for: el, title: title, desc: desc, want: wantAllow) {
                allowHits.append((el, lbl, normalizeApprovalLabel(lbl)))
            } else if let lbl = matchingApprovalLabel(for: el, title: title, desc: desc, want: wantReject) {
                rejectHits.append((el, lbl, normalizeApprovalLabel(lbl)))
            }
            return true
        }
        guard !allowHits.isEmpty else { return nil }

        // Accept explicit approval buttons directly; generic buttons require a paired reject/cancel button in the same card.
        var anchor: (el: AXUIElement, label: String, cleaned: String)?
        var anchorContainer: AXUIElement?
        if let explicit = allowHits.first(where: { Self.explicitAllowExact.contains($0.cleaned) }) {
            anchor = explicit
            anchorContainer = approvalCardContainer(around: explicit.el)
        } else {
            for cand in allowHits {
                guard let container = approvalCardContainer(around: cand.el) else { continue }
                let hasPairedReject = rejectHits.contains {
                    Self.pairedRejectExact.contains($0.cleaned) && isDescendant($0.el, of: container)
                }
                if hasPairedReject {
                    anchor = cand
                    anchorContainer = container
                    break
                }
            }
        }
        guard let confirmed = anchor else { return nil }

        var labels: [String] = []
        var seen: Set<String> = []
        if let container = anchorContainer {
            for hit in allowHits where CFEqual(hit.el, confirmed.el) || isDescendant(hit.el, of: container) {
                if seen.insert(hit.label).inserted { labels.append(hit.label) }
            }
            for hit in rejectHits where isDescendant(hit.el, of: container) {
                if seen.insert(hit.label).inserted { labels.append(hit.label) }
            }
        }
        if labels.isEmpty {
            labels.append(confirmed.label)
        }
        let winTitle = axString(win, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
        let cardTxt = approvalCardText(around: confirmed.el)
        let summary = cardTxt.isEmpty ? "Claude Desktop is waiting for approval." : String(cardTxt.prefix(240))
        return ClaudePendingCard(windowTitle: winTitle, summary: summary, buttons: labels)
    }

    private func findComposer(in win: AXUIElement) -> AXUIElement? {
        var best: AXUIElement?
        var bestScore = -1
        axWalk(win, maxNodes: kClaudeWalkLimit) { el, role, title, desc in
            let subrole = axString(el, kAXSubroleAttribute)
            guard role == "AXTextArea" || role == "AXTextField" || subrole == "AXTextArea" else { return true }
            let ph = axString(el, kAXPlaceholderValueAttribute)
            let help = axString(el, kAXHelpAttribute)
            let label = normalize("\(title) \(desc) \(ph) \(help)")
            if label.contains("search") || label.contains("find") || label.contains("filter") || label.contains("rename") {
                return true
            }
            guard let frame = axFrame(el), frame.width >= 120, frame.height >= 18 else { return true }
            var score = (role == "AXTextArea" || subrole == "AXTextArea") ? 14 : 2
            for kw in ["reply", "message", "claude", "ask", "prompt", "type", "follow", "chat", "how can i help", "write"] {
                if label.contains(kw) { score += 20 }
            }
            score += Int(min(max(frame.origin.y, 0) / 80.0, 20.0))
            if score > bestScore {
                bestScore = score
                best = el
            }
            return true
        }
        return bestScore >= 14 ? best : nil
    }

    private func findSendButton(in win: AXUIElement, requireEnabled: Bool) -> AXUIElement? {
        var best: AXUIElement?
        var bestScore = -1
        axWalk(win, maxNodes: kClaudeWalkLimit) { el, role, title, desc in
            guard role == "AXButton" else { return true }
            if requireEnabled && !axEnabled(el) { return true }
            let help = axString(el, kAXHelpAttribute)
            let label = normalize("\(title) \(desc) \(help)")
            if label.isEmpty || label.contains("stop") || label.contains("cancel") || label.contains("voice") || label.contains("attach") {
                return true
            }
            var score = -1
            if label == "send" || label == "send message" || label == "submit" {
                score = 35
            } else if label.hasPrefix("send ") || label.contains("send message") {
                score = 20
            }
            if score > 0, let frame = axFrame(el) {
                score += Int(min(max(frame.origin.y, 0) / 100.0, 10.0))
            }
            if score > bestScore {
                bestScore = score
                best = el
            }
            return true
        }
        return best
    }

    private func findStopButton(in win: AXUIElement, composer: AXUIElement?) -> AXUIElement? {
        let compFrame = composer.flatMap { axFrame($0) }
        var best: AXUIElement?
        var bestScore = -1
        axWalk(win, maxNodes: kClaudeWalkLimit) { el, role, title, desc in
            guard role == "AXButton", axEnabled(el) else { return true }
            let help = axString(el, kAXHelpAttribute)
            let nested = title.contains(where: \.isLetter) ? "" : nestedButtonText(in: el)
            let label = normalize("\(title) \(desc) \(help) \(nested)")
            if label.isEmpty { return true }
            var score = -1
            if label == "stop" || label == "stop response" || label == "stop generating" || label == "interrupt" {
                score = 40
            } else if label.hasPrefix("stop ") && !label.contains("stopwatch") && !label.contains("docker") {
                score = 22
            }
            guard score > 0 else { return true }
            if let f = axFrame(el) {
                if let cf = compFrame, abs(f.midY - cf.midY) <= 120 {
                    score += 25
                }
                score += Int(min(max(f.origin.y, 0) / 100.0, 10.0))
            }
            if score > bestScore {
                bestScore = score
                best = el
            }
            return true
        }
        return best
    }

    private func findApprovalButton(
        in win: AXUIElement,
        accept: Bool,
        label: String?,
        mode: String?,
        match: [String],
        requireMatch: Bool
    ) -> (AXUIElement?, String?) {
        let wantLabel = normalize(label ?? "")
        let wantMode = normalize(mode ?? "")

        var preferred: [String] = []
        if !wantLabel.isEmpty {
            preferred = [wantLabel]
        } else if !wantMode.isEmpty {
            switch wantMode {
            case "once":
                preferred = ["allow once", "allow", "approve", "submit"]
            case "session":
                preferred = ["allow for session", "allow for this session", "allow"]
            case "always":
                preferred = ["allow always", "allow"]
            case "deny":
                preferred = ["deny", "don't allow", "do not allow", "reject"]
            case "reject":
                preferred = ["reject", "deny", "cancel"]
            case "cancel":
                preferred = ["cancel", "deny", "reject"]
            default:
                preferred = [wantMode]
            }
        }

        let wantSet: Set<String>
        if !preferred.isEmpty {
            wantSet = Set(preferred)
        } else if accept {
            wantSet = Self.allowAllExact
        } else {
            wantSet = Self.rejectAllExact
        }

        var cands: [(el: AXUIElement, cleaned: String, frame: CGRect?)] = []
        axWalk(win, maxNodes: kClaudeApprovalWalkLimit) { el, role, title, desc in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            if let raw = matchingApprovalLabel(for: el, title: title, desc: desc, want: wantSet) {
                cands.append((el, normalizeApprovalLabel(raw), axFrame(el)))
            }
            return true
        }
        guard !cands.isEmpty else { return (nil, nil) }

        let winX = axFrame(win)?.origin.x ?? 0
        let main = cands.filter { ($0.frame.map { $0.origin.x - winX >= 180 }) ?? false }
        var pool = main.isEmpty ? cands : main

        // Apply label/mode priority, or default to safe once/primary allow over "allow always".
        if !preferred.isEmpty {
            for target in preferred {
                let exact = pool.filter { $0.cleaned == target }
                if !exact.isEmpty {
                    pool = exact
                    break
                }
            }
        } else if accept {
            let safe = pool.filter { Self.allowPrimaryExact.contains($0.cleaned) }
            if !safe.isEmpty { pool = safe }
        } else {
            let strong = pool.filter { Self.rejectStrongExact.contains($0.cleaned) }
            if !strong.isEmpty { pool = strong }
        }

        let hints = match.map { normalize($0) }.filter { $0.count >= 2 }
        if requireMatch || !hints.isEmpty {
            let ambigMsg = "multiple Claude Desktop prompts are open and could not be matched uniquely"
            if requireMatch && hints.isEmpty { return (nil, ambigMsg) }
            let scored = pool.map { cand -> (el: AXUIElement, cleaned: String, frame: CGRect?, score: Int) in
                let txt = approvalCardText(around: cand.el)
                var s = 0
                for h in hints where txt.contains(h) { s += h.count * 2 }
                return (cand.el, cand.cleaned, cand.frame, s)
            }
            let best = scored.map(\.score).max() ?? 0
            if requireMatch && best == 0 { return (nil, ambigMsg) }
            if best > 0 {
                pool = scored.filter { $0.score == best }.map { ($0.el, $0.cleaned, $0.frame) }
            }
        }

        if pool.count == 1 { return (pool[0].el, nil) }
        let pick = pool.max(by: { ($0.frame?.origin.y ?? -CGFloat.greatestFiniteMagnitude) < ($1.frame?.origin.y ?? -CGFloat.greatestFiniteMagnitude) })?.el
        return (pick, nil)
    }

    private func findApprovalButtonLabels(in win: AXUIElement, composer: AXUIElement?, maxNodes: Int) -> [String] {
        let want = Self.allowAllExact.union(Self.rejectAllExact)
        var out: [String] = []
        var seen: Set<String> = []
        axWalk(win, maxNodes: maxNodes) { el, role, title, desc in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            if let lbl = matchingApprovalLabel(for: el, title: title, desc: desc, want: want), seen.insert(lbl).inserted {
                out.append(lbl)
            }
            return true
        }
        return out
    }

    private func isDescendant(_ el: AXUIElement, of ancestor: AXUIElement, maxDepth: Int = 16) -> Bool {
        var cur = axParent(el)
        for _ in 0..<maxDepth {
            guard let node = cur else { return false }
            if CFEqual(node, ancestor) { return true }
            let role = axString(node, kAXRoleAttribute)
            if role == "AXWebArea" || role == "AXWindow" || role == "AXApplication" { return false }
            cur = axParent(node)
        }
        return false
    }

    private func approvalCardContainer(around el: AXUIElement) -> AXUIElement? {
        var bestContainer: AXUIElement?
        var anc = axParent(el)
        for _ in 0..<6 {
            guard let cur = anc else { break }
            let role = axString(cur, kAXRoleAttribute)
            if role == "AXDialog" || role == "AXSheet" {
                if (axFrame(cur)?.height ?? 0) <= 600 { bestContainer = cur }
                break
            }
            if Self.containerBoundaryRoles.contains(role) { break }
            if let f = axFrame(cur), f.height > 440 { break }
            bestContainer = cur
            anc = axParent(cur)
        }
        return bestContainer
    }

    private func approvalCardText(around el: AXUIElement) -> String {
        guard let root = approvalCardContainer(around: el) else { return "" }
        var parts: [String] = []
        var queue = axChildren(root)
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 120 {
            let node = queue[idx]
            idx += 1
            seen += 1
            let role = axString(node, kAXRoleAttribute)
            if Self.containerBoundaryRoles.contains(role) { continue }
            if role == "AXStaticText" {
                let v = axString(node, kAXValueAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !v.isEmpty { parts.append(v) }
                continue
            }
            if role == "AXHeading" || role == "AXGroup" || role == "AXRow" {
                let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty { parts.append(t) }
            }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(node) { queue.append(c) }
        }
        return normalize(parts.joined(separator: " "))
    }

    private func matchApprovalCandidate(_ raw: String, want: Set<String>) -> String? {
        let full = normalize(raw)
        if full.isEmpty { return nil }
        let words = Set(full.split { !$0.isLetter && !$0.isNumber }.map(String.init))
        if !words.isDisjoint(with: Self.buttonDenyWords) { return nil }
        let cleaned = normalizeApprovalLabel(full)
        if !cleaned.isEmpty && want.contains(cleaned) {
            return raw.trimmingCharacters(in: .whitespacesAndNewlines)
        }
        return nil
    }

    private func matchingApprovalLabel(for el: AXUIElement, title: String, desc: String, want: Set<String>) -> String? {
        if let m = matchApprovalCandidate(title, want: want) { return m }
        if let m = matchApprovalCandidate(desc, want: want) { return m }
        if let m = matchApprovalCandidate(nestedButtonText(in: el), want: want) { return m }
        if let m = matchApprovalCandidate(axString(el, kAXHelpAttribute), want: want) { return m }
        return nil
    }

    private func normalizeApprovalLabel(_ s: String) -> String {
        let vs15 = Unicode.Scalar(0xFE0E)!
        let vs16 = Unicode.Scalar(0xFE0F)!
        var out = String(normalize(s).unicodeScalars.filter { $0 != vs15 && $0 != vs16 })
        let syms = CharacterSet(charactersIn: "↵⏎↩⌅⌤⇥␣⌘⌥⇧⌃⎋⌫ \t()+")
        while !out.isEmpty {
            let prev = out
            out = out.trimmingCharacters(in: syms)
            for word in Self.shortcutWords {
                if out == word {
                    out = ""
                } else if out.hasSuffix(word) {
                    let cut = out.index(out.endIndex, offsetBy: -word.count)
                    let before = out[out.index(before: cut)]
                    if before.unicodeScalars.allSatisfy({ syms.contains($0) }) {
                        out = String(out[..<cut])
                    }
                }
            }
            if out == prev { break }
        }
        return out
    }

    private func buttonDisplayText(_ el: AXUIElement) -> String {
        let t = axString(el, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
        if !t.isEmpty { return t }
        let d = axString(el, kAXDescriptionAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
        if !d.isEmpty { return d }
        return nestedButtonText(in: el).trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private func nestedButtonText(in el: AXUIElement) -> String {
        var texts: [String] = []
        var queue = axChildren(el)
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 32 {
            let node = queue[idx]
            idx += 1
            seen += 1
            let role = axString(node, kAXRoleAttribute)
            if role == "AXStaticText" {
                let v = axString(node, kAXValueAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !v.isEmpty {
                    texts.append(v)
                } else {
                    let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                    if !t.isEmpty { texts.append(t) }
                }
                continue
            }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(node) { queue.append(c) }
        }
        return texts.joined(separator: " ")
    }

    // MARK: AX and input primitives

    private func isFocusedWindow(appEl: AXUIElement, win: AXUIElement) -> Bool {
        guard let focused = asAXElement(axAttr(appEl, kAXFocusedWindowAttribute)) else { return false }
        return CFEqual(focused, win)
    }

    private func claudeWindows(_ appEl: AXUIElement) -> [AXUIElement] {
        var out: [AXUIElement] = []
        if let focused = asAXElement(axAttr(appEl, kAXFocusedWindowAttribute)) {
            out.append(focused)
        }
        for w in asAXElements(axAttr(appEl, kAXWindowsAttribute)) where !out.contains(where: { CFEqual($0, w) }) {
            out.append(w)
        }
        return out
    }

    private func findWebAreas(in win: AXUIElement) -> [AXUIElement] {
        var areas: [AXUIElement] = []
        var queue: [AXUIElement] = [win]
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 120 {
            let el = queue[idx]
            idx += 1
            seen += 1
            let role = axString(el, kAXRoleAttribute)
            if role == "AXWebArea" {
                areas.append(el)
                continue
            }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(el) { queue.append(c) }
        }
        return areas
    }

    private func webAreaChildCount(_ win: AXUIElement) -> Int {
        findWebAreas(in: win).reduce(0) { $0 + axChildren($1).count }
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
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(el) { queue.append(c) }
        }
    }

    private func asAXElement(_ ref: AnyObject?) -> AXUIElement? {
        guard let ref, CFGetTypeID(ref) == AXUIElementGetTypeID() else { return nil }
        return unsafeBitCast(ref, to: AXUIElement.self)
    }

    private func asAXValue(_ ref: AnyObject?) -> AXValue? {
        guard let ref, CFGetTypeID(ref) == AXValueGetTypeID() else { return nil }
        return unsafeBitCast(ref, to: AXValue.self)
    }

    private func asAXElements(_ ref: AnyObject?) -> [AXUIElement] {
        guard let arr = ref as? [AnyObject] else { return [] }
        return arr.compactMap(asAXElement)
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

    private func axEnabled(_ el: AXUIElement) -> Bool {
        (axAttr(el, kAXEnabledAttribute) as? NSNumber)?.boolValue ?? true
    }

    private func axSettable(_ el: AXUIElement, _ attr: String) -> Bool {
        var ok = DarwinBoolean(false)
        return AXUIElementIsAttributeSettable(el, attr as CFString, &ok) == .success && ok.boolValue
    }

    private func axChildren(_ el: AXUIElement) -> [AXUIElement] {
        asAXElements(axAttr(el, kAXChildrenAttribute))
    }

    private func axParent(_ el: AXUIElement) -> AXUIElement? {
        asAXElement(axAttr(el, kAXParentAttribute))
    }

    private func axFrame(_ el: AXUIElement) -> CGRect? {
        guard let posVal = asAXValue(axAttr(el, kAXPositionAttribute)),
              let szVal = asAXValue(axAttr(el, kAXSizeAttribute)) else { return nil }
        var pos = CGPoint.zero
        var sz = CGSize.zero
        guard AXValueGetValue(posVal, .cgPoint, &pos),
              AXValueGetValue(szVal, .cgSize, &sz) else { return nil }
        return CGRect(origin: pos, size: sz)
    }

    private func axPress(_ el: AXUIElement) -> Bool {
        AXUIElementPerformAction(el, kAXPressAction as CFString) == .success
    }

    private func pressSelfOrAncestor(_ el: AXUIElement) -> Bool {
        var cur: AXUIElement? = el
        for _ in 0..<5 {
            guard let node = cur else { break }
            if axPress(node) { return true }
            cur = axParent(node)
        }
        return false
    }

    private func postKey(pid: pid_t, keyCode: CGKeyCode, flags: CGEventFlags) {
        guard let src = CGEventSource(stateID: .hidSystemState),
              let down = CGEvent(keyboardEventSource: src, virtualKey: keyCode, keyDown: true),
              let up = CGEvent(keyboardEventSource: src, virtualKey: keyCode, keyDown: false) else { return }
        if !flags.isEmpty {
            down.flags = flags
            up.flags = flags
        }
        down.postToPid(pid)
        up.postToPid(pid)
    }

    private func clickPoint(_ pt: CGPoint) {
        guard let src = CGEventSource(stateID: .hidSystemState),
              let down = CGEvent(mouseEventSource: src, mouseType: .leftMouseDown, mouseCursorPosition: pt, mouseButton: .left),
              let up = CGEvent(mouseEventSource: src, mouseType: .leftMouseUp, mouseCursorPosition: pt, mouseButton: .left) else { return }
        down.post(tap: .cghidEventTap)
        up.post(tap: .cghidEventTap)
    }

    private func savePasteboard() -> [[NSPasteboard.PasteboardType: Data]] {
        let pb = NSPasteboard.general
        guard let items = pb.pasteboardItems else { return [] }
        return items.compactMap { item in
            var dict: [NSPasteboard.PasteboardType: Data] = [:]
            for t in item.types {
                if let d = item.data(forType: t) { dict[t] = d }
            }
            return dict.isEmpty ? nil : dict
        }
    }

    private func restorePasteboard(_ saved: [[NSPasteboard.PasteboardType: Data]], ifUnchangedFrom stamp: Int) {
        let pb = NSPasteboard.general
        guard pb.changeCount == stamp else { return }
        pb.clearContents()
        guard !saved.isEmpty else { return }
        let items: [NSPasteboardItem] = saved.map { dict in
            let it = NSPasteboardItem()
            for (t, d) in dict { it.setData(d, forType: t) }
            return it
        }
        pb.writeObjects(items)
    }

    private func normalize(_ s: String) -> String {
        s.lowercased().split(whereSeparator: \.isWhitespace).joined(separator: " ")
    }

    private func matchesTitle(_ cand: String, needle: String) -> Bool {
        let n = normalize(cand)
        if n.isEmpty || needle.isEmpty { return false }
        if n == needle { return true }
        for suffix in [" - claude", " \u{2014} claude", " \u{2013} claude"] {
            if n.hasSuffix(suffix) {
                let stripped = String(n.dropLast(suffix.count)).trimmingCharacters(in: .whitespacesAndNewlines)
                if stripped == needle { return true }
            }
        }
        let trimmed = cand.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.hasSuffix("…") || trimmed.hasSuffix("...") {
            let stem = normalize(String(trimmed.dropLast(trimmed.hasSuffix("...") ? 3 : 1)))
            if stem.count >= 6 && needle.hasPrefix(stem) { return true }
        }
        return false
    }
}
