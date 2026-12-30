// WebWindow: one frameless Workspace window with unified light/dark chrome and a WKWebView.
import Cocoa
import WebKit

// Files dropped anywhere reach the composer; the page never navigates to file://.
let kDropScript = """
(() => {
  const files = e => !!e.dataTransfer && Array.from(e.dataTransfer.types || []).includes("Files");
  addEventListener("dragover", e => { if (files(e)) { e.preventDefault(); e.dataTransfer.dropEffect = "copy"; } });
  addEventListener("drop", e => {
    if (!files(e) || e.defaultPrevented) return;
    e.preventDefault();
    const box = document.querySelector(".wcomp:not(.off)");
    if (!box || box.contains(e.target)) return;
    let dt = e.dataTransfer;
    try { const c = new DataTransfer(); for (const f of e.dataTransfer.files) c.items.add(f); dt = c; } catch (_) {}
    box.dispatchEvent(new DragEvent("drop", { bubbles: true, cancelable: true, dataTransfer: dt }));
  });
})();
"""

// Marks the page as running in the Mac app and reserves the 38px traffic-light safe zone.
let kShellScript = """
document.documentElement.dataset.shell = 'mac';
document.documentElement.style.setProperty('--mac-titlebar-h', '38px');
document.documentElement.style.setProperty('--mac-tl-pad', '78px');
window.__amShell = { kind: 'mac', titlebarHeight: 38, trafficLightPad: 78 };
"""

private let kAttachProbe = """
const b = document.querySelector('button[aria-label*="Attach"], [role="button"][aria-label*="Attach"], input[type="file"][aria-label*="Attach"]');
if (b) { b.click(); return true; }
return false;
"""

private let kFocusSearch = """
const ws = document.querySelector('.ws');
if (!ws) return false;
if (window.matchMedia('(max-width:760px)').matches && ws.classList.contains('has-sel')) return false;
if (ws.classList.contains('lay-l') && window.matchMedia('(min-width:761px)').matches) {
  const b = window.__amBridge;
  const lay = (b && b.features && b.features.layout && typeof b.getLayout === 'function') ? b.getLayout() : (!b && typeof window.__amLayout === 'function' ? window.__amLayout() : null);
  if (lay?.left) {
    if (b && b.features && b.features.layout && typeof b.toggleLayout === 'function') b.toggleLayout('left');
    else if (!b && typeof window.__amToggle === 'function') window.__amToggle('left');
  }
}
const list = ws.querySelector('.wlist-col');
const tryFocus = () => {
  if (!list || getComputedStyle(list).display === 'none' || getComputedStyle(list).visibility === 'hidden') return false;
  const inp = document.querySelector('.sb-find-in');
  if (!inp) return false;
  const r = inp.getBoundingClientRect();
  if (r.width <= 0 || r.height <= 0) return false;
  inp.focus();
  inp.select();
  return document.activeElement === inp;
};
if (!document.querySelector('.sb-find-in')) {
  const tog = document.querySelector('[data-sb-find-toggle]');
  if (!tog) return false;
  tog.click();
}
return await new Promise((resolve) => {
  requestAnimationFrame(() => requestAnimationFrame(() => resolve(tryFocus())));
});
"""

private let kLightCanvas = NSColor(srgbRed: 251.0 / 255.0, green: 250.0 / 255.0, blue: 247.0 / 255.0, alpha: 1)
private let kDarkCanvas = NSColor(srgbRed: 26.0 / 255.0, green: 25.0 / 255.0, blue: 23.0 / 255.0, alpha: 1)

private let kCanvasBg = NSColor(name: nil) { app in
    app.bestMatch(from: [.darkAqua, .aqua]) == .darkAqua ? kDarkCanvas : kLightCanvas
}

final class WebWindow: NSWindowController, WKNavigationDelegate, WKUIDelegate, WKDownloadDelegate, NSWindowDelegate {
    let web: WKWebView
    var onClose: ((WebWindow) -> Void)?
    var onChange: (() -> Void)?
    private let vibrancy = NSVisualEffectView()
    private var watches: [NSKeyValueObservation] = []
    // The offline page sits at the daemon's base URL; it must not be saved as the tab's page.
    private var offlineShown = false
    private var crashes: [Date] = []
    private var lastWakeAt: Date = .distantPast
    private(set) var bridgeReady = false
    private(set) var bridgeVersion = 0
    private(set) var bridgeFeatures: Set<String> = []

    func supports(_ feature: String) -> Bool {
        !bridgeReady || bridgeFeatures.contains(feature)
    }

    // Path, query and fragment of the current daemon page, or nil for anything else.
    var path: String? {
        guard !offlineShown, let u = web.url, isDaemon(u), u.scheme?.hasPrefix("http") == true else { return nil }
        return daemonPath(u)
    }

    init(path: String, config: WKWebViewConfiguration, autosave: String?) {
        web = WKWebView(frame: .zero, configuration: config)
        let win = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1360, height: 860),
                           styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
                           backing: .buffered, defer: false)
        win.minSize = NSSize(width: 520, height: 480)
        win.title = "agent-monitor"
        win.titleVisibility = .hidden
        win.titlebarAppearsTransparent = true
        if #available(macOS 11.0, *) { win.titlebarSeparatorStyle = .none }
        win.isMovableByWindowBackground = false
        win.tabbingMode = .preferred
        super.init(window: win)
        win.delegate = self

        vibrancy.frame = win.contentView?.bounds ?? NSRect(x: 0, y: 0, width: 1360, height: 860)
        vibrancy.material = .windowBackground
        vibrancy.blendingMode = .withinWindow
        vibrancy.state = .active
        vibrancy.autoresizingMask = [.width, .height]
        win.backgroundColor = kCanvasBg
        win.contentView = vibrancy

        web.translatesAutoresizingMaskIntoConstraints = false
        web.navigationDelegate = self
        web.uiDelegate = self
        web.allowsBackForwardNavigationGestures = true
        web.allowsMagnification = false
        web.setValue(false, forKey: "drawsBackground")
        if #available(macOS 13.3, *) { web.isInspectable = kDebug }
        vibrancy.addSubview(web)
        NSLayoutConstraint.activate([
            web.topAnchor.constraint(equalTo: vibrancy.topAnchor),
            web.leadingAnchor.constraint(equalTo: vibrancy.leadingAnchor),
            web.trailingAnchor.constraint(equalTo: vibrancy.trailingAnchor),
            web.bottomAnchor.constraint(equalTo: vibrancy.bottomAnchor),
        ])

        watches = [
            web.observe(\.title, options: [.new]) { [weak self] w, _ in
                let t = w.title ?? ""
                self?.window?.title = t.isEmpty ? "agent-monitor" : t
            },
            web.observe(\.url, options: [.new]) { [weak self] _, _ in self?.urlChanged() },
        ]

        if let a = autosave {
            if !win.setFrameUsingName(a) { win.center() }
            clampToVisibleScreen(win)
            win.setFrameAutosaveName(a)
        } else {
            win.center()
            clampToVisibleScreen(win)
        }
        syncTrafficLights()
        go(path)
    }
    required init?(coder: NSCoder) { fatalError("unused") }

    func go(_ path: String) {
        guard let u = URL(string: kBase + path) else { return }
        var r = URLRequest(url: u, cachePolicy: .reloadIgnoringLocalAndRemoteCacheData)
        if !kToken.isEmpty { r.setValue("Bearer " + kToken, forHTTPHeaderField: "Authorization") }
        web.load(r)
    }

    func setNeedsCount(_ n: Int) {
        // Sidebar and page chrome read live Needs You counts directly from the daemon stream.
    }

    // Clamps restored or initial window frames so right and bottom edges never clip off-screen.
    private func clampToVisibleScreen(_ win: NSWindow) {
        guard !win.styleMask.contains(.fullScreen),
              let screen = win.screen ?? NSScreen.main ?? NSScreen.screens.first else { return }
        let vf = screen.visibleFrame
        var f = win.frame
        f.size.width = min(max(f.size.width, win.minSize.width), vf.width)
        f.size.height = min(max(f.size.height, win.minSize.height), vf.height)
        f.origin.x = min(max(f.origin.x, vf.minX), vf.maxX - f.size.width)
        f.origin.y = min(max(f.origin.y, vf.minY), vf.maxY - f.size.height)
        if f != win.frame { win.setFrame(f, display: false) }
    }

    // Ensures native traffic lights remain visible in windowed mode inside the 38px safe zone.
    private func syncTrafficLights() {
        guard let win = window else { return }
        let full = win.styleMask.contains(.fullScreen)
        guard !full else { return }
        for kind: NSWindow.ButtonType in [.closeButton, .miniaturizeButton, .zoomButton] {
            guard let btn = win.standardWindowButton(kind) else { continue }
            btn.isHidden = false
            btn.alphaValue = 1
        }
    }

    // Keeps --mac-titlebar-h and --mac-tl-pad synced with fullscreen state.
    private func syncTitlebarInset() {
        guard let win = window else { return }
        let full = win.styleMask.contains(.fullScreen)
        let h = full ? 0 : 38
        let pad = full ? 0 : 78
        let js = "document.documentElement.style.setProperty('--mac-titlebar-h','\(h)px');document.documentElement.style.setProperty('--mac-tl-pad','\(pad)px');if(window.__amShell){window.__amShell.titlebarHeight=\(h);window.__amShell.trafficLightPad=\(pad);}"
        web.evaluateJavaScript(js, completionHandler: nil)
    }

    private func urlChanged() {
        onChange?()
    }

    func windowDidResize(_ n: Notification) { syncTitlebarInset(); syncTrafficLights() }
    func windowDidEnterFullScreen(_ n: Notification) { syncTitlebarInset() }
    func windowDidExitFullScreen(_ n: Notification) { syncTitlebarInset(); syncTrafficLights() }
    func windowDidBecomeKey(_ n: Notification) {
        syncTrafficLights()
        notifyWake()
    }
    func windowDidChangeOcclusionState(_ n: Notification) {
        if window?.occlusionState.contains(.visible) == true { notifyWake() }
    }

    func notifyWake() {
        guard !offlineShown, !web.isLoading, window?.isVisible == true else { return }
        let now = Date()
        guard now.timeIntervalSince(lastWakeAt) >= 1.5 else { return }
        lastWakeAt = now
        web.evaluateJavaScript("(() => { const b = window.__amBridge; if (b && b.features && b.features.wake && typeof b.wake === 'function') b.wake(); else if (!b && typeof window.__amWake === 'function') window.__amWake(); })()", completionHandler: nil)
    }

    func windowWillClose(_ n: Notification) {
        watches.removeAll()
        onClose?(self)
    }

    @objc func goBack() { web.goBack() }
    @objc func goForward() { web.goForward() }
    @objc func reloadPage() { web.reloadFromOrigin() }
    @objc func newThread() { go("/w/new") }
    @objc func toggleLeft() { toggleBar("left") }
    @objc func toggleRight() { toggleBar("right") }
    private func toggleBar(_ b: String) {
        let js = "(() => { const br = window.__amBridge; if (br && br.features && br.features.layout && typeof br.toggleLayout === 'function') return br.toggleLayout('\(b)'); return !br && typeof window.__amToggle === 'function' ? window.__amToggle('\(b)') : null; })()"
        web.evaluateJavaScript(js) { r, _ in (NSApp.delegate as? AppDelegate)?.layoutRead(r) }
    }
    func showLayout(_ l: [String: Bool]) {
        // Layout toggles live in the web sidebar and top tab bar.
    }
    func startWindowDrag() {
        guard let win = window, let ev = NSApp.currentEvent,
              ev.type == .leftMouseDown || ev.type == .leftMouseDragged else { return }
        win.performDrag(with: ev)
    }
    func zoomWindow() {
        window?.performZoom(nil)
    }
    func openFind() {
        let js = "(() => { const b = window.__amBridge; if (b && b.features && b.features.find && typeof b.openFind === 'function') return !!b.openFind(); return false; })()"
        web.evaluateJavaScript(js) { [weak self] r, _ in
            if (r as? Bool) != true { self?.focusSearch() }
        }
    }
    func focusSearch() {
        web.callAsyncJavaScript(kFocusSearch, arguments: [:], in: nil, in: .page) { [weak self] r in
            if (try? r.get() as? Bool) != true { self?.go("/w/search") }
        }
    }

    // MARK: attach

    // Clicks the page's Attach control; beeps when the page has none.
    func attach() {
        web.callAsyncJavaScript(kAttachProbe, arguments: [:], in: nil, in: .page) { r in
            if (try? r.get() as? Bool) != true { NSSound.beep() }
        }
    }

    // MARK: navigation

    // Pages on the daemon stay here; file:// never loads; web and mail links open outside, other schemes are dropped.
    func webView(_ w: WKWebView, decidePolicyFor a: WKNavigationAction, decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        if a.shouldPerformDownload { return decisionHandler(.download) }
        guard let u = a.request.url else { return decisionHandler(.allow) }
        if u.isFileURL { return decisionHandler(.cancel) }
        if ["blob", "data", "about"].contains(u.scheme ?? "") || isDaemon(u) { return decisionHandler(.allow) }
        openExternal(u)
        decisionHandler(.cancel)
    }
    func webView(_ w: WKWebView, decidePolicyFor r: WKNavigationResponse, decisionHandler: @escaping (WKNavigationResponsePolicy) -> Void) {
        if r.isForMainFrame, r.response is HTTPURLResponse { offlineShown = false }
        decisionHandler(r.canShowMIMEType ? .allow : .download)
    }
    func webView(_ w: WKWebView, navigationAction: WKNavigationAction, didBecome d: WKDownload) { d.delegate = self }
    func webView(_ w: WKWebView, navigationResponse: WKNavigationResponse, didBecome d: WKDownload) { d.delegate = self }
    func webView(_ w: WKWebView, didFailProvisionalNavigation n: WKNavigation!, withError e: Error) {
        if (e as NSError).code == NSURLErrorCancelled { return }
        offline(e)
    }
    // A page that crashes on every load would reload forever; after the third crash in 30 s show the offline page.
    func webViewWebContentProcessDidTerminate(_ w: WKWebView) {
        let now = Date()
        crashes = crashes.filter { now.timeIntervalSince($0) < 30 } + [now]
        if crashes.count >= 3 || offlineShown {
            offline(NSError(domain: "agent-monitor", code: 1, userInfo: [NSLocalizedDescriptionKey: "the page stopped working three times"]))
        } else {
            w.reload()
        }
    }
    func webView(_ w: WKWebView, didFail n: WKNavigation!, withError e: Error) {
        if (e as NSError).code == NSURLErrorCancelled { return }
        offline(e)
    }

    // After each load, probe the versioned bridge (with legacy fallback) so menus reflect supported capabilities.
    func webView(_ w: WKWebView, didFinish n: WKNavigation!) {
        syncTitlebarInset()
        let probe = """
        (() => {
          const b = window.__amBridge;
          if (b && typeof b === 'object' && typeof b.version === 'number') {
            const f = b.features || {};
            const feats = Object.keys(f).filter(k => !!f[k]);
            return {
              version: b.version,
              features: feats,
              theme: f.theme && typeof b.getTheme === 'function' ? b.getTheme() : '',
              approveKeys: f.approveKeys && typeof b.approveKeys === 'function' ? b.approveKeys() : null,
              layout: f.layout && typeof b.getLayout === 'function' ? b.getLayout() : null,
              reader: f.reader && typeof b.getReader === 'function' ? b.getReader() : ''
            };
          }
          const feats = [];
          if (typeof window.__amTheme === 'function' || typeof window.__amSetTheme === 'function') feats.push('theme');
          if (typeof window.__amLayout === 'function' && typeof window.__amToggle === 'function') feats.push('layout');
          if (typeof window.__amApproveKeys === 'function') feats.push('approveKeys');
          if (typeof window.__amWake === 'function') feats.push('wake');
          return {
            version: 0,
            features: feats,
            theme: typeof window.__amTheme === 'function' ? window.__amTheme() : '',
            approveKeys: typeof window.__amApproveKeys === 'function' ? window.__amApproveKeys() : null,
            layout: typeof window.__amLayout === 'function' ? window.__amLayout() : null
          };
        })()
        """
        w.evaluateJavaScript(probe) { [weak self] r, _ in
            guard let self, let info = r as? [String: Any], let d = NSApp.delegate as? AppDelegate else { return }
            self.bridgeReady = true
            self.bridgeVersion = (info["version"] as? NSNumber)?.intValue ?? 0
            self.bridgeFeatures = Set((info["features"] as? [String]) ?? [])
            if let t = info["theme"] as? String, !t.isEmpty { d.appearanceRead(t) }
            if let rm = info["reader"] as? String, !rm.isEmpty { d.readerMode = rm }
            if let k = info["approveKeys"] as? Bool { d.approveKeys = k }
            if let l = info["layout"] { d.layoutRead(l) }
        }
    }

    func setTheme(_ mode: String) {
        let js = "(() => { const b = window.__amBridge; if (b && b.features && b.features.theme && typeof b.setTheme === 'function') b.setTheme('\(mode)', true); else if (!b && typeof window.__amSetTheme === 'function') window.__amSetTheme('\(mode)', true); })()"
        web.evaluateJavaScript(js, completionHandler: nil)
        applyAppearance(mode)
    }
    func applyAppearance(_ mode: String) {
        let app: NSAppearance? = mode == "light" ? NSAppearance(named: .aqua) : mode == "dark" ? NSAppearance(named: .darkAqua) : nil
        window?.appearance = app
        vibrancy.appearance = app
        if mode == "light" {
            window?.backgroundColor = kLightCanvas
        } else if mode == "dark" {
            window?.backgroundColor = kDarkCanvas
        } else {
            window?.backgroundColor = kCanvasBg
        }
    }

    private func offline(_ e: Error) {
        // Retry the page that failed; the base URL keeps the retry on the daemon (a nil base reloads about:blank).
        let failed = esc(((e as NSError).userInfo[NSURLErrorFailingURLErrorKey] as? URL)?.absoluteString ?? kBase + "/w")
        let why = esc(e.localizedDescription)
        offlineShown = true
        let html = "<title>agent-monitor</title><meta name='color-scheme' content='light dark'><meta http-equiv='refresh' content='10;url=\(failed)'><body style='margin:0;min-height:100vh;background:Canvas;color:CanvasText;font:15px -apple-system;padding:64px 48px;box-sizing:border-box'><h2 style='font-family:\"New York\",serif'>The daemon is not reachable</h2><p>\(kBase) did not answer: \(why)</p><p>This page tries again every 10 seconds. <a href='\(failed)'>Try now</a></p></body>"
        web.loadHTMLString(html, baseURL: URL(string: kBase))
    }

    // Downloads (for example an exported .md) go to ~/Downloads under a free name.
    func download(_ d: WKDownload, decideDestinationUsing r: URLResponse, suggestedFilename name: String, completionHandler: @escaping (URL?) -> Void) {
        let dir = FileManager.default.urls(for: .downloadsDirectory, in: .userDomainMask)[0]
        var dest = dir.appendingPathComponent(name)
        let base = dest.deletingPathExtension().lastPathComponent, ext = dest.pathExtension
        var i = 1
        while FileManager.default.fileExists(atPath: dest.path) {
            dest = dir.appendingPathComponent("\(base) \(i)" + (ext.isEmpty ? "" : ".\(ext)"))
            i += 1
        }
        completionHandler(dest)
    }
    func downloadDidFinish(_ d: WKDownload) { NSSound(named: "Glass")?.play() }

    // window.open and target=_blank: daemon pages open in a new tab, the rest in the browser.
    func webView(_ w: WKWebView, createWebViewWith c: WKWebViewConfiguration, for a: WKNavigationAction, windowFeatures f: WKWindowFeatures) -> WKWebView? {
        if let u = a.request.url {
            if isDaemon(u) {
                (NSApp.delegate as? AppDelegate)?.newWindow(path: daemonPath(u), tabOf: window)
            } else {
                openExternal(u)
            }
        }
        return nil
    }
    // The same microphone rule as the Approvals window, so WebKit shows no raw prompt.
    @available(macOS 12.0, *)
    func webView(_ w: WKWebView, requestMediaCapturePermissionFor origin: WKSecurityOrigin, initiatedByFrame frame: WKFrameInfo, type: WKMediaCaptureType, decisionHandler: @escaping (WKPermissionDecision) -> Void) {
        decisionHandler(daemonMicDecision(origin, frame, type))
    }
    func webView(_ w: WKWebView, runOpenPanelWith p: WKOpenPanelParameters, initiatedByFrame f: WKFrameInfo, completionHandler: @escaping ([URL]?) -> Void) {
        let panel = NSOpenPanel()
        panel.allowsMultipleSelection = p.allowsMultipleSelection
        panel.canChooseDirectories = p.allowsDirectories
        panel.beginSheetModal(for: window!) { completionHandler($0 == .OK ? panel.urls : nil) }
    }
    func webView(_ w: WKWebView, runJavaScriptAlertPanelWithMessage m: String, initiatedByFrame f: WKFrameInfo, completionHandler: @escaping () -> Void) {
        let a = NSAlert()
        a.messageText = m
        a.beginSheetModal(for: window!) { _ in completionHandler() }
    }
    func webView(_ w: WKWebView, runJavaScriptConfirmPanelWithMessage m: String, initiatedByFrame f: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
        let a = NSAlert()
        a.messageText = m
        a.addButton(withTitle: "OK")
        a.addButton(withTitle: "Cancel")
        a.beginSheetModal(for: window!) { completionHandler($0 == .alertFirstButtonReturn) }
    }
}

private func esc(_ s: String) -> String {
    s.replacingOccurrences(of: "&", with: "&amp;").replacingOccurrences(of: "<", with: "&lt;")
        .replacingOccurrences(of: ">", with: "&gt;").replacingOccurrences(of: "'", with: "&#39;").replacingOccurrences(of: "\"", with: "&quot;")
}
