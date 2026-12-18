import Foundation
import Network

/// WebSocket client for `/ws` with automatic reconnect and a heartbeat ping.
/// Delivers decoded `WSEvent`s and connection-state changes on the main actor.
final class LiveConnection: NSObject, URLSessionWebSocketDelegate {
    private let onEvent: (WSEvent) -> Void
    private let onState: (ConnectionState) -> Void

    // Callbacks come on URLSession's queue and timers; the lock guards the fields below.
    private let lock = NSLock()
    private var task: URLSessionWebSocketTask?
    private var session: URLSession!
    private var stopped = false
    private var attempt = 0
    private var retryScheduled = false
    private var retryGen = 0
    private var monitor: NWPathMonitor?
    private var lastPath: (satisfied: Bool, ifaces: [NWInterface.InterfaceType])?

    /// True when t is the socket in use; callbacks of an older socket do nothing.
    private func isCurrent(_ t: URLSessionWebSocketTask) -> Bool {
        lock.lock(); defer { lock.unlock() }
        return !stopped && task === t
    }

    init(onEvent: @escaping (WSEvent) -> Void, onState: @escaping (ConnectionState) -> Void) {
        self.onEvent = onEvent
        self.onState = onState
        super.init()
        let cfg = URLSessionConfiguration.default
        cfg.timeoutIntervalForRequest = 0 // long-lived socket
        session = URLSession(configuration: cfg, delegate: self, delegateQueue: nil)
    }

    func start() {
        lock.lock()
        stopped = false
        let needMonitor = monitor == nil
        lock.unlock()
        if needMonitor { startMonitor() }
        openSocket()
    }

    private func startMonitor() {
        let m = NWPathMonitor()
        lock.lock()
        if monitor != nil { lock.unlock(); return }
        monitor = m
        lock.unlock()
        m.pathUpdateHandler = { [weak self] path in
            guard let self else { return }
            let now = (path.status == .satisfied, path.availableInterfaces.map(\.type))
            self.lock.lock()
            let prev = self.lastPath
            self.lastPath = now
            self.lock.unlock()
            // The first update is the current state, not a change.
            guard let prev, now.0, !prev.satisfied || prev.ifaces != now.1 else { return }
            self.reconnectNow()
        }
        m.start(queue: DispatchQueue(label: "am.live.path"))
    }

    /// Drops the current socket and opens a new one at once; a pending backoff timer is voided.
    private func reconnectNow() {
        lock.lock()
        guard !stopped else { lock.unlock(); return }
        retryGen += 1
        attempt = 0
        lock.unlock()
        emitState(.connecting)
        openSocket()
    }

    /// Sends an immediate ping when returning to foreground; reconnects if the socket is dead or slow.
    func probeOrReconnect() {
        lock.lock()
        let active = !stopped
        let t = task
        lock.unlock()
        guard active else { return }
        guard let t else {
            reconnectNow()
            return
        }
        let pong = PongFlag()
        t.sendPing { [weak self] err in
            pong.set()
            guard let self, self.isCurrent(t) else { return }
            if err != nil { self.reconnectNow() }
        }
        DispatchQueue.global().asyncAfter(deadline: .now() + 2) { [weak self] in
            guard let self, self.isCurrent(t), !pong.done else { return }
            self.reconnectNow()
        }
    }

    func stop() {
        lock.lock()
        stopped = true
        let t = task
        task = nil
        let m = monitor
        monitor = nil
        lock.unlock()
        m?.cancel()
        t?.cancel(with: .goingAway, reason: nil)
        session.invalidateAndCancel() // the session holds this object as its delegate
    }

    private func openSocket() {
        guard let url = Config.wsURL else {
            emitState(.disconnected("bad URL"))
            return
        }
        var req = URLRequest(url: url)
        if let h = Config.authHeader {
            req.setValue(h, forHTTPHeaderField: "Authorization")
        }
        // Check before creating the task: stop() invalidates the session, and a task on it would fail.
        lock.lock()
        if stopped { lock.unlock(); return }
        let t = session.webSocketTask(with: req)
        // The first snapshot frame is several MB on a busy Mac; the 1 MB default drops the socket.
        t.maximumMessageSize = 64 * 1024 * 1024
        let old = task
        task = t
        retryScheduled = false
        lock.unlock()
        old?.cancel(with: .goingAway, reason: nil)
        t.resume()
        receive(t)
        schedulePing(t)
    }

    private func receive(_ t: URLSessionWebSocketTask) {
        t.receive { [weak self] result in
            guard let self, self.isCurrent(t) else { return }
            switch result {
            case .success(let message):
                switch message {
                case .data(let d):
                    if let ev = WSEvent(data: d) { self.emitEvent(ev) }
                case .string(let s):
                    if let d = s.data(using: .utf8), let ev = WSEvent(data: d) { self.emitEvent(ev) }
                @unknown default:
                    break
                }
                self.receive(t)
            case .failure(let err):
                self.handleDrop(t, err.localizedDescription)
            }
        }
    }

    private func schedulePing(_ t: URLSessionWebSocketTask) {
        DispatchQueue.global().asyncAfter(deadline: .now() + 20) { [weak self] in
            guard let self, self.isCurrent(t) else { return }
            let pong = PongFlag()
            t.sendPing { [weak self] err in
                pong.set()
                if let err { self?.handleDrop(t, err.localizedDescription); return }
                self?.schedulePing(t)
            }
            // A half-open link never answers the ping, and the dot would stay green on a dead socket.
            DispatchQueue.global().asyncAfter(deadline: .now() + 10) { [weak self] in
                if !pong.done { t.cancel(with: .goingAway, reason: nil); self?.handleDrop(t, "no answer to ping in 10 s") }
            }
        }
    }

    /// One drop of the current socket schedules one reconnect; the receive, ping and close callbacks all report it.
    private func handleDrop(_ t: URLSessionWebSocketTask, _ reason: String) {
        lock.lock()
        guard !stopped, task === t, !retryScheduled else { lock.unlock(); return }
        task = nil
        retryScheduled = true
        attempt += 1
        // Exponential from 0.5 s, capped at 20 s, with 50-100% jitter.
        let delay = min(0.5 * pow(2, Double(min(attempt - 1, 10))), 20) * Double.random(in: 0.5...1.0)
        let gen = retryGen
        lock.unlock()
        emitState(.disconnected(reason))
        DispatchQueue.global().asyncAfter(deadline: .now() + delay) { [weak self] in
            guard let self else { return }
            self.lock.lock()
            let go = !self.stopped && self.retryGen == gen
            self.lock.unlock()
            guard go else { return }
            self.emitState(.connecting)
            self.openSocket()
        }
    }

    // URLSessionWebSocketDelegate
    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask,
                    didOpenWithProtocol protocol: String?) {
        guard isCurrent(webSocketTask) else { return }
        lock.lock(); attempt = 0; lock.unlock()
        emitState(.connected)
    }

    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask,
                    didCloseWith closeCode: URLSessionWebSocketTask.CloseCode, reason: Data?) {
        handleDrop(webSocketTask, "closed")
    }

    private func emitEvent(_ ev: WSEvent) { DispatchQueue.main.async { self.onEvent(ev) } }
    private func emitState(_ st: ConnectionState) { DispatchQueue.main.async { self.onState(st) } }
}

private final class PongFlag: @unchecked Sendable {
    private let lock = NSLock()
    private var on = false
    func set() { lock.lock(); on = true; lock.unlock() }
    var done: Bool { lock.lock(); defer { lock.unlock() }; return on }
}
