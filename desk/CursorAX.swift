// CursorAXBridge: signed Accessibility driver for Cursor desktop (Glass and Classic) over loopback.
import ApplicationServices
import Cocoa
import SQLite3

private let kCursorBundleID = "com.todesktop.230313mzl4w4u92"
private let kWalkLimit = 15000
private let kApprovalWalkLimit = 35000

private struct BridgePollReq: Encodable {
    let appId: String
    let axTrusted: Bool
    let cursorRunning: Bool
    let proto: Int
    let wait: Int
}

private struct BridgeOp: Decodable {
    let id: String
    let op: String
    let composerId: String?
    let title: String?
    let text: String?
    let match: [String]?
    let requireMatch: Bool?
}

private struct BridgePollResp: Decodable {
    let ops: [BridgeOp]?
}

private struct InspectWindow: Encodable {
    let title: String
    let hasComposer: Bool
    let composerLabel: String?
    let composerRole: String?
    let composerSettable: Bool
    let sendButton: String?
    let sendEnabled: Bool
    let approvalButtons: [String]
    let webChildren: Int
}

private struct InspectData: Encodable {
    let selectedGlassAgent: String?
    let cursorPid: Int32
    let windows: [InspectWindow]
    let matchedChat: Bool
}

private struct BridgeResultReq: Encodable {
    let id: String
    let ok: Bool
    let error: String?
    let data: InspectData?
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
    private var warmedPID: pid_t = 0

    static var isTrusted: Bool { AXIsProcessTrusted() }

    static func promptAccessibility() {
        if AXIsProcessTrusted() {
            let alert = NSAlert()
            alert.messageText = "Cursor Bridge Accessibility is enabled"
            alert.informativeText = "agent-monitor has Accessibility permission for Cursor desktop chats."
            alert.addButton(withTitle: "OK")
            alert.addButton(withTitle: "Open System Settings")
            if alert.runModal() == .alertSecondButtonReturn,
               let u = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility") {
                NSWorkspace.shared.open(u)
            }
            return
        }
        let promptedKey = "CursorAXPrompted"
        if UserDefaults.standard.bool(forKey: promptedKey) {
            if let u = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility") {
                NSWorkspace.shared.open(u)
            }
            return
        }
        UserDefaults.standard.set(true, forKey: promptedKey)
        let opts = [kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary
        _ = AXIsProcessTrustedWithOptions(opts)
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
        let apps = NSRunningApplication.runningApplications(withBundleIdentifier: kCursorBundleID)
        return apps.first(where: { !$0.isTerminated && $0.activationPolicy == .regular }) ?? apps.first
    }

    // Ask Chromium/Electron to build its AX tree once per Cursor PID so later ops do not hit an empty WebArea.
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
        guard running, let u = URL(string: kBase + "/api/desk/bridge/poll") else { return }
        let trusted = AXIsProcessTrusted()
        let app = cursorApp()
        if trusted, let app, warmedPID != app.processIdentifier {
            _ = warmChromiumAX(app: app)
        }
        var req = URLRequest(url: u, timeoutInterval: 35)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        authorized(&req)
        let body = BridgePollReq(
            appId: appID,
            axTrusted: trusted,
            cursorRunning: app != nil,
            proto: 2,
            wait: trusted ? 25 : 3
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

    private func postResult(id: String, ok: Bool, error: String?, data: InspectData?, done: @escaping () -> Void) {
        guard let u = URL(string: kBase + "/api/desk/bridge/result") else { done(); return }
        var req = URLRequest(url: u, timeoutInterval: 8)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        authorized(&req)
        do {
            req.httpBody = try JSONEncoder().encode(BridgeResultReq(id: id, ok: ok, error: error, data: data))
        } catch {
            NSLog("agent-monitor cursor-ax: encode result %@ failed: %@", id, error.localizedDescription)
            done()
            return
        }
        session.dataTask(with: req) { _, resp, err in
            if let err {
                NSLog("agent-monitor cursor-ax: post result %@ error: %@", id, err.localizedDescription)
            } else if let http = resp as? HTTPURLResponse, !(200..<300).contains(http.statusCode) {
                NSLog("agent-monitor cursor-ax: post result %@ HTTP %d", id, http.statusCode)
            }
            done()
        }.resume()
    }

    private func execute(_ op: BridgeOp, done: @escaping (Bool, String?, InspectData?) -> Void) {
        queue.async {
            guard AXIsProcessTrusted() else {
                done(false, "Accessibility permission is disabled for agent-monitor.app", nil)
                return
            }
            guard let app = self.cursorApp() else {
                done(false, "Cursor desktop is not running", nil)
                return
            }
            let appEl = self.warmChromiumAX(app: app)
            let composerID = (op.composerId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            let title = (op.title ?? "").trimmingCharacters(in: .whitespacesAndNewlines)

            switch op.op {
            case "inspect":
                let info = self.performInspect(appEl: appEl, pid: app.processIdentifier, composerID: composerID, title: title)
                done(true, nil, info)
            case "open":
                app.unhide()
                self.activateApp(app)
                let currentSel = composerID.isEmpty ? nil : self.selectedGlassAgentID()
                if !composerID.isEmpty && currentSel == composerID {
                    done(true, nil, nil)
                    return
                }
                if !title.isEmpty {
                    let wins = self.ensureWebTreesLoaded(appEl: appEl)
                    let needle = self.normalize(title)
                    // Only trust title-only shortcut when Glass selectedAgent ID is unavailable.
                    let knownMismatch = !composerID.isEmpty && currentSel != nil && currentSel != composerID
                    if !knownMismatch && wins.contains(where: { self.windowShowsChat($0, needle: needle) }) {
                        done(true, nil, nil)
                        return
                    }
                    let clicked = self.selectChat(appEl: appEl, title: title)
                    var verified = false
                    if clicked {
                        for _ in 0..<6 {
                            Thread.sleep(forTimeInterval: 0.12)
                            if !composerID.isEmpty {
                                let afterSel = self.selectedGlassAgentID()
                                if afterSel == composerID {
                                    verified = true
                                    break
                                }
                                if afterSel != nil { continue }
                            }
                            if self.cursorWindows(appEl).contains(where: { self.windowShowsChat($0, needle: needle) }) {
                                verified = true
                                break
                            }
                        }
                    }
                    if !verified {
                        done(false, "could not select Cursor chat \"\(title)\"", nil)
                        return
                    }
                } else if !composerID.isEmpty && currentSel != nil && currentSel != composerID {
                    done(false, "Cursor is showing another chat", nil)
                    return
                }
                done(true, nil, nil)
            case "send":
                let text = op.text ?? ""
                guard !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                    done(false, "text required", nil)
                    return
                }
                if let err = self.performSend(app: app, appEl: appEl, composerID: composerID, title: title, text: text) {
                    done(false, err, nil)
                } else {
                    done(true, nil, nil)
                }
            case "accept":
                if let err = self.performApproval(app: app, appEl: appEl, composerID: composerID, title: title, accept: true, match: op.match ?? [], requireMatch: op.requireMatch ?? false) {
                    done(false, err, nil)
                } else {
                    done(true, nil, nil)
                }
            case "reject":
                if let err = self.performApproval(app: app, appEl: appEl, composerID: composerID, title: title, accept: false, match: op.match ?? [], requireMatch: op.requireMatch ?? false) {
                    done(false, err, nil)
                } else {
                    done(true, nil, nil)
                }
            default:
                done(false, "unknown Cursor bridge op: \(op.op)", nil)
            }
        }
    }

    // MARK: Operations

    private func performInspect(appEl: AXUIElement, pid: pid_t, composerID: String, title: String) -> InspectData {
        let selected = selectedGlassAgentID()
        let wins = ensureWebTreesLoaded(appEl: appEl)
        let needle = normalize(title)
        var rows: [InspectWindow] = []
        var matched = !composerID.isEmpty && selected == composerID
        for w in wins {
            let wt = axString(w, kAXTitleAttribute)
            let comp = findComposer(in: w)
            let send = findSendButton(in: w, requireEnabled: false)
            if !needle.isEmpty && windowShowsChat(w, needle: needle) { matched = true }
            let compLabel: String? = comp.map {
                normalize("\(axString($0, kAXTitleAttribute)) \(axString($0, kAXDescriptionAttribute)) \(axString($0, kAXPlaceholderValueAttribute))")
            }
            let sendLabel: String? = send.map {
                normalize("\(axString($0, kAXTitleAttribute)) \(axString($0, kAXDescriptionAttribute)) \(axString($0, kAXHelpAttribute))")
            }
            rows.append(InspectWindow(
                title: wt,
                hasComposer: comp != nil,
                composerLabel: compLabel,
                composerRole: comp.map { axString($0, kAXRoleAttribute) },
                composerSettable: comp.map { axSettable($0, kAXValueAttribute) } ?? false,
                sendButton: sendLabel,
                sendEnabled: send.map { axBool($0, kAXEnabledAttribute) } ?? false,
                approvalButtons: findApprovalButtonLabels(in: w),
                webChildren: webAreaChildCount(w)
            ))
        }
        return InspectData(selectedGlassAgent: selected, cursorPid: pid, windows: rows, matchedChat: matched)
    }

    private func performSend(app: NSRunningApplication, appEl: AXUIElement, composerID: String, title: String, text: String) -> String? {
        let (win, err) = resolveChatWindow(app: app, appEl: appEl, composerID: composerID, title: title)
        guard let win else {
            return err ?? "could not verify active Cursor chat"
        }
        guard let composer = findComposer(in: win) else {
            return "could not find the Cursor composer input"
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

        // Path 2: Chromium Lexical/contenteditable requires a real paste event to update React state.
        if !populated {
            guard pasteIntoComposer(app: app, pid: pid, composer: composer, text: text) else {
                return "could not insert text into the Cursor composer"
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
        // Final attempt: activate and press Return while composer holds focus.
        activateApp(app)
        Thread.sleep(forTimeInterval: 0.08)
        AXUIElementSetAttributeValue(composer, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        postKey(pid: pid, keyCode: 36, flags: [])
        return nil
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
            // Only synthesize a global click while Cursor is frontmost.
            if !axBool(composer, kAXFocusedAttribute), app.isActive, let frame = axFrame(composer) {
                clickPoint(CGPoint(x: frame.midX, y: frame.midY))
            }
        }
        Thread.sleep(forTimeInterval: 0.08)
        postKey(pid: pid, keyCode: 9, flags: .maskCommand) // Cmd+V
        Thread.sleep(forTimeInterval: 0.28)
        restorePasteboard(saved, ifUnchangedFrom: stamp)
        return true
    }

    private func performApproval(app: NSRunningApplication, appEl: AXUIElement, composerID: String, title: String, accept: Bool, match: [String], requireMatch: Bool) -> String? {
        let (win, err) = resolveChatWindow(app: app, appEl: appEl, composerID: composerID, title: title)
        guard let win else {
            return err ?? "could not verify active Cursor chat"
        }
        let (btn, findErr) = findApprovalButtonWithSettle(in: win, accept: accept, match: match, requireMatch: requireMatch)
        guard let btn else {
            return findErr ?? (accept
                ? "no active Approve/Run button found in Cursor"
                : "no active Reject/Skip button found in Cursor")
        }
        // Only raise and retry when AXPress itself fails; never double-press a button after AXPress succeeded.
        if axPress(btn) {
            return nil
        }
        activateApp(app)
        AXUIElementPerformAction(win, kAXRaiseAction as CFString)
        AXUIElementSetAttributeValue(win, kAXMainAttribute as CFString, kCFBooleanTrue)
        Thread.sleep(forTimeInterval: 0.14)
        let (fresh, retryErr) = findApprovalButton(in: win, accept: accept, match: match, requireMatch: requireMatch)
        guard let fresh else {
            return retryErr ?? "Cursor rejected Accessibility button press"
        }
        if axPress(fresh) {
            return nil
        }
        if app.isActive, isFocusedWindow(appEl: appEl, win: win), let f = axFrame(fresh) {
            clickPoint(CGPoint(x: f.midX, y: f.midY))
            return nil
        }
        return "Cursor rejected Accessibility button press"
    }

    private func findApprovalButtonWithSettle(in win: AXUIElement, accept: Bool, match: [String], requireMatch: Bool) -> (AXUIElement?, String?) {
        let first = findApprovalButton(in: win, accept: accept, match: match, requireMatch: requireMatch)
        if first.0 != nil || first.1 != nil {
            return first
        }
        let deadline = Date().addingTimeInterval(6.5)
        if let scrollBtn = findScrollToBottomButton(in: win), axPress(scrollBtn) {
            Thread.sleep(forTimeInterval: 0.20)
            let afterScroll = findApprovalButton(in: win, accept: accept, match: match, requireMatch: requireMatch)
            if afterScroll.0 != nil || afterScroll.1 != nil {
                return afterScroll
            }
        }
        for _ in 0..<3 {
            if Date() >= deadline { break }
            Thread.sleep(forTimeInterval: 0.15)
            let retry = findApprovalButton(in: win, accept: accept, match: match, requireMatch: requireMatch)
            if retry.0 != nil || retry.1 != nil {
                return retry
            }
        }
        return (nil, nil)
    }

    private func isFocusedWindow(appEl: AXUIElement, win: AXUIElement) -> Bool {
        guard let focused = asAXElement(axAttr(appEl, kAXFocusedWindowAttribute)) else { return false }
        return CFEqual(focused, win)
    }

    // MARK: Chat targeting (fail-closed)

    private func resolveChatWindow(app: NSRunningApplication, appEl: AXUIElement, composerID: String, title: String) -> (AXUIElement?, String?) {
        var wins = ensureWebTreesLoaded(appEl: appEl)
        if wins.isEmpty {
            // Hidden or off-Space Electron apps expose no AXWindows until unhidden and activated.
            app.unhide()
            activateApp(app, allWindows: true)
            for _ in 0..<4 {
                Thread.sleep(forTimeInterval: 0.20)
                wins = ensureWebTreesLoaded(appEl: appEl)
                if !wins.isEmpty { break }
            }
        }
        guard !wins.isEmpty else {
            return (nil, "could not find an open Cursor window")
        }
        let needle = normalize(title)
        if let win = matchActiveWindow(wins: wins, composerID: composerID, needle: needle) {
            return (win, nil)
        }
        if !title.isEmpty && selectChat(appEl: appEl, title: title) {
            for _ in 0..<6 {
                Thread.sleep(forTimeInterval: 0.15)
                let fresh = cursorWindows(appEl)
                if let win = matchActiveWindow(wins: fresh, composerID: composerID, needle: needle) {
                    return (win, nil)
                }
            }
        }
        if !composerID.isEmpty, let active = selectedGlassAgentID(), !active.isEmpty, active != composerID {
            let label = title.isEmpty ? composerID : "\"\(title)\""
            return (nil, "Cursor is showing another chat; switch to \(label) in Cursor and try again")
        }
        let msg = title.isEmpty
            ? "could not find an open Cursor chat window"
            : "could not verify active Cursor chat \"\(title)\""
        return (nil, msg)
    }

    private func matchActiveWindow(wins: [AXUIElement], composerID: String, needle: String) -> AXUIElement? {
        let loaded = wins.filter { webAreaChildCount($0) > 0 }
        let pool = loaded.isEmpty ? wins : loaded
        if !composerID.isEmpty {
            if let sel = selectedGlassAgentID(), !sel.isEmpty {
                // Honor an authoritative composer-ID mismatch; never fall back to a loose title match.
                guard sel == composerID else { return nil }
                if pool.count == 1 { return pool[0] }
                if !needle.isEmpty {
                    var titleMatch: AXUIElement?
                    for w in pool where windowShowsChat(w, needle: needle) {
                        if findComposer(in: w) != nil {
                            return w
                        }
                        if titleMatch == nil { titleMatch = w }
                    }
                    if let titleMatch { return titleMatch }
                }
                for w in pool where findComposer(in: w) != nil {
                    return w
                }
                return pool.first
            }
        }
        if !needle.isEmpty {
            for w in pool where windowShowsChat(w, needle: needle) {
                return w
            }
            return nil
        }
        return pool.count == 1 ? pool[0] : nil
    }

    private func isAuxiliaryEmptyWindow(_ w: AXUIElement) -> Bool {
        let subrole = axString(w, kAXSubroleAttribute)
        if !subrole.isEmpty && subrole != "AXStandardWindow" { return true }
        if let f = axFrame(w), f.width < 200 || f.height < 200 { return true }
        return axString(w, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    private func ensureWebTreesLoaded(appEl: AXUIElement) -> [AXUIElement] {
        var wins = cursorWindows(appEl)
        guard !wins.isEmpty else { return wins }
        let hasLoaded = wins.contains { webAreaChildCount($0) > 0 }
        let cold = wins.filter { w in
            guard webAreaChildCount(w) == 0 else { return false }
            return !hasLoaded || !isAuxiliaryEmptyWindow(w)
        }
        if cold.isEmpty {
            return wins
        }
        AXUIElementSetAttributeValue(appEl, "AXManualAccessibility" as CFString, kCFBooleanTrue)
        AXUIElementSetAttributeValue(appEl, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)
        for w in cold {
            AXUIElementSetAttributeValue(w, "AXManualAccessibility" as CFString, kCFBooleanTrue)
            AXUIElementSetAttributeValue(w, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)
        }
        Thread.sleep(forTimeInterval: 0.30)
        wins = cursorWindows(appEl)
        return wins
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
            for c in axChildren(el) {
                queue.append(c)
            }
        }
        return areas
    }

    private func webAreaChildCount(_ win: AXUIElement) -> Int {
        findWebAreas(in: win).reduce(0) { $0 + axChildren($1).count }
    }

    // Authoritative active chat UUID written by Cursor Glass in globalStorage/state.vscdb.
    private func selectedGlassAgentID() -> String? {
        let path = (NSHomeDirectory() as NSString)
            .appendingPathComponent("Library/Application Support/Cursor/User/globalStorage/state.vscdb")
        var db: OpaquePointer?
        guard sqlite3_open_v2(path, &db, SQLITE_OPEN_READONLY, nil) == SQLITE_OK, let db else {
            if let db { sqlite3_close(db) }
            return nil
        }
        defer { sqlite3_close(db) }
        sqlite3_busy_timeout(db, 1000)
        var stmt: OpaquePointer?
        let sql = "SELECT value FROM ItemTable WHERE key='cursor/glass.selectedAgent' LIMIT 1"
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK, let stmt else {
            return nil
        }
        defer { sqlite3_finalize(stmt) }
        guard sqlite3_step(stmt) == SQLITE_ROW, let cstr = sqlite3_column_text(stmt, 0) else {
            return nil
        }
        let val = String(cString: cstr).trimmingCharacters(in: CharacterSet(charactersIn: "\" \n\r\t"))
        return val.isEmpty ? nil : val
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
        axWalk(win, maxNodes: kWalkLimit) { el, role, title, desc in
            if role == "AXHeading" || role == "AXStaticText" || role == "AXTab" || role == "AXButton" {
                let val = axString(el, kAXValueAttribute)
                if matchesTitle(title, needle: needle) || matchesTitle(desc, needle: needle) || matchesTitle(val, needle: needle) {
                    if role == "AXHeading" || axBool(el, kAXSelectedAttribute) || axBool(el, "AXFocused") {
                        matched = true
                        return false
                    }
                    // Check up to 3 ancestors for selected tab/row state in nested Electron DOM groups.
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
        axWalk(win, maxNodes: kWalkLimit) { el, role, title, desc in
            guard role == "AXButton" || role == "AXRow" || role == "AXCell" || role == "AXStaticText" || role == "AXGroup" || role == "AXLink" || role == "AXTab" else {
                return true
            }
            let val = role == "AXStaticText" ? axString(el, kAXValueAttribute) : ""
            for cand in [title, desc, val] {
                let n = normalize(cand)
                if n.isEmpty { continue }
                let inSidebar = axFrame(el).map { ($0.origin.x - winX) < 340 } ?? false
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

    private func findAgentSearchInput(in win: AXUIElement) -> AXUIElement? {
        var found: AXUIElement?
        axWalk(win, maxNodes: 6000) { el, role, title, desc in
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
        axWalk(win, maxNodes: kWalkLimit) { el, role, title, desc in
            let subrole = axString(el, kAXSubroleAttribute)
            guard role == "AXTextArea" || role == "AXTextField" || subrole == "AXTextArea" else { return true }
            let ph = axString(el, kAXPlaceholderValueAttribute)
            let help = axString(el, kAXHelpAttribute)
            let label = normalize("\(title) \(desc) \(ph) \(help)")
            if label.contains("search") || label.contains("find") || label.contains("filter") || label.contains("terminal") || label.contains("rename") {
                return true
            }
            guard let frame = axFrame(el), frame.width >= 120, frame.height >= 18 else { return true }
            var score = (role == "AXTextArea" || subrole == "AXTextArea") ? 12 : 2
            for kw in ["follow-up", "follow", "plan", "build", "ask", "anything", "message", "agent", "prompt", "chat", "type", "continue locally", "skills", "context"] {
                if label.contains(kw) { score += 20 }
            }
            // Prefer inputs lower in the window (composer sits at the bottom of the agent pane).
            score += Int(min(max(frame.origin.y, 0) / 80.0, 20.0))
            if score > bestScore {
                bestScore = score
                best = el
            }
            return true
        }
        return bestScore >= 12 ? best : nil
    }

    private func findSendButton(in win: AXUIElement, requireEnabled: Bool) -> AXUIElement? {
        var best: AXUIElement?
        var bestScore = -1
        axWalk(win, maxNodes: kWalkLimit) { el, role, title, desc in
            guard role == "AXButton" else { return true }
            if requireEnabled && !axBool(el, kAXEnabledAttribute) { return true }
            let help = axString(el, kAXHelpAttribute)
            let label = normalize("\(title) \(desc) \(help)")
            if label.isEmpty || label.contains("stop") || label.contains("cancel") || label.contains("voice") || label.contains("annotation") || label.contains("attach") {
                return true
            }
            var score = -1
            if label == "send" || label == "submit" || label == "send message" {
                score = 35
            } else if label == "send now" || label == "queue message" {
                score = 25
            } else if label.hasPrefix("send ") || label.contains("send message") || label.contains("queue message") {
                score = 18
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

    private static let allowApprovalExact: Set<String> = [
        "run", "run command", "run once", "run anyway", "allow", "allow once", "allow this time", "allow in this chat",
        "allow command", "approve", "accept", "accept edit", "accept change", "keep", "confirm", "continue", "switch", "yes"
    ]
    private static let pairedStopAllowExact: Set<String> = [
        "allow", "allow once", "allow this time", "allow in this chat", "allow command",
        "run", "run command", "run once", "run anyway", "approve"
    ]
    private static let rejectApprovalStrong: Set<String> = [
        "reject", "reject edit", "reject change", "skip", "skip command", "deny", "don't allow", "do not allow",
        "block", "decline", "refuse"
    ]
    private static let rejectApprovalFallback: Set<String> = ["cancel", "no"]
    private static let rejectApprovalExact: Set<String> = rejectApprovalStrong.union(rejectApprovalFallback)
    private static let stopApprovalExact: Set<String> = ["stop"]
    private static let approvalDenyWords: Set<String> = ["all", "auto", "always", "allowlist", "search", "settings", "tab", "annotation"]
    private static let shortcutWords = ["enter", "return", "escape", "esc", "backspace", "cmd", "ctrl", "shift", "opt"]
    private static let walkLeafRoles: Set<String> = ["AXStaticText", "AXImage", "AXScrollBar", "AXSplitter", "AXMenuBar"]
    private static let containerBoundaryRoles: Set<String> = [
        "AXWebArea", "AXWindow", "AXScrollArea", "AXApplication",
        "AXToolbar", "AXDialog", "AXSheet", "AXTabGroup", "AXSplitGroup", "AXList"
    ]

    private func findApprovalButton(in win: AXUIElement, accept: Bool, match: [String] = [], requireMatch: Bool = false) -> (AXUIElement?, String?) {
        let wantPrimary = accept ? Self.allowApprovalExact : Self.rejectApprovalStrong
        var primary: [(el: AXUIElement, frame: CGRect?)] = []
        var fallback: [(el: AXUIElement, frame: CGRect?)] = []
        var composerChecked = false
        var composerMinY: CGFloat?
        let getComposerMinY: () -> CGFloat? = {
            if !composerChecked {
                composerChecked = true
                composerMinY = self.findComposer(in: win).flatMap { self.axFrame($0)?.minY }
            }
            return composerMinY
        }
        axWalkBottomFirst(in: win, maxNodes: kApprovalWalkLimit) { el, role in
            guard role == "AXButton", axEnabled(el) else { return true }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            if matchingApprovalLabel(for: el, title: title, desc: desc, want: wantPrimary) != nil {
                primary.append((el, axFrame(el)))
            } else if !accept {
                if pairedApprovalStopLabel(for: el, title: title, desc: desc, composerMinY: getComposerMinY()) != nil {
                    primary.append((el, axFrame(el)))
                } else if matchingApprovalLabel(for: el, title: title, desc: desc, want: Self.rejectApprovalFallback) != nil {
                    fallback.append((el, axFrame(el)))
                }
            }
            return true
        }
        let chosen = primary.isEmpty ? fallback : primary
        guard !chosen.isEmpty else { return (nil, nil) }
        // Approval cards live in the chat pane, below top toolbars and right of the sidebar.
        let winX = axFrame(win)?.origin.x ?? 0
        let main = chosen.filter { ($0.frame.map { $0.origin.x - winX >= 180 }) ?? false }
        var pool = main.isEmpty ? chosen : main

        let hints = match.map { normalize($0) }.filter { $0.count >= 2 }
        if requireMatch || !hints.isEmpty {
            let ambigMsg = "multiple Cursor prompts are open in this chat and could not be matched uniquely; respond in Cursor"
            if requireMatch && hints.isEmpty {
                return (nil, ambigMsg)
            }
            let scored = pool.map { cand -> (el: AXUIElement, frame: CGRect?, score: Int) in
                let txt = approvalCardText(around: cand.el)
                let hits = hints.reduce(0) { acc, h in acc + (txt.contains(h) ? h.count : 0) }
                return (cand.el, cand.frame, hits)
            }
            let bestScore = scored.map(\.score).max() ?? 0
            if requireMatch {
                guard bestScore > 0 else { return (nil, ambigMsg) }
                let top = scored.filter { $0.score == bestScore }
                if hasDistinctCards(top.map { ($0.el, $0.frame) }) {
                    return (nil, ambigMsg)
                }
                pool = top.map { ($0.el, $0.frame) }
            } else if bestScore > 0 {
                pool = scored.filter { $0.score == bestScore }.map { ($0.el, $0.frame) }
            }
        }
        if pool.count == 1 { return (pool[0].el, nil) }
        let pick = pool.max(by: { ($0.frame?.origin.y ?? -.greatestFiniteMagnitude) < ($1.frame?.origin.y ?? -.greatestFiniteMagnitude) })?.el
        return (pick, nil)
    }

    private func hasDistinctCards(_ cands: [(el: AXUIElement, frame: CGRect?)]) -> Bool {
        if cands.count <= 1 { return false }
        let ys = cands.compactMap { $0.frame?.midY }
        if ys.count != cands.count { return true }
        guard let lo = ys.min(), let hi = ys.max() else { return true }
        return (hi - lo) > 44
    }

    private func approvalCardText(around el: AXUIElement) -> String {
        var bestContainer: AXUIElement?
        var anc = axParent(el)
        for _ in 0..<4 {
            guard let cur = anc else { break }
            let role = axString(cur, kAXRoleAttribute)
            if Self.containerBoundaryRoles.contains(role) || containerHasTextInput(in: cur) { break }
            bestContainer = cur
            anc = axParent(cur)
        }
        guard let root = bestContainer else { return "" }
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
                let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty && t != v { parts.append(t) }
                continue
            }
            if role == "AXButton" || role == "AXHeading" || role == "AXGroup" {
                let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                let d = axString(node, kAXDescriptionAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty { parts.append(t) }
                if !d.isEmpty && d != t { parts.append(d) }
            }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(node) {
                queue.append(c)
            }
        }
        return normalize(parts.joined(separator: " "))
    }

    private func findApprovalButtonLabels(in win: AXUIElement) -> [String] {
        let want = Self.allowApprovalExact.union(Self.rejectApprovalExact)
        var out: [String] = []
        var seen: Set<String> = []
        var composerChecked = false
        var composerMinY: CGFloat?
        let getComposerMinY: () -> CGFloat? = {
            if !composerChecked {
                composerChecked = true
                composerMinY = self.findComposer(in: win).flatMap { self.axFrame($0)?.minY }
            }
            return composerMinY
        }
        axWalkBottomFirst(in: win, maxNodes: kApprovalWalkLimit) { el, role in
            guard role == "AXButton", axEnabled(el) else { return true }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            if let label = matchingApprovalLabel(for: el, title: title, desc: desc, want: want), seen.insert(label).inserted {
                out.append(label)
            } else if let label = pairedApprovalStopLabel(for: el, title: title, desc: desc, composerMinY: getComposerMinY()), seen.insert(label).inserted {
                out.append(label)
            }
            return true
        }
        return out
    }

    // Match subagent inline "Stop" only above the composer, outside input containers, beside a same-row Allow/Run button.
    private func pairedApprovalStopLabel(for el: AXUIElement, title: String, desc: String, composerMinY: CGFloat?) -> String? {
        guard let label = matchingApprovalLabel(for: el, title: title, desc: desc, want: Self.stopApprovalExact),
              let stopFrame = axFrame(el) else {
            return nil
        }
        if let compY = composerMinY, stopFrame.maxY > compY + 4 {
            return nil
        }
        var anc = axParent(el)
        for _ in 0..<3 {
            guard let group = anc else { break }
            let gRole = axString(group, kAXRoleAttribute)
            if Self.containerBoundaryRoles.contains(gRole) || containerHasTextInput(in: group) { break }
            if hasSiblingAllowButton(in: group, excluding: el, stopFrame: stopFrame) {
                return label
            }
            anc = axParent(group)
        }
        return nil
    }

    private func containerHasTextInput(in container: AXUIElement) -> Bool {
        var queue = axChildren(container)
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 32 {
            let node = queue[idx]
            idx += 1
            seen += 1
            let role = axString(node, kAXRoleAttribute)
            if role == "AXTextArea" || role == "AXTextField" { return true }
            if Self.walkLeafRoles.contains(role) || Self.containerBoundaryRoles.contains(role) { continue }
            for c in axChildren(node) {
                queue.append(c)
            }
        }
        return false
    }

    private func hasSiblingAllowButton(in container: AXUIElement, excluding target: AXUIElement, stopFrame: CGRect) -> Bool {
        var queue = axChildren(container)
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 24 {
            let node = queue[idx]
            idx += 1
            seen += 1
            if CFEqual(node, target) { continue }
            let role = axString(node, kAXRoleAttribute)
            if role == "AXButton", axEnabled(node) {
                let t = axString(node, kAXTitleAttribute)
                let d = axString(node, kAXDescriptionAttribute)
                if matchingApprovalLabel(for: node, title: t, desc: d, want: Self.pairedStopAllowExact) != nil,
                   let sibFrame = axFrame(node),
                   abs(sibFrame.midY - stopFrame.midY) <= 24 {
                    let hGap = max(0, max(sibFrame.minX - stopFrame.maxX, stopFrame.minX - sibFrame.maxX))
                    if hGap <= 260 { return true }
                }
                continue
            }
            if Self.walkLeafRoles.contains(role) || Self.containerBoundaryRoles.contains(role) { continue }
            for c in axChildren(node) {
                queue.append(c)
            }
        }
        return false
    }

    private func findScrollToBottomButton(in win: AXUIElement) -> AXUIElement? {
        var found: AXUIElement?
        axWalkBottomFirst(in: win, maxNodes: kApprovalWalkLimit) { el, role in
            guard role == "AXButton", axEnabled(el) else { return true }
            let title = axString(el, kAXTitleAttribute)
            if normalize(title).contains("scroll to bottom") {
                found = el
                return false
            }
            let desc = axString(el, kAXDescriptionAttribute)
            if normalize(desc).contains("scroll to bottom") {
                found = el
                return false
            }
            if !title.contains(where: \.isLetter) {
                if normalize(nestedButtonText(in: el)).contains("scroll to bottom") ||
                   normalize(axString(el, kAXHelpAttribute)).contains("scroll to bottom") {
                    found = el
                    return false
                }
            }
            return true
        }
        return found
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
            for c in axChildren(node) {
                queue.append(c)
            }
        }
        return texts.joined(separator: " ")
    }

    private func matchApprovalCandidate(_ raw: String, want: Set<String>) -> String? {
        let full = normalize(raw)
        if full.isEmpty { return nil }
        let words = Set(full.split { !$0.isLetter && !$0.isNumber }.map(String.init))
        if !words.isDisjoint(with: Self.approvalDenyWords) { return nil }
        let cleaned = normalizeApprovalLabel(full)
        if !cleaned.isEmpty && want.contains(cleaned) {
            return raw.trimmingCharacters(in: .whitespacesAndNewlines)
        }
        return nil
    }

    private func matchingApprovalLabel(for el: AXUIElement, title: String, desc: String, want: Set<String>) -> String? {
        if let m = matchApprovalCandidate(title, want: want) { return m }
        if let m = matchApprovalCandidate(desc, want: want) { return m }
        // Only walk nested spans / AXHelp when title has no letters, avoiding extra IPC on normal titled buttons.
        if !title.contains(where: \.isLetter) {
            if let m = matchApprovalCandidate(nestedButtonText(in: el), want: want) { return m }
            if let m = matchApprovalCandidate(axString(el, kAXHelpAttribute), want: want) { return m }
        }
        return nil
    }

    // Strip trailing shortcut hints (e.g. "Run ⌘↵", "Skip ⎋", "Reject ⌘⌫") before exact matching.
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

    // MARK: AX and input primitives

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

    private func cursorWindows(_ appEl: AXUIElement) -> [AXUIElement] {
        var out: [AXUIElement] = []
        if let focused = asAXElement(axAttr(appEl, kAXFocusedWindowAttribute)) {
            out.append(focused)
        }
        for w in asAXElements(axAttr(appEl, kAXWindowsAttribute)) where !out.contains(where: { CFEqual($0, w) }) {
            out.append(w)
        }
        return out
    }

    private func axWalkBottomFirst(in win: AXUIElement, maxNodes: Int, visit: (AXUIElement, String) -> Bool) {
        let areas = findWebAreas(in: win)
        var stack: [AXUIElement] = areas.isEmpty ? [win] : areas
        var seen = 0
        while !stack.isEmpty && seen < maxNodes {
            let el = stack.removeLast()
            seen += 1
            let role = axString(el, kAXRoleAttribute)
            if !visit(el, role) { return }
            if Self.walkLeafRoles.contains(role) { continue }
            // Push children in forward order so removeLast() visits axChildren(el).reversed() depth-first.
            for c in axChildren(el) {
                stack.append(c)
            }
        }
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

    // Missing AXEnabled on custom ARIA buttons means enabled; only an explicit false marks disabled.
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
        // Accept Electron window title format "<chat title> - Cursor" / "<chat title> — Cursor".
        for suffix in [" - cursor", " — cursor", " – cursor"] {
            if n.hasSuffix(suffix) {
                let stripped = String(n.dropLast(suffix.count)).trimmingCharacters(in: .whitespacesAndNewlines)
                if stripped == needle { return true }
            }
        }
        // Only allow prefix match when the UI explicitly truncated the label with an ellipsis.
        let trimmed = cand.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.hasSuffix("…") || trimmed.hasSuffix("...") {
            let stem = normalize(String(trimmed.dropLast(trimmed.hasSuffix("...") ? 3 : 1)))
            if stem.count >= 6 && needle.hasPrefix(stem) { return true }
        }
        return false
    }
}
