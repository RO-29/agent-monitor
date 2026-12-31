// Touch ID before an approval leaves this app; a guard against a person at an unlocked Mac, not against local programs.
import Cocoa
import LocalAuthentication
import WebKit

let kTouchIDKey = "touchIDApprovals"

/// Wraps fetch in the page: an approval that is not a deny waits for amTouchID to answer true.
let kTouchIDScript = """
(() => {
  const h = window.webkit && window.webkit.messageHandlers && window.webkit.messageHandlers.amTouchID;
  if (!h || window.__amTouchID) return;
  window.__amTouchID = true;
  const gated = /(approvals\\/[^/]+\\/decide|permission\\/[^/]+\\/respond|hosts\\/[^/]+\\/answer|session\\/[^/]+\\/answer|session\\/prompt\\/[^/]+|secrets\\/[^/]+\\/answer)$/;
  const orig = window.fetch.bind(window);
  let line = Promise.resolve();
  window.fetch = async (input, init) => {
    const method = ((init && init.method) || (input && input.method) || "GET").toUpperCase();
    const url = new URL(typeof input === "string" ? input : (input && input.url) || String(input), location.href);
    if (method !== "POST" || !gated.test(url.pathname)) return orig(input, init);
    let raw = init && typeof init.body === "string" ? init.body : "";
    if (!raw && input instanceof Request) raw = await input.clone().text().catch(() => "");
    let body = {};
    try { body = JSON.parse(raw || "{}"); } catch (e) {}
    const deny = body.behavior ? body.behavior === "deny" || body.behavior === "terminal" : body.decision === "deny";
    const promptNo = url.pathname.includes("/session/prompt/") && body.answer === "no";
    if (deny || body.type === "decline" || promptNo) return orig(input, init);
    // One Touch ID sheet at a time: a second prompt would cancel the first.
    const ask = line.then(() => h.postMessage(url.pathname.includes("/secrets/") ? "give a secret to an agent" : "approve an agent request"));
    line = ask.catch(() => {});
    const ok = await ask;
    if (ok !== true) throw new Error("Touch ID was not confirmed. Nothing was sent.");
    return orig(input, init);
  };
})();
"""

final class TouchIDGate: NSObject, WKScriptMessageHandlerWithReply {
    static var enabled: Bool {
        get { UserDefaults.standard.object(forKey: kTouchIDKey) as? Bool ?? true }
        set { UserDefaults.standard.set(newValue, forKey: kTouchIDKey) }
    }

    /// One Touch ID covers approvals for this long; a screen lock or sleep ends it.
    static let grace: TimeInterval = 600
    private static var okUntil = Date.distantPast
    private static var watching = false

    private static func watchLock() {
        guard !watching else { return }
        watching = true
        let end: (Notification) -> Void = { _ in okUntil = .distantPast }
        DistributedNotificationCenter.default().addObserver(forName: .init("com.apple.screenIsLocked"), object: nil, queue: .main, using: end)
        NSWorkspace.shared.notificationCenter.addObserver(forName: NSWorkspace.willSleepNotification, object: nil, queue: .main, using: end)
    }

    /// Calls done(true) without a prompt inside the grace window, else after Touch ID or the Mac password.
    static func confirm(_ reason: String, _ done: @escaping (Bool) -> Void) {
        guard enabled else { return done(true) }
        watchLock()
        if Date() < okUntil { return done(true) }
        let ctx = LAContext()
        var err: NSError?
        guard ctx.canEvaluatePolicy(.deviceOwnerAuthentication, error: &err) else { return done(true) }
        ctx.evaluatePolicy(.deviceOwnerAuthentication, localizedReason: reason) { ok, _ in
            DispatchQueue.main.async {
                if ok { okUntil = Date().addingTimeInterval(grace) }
                done(ok)
            }
        }
    }

    func userContentController(_ c: WKUserContentController, didReceive m: WKScriptMessage, replyHandler: @escaping (Any?, String?) -> Void) {
        Self.confirm((m.body as? String) ?? "approve an agent request") { replyHandler($0, nil) }
    }
}

func desktopInputLocked() -> Bool {
    guard let session = CGSessionCopyCurrentDictionary() as? [String: Any] else { return true }
    return session["CGSSessionScreenIsLocked"] as? Bool == true || session["kCGSessionOnConsoleKey"] as? Bool == false
}
