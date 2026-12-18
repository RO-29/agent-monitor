// Native macOS menu bar item and popover for approvals, stopped sessions, active runs, and bridge health.
import Carbon
import Cocoa

private final class MenuBarPopoverPanel: NSPanel {
    var onClose: (() -> Void)?

    override var canBecomeKey: Bool { true }
    override var canBecomeMain: Bool { false }
    override func cancelOperation(_ sender: Any?) { onClose?() }

    override func performKeyEquivalent(with e: NSEvent) -> Bool {
        let mods = e.modifierFlags.intersection(.deviceIndependentFlagsMask)
        if e.keyCode == UInt16(kVK_Escape) {
            onClose?()
            return true
        }
        if mods == .command, e.charactersIgnoringModifiers?.lowercased() == "w" {
            onClose?()
            return true
        }
        return super.performKeyEquivalent(with: e)
    }
}

private final class FlippedStackHost: NSView {
    override var isFlipped: Bool { true }
}

private final class ClosureButton: NSButton {
    var onPress: (() -> Void)?

    convenience init(title: String, symbol: String? = nil, primary: Bool = false, destructive: Bool = false, compact: Bool = false, onPress: @escaping () -> Void) {
        self.init(frame: .zero)
        self.title = title
        self.onPress = onPress
        self.target = self
        self.action = #selector(fired)
        self.translatesAutoresizingMaskIntoConstraints = false
        self.font = NSFont.systemFont(ofSize: compact ? 11 : 12, weight: primary ? .semibold : .medium)
        self.bezelStyle = .rounded
        self.controlSize = compact ? .small : .regular
        if let symbol, let img = NSImage(systemSymbolName: symbol, accessibilityDescription: title) {
            let cfg = NSImage.SymbolConfiguration(pointSize: compact ? 10 : 11, weight: .medium)
            self.image = img.withSymbolConfiguration(cfg)
            self.imagePosition = title.isEmpty ? .imageOnly : .imageLeading
        }
        if primary {
            self.bezelColor = .controlAccentColor
        } else if destructive {
            self.hasDestructiveAction = true
        }
    }

    @objc private func fired() { onPress?() }
}

private enum MenuBarState {
    case idle
    case working
    case waiting
    case stopped
}

final class MenuBarController: NSObject, NSWindowDelegate {
    var onOpen: ((String) -> Void)?
    var onOpenMain: (() -> Void)?
    var onQuickSwitcher: (() -> Void)?
    var onRefresh: (() -> Void)?

    private let cursorAX: CursorAXBridge
    private let claudeAX: ClaudeAXBridge
    private var statusItem: NSStatusItem?
    private let dotView = NSView()
    private let panel: MenuBarPopoverPanel
    private let popoverVC = MenuBarPopoverViewController()
    private var globalClickMonitor: Any?
    private var localClickMonitor: Any?
    private var spaceObserver: NSObjectProtocol?

    private var badgeCount = 0
    private var runningCount = 0
    private var needsYouItems: [NeedsYouRow] = []
    private var runningThreads: [CompactThreadRow] = []
    private var busyKeys: Set<String> = []
    private var fetchInflight = false
    private var appearanceMode = "dark"
    private var isPopoverShown: Bool { panel.isVisible }

    init(cursorAX: CursorAXBridge, claudeAX: ClaudeAXBridge) {
        self.cursorAX = cursorAX
        self.claudeAX = claudeAX
        self.panel = MenuBarPopoverPanel(
            contentRect: NSRect(x: 0, y: 0, width: 344, height: 420),
            styleMask: [.borderless, .nonactivatingPanel],
            backing: .buffered,
            defer: false
        )
        super.init()
    }

    deinit {
        removeDismissMonitors()
    }

    func start() {
        guard statusItem == nil else { return }
        let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        statusItem = item
        if let button = item.button {
            let cfg = NSImage.SymbolConfiguration(pointSize: 13.5, weight: .medium)
            let img = NSImage(systemSymbolName: "terminal", accessibilityDescription: "Agent Monitor")?.withSymbolConfiguration(cfg)
            img?.isTemplate = true
            button.image = img
            button.imagePosition = .imageLeading
            button.target = self
            button.action = #selector(togglePopover(_:))
            button.toolTip = "Agent Monitor"

            dotView.translatesAutoresizingMaskIntoConstraints = false
            dotView.wantsLayer = true
            dotView.layer?.cornerRadius = 3
            dotView.layer?.borderWidth = 0.75
            dotView.layer?.borderColor = NSColor.black.withAlphaComponent(0.28).cgColor
            dotView.isHidden = true
            button.addSubview(dotView)
            NSLayoutConstraint.activate([
                dotView.widthAnchor.constraint(equalToConstant: 6),
                dotView.heightAnchor.constraint(equalToConstant: 6),
                dotView.leadingAnchor.constraint(equalTo: button.leadingAnchor, constant: 16),
                dotView.topAnchor.constraint(equalTo: button.topAnchor, constant: 3),
            ])
        }

        panel.isReleasedWhenClosed = false
        panel.isFloatingPanel = true
        panel.hidesOnDeactivate = false
        panel.becomesKeyOnlyIfNeeded = false
        panel.level = .statusBar
        // No .stationary: macOS 26 pins stationary panels to Desktop instead of active Spaces.
        panel.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .ignoresCycle]
        panel.isOpaque = false
        panel.backgroundColor = .clear
        panel.hasShadow = true
        panel.delegate = self
        panel.onClose = { [weak self] in self?.closePopover() }
        panel.contentViewController = popoverVC
        popoverVC.onRefreshRequested = { [weak self] in self?.fetchFreshState() }
        popoverVC.onOpenPath = { [weak self] path in
            self?.closePopover()
            self?.onOpen?(path)
        }
        popoverVC.onOpenMain = { [weak self] in
            self?.closePopover()
            self?.onOpenMain?()
        }
        popoverVC.onQuickSwitcher = { [weak self] in
            self?.closePopover()
            self?.onQuickSwitcher?()
        }
        popoverVC.onQuit = { NSApp.terminate(nil) }
        popoverVC.onEnableAccessibility = { [weak self] in
            self?.closePopover()
            CursorAXBridge.promptAccessibility()
        }
        popoverVC.onAllow = { [weak self] row in self?.handleAllow(row) }
        popoverVC.onDeny = { [weak self] row in self?.handleDeny(row) }
        popoverVC.onResume = { [weak self] row in self?.handleCursorStopAction(row, action: "resume") }
        popoverVC.onDismissStop = { [weak self] row in self?.handleCursorStopAction(row, action: "dismiss-stop") }
        popoverVC.onDismissError = { [weak self] row in self?.handleDismissError(row) }
        popoverVC.onStopThread = { [weak self] thread in self?.handleStopThread(thread) }

        applyAppearance(appearanceMode)
        updateStatusButton()
    }

    func stop() {
        closePopover()
        if let item = statusItem {
            NSStatusBar.system.removeStatusItem(item)
            statusItem = nil
        }
    }

    func applyAppearance(_ mode: String) {
        appearanceMode = mode
        let app: NSAppearance? = mode == "light" ? NSAppearance(named: .aqua) : mode == "dark" ? NSAppearance(named: .darkAqua) : nil
        panel.appearance = app
        if popoverVC.isViewLoaded { popoverVC.view.appearance = app }
    }

    func updateBadge(_ n: Int) {
        badgeCount = max(0, n)
        updateStatusButton()
    }

    func updateNeedsYou(items: [NeedsYouRow], count: Int) {
        needsYouItems = items
        badgeCount = max(0, count)
        updateStatusButton()
        if isPopoverShown { renderPopover() }
    }

    func updateRunningCount(_ count: Int) {
        runningCount = max(0, count)
        updateStatusButton()
    }

    func refreshIfOpen() {
        if isPopoverShown { fetchFreshState() }
    }

    @objc private func togglePopover(_ sender: Any?) {
        if isPopoverShown {
            closePopover()
            return
        }
        guard statusItem?.button != nil else { return }
        renderPopover()
        panel.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .ignoresCycle]
        panel.level = .statusBar
        // Never activate the app: that can switch away from another app's full-screen Space.
        panel.makeKeyAndOrderFront(nil)
        installDismissMonitors()
        fetchFreshState()
    }

    func closePopover() {
        removeDismissMonitors()
        if panel.isVisible { panel.orderOut(nil) }
    }

    private func activeScreen() -> NSScreen? {
        let mouse = NSEvent.mouseLocation
        if let screen = NSScreen.screens.first(where: { NSMouseInRect(mouse, $0.frame, false) }) {
            return screen
        }
        return statusItem?.button?.window?.screen ?? NSScreen.main ?? NSScreen.screens.first
    }

    private func positionPanel(height: CGFloat) {
        let width: CGFloat = 344
        guard let screen = activeScreen() else {
            panel.setContentSize(NSSize(width: width, height: height))
            return
        }
        let barHeight = max(
            screen.frame.maxY - screen.visibleFrame.maxY,
            screen.safeAreaInsets.top,
            NSStatusBar.system.thickness
        )
        let maxHeight = max(240, screen.frame.height - barHeight - 20)
        let clampedH = min(height, maxHeight)
        var topY = screen.frame.maxY - barHeight - 6
        var centerX = screen.frame.midX
        if let button = statusItem?.button, let btnWin = button.window {
            let btnRect = btnWin.convertToScreen(button.convert(button.bounds, to: nil))
            if btnRect.width > 0, screen.frame.intersects(btnRect) {
                centerX = btnRect.midX
                if btnRect.minY > screen.frame.maxY - 80 {
                    topY = min(topY, btnRect.minY - 4)
                }
            }
        }
        let minX = screen.frame.minX + 8
        let maxX = max(minX, screen.frame.maxX - width - 8)
        let originX = min(max(centerX - width / 2, minX), maxX).rounded()
        let originY = max(screen.frame.minY + 8, (topY - clampedH).rounded())
        panel.setFrame(NSRect(x: originX, y: originY, width: width, height: clampedH), display: true)
        panel.invalidateShadow()
    }

    private func installDismissMonitors() {
        removeDismissMonitors()
        globalClickMonitor = NSEvent.addGlobalMonitorForEvents(
            matching: [.leftMouseDown, .rightMouseDown, .otherMouseDown]
        ) { [weak self] _ in
            guard let self, self.panel.isVisible else { return }
            let loc = NSEvent.mouseLocation
            if self.panel.frame.contains(loc) { return }
            if let button = self.statusItem?.button, let btnWin = button.window {
                let btnRect = btnWin.convertToScreen(button.convert(button.bounds, to: nil))
                if btnRect.contains(loc) { return }
            }
            self.closePopover()
        }
        localClickMonitor = NSEvent.addLocalMonitorForEvents(
            matching: [.leftMouseDown, .rightMouseDown, .otherMouseDown]
        ) { [weak self] event in
            guard let self, self.panel.isVisible else { return event }
            if event.window === self.panel || event.window === self.statusItem?.button?.window {
                return event
            }
            self.closePopover()
            return event
        }
        spaceObserver = NSWorkspace.shared.notificationCenter.addObserver(
            forName: NSWorkspace.activeSpaceDidChangeNotification,
            object: nil,
            queue: .main
        ) { [weak self] _ in
            self?.closePopover()
        }
    }

    private func removeDismissMonitors() {
        if let m = globalClickMonitor {
            NSEvent.removeMonitor(m)
            globalClickMonitor = nil
        }
        if let m = localClickMonitor {
            NSEvent.removeMonitor(m)
            localClickMonitor = nil
        }
        if let o = spaceObserver {
            NSWorkspace.shared.notificationCenter.removeObserver(o)
            spaceObserver = nil
        }
    }

    private func currentState() -> MenuBarState {
        let hasStopped = needsYouItems.contains { isStoppedCursor($0) || $0.kind == "error" }
        if hasStopped { return .stopped }
        if badgeCount > 0 || !needsYouItems.isEmpty { return .waiting }
        if runningCount > 0 || !runningThreads.isEmpty { return .working }
        return .idle
    }

    private func updateStatusButton() {
        guard let button = statusItem?.button else { return }
        button.title = badgeCount > 0 ? " \(badgeCount)" : ""
        let st = currentState()
        switch st {
        case .stopped:
            dotView.isHidden = false
            dotView.layer?.backgroundColor = NSColor.systemRed.cgColor
        case .waiting:
            dotView.isHidden = false
            dotView.layer?.backgroundColor = NSColor.systemOrange.cgColor
        case .working:
            dotView.isHidden = false
            dotView.layer?.backgroundColor = NSColor.systemBlue.cgColor
        case .idle:
            dotView.isHidden = true
        }
        var parts: [String] = []
        let stoppedN = needsYouItems.filter { isStoppedCursor($0) }.count
        if stoppedN > 0 { parts.append("\(stoppedN) stopped") }
        if badgeCount > 0 { parts.append("\(badgeCount) waiting") }
        let activeN = max(runningCount, runningThreads.count)
        if activeN > 0 { parts.append("\(activeN) running") }
        button.toolTip = parts.isEmpty ? "Agent Monitor: idle" : "Agent Monitor: " + parts.joined(separator: ", ")
    }

    private func fetchFreshState() {
        guard !fetchInflight else { return }
        fetchInflight = true
        let group = DispatchGroup()
        var freshNeeds: NeedsYouList?
        var freshThreads: CompactThreadsResponse?

        group.enter()
        getDaemonJSON("/api/needs-you", timeout: 6) { (res: NeedsYouList?) in
            freshNeeds = res
            group.leave()
        }

        group.enter()
        getDaemonJSON("/api/v3/threads?compact=1&driven=1&days=7&limit=100", timeout: 6) { (res: CompactThreadsResponse?) in
            freshThreads = res
            group.leave()
        }

        group.notify(queue: .main) { [weak self] in
            guard let self else { return }
            self.fetchInflight = false
            if let freshNeeds {
                self.needsYouItems = freshNeeds.items
                AppDelegate.setBadge(freshNeeds.count ?? freshNeeds.items.count)
            }
            if let freshThreads {
                self.runningThreads = freshThreads.threads.filter { isThreadRunning($0) }
                self.runningCount = self.runningThreads.count
            }
            self.updateStatusButton()
            if self.isPopoverShown { self.renderPopover() }
        }
    }

    private func bridgeHealthSnapshot() -> MenuBarBridgeHealth {
        let trusted = CursorAXBridge.isTrusted
        let cursorText = bridgeStatusLabel(polling: cursorAX.isPolling, connected: cursorAX.isConnected, appRunning: cursorAX.isAppRunning, trusted: trusted)
        let claudeText = bridgeStatusLabel(polling: claudeAX.isPolling, connected: claudeAX.isConnected, appRunning: claudeAX.isAppRunning, trusted: trusted)
        return MenuBarBridgeHealth(
            axTrusted: trusted,
            cursorStatus: cursorText,
            cursorOK: trusted && cursorAX.isConnected && cursorAX.isAppRunning,
            claudeStatus: claudeText,
            claudeOK: trusted && claudeAX.isConnected && claudeAX.isAppRunning
        )
    }

    private func bridgeStatusLabel(polling: Bool, connected: Bool, appRunning: Bool, trusted: Bool) -> String {
        if !polling { return "Remote" }
        if !trusted { return "Needs AX" }
        if !connected { return "Offline" }
        return appRunning ? "Ready" : "Standby"
    }

    private func renderPopover() {
        let stopped = needsYouItems.filter { isStoppedCursor($0) }
        let pending = needsYouItems.filter { !isStoppedCursor($0) }
        let snapshot = MenuBarSnapshot(
            stopped: stopped,
            pending: pending,
            running: Array(runningThreads.prefix(8)),
            busyKeys: busyKeys,
            health: bridgeHealthSnapshot()
        )
        let desiredHeight = popoverVC.render(snapshot)
        positionPanel(height: desiredHeight)
    }

    // MARK: Actions

    private func markBusy(_ key: String, on: Bool) {
        if on { busyKeys.insert(key) } else { busyKeys.remove(key) }
        if isPopoverShown { renderPopover() }
    }

    private func finishAction(_ key: String, ok: Bool) {
        busyKeys.remove(key)
        if !ok { NSSound.beep() }
        onRefresh?()
        if isPopoverShown { fetchFreshState() }
    }

    private func handleAllow(_ row: NeedsYouRow) {
        if let approval = row.approval {
            markBusy(row.key, on: true)
            TouchIDGate.confirm("approve an agent request") { [weak self] ok in
                guard let self else { return }
                guard ok else { self.markBusy(row.key, on: false); return }
                postDaemonJSON("/api/approvals/\(encodePathSegment(approval.id))/decide", body: ["behavior": "allow", "surface": "mac"]) { ok in
                    self.finishAction(row.key, ok: ok)
                }
            }
            return
        }
        if let mcp = row.mcp {
            markBusy(row.key, on: true)
            TouchIDGate.confirm("approve an agent request") { [weak self] ok in
                guard let self else { return }
                guard ok else { self.markBusy(row.key, on: false); return }
                postDaemonJSON("/api/permission/\(encodePathSegment(mcp.id))/respond", body: ["behavior": "allow"]) { ok in
                    self.finishAction(row.key, ok: ok)
                }
            }
            return
        }
        if let sid = row.sessionId, !sid.isEmpty, let pk = row.promptKey, !pk.isEmpty {
            markBusy(row.key, on: true)
            TouchIDGate.confirm("approve an agent request") { [weak self] ok in
                guard let self else { return }
                guard ok else { self.markBusy(row.key, on: false); return }
                postDaemonJSON("/api/session/prompt/\(encodePathSegment(sid))", body: ["answer": "yes", "key": pk]) { ok in
                    self.finishAction(row.key, ok: ok)
                }
            }
        }
    }

    private func handleDeny(_ row: NeedsYouRow) {
        if let approval = row.approval {
            markBusy(row.key, on: true)
            postDaemonJSON("/api/approvals/\(encodePathSegment(approval.id))/decide", body: ["behavior": "deny", "message": "Denied from menu bar.", "surface": "mac"]) { [weak self] ok in
                self?.finishAction(row.key, ok: ok)
            }
            return
        }
        if let mcp = row.mcp {
            markBusy(row.key, on: true)
            postDaemonJSON("/api/permission/\(encodePathSegment(mcp.id))/respond", body: ["behavior": "deny", "message": "Denied from menu bar."]) { [weak self] ok in
                self?.finishAction(row.key, ok: ok)
            }
            return
        }
        if let sid = row.sessionId, !sid.isEmpty, let pk = row.promptKey, !pk.isEmpty {
            markBusy(row.key, on: true)
            postDaemonJSON("/api/session/prompt/\(encodePathSegment(sid))", body: ["answer": "no", "key": pk]) { [weak self] ok in
                self?.finishAction(row.key, ok: ok)
            }
        }
    }

    private func handleCursorStopAction(_ row: NeedsYouRow, action: String) {
        let raw = extractCursorRawID(promptKey: row.promptKey, sessionId: row.sessionId, threadId: row.threadId)
        guard !raw.isEmpty else { NSSound.beep(); return }
        markBusy(row.key, on: true)
        postDaemonJSON("/api/cursor/chat/\(encodePathSegment(raw))/\(action)", body: [:]) { [weak self] ok in
            self?.finishAction(row.key, ok: ok)
        }
    }

    private func handleDismissError(_ row: NeedsYouRow) {
        guard let tid = row.threadId, !tid.isEmpty else { NSSound.beep(); return }
        markBusy(row.key, on: true)
        postDaemonJSON("/api/orch/threads/\(encodePathSegment(tid))/settle", body: ["settled": true]) { [weak self] ok in
            self?.finishAction(row.key, ok: ok)
        }
    }

    private func handleStopThread(_ thread: CompactThreadRow) {
        let key = "stop:" + thread.id
        let latestSession = thread.sessions?.last ?? thread.id
        markBusy(key, on: true)
        if thread.kind == "driven" || thread.id.hasPrefix("ot_") || latestSession.hasPrefix("ot_") {
            let tid = thread.drivenId?.isEmpty == false ? thread.drivenId! : (thread.id.hasPrefix("ot_") ? thread.id : latestSession)
            postDaemonJSON("/api/orch/threads/\(encodePathSegment(tid))/interrupt", body: [:]) { [weak self] ok in
                self?.finishAction(key, ok: ok)
            }
            return
        }
        // Route stop by server capabilities so Cursor CLI and Claude Desktop do not misroute by prefix.
        getDaemonJSON("/api/thread/\(encodePathSegment(latestSession))/capabilities", timeout: 5) { [weak self] (cap: ThreadCapabilitiesKind?) in
            guard let self = self else { return }
            let endpoint: String
            switch cap?.kind {
            case "driven":
                let tid = (cap?.threadId?.isEmpty == false ? cap?.threadId : nil) ?? latestSession
                endpoint = "/api/orch/threads/\(encodePathSegment(tid))/interrupt"
            case "cursor-desktop":
                let raw = extractCursorRawID(promptKey: nil, sessionId: latestSession, threadId: thread.id)
                endpoint = "/api/cursor/chat/\(encodePathSegment(raw))/stop"
            case "claude-desktop":
                endpoint = "/api/claude-desk/chat/\(encodePathSegment(latestSession))/stop"
            case "watched-cli", "cursor-cli":
                endpoint = "/api/session/cancel/\(encodePathSegment(latestSession))"
            default:
                if latestSession.hasPrefix("claude:local_") || latestSession.hasPrefix("claude-desk:") {
                    endpoint = "/api/claude-desk/chat/\(encodePathSegment(latestSession))/stop"
                } else {
                    endpoint = "/api/session/cancel/\(encodePathSegment(latestSession))"
                }
            }
            postDaemonJSON(endpoint, body: [:]) { [weak self] ok in
                self?.finishAction(key, ok: ok)
            }
        }
    }
}

private struct ThreadCapabilitiesKind: Decodable {
    let kind: String?
    let threadId: String?
}

private func isStoppedCursor(_ row: NeedsYouRow) -> Bool {
    (row.promptKey ?? "").hasPrefix("cursor-resume:")
}

private func isThreadRunning(_ t: CompactThreadRow) -> Bool {
    t.phase == "working" || t.state == "running" || t.status == "running"
}

private struct MenuBarBridgeHealth {
    let axTrusted: Bool
    let cursorStatus: String
    let cursorOK: Bool
    let claudeStatus: String
    let claudeOK: Bool
}

private struct MenuBarSnapshot {
    let stopped: [NeedsYouRow]
    let pending: [NeedsYouRow]
    let running: [CompactThreadRow]
    let busyKeys: Set<String>
    let health: MenuBarBridgeHealth
}

private final class MenuBarPopoverViewController: NSViewController {
    var onRefreshRequested: (() -> Void)?
    var onOpenPath: ((String) -> Void)?
    var onOpenMain: (() -> Void)?
    var onQuickSwitcher: (() -> Void)?
    var onQuit: (() -> Void)?
    var onEnableAccessibility: (() -> Void)?
    var onAllow: ((NeedsYouRow) -> Void)?
    var onDeny: ((NeedsYouRow) -> Void)?
    var onResume: ((NeedsYouRow) -> Void)?
    var onDismissStop: ((NeedsYouRow) -> Void)?
    var onDismissError: ((NeedsYouRow) -> Void)?
    var onStopThread: ((CompactThreadRow) -> Void)?

    private let effectView = NSVisualEffectView()
    private let summaryLabel = NSTextField(labelWithString: "All quiet")
    private let scrollView = NSScrollView()
    private let docView = FlippedStackHost()
    private let bodyStack = NSStackView()

    override func loadView() {
        effectView.material = .popover
        effectView.blendingMode = .behindWindow
        effectView.state = .active
        effectView.wantsLayer = true
        effectView.layer?.cornerRadius = 12
        effectView.layer?.cornerCurve = .continuous
        effectView.layer?.masksToBounds = true
        effectView.layer?.borderWidth = 1
        effectView.layer?.borderColor = NSColor.separatorColor.withAlphaComponent(0.35).cgColor
        effectView.frame = NSRect(x: 0, y: 0, width: 344, height: 420)
        view = effectView
        buildLayout()
    }

    private func buildLayout() {
        let header = NSView()
        header.translatesAutoresizingMaskIntoConstraints = false
        effectView.addSubview(header)

        let title = NSTextField(labelWithString: "Agent Monitor")
        title.translatesAutoresizingMaskIntoConstraints = false
        title.font = NSFont.systemFont(ofSize: 13, weight: .semibold)
        title.textColor = .labelColor
        header.addSubview(title)

        summaryLabel.translatesAutoresizingMaskIntoConstraints = false
        summaryLabel.font = NSFont.systemFont(ofSize: 11.5, weight: .medium)
        summaryLabel.textColor = .secondaryLabelColor
        header.addSubview(summaryLabel)

        let refreshBtn = ClosureButton(title: "", symbol: "arrow.clockwise", compact: true) { [weak self] in
            self?.onRefreshRequested?()
        }
        refreshBtn.isBordered = false
        refreshBtn.toolTip = "Refresh"
        header.addSubview(refreshBtn)

        let topDiv = makeDivider()
        effectView.addSubview(topDiv)

        scrollView.translatesAutoresizingMaskIntoConstraints = false
        scrollView.drawsBackground = false
        scrollView.borderType = .noBorder
        scrollView.hasVerticalScroller = true
        scrollView.autohidesScrollers = true
        effectView.addSubview(scrollView)

        docView.frame = NSRect(x: 0, y: 0, width: 344, height: 340)
        docView.autoresizingMask = [.width]
        scrollView.documentView = docView

        bodyStack.translatesAutoresizingMaskIntoConstraints = false
        bodyStack.orientation = .vertical
        bodyStack.alignment = .leading
        bodyStack.spacing = 10
        bodyStack.edgeInsets = NSEdgeInsets(top: 10, left: 12, bottom: 10, right: 12)
        docView.addSubview(bodyStack)

        let botDiv = makeDivider()
        effectView.addSubview(botDiv)

        let footer = NSStackView()
        footer.translatesAutoresizingMaskIntoConstraints = false
        footer.orientation = .horizontal
        footer.alignment = .centerY
        footer.spacing = 6
        footer.edgeInsets = NSEdgeInsets(top: 8, left: 12, bottom: 8, right: 12)
        effectView.addSubview(footer)

        let openBtn = ClosureButton(title: "Open Agent Monitor", compact: true) { [weak self] in self?.onOpenMain?() }
        let switchBtn = ClosureButton(title: "Quick Switcher", compact: true) { [weak self] in self?.onQuickSwitcher?() }
        let spacer = NSView()
        spacer.translatesAutoresizingMaskIntoConstraints = false
        let quitBtn = ClosureButton(title: "Quit", compact: true) { [weak self] in self?.onQuit?() }
        footer.addArrangedSubview(openBtn)
        footer.addArrangedSubview(switchBtn)
        footer.addArrangedSubview(spacer)
        footer.addArrangedSubview(quitBtn)

        NSLayoutConstraint.activate([
            header.topAnchor.constraint(equalTo: effectView.topAnchor),
            header.leadingAnchor.constraint(equalTo: effectView.leadingAnchor),
            header.trailingAnchor.constraint(equalTo: effectView.trailingAnchor),
            header.heightAnchor.constraint(equalToConstant: 40),

            title.leadingAnchor.constraint(equalTo: header.leadingAnchor, constant: 14),
            title.centerYAnchor.constraint(equalTo: header.centerYAnchor),

            summaryLabel.leadingAnchor.constraint(equalTo: title.trailingAnchor, constant: 8),
            summaryLabel.centerYAnchor.constraint(equalTo: header.centerYAnchor),

            refreshBtn.trailingAnchor.constraint(equalTo: header.trailingAnchor, constant: -10),
            refreshBtn.centerYAnchor.constraint(equalTo: header.centerYAnchor),
            refreshBtn.widthAnchor.constraint(equalToConstant: 24),
            refreshBtn.heightAnchor.constraint(equalToConstant: 24),

            topDiv.topAnchor.constraint(equalTo: header.bottomAnchor),
            topDiv.leadingAnchor.constraint(equalTo: effectView.leadingAnchor),
            topDiv.trailingAnchor.constraint(equalTo: effectView.trailingAnchor),
            topDiv.heightAnchor.constraint(equalToConstant: 1),

            scrollView.topAnchor.constraint(equalTo: topDiv.bottomAnchor),
            scrollView.leadingAnchor.constraint(equalTo: effectView.leadingAnchor),
            scrollView.trailingAnchor.constraint(equalTo: effectView.trailingAnchor),
            scrollView.bottomAnchor.constraint(equalTo: botDiv.topAnchor),

            bodyStack.topAnchor.constraint(equalTo: docView.topAnchor),
            bodyStack.leadingAnchor.constraint(equalTo: docView.leadingAnchor),
            bodyStack.trailingAnchor.constraint(equalTo: docView.trailingAnchor),

            botDiv.leadingAnchor.constraint(equalTo: effectView.leadingAnchor),
            botDiv.trailingAnchor.constraint(equalTo: effectView.trailingAnchor),
            botDiv.bottomAnchor.constraint(equalTo: footer.topAnchor),
            botDiv.heightAnchor.constraint(equalToConstant: 1),

            footer.leadingAnchor.constraint(equalTo: effectView.leadingAnchor),
            footer.trailingAnchor.constraint(equalTo: effectView.trailingAnchor),
            footer.bottomAnchor.constraint(equalTo: effectView.bottomAnchor),
            footer.heightAnchor.constraint(equalToConstant: 40),
        ])
    }

    func render(_ snap: MenuBarSnapshot) -> CGFloat {
        _ = view
        for sub in bodyStack.arrangedSubviews {
            bodyStack.removeArrangedSubview(sub)
            sub.removeFromSuperview()
        }

        var summaryParts: [String] = []
        if !snap.stopped.isEmpty { summaryParts.append("\(snap.stopped.count) stopped") }
        if !snap.pending.isEmpty { summaryParts.append("\(snap.pending.count) waiting") }
        if !snap.running.isEmpty { summaryParts.append("\(snap.running.count) running") }
        summaryLabel.stringValue = summaryParts.isEmpty ? "All quiet" : summaryParts.joined(separator: "  ")

        if !snap.stopped.isEmpty {
            addSectionHeader("STOPPED SESSIONS")
            for row in snap.stopped { addStoppedCard(row, busy: snap.busyKeys.contains(row.key)) }
        }

        if !snap.pending.isEmpty {
            addSectionHeader("NEEDS YOU")
            for row in snap.pending { addPendingCard(row, busy: snap.busyKeys.contains(row.key)) }
        }

        if !snap.running.isEmpty {
            addSectionHeader("ACTIVE SESSIONS")
            for thread in snap.running { addRunningCard(thread, busy: snap.busyKeys.contains("stop:" + thread.id)) }
        }

        if snap.stopped.isEmpty && snap.pending.isEmpty && snap.running.isEmpty {
            let empty = NSTextField(labelWithString: "No pending requests or running agents.")
            empty.font = NSFont.systemFont(ofSize: 12)
            empty.textColor = .secondaryLabelColor
            bodyStack.addArrangedSubview(empty)
        }

        addSectionHeader("BRIDGE HEALTH")
        addBridgeHealthCard(snap.health)

        let w = scrollView.contentSize.width > 0 ? scrollView.contentSize.width : 344
        docView.frame.size.width = w
        docView.layoutSubtreeIfNeeded()
        let stackH = bodyStack.fittingSize.height
        let desiredH = min(max(stackH + 82, 240), 540)
        let scrollH = max(0, desiredH - 82)
        docView.frame = NSRect(x: 0, y: 0, width: w, height: max(stackH, scrollH))
        return desiredH
    }

    private func addSectionHeader(_ text: String) {
        let lbl = NSTextField(labelWithString: text)
        lbl.font = NSFont.systemFont(ofSize: 10, weight: .semibold)
        lbl.textColor = .tertiaryLabelColor
        bodyStack.addArrangedSubview(lbl)
    }

    private func makeCard() -> NSStackView {
        let card = NSStackView()
        card.translatesAutoresizingMaskIntoConstraints = false
        card.orientation = .vertical
        card.alignment = .leading
        card.spacing = 6
        card.edgeInsets = NSEdgeInsets(top: 8, left: 10, bottom: 8, right: 10)
        card.wantsLayer = true
        card.layer?.cornerRadius = 10
        card.layer?.cornerCurve = .continuous
        card.layer?.backgroundColor = NSColor.labelColor.withAlphaComponent(0.05).cgColor
        card.layer?.borderWidth = 1
        card.layer?.borderColor = NSColor.separatorColor.withAlphaComponent(0.35).cgColor
        bodyStack.addArrangedSubview(card)
        card.widthAnchor.constraint(equalTo: bodyStack.widthAnchor, constant: -24).isActive = true
        return card
    }

    private func rowPath(_ row: NeedsYouRow) -> String {
        if let tid = row.threadId, !tid.isEmpty { return "/w/" + encodePathSegment(tid) }
        if let sid = row.sessionId, !sid.isEmpty { return "/w/" + encodePathSegment(sid) }
        return "/needs"
    }

    private func addStoppedCard(_ row: NeedsYouRow, busy: Bool) {
        let card = makeCard()
        let title = (row.title?.isEmpty == false ? row.title! : shortProjectName(row.cwd)).isEmpty ? "Cursor chat" : (row.title?.isEmpty == false ? row.title! : shortProjectName(row.cwd))
        let top = makeTitleRow(dotColor: .systemRed, title: title, badge: "Cursor")
        card.addArrangedSubview(top)
        top.widthAnchor.constraint(equalTo: card.widthAnchor, constant: -20).isActive = true

        let reason = (row.message ?? "Agent stopped with an error").split(separator: "\n").first.map(String.init) ?? "Agent stopped"
        let sub = makeSubtitle(reason)
        card.addArrangedSubview(sub)
        sub.widthAnchor.constraint(equalTo: card.widthAnchor, constant: -20).isActive = true

        let acts = NSStackView()
        acts.orientation = .horizontal
        acts.spacing = 6
        let resumeBtn = ClosureButton(title: busy ? "Working..." : "Resume", primary: true, compact: true) { [weak self] in
            self?.onResume?(row)
        }
        resumeBtn.isEnabled = !busy && (row.answerable != false)
        let dismissBtn = ClosureButton(title: "Dismiss", compact: true) { [weak self] in
            self?.onDismissStop?(row)
        }
        dismissBtn.isEnabled = !busy
        let openBtn = ClosureButton(title: "Open", compact: true) { [weak self] in
            guard let self else { return }
            self.onOpenPath?(self.rowPath(row))
        }
        acts.addArrangedSubview(resumeBtn)
        acts.addArrangedSubview(dismissBtn)
        acts.addArrangedSubview(openBtn)
        card.addArrangedSubview(acts)
    }

    private func addPendingCard(_ row: NeedsYouRow, busy: Bool) {
        let card = makeCard()
        let rawTitle = row.title?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let title = !rawTitle.isEmpty ? rawTitle : (shortProjectName(row.cwd).isEmpty ? "Pending request" : shortProjectName(row.cwd))
        let agent = (row.approval?.agent ?? row.agent ?? row.kind ?? "").capitalized
        let top = makeTitleRow(dotColor: row.kind == "error" ? .systemRed : .systemOrange, title: title, badge: agent)
        card.addArrangedSubview(top)
        top.widthAnchor.constraint(equalTo: card.widthAnchor, constant: -20).isActive = true

        let detail = row.approval?.summary ?? row.mcp?.summary ?? row.message ?? row.approval?.toolName ?? row.mcp?.toolName ?? "Waiting for your response"
        let firstLine = detail.split(separator: "\n").first.map(String.init) ?? detail
        let sub = makeSubtitle(firstLine)
        card.addArrangedSubview(sub)
        sub.widthAnchor.constraint(equalTo: card.widthAnchor, constant: -20).isActive = true

        let acts = NSStackView()
        acts.orientation = .horizontal
        acts.spacing = 6

        let isApprovalQuestion = (row.approval?.kind ?? "").lowercased() == "question"
        let canInlineApprove = (row.approval != nil && !isApprovalQuestion)
            || row.mcp != nil
            || (row.kind == "prompt" && row.answerable == true && !(row.promptKey ?? "").isEmpty && !(row.sessionId ?? "").isEmpty)

        if canInlineApprove {
            let allowBtn = ClosureButton(title: busy ? "Working..." : "Allow", primary: true, compact: true) { [weak self] in
                self?.onAllow?(row)
            }
            allowBtn.isEnabled = !busy
            let denyBtn = ClosureButton(title: "Deny", destructive: true, compact: true) { [weak self] in
                self?.onDeny?(row)
            }
            denyBtn.isEnabled = !busy
            acts.addArrangedSubview(allowBtn)
            acts.addArrangedSubview(denyBtn)
        } else if row.kind == "error", let tid = row.threadId, !tid.isEmpty {
            let dismissBtn = ClosureButton(title: "Dismiss", compact: true) { [weak self] in
                self?.onDismissError?(row)
            }
            dismissBtn.isEnabled = !busy
            acts.addArrangedSubview(dismissBtn)
        }

        let openBtn = ClosureButton(title: "Open", compact: true) { [weak self] in
            guard let self else { return }
            self.onOpenPath?(self.rowPath(row))
        }
        acts.addArrangedSubview(openBtn)
        card.addArrangedSubview(acts)
    }

    private func addRunningCard(_ thread: CompactThreadRow, busy: Bool) {
        let card = makeCard()
        let title = firstNonEmpty(thread.display, thread.title, thread.repo, shortProjectName(thread.cwd), thread.id)
        let agent = (thread.tools?.first ?? thread.kind ?? "agent").capitalized
        let top = makeTitleRow(dotColor: .systemBlue, title: title, badge: agent)
        card.addArrangedSubview(top)
        top.widthAnchor.constraint(equalTo: card.widthAnchor, constant: -20).isActive = true

        let activity = firstNonEmpty(thread.liveActivity, thread.repo, shortProjectName(thread.cwd), "Running")
        let sub = makeSubtitle(activity)
        card.addArrangedSubview(sub)
        sub.widthAnchor.constraint(equalTo: card.widthAnchor, constant: -20).isActive = true

        let acts = NSStackView()
        acts.orientation = .horizontal
        acts.spacing = 6
        let openBtn = ClosureButton(title: "Open", compact: true) { [weak self] in
            self?.onOpenPath?("/w/" + encodePathSegment(thread.id))
        }
        let stopBtn = ClosureButton(title: busy ? "Stopping..." : "Stop", destructive: true, compact: true) { [weak self] in
            self?.onStopThread?(thread)
        }
        stopBtn.isEnabled = !busy
        acts.addArrangedSubview(openBtn)
        acts.addArrangedSubview(stopBtn)
        card.addArrangedSubview(acts)
    }

    private func addBridgeHealthCard(_ h: MenuBarBridgeHealth) {
        let card = makeCard()
        card.spacing = 5
        card.addArrangedSubview(makeHealthLine("Accessibility", value: h.axTrusted ? "Granted" : "Not granted", ok: h.axTrusted))
        card.addArrangedSubview(makeHealthLine("Cursor Desktop", value: h.cursorStatus, ok: h.cursorOK))
        card.addArrangedSubview(makeHealthLine("Claude Desktop", value: h.claudeStatus, ok: h.claudeOK))

        let btnTitle = h.axTrusted ? "Accessibility Settings" : "Enable Accessibility"
        let axBtn = ClosureButton(title: btnTitle, symbol: "lock.shield", primary: !h.axTrusted, compact: true) { [weak self] in
            self?.onEnableAccessibility?()
        }
        card.addArrangedSubview(axBtn)
    }

    private func makeHealthLine(_ name: String, value: String, ok: Bool) -> NSStackView {
        let row = NSStackView()
        row.orientation = .horizontal
        row.alignment = .centerY
        row.spacing = 6

        let dot = NSView()
        dot.translatesAutoresizingMaskIntoConstraints = false
        dot.wantsLayer = true
        dot.layer?.cornerRadius = 3.5
        dot.layer?.backgroundColor = (ok ? NSColor.systemGreen : NSColor.systemOrange).cgColor
        dot.widthAnchor.constraint(equalToConstant: 7).isActive = true
        dot.heightAnchor.constraint(equalToConstant: 7).isActive = true

        let lhs = NSTextField(labelWithString: name)
        lhs.font = NSFont.systemFont(ofSize: 11.5, weight: .medium)
        lhs.textColor = .labelColor

        let rhs = NSTextField(labelWithString: value)
        rhs.font = NSFont.systemFont(ofSize: 11.5)
        rhs.textColor = .secondaryLabelColor

        row.addArrangedSubview(dot)
        row.addArrangedSubview(lhs)
        row.addArrangedSubview(rhs)
        return row
    }

    private func makeTitleRow(dotColor: NSColor, title: String, badge: String) -> NSStackView {
        let row = NSStackView()
        row.translatesAutoresizingMaskIntoConstraints = false
        row.orientation = .horizontal
        row.alignment = .centerY
        row.spacing = 6

        let dot = NSView()
        dot.translatesAutoresizingMaskIntoConstraints = false
        dot.wantsLayer = true
        dot.layer?.cornerRadius = 3.5
        dot.layer?.backgroundColor = dotColor.cgColor
        dot.widthAnchor.constraint(equalToConstant: 7).isActive = true
        dot.heightAnchor.constraint(equalToConstant: 7).isActive = true

        let lbl = NSTextField(labelWithString: title)
        lbl.font = NSFont.systemFont(ofSize: 12.5, weight: .semibold)
        lbl.textColor = .labelColor
        lbl.lineBreakMode = .byTruncatingTail
        lbl.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)

        row.addArrangedSubview(dot)
        row.addArrangedSubview(lbl)

        if !badge.isEmpty {
            let b = NSTextField(labelWithString: badge)
            b.font = NSFont.systemFont(ofSize: 10.5, weight: .medium)
            b.textColor = .secondaryLabelColor
            b.setContentHuggingPriority(.required, for: .horizontal)
            b.setContentCompressionResistancePriority(.required, for: .horizontal)
            row.addArrangedSubview(b)
        }
        return row
    }

    private func makeSubtitle(_ text: String) -> NSTextField {
        let lbl = NSTextField(labelWithString: text)
        lbl.translatesAutoresizingMaskIntoConstraints = false
        lbl.font = NSFont.systemFont(ofSize: 11.5)
        lbl.textColor = .secondaryLabelColor
        lbl.lineBreakMode = .byTruncatingTail
        lbl.maximumNumberOfLines = 2
        lbl.preferredMaxLayoutWidth = 300
        return lbl
    }

    private func makeDivider() -> NSView {
        let d = NSView()
        d.translatesAutoresizingMaskIntoConstraints = false
        d.wantsLayer = true
        d.layer?.backgroundColor = NSColor.separatorColor.withAlphaComponent(0.4).cgColor
        return d
    }

    private func firstNonEmpty(_ values: String?...) -> String {
        for v in values {
            let s = v?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            if !s.isEmpty { return s }
        }
        return ""
    }
}
