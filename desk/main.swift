// AgentMonitor: the Workspace in its own Mac window, with a Dock badge and native notifications.
import Cocoa
import WebKit

let kBase: String = {
    let env = ProcessInfo.processInfo.environment["AGENT_MONITOR_URL"] ?? ""
    return env.isEmpty ? "http://127.0.0.1:7777" : env.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
}()
// AGENT_MONITOR_TOKEN is a device token (amd_...) for a remote daemon; sent as a Bearer header and the am_device cookie.
let kToken = (ProcessInfo.processInfo.environment["AGENT_MONITOR_TOKEN"] ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
let kBaseURL = URL(string: kBase)
let kHost = kBaseURL?.host ?? "127.0.0.1"
// AGENT_MONITOR_DEBUG=1 turns on the Web Inspector.
let kDebug = ProcessInfo.processInfo.environment["AGENT_MONITOR_DEBUG"] == "1"

private func port(_ u: URL) -> Int? { u.port ?? ["http": 80, "https": 443][u.scheme?.lowercased() ?? ""] }
private func loopback(_ h: String?) -> Bool { h == "localhost" || h == "127.0.0.1" }

// A daemon URL has kBase's scheme, host and port; localhost and 127.0.0.1 count as one host only on that port.
func isDaemon(_ u: URL) -> Bool {
    guard let b = kBaseURL, u.scheme?.lowercased() == b.scheme?.lowercased(), port(u) == port(b) else { return false }
    let h = u.host?.lowercased(), bh = b.host?.lowercased()
    return h == bh || (loopback(h) && loopback(bh))
}

// Path, query and fragment of a URL, still percent-encoded.
func daemonPath(_ u: URL) -> String {
    guard let c = URLComponents(url: u, resolvingAgainstBaseURL: false) else { return u.path }
    let p = c.percentEncodedPath.isEmpty ? "/" : c.percentEncodedPath
    return p + (c.percentEncodedQuery.map { "?" + $0 } ?? "") + (c.percentEncodedFragment.map { "#" + $0 } ?? "")
}

// Only web and mail links leave the app; any other scheme is dropped.
func openExternal(_ u: URL) {
    guard ["http", "https", "mailto"].contains(u.scheme?.lowercased() ?? "") else { return }
    NSWorkspace.shared.open(u)
}

// The web rail's More menu as native menus: (title, path) pairs.
let kTools: [(String, String)] = [("Tasks", "/tasks"), ("Explore Spans", "/explore"), ("Errors", "/errors"), ("Tracing", "/tracing"),
                                  ("Monitors", "/monitors"), ("Intelligence", "/intel"), ("Rules", "/rules")]
let kSettingsPages: [(String, String)] = [("Devices", "/settings/devices"), ("Notification Rules", "/settings/notifications"), ("Limits", "/settings/limits"), ("Voice", "/settings/voice"),
                                          ("Templates", "/settings/templates"), ("Schedules", "/settings/schedules")]
let kAppearances: [(String, String)] = [("System", "system"), ("Light", "light"), ("Dark", "dark")]
let kReaderModes: [(String, String)] = [("Calm", "calm"), ("Technical", "technical"), ("Focus", "focus")]

enum MenuKind { case more, appearance, reader }


final class AppDelegate: NSObject, NSApplicationDelegate, NSMenuItemValidation, NSMenuDelegate, WKScriptMessageHandler {
    static let sessionKey = "LastSession"
    static let appearanceKey = "Appearance"
    static let maxRestore = 8
    var windows: [WebWindow] = []
    var quitting = false
    let notifier = Notifier()
    let cursorAX = CursorAXBridge()
    let claudeAX = ClaudeAXBridge()
    // Persists the web theme across launches to avoid a light/dark startup flash.
    var appearance = UserDefaults.standard.string(forKey: AppDelegate.appearanceKey) ?? "light"
    var readerMode = "calm"
    var approveKeys = true
    // Mirrors the Workspace layout (true = hidden) for the View menu titles.
    var layout: [String: Bool] = [:]
    var layoutItems: [String: NSMenuItem] = [:]
    var accessibilityItem: NSMenuItem?
    var latestBadgeCount = 0
    // One configuration for every window: one process pool, one data store, one drop script.
    let config: WKWebViewConfiguration = {
        let c = WKWebViewConfiguration()
        c.websiteDataStore = .default()
        if kDebug { c.preferences.setValue(true, forKey: "developerExtrasEnabled") }
        c.userContentController.addUserScript(WKUserScript(source: kShellScript, injectionTime: .atDocumentStart, forMainFrameOnly: true))
        c.userContentController.addUserScript(WKUserScript(source: kDropScript, injectionTime: .atDocumentEnd, forMainFrameOnly: true))
        c.userContentController.addScriptMessageHandler(TouchIDGate(), contentWorld: .page, name: "amTouchID")
        c.userContentController.addUserScript(WKUserScript(source: kTouchIDScript, injectionTime: .atDocumentStart, forMainFrameOnly: true))
        if !kToken.isEmpty, let ck = HTTPCookie(properties: [.domain: kHost, .path: "/", .name: "am_device", .value: kToken, .secure: kBase.hasPrefix("https") ? "TRUE" : "FALSE",
                                                         HTTPCookiePropertyKey("HttpOnly"): "TRUE"]) { // no page script reads it
            c.websiteDataStore.httpCookieStore.setCookie(ck)
        }
        return c
    }()
    lazy var approvals = ApprovalsWindow(config: config)
    lazy var menuBar = MenuBarController(cursorAX: cursorAX, claudeAX: claudeAX)
    lazy var quickSwitcher = QuickSwitcher()

    private func activateSelf() {
        if #available(macOS 14.0, *) {
            NSApp.activate()
        } else {
            NSApp.activate(ignoringOtherApps: true)
        }
    }

    func applicationDidFinishLaunching(_ n: Notification) {
        buildMenu()
        // Sync layout, theme, frameless titlebar drags, open links, and Accessibility prompts.
        config.userContentController.add(self, name: "layout")
        config.userContentController.add(self, name: "theme")
        config.userContentController.add(self, name: "amDrag")
        config.userContentController.add(self, name: "amAccessibility")
        config.userContentController.add(self, name: "open")
        restoreSession()
        approvals.onNeedsYou = { [weak self] items, count in
            self?.menuBar.updateNeedsYou(items: items, count: count)
        }
        approvals.onRunningCount = { [weak self] count in
            self?.menuBar.updateRunningCount(count)
        }
        menuBar.onOpen = { [weak self] path in self?.open(path) }
        menuBar.onOpenMain = { [weak self] in self?.openMainWindow() }
        menuBar.onQuickSwitcher = { [weak self] in self?.quickSwitcher.toggle() }
        menuBar.onRefresh = { [weak self] in self?.approvals.refreshSoon() }
        menuBar.start()
        quickSwitcher.onOpen = { [weak self] path in self?.open(path) }
        quickSwitcher.onToggleApprovals = { [weak self] in self?.approvals.toggle(fromHotkey: false) }
        quickSwitcher.onDidAct = { [weak self] in self?.approvals.refreshSoon() }
        quickSwitcher.start()
        approvals.start()
        cursorAX.start()
        claudeAX.start()
        activateSelf()
        notifier.open = { [weak self] in self?.open($0) }
        notifier.currentPath = { [weak self] in self?.front?.path }
        notifier.changed = { [weak self] in
            self?.approvals.refreshSoon()
            self?.menuBar.refreshIfOpen()
        }
        notifier.start()
        NSWorkspace.shared.notificationCenter.addObserver(
            self, selector: #selector(systemDidWake(_:)),
            name: NSWorkspace.didWakeNotification, object: nil
        )
        NotificationCenter.default.addObserver(
            self, selector: #selector(systemDidWake(_:)),
            name: NSApplication.didBecomeActiveNotification, object: nil
        )
    }

    @objc private func systemDidWake(_ n: Notification) {
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            for w in self.windows where w.window?.isVisible == true {
                w.notifyWake()
            }
            if self.approvals.isShown {
                self.approvals.web.evaluateJavaScript("(() => { const b = window.__amBridge; if (b && b.features && b.features.wake && typeof b.wake === 'function') b.wake(); else if (!b && typeof window.__amWake === 'function') window.__amWake(); })()", completionHandler: nil)
            }
        }
    }
    func applicationShouldHandleReopen(_ s: NSApplication, hasVisibleWindows v: Bool) -> Bool {
        // The Approvals panel counts as a visible window, so the check is on the main windows.
        if windows.isEmpty {
            newWindow(path: "/w", tabOf: nil, autosave: "AgentMonitorMain")
            activateSelf()
            return true
        }
        NSApp.unhide(nil)
        for w in windows {
            guard let win = w.window else { continue }
            if win.isMiniaturized { win.deminiaturize(nil) }
            let onScreen = NSScreen.screens.contains { $0.visibleFrame.intersects(win.frame) }
            if !onScreen {
                if let screen = NSScreen.main ?? NSScreen.screens.first {
                    let vf = screen.visibleFrame
                    var f = win.frame
                    f.size.width = min(f.size.width, vf.width)
                    f.size.height = min(f.size.height, vf.height)
                    f.origin.x = vf.midX - f.size.width / 2
                    f.origin.y = vf.midY - f.size.height / 2
                    win.setFrame(f, display: true)
                } else {
                    win.center()
                }
            }
            win.orderFront(nil)
        }
        (front ?? windows.first)?.window?.makeKeyAndOrderFront(nil)
        activateSelf()
        return true
    }
    func applicationShouldTerminateAfterLastWindowClosed(_ s: NSApplication) -> Bool { false }
    func applicationWillTerminate(_ n: Notification) {
        NSWorkspace.shared.notificationCenter.removeObserver(self, name: NSWorkspace.didWakeNotification, object: nil)
        saveSession()
        quitting = true
        quickSwitcher.stop()
        menuBar.stop()
        claudeAX.stop()
        cursorAX.stop()
        notifier.stop()
    }

    func openMainWindow() {
        _ = applicationShouldHandleReopen(NSApp, hasVisibleWindows: !windows.isEmpty)
    }

    @discardableResult
    func newWindow(path: String, tabOf: NSWindow?, autosave: String? = nil) -> WebWindow {
        let w = WebWindow(path: path, config: config, autosave: autosave)
        w.applyAppearance(appearance)
        w.setNeedsCount(latestBadgeCount)
        w.onClose = { [weak self] c in
            guard let self = self else { return }
            self.windows.removeAll { $0 === c }
            // Closing the last window keeps the session it had, so the next launch brings it back.
            if !self.quitting && !self.windows.isEmpty { self.saveSession() }
        }
        w.onChange = { [weak self] in self?.saveSession() }
        windows.append(w)
        if let host = tabOf, let win = w.window { host.addTabbedWindow(win, ordered: .above) }
        w.showWindow(nil)
        w.window?.makeKeyAndOrderFront(nil)
        return w
    }

    var front: WebWindow? { windows.first { $0.window?.isKeyWindow == true } ?? windows.first { $0.window?.isMainWindow == true } ?? windows.last }

    // open shows a daemon path (or daemon URL) in the target or front window; other URLs go to the browser.
    func open(_ link: String, in target: WebWindow? = nil) {
        var path = link
        if let u = URL(string: link), u.scheme != nil {
            guard isDaemon(u) else { openExternal(u); return }
            path = daemonPath(u)
        }
        if !path.hasPrefix("/") { path = "/" + path }
        let liveTarget = target.flatMap { t in windows.contains(where: { $0 === t }) ? t : nil }
        if let w = liveTarget ?? front { w.go(path); w.window?.makeKeyAndOrderFront(nil) } else { newWindow(path: path, tabOf: nil, autosave: "AgentMonitorMain") }
        activateSelf()
    }

    // MARK: session

    // The session is a list of tab groups, each a list of page paths, in window order.
    func saveSession() {
        var groups: [[String]] = []
        var seen = Set<ObjectIdentifier>()
        for w in windows {
            guard let win = w.window else { continue }
            let members = win.tabGroup?.windows ?? [win]
            guard let first = members.first, seen.insert(ObjectIdentifier(first)).inserted else { continue }
            let paths = members.compactMap { m in windows.first { $0.window === m }?.path }
            if !paths.isEmpty { groups.append(paths) }
        }
        if !groups.isEmpty { UserDefaults.standard.set(groups, forKey: AppDelegate.sessionKey) }
    }

    func restoreSession() {
        let groups = (UserDefaults.standard.array(forKey: AppDelegate.sessionKey) as? [[String]])?.filter { !$0.isEmpty } ?? []
        guard !groups.isEmpty else { newWindow(path: "/w", tabOf: nil, autosave: "AgentMonitorMain"); return }
        var budget = AppDelegate.maxRestore
        for (i, g) in groups.enumerated() where budget > 0 {
            let host = newWindow(path: g[0], tabOf: nil, autosave: i == 0 ? "AgentMonitorMain" : "AgentMonitorWindow\(i)")
            budget -= 1
            for p in g.dropFirst() where budget > 0 {
                newWindow(path: p, tabOf: host.window)
                budget -= 1
            }
        }
        windows.first?.window?.makeKeyAndOrderFront(nil)
    }

    // MARK: badge

    /// Syncs Dock badge, menu bar badge, and window toolbar badge from one path.
    static func setBadge(_ n: Int) {
        let clamped = max(0, n)
        NSApp.dockTile.badgeLabel = clamped > 0 ? String(clamped) : nil
        guard let d = NSApp.delegate as? AppDelegate else { return }
        d.latestBadgeCount = clamped
        d.menuBar.updateBadge(clamped)
        d.windows.forEach { $0.setNeedsCount(clamped) }
    }

    // MARK: actions

    @objc func newMain() { newWindow(path: "/w", tabOf: nil) }
    @objc func newTab() { newWindow(path: "/w", tabOf: front?.window ?? NSApp.keyWindow) }
    @objc func reload() { front?.web.reloadFromOrigin() }
    @objc func hardReload() { front?.web.reloadFromOrigin() }
    @objc func back() { front?.web.goBack() }
    @objc func forward() { front?.web.goForward() }
    @objc func zoomIn() { if let w = front { w.web.pageZoom = min(2, w.web.pageZoom + 0.1) } }
    @objc func zoomOut() { if let w = front { w.web.pageZoom = max(0.6, w.web.pageZoom - 0.1) } }
    @objc func zoomReset() { front?.web.pageZoom = 1 }
    @objc func goNow() { open("/now") }
    @objc func goThreads() { open("/w") }
    @objc func goSearch() { open("/w/search") }
    @objc func findInThread() { front?.openFind() }
    @objc func findInToolbar() { front?.focusSearch() }
    @objc func goNew() { open("/w/new") }
    @objc func goResumeAll() { open("/now?resumeAll=1") }
    @objc func goAlerts() { open("/needs") }
    @objc func goSettings() { open("/settings") }
    @objc func toggleQuickSwitcher() { quickSwitcher.toggle() }
    @objc func attach() { if let w = front { w.attach() } else { NSSound.beep() } }
    @objc func toggleNotifications() { notifier.enabled.toggle() }
    @objc func goPath(_ i: NSMenuItem) { if let p = i.representedObject as? String { open(p) } }
    @objc func pickAppearance(_ i: NSMenuItem) {
        guard let m = i.representedObject as? String else { return }
        appearanceChanged(m, from: nil)
    }
    @objc func pickReaderMode(_ i: NSMenuItem) {
        guard let m = i.representedObject as? String, let w = front, w.supports("reader") else { return NSSound.beep() }
        readerMode = m
        let js = "(() => { const b = window.__amBridge; if (b && b.features && b.features.reader && typeof b.setReader === 'function') b.setReader('\(m)'); })()"
        w.web.evaluateJavaScript(js, completionHandler: nil)
    }
    @objc func toggleApprovals() { approvals.toggle(fromHotkey: false) }
    @objc func toggleApprovalsAuto() { approvals.autoShow.toggle() }
    @objc func toggleTouchID() { TouchIDGate.enabled.toggle() }
    @objc func openCursorAccessibility() { CursorAXBridge.promptAccessibility() }
    @objc func toggleApproveKeys() {
        approveKeys.toggle()
        let on = approveKeys ? "true" : "false"
        let js = "(() => { const b = window.__amBridge; if (b && b.features && b.features.approveKeys && typeof b.approveKeys === 'function') b.approveKeys(\(on)); else if (!b && typeof window.__amApproveKeys === 'function') window.__amApproveKeys(\(on)); })()"
        windows.forEach { $0.web.evaluateJavaScript(js, completionHandler: nil) }
        approvals.web.evaluateJavaScript(js, completionHandler: nil)
    }
    @objc func toggleBar(_ i: NSMenuItem) {
        guard let b = i.representedObject as? String, let w = front, w.supports("layout") else { return NSSound.beep() }
        let js = "(() => { const br = window.__amBridge; if (br && br.features && br.features.layout && typeof br.toggleLayout === 'function') return br.toggleLayout('\(b)'); return !br && typeof window.__amToggle === 'function' ? window.__amToggle('\(b)') : null; })()"
        w.web.evaluateJavaScript(js) { [weak self] r, _ in self?.layoutRead(r) }
    }
    func layoutRead(_ r: Any?) {
        guard let d = r as? [String: Any] else { return }
        for (k, v) in d { if let on = v as? Bool { layout[k] = on } }
        for (k, i) in layoutItems { i.title = barTitle(k) }
        windows.forEach { $0.showLayout(layout) }
    }
    func userContentController(_ c: WKUserContentController, didReceive m: WKScriptMessage) {
        if m.name == "layout" { layoutRead(m.body) }
        else if m.name == "theme", let t = m.body as? String, ["light", "dark", "system"].contains(t) {
            appearanceChanged(t, from: m.webView)
        }
        else if m.name == "amDrag", let act = m.body as? String {
            let target = windows.first { $0.web === m.webView } ?? front
            if act == "zoom" { target?.zoomWindow() } else { target?.startWindowDrag() }
        }
        else if m.name == "amAccessibility" { DispatchQueue.main.async { CursorAXBridge.promptAccessibility() } }
        else if m.name == "open", let s = m.body as? String {
            let sender = windows.first { $0.web === m.webView }
            DispatchQueue.main.async { self.open(s, in: sender) }
        }
    }
    func barTitle(_ k: String) -> String {
        let name = k == "left" ? "Thread List" : k == "right" ? "Details" : "Top Bar"
        return (layout[k] == true ? "Show " : "Hide ") + name
    }
    func appearanceRead(_ m: String) {
        appearance = m
        UserDefaults.standard.set(m, forKey: AppDelegate.appearanceKey)
        windows.forEach { $0.applyAppearance(m) }
        approvals.syncFrame()
        menuBar.applyAppearance(m)
        quickSwitcher.applyAppearance(m)
    }
    func appearanceChanged(_ m: String, from sender: WKWebView?) {
        appearance = m
        UserDefaults.standard.set(m, forKey: AppDelegate.appearanceKey)
        for w in windows {
            if w.web === sender { w.applyAppearance(m) } else { w.setTheme(m) }
        }
        if approvals.web === sender { approvals.syncFrame() } else { approvals.setTheme(m) }
        menuBar.applyAppearance(m)
        quickSwitcher.applyAppearance(m)
    }

    // Fresh items each call: a menu item can live in one menu only.
    func menuItems(_ k: MenuKind) -> [NSMenuItem] {
        func path(_ t: String, _ p: String) -> NSMenuItem {
            let i = NSMenuItem(title: t, action: #selector(goPath(_:)), keyEquivalent: "")
            i.representedObject = p
            i.target = self
            return i
        }
        func header(_ t: String) -> NSMenuItem {
            if #available(macOS 14.0, *) { return .sectionHeader(title: t) }
            let i = NSMenuItem(title: t, action: nil, keyEquivalent: "")
            i.isEnabled = false
            return i
        }
        switch k {
        case .appearance:
            return kAppearances.map { t, m in
                let i = NSMenuItem(title: t, action: #selector(pickAppearance(_:)), keyEquivalent: "")
                i.representedObject = m
                i.target = self
                return i
            }
        case .reader:
            return kReaderModes.map { t, m in
                let i = NSMenuItem(title: t, action: #selector(pickReaderMode(_:)), keyEquivalent: "")
                i.representedObject = m
                i.target = self
                return i
            }
        case .more:
            let keys = NSMenuItem(title: "Single-Key Approvals (a, d)", action: #selector(toggleApproveKeys), keyEquivalent: "")
            keys.target = self
            return [header("Tools")] + kTools.map(path)
                + [.separator(), header("Settings")] + kSettingsPages.map(path)
                + [.separator(), keys]
        }
    }

    func accessibilityTitle() -> String {
        CursorAXBridge.isTrusted ? "Cursor Bridge Accessibility: Granted" : "Cursor Bridge Accessibility: Enable…"
    }

    // Refresh dynamic menu items before the app or View menu opens.
    func menuNeedsUpdate(_ m: NSMenu) {
        if m.title == "agent-monitor" {
            accessibilityItem?.title = accessibilityTitle()
            accessibilityItem?.state = CursorAXBridge.isTrusted ? .on : .off
            return
        }
        let js = "(() => { const b = window.__amBridge; const lay = (b && b.features && b.features.layout && typeof b.getLayout === 'function') ? b.getLayout() : (!b && typeof window.__amLayout === 'function' ? window.__amLayout() : null); const reader = (b && b.features && b.features.reader && typeof b.getReader === 'function') ? b.getReader() : null; return { layout: lay, reader }; })()"
        front?.web.evaluateJavaScript(js) { [weak self] r, _ in
            guard let self, let d = r as? [String: Any] else { return }
            self.layoutRead(d["layout"])
            if let rm = d["reader"] as? String, !rm.isEmpty { self.readerMode = rm }
        }
    }

    @objc func openInBrowser() { if let u = front?.web.url { openExternal(u) } }
    @objc func copyLink() {
        guard let u = front?.web.url else { return }
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(u.absoluteString, forType: .string)
    }

    func validateMenuItem(_ item: NSMenuItem) -> Bool {
        switch item.action {
        case #selector(toggleNotifications):
            item.state = notifier.enabled ? .on : .off
            return Bundle.main.bundleIdentifier != nil
        case #selector(pickAppearance(_:)):
            item.state = (item.representedObject as? String) == appearance ? .on : .off
            return true
        case #selector(pickReaderMode(_:)):
            item.state = (item.representedObject as? String) == readerMode ? .on : .off
            return front?.supports("reader") ?? false
        case #selector(toggleApproveKeys):
            item.state = approveKeys ? .on : .off
            return front?.supports("approveKeys") ?? true
        case #selector(toggleApprovals):
            item.state = approvals.isShown ? .on : .off
            return true
        case #selector(toggleQuickSwitcher):
            item.state = quickSwitcher.isShown ? .on : .off
            return true
        case #selector(toggleTouchID):
            item.state = TouchIDGate.enabled ? .on : .off
            return true
        case #selector(openCursorAccessibility):
            item.title = accessibilityTitle()
            item.state = CursorAXBridge.isTrusted ? .on : .off
            return true
        case #selector(toggleApprovalsAuto):
            item.state = approvals.autoShow ? .on : .off
            return true
        case #selector(toggleBar(_:)):
            if let k = item.representedObject as? String { item.title = barTitle(k) }
            return front?.supports("layout") ?? false
        case #selector(back): return front?.web.canGoBack ?? false
        case #selector(forward): return front?.web.canGoForward ?? false
        default: return true
        }
    }

    func buildMenu() {
        let main = NSMenu()
        func menu(_ title: String, _ items: [NSMenuItem]) -> NSMenu {
            let top = NSMenuItem()
            let m = NSMenu(title: title)
            items.forEach { m.addItem($0) }
            top.submenu = m
            main.addItem(top)
            return m
        }
        func mine(_ t: String, _ s: Selector, _ k: String, _ mods: NSEvent.ModifierFlags = .command) -> NSMenuItem {
            let i = NSMenuItem(title: t, action: s, keyEquivalent: k)
            i.keyEquivalentModifierMask = mods
            i.target = self
            return i
        }
        func submenu(_ t: String, _ items: [NSMenuItem]) -> NSMenuItem {
            let i = NSMenuItem(title: t, action: nil, keyEquivalent: "")
            let m = NSMenu(title: t)
            items.forEach { m.addItem($0) }
            i.submenu = m
            return i
        }
        // Standard actions go up the responder chain (web view, window, app).
        func std(_ t: String, _ s: String, _ k: String, _ mods: NSEvent.ModifierFlags = .command) -> NSMenuItem {
            let i = NSMenuItem(title: t, action: Selector(s), keyEquivalent: k)
            i.keyEquivalentModifierMask = mods
            return i
        }
        let axItem = mine(accessibilityTitle(), #selector(openCursorAccessibility), "")
        accessibilityItem = axItem
        let appMenu = menu("agent-monitor", [
            std("About agent-monitor", "orderFrontStandardAboutPanel:", ""),
            .separator(),
            mine("Settings…", #selector(goSettings), ","),
            mine("Show Notifications", #selector(toggleNotifications), ""),
            mine("Show Approvals Automatically", #selector(toggleApprovalsAuto), ""),
            mine("Touch ID for Approvals", #selector(toggleTouchID), ""),
            axItem,
            .separator(),
            std("Hide agent-monitor", "hide:", "h"),
            std("Hide Others", "hideOtherApplications:", "h", [.command, .option]),
            std("Show All", "unhideAllApplications:", ""),
            .separator(),
            std("Quit agent-monitor", "terminate:", "q"),
        ])
        appMenu.delegate = self
        _ = menu("File", [
            mine("New Window", #selector(newMain), "n"),
            mine("New Tab", #selector(newTab), "t"),
            mine("New Thread", #selector(goNew), "n", [.command, .shift]),
            mine("Resume All Sessions…", #selector(goResumeAll), ""),
            .separator(),
            mine("Attach…", #selector(attach), "a", [.command, .shift]),
            .separator(),
            mine("Open in Browser", #selector(openInBrowser), "o", [.command, .shift]),
            mine("Copy Link", #selector(copyLink), "c", [.command, .shift]),
            .separator(),
            std("Close", "performClose:", "w"),
        ])
        _ = menu("Edit", [
            std("Undo", "undo:", "z"), std("Redo", "redo:", "z", [.command, .shift]), .separator(),
            std("Cut", "cut:", "x"), std("Copy", "copy:", "c"), std("Paste", "paste:", "v"),
            std("Select All", "selectAll:", "a"),
            .separator(),
            mine("Find in Thread", #selector(findInThread), "f"),
            mine("Find in Sidebar", #selector(findInToolbar), "f", [.command, .shift]),
            mine("Search Transcripts", #selector(goSearch), "f", [.command, .option]),
        ])
        func bar(_ k: String, _ mods: NSEvent.ModifierFlags) -> NSMenuItem {
            let i = mine(barTitle(k), #selector(toggleBar(_:)), "\\", mods)
            i.representedObject = k
            layoutItems[k] = i
            return i
        }
        let view = menu("View", [
            mine("Reload", #selector(reload), "r"),
            mine("Reload Ignoring Cache", #selector(hardReload), "r", [.command, .shift]),
            .separator(),
            mine("Actual Size", #selector(zoomReset), "0"),
            mine("Zoom In", #selector(zoomIn), "+"),
            mine("Zoom Out", #selector(zoomOut), "-"),
            .separator(),
            submenu("Appearance", menuItems(.appearance)),
            submenu("Reading Mode", menuItems(.reader)),
            .separator(),
            bar("left", .command),
            bar("right", [.command, .option]),
            bar("top", [.command, .shift]),
            .separator(),
            std("Enter Full Screen", "toggleFullScreen:", "f", [.command, .control]),
        ])
        view.delegate = self
        _ = menu("Go", [
            mine("Back", #selector(back), "["),
            mine("Forward", #selector(forward), "]"),
            .separator(),
            mine("Now", #selector(goNow), "1"),
            mine("Threads", #selector(goThreads), "2"),
            mine("Needs you", #selector(goAlerts), "3"),
            mine("Search", #selector(goSearch), "4"),
            mine("Settings", #selector(goSettings), "5"),
            .separator(),
        ] + menuItems(.more))
        NSApp.windowsMenu = menu("Window", [
            std("Minimize", "performMiniaturize:", "m"),
            std("Zoom", "performZoom:", ""),
            .separator(),
            std("Show Previous Tab", "selectPreviousTab:", "{"),
            std("Show Next Tab", "selectNextTab:", "}"),
            .separator(),
            mine("Quick Switcher", #selector(toggleQuickSwitcher), "k", [.control, .option]),
            mine("Approvals", #selector(toggleApprovals), " ", [.control, .option]),
        ])
        NSApp.mainMenu = main
    }
}

let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.setActivationPolicy(.regular)
app.run()
