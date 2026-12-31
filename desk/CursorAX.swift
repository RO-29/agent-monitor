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
    let screenLocked: Bool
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
    let mode: String?
    let answer: String?
    let action: String?
    let index: Int?
    let reason: String?
    let answers: [String: String]?
    let deliveryMode: String?
    let subagentId: String?
    let subagentName: String?
    let targetTabId: String?
}

private struct GlassConversationPanes: Decodable {
    let tabAgentIds: [String]?
    let activeTabId: String?
}

private struct ComposerHeaderName: Decodable {
    let name: String?
}

private struct GlassPaneSnapshot: Equatable {
    let activeTabID: String
    let tabAgentIds: [String]
    func hasTab(_ tabID: String) -> Bool {
        !tabID.isEmpty && tabAgentIds.contains(tabID)
    }
}

private enum GlassPaneState: Equatable {
    case active(GlassPaneSnapshot)
    case noRow
    case error
}

private enum GlassTabState: Equatable {
    case active(String)
    case noRow
    case error
}

private enum GlassPanesReadResult {
    case found(GlassConversationPanes)
    case noRow
    case error
}

private struct PreservedCursorFocus {
    let appEl: AXUIElement
    let cursorPID: pid_t
    let window: AXUIElement?
    let wasMinimized: Bool
    let wasMain: Bool
    let isGlassWindow: Bool
    let selectedGlassAgent: String?
    let activeGlassTabID: String?
}

private enum ActiveWindowMatch {
    case matched(AXUIElement)
    case wrongGlassTab(AXUIElement, activeTabID: String)
    case glassTabError
    case none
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
    let stopButton: String?
    let resumeButton: String?
    let subagentTrayPill: String?
    let subagentHeaders: [String]
    let webChildren: Int
}

private struct InspectData: Encodable {
    let selectedGlassAgent: String?
    let activeGlassTab: String?
    let glassTabAgentIds: [String]?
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
    private var cursorFocusTouched = false
    private var lastAttemptTrayEl: AXUIElement?
    private let statusLock = NSLock()
    private var focusRestoreGen: UInt64 = 0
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
    var isAppRunning: Bool { cursorApp() != nil }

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

    private func cursorApp() -> NSRunningApplication? {
        let apps = NSRunningApplication.runningApplications(withBundleIdentifier: kCursorBundleID)
            .filter { !$0.isTerminated }
        let regular = apps.filter { $0.activationPolicy == .regular }
        let pool = regular.isEmpty ? apps : regular
        if pool.count <= 1 { return pool.first }
        // Prefer the Cursor instance that currently exposes UI windows over helper/secondary processes.
        if let withWin = pool.first(where: { !cursorWindows(AXUIElementCreateApplication($0.processIdentifier)).isEmpty }) {
            return withWin
        }
        return pool.first(where: { $0.isActive }) ?? pool.first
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
        let locked = desktopInputLocked()
        if trusted, !locked, let app, warmedPID != app.processIdentifier {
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
            screenLocked: locked,
            proto: 2,
            wait: trusted && !locked ? 25 : 3
        )
        req.httpBody = try? JSONEncoder().encode(body)

        let task = session.dataTask(with: req) { [weak self] data, resp, _ in
            guard let self else { return }
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            self.statusLock.lock(); self.lastPollOK = (200..<300).contains(code); self.statusLock.unlock()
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
        cursorFocusTouched = true
        _ = app.activate(options: allWindows ? [.activateAllWindows] : [])
    }

    private func raiseWindow(_ win: AXUIElement) {
        cursorFocusTouched = true
        AXUIElementPerformAction(win, kAXRaiseAction as CFString)
        AXUIElementSetAttributeValue(win, kAXMainAttribute as CFString, kCFBooleanTrue)
    }

    private func restorePreviousApp(_ prevApp: NSRunningApplication, cursorPID: pid_t) {
        guard !prevApp.isTerminated else { return }
        guard NSWorkspace.shared.frontmostApplication?.processIdentifier == cursorPID else { return }
        if prevApp.processIdentifier == ProcessInfo.processInfo.processIdentifier {
            _ = prevApp.activate(options: [])
            DispatchQueue.main.async {
                guard NSWorkspace.shared.frontmostApplication?.processIdentifier == cursorPID else { return }
                if #available(macOS 14.0, *) {
                    NSApp.activate()
                } else {
                    NSApp.activate(ignoringOtherApps: true)
                }
            }
            return
        }
        _ = prevApp.activate(options: [])
    }

    private func bumpFocusRestoreGen() -> UInt64 {
        statusLock.lock(); defer { statusLock.unlock() }
        focusRestoreGen &+= 1
        return focusRestoreGen
    }

    private func currentFocusRestoreGen() -> UInt64 {
        statusLock.lock(); defer { statusLock.unlock() }
        return focusRestoreGen
    }

    @discardableResult
    private func restoreCursorWindow(_ prev: PreservedCursorFocus) -> Bool {
        guard NSWorkspace.shared.frontmostApplication?.processIdentifier == prev.cursorPID else { return false }
        guard let prevWin = prev.window, !prev.wasMinimized else { return false }
        guard cursorWindows(prev.appEl).contains(where: { CFEqual($0, prevWin) }) else { return false }
        let currentWin = asAXElement(axAttr(prev.appEl, kAXFocusedWindowAttribute))
        let focusedChanged = currentWin.map { !CFEqual($0, prevWin) } ?? true
        let mainLost = prev.wasMain && !axBool(prevWin, kAXMainAttribute)
        guard focusedChanged || mainLost else { return false }
        if axBool(prevWin, kAXMinimizedAttribute) {
            AXUIElementSetAttributeValue(prevWin, kAXMinimizedAttribute as CFString, kCFBooleanFalse)
        }
        AXUIElementSetAttributeValue(prevWin, kAXMainAttribute as CFString, kCFBooleanTrue)
        AXUIElementSetAttributeValue(prevWin, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        AXUIElementPerformAction(prevWin, kAXRaiseAction as CFString)
        return true
    }

    private func restoreCursorGlassView(_ prev: PreservedCursorFocus) {
        guard prev.isGlassWindow, let prevWin = prev.window, !prev.wasMinimized else { return }
        guard NSWorkspace.shared.frontmostApplication?.processIdentifier == prev.cursorPID else { return }
        guard cursorWindows(prev.appEl).contains(where: { CFEqual($0, prevWin) }) else { return }
        guard let prevAgent = prev.selectedGlassAgent, !prevAgent.isEmpty else { return }
        let curAgent = selectedGlassAgentID()

        if curAgent == prevAgent {
            guard let prevTab = prev.activeGlassTabID, !prevTab.isEmpty else { return }
            let curTab: String?
            switch activeGlassTabID(forParent: prevAgent) {
            case .active(let id): curTab = id
            case .noRow: curTab = prevAgent
            case .error: curTab = nil
            }
            guard let curTab, curTab != prevTab else { return }
            Thread.sleep(forTimeInterval: 0.06)
            guard NSWorkspace.shared.frontmostApplication?.processIdentifier == prev.cursorPID else { return }
            _ = restoreGlassTabQuietly(in: prevWin, parentID: prevAgent, targetTabID: prevTab)
            return
        }

        // Same Glass window switched chats; restore via sidebar click only (never a deeplink).
        guard let curAgent, !curAgent.isEmpty else { return }
        guard let prevTitle = composerTitle(forID: prevAgent), !prevTitle.isEmpty else { return }
        Thread.sleep(forTimeInterval: 0.06)
        guard NSWorkspace.shared.frontmostApplication?.processIdentifier == prev.cursorPID else { return }
        guard clickSidebarMatch(in: prevWin, needle: normalize(prevTitle), sidebarOnly: true) else { return }
        if let prevTab = prev.activeGlassTabID, !prevTab.isEmpty {
            for _ in 0..<5 {
                if selectedGlassAgentID() == prevAgent { break }
                Thread.sleep(forTimeInterval: 0.08)
            }
            guard selectedGlassAgentID() == prevAgent else { return }
            let afterState = activeGlassTabID(forParent: prevAgent)
            let alreadyOnPrevTab = (afterState == .active(prevTab)) || (afterState == .noRow && prevTab == prevAgent)
            if !alreadyOnPrevTab && afterState != .error {
                _ = restoreGlassTabQuietly(in: prevWin, parentID: prevAgent, targetTabID: prevTab)
            }
        }
    }

    // Restores the previous app or Cursor window/tab when background ops or deeplinks steal focus.
    private func withPreservedFocus<T>(cursorApp: NSRunningApplication, restoreFocus: Bool, _ body: () -> T) -> T {
        let gen = bumpFocusRestoreGen()
        guard restoreFocus else { return body() }
        let cursorPID = cursorApp.processIdentifier
        let current = NSWorkspace.shared.frontmostApplication
        let prevApp: NSRunningApplication? = {
            guard let current, !current.isTerminated, current.processIdentifier != cursorPID else { return nil }
            return current
        }()
        let prevCursorFocus: PreservedCursorFocus? = {
            guard let current, !current.isTerminated, current.processIdentifier == cursorPID else { return nil }
            let appEl = AXUIElementCreateApplication(cursorPID)
            let focusedWin = asAXElement(axAttr(appEl, kAXFocusedWindowAttribute))
                ?? asAXElement(axAttr(appEl, kAXMainWindowAttribute))
            let wasMinimized = focusedWin.map { axBool($0, kAXMinimizedAttribute) } ?? false
            let wasMain = focusedWin.map { axBool($0, kAXMainAttribute) } ?? false
            let glassWin = focusedWin.map { isGlassWindow($0) } ?? false
            let selAgent = selectedGlassAgentID()
            let activeTab: String? = selAgent.flatMap { parent -> String? in
                switch activeGlassTabID(forParent: parent) {
                case .active(let tabID): return tabID
                case .noRow: return parent
                case .error: return nil
                }
            }
            return PreservedCursorFocus(
                appEl: appEl,
                cursorPID: cursorPID,
                window: focusedWin,
                wasMinimized: wasMinimized,
                wasMain: wasMain,
                isGlassWindow: glassWin,
                selectedGlassAgent: selAgent,
                activeGlassTabID: activeTab
            )
        }()
        let hadTouched = cursorFocusTouched
        cursorFocusTouched = false
        defer {
            let touched = cursorFocusTouched
            cursorFocusTouched = hadTouched || touched
            if let prevApp, !prevApp.isTerminated {
                let isCursorFront = NSWorkspace.shared.frontmostApplication?.processIdentifier == cursorPID
                if isCursorFront {
                    restorePreviousApp(prevApp, cursorPID: cursorPID)
                }
                if isCursorFront || touched {
                    DispatchQueue.main.asyncAfter(deadline: .now() + 0.14) { [weak self] in
                        guard let self, self.currentFocusRestoreGen() == gen else { return }
                        self.restorePreviousApp(prevApp, cursorPID: cursorPID)
                    }
                }
            } else if let prevCursorFocus {
                let glassChanged = prevCursorFocus.selectedGlassAgent != nil
                    && selectedGlassAgentID() != prevCursorFocus.selectedGlassAgent
                let windowRestored = restoreCursorWindow(prevCursorFocus)
                restoreCursorGlassView(prevCursorFocus)
                if windowRestored || touched || glassChanged {
                    queue.asyncAfter(deadline: .now() + 0.14) { [weak self] in
                        guard let self, self.currentFocusRestoreGen() == gen else { return }
                        self.restoreCursorWindow(prevCursorFocus)
                    }
                }
            }
        }
        return body()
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
        let startTime = Date()
        let composerID = (op.composerId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let title = (op.title ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let subagentID = (op.subagentId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let subagentName = (op.subagentName ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let rawTargetTab = (op.targetTabId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let expectedTabID = !rawTargetTab.isEmpty ? rawTargetTab : composerID
        let reqMatch: Int32 = (op.requireMatch ?? false) ? 1 : 0
        let finish: (Bool, String?, InspectData?) -> Void = { ok, err, data in
            if !ok || (err != nil && !(err ?? "").isEmpty) {
                let rawMs = Int(Date().timeIntervalSince(startTime) * 1000)
                let ms = Int32(max(0, min(rawMs, Int(Int32.max))))
                let errText = (err?.isEmpty == false) ? err! : "unknown"
                NSLog(
                    "CursorAX op=%@ chat=%@ sub=%@ tab=%@ reqMatch=%d err=%@ ms=%d",
                    op.op,
                    composerID.isEmpty ? "-" : composerID,
                    subagentID.isEmpty ? "-" : subagentID,
                    expectedTabID.isEmpty ? "-" : expectedTabID,
                    reqMatch,
                    errText,
                    ms
                )
            }
            done(ok, err, data)
        }
        queue.async {
            self.lastAttemptTrayEl = nil
            defer { self.lastAttemptTrayEl = nil }
            guard !desktopInputLocked() else {
                finish(false, "Unlock the Mac to use desktop controls.", nil)
                return
            }
            guard AXIsProcessTrusted() else {
                finish(false, "Accessibility permission is disabled for agent-monitor.app", nil)
                return
            }
            guard let app = self.cursorApp() else {
                finish(false, "Cursor desktop is not running", nil)
                return
            }
            let appEl = self.warmChromiumAX(app: app)

            switch op.op {
            case "inspect":
                let info = self.performInspect(appEl: appEl, pid: app.processIdentifier, composerID: composerID, title: title)
                finish(true, nil, info)
            case "open":
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: false) {
                    self.performOpen(
                        app: app, appEl: appEl, composerID: composerID, title: title,
                        expectedTabID: expectedTabID, subagentName: subagentName
                    )
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "send":
                let text = op.text ?? ""
                guard !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                    finish(false, "text required", nil)
                    return
                }
                let deliveryMode = (op.deliveryMode ?? "send").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performSend(
                        app: app, appEl: appEl, composerID: composerID, title: title,
                        expectedTabID: expectedTabID, subagentName: subagentName,
                        text: text, deliveryMode: deliveryMode
                    )
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "accept":
                let rawMode = (op.mode ?? "").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
                let rawAnswer = (op.answer ?? "").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
                let mode: String
                if !rawMode.isEmpty {
                    mode = rawMode
                } else if ["allowlist", "always", "accept_plan", "accept_all"].contains(rawAnswer) {
                    mode = rawAnswer
                } else {
                    mode = "once"
                }
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performApproval(
                        app: app, appEl: appEl, composerID: composerID, title: title,
                        expectedTabID: expectedTabID, subagentID: subagentID, subagentName: subagentName,
                        accept: true, mode: mode, match: op.match ?? [], requireMatch: op.requireMatch ?? false
                    )
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "reject":
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performApproval(
                        app: app, appEl: appEl, composerID: composerID, title: title,
                        expectedTabID: expectedTabID, subagentID: subagentID, subagentName: subagentName,
                        accept: false, mode: "once", match: op.match ?? [], requireMatch: op.requireMatch ?? false
                    )
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "stop":
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performStop(
                        app: app, appEl: appEl, composerID: composerID, title: title,
                        expectedTabID: expectedTabID, subagentName: subagentName
                    )
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "stop-subagent":
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performStopSubagent(app: app, appEl: appEl, composerID: composerID, title: title, subagentName: subagentName)
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "stop-all-subagents":
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performStopAllSubagents(app: app, appEl: appEl, composerID: composerID, title: title)
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "resume":
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performResume(
                        app: app, appEl: appEl, composerID: composerID, title: title,
                        expectedTabID: expectedTabID, subagentName: subagentName
                    )
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "rejectWithReason":
                let reason = (op.reason ?? op.text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performRejectWithReason(
                        app: app, appEl: appEl, composerID: composerID, title: title,
                        expectedTabID: expectedTabID, subagentID: subagentID, subagentName: subagentName,
                        reason: reason, match: op.match ?? [], requireMatch: op.requireMatch ?? false
                    )
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "answerQuestion":
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performAnswerQuestion(
                        app: app, appEl: appEl, composerID: composerID, title: title,
                        expectedTabID: expectedTabID, subagentName: subagentName,
                        answers: op.answers ?? [:], fallbackText: op.text ?? ""
                    )
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            case "queueAction":
                let action = (op.action ?? "").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
                let err = self.withPreservedFocus(cursorApp: app, restoreFocus: true) {
                    self.performQueueAction(
                        app: app, appEl: appEl, composerID: composerID, title: title,
                        expectedTabID: expectedTabID, subagentName: subagentName,
                        action: action, index: op.index ?? 0, text: op.text ?? "", match: op.match ?? []
                    )
                }
                if let err {
                    finish(false, err, nil)
                } else {
                    finish(true, nil, nil)
                }
            default:
                finish(false, "unknown Cursor bridge op: \(op.op)", nil)
            }
        }
    }

    // MARK: Operations

    private func performInspect(appEl: AXUIElement, pid: pid_t, composerID: String, title: String) -> InspectData {
        let selected = selectedGlassAgentID()
        let paneSnap: GlassPaneSnapshot? = selected.flatMap { parent -> GlassPaneSnapshot? in
            if case .active(let snap) = glassPaneState(forParent: parent) { return snap }
            return nil
        }
        let activeTab = paneSnap?.activeTabID
        let tabAgentIds = paneSnap?.tabAgentIds
        let wins = ensureWebTreesLoaded(appEl: appEl)
        let needle = normalize(title)
        var rows: [InspectWindow] = []
        var matched = !composerID.isEmpty && selected == composerID
        for w in wins {
            let wt = axString(w, kAXTitleAttribute)
            let comp = findComposer(in: w)
            let send = findSendButton(in: w, requireEnabled: false)
            let stopBtn = findChatStopButton(in: w, composer: comp).map { buttonDisplayText($0) }
            let resumeBtn = findResumeButton(in: w, composer: comp).map { buttonDisplayText($0) }
            let trayPill = findSubagentTrayPill(in: w, composer: comp).map { trayPillLabelText(for: $0) }
            let subHeaders = findSubagentHeaderLabels(in: w, composer: comp)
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
                approvalButtons: findApprovalButtonLabels(in: w, composer: comp),
                stopButton: stopBtn,
                resumeButton: resumeBtn,
                subagentTrayPill: trayPill,
                subagentHeaders: subHeaders,
                webChildren: webAreaChildCount(w)
            ))
        }
        return InspectData(
            selectedGlassAgent: selected,
            activeGlassTab: activeTab,
            glassTabAgentIds: tabAgentIds,
            cursorPid: pid,
            windows: rows,
            matchedChat: matched
        )
    }

    private func performSend(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentName: String = "",
        text: String,
        deliveryMode: String = "send"
    ) -> String? {
        let (win, err) = resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: expectedTabID, subagentName: subagentName, requireExactTab: true
        )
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
                if !readBack.isEmpty && findSendButton(in: win, requireEnabled: true, deliveryMode: deliveryMode) != nil {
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

        if let sendBtn = findSendButton(in: win, requireEnabled: true, deliveryMode: deliveryMode), axPress(sendBtn) {
            return nil
        }
        if axBool(composer, kAXFocusedAttribute) {
            postKey(pid: pid, keyCode: 36, flags: [])
            Thread.sleep(forTimeInterval: 0.06)
            return nil
        }
        // Final attempt: activate and press Return while composer holds focus.
        activateApp(app)
        Thread.sleep(forTimeInterval: 0.08)
        AXUIElementSetAttributeValue(composer, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        postKey(pid: pid, keyCode: 36, flags: [])
        Thread.sleep(forTimeInterval: 0.06)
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

    private func performApproval(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentID: String = "",
        subagentName: String = "",
        accept: Bool,
        mode: String = "once",
        match: [String],
        requireMatch: Bool
    ) -> String? {
        let rawTargetTab = expectedTabID.trimmingCharacters(in: .whitespacesAndNewlines)
        let subID = subagentID.trimmingCharacters(in: .whitespacesAndNewlines)
        let subName = subagentName.trimmingCharacters(in: .whitespacesAndNewlines)
        let subTabID = (!rawTargetTab.isEmpty && rawTargetTab != composerID) ? rawTargetTab : subID
        let isSubagentPrompt = !subTabID.isEmpty || !subName.isEmpty
        let targetTabID = !subTabID.isEmpty ? subTabID : (!rawTargetTab.isEmpty ? rawTargetTab : composerID)
        let hasMatchHints = match.contains { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
        let allowInline = !subName.isEmpty || hasMatchHints
        var didToggleTray = false
        var didClickSubagentRow = false
        lastAttemptTrayEl = nil
        defer { lastAttemptTrayEl = nil }

        let (win, err) = resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: targetTabID, subagentName: subName,
            requireExactTab: true, allowInlineParent: allowInline,
            didToggleTray: &didToggleTray
        )
        guard let win else {
            return err ?? "could not verify active Cursor chat"
        }

        let glassWin = isGlassWindow(win)
        let paneState: GlassPaneState? = (glassWin && !composerID.isEmpty) ? glassPaneState(forParent: composerID) : nil
        if case .error? = paneState {
            return "could not verify active Cursor Glass tab state; try again or respond in Cursor"
        }
        if let ps = paneState, !glassPaneSatisfiesTarget(ps, parentID: composerID, targetTabID: targetTabID, allowInlineParent: allowInline) {
            if case .active(let snap) = ps {
                let targetDesc = isSubagentPrompt ? (subName.isEmpty ? subTabID : "\"\(subName)\"") : "the parent chat"
                return "Cursor is showing another tab (\(snap.activeTabID)) instead of \(targetDesc); switch tabs in Cursor and try again"
            }
            return "could not verify active Cursor Glass tab state; try again or respond in Cursor"
        }

        let hasDedicatedTab: Bool = {
            guard glassWin && !composerID.isEmpty && !subTabID.isEmpty && subTabID != composerID,
                  case .active(let snap)? = paneState else { return false }
            return snap.hasTab(subTabID)
        }()
        var inDedicatedSubagentTab: Bool = {
            guard glassWin && !composerID.isEmpty && !subTabID.isEmpty && subTabID != composerID,
                  case .active(let snap)? = paneState else { return false }
            return snap.activeTabID == subTabID
        }()

        var (btn, findErr) = findApprovalButtonWithSettle(
            in: win, accept: accept, mode: mode, match: match,
            requireMatch: requireMatch, subagentName: subName,
            inDedicatedSubagentTab: inDedicatedSubagentTab,
            didToggleTray: &didToggleTray, settleTimeout: 4.0
        )

        // Scope inline/multitask subagent prompts by clicking the subagent row when not yet matched uniquely.
        func tryInlineSubagentRow(_ retryTimeout: TimeInterval) -> String? {
            guard btn == nil && isSubagentPrompt && !hasDedicatedTab && !subName.isEmpty && !didClickSubagentRow else {
                return nil
            }
            let comp = findComposer(in: win)
            var row = findSubagentTrayRow(in: win, composer: comp, subagentName: subName)
            if row == nil {
                expandSubagentTray(in: win, composer: comp, subagentName: subName, didToggleTray: &didToggleTray)
                row = findSubagentTrayRow(in: win, composer: findComposer(in: win) ?? comp, subagentName: subName)
            }
            guard let row else {
                return nil
            }
            if let prev = lastAttemptTrayEl, isSameOrRelatedElement(row, prev), axOptionalBool(row, "AXExpanded") != false {
                return nil
            }
            guard pressSelfOrAncestor(row) else { return nil }
            didClickSubagentRow = true
            Thread.sleep(forTimeInterval: 0.25)
            if glassWin && !composerID.isEmpty {
                let after = glassPaneState(forParent: composerID)
                if case .error = after {
                    return "could not verify active Cursor Glass tab state; try again or respond in Cursor"
                }
                if !glassPaneSatisfiesTarget(after, parentID: composerID, targetTabID: targetTabID, allowInlineParent: allowInline) {
                    if case .active(let snap) = after {
                        let targetDesc = subName.isEmpty ? subTabID : "\"\(subName)\""
                        return "Cursor is showing another tab (\(snap.activeTabID)) instead of \(targetDesc); switch tabs in Cursor and try again"
                    }
                    return "could not verify active Cursor Glass tab state; try again or respond in Cursor"
                }
                if case .active(let snap) = after, !subTabID.isEmpty && subTabID != composerID {
                    inDedicatedSubagentTab = (snap.activeTabID == subTabID)
                }
            }
            (btn, findErr) = findApprovalButtonWithSettle(
                in: win, accept: accept, mode: mode, match: match,
                requireMatch: requireMatch, subagentName: subName,
                inDedicatedSubagentTab: inDedicatedSubagentTab,
                didToggleTray: &didToggleTray, settleTimeout: retryTimeout
            )
            return nil
        }

        if let tabErr = tryInlineSubagentRow(2.0) {
            return tabErr
        }

        // Wake a cold unfocused window even after ambiguity so virtualized card text and subagent panels materialize.
        if btn == nil && (!app.isActive || !isFocusedWindow(appEl: appEl, win: win)) {
            _ = unminimizeIfNeeded(win)
            app.unhide()
            activateApp(app)
            raiseWindow(win)
            _ = ensureWebTreesLoaded(appEl: appEl)
            Thread.sleep(forTimeInterval: 0.25)
            // Reset tray/row attempt state so the post-wake pass acts on the freshly materialized DOM.
            let trayExpandedUnknown = lastAttemptTrayEl.map { axOptionalBool($0, "AXExpanded") == nil } ?? true
            if trayExpandedUnknown {
                didToggleTray = false
            }
            didClickSubagentRow = false
            lastAttemptTrayEl = nil
            (btn, findErr) = findApprovalButtonWithSettle(
                in: win, accept: accept, mode: mode, match: match,
                requireMatch: requireMatch, subagentName: subName,
                inDedicatedSubagentTab: inDedicatedSubagentTab,
                didToggleTray: &didToggleTray, settleTimeout: 2.0
            )
            if let tabErr = tryInlineSubagentRow(1.6) {
                return tabErr
            }
        }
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
        raiseWindow(win)
        Thread.sleep(forTimeInterval: 0.14)
        let (fresh, retryErr) = findApprovalButton(
            in: win, accept: accept, mode: mode, match: match,
            requireMatch: requireMatch, subagentName: subName,
            inDedicatedSubagentTab: inDedicatedSubagentTab
        )
        guard let fresh else {
            return retryErr ?? "Cursor rejected Accessibility button press"
        }
        if axPress(fresh) {
            return nil
        }
        if app.isActive, isFocusedWindow(appEl: appEl, win: win), let f = axFrame(fresh) {
            clickPoint(CGPoint(x: f.midX, y: f.midY))
            Thread.sleep(forTimeInterval: 0.06)
            return nil
        }
        return "Cursor rejected Accessibility button press"
    }

    private func performOpen(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentName: String = ""
    ) -> String? {
        app.unhide()
        activateApp(app)
        let wins = recoverCursorWindows(app: app, appEl: appEl, composerID: composerID)
        let hasGlass = wins.contains(where: { isGlassWindow($0) })
        let currentSel = (composerID.isEmpty || !hasGlass) ? nil : selectedGlassAgentID()
        var opened = false
        if !composerID.isEmpty && hasGlass && currentSel == composerID {
            opened = true
        } else if !title.isEmpty {
            let needle = normalize(title)
            // Treat Glass selectedAgent mismatch as authoritative for Glass windows only, never Classic IDE windows.
            let knownGlassMismatch = !composerID.isEmpty && hasGlass && currentSel != nil && currentSel != composerID
            if wins.contains(where: { (!isGlassWindow($0) || !knownGlassMismatch) && windowShowsChat($0, needle: needle) }) {
                opened = true
            }
        }
        if !opened && !composerID.isEmpty && hasGlass && openGlassAgentDeeplink(composerID, activates: true) {
            for _ in 0..<16 {
                Thread.sleep(forTimeInterval: 0.15)
                if selectedGlassAgentID() == composerID {
                    opened = true
                    break
                }
            }
        }
        if !opened {
            if !title.isEmpty {
                let needle = normalize(title)
                let clicked = selectChat(appEl: appEl, title: title)
                var verified = false
                if clicked {
                    for _ in 0..<6 {
                        Thread.sleep(forTimeInterval: 0.12)
                        let freshWins = cursorWindows(appEl)
                        let freshHasGlass = freshWins.contains(where: { isGlassWindow($0) })
                        let afterSel = (!composerID.isEmpty && freshHasGlass) ? selectedGlassAgentID() : nil
                        if !composerID.isEmpty && freshHasGlass && afterSel == composerID {
                            verified = true
                            break
                        }
                        if freshWins.contains(where: { !isGlassWindow($0) && windowShowsChat($0, needle: needle) }) {
                            verified = true
                            break
                        }
                        if afterSel == nil && freshWins.contains(where: { windowShowsChat($0, needle: needle) }) {
                            verified = true
                            break
                        }
                    }
                }
                if !verified {
                    return "could not select Cursor chat \"\(title)\""
                }
            } else if !composerID.isEmpty && hasGlass && currentSel != nil && currentSel != composerID {
                return "Cursor is showing another chat"
            }
        }
        // Best-effort: switch to the requested conversation tab or open the subagent row in the tray.
        let targetTabID = expectedTabID.isEmpty ? composerID : expectedTabID
        let subName = subagentName.trimmingCharacters(in: .whitespacesAndNewlines)
        let allowInline = !subName.isEmpty
        var didToggleTray = false
        if hasGlass && !composerID.isEmpty {
            let freshWins = ensureWebTreesLoaded(appEl: appEl)
            if let win = freshWins.first(where: { isGlassWindow($0) }) {
                let paneState = glassPaneState(forParent: composerID)
                let needsSwitch = !targetTabID.isEmpty && paneState != .error
                    && !glassPaneSatisfiesTarget(paneState, parentID: composerID, targetTabID: targetTabID, allowInlineParent: allowInline)
                if needsSwitch {
                    _ = switchGlassTab(
                        in: win, app: app, appEl: appEl,
                        parentID: composerID, targetTabID: targetTabID,
                        parentTitle: title, subagentName: subName,
                        allowInlineParent: allowInline,
                        didToggleTray: &didToggleTray
                    )
                }
                // After returning to parentID for an inline subagent, still expand the tray and open its row.
                let postSwitchState = needsSwitch ? glassPaneState(forParent: composerID) : paneState
                let onParentForInline = (targetTabID == composerID
                    && glassPaneSatisfiesTarget(postSwitchState, parentID: composerID, targetTabID: composerID, allowInlineParent: false))
                    || isInlineSubagentPaneState(postSwitchState, parentID: composerID, targetTabID: targetTabID)
                if !subName.isEmpty && onParentForInline {
                    let comp = findComposer(in: win)
                    var row = findSubagentTrayRow(in: win, composer: comp, subagentName: subName)
                    if row == nil {
                        expandSubagentTray(in: win, composer: comp, subagentName: subName, didToggleTray: &didToggleTray)
                        row = findSubagentTrayRow(in: win, composer: findComposer(in: win) ?? comp, subagentName: subName)
                    }
                    if let row {
                        _ = pressSelfOrAncestor(row)
                    }
                }
            }
        } else if !subName.isEmpty {
            let (win, _) = resolveChatWindow(app: app, appEl: appEl, composerID: composerID, title: title, requireExactTab: false)
            if let win {
                let comp = findComposer(in: win)
                var row = findSubagentTrayRow(in: win, composer: comp, subagentName: subName)
                if row == nil {
                    expandSubagentTray(in: win, composer: comp, subagentName: subName, didToggleTray: &didToggleTray)
                    row = findSubagentTrayRow(in: win, composer: findComposer(in: win) ?? comp, subagentName: subName)
                }
                if let row {
                    _ = pressSelfOrAncestor(row)
                }
            }
        }
        return nil
    }

    private func pressWithRaiseFallback(_ el: AXUIElement, app: NSRunningApplication, appEl: AXUIElement, win: AXUIElement, refind: () -> AXUIElement?) -> Bool {
        if axPress(el) { return true }
        activateApp(app)
        raiseWindow(win)
        Thread.sleep(forTimeInterval: 0.14)
        let target = refind() ?? el
        if axPress(target) { return true }
        if app.isActive, isFocusedWindow(appEl: appEl, win: win), let f = axFrame(target) {
            clickPoint(CGPoint(x: f.midX, y: f.midY))
            Thread.sleep(forTimeInterval: 0.06)
            return true
        }
        return false
    }

    private func performStopSubagent(app: NSRunningApplication, appEl: AXUIElement, composerID: String, title: String, subagentName: String) -> String? {
        let subTrim = subagentName.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !subTrim.isEmpty else {
            return "subagent name required to stop Cursor subagent safely"
        }
        let (win, err) = resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: composerID, requireExactTab: true
        )
        guard let win else {
            return err ?? "could not verify active parent Cursor chat"
        }
        let comp = findComposer(in: win)
        var didToggleTray = false
        expandSubagentTray(in: win, composer: comp, subagentName: subTrim, didToggleTray: &didToggleTray)
        var (btn, findErr) = findSubagentStopButton(in: win, composer: comp, subagentName: subTrim)
        if btn == nil && findErr == nil {
            activateApp(app)
            raiseWindow(win)
            Thread.sleep(forTimeInterval: 0.14)
            expandSubagentTray(in: win, composer: comp, subagentName: subTrim, didToggleTray: &didToggleTray)
            (btn, findErr) = findSubagentStopButton(in: win, composer: comp, subagentName: subTrim)
        }
        guard let stopBtn = btn else {
            return findErr ?? "could not find Stop button for subagent \"\(subTrim)\" in Cursor"
        }
        // Never fall back to Cmd+Shift+Backspace here, because that stops the parent chat.
        guard pressWithRaiseFallback(stopBtn, app: app, appEl: appEl, win: win, refind: {
            self.findSubagentStopButton(in: win, composer: self.findComposer(in: win), subagentName: subTrim).0
        }) else {
            return "Cursor rejected Accessibility press on Stop button for subagent \"\(subTrim)\""
        }
        return nil
    }

    private func performStopAllSubagents(app: NSRunningApplication, appEl: AXUIElement, composerID: String, title: String) -> String? {
        let (win, err) = resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: composerID, requireExactTab: true
        )
        guard let win else {
            return err ?? "could not verify active parent Cursor chat"
        }
        let comp = findComposer(in: win)
        var didToggleTray = false
        expandSubagentTray(in: win, composer: comp, didToggleTray: &didToggleTray)
        var stopAllBtn = findStopAllSubagentsButton(in: win, composer: comp)
        if stopAllBtn == nil {
            activateApp(app)
            raiseWindow(win)
            Thread.sleep(forTimeInterval: 0.14)
            expandSubagentTray(in: win, composer: comp, didToggleTray: &didToggleTray)
            stopAllBtn = findStopAllSubagentsButton(in: win, composer: comp)
        }
        guard let headerBtn = stopAllBtn else {
            return "could not find Stop running agents button in Cursor subagent tray"
        }
        guard pressWithRaiseFallback(headerBtn, app: app, appEl: appEl, win: win, refind: {
            self.findStopAllSubagentsButton(in: win, composer: self.findComposer(in: win))
        }) else {
            return "Cursor rejected Accessibility press on Stop running agents button"
        }
        Thread.sleep(forTimeInterval: 0.15)
        var confirmBtn: AXUIElement?
        for _ in 0..<5 {
            confirmBtn = findConfirmStopAllSubagentsButton(in: win, composer: findComposer(in: win))
            if confirmBtn != nil { break }
            Thread.sleep(forTimeInterval: 0.08)
        }
        guard let confirm = confirmBtn else {
            return "could not find Confirm stopping running agents button in Cursor"
        }
        guard pressWithRaiseFallback(confirm, app: app, appEl: appEl, win: win, refind: {
            self.findConfirmStopAllSubagentsButton(in: win, composer: self.findComposer(in: win))
        }) else {
            return "Cursor rejected Accessibility press on Confirm stopping running agents button"
        }
        return nil
    }

    private func performStop(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentName: String = ""
    ) -> String? {
        let (win, err) = resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: expectedTabID, subagentName: subagentName, requireExactTab: true
        )
        guard let win else {
            return err ?? "could not verify active Cursor chat"
        }
        let comp = findComposer(in: win)
        if let stopBtn = findChatStopButton(in: win, composer: comp) {
            if axPress(stopBtn) {
                return nil
            }
            activateApp(app)
            raiseWindow(win)
            Thread.sleep(forTimeInterval: 0.12)
            if let retryBtn = findChatStopButton(in: win, composer: comp) {
                if axPress(retryBtn) {
                    return nil
                }
                if app.isActive, isFocusedWindow(appEl: appEl, win: win), let f = axFrame(retryBtn) {
                    clickPoint(CGPoint(x: f.midX, y: f.midY))
                    Thread.sleep(forTimeInterval: 0.06)
                    return nil
                }
            }
        }
        activateApp(app)
        raiseWindow(win)
        Thread.sleep(forTimeInterval: 0.12)
        guard isFocusedWindow(appEl: appEl, win: win) else {
            return "could not focus Cursor chat window to stop generation"
        }
        postKey(pid: app.processIdentifier, keyCode: 51, flags: [.maskCommand, .maskShift]) // Cmd+Shift+Backspace
        Thread.sleep(forTimeInterval: 0.06)
        return nil
    }

    private func performResume(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentName: String = ""
    ) -> String? {
        let (win, err) = resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: expectedTabID, subagentName: subagentName, requireExactTab: true
        )
        guard let win else {
            return err ?? "could not verify active Cursor chat"
        }
        var btn = findResumeButtonWithSettle(in: win)
        if btn == nil {
            if findChatStopButton(in: win, composer: findComposer(in: win)) != nil {
                return "Cursor chat is already running"
            }
            if !app.isActive || !isFocusedWindow(appEl: appEl, win: win) {
                _ = unminimizeIfNeeded(win)
                app.unhide()
                activateApp(app)
                raiseWindow(win)
                _ = ensureWebTreesLoaded(appEl: appEl)
                Thread.sleep(forTimeInterval: 0.25)
                btn = findResumeButtonWithSettle(in: win)
            }
        }
        guard let btn else {
            if findChatStopButton(in: win, composer: findComposer(in: win)) != nil {
                return "Cursor chat is already running"
            }
            return "no active Resume or Try again button found in Cursor; send a message to continue"
        }
        if axPress(btn) {
            return nil
        }
        activateApp(app)
        raiseWindow(win)
        Thread.sleep(forTimeInterval: 0.14)
        guard let fresh = findResumeButton(in: win, composer: findComposer(in: win)) else {
            return "Cursor rejected Accessibility button press"
        }
        if axPress(fresh) {
            return nil
        }
        if app.isActive, isFocusedWindow(appEl: appEl, win: win), let f = axFrame(fresh) {
            clickPoint(CGPoint(x: f.midX, y: f.midY))
            Thread.sleep(forTimeInterval: 0.06)
            return nil
        }
        return "Cursor rejected Accessibility button press"
    }

    private func performRejectWithReason(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentID: String = "",
        subagentName: String = "",
        reason: String,
        match: [String],
        requireMatch: Bool
    ) -> String? {
        if let err = performApproval(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: expectedTabID, subagentID: subagentID, subagentName: subagentName,
            accept: false, mode: "once", match: match, requireMatch: requireMatch
        ) {
            return err
        }
        guard !reason.isEmpty else { return nil }
        Thread.sleep(forTimeInterval: 0.18)
        let rawTarget = expectedTabID.trimmingCharacters(in: .whitespacesAndNewlines)
        let subID = subagentID.trimmingCharacters(in: .whitespacesAndNewlines)
        let subName = subagentName.trimmingCharacters(in: .whitespacesAndNewlines)
        let sendTargetTabID = (!rawTarget.isEmpty && rawTarget != composerID) ? rawTarget : (!subID.isEmpty ? subID : rawTarget)
        let (win, _) = resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: sendTargetTabID, subagentName: subName, requireExactTab: false
        )
        if let win {
            let sameFocusedWin = asAXElement(axAttr(appEl, kAXFocusedWindowAttribute)).map { CFEqual($0, win) } ?? true
            let mainComp = findComposer(in: win)
            if sameFocusedWin, let focused = asAXElement(axAttr(appEl, kAXFocusedUIElementAttribute)) {
                let role = axString(focused, kAXRoleAttribute)
                let isMain = mainComp.map { CFEqual($0, focused) } ?? false
                let ph = normalize(axString(focused, kAXPlaceholderValueAttribute))
                let isSearch = ph.contains("search") || ph.contains("find") || ph.contains("filter")
                if !isMain && !isSearch && (role == "AXTextField" || role == "AXTextArea") {
                    let pid = app.processIdentifier
                    if axSettable(focused, kAXValueAttribute),
                       AXUIElementSetAttributeValue(focused, kAXValueAttribute as CFString, reason as CFTypeRef) == .success {
                        Thread.sleep(forTimeInterval: 0.08)
                        postKey(pid: pid, keyCode: 36, flags: [])
                        Thread.sleep(forTimeInterval: 0.06)
                        return nil
                    }
                    if pasteIntoComposer(app: app, pid: pid, composer: focused, text: reason) {
                        Thread.sleep(forTimeInterval: 0.08)
                        postKey(pid: pid, keyCode: 36, flags: [])
                        Thread.sleep(forTimeInterval: 0.06)
                        return nil
                    }
                }
            }
        }
        // Never send a subagent rejection reason into the parent composer when no dedicated tab exists.
        if !subName.isEmpty && (sendTargetTabID.isEmpty || sendTargetTabID == composerID) {
            return "Cursor subagent \"\(subName)\" has no dedicated tab for rejection reason; reply in Cursor"
        }
        return performSend(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: sendTargetTabID, subagentName: subName,
            text: reason, deliveryMode: "send"
        )
    }

    private func performAnswerQuestion(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentName: String = "",
        answers: [String: String],
        fallbackText: String
    ) -> String? {
        let (win, err) = resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: expectedTabID, subagentName: subagentName, requireExactTab: true
        )
        guard let win else {
            return err ?? "could not verify active Cursor chat"
        }
        let comp = findComposer(in: win)
        let compMinY = comp.flatMap { axFrame($0)?.minY }
        var values: [String] = []
        for (_, v) in answers {
            for part in v.split(separator: ",") {
                let t = part.trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty { values.append(t) }
            }
        }
        if values.isEmpty && !fallbackText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            values.append(fallbackText.trimmingCharacters(in: .whitespacesAndNewlines))
        }
        guard !values.isEmpty else {
            return "answers required"
        }
        var pressedAny = false
        var unmatched: [String] = []
        for val in values {
            let needle = normalize(val)
            var hit: AXUIElement?
            axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
                guard (Self.approvalButtonRoles.contains(role) || role == "AXRadioButton" || role == "AXCheckBox" || role == "AXRow"),
                      axEnabled(el) else { return true }
                if let cy = compMinY, let f = axFrame(el), f.maxY > cy + 4 { return true }
                let lbl = normalize(buttonDisplayText(el))
                if lbl == needle || (!needle.isEmpty && lbl.count >= needle.count && lbl.hasPrefix(needle + " ")) {
                    hit = el
                    return false
                }
                return true
            }
            if let hit, pressSelfOrAncestor(hit) {
                pressedAny = true
                Thread.sleep(forTimeInterval: 0.12)
            } else {
                unmatched.append(val)
            }
        }
        if !unmatched.isEmpty {
            let freeText = unmatched.joined(separator: ", ")
            var cardInput: AXUIElement?
            axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
                guard role == "AXTextField" || role == "AXTextArea" else { return true }
                if let c = comp, CFEqual(c, el) { return true }
                if let cy = compMinY, let f = axFrame(el), f.maxY > cy + 4 { return true }
                let ph = normalize(axString(el, kAXPlaceholderValueAttribute))
                if ph.contains("search") || ph.contains("find") || ph.contains("filter") { return true }
                cardInput = el
                return false
            }
            if let inp = cardInput {
                let pid = app.processIdentifier
                AXUIElementSetAttributeValue(inp, kAXFocusedAttribute as CFString, kCFBooleanTrue)
                if axSettable(inp, kAXValueAttribute),
                   AXUIElementSetAttributeValue(inp, kAXValueAttribute as CFString, freeText as CFTypeRef) == .success {
                    pressedAny = true
                } else if pasteIntoComposer(app: app, pid: pid, composer: inp, text: freeText) {
                    pressedAny = true
                }
                Thread.sleep(forTimeInterval: 0.12)
            }
        }
        guard pressedAny else {
            return "could not match question options in Cursor"
        }
        var submitBtn: AXUIElement?
        let submitLabels: Set<String> = ["submit", "submit answers", "send", "continue", "done", "confirm"]
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            if let cy = compMinY, let f = axFrame(el), f.maxY > cy + 4 { return true }
            let lbl = normalizeApprovalLabel(buttonDisplayText(el))
            if submitLabels.contains(lbl) {
                submitBtn = el
                return false
            }
            return true
        }
        if let btn = submitBtn, axPress(btn) {
            return nil
        }
        if let focused = asAXElement(axAttr(appEl, kAXFocusedUIElementAttribute)) {
            let isMain = comp.map { CFEqual($0, focused) } ?? false
            if !isMain {
                postKey(pid: app.processIdentifier, keyCode: 36, flags: [])
                return nil
            }
        }
        return nil
    }

    private func performQueueAction(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentName: String = "",
        action: String,
        index: Int,
        text: String,
        match: [String] = []
    ) -> String? {
        let want: Set<String>
        switch action {
        case "steer":
            want = ["steer", "send now", "interrupt"]
        case "send_now":
            want = ["send now", "send immediately", "steer"]
        case "edit":
            want = ["edit", "edit queued message", "edit message"]
        case "remove":
            want = ["remove", "delete", "discard", "cancel queued", "remove from queue", "remove queued message"]
        case "move_to_new_chat":
            want = ["move to new chat", "new chat", "open in new chat"]
        default:
            return "unknown queue action: \(action)"
        }
        let (win, err) = resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: expectedTabID, subagentName: subagentName, requireExactTab: true
        )
        guard let win else {
            return err ?? "could not verify active Cursor chat"
        }
        let comp = findComposer(in: win)

        // Step 1: expand the collapsed "Queued" pill if the "Queued messages" listbox is not visible.
        var listbox = findQueueListbox(in: win, composer: comp)
        if listbox == nil {
            if let pill = findQueueTrayPill(in: win, composer: comp) {
                _ = pressWithRaiseFallback(pill, app: app, appEl: appEl, win: win, refind: {
                    self.findQueueTrayPill(in: win, composer: self.findComposer(in: win))
                })
                Thread.sleep(forTimeInterval: 0.22)
                listbox = findQueueListbox(in: win, composer: findComposer(in: win))
            }
        }
        if listbox == nil {
            // Raise once in case Cursor hid the popover while unfocused, then retry pill + listbox.
            activateApp(app)
            raiseWindow(win)
            Thread.sleep(forTimeInterval: 0.14)
            listbox = findQueueListbox(in: win, composer: findComposer(in: win))
            if listbox == nil, let pill = findQueueTrayPill(in: win, composer: findComposer(in: win)) {
                _ = axPress(pill)
                Thread.sleep(forTimeInterval: 0.22)
                listbox = findQueueListbox(in: win, composer: findComposer(in: win))
            }
        }
        guard let qList = listbox else {
            return "no Queued messages tray found in Cursor"
        }

        // Step 2: locate the target queue row (match text first, falling back to index) and focus/select it.
        let rows = findQueueRows(in: qList, composer: comp)
        guard !rows.isEmpty else {
            return "no queued message rows found in Cursor queue tray"
        }
        let (pickedRow, pickErr) = selectQueueRow(rows: rows, match: match, index: index)
        guard let targetRow = pickedRow else {
            return pickErr ?? "no queued message row matched index \(index) in Cursor"
        }

        // Focus and select the row so Cursor Glass reveals hover/focus-only row action buttons.
        AXUIElementSetAttributeValue(targetRow, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        AXUIElementSetAttributeValue(targetRow, kAXSelectedAttribute as CFString, kCFBooleanTrue)
        Thread.sleep(forTimeInterval: 0.15)

        // Step 3: search strictly inside the focused row, then inside the queue listbox aligned with targetRow.
        var actionBtn = findQueueActionButton(in: targetRow, want: want)
            ?? findQueueActionButton(in: qList, want: want, alignedTo: targetRow, allowAnyIfSingleRow: rows.count == 1)

        if actionBtn == nil {
            let rowRole = axString(targetRow, kAXRoleAttribute)
            if !Self.approvalButtonRoles.contains(rowRole) && !axBool(targetRow, "AXFocused") && !axBool(targetRow, kAXSelectedAttribute) {
                _ = axPress(targetRow)
                AXUIElementSetAttributeValue(targetRow, kAXFocusedAttribute as CFString, kCFBooleanTrue)
                AXUIElementSetAttributeValue(targetRow, kAXSelectedAttribute as CFString, kCFBooleanTrue)
                Thread.sleep(forTimeInterval: 0.15)
                actionBtn = findQueueActionButton(in: targetRow, want: want)
                    ?? findQueueActionButton(in: qList, want: want, alignedTo: targetRow, allowAnyIfSingleRow: rows.count == 1)
            }
        }

        if let btn = actionBtn {
            guard pressWithRaiseFallback(btn, app: app, appEl: appEl, win: win, refind: {
                let freshList = self.findQueueListbox(in: win, composer: self.findComposer(in: win)) ?? qList
                let freshRows = self.findQueueRows(in: freshList, composer: self.findComposer(in: win))
                let freshRow = self.selectQueueRow(rows: freshRows, match: match, index: index).0 ?? targetRow
                return self.findQueueActionButton(in: freshRow, want: want)
                    ?? self.findQueueActionButton(in: freshList, want: want, alignedTo: freshRow, allowAnyIfSingleRow: freshRows.count == 1)
            }) else {
                return "Cursor rejected queue action \(action)"
            }
        } else if action == "remove" {
            // Step 4: activate Cursor, verify focus stays strictly on the queue row/listbox (never composer/text), then send Cmd+Backspace.
            activateApp(app)
            raiseWindow(win)
            Thread.sleep(forTimeInterval: 0.12)
            let freshComp = findComposer(in: win)
            guard let freshList = findQueueListbox(in: win, composer: freshComp) else {
                return "Queued messages tray closed before removing item in Cursor"
            }
            let freshRows = findQueueRows(in: freshList, composer: freshComp)
            guard let freshRow = selectQueueRow(rows: freshRows, match: match, index: index).0 else {
                return "could not re-locate queued message row in Cursor"
            }
            AXUIElementSetAttributeValue(freshRow, kAXFocusedAttribute as CFString, kCFBooleanTrue)
            AXUIElementSetAttributeValue(freshRow, kAXSelectedAttribute as CFString, kCFBooleanTrue)
            Thread.sleep(forTimeInterval: 0.15)
            // Re-check for a newly revealed Remove button once Cursor is active.
            if let revealedBtn = findQueueActionButton(in: freshRow, want: want)
                ?? findQueueActionButton(in: freshList, want: want, alignedTo: freshRow, allowAnyIfSingleRow: freshRows.count == 1) {
                guard axPress(revealedBtn) || (app.isActive && isFocusedWindow(appEl: appEl, win: win) && {
                    guard let f = axFrame(revealedBtn) else { return false }
                    clickPoint(CGPoint(x: f.midX, y: f.midY))
                    return true
                }()) else {
                    return "Cursor rejected queue action remove"
                }
            } else {
                guard app.isActive, isFocusedWindow(appEl: appEl, win: win) else {
                    return "could not focus Cursor window to remove queued message"
                }
                guard isSafeQueueShortcutFocus(appEl: appEl, targetRow: freshRow, listbox: freshList, composer: freshComp) else {
                    return "could not focus queued message row safely in Cursor; remove it in Cursor"
                }
                postKey(pid: app.processIdentifier, keyCode: 51, flags: .maskCommand) // Cmd+Backspace
                var removed = false
                for _ in 0..<4 {
                    Thread.sleep(forTimeInterval: 0.08)
                    guard let afterList = findQueueListbox(in: win, composer: findComposer(in: win)) else {
                        removed = true
                        break
                    }
                    let afterRows = findQueueRows(in: afterList, composer: findComposer(in: win))
                    if afterRows.count < freshRows.count {
                        removed = true
                        break
                    }
                }
                if !removed {
                    return "Cursor did not remove queued message via shortcut; remove it in Cursor"
                }
            }
        } else {
            return "no queued message \(action) button found for selected row in Cursor"
        }

        if action == "edit", !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            Thread.sleep(forTimeInterval: 0.16)
            let pid = app.processIdentifier
            let target = asAXElement(axAttr(appEl, kAXFocusedUIElementAttribute)) ?? comp
            guard let inp = target else {
                return "could not find input for editing queued message"
            }
            activateApp(app)
            AXUIElementSetAttributeValue(inp, kAXFocusedAttribute as CFString, kCFBooleanTrue)
            postKey(pid: pid, keyCode: 0, flags: .maskCommand) // Cmd+A
            Thread.sleep(forTimeInterval: 0.06)
            if !pasteIntoComposer(app: app, pid: pid, composer: inp, text: text) {
                return "could not paste edited queued message"
            }
            Thread.sleep(forTimeInterval: 0.10)
            postKey(pid: pid, keyCode: 36, flags: [])
        }
        return nil
    }

    private func findApprovalButtonWithSettle(
        in win: AXUIElement,
        accept: Bool,
        mode: String = "once",
        match: [String],
        requireMatch: Bool,
        subagentName: String = "",
        inDedicatedSubagentTab: Bool = false,
        didToggleTray: inout Bool,
        settleTimeout: TimeInterval = 4.0
    ) -> (AXUIElement?, String?) {
        let comp = findComposer(in: win)
        let first = findApprovalButton(
            in: win, composer: comp, accept: accept, mode: mode, match: match,
            requireMatch: requireMatch, subagentName: subagentName,
            inDedicatedSubagentTab: inDedicatedSubagentTab
        )
        if first.0 != nil {
            return first
        }
        var lastErr = first.1
        let deadline = Date().addingTimeInterval(settleTimeout)

        // When approval cards are already visible, only press the pill if AXExpanded explicitly equals false.
        if pressSubagentTrayPillIfNeeded(
            in: win, composer: comp, subagentName: subagentName,
            didToggleTray: &didToggleTray, requireExplicitCollapsed: first.1 != nil
        ) {
            Thread.sleep(forTimeInterval: 0.25)
            let afterTray = findApprovalButton(
                in: win, composer: comp, accept: accept, mode: mode, match: match,
                requireMatch: requireMatch, subagentName: subagentName,
                inDedicatedSubagentTab: inDedicatedSubagentTab
            )
            if afterTray.0 != nil {
                return afterTray
            }
            if let e = afterTray.1 { lastErr = e }
        }
        // Reveal paginated rows when the expanded Subagent Tray hides older waiting subagents behind "Show more".
        for _ in 0..<2 {
            if Date() >= deadline { break }
            guard let moreBtn = findTrayShowMoreButton(in: win, composer: comp), axPress(moreBtn) else { break }
            Thread.sleep(forTimeInterval: 0.20)
            let afterMore = findApprovalButton(
                in: win, composer: comp, accept: accept, mode: mode, match: match,
                requireMatch: requireMatch, subagentName: subagentName,
                inDedicatedSubagentTab: inDedicatedSubagentTab
            )
            if afterMore.0 != nil {
                return afterMore
            }
            if let e = afterMore.1 { lastErr = e }
        }

        if let scrollBtn = findScrollToBottomButton(in: win, composer: comp), axPress(scrollBtn) {
            Thread.sleep(forTimeInterval: 0.20)
            let afterScroll = findApprovalButton(
                in: win, composer: comp, accept: accept, mode: mode, match: match,
                requireMatch: requireMatch, subagentName: subagentName,
                inDedicatedSubagentTab: inDedicatedSubagentTab
            )
            if afterScroll.0 != nil {
                return afterScroll
            }
            if let e = afterScroll.1 { lastErr = e }
        }
        let maxRetries = lastErr != nil ? 3 : 8
        for _ in 0..<maxRetries {
            if Date() >= deadline { break }
            Thread.sleep(forTimeInterval: 0.20)
            let freshComp = findComposer(in: win) ?? comp
            let retry = findApprovalButton(
                in: win, composer: freshComp, accept: accept, mode: mode, match: match,
                requireMatch: requireMatch, subagentName: subagentName,
                inDedicatedSubagentTab: inDedicatedSubagentTab
            )
            if retry.0 != nil {
                return retry
            }
            if let e = retry.1 { lastErr = e }
        }
        return (nil, lastErr)
    }

    private func isFocusedWindow(appEl: AXUIElement, win: AXUIElement) -> Bool {
        guard let focused = asAXElement(axAttr(appEl, kAXFocusedWindowAttribute)) else { return false }
        return CFEqual(focused, win)
    }

    // MARK: Chat targeting (fail-closed)

    private func unminimizeIfNeeded(_ win: AXUIElement) -> Bool {
        guard axBool(win, kAXMinimizedAttribute) else { return false }
        cursorFocusTouched = true
        AXUIElementSetAttributeValue(win, kAXMinimizedAttribute as CFString, kCFBooleanFalse)
        AXUIElementPerformAction(win, kAXRaiseAction as CFString)
        return true
    }

    private func reopenCursorApp(_ app: NSRunningApplication) -> Bool {
        guard let url = app.bundleURL else { return false }
        cursorFocusTouched = true
        let cfg = NSWorkspace.OpenConfiguration()
        cfg.activates = true
        let sem = DispatchSemaphore(value: 0)
        var ok = false
        NSWorkspace.shared.openApplication(at: url, configuration: cfg) { _, err in
            ok = (err == nil)
            sem.signal()
        }
        _ = sem.wait(timeout: .now() + 2.5)
        return ok
    }

    private func openGlassAgentDeeplink(_ composerID: String, activates: Bool = false) -> Bool {
        guard !composerID.isEmpty else { return false }
        cursorFocusTouched = true
        var comps = URLComponents()
        comps.scheme = "cursor"
        comps.host = "anysphere.cursor-deeplink"
        comps.path = "/agent"
        comps.queryItems = [URLQueryItem(name: "id", value: composerID)]
        guard let url = comps.url else { return false }
        let cfg = NSWorkspace.OpenConfiguration()
        cfg.activates = activates
        let sem = DispatchSemaphore(value: 0)
        var ok = false
        NSWorkspace.shared.open(url, configuration: cfg) { _, err in
            ok = (err == nil)
            sem.signal()
        }
        _ = sem.wait(timeout: .now() + 2.0)
        return ok
    }

    private func recoverCursorWindows(app: NSRunningApplication, appEl: AXUIElement, composerID: String) -> [AXUIElement] {
        var wins = ensureWebTreesLoaded(appEl: appEl)
        if wins.isEmpty {
            // Hidden, minimized, or off-Space Electron windows expose no AXWindows until unhidden/reopened.
            app.unhide()
            activateApp(app, allWindows: true)
            for _ in 0..<6 {
                Thread.sleep(forTimeInterval: 0.25)
                wins = ensureWebTreesLoaded(appEl: appEl)
                if !wins.isEmpty { break }
            }
        }
        if wins.isEmpty {
            let poked = (!composerID.isEmpty && openGlassAgentDeeplink(composerID, activates: true)) || reopenCursorApp(app)
            if poked {
                for _ in 0..<10 {
                    Thread.sleep(forTimeInterval: 0.25)
                    wins = ensureWebTreesLoaded(appEl: appEl)
                    if !wins.isEmpty { break }
                }
            }
        }
        var unminimized = false
        for w in wins where unminimizeIfNeeded(w) {
            unminimized = true
        }
        if unminimized {
            Thread.sleep(forTimeInterval: 0.25)
            wins = ensureWebTreesLoaded(appEl: appEl)
        }
        if !wins.isEmpty && !wins.contains(where: { webAreaChildCount($0) > 0 }) {
            // Cold Electron windows on another Space populate AXWebArea once raised and activated.
            app.unhide()
            activateApp(app, allWindows: true)
            for w in wins where !isAuxiliaryEmptyWindow(w) {
                raiseWindow(w)
            }
            for _ in 0..<4 {
                Thread.sleep(forTimeInterval: 0.25)
                wins = ensureWebTreesLoaded(appEl: appEl)
                if wins.contains(where: { webAreaChildCount($0) > 0 }) { break }
            }
        }
        return wins
    }

    private func settleSwitchedChat(in win: AXUIElement) {
        for _ in 0..<6 {
            if findComposer(in: win) != nil { break }
            Thread.sleep(forTimeInterval: 0.10)
        }
        Thread.sleep(forTimeInterval: 0.15)
    }

    private func resolveChatWindow(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentName: String = "",
        requireExactTab: Bool = true,
        allowInlineParent: Bool = false
    ) -> (AXUIElement?, String?) {
        var didToggleTray = false
        return resolveChatWindow(
            app: app, appEl: appEl, composerID: composerID, title: title,
            expectedTabID: expectedTabID, subagentName: subagentName,
            requireExactTab: requireExactTab, allowInlineParent: allowInlineParent,
            didToggleTray: &didToggleTray
        )
    }

    private func resolveChatWindow(
        app: NSRunningApplication,
        appEl: AXUIElement,
        composerID: String,
        title: String,
        expectedTabID: String = "",
        subagentName: String = "",
        requireExactTab: Bool = true,
        allowInlineParent: Bool = false,
        didToggleTray: inout Bool
    ) -> (AXUIElement?, String?) {
        let targetTabID = expectedTabID.isEmpty ? composerID : expectedTabID
        let needle = normalize(title)

        // Check existing windows purely in background before touching focus, recovery, or deeplinks.
        var wins = ensureWebTreesLoaded(appEl: appEl)
        if !wins.isEmpty {
            switch matchActiveWindow(
                wins: wins, composerID: composerID, needle: needle,
                expectedTabID: targetTabID, allowInlineParent: allowInlineParent
            ) {
            case .matched(let win):
                return (win, nil)
            case .wrongGlassTab(let win, _):
                if !requireExactTab { return (win, nil) }
                return ensureGlassTabMatch(
                    in: win, app: app, appEl: appEl,
                    parentID: composerID, targetTabID: targetTabID,
                    parentTitle: title, subagentName: subagentName,
                    allowInlineParent: allowInlineParent,
                    didToggleTray: &didToggleTray
                )
            case .glassTabError:
                return (nil, "could not verify active Cursor Glass tab state; try again or respond in Cursor")
            case .none:
                break
            }
        }

        let needsRecover = wins.isEmpty
            || !wins.contains(where: { webAreaChildCount($0) > 0 })
            || (!composerID.isEmpty && wins.contains(where: { isGlassWindow($0) && (axBool($0, kAXMinimizedAttribute) || webAreaChildCount($0) == 0) }))
        if needsRecover {
            wins = recoverCursorWindows(app: app, appEl: appEl, composerID: composerID)
            guard !wins.isEmpty else {
                return (nil, "could not find an open Cursor window")
            }
            switch matchActiveWindow(
                wins: wins, composerID: composerID, needle: needle,
                expectedTabID: targetTabID, allowInlineParent: allowInlineParent
            ) {
            case .matched(let win):
                return (win, nil)
            case .wrongGlassTab(let win, _):
                if !requireExactTab { return (win, nil) }
                return ensureGlassTabMatch(
                    in: win, app: app, appEl: appEl,
                    parentID: composerID, targetTabID: targetTabID,
                    parentTitle: title, subagentName: subagentName,
                    allowInlineParent: allowInlineParent,
                    didToggleTray: &didToggleTray
                )
            case .glassTabError:
                return (nil, "could not verify active Cursor Glass tab state; try again or respond in Cursor")
            case .none:
                break
            }
        }

        // Try background AX sidebar switching BEFORE deeplinks so Cursor Glass does not steal focus via open-url.
        if !title.isEmpty && selectChat(appEl: appEl, title: title) {
            for _ in 0..<8 {
                Thread.sleep(forTimeInterval: 0.15)
                let fresh = cursorWindows(appEl)
                switch matchActiveWindow(
                    wins: fresh, composerID: composerID, needle: needle,
                    expectedTabID: targetTabID, allowInlineParent: allowInlineParent
                ) {
                case .matched(let win):
                    settleSwitchedChat(in: win)
                    return (win, nil)
                case .wrongGlassTab(let win, _):
                    settleSwitchedChat(in: win)
                    if !requireExactTab { return (win, nil) }
                    return ensureGlassTabMatch(
                        in: win, app: app, appEl: appEl,
                        parentID: composerID, targetTabID: targetTabID,
                        parentTitle: title, subagentName: subagentName,
                        allowInlineParent: allowInlineParent,
                        didToggleTray: &didToggleTray
                    )
                case .glassTabError:
                    return (nil, "could not verify active Cursor Glass tab state; try again or respond in Cursor")
                case .none:
                    break
                }
            }
        }

        let hasGlass = wins.contains(where: { isGlassWindow($0) })
        // Fall back to Cursor Glass deeplink only when background AX sidebar switching did not match.
        if hasGlass && !composerID.isEmpty {
            for activates in [false, true] {
                if activates {
                    app.unhide()
                    activateApp(app, allWindows: true)
                }
                guard openGlassAgentDeeplink(composerID, activates: activates) else { continue }
                for _ in 0..<12 {
                    Thread.sleep(forTimeInterval: 0.15)
                    let fresh = ensureWebTreesLoaded(appEl: appEl)
                    switch matchActiveWindow(
                        wins: fresh, composerID: composerID, needle: needle,
                        expectedTabID: targetTabID, allowInlineParent: allowInlineParent
                    ) {
                    case .matched(let win):
                        settleSwitchedChat(in: win)
                        return (win, nil)
                    case .wrongGlassTab(let win, _):
                        settleSwitchedChat(in: win)
                        if !requireExactTab { return (win, nil) }
                        return ensureGlassTabMatch(
                            in: win, app: app, appEl: appEl,
                            parentID: composerID, targetTabID: targetTabID,
                            parentTitle: title, subagentName: subagentName,
                            allowInlineParent: allowInlineParent,
                            didToggleTray: &didToggleTray
                        )
                    case .glassTabError:
                        return (nil, "could not verify active Cursor Glass tab state; try again or respond in Cursor")
                    case .none:
                        break
                    }
                }
            }
        }

        if !composerID.isEmpty, hasGlass, let active = selectedGlassAgentID(), !active.isEmpty, active != composerID {
            let label = title.isEmpty ? composerID : "\"\(title)\""
            return (nil, "Cursor is showing another chat; switch to \(label) in Cursor and try again")
        }
        let msg = title.isEmpty
            ? "could not find an open Cursor chat window"
            : "could not verify active Cursor chat \"\(title)\""
        return (nil, msg)
    }

    private func isGlassWindow(_ w: AXUIElement) -> Bool {
        let wt = normalize(axString(w, kAXTitleAttribute))
        return wt == "cursor agents" || wt.contains("cursor agents")
    }

    private func verifyGlassWindowTab(
        _ win: AXUIElement,
        composerID: String,
        expectedTabID: String,
        allowInlineParent: Bool = false
    ) -> ActiveWindowMatch {
        guard !composerID.isEmpty else { return .matched(win) }
        let targetTab = expectedTabID.isEmpty ? composerID : expectedTabID
        let state = glassPaneState(forParent: composerID)
        switch state {
        case .active(let snap):
            if glassPaneSatisfiesTarget(state, parentID: composerID, targetTabID: targetTab, allowInlineParent: allowInlineParent) {
                return .matched(win)
            }
            return .wrongGlassTab(win, activeTabID: snap.activeTabID)
        case .noRow:
            if glassPaneSatisfiesTarget(state, parentID: composerID, targetTabID: targetTab, allowInlineParent: allowInlineParent) {
                return .matched(win)
            }
            return .wrongGlassTab(win, activeTabID: composerID)
        case .error:
            return .glassTabError
        }
    }

    private func matchActiveWindow(
        wins: [AXUIElement],
        composerID: String,
        needle: String,
        expectedTabID: String = "",
        allowInlineParent: Bool = false
    ) -> ActiveWindowMatch {
        let loaded = wins.filter { webAreaChildCount($0) > 0 }
        let pool = loaded.isEmpty ? wins : loaded
        let glassWins = pool.filter { isGlassWindow($0) }
        let classicWins = pool.filter { !isGlassWindow($0) }

        // Only treat cursor/glass.selectedAgent as authoritative for Glass ("Cursor Agents") windows.
        if !composerID.isEmpty && !glassWins.isEmpty {
            if let sel = selectedGlassAgentID(), !sel.isEmpty {
                if sel == composerID {
                    let picked: AXUIElement? = {
                        if glassWins.count == 1 { return glassWins[0] }
                        if !needle.isEmpty {
                            var titleMatch: AXUIElement?
                            for w in glassWins where windowShowsChat(w, needle: needle) {
                                if findComposer(in: w) != nil { return w }
                                if titleMatch == nil { titleMatch = w }
                            }
                            if let titleMatch { return titleMatch }
                        }
                        for w in glassWins where findComposer(in: w) != nil { return w }
                        return glassWins.first
                    }()
                    if let win = picked {
                        return verifyGlassWindowTab(
                            win, composerID: composerID, expectedTabID: expectedTabID,
                            allowInlineParent: allowInlineParent
                        )
                    }
                }
                // Glass is on another chat; still allow an open Classic IDE window matching this chat title.
                if !needle.isEmpty {
                    for w in classicWins where windowShowsChat(w, needle: needle) {
                        return .matched(w)
                    }
                }
                return .none
            }
        }
        if !needle.isEmpty {
            for w in classicWins where windowShowsChat(w, needle: needle) {
                return .matched(w)
            }
            for w in glassWins where windowShowsChat(w, needle: needle) {
                return verifyGlassWindowTab(
                    w, composerID: composerID, expectedTabID: expectedTabID,
                    allowInlineParent: allowInlineParent
                )
            }
            return .none
        }
        if glassWins.isEmpty && classicWins.count == 1 {
            return .matched(classicWins[0])
        }
        if pool.count == 1 {
            return isGlassWindow(pool[0])
                ? verifyGlassWindowTab(
                    pool[0], composerID: composerID, expectedTabID: expectedTabID,
                    allowInlineParent: allowInlineParent
                )
                : .matched(pool[0])
        }
        return .none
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

    private func cursorStateDBPath() -> String {
        (NSHomeDirectory() as NSString)
            .appendingPathComponent("Library/Application Support/Cursor/User/globalStorage/state.vscdb")
    }

    // Authoritative active chat UUID written by Cursor Glass in globalStorage/state.vscdb.
    private func selectedGlassAgentID() -> String? {
        var db: OpaquePointer?
        guard sqlite3_open_v2(cursorStateDBPath(), &db, SQLITE_OPEN_READONLY, nil) == SQLITE_OK, let db else {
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

    private func composerTitle(forID composerID: String) -> String? {
        let trimmed = composerID.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }
        var db: OpaquePointer?
        guard sqlite3_open_v2(cursorStateDBPath(), &db, SQLITE_OPEN_READONLY, nil) == SQLITE_OK, let db else {
            if let db { sqlite3_close(db) }
            return nil
        }
        defer { sqlite3_close(db) }
        sqlite3_busy_timeout(db, 500)
        let sql = "SELECT value FROM composerHeaders WHERE composerId = ?1 LIMIT 1"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK, let stmt else {
            return nil
        }
        defer { sqlite3_finalize(stmt) }
        return trimmed.withCString { cstr -> String? in
            defer {
                sqlite3_reset(stmt)
                sqlite3_clear_bindings(stmt)
            }
            guard sqlite3_bind_text(stmt, 1, cstr, -1, nil) == SQLITE_OK else { return nil }
            guard sqlite3_step(stmt) == SQLITE_ROW, let valPtr = sqlite3_column_text(stmt, 0) else { return nil }
            let raw = String(cString: valPtr)
            guard let data = raw.data(using: .utf8),
                  let hdr = try? JSONDecoder().decode(ComposerHeaderName.self, from: data),
                  let name = hdr.name?.trimmingCharacters(in: .whitespacesAndNewlines),
                  !name.isEmpty else { return nil }
            return name
        }
    }

    private func readGlassConversationPanes(forParent parentID: String) -> GlassPanesReadResult {
        let trimmedParent = parentID.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedParent.isEmpty else { return .error }
        var db: OpaquePointer?
        guard sqlite3_open_v2(cursorStateDBPath(), &db, SQLITE_OPEN_READONLY, nil) == SQLITE_OK, let db else {
            if let db { sqlite3_close(db) }
            return .error
        }
        defer { sqlite3_close(db) }
        sqlite3_busy_timeout(db, 1000)

        let sql = "SELECT value FROM ItemTable WHERE key = ?1 LIMIT 1"
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK, let stmt else {
            return .error
        }
        defer { sqlite3_finalize(stmt) }

        let keys = [
            "glass.agentConversationPanes.\(trimmedParent)",
            "glass.projectConversationPanes.\(trimmedParent)",
        ]
        for key in keys {
            let stepResult: GlassPanesReadResult = key.withCString { cstr -> GlassPanesReadResult in
                sqlite3_reset(stmt)
                sqlite3_clear_bindings(stmt)
                defer {
                    sqlite3_reset(stmt)
                    sqlite3_clear_bindings(stmt)
                }
                guard sqlite3_bind_text(stmt, 1, cstr, -1, nil) == SQLITE_OK else { return .error }
                let rc = sqlite3_step(stmt)
                if rc == SQLITE_DONE { return .noRow }
                guard rc == SQLITE_ROW, let valPtr = sqlite3_column_text(stmt, 0) else { return .error }
                let raw = String(cString: valPtr)
                guard let data = raw.data(using: .utf8),
                      let panes = try? JSONDecoder().decode(GlassConversationPanes.self, from: data) else {
                    return .error
                }
                return .found(panes)
            }
            switch stepResult {
            case .found(let panes):
                return .found(panes)
            case .error:
                return .error
            case .noRow:
                continue
            }
        }
        return .noRow
    }

    // Read both activeTabId and tabAgentIds from globalStorage/state.vscdb to distinguish multi-tab vs multitask inline mode.
    private func glassPaneState(forParent parentID: String) -> GlassPaneState {
        switch readGlassConversationPanes(forParent: parentID) {
        case .found(let panes):
            guard let active = panes.activeTabId?.trimmingCharacters(in: .whitespacesAndNewlines),
                  !active.isEmpty else {
                return .error
            }
            let ids = (panes.tabAgentIds ?? [])
                .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                .filter { !$0.isEmpty }
            return .active(GlassPaneSnapshot(activeTabID: active, tabAgentIds: ids))
        case .noRow:
            return .noRow
        case .error:
            return .error
        }
    }

    private func isInlineSubagentPaneState(_ state: GlassPaneState, parentID: String, targetTabID: String) -> Bool {
        guard !parentID.isEmpty, !targetTabID.isEmpty, targetTabID != parentID else { return false }
        switch state {
        case .active(let snap):
            return !snap.hasTab(targetTabID) && snap.activeTabID == parentID
        case .noRow:
            return true
        case .error:
            return false
        }
    }

    private func glassPaneSatisfiesTarget(
        _ state: GlassPaneState,
        parentID: String,
        targetTabID: String,
        allowInlineParent: Bool = false
    ) -> Bool {
        let target = targetTabID.isEmpty ? parentID : targetTabID
        switch state {
        case .active(let snap):
            if snap.activeTabID == target { return true }
            return allowInlineParent && target != parentID && !snap.hasTab(target) && snap.activeTabID == parentID
        case .noRow:
            return target == parentID || allowInlineParent
        case .error:
            return false
        }
    }

    // Active conversation tab state for a Cursor Glass parent chat in globalStorage/state.vscdb.
    private func activeGlassTabID(forParent parentID: String) -> GlassTabState {
        switch glassPaneState(forParent: parentID) {
        case .active(let snap):
            return .active(snap.activeTabID)
        case .noRow:
            return .noRow
        case .error:
            return .error
        }
    }

    private static let tabBarDenyExact: Set<String> = [
        "close", "close tab", "new tab", "new chat", "new agent", "add tab",
        "sidebar", "toggle sidebar", "settings", "preferences", "search",
        "split", "diff", "changes", "all changes", "files", "terminal",
        "browser", "preview", "open", "share", "copy", "more", "menu",
        "minimize", "maximize", "zoom", "back", "forward", "history",
        "checkpoints", "git", "branch", "commit", "review", "layout", "help",
        "editor", "open in editor"
    ]

    private func isConversationTabRole(_ el: AXUIElement, role: String) -> Bool {
        if role == "AXTab" { return true }
        if axString(el, kAXSubroleAttribute) == "AXTabButton" { return true }
        if normalize(axString(el, "AXRoleDescription")).contains("tab") { return true }
        var p = axParent(el)
        for _ in 0..<2 {
            guard let cur = p else { break }
            let pr = axString(cur, kAXRoleAttribute)
            if pr == "AXTabGroup" || normalize(axString(cur, "AXRoleDescription")).contains("tab") {
                return true
            }
            p = axParent(cur)
        }
        return false
    }

    private func findGlassConversationTabs(in win: AXUIElement) -> [(el: AXUIElement, label: String, frame: CGRect, isTabRole: Bool)] {
        guard let winFrame = axFrame(win) else { return [] }
        let checkSidebar = winFrame.width >= 600
        let compFrame = findComposer(in: win).flatMap { axFrame($0) }
        var tabs: [(el: AXUIElement, label: String, frame: CGRect, isTabRole: Bool)] = []
        axWalk(win, maxNodes: kWalkLimit) { el, role, _, _ in
            guard role == "AXTab" || role == "AXButton" || role == "AXRadioButton", axEnabled(el) else { return true }
            guard let f = axFrame(el), f.width >= 32, f.height >= 16, f.height <= 56 else { return true }
            guard f.minY >= winFrame.minY && f.maxY <= winFrame.minY + 150 else { return true }
            if checkSidebar && (f.minX - winFrame.minX) < 160 { return true }
            if let cf = compFrame, f.minX > cf.maxX + 120 { return true }
            let label = buttonDisplayText(el)
            let norm = normalize(label)
            if norm.isEmpty || norm == "close" || norm.hasPrefix("close ") || norm.hasPrefix("dismiss ")
                || norm == "new tab" || norm == "add tab" {
                return true
            }
            let isTab = isConversationTabRole(el, role: role)
            if !isTab && Self.tabBarDenyExact.contains(norm) { return true }
            tabs.append((el, label, f, isTab))
            return true
        }
        tabs.sort { $0.frame.minX < $1.frame.minX }
        return tabs
    }

    private func waitForGlassTab(parentID: String, targetTabID: String, timeout: TimeInterval = 1.2) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while true {
            let state = glassPaneState(forParent: parentID)
            if case .active(let snap) = state, snap.activeTabID == targetTabID { return true }
            if case .error = state { return false }
            if Date() >= deadline { return false }
            Thread.sleep(forTimeInterval: 0.10)
        }
    }

    private func pickGlassConversationTab(
        from tabs: [(el: AXUIElement, label: String, frame: CGRect, isTabRole: Bool)],
        wantLabel: String,
        isParentTab: Bool,
        parentID: String? = nil,
        targetTabID: String? = nil
    ) -> (el: AXUIElement, label: String, frame: CGRect, isTabRole: Bool)? {
        var picked: (el: AXUIElement, label: String, frame: CGRect, isTabRole: Bool)?
        if !wantLabel.isEmpty {
            var bestScore = 0
            for tab in tabs {
                let normTab = normalize(tab.label)
                var score = 0
                if normTab == wantLabel {
                    score = 1000
                } else if matchesTitle(tab.label, needle: wantLabel) {
                    score = 800
                } else {
                    let strict = matchSubagentTextStrict(tab.label, needle: wantLabel)
                    if strict > 0 {
                        score = strict
                    } else if wantLabel.count >= 6 && normTab.count >= 6
                        && (wantLabel.hasPrefix(normTab) || normTab.hasPrefix(wantLabel)) {
                        score = 400
                    }
                }
                if score > 0 && tab.isTabRole { score += 100 }
                if score > bestScore {
                    bestScore = score
                    picked = tab
                }
            }
        }
        let roleTabs = tabs.filter(\.isTabRole)
        if picked == nil,
           let parentID, let targetTabID,
           case .found(let panes) = readGlassConversationPanes(forParent: parentID),
           let ids = panes.tabAgentIds,
           let idx = ids.firstIndex(of: targetTabID),
           roleTabs.count == ids.count,
           idx < roleTabs.count {
            picked = roleTabs[idx]
        }
        // Parent conversation is always the first entry in tabAgentIds, so fall back to the leftmost tab.
        if picked == nil && isParentTab {
            if let firstRole = roleTabs.first {
                picked = firstRole
            } else if tabs.count >= 2 {
                var bestRow: [(el: AXUIElement, label: String, frame: CGRect, isTabRole: Bool)] = []
                for anchor in tabs {
                    let row = tabs.filter { abs($0.frame.midY - anchor.frame.midY) <= 10 }
                    if row.count > bestRow.count { bestRow = row }
                }
                if bestRow.count >= 2 {
                    picked = bestRow.min(by: { $0.frame.minX < $1.frame.minX })
                }
            }
        }
        return picked
    }

    @discardableResult
    private func restoreGlassTabQuietly(in win: AXUIElement, parentID: String, targetTabID: String) -> Bool {
        let tabs = findGlassConversationTabs(in: win)
        guard !tabs.isEmpty else { return false }
        let wantLabel = normalize(composerTitle(forID: targetTabID) ?? "")
        guard let target = pickGlassConversationTab(
            from: tabs,
            wantLabel: wantLabel,
            isParentTab: targetTabID == parentID,
            parentID: parentID,
            targetTabID: targetTabID
        ) else { return false }
        guard pressSelfOrAncestor(target.el) else { return false }
        return waitForGlassTab(parentID: parentID, targetTabID: targetTabID, timeout: 0.5)
    }

    private func clickGlassTabBar(
        in win: AXUIElement,
        app: NSRunningApplication,
        appEl: AXUIElement,
        parentID: String,
        targetTabID: String,
        wantLabel: String,
        isParentTab: Bool
    ) -> Bool {
        let tabs = findGlassConversationTabs(in: win)
        guard !tabs.isEmpty else { return false }
        guard let target = pickGlassConversationTab(
            from: tabs,
            wantLabel: wantLabel,
            isParentTab: isParentTab,
            parentID: parentID,
            targetTabID: targetTabID
        ) else {
            return false
        }
        if pressSelfOrAncestor(target.el) {
            if waitForGlassTab(parentID: parentID, targetTabID: targetTabID, timeout: 1.2) { return true }
        } else if pressWithRaiseFallback(target.el, app: app, appEl: appEl, win: win, refind: { target.el }) {
            if waitForGlassTab(parentID: parentID, targetTabID: targetTabID, timeout: 1.2) { return true }
        }
        return false
    }

    private func switchGlassTab(
        in win: AXUIElement,
        app: NSRunningApplication,
        appEl: AXUIElement,
        parentID: String,
        targetTabID: String,
        parentTitle: String,
        subagentName: String,
        allowInlineParent: Bool = false,
        didToggleTray: inout Bool
    ) -> Bool {
        let initial = glassPaneState(forParent: parentID)
        switch initial {
        case .error:
            return false
        case .noRow:
            if glassPaneSatisfiesTarget(initial, parentID: parentID, targetTabID: targetTabID, allowInlineParent: allowInlineParent) {
                return true
            }
        case .active(let snap):
            if snap.activeTabID == targetTabID {
                return true
            }
            // Only accept or return to parentID for an inline subagent when explicitly allowed.
            if targetTabID != parentID && !snap.hasTab(targetTabID) {
                if !allowInlineParent {
                    break
                }
                if snap.activeTabID == parentID {
                    return true
                }
                return switchGlassTab(
                    in: win, app: app, appEl: appEl,
                    parentID: parentID, targetTabID: parentID,
                    parentTitle: parentTitle, subagentName: "",
                    allowInlineParent: false,
                    didToggleTray: &didToggleTray
                )
            }
        }
        let isParentTab = (targetTabID == parentID)
        let wantLabel = normalize(isParentTab ? parentTitle : subagentName)

        if clickGlassTabBar(
            in: win, app: app, appEl: appEl,
            parentID: parentID, targetTabID: targetTabID,
            wantLabel: wantLabel, isParentTab: isParentTab
        ) {
            return true
        }

        // For a dedicated subagent tab not matched in the tab bar, expand the tray once and click its row.
        if !isParentTab && !subagentName.isEmpty {
            switch glassPaneState(forParent: parentID) {
            case .active(let snap) where snap.activeTabID != parentID:
                _ = clickGlassTabBar(
                    in: win, app: app, appEl: appEl,
                    parentID: parentID, targetTabID: parentID,
                    wantLabel: normalize(parentTitle), isParentTab: true
                )
                Thread.sleep(forTimeInterval: 0.15)
            case .error:
                return false
            case .active, .noRow:
                break
            }
            let preTrayState = glassPaneState(forParent: parentID)
            if glassPaneSatisfiesTarget(preTrayState, parentID: parentID, targetTabID: parentID, allowInlineParent: false) {
                let comp = findComposer(in: win)
                var row = findSubagentTrayRow(in: win, composer: comp, subagentName: subagentName)
                if row == nil {
                    expandSubagentTray(in: win, composer: comp, subagentName: subagentName, didToggleTray: &didToggleTray)
                    row = findSubagentTrayRow(in: win, composer: findComposer(in: win) ?? comp, subagentName: subagentName)
                }
                if let row {
                    if pressSelfOrAncestor(row) && waitForGlassTab(parentID: parentID, targetTabID: targetTabID, timeout: 1.2) {
                        return true
                    }
                    if pressWithRaiseFallback(row, app: app, appEl: appEl, win: win, refind: {
                        self.findSubagentTrayRow(in: win, composer: self.findComposer(in: win), subagentName: subagentName)
                    }) && waitForGlassTab(parentID: parentID, targetTabID: targetTabID, timeout: 1.2) {
                        return true
                    }
                }
            }
        }

        // Wake a cold unfocused window once if tab bar nodes had not materialized yet.
        if (!wantLabel.isEmpty || isParentTab || initial != .noRow) && (!app.isActive || !isFocusedWindow(appEl: appEl, win: win)) {
            _ = unminimizeIfNeeded(win)
            app.unhide()
            activateApp(app)
            raiseWindow(win)
            _ = ensureWebTreesLoaded(appEl: appEl)
            Thread.sleep(forTimeInterval: 0.20)
            let trayExpandedUnknown = lastAttemptTrayEl.map { axOptionalBool($0, "AXExpanded") == nil } ?? true
            if trayExpandedUnknown {
                didToggleTray = false
            }
            lastAttemptTrayEl = nil
            if clickGlassTabBar(
                in: win, app: app, appEl: appEl,
                parentID: parentID, targetTabID: targetTabID,
                wantLabel: wantLabel, isParentTab: isParentTab
            ) {
                return true
            }
            if !isParentTab && !subagentName.isEmpty {
                let wakeTrayState = glassPaneState(forParent: parentID)
                if glassPaneSatisfiesTarget(wakeTrayState, parentID: parentID, targetTabID: parentID, allowInlineParent: false) {
                    let comp = findComposer(in: win)
                    var row = findSubagentTrayRow(in: win, composer: comp, subagentName: subagentName)
                    if row == nil {
                        expandSubagentTray(in: win, composer: comp, subagentName: subagentName, didToggleTray: &didToggleTray)
                        row = findSubagentTrayRow(in: win, composer: findComposer(in: win) ?? comp, subagentName: subagentName)
                    }
                    if let row,
                       pressSelfOrAncestor(row),
                       waitForGlassTab(parentID: parentID, targetTabID: targetTabID, timeout: 1.2) {
                        return true
                    }
                }
            }
        }

        return glassPaneSatisfiesTarget(
            glassPaneState(forParent: parentID),
            parentID: parentID, targetTabID: targetTabID,
            allowInlineParent: allowInlineParent
        )
    }

    private func ensureGlassTabMatch(
        in win: AXUIElement,
        app: NSRunningApplication,
        appEl: AXUIElement,
        parentID: String,
        targetTabID: String,
        parentTitle: String,
        subagentName: String,
        allowInlineParent: Bool = false,
        didToggleTray: inout Bool
    ) -> (AXUIElement?, String?) {
        if switchGlassTab(
            in: win, app: app, appEl: appEl,
            parentID: parentID, targetTabID: targetTabID,
            parentTitle: parentTitle, subagentName: subagentName,
            allowInlineParent: allowInlineParent,
            didToggleTray: &didToggleTray
        ) {
            let after = glassPaneState(forParent: parentID)
            if glassPaneSatisfiesTarget(after, parentID: parentID, targetTabID: targetTabID, allowInlineParent: allowInlineParent) {
                settleSwitchedChat(in: win)
                return (win, nil)
            }
        }
        let targetDesc: String
        if targetTabID == parentID {
            targetDesc = parentTitle.isEmpty ? "the parent chat tab" : "parent tab \"\(parentTitle)\""
        } else {
            targetDesc = subagentName.isEmpty ? "subagent tab \(targetTabID)" : "subagent tab \"\(subagentName)\""
        }
        let finalState = glassPaneState(forParent: parentID)
        switch finalState {
        case .active(let snap):
            if glassPaneSatisfiesTarget(finalState, parentID: parentID, targetTabID: targetTabID, allowInlineParent: allowInlineParent) {
                settleSwitchedChat(in: win)
                return (win, nil)
            }
            return (nil, "Cursor is showing a different tab (\(snap.activeTabID)) instead of \(targetDesc); switch tabs in Cursor and try again")
        case .noRow:
            if glassPaneSatisfiesTarget(finalState, parentID: parentID, targetTabID: targetTabID, allowInlineParent: allowInlineParent) {
                return (win, nil)
            }
            return (nil, "Cursor has no dedicated tab open for \(targetDesc); open it in Cursor and try again")
        case .error:
            return (nil, "could not verify active Cursor Glass tab for \(targetDesc); switch tabs in Cursor and try again")
        }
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

    private func clickSidebarMatch(in win: AXUIElement, needle: String, sidebarOnly: Bool = false) -> Bool {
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
                } else if inSidebar && needle.count >= 6 && n.hasPrefix(needle + " ") {
                    if sideFuzzy == nil || needle.count > sideFuzzy!.score { sideFuzzy = (el, needle.count) }
                }
            }
            return true
        }
        let fallback = sidebarOnly ? nil : (otherExact ?? otherFuzzy?.el)
        guard let target = sideExact ?? sideFuzzy?.el ?? fallback else { return false }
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

    private func findSendButton(in win: AXUIElement, requireEnabled: Bool, deliveryMode: String = "send") -> AXUIElement? {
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
            if deliveryMode == "steer" && (label == "steer" || label == "send now" || label.contains("interrupt & send") || label.contains("steer")) {
                score = 50
            } else if deliveryMode == "queue" && (label == "queue" || label == "queue message" || label.contains("add to queue")) {
                score = 50
            } else if label == "send" || label == "submit" || label == "send message" {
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

    // Find the active chat's generation Stop button near the composer, never a sidebar, terminal, or approval-card Stop.
    private func findChatStopButton(in win: AXUIElement, composer: AXUIElement?) -> AXUIElement? {
        let comp = composer ?? findComposer(in: win)
        let compFrame = comp.flatMap { axFrame($0) }
        let compMinY = compFrame?.minY
        let winX = axFrame(win)?.origin.x ?? 0
        let stopLabels: Set<String> = ["stop", "stop generating", "stop generation", "cancel generation"]
        var best: AXUIElement?
        var bestScore = -1
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard role == "AXButton", axEnabled(el) else { return true }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            if pairedApprovalStopLabel(for: el, title: title, desc: desc, composerMinY: compMinY) != nil {
                return true
            }
            let candidates = [title, desc, axString(el, kAXHelpAttribute), title.contains(where: \.isLetter) ? "" : nestedButtonText(in: el)]
            var matched = false
            for c in candidates where !c.isEmpty {
                let cleaned = normalizeApprovalLabel(c)
                if stopLabels.contains(cleaned) {
                    matched = true
                    break
                }
            }
            guard matched, let f = axFrame(el) else { return true }
            if (f.origin.x - winX) < 160 { return true }
            var score = 10
            if let cf = compFrame {
                guard f.midY >= cf.minY - 90 && f.midY <= cf.maxY + 90 else { return true }
                score += 40
                if abs(f.midY - cf.midY) <= 40 {
                    score += 20
                }
            }
            if score > bestScore {
                bestScore = score
                best = el
            }
            return true
        }
        return best
    }

    private static let resumeButtonExact: Set<String> = [
        "resume", "try again", "retry", "resume chat", "resume generation"
    ]
    private static let resumeCardCueTerms: [String] = [
        "stopped retrying", "copy id", "request id", "connection", "interrupted",
        "saved state", "retry", "try again", "failed", "error", "could not", "couldn t", "timed out", "timeout"
    ]
    private static let resumeCardDenyTerms: [String] = [
        "publish", "slack", "billing", "upgrade", "sign in", "log in", "hard limit", "mcp server", "recording"
    ]
    private static let resumeBoundaryRoles: Set<String> = [
        "AXWebArea", "AXWindow", "AXScrollArea", "AXApplication", "AXToolbar", "AXTabGroup", "AXSplitGroup", "AXList"
    ]

    private func findResumeButtonWithSettle(in win: AXUIElement) -> AXUIElement? {
        let comp = findComposer(in: win)
        if let first = findResumeButton(in: win, composer: comp) {
            return first
        }
        let deadline = Date().addingTimeInterval(2.5)
        if let scrollBtn = findScrollToBottomButton(in: win, composer: comp), axPress(scrollBtn) {
            Thread.sleep(forTimeInterval: 0.20)
            if let afterScroll = findResumeButton(in: win, composer: findComposer(in: win) ?? comp) {
                return afterScroll
            }
        }
        for _ in 0..<8 {
            if Date() >= deadline { break }
            Thread.sleep(forTimeInterval: 0.20)
            if let retry = findResumeButton(in: win, composer: findComposer(in: win) ?? comp) {
                return retry
            }
        }
        return nil
    }

    // Find Cursor's error/retry tray Resume or Try again button in the active chat pane.
    private func findResumeButton(in win: AXUIElement, composer: AXUIElement?) -> AXUIElement? {
        let comp = composer ?? findComposer(in: win)
        let compFrame = comp.flatMap { axFrame($0) }
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let winMinY = winFrame?.origin.y ?? 0
        var cands: [(el: AXUIElement, frame: CGRect?, label: String)] = []
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            let raw = [title, desc, axString(el, kAXHelpAttribute), title.contains(where: \.isLetter) ? "" : nestedButtonText(in: el)]
            var matched: String?
            for c in raw where !c.isEmpty {
                let cleaned = normalizeApprovalLabel(c)
                if Self.resumeButtonExact.contains(cleaned) {
                    matched = cleaned
                    break
                }
            }
            guard let label = matched else { return true }
            let f = axFrame(el)
            if let f, f.minY < winMinY + 56 { return true }
            cands.append((el, f, label))
            return true
        }
        guard !cands.isEmpty else { return nil }
        let main = cands.filter { ($0.frame.map { $0.origin.x - winX >= 160 }) ?? false }
        let pool = main.isEmpty ? cands : main
        let poolRefs = pool.map { (el: $0.el, frame: $0.frame) }
        var best: (el: AXUIElement, score: Int, y: CGFloat)?
        for cand in pool {
            let others = poolRefs.filter { !CFEqual($0.el, cand.el) }
            let txt = resumeCardText(around: cand.el, otherButtons: others)
            if Self.resumeCardDenyTerms.contains(where: { txt.contains($0) }) { continue }
            var score = 0
            if Self.resumeCardCueTerms.contains(where: { txt.contains($0) }) {
                score += 100
            }
            if let f = cand.frame, let cf = compFrame, f.maxY <= cf.minY + 48 && (cf.minY - f.maxY) <= 440 {
                score += 40
            }
            if cand.label == "resume" || cand.label == "try again" {
                score += 25
            }
            guard score >= 25 else { continue }
            let y = cand.frame?.maxY ?? 0
            if best == nil || score > best!.score || (score == best!.score && y > best!.y) {
                best = (cand.el, score, y)
            }
        }
        return best?.el
    }

    private func resumeCardText(around el: AXUIElement, otherButtons: [(el: AXUIElement, frame: CGRect?)] = []) -> String {
        var bestContainer: AXUIElement?
        var anc = axParent(el)
        for _ in 0..<6 {
            guard let cur = anc else { break }
            let role = axString(cur, kAXRoleAttribute)
            if Self.resumeBoundaryRoles.contains(role) || containerHasTextInput(in: cur) { break }
            if let f = axFrame(cur), f.height > 440 { break }
            if subtreeContainsAny(in: cur, targets: otherButtons) { break }
            bestContainer = cur
            anc = axParent(cur)
        }
        guard let root = bestContainer else { return "" }
        var parts: [String] = []
        var queue = axChildren(root)
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 140 {
            let node = queue[idx]
            idx += 1
            seen += 1
            let role = axString(node, kAXRoleAttribute)
            if Self.resumeBoundaryRoles.contains(role) { continue }
            if role == "AXStaticText" {
                let v = axString(node, kAXValueAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !v.isEmpty { parts.append(v) }
                let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty && t != v { parts.append(t) }
                continue
            }
            if Self.approvalButtonRoles.contains(role) || role == "AXHeading" || role == "AXGroup" {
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

    private static let approvalButtonRoles: Set<String> = ["AXButton", "AXMenuButton", "AXPopUpButton"]
    private static let allowApprovalExact: Set<String> = [
        "run", "run command", "run once", "run anyway", "run tool",
        "allow", "allow once", "allow this time", "allow in this chat",
        "allow command", "allow tool", "allow action", "allow mcp", "allow edit", "allow read", "allow fetch",
        "approve", "approve command", "approve tool", "approve action",
        "accept", "accept edit", "accept change", "keep", "confirm", "continue", "switch", "sign in", "connect", "yes"
    ]
    private static let allowlistApprovalExact: Set<String> = [
        "add to allowlist", "allowlist", "allow in this chat", "allow and remember"
    ]
    private static let alwaysApprovalExact: Set<String> = [
        "always allow", "allow always", "always run", "allow in this chat"
    ]
    private static let acceptPlanApprovalExact: Set<String> = [
        "build", "build plan", "build plan in parallel", "accept plan", "approve plan"
    ]
    private static let acceptAllApprovalExact: Set<String> = [
        "accept all", "keep all", "approve all", "allow all"
    ]
    private static let pairedStopAllowExact: Set<String> = [
        "allow", "allow once", "allow this time", "allow in this chat",
        "allow command", "allow tool", "allow action", "allow mcp", "allow edit", "allow read", "allow fetch",
        "run", "run command", "run once", "run anyway", "run tool",
        "approve", "approve command", "approve tool", "approve action"
    ]
    private static let rejectApprovalStrong: Set<String> = [
        "reject", "reject edit", "reject change", "skip", "skip command", "deny", "don't allow", "do not allow",
        "block", "decline", "refuse"
    ]
    private static let rejectApprovalFallback: Set<String> = ["cancel", "no"]
    private static let rejectApprovalExact: Set<String> = rejectApprovalStrong.union(rejectApprovalFallback)
    private static let stopApprovalExact: Set<String> = ["stop"]
    private static let approvalDenyWords: Set<String> = ["all", "auto", "always", "allowlist", "search", "settings", "tab", "annotation"]
    private static let approvalLeadWords: [String] = [
        "allow ", "always ", "add ", "build ", "run ", "approve ", "accept ", "reject ", "skip ", "deny ", "stop ", "cancel ", "confirm ", "continue ", "sign "
    ]
    private static let trayPillDenyWords: Set<String> = [
        "settings", "search", "close", "dismiss", "hide", "collapse", "new", "create",
        "delete", "archive", "stop", "cancel", "docs", "help", "configure", "manage",
        "install", "edit", "open", "view", "retry", "copy", "resume"
    ]
    private static let shortcutWords = ["enter", "return", "escape", "esc", "backspace", "cmd", "ctrl", "shift", "opt"]
    private static let walkLeafRoles: Set<String> = ["AXStaticText", "AXImage", "AXScrollBar", "AXSplitter", "AXMenuBar"]
    private static let containerBoundaryRoles: Set<String> = [
        "AXWebArea", "AXWindow", "AXScrollArea", "AXApplication",
        "AXToolbar", "AXDialog", "AXSheet", "AXTabGroup", "AXSplitGroup", "AXList"
    ]

    private func approvalTarget(accept: Bool, mode: String) -> (primary: Set<String>, denyWords: Set<String>) {
        if !accept {
            return (Self.rejectApprovalStrong, Self.approvalDenyWords)
        }
        switch mode {
        case "allowlist":
            return (Self.allowlistApprovalExact, Self.approvalDenyWords.subtracting(["allowlist"]))
        case "always":
            return (Self.alwaysApprovalExact, Self.approvalDenyWords.subtracting(["always"]))
        case "accept_plan":
            return (Self.acceptPlanApprovalExact, Self.approvalDenyWords)
        case "accept_all":
            return (Self.acceptAllApprovalExact, Self.approvalDenyWords.subtracting(["all"]))
        default:
            return (Self.allowApprovalExact, Self.approvalDenyWords)
        }
    }

    private func findApprovalButton(
        in win: AXUIElement,
        composer: AXUIElement? = nil,
        accept: Bool,
        mode: String = "once",
        match: [String] = [],
        requireMatch: Bool = false,
        subagentName: String = "",
        inDedicatedSubagentTab: Bool = false
    ) -> (AXUIElement?, String?) {
        let target = approvalTarget(accept: accept, mode: mode)
        let wantPrimary = target.primary
        let denyWords = target.denyWords
        var primary: [(el: AXUIElement, frame: CGRect?)] = []
        var fallback: [(el: AXUIElement, frame: CGRect?)] = []
        var otherAllow: [(el: AXUIElement, frame: CGRect?)] = []
        let comp = composer ?? findComposer(in: win)
        let composerMinY = comp.flatMap { axFrame($0)?.minY }
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            if matchingApprovalLabel(for: el, title: title, desc: desc, want: wantPrimary, denyWords: denyWords) != nil {
                primary.append((el, axFrame(el)))
            } else if accept && mode != "once",
                      matchingApprovalLabel(for: el, title: title, desc: desc, want: Self.allowApprovalExact, denyWords: Self.approvalDenyWords) != nil {
                otherAllow.append((el, axFrame(el)))
            } else if !accept {
                if pairedApprovalStopLabel(for: el, title: title, desc: desc, composerMinY: composerMinY) != nil {
                    primary.append((el, axFrame(el)))
                } else if matchingApprovalLabel(for: el, title: title, desc: desc, want: Self.rejectApprovalFallback, denyWords: denyWords) != nil {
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

        // Explicit accept_all targets a chat-wide "Accept all"/"Allow all" button rather than a single tool card.
        if accept && mode == "accept_all" && !hasDistinctCards(pool) {
            return (pool[0].el, nil)
        }

        let rawMatchHints = match.map { normalize($0) }.filter { !$0.isEmpty }
        let matchHints = rawMatchHints.filter { $0.count >= 2 }
        let subHintRaw = normalize(subagentName)
        let subHint = subHintRaw.count >= 2 ? subHintRaw : ""
        let effectiveHints = !matchHints.isEmpty ? matchHints : (subHint.isEmpty ? [] : [subHint])

        if requireMatch || !effectiveHints.isEmpty {
            let ambigMsg = "multiple Cursor prompts are open in this chat and could not be matched uniquely; respond in Cursor"
            if requireMatch && !rawMatchHints.isEmpty && matchHints.isEmpty {
                return (nil, ambigMsg)
            }
            if requireMatch && effectiveHints.isEmpty {
                if inDedicatedSubagentTab && !hasDistinctCards(pool) {
                    return (pool[0].el, nil)
                }
                return (nil, ambigMsg)
            }
            let poolItems = pool
            let cards = pool.map { cand -> (el: AXUIElement, frame: CGRect?, txt: String) in
                var others = poolItems.filter { !CFEqual($0.el, cand.el) }
                if !otherAllow.isEmpty, let cy = cand.frame?.midY {
                    for b in otherAllow where !CFEqual(b.el, cand.el) {
                        if let by = b.frame?.midY, abs(by - cy) > 60 {
                            others.append(b)
                        }
                    }
                }
                return (cand.el, cand.frame, approvalCardText(around: cand.el, otherButtons: others))
            }
            if requireMatch {
                // Separate strict verbatim identity verification from heuristic ranking when requireMatch is true.
                let strictHints = !matchHints.isEmpty ? matchHints : [subHint]
                let verified = cards.filter { matchesHintStrictly($0.txt, hints: strictHints) }
                guard !verified.isEmpty else {
                    return (nil, ambigMsg)
                }
                let ranked = verified.map { card -> (el: AXUIElement, frame: CGRect?, score: Int, sScore: Int) in
                    let ms = !matchHints.isEmpty ? scoreHints(matchHints, against: card.txt) : 0
                    let ss = !subHint.isEmpty ? scoreHints([subHint], against: card.txt) : 0
                    let combined = !matchHints.isEmpty ? (ms + ss / 2) : ss
                    return (card.el, card.frame, combined, ss)
                }
                let bestScore = ranked.map(\.score).max() ?? 0
                var top = ranked.filter { $0.score == bestScore }
                if hasDistinctCards(top.map { ($0.el, $0.frame) }) && !subHint.isEmpty {
                    let bestSub = top.map(\.sScore).max() ?? 0
                    if bestSub > 0 {
                        top = top.filter { $0.sScore == bestSub }
                    }
                }
                if hasDistinctCards(top.map { ($0.el, $0.frame) }) {
                    return (nil, ambigMsg)
                }
                pool = top.map { ($0.el, $0.frame) }
            } else {
                let matchScored = cards.map { card -> (el: AXUIElement, frame: CGRect?, txt: String, mScore: Int, sScore: Int) in
                    let ms = !matchHints.isEmpty ? scoreHints(matchHints, against: card.txt) : 0
                    let ss = !subHint.isEmpty ? scoreHints([subHint], against: card.txt) : 0
                    return (card.el, card.frame, card.txt, ms, ss)
                }
                let bestMatchScore = matchScored.map(\.mScore).max() ?? 0
                let scored: [(el: AXUIElement, frame: CGRect?, txt: String, score: Int, sScore: Int)]
                if !matchHints.isEmpty && bestMatchScore > 0 {
                    // Combine all matching command/tool hints with subagentName boost for candidates that matched hints.
                    scored = matchScored.map { ($0.el, $0.frame, $0.txt, $0.mScore > 0 ? ($0.mScore + $0.sScore / 2) : 0, $0.sScore) }
                } else if !subHint.isEmpty {
                    // Fall back to subagentName scope hint when tray rows omit rawArgs text.
                    scored = matchScored.map { ($0.el, $0.frame, $0.txt, $0.sScore, $0.sScore) }
                } else {
                    scored = matchScored.map { ($0.el, $0.frame, $0.txt, $0.mScore, $0.sScore) }
                }
                let bestScore = scored.map(\.score).max() ?? 0
                if bestScore > 0 {
                    var top = scored.filter { $0.score == bestScore }
                    if hasDistinctCards(top.map { ($0.el, $0.frame) }) && !subHint.isEmpty {
                        let bestSub = top.map(\.sScore).max() ?? 0
                        if bestSub > 0 {
                            top = top.filter { $0.sScore == bestSub }
                        }
                    }
                    pool = top.map { ($0.el, $0.frame) }
                }
            }
        }
        if pool.count == 1 { return (pool[0].el, nil) }
        let pick = pool.max(by: { ($0.frame?.origin.y ?? -.greatestFiniteMagnitude) < ($1.frame?.origin.y ?? -.greatestFiniteMagnitude) })?.el
        return (pick, nil)
    }

    private func compactText(_ s: String) -> String {
        String(s.unicodeScalars.filter { !CharacterSet.whitespacesAndNewlines.contains($0) })
    }

    private func containsBounded(_ haystack: String, needle: String) -> Bool {
        guard !needle.isEmpty else { return false }
        let needStart = needle.first.map { $0.isLetter || $0.isNumber } ?? false
        let needEnd = needle.last.map { $0.isLetter || $0.isNumber } ?? false
        var searchStart = haystack.startIndex
        while searchStart < haystack.endIndex,
              let range = haystack.range(of: needle, range: searchStart..<haystack.endIndex) {
            let startOK: Bool = {
                guard needStart, range.lowerBound > haystack.startIndex else { return true }
                let prev = haystack[haystack.index(before: range.lowerBound)]
                return !(prev.isLetter || prev.isNumber)
            }()
            let endOK: Bool = {
                guard needEnd, range.upperBound < haystack.endIndex else { return true }
                let next = haystack[range.upperBound]
                return !(next.isLetter || next.isNumber)
            }()
            if startOK && endOK { return true }
            searchStart = haystack.index(after: range.lowerBound)
        }
        return false
    }

    // Strict identity gate: require an entire normalized hint verbatim, never partial prefixes or single tokens.
    private func matchesHintStrictly(_ cardText: String, hints: [String]) -> Bool {
        let normCard = normalize(cardText)
        guard !normCard.isEmpty else { return false }
        let normHints = hints.map { normalize($0) }.filter { !$0.isEmpty }
        guard !normHints.isEmpty else { return false }
        let phraseHints = normHints.filter { $0.count >= 8 && $0.contains(" ") }
        let longHints = normHints.filter { $0.count >= 8 }
        let verifyHints = !phraseHints.isEmpty ? phraseHints : (!longHints.isEmpty ? longHints : normHints)
        let compactCard = compactText(normCard)
        for h in verifyHints {
            if h.count < 8 {
                if containsBounded(normCard, needle: h) { return true }
            } else {
                if normCard.contains(h) { return true }
                let ch = compactText(h)
                if ch.count >= 8 && compactCard.contains(ch) { return true }
            }
        }
        return false
    }

    private static let hintStopTokens: Set<String> = [
        "set", "export", "bash", "zsh", "sh", "cd", "echo", "env", "sudo", "true", "false",
        "if", "then", "else", "fi", "for", "while", "do", "done", "case", "esac", "in",
        "and", "the", "with", "from", "into", "that", "this", "command", "run", "allow", "tool"
    ]

    private func scoreHints(_ hints: [String], against txt: String) -> Int {
        guard !txt.isEmpty else { return 0 }
        let compactTxt = compactText(txt)
        var total = 0
        var matchedHints = 0
        for h in hints {
            if h.isEmpty { continue }
            if txt.contains(h) {
                matchedHints += 1
                total += 120 + h.count * 6
                continue
            }
            // Chromium splits syntax-highlighted tokens across AXStaticText nodes; compare without spaces too.
            let ch = compactText(h)
            if ch.count >= 6 && compactTxt.contains(ch) {
                matchedHints += 1
                total += 100 + ch.count * 5
                continue
            }
            var partial = 0
            if h.count >= 20 {
                // Match visually ellipsized prefixes and distinctive tail substrings in compact cards.
                let longPrefix = String(h.prefix(min(h.count, 40))).trimmingCharacters(in: .whitespaces)
                let shortPrefix = String(h.prefix(20)).trimmingCharacters(in: .whitespaces)
                if longPrefix.count >= 24 && txt.contains(longPrefix) {
                    partial += longPrefix.count * 2
                } else if shortPrefix.count >= 12 && txt.contains(shortPrefix) {
                    partial += shortPrefix.count * 2
                } else {
                    let cp = compactText(shortPrefix)
                    if cp.count >= 12 && compactTxt.contains(cp) {
                        partial += cp.count * 2
                    }
                }
                let tail = String(h.suffix(min(h.count, 28))).trimmingCharacters(in: .whitespaces)
                if tail.count >= 10 && tail != shortPrefix {
                    if txt.contains(tail) {
                        partial += 40 + tail.count * 3
                    } else {
                        let ct = compactText(tail)
                        if ct.count >= 10 && compactTxt.contains(ct) {
                            partial += 30 + ct.count * 3
                        }
                    }
                }
            }
            // Score distinctive tokens (paths, flags, targets) to break shared-prefix ties.
            var tokenScore = 0
            let rawTokens = h.split(whereSeparator: \.isWhitespace).map(String.init)
            if rawTokens.count >= 2 {
                var seenToks: Set<String> = []
                for rawTok in rawTokens {
                    let tok = rawTok.trimmingCharacters(in: CharacterSet(charactersIn: "\"'`,;()[]{}"))
                    guard tok.count >= 6, !Self.hintStopTokens.contains(tok), seenToks.insert(tok).inserted else { continue }
                    if tok.hasPrefix("--") && !tok.contains("=") && tok.count < 12 { continue }
                    let distinctive = tok.contains("/") || tok.contains(".") || tok.contains("-") || tok.contains("_")
                        || tok.contains("=") || tok.contains(":") || tok.contains(where: \.isNumber)
                    guard distinctive || tok.count >= 10 else { continue }
                    if txt.contains(tok) {
                        tokenScore += distinctive ? min(tok.count * 3, 60) : min(tok.count * 2, 32)
                    }
                }
            }
            let hintScore = partial + min(tokenScore, 140)
            if hintScore > 0 {
                matchedHints += 1
                total += hintScore
            }
        }
        if matchedHints > 1 {
            total += (matchedHints - 1) * 80
        }
        return total
    }

    private func hasDistinctCards(_ cands: [(el: AXUIElement, frame: CGRect?)]) -> Bool {
        if cands.count <= 1 { return false }
        let ys = cands.compactMap { $0.frame?.midY }
        if ys.count != cands.count { return true }
        guard let lo = ys.min(), let hi = ys.max() else { return true }
        return (hi - lo) > 20
    }

    private func isDescendant(_ el: AXUIElement, of ancestor: AXUIElement, maxDepth: Int = 48) -> (found: Bool, complete: Bool) {
        var cur = axParent(el)
        if cur == nil { return (false, false) }
        for _ in 0..<maxDepth {
            guard let node = cur else { return (false, true) }
            if CFEqual(node, ancestor) { return (true, true) }
            let role = axString(node, kAXRoleAttribute)
            if role == "AXWebArea" || role == "AXWindow" || role == "AXApplication" { return (false, true) }
            cur = axParent(node)
        }
        return (false, false)
    }

    private func subtreeContainsAny(in root: AXUIElement, targets: [(el: AXUIElement, frame: CGRect?)]) -> Bool {
        guard !targets.isEmpty else { return false }
        let rootExpanded = axFrame(root)?.insetBy(dx: -8, dy: -8)
        // Prove exclusion via each target's parent chain; fail closed if the walk cannot complete.
        for t in targets {
            let check = isDescendant(t.el, of: root)
            if check.found { return true }
            if !check.complete {
                guard let rf = rootExpanded, let tf = t.frame else { return true }
                if rf.intersects(tf) { return true }
            }
        }
        return false
    }

    private func approvalCardText(around el: AXUIElement, otherButtons: [(el: AXUIElement, frame: CGRect?)] = []) -> String {
        var bestContainer: AXUIElement?
        var anc = axParent(el)
        for _ in 0..<14 {
            guard let cur = anc else { break }
            let role = axString(cur, kAXRoleAttribute)
            if Self.containerBoundaryRoles.contains(role) || containerHasTextInput(in: cur) { break }
            if let f = axFrame(cur), f.height > 900 { break }
            if subtreeContainsAny(in: cur, targets: otherButtons) { break }
            bestContainer = cur
            anc = axParent(cur)
        }
        guard let root = bestContainer else { return "" }
        var parts: [String] = []
        var queue = axChildren(root)
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 500 {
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
                let h = axString(node, kAXHelpAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !h.isEmpty && h != v && h != t { parts.append(h) }
                continue
            }
            if Self.approvalButtonRoles.contains(role) || role == "AXHeading" || role == "AXGroup" || role == "AXRow" {
                let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                let d = axString(node, kAXDescriptionAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                let h = axString(node, kAXHelpAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty { parts.append(t) }
                if !d.isEmpty && d != t { parts.append(d) }
                if !h.isEmpty && h != t && h != d { parts.append(h) }
            }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(node) {
                queue.append(c)
            }
        }
        return normalize(parts.joined(separator: " "))
    }

    private func findApprovalButtonLabels(in win: AXUIElement, composer: AXUIElement? = nil) -> [String] {
        let want = Self.allowApprovalExact.union(Self.rejectApprovalExact)
        var out: [String] = []
        var seen: Set<String> = []
        let comp = composer ?? findComposer(in: win)
        let composerMinY = comp.flatMap { axFrame($0)?.minY }
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            if let label = matchingApprovalLabel(for: el, title: title, desc: desc, want: want), seen.insert(label).inserted {
                out.append(label)
            } else if let label = pairedApprovalStopLabel(for: el, title: title, desc: desc, composerMinY: composerMinY), seen.insert(label).inserted {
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
        for _ in 0..<4 {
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
            if Self.approvalButtonRoles.contains(role), axEnabled(node) {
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

    private func buttonDisplayText(_ el: AXUIElement) -> String {
        let t = axString(el, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
        if !t.isEmpty { return t }
        let d = axString(el, kAXDescriptionAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
        if !d.isEmpty { return d }
        return nestedButtonText(in: el).trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private func isSubagentTrayPillLabel(_ raw: String) -> Bool {
        let full = normalize(raw)
        if full.isEmpty || full.count > 80 { return false }
        let words = Set(full.split { !$0.isLetter && !$0.isNumber }.map(String.init))
        guard words.isDisjoint(with: Self.trayPillDenyWords),
              !words.contains("confirm"),
              !words.contains("queued"),
              !words.contains("queue") else { return false }
        let hasNumber = full.contains(where: \.isNumber)
        let hasSub = words.contains("subagent") || words.contains("subagents")
        let hasAgent = words.contains("agent") || words.contains("agents")
        let hasCoord = words.contains("coordinate") || words.contains("coordinating")
        let hasBackground = words.contains("background")
        let hasStatus = words.contains("working") || words.contains("waiting")
            || words.contains("approval") || words.contains("approvals")
            || words.contains("running") || words.contains("pending")
            || words.contains("review") || words.contains("needs")
            || words.contains("active") || hasNumber
        if hasSub {
            return hasStatus || full == "subagent" || full == "subagents"
        }
        if hasAgent && (hasStatus || hasBackground || hasCoord) {
            return true
        }
        if hasCoord && (hasStatus || words.contains("task") || words.contains("tasks") || full == "coordinating") {
            return true
        }
        if hasBackground && (hasStatus || words.contains("task") || words.contains("tasks")) {
            return true
        }
        return false
    }

    private func trayPillLabelText(for el: AXUIElement) -> String {
        let t = axString(el, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
        let d = axString(el, kAXDescriptionAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
        let h = axString(el, kAXHelpAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
        for cand in [t, d, h] where !cand.isEmpty {
            if isSubagentTrayPillLabel(cand) { return cand }
        }
        let nested = nestedButtonText(in: el).trimmingCharacters(in: .whitespacesAndNewlines)
        if !nested.isEmpty && isSubagentTrayPillLabel(nested) { return nested }
        if !t.isEmpty && !nested.isEmpty && t != nested {
            let combined = "\(t) \(nested)"
            if isSubagentTrayPillLabel(combined) { return combined }
        }
        if !t.isEmpty { return t }
        if !d.isEmpty { return d }
        if !nested.isEmpty { return nested }
        return h
    }

    private func hasExpandedDescendant(_ el: AXUIElement) -> Bool {
        var queue = axChildren(el)
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 12 {
            let node = queue[idx]
            idx += 1
            seen += 1
            if axOptionalBool(node, "AXExpanded") == true { return true }
            let role = axString(node, kAXRoleAttribute)
            if Self.walkLeafRoles.contains(role) || Self.containerBoundaryRoles.contains(role) { continue }
            for c in axChildren(node) { queue.append(c) }
        }
        return false
    }

    private func findSubagentTrayPill(in win: AXUIElement, composer: AXUIElement?, subagentName: String = "") -> AXUIElement? {
        let comp = composer ?? findComposer(in: win)
        let compFrame = comp.flatMap { axFrame($0) }
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let winMinY = winFrame?.origin.y ?? 0
        // Collapsed tray pills sit in the tray bar region above the composer, not deep in the transcript body.
        let maxAboveComposer: CGFloat = 280
        let checkSidebar = (winFrame?.width ?? 0) >= 600
        var best: AXUIElement?
        var bestScore = -1
        var bestMaxY: CGFloat = -.greatestFiniteMagnitude
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            let isButtonRole = role == "AXButton" || role == "AXDisclosureTriangle"
            guard isButtonRole || role == "AXGroup", axEnabled(el), axOptionalBool(el, "AXExpanded") != true else { return true }
            guard let frame = axFrame(el), frame.height > 0, frame.height <= 88 else { return true }
            if frame.minY < winMinY + 56 { return true }
            if checkSidebar && (frame.origin.x - winX) < 160 { return true }
            if let cf = compFrame, (frame.maxY > cf.minY + 24 || (cf.minY - frame.maxY) > maxAboveComposer) { return true }
            if let c = comp, CFEqual(el, c) || isDescendant(c, of: el, maxDepth: 8).found { return true }
            if isConversationTabRole(el, role: role) { return true }
            if role == "AXGroup" {
                let roleDesc = normalize(axString(el, "AXRoleDescription"))
                let clickable = axSupportsPress(el) || axOptionalBool(el, "AXExpanded") != nil
                    || roleDesc.contains("button") || roleDesc.contains("disclosure")
                guard clickable, !containerHasTextInput(in: el), !hasExpandedDescendant(el) else { return true }
            }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            var matched = ""
            if isSubagentTrayPillLabel(title) {
                matched = title
            } else if isSubagentTrayPillLabel(desc) {
                matched = desc
            } else {
                let help = axString(el, kAXHelpAttribute)
                let nested = nestedButtonText(in: el)
                var extra = [nested, help]
                if !title.isEmpty && !nested.isEmpty && title != nested {
                    extra.append("\(title) \(nested)")
                }
                for cand in extra where !cand.isEmpty {
                    if isSubagentTrayPillLabel(cand) {
                        matched = cand
                        break
                    }
                }
            }
            guard !matched.isEmpty else { return true }
            let norm = normalize(matched)
            var score = 10
            if isButtonRole { score += 25 }
            if norm.first?.isNumber == true { score += 40 }
            if norm.contains("waiting") || norm.contains("approval") || norm.contains("needs") || norm.contains("running") || norm.contains("pending") || norm.contains("review") {
                score += 20
            }
            if let cf = compFrame {
                let dist = cf.minY - frame.maxY
                if dist <= 120 { score += 25 }
                else if dist <= 260 { score += 12 }
            }
            if score > bestScore || (score == bestScore && frame.maxY > bestMaxY) {
                bestScore = score
                bestMaxY = frame.maxY
                best = el
            }
            return true
        }
        return best
    }

    private func findSubagentHeaderLabels(in win: AXUIElement, composer: AXUIElement?) -> [String] {
        let comp = composer ?? findComposer(in: win)
        let compFrame = comp.flatMap { axFrame($0) }
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let winMinY = winFrame?.origin.y ?? 0
        let maxAboveComposer = min(max((winFrame?.height ?? 900) * 0.65, 420), 680)
        let checkSidebar = (winFrame?.width ?? 0) >= 600
        var out: [String] = []
        var seen: Set<String> = []
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            let isButtonRole = role == "AXButton" || role == "AXDisclosureTriangle"
            guard isButtonRole || role == "AXGroup", axEnabled(el) else { return true }
            guard let frame = axFrame(el), frame.height > 0, frame.height <= 88 else { return true }
            if frame.minY < winMinY + 56 { return true }
            if checkSidebar && (frame.origin.x - winX) < 160 { return true }
            if let cf = compFrame, (frame.maxY > cf.minY + 24 || (cf.minY - frame.maxY) > maxAboveComposer) { return true }
            if let c = comp, CFEqual(el, c) || isDescendant(c, of: el, maxDepth: 8).found { return true }
            if isConversationTabRole(el, role: role) { return true }
            let expanded = axOptionalBool(el, "AXExpanded")
            if role == "AXGroup" && expanded == nil && !axSupportsPress(el) { return true }
            let rawLabel = trayPillLabelText(for: el)
            let clipped = String(rawLabel.prefix(80)).trimmingCharacters(in: .whitespacesAndNewlines)
            guard !clipped.isEmpty else { return true }
            let isPill = isSubagentTrayPillLabel(clipped)
            guard isPill || expanded != nil else { return true }
            let cleaned = normalizeApprovalLabel(clipped)
            if Self.allowApprovalExact.contains(cleaned) || Self.rejectApprovalExact.contains(cleaned) { return true }
            let expTag = expanded.map { $0 ? " [expanded]" : " [collapsed]" } ?? ""
            let entry = "\(role): \(clipped)\(expTag)"
            if seen.insert(entry).inserted {
                out.append(entry)
                if out.count >= 16 { return false }
            }
            return true
        }
        return out
    }

    private func isTrayShowMoreLabel(_ raw: String) -> Bool {
        let full = normalize(raw)
        if full.isEmpty || full.count > 40 { return false }
        for bad in ["option", "action", "learn", "info", "detail", "menu"] {
            if full.contains(bad) { return false }
        }
        if full == "show more" || full == "show all" || full == "view all" { return true }
        if full.hasPrefix("show ") && full.hasSuffix(" more") { return true }
        if full.hasSuffix(" more") && (full.first?.isNumber == true || full.hasPrefix("+")) { return true }
        return false
    }

    private func findTrayShowMoreButton(in win: AXUIElement, composer: AXUIElement?) -> AXUIElement? {
        let comp = composer ?? findComposer(in: win)
        guard let cf = comp.flatMap({ axFrame($0) }) else { return nil }
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let checkSidebar = (winFrame?.width ?? 0) >= 600
        var found: AXUIElement?
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard role == "AXButton", axEnabled(el) else { return true }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            var ok = isTrayShowMoreLabel(title) || isTrayShowMoreLabel(desc)
            if !ok && !title.contains(where: \.isLetter) {
                ok = isTrayShowMoreLabel(nestedButtonText(in: el))
            }
            guard ok, let frame = axFrame(el), frame.height > 0, frame.height <= 48 else { return true }
            if checkSidebar && (frame.origin.x - winX) < 160 { return true }
            if frame.maxY <= cf.minY + 32 && frame.minY >= cf.minY - 520 {
                found = el
                return false
            }
            return true
        }
        return found
    }

    private func isSameOrRelatedElement(_ a: AXUIElement, _ b: AXUIElement) -> Bool {
        CFEqual(a, b) || isDescendant(a, of: b, maxDepth: 6).found || isDescendant(b, of: a, maxDepth: 6).found
    }

    @discardableResult
    private func pressSubagentTrayPillIfNeeded(
        in win: AXUIElement,
        composer: AXUIElement?,
        subagentName: String = "",
        didToggleTray: inout Bool,
        requireExplicitCollapsed: Bool = false
    ) -> Bool {
        guard let pill = findSubagentTrayPill(in: win, composer: composer, subagentName: subagentName) else {
            return false
        }
        let expanded = axOptionalBool(pill, "AXExpanded")
        if expanded == true { return false }
        if requireExplicitCollapsed && expanded != false { return false }
        if didToggleTray && expanded != false { return false }
        guard pressSelfOrAncestor(pill) else { return false }
        didToggleTray = true
        lastAttemptTrayEl = pill
        return true
    }

    private func expandSubagentTray(
        in win: AXUIElement,
        composer: AXUIElement?,
        subagentName: String = "",
        didToggleTray: inout Bool,
        requireExplicitCollapsed: Bool = false
    ) {
        let comp = composer ?? findComposer(in: win)
        let hasMore = findTrayShowMoreButton(in: win, composer: comp) != nil
        if pressSubagentTrayPillIfNeeded(
            in: win, composer: comp, subagentName: subagentName,
            didToggleTray: &didToggleTray,
            requireExplicitCollapsed: requireExplicitCollapsed || hasMore
        ) {
            Thread.sleep(forTimeInterval: 0.22)
        }
        for _ in 0..<3 {
            guard let more = findTrayShowMoreButton(in: win, composer: comp), axPress(more) else { break }
            Thread.sleep(forTimeInterval: 0.16)
        }
    }

    private func isStopAllSubagentsLabel(_ raw: String) -> Bool {
        let full = normalizeApprovalLabel(raw)
        if full.isEmpty || full.count > 80 { return false }
        if full.contains("confirm") { return false }
        guard full.hasPrefix("stop ") else { return false }
        return full.contains("running agent") || full.contains("running subagent")
    }

    private func isConfirmStopAllSubagentsLabel(_ raw: String) -> Bool {
        let full = normalizeApprovalLabel(raw)
        if full.isEmpty || full.count > 100 { return false }
        if full.contains("confirm stopping") && (full.contains("running agent") || full.contains("running subagent")) {
            return true
        }
        return full.contains("confirm") && full.contains("stop") && (full.contains("agent") || full.contains("subagent"))
    }

    private func findStopAllSubagentsButton(in win: AXUIElement, composer: AXUIElement?) -> AXUIElement? {
        let comp = composer ?? findComposer(in: win)
        let compFrame = comp.flatMap { axFrame($0) }
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let checkSidebar = (winFrame?.width ?? 0) >= 600
        var found: AXUIElement?
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            let cands = [
                axString(el, kAXTitleAttribute),
                axString(el, kAXDescriptionAttribute),
                axString(el, kAXHelpAttribute),
                nestedButtonText(in: el)
            ]
            guard cands.contains(where: { isStopAllSubagentsLabel($0) }) else { return true }
            guard let f = axFrame(el) else { return true }
            if checkSidebar && (f.origin.x - winX) < 160 { return true }
            if let cf = compFrame, f.maxY > cf.minY + 32 { return true }
            found = el
            return false
        }
        return found
    }

    private func findConfirmStopAllSubagentsButton(in win: AXUIElement, composer: AXUIElement?) -> AXUIElement? {
        let comp = composer ?? findComposer(in: win)
        let compFrame = comp.flatMap { axFrame($0) }
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let checkSidebar = (winFrame?.width ?? 0) >= 600
        var found: AXUIElement?
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            let cands = [
                axString(el, kAXTitleAttribute),
                axString(el, kAXDescriptionAttribute),
                axString(el, kAXHelpAttribute),
                nestedButtonText(in: el)
            ]
            guard cands.contains(where: { isConfirmStopAllSubagentsLabel($0) }) else { return true }
            guard let f = axFrame(el) else { return true }
            if checkSidebar && (f.origin.x - winX) < 160 { return true }
            if let cf = compFrame, f.maxY > cf.minY + 48 { return true }
            found = el
            return false
        }
        return found
    }

    private func matchSubagentTextStrict(_ rawText: String, needle: String) -> Int {
        let trimmed = rawText.trimmingCharacters(in: .whitespacesAndNewlines)
        let isEllipsized = trimmed.hasSuffix("…") || trimmed.hasSuffix("...")
        let stripped = normalize(trimmed.trimmingCharacters(in: CharacterSet(charactersIn: " .\"'…")))
        if stripped.isEmpty || needle.isEmpty { return 0 }
        if stripped == needle { return 1000 }
        let cs = compactText(stripped)
        let cn = compactText(needle)
        if !cs.isEmpty && cs == cn { return 950 }
        if isEllipsized && stripped.count >= 6 {
            if needle.hasPrefix(stripped) { return 600 + stripped.count }
            if cs.count >= 6 && cn.hasPrefix(cs) { return 550 + cs.count }
        }
        return 0
    }

    private func matchSubagentStopLabel(_ raw: String, needle: String) -> Int {
        let cleaned = normalizeApprovalLabel(raw)
        if cleaned.isEmpty || needle.isEmpty { return 0 }
        if isStopAllSubagentsLabel(cleaned) || isConfirmStopAllSubagentsLabel(cleaned) { return 0 }
        guard cleaned.hasPrefix("stop ") else { return 0 }
        let rawRest = String(cleaned.dropFirst(5))
        return matchSubagentTextStrict(rawRest, needle: needle)
    }

    private func rowStaticTexts(around el: AXUIElement, otherButtons: [(el: AXUIElement, frame: CGRect?)]) -> [String] {
        var bestContainer: AXUIElement?
        var anc = axParent(el)
        for _ in 0..<10 {
            guard let cur = anc else { break }
            let role = axString(cur, kAXRoleAttribute)
            if Self.containerBoundaryRoles.contains(role) || containerHasTextInput(in: cur) { break }
            if let f = axFrame(cur), f.height > 260 { break }
            if subtreeContainsAny(in: cur, targets: otherButtons) { break }
            bestContainer = cur
            anc = axParent(cur)
        }
        guard let root = bestContainer else { return [] }
        var out: [String] = []
        var queue = axChildren(root)
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 120 {
            let node = queue[idx]
            idx += 1
            seen += 1
            let role = axString(node, kAXRoleAttribute)
            if Self.approvalButtonRoles.contains(role) || Self.containerBoundaryRoles.contains(role) { continue }
            if role == "AXStaticText" {
                let v = axString(node, kAXValueAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !v.isEmpty { out.append(v) }
                let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty && t != v { out.append(t) }
                continue
            }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(node) { queue.append(c) }
        }
        return out
    }

    private func findSubagentStopButton(in win: AXUIElement, composer: AXUIElement?, subagentName: String) -> (AXUIElement?, String?) {
        let needle = normalize(subagentName)
        guard !needle.isEmpty else {
            return (nil, "subagent name required to stop Cursor subagent safely")
        }
        let comp = composer ?? findComposer(in: win)
        let compFrame = comp.flatMap { axFrame($0) }
        let compMinY = compFrame?.minY
        let mainStop = findChatStopButton(in: win, composer: comp)
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let checkSidebar = (winFrame?.width ?? 0) >= 600

        var directHits: [(el: AXUIElement, frame: CGRect?, score: Int)] = []
        var rowStops: [(el: AXUIElement, frame: CGRect?)] = []

        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard Self.approvalButtonRoles.contains(role), axEnabled(el) else { return true }
            if let ms = mainStop, CFEqual(ms, el) { return true }
            guard let f = axFrame(el) else { return true }
            if checkSidebar && (f.origin.x - winX) < 160 { return true }
            if let cy = compMinY, f.maxY > cy + 4 { return true }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            let help = axString(el, kAXHelpAttribute)
            if pairedApprovalStopLabel(for: el, title: title, desc: desc, composerMinY: compMinY) != nil {
                return true
            }
            let labels = [desc, title, help, title.contains(where: \.isLetter) ? "" : nestedButtonText(in: el)]
            if labels.contains(where: { isStopAllSubagentsLabel($0) || isConfirmStopAllSubagentsLabel($0) }) {
                return true
            }
            var bestDirect = 0
            for lbl in labels where !lbl.isEmpty {
                let s = matchSubagentStopLabel(lbl, needle: needle)
                if s > bestDirect { bestDirect = s }
            }
            if bestDirect > 0 {
                directHits.append((el, f, bestDirect))
                return true
            }
            // Collect unnamed "Stop" buttons inside tray rows for row-text matching.
            let isStop = labels.contains { normalizeApprovalLabel($0) == "stop" }
            if isStop, let cy = compMinY, (cy - f.maxY) <= 520 {
                rowStops.append((el, f))
            }
            return true
        }

        if !directHits.isEmpty {
            let bestScore = directHits.map(\.score).max() ?? 0
            let top = directHits.filter { $0.score == bestScore }
            if hasDistinctCards(top.map { ($0.el, $0.frame) }) {
                return (nil, "multiple Cursor subagents matched \"\(subagentName)\"; stop in Cursor")
            }
            return (top[0].el, nil)
        }

        if !rowStops.isEmpty {
            let scored = rowStops.map { cand -> (el: AXUIElement, frame: CGRect?, score: Int) in
                let others = rowStops.filter { !CFEqual($0.el, cand.el) }
                let lines = rowStaticTexts(around: cand.el, otherButtons: others)
                let best = lines.map { matchSubagentTextStrict($0, needle: needle) }.max() ?? 0
                return (cand.el, cand.frame, best)
            }
            let bestScore = scored.map(\.score).max() ?? 0
            if bestScore > 0 {
                let top = scored.filter { $0.score == bestScore }
                if hasDistinctCards(top.map { ($0.el, $0.frame) }) {
                    return (nil, "multiple Cursor subagents matched \"\(subagentName)\"; stop in Cursor")
                }
                return (top[0].el, nil)
            }
        }
        return (nil, nil)
    }

    private func findSubagentTrayRow(in win: AXUIElement, composer: AXUIElement?, subagentName: String) -> AXUIElement? {
        let needle = normalize(subagentName)
        guard !needle.isEmpty else { return nil }
        let comp = composer ?? findComposer(in: win)
        let compMinY = comp.flatMap { axFrame($0)?.minY }
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let winMinY = winFrame?.origin.y ?? 0
        let maxAboveComposer = min(max((winFrame?.height ?? 900) * 0.65, 520), 680)
        let checkSidebar = (winFrame?.width ?? 0) >= 600
        var best: AXUIElement?
        var bestScore = 0
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard role == "AXStaticText" || role == "AXRow" || role == "AXGroup" || role == "AXButton"
                || role == "AXDisclosureTriangle" || role == "AXHeading" || role == "AXCell" else { return true }
            guard let f = axFrame(el), f.height > 0, f.height <= 120 else { return true }
            if f.minY < winMinY + 56 { return true }
            if checkSidebar && (f.origin.x - winX) < 160 { return true }
            if let cy = compMinY, (f.maxY > cy + 4 || (cy - f.maxY) > maxAboveComposer) { return true }
            if isConversationTabRole(el, role: role) { return true }
            if Self.approvalButtonRoles.contains(role) {
                let lbl = normalizeApprovalLabel(buttonDisplayText(el))
                if lbl == "stop" || lbl.hasPrefix("stop ") || Self.allowApprovalExact.contains(lbl) || Self.rejectApprovalExact.contains(lbl) {
                    return true
                }
            }
            var parts = [
                axString(el, kAXTitleAttribute),
                axString(el, kAXDescriptionAttribute),
                axString(el, kAXValueAttribute)
            ]
            if role != "AXStaticText" && parts.allSatisfy({ $0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }) {
                parts.append(nestedButtonText(in: el))
            }
            let txt = normalize(parts.joined(separator: " "))
            var score = scoreHints([needle], against: txt)
            if score > 0 {
                if role == "AXButton" || role == "AXDisclosureTriangle" { score += 20 }
                else if role == "AXRow" || role == "AXCell" { score += 10 }
            }
            if score > bestScore {
                bestScore = score
                best = el
            }
            return true
        }
        return best
    }

    private static let queuePillDenyWords: Set<String> = [
        "remove", "steer", "send", "edit", "delete", "discard", "cancel", "move",
        "stop", "settings", "search", "close", "dismiss", "new", "open", "help", "copy", "clear"
    ]

    private func isQueueTrayPillLabel(_ raw: String) -> Bool {
        let full = normalize(raw)
        if full.isEmpty || full.count > 60 { return false }
        let words = Set(full.split { !$0.isLetter && !$0.isNumber }.map(String.init))
        guard words.contains("queued") else { return false }
        guard words.isDisjoint(with: Self.queuePillDenyWords) else { return false }
        return full == "queued" || full.contains(where: \.isNumber) || words.contains("message") || words.contains("messages")
    }

    private func findQueueTrayPill(in win: AXUIElement, composer: AXUIElement?) -> AXUIElement? {
        let comp = composer ?? findComposer(in: win)
        let compFrame = comp.flatMap { axFrame($0) }
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let checkSidebar = (winFrame?.width ?? 0) >= 600
        var best: AXUIElement?
        var bestScore = -1
        var bestMaxY: CGFloat = -.greatestFiniteMagnitude
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard role == "AXButton", axEnabled(el), !axBool(el, "AXExpanded") else { return true }
            let title = axString(el, kAXTitleAttribute)
            let desc = axString(el, kAXDescriptionAttribute)
            var matched = ""
            if isQueueTrayPillLabel(title) {
                matched = title
            } else if isQueueTrayPillLabel(desc) {
                matched = desc
            } else if !title.contains(where: \.isLetter) {
                let nested = nestedButtonText(in: el)
                if isQueueTrayPillLabel(nested) { matched = nested }
            }
            guard !matched.isEmpty, let frame = axFrame(el), frame.height > 0, frame.height <= 64 else { return true }
            if checkSidebar && (frame.origin.x - winX) < 160 { return true }
            if let cf = compFrame, (frame.maxY > cf.minY + 32 || (cf.minY - frame.maxY) > 220) { return true }
            let norm = normalize(matched)
            var score = 10
            if norm.contains(where: \.isNumber) { score += 40 }
            if let cf = compFrame, (cf.minY - frame.maxY) <= 100 { score += 25 }
            if score > bestScore || (score == bestScore && frame.maxY > bestMaxY) {
                bestScore = score
                bestMaxY = frame.maxY
                best = el
            }
            return true
        }
        return best
    }

    private func isQueueListboxLabel(_ raw: String) -> Bool {
        let full = normalize(raw)
        if full.isEmpty || full.count > 80 { return false }
        return full == "queued messages" || full == "queued message" || full == "message queue" ||
            full.hasPrefix("queued messages") || (full.contains("queued") && full.contains("message"))
    }

    private func findQueueListbox(in win: AXUIElement, composer: AXUIElement?) -> AXUIElement? {
        let comp = composer ?? findComposer(in: win)
        let compFrame = comp.flatMap { axFrame($0) }
        let winFrame = axFrame(win)
        let winX = winFrame?.origin.x ?? 0
        let checkSidebar = (winFrame?.width ?? 0) >= 600
        let listRoles: Set<String> = ["AXList", "AXGroup", "AXOutline", "AXTable", "AXMenu", "AXScrollArea"]
        var best: AXUIElement?
        var bestScore = -1
        axWalkChatFirst(in: win, composer: comp, maxNodes: kApprovalWalkLimit) { el, role in
            guard listRoles.contains(role) else { return true }
            if let c = comp, CFEqual(el, c) || isDescendant(c, of: el).found { return true }
            let desc = axString(el, kAXDescriptionAttribute)
            let title = axString(el, kAXTitleAttribute)
            let roleDesc = normalize(axString(el, "AXRoleDescription"))
            let labelHit = isQueueListboxLabel(desc) || isQueueListboxLabel(title)
            let listHit = role == "AXList" && (normalize(desc).contains("queued") || normalize(title).contains("queued"))
            guard labelHit || listHit else { return true }
            guard let f = axFrame(el), f.height > 8, f.height <= 600 else { return true }
            if checkSidebar && (f.origin.x - winX) < 160 { return true }
            if let cf = compFrame, f.minY > cf.minY + 24 { return true }
            var score = labelHit ? 50 : 20
            if role == "AXList" || roleDesc.contains("list") { score += 30 }
            if score > bestScore {
                bestScore = score
                best = el
            }
            return true
        }
        return best
    }

    private func subtreeText(_ root: AXUIElement, maxNodes: Int = 120) -> String {
        var parts: [String] = []
        var queue: [AXUIElement] = [root]
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < maxNodes {
            let node = queue[idx]
            idx += 1
            seen += 1
            let role = axString(node, kAXRoleAttribute)
            if role == "AXStaticText" {
                let v = axString(node, kAXValueAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !v.isEmpty { parts.append(v) }
                let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty && t != v { parts.append(t) }
                continue
            }
            let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
            let d = axString(node, kAXDescriptionAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
            if !t.isEmpty { parts.append(t) }
            if !d.isEmpty && d != t { parts.append(d) }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(node) {
                queue.append(c)
            }
        }
        return normalize(parts.joined(separator: " "))
    }

    private func findQueueRows(in listbox: AXUIElement, composer: AXUIElement?) -> [AXUIElement] {
        var rows: [(el: AXUIElement, y: CGFloat)] = []
        var queue = axChildren(listbox)
        var idx = 0
        var seen = 0
        let directChildren = queue
        while idx < queue.count && seen < 320 {
            let el = queue[idx]
            idx += 1
            seen += 1
            if let c = composer, CFEqual(el, c) || isDescendant(c, of: el).found || isDescendant(el, of: c).found {
                continue
            }
            let role = axString(el, kAXRoleAttribute)
            if Self.approvalButtonRoles.contains(role) || Self.walkLeafRoles.contains(role) {
                continue
            }
            let roleDesc = normalize(axString(el, "AXRoleDescription"))
            let isOptionRole = role == "AXMenuItem" || role == "AXRow" || role == "AXCell" || roleDesc == "option"
            let hasSelectedAttr = axAttr(el, kAXSelectedAttribute) != nil
            let isDirectGroup = role == "AXGroup" && directChildren.contains(where: { CFEqual($0, el) })
            if isOptionRole || (role == "AXGroup" && hasSelectedAttr) {
                if let f = axFrame(el), f.height > 8 {
                    rows.append((el, f.minY))
                } else {
                    rows.append((el, CGFloat(rows.count)))
                }
                continue
            }
            if isDirectGroup, let f = axFrame(el), f.height >= 16, f.height <= 180 {
                // Only use direct AXGroup as a row if it does not wrap multiple inner option rows.
                let innerOptions = axChildren(el).filter {
                    let r = axString($0, kAXRoleAttribute)
                    return r == "AXMenuItem" || r == "AXRow" || normalize(axString($0, "AXRoleDescription")) == "option"
                }
                if innerOptions.isEmpty && !subtreeText(el, maxNodes: 40).isEmpty {
                    rows.append((el, f.minY))
                    continue
                }
            }
            for c in axChildren(el) {
                queue.append(c)
            }
        }
        rows.sort { $0.y < $1.y }
        return rows.map(\.el)
    }

    private func queueRowMessageText(_ row: AXUIElement) -> String {
        var parts: [String] = []
        var queue = axChildren(row)
        var idx = 0
        var seen = 0
        while idx < queue.count && seen < 120 {
            let node = queue[idx]
            idx += 1
            seen += 1
            let role = axString(node, kAXRoleAttribute)
            // Exclude action buttons inside the row so matching compares only the queued message text.
            if Self.approvalButtonRoles.contains(role) { continue }
            if role == "AXStaticText" {
                let v = axString(node, kAXValueAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !v.isEmpty { parts.append(v) }
                let t = axString(node, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty && t != v { parts.append(t) }
                continue
            }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(node) { queue.append(c) }
        }
        if !parts.isEmpty {
            return parts.joined(separator: " ")
        }
        let d = axString(row, kAXDescriptionAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
        if !d.isEmpty { return d }
        return axString(row, kAXTitleAttribute).trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private func matchQueueRowStrict(row: AXUIElement, target: String) -> Int {
        let t = normalize(target)
        if t.isEmpty { return 0 }
        let rawMsg = queueRowMessageText(row).trimmingCharacters(in: .whitespacesAndNewlines)
        let normMsg = normalize(rawMsg)
        if normMsg.isEmpty { return 0 }
        if normMsg == t { return 1000 }
        let cm = compactText(normMsg)
        let ct = compactText(t)
        if !cm.isEmpty && cm == ct { return 950 }
        if rawMsg.hasSuffix("…") || rawMsg.hasSuffix("...") {
            let stripped = normalize(rawMsg.trimmingCharacters(in: CharacterSet(charactersIn: " .…")))
            if stripped.count >= 12 {
                if t.hasPrefix(stripped) { return 700 + stripped.count }
                let cs = compactText(stripped)
                if cs.count >= 12 && ct.hasPrefix(cs) { return 650 + cs.count }
            }
        }
        // Handle messages clipped by Go's 2000-character queue item cap.
        if t.count >= 1990 && normMsg.hasPrefix(t) { return 900 }
        return 0
    }

    private func selectQueueRow(rows: [AXUIElement], match: [String], index: Int) -> (AXUIElement?, String?) {
        let targets = match.map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }.filter { !$0.isEmpty }
        if !targets.isEmpty {
            let scored = rows.enumerated().map { (i, row) -> (idx: Int, row: AXUIElement, score: Int) in
                let best = targets.map { matchQueueRowStrict(row: row, target: $0) }.max() ?? 0
                return (i, row, best)
            }
            let bestScore = scored.map(\.score).max() ?? 0
            if bestScore > 0 {
                let top = scored.filter { $0.score == bestScore }
                if let exactIdx = top.first(where: { $0.idx == index }) {
                    return (exactIdx.row, nil)
                }
                return (top[0].row, nil)
            }
            // Fail closed when a specific queued item text was provided but no row matched it.
            return (nil, "could not match queued message in Cursor queue tray")
        }
        guard index >= 0 && index < rows.count else {
            return (nil, "no queued message row found at index \(index) in Cursor")
        }
        return (rows[index], nil)
    }

    private func buttonMatchesQueueWant(_ el: AXUIElement, want: Set<String>) -> Bool {
        let t = normalizeApprovalLabel(axString(el, kAXTitleAttribute))
        let d = normalizeApprovalLabel(axString(el, kAXDescriptionAttribute))
        let h = normalizeApprovalLabel(axString(el, kAXHelpAttribute))
        if want.contains(t) || want.contains(d) || want.contains(h) {
            return true
        }
        if t.isEmpty {
            let n = normalizeApprovalLabel(nestedButtonText(in: el))
            if want.contains(n) { return true }
        }
        return false
    }

    private func findQueueActionButton(in root: AXUIElement, want: Set<String>, alignedTo row: AXUIElement? = nil, allowAnyIfSingleRow: Bool = true) -> AXUIElement? {
        let rowFrame = row.flatMap { axFrame($0) }
        var queue = axChildren(root)
        var idx = 0
        var seen = 0
        var best: AXUIElement?
        var bestDist: CGFloat = .greatestFiniteMagnitude
        while idx < queue.count && seen < 240 {
            let el = queue[idx]
            idx += 1
            seen += 1
            let role = axString(el, kAXRoleAttribute)
            if Self.approvalButtonRoles.contains(role), axEnabled(el), buttonMatchesQueueWant(el, want: want) {
                if let rf = rowFrame, let ef = axFrame(el) {
                    let dist = abs(ef.midY - rf.midY)
                    if ef.midY >= rf.minY - 12 && ef.midY <= rf.maxY + 12 {
                        if dist < bestDist {
                            bestDist = dist
                            best = el
                        }
                    } else if allowAnyIfSingleRow && best == nil {
                        best = el
                    }
                } else {
                    return el
                }
                continue
            }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(el) {
                queue.append(c)
            }
        }
        return best
    }

    private func isSafeQueueShortcutFocus(appEl: AXUIElement, targetRow: AXUIElement, listbox: AXUIElement, composer: AXUIElement?) -> Bool {
        guard let focused = asAXElement(axAttr(appEl, kAXFocusedUIElementAttribute)) else {
            return false
        }
        let role = axString(focused, kAXRoleAttribute)
        if role == "AXTextArea" || role == "AXTextField" || role == "AXComboBox" || role == "AXSearchField" {
            return false
        }
        if let comp = composer {
            if CFEqual(focused, comp) { return false }
            let compCheck = isDescendant(focused, of: comp)
            if compCheck.found || !compCheck.complete { return false }
        }
        if CFEqual(focused, targetRow) || isDescendant(focused, of: targetRow).found {
            return true
        }
        if CFEqual(focused, listbox) && (axBool(targetRow, kAXSelectedAttribute) || axBool(targetRow, "AXFocused")) {
            return true
        }
        return false
    }

    private func findScrollToBottomButton(in win: AXUIElement, composer: AXUIElement? = nil) -> AXUIElement? {
        var found: AXUIElement?
        axWalkChatFirst(in: win, composer: composer ?? findComposer(in: win), maxNodes: kApprovalWalkLimit) { el, role in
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

    private func matchApprovalCandidate(_ raw: String, want: Set<String>, denyWords: Set<String> = CursorAXBridge.approvalDenyWords) -> String? {
        let full = normalize(raw)
        if full.isEmpty { return nil }
        let words = Set(full.split { !$0.isLetter && !$0.isNumber }.map(String.init))
        if !words.isDisjoint(with: denyWords) { return nil }
        let cleaned = normalizeApprovalLabel(full)
        if !cleaned.isEmpty && want.contains(cleaned) {
            return raw.trimmingCharacters(in: .whitespacesAndNewlines)
        }
        return nil
    }

    private func matchingApprovalLabel(for el: AXUIElement, title: String, desc: String, want: Set<String>, denyWords: Set<String> = CursorAXBridge.approvalDenyWords) -> String? {
        if let m = matchApprovalCandidate(title, want: want, denyWords: denyWords) { return m }
        if let m = matchApprovalCandidate(desc, want: want, denyWords: denyWords) { return m }
        let normTitle = normalize(title)
        let mayWrapLabel = !title.contains(where: \.isLetter) || Self.approvalLeadWords.contains(where: { normTitle.hasPrefix($0) })
        if mayWrapLabel {
            if let m = matchApprovalCandidate(nestedButtonText(in: el), want: want, denyWords: denyWords) { return m }
            if let m = matchApprovalCandidate(axString(el, kAXHelpAttribute), want: want, denyWords: denyWords) { return m }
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
        if let mainWin = asAXElement(axAttr(appEl, kAXMainWindowAttribute)),
           !out.contains(where: { CFEqual($0, mainWin) }) {
            out.append(mainWin)
        }
        for w in asAXElements(axAttr(appEl, kAXWindowsAttribute)) where !out.contains(where: { CFEqual($0, w) }) {
            out.append(w)
        }
        return out
    }

    // Locate the active chat column containing composer so right-side editor/diff panes cannot starve AX traversal.
    private func chatPaneRoot(for composer: AXUIElement, in win: AXUIElement) -> AXUIElement? {
        let compFrame = axFrame(composer)
        let winFrame = axFrame(win)
        var prev: AXUIElement?
        var bestTall: AXUIElement?
        var cur = axParent(composer)
        for _ in 0..<24 {
            guard let node = cur else { break }
            let role = axString(node, kAXRoleAttribute)
            if role == "AXWebArea" || role == "AXWindow" || role == "AXApplication" { break }
            if role == "AXSplitGroup" {
                return bestTall ?? prev
            }
            if let cf = compFrame, let wf = winFrame, let f = axFrame(node) {
                if f.width > cf.width + 320 && bestTall != nil { break }
                if f.height >= wf.height * 0.45 && f.width <= cf.width + 320 {
                    bestTall = node
                }
            }
            prev = node
            cur = axParent(node)
        }
        if let bestTall { return bestTall }
        if let prev, let wf = winFrame, let pf = axFrame(prev), pf.height >= wf.height * 0.40 {
            return prev
        }
        return nil
    }

    // Walk the active chat pane first (BFS), then remaining web areas for portaled dialogs and overlays.
    private func axWalkChatFirst(in win: AXUIElement, composer: AXUIElement?, maxNodes: Int, visit: (AXUIElement, String) -> Bool) {
        let chatRoot = composer.flatMap { chatPaneRoot(for: $0, in: win) }
        var seen = 0
        if let root = chatRoot {
            let chatBudget = min(maxNodes, 20000)
            var queue: [AXUIElement] = [root]
            var idx = 0
            while idx < queue.count && seen < chatBudget {
                let el = queue[idx]
                idx += 1
                seen += 1
                let role = axString(el, kAXRoleAttribute)
                if !visit(el, role) { return }
                if Self.walkLeafRoles.contains(role) { continue }
                for c in axChildren(el) {
                    queue.append(c)
                }
            }
        }
        let areas = findWebAreas(in: win)
        var queue: [AXUIElement] = areas.isEmpty ? [win] : areas
        var idx = 0
        while idx < queue.count && seen < maxNodes {
            let el = queue[idx]
            idx += 1
            if let root = chatRoot, CFEqual(el, root) { continue }
            seen += 1
            let role = axString(el, kAXRoleAttribute)
            if !visit(el, role) { return }
            if Self.walkLeafRoles.contains(role) { continue }
            for c in axChildren(el) {
                queue.append(c)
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
            if Self.walkLeafRoles.contains(role) { continue }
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

    private func axOptionalBool(_ el: AXUIElement, _ attr: String) -> Bool? {
        (axAttr(el, attr) as? NSNumber)?.boolValue
    }

    private func axSupportsPress(_ el: AXUIElement) -> Bool {
        var names: CFArray?
        guard AXUIElementCopyActionNames(el, &names) == .success, let list = names as? [String] else { return false }
        return list.contains(kAXPressAction)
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
