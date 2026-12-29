import Foundation

/// Every message on `/ws` is one of four Go event types, multiplexed and
/// distinguished by its `kind` string:
///   sessions: snapshot | upsert | remove          (ServerEvent)
///   perms:    perm-add | perm-remove              (PermEvent)
///   panes:    pane-register | pane-forget | pane-name (PaneEvent)
///   talks:    talk-request | talk-resolved        (TalkEvent)
///   v3:       approval | approval-done            (ApprovalEvent)
enum WSEvent {
    case snapshot([Session])
    case upsert(Session)
    case remove(String)

    case permAdd(PermissionRequest)
    case permRemove(String)

    case paneRegister(PaneRegistration)
    case paneForget(String)
    case paneName(PaneRegistration)

    case talkRequest(Talk)
    case talkResolved(Talk)

    // Hook approvals (v3 bus): a pending or updated approval, and one that left pending.
    case approval(Approval)
    case approvalDone(Approval)

    // needs-you: the hello (threads true) or a change; thread: an open thread changed (parts: items, queue, question).
    case needsYou(threads: Bool)
    case thread(String, machine: String?, [String])
    case cursor(String, CursorChatState?)
    case claudeDesk(String, ClaudeDeskChatState?)

    case unknown(String)

    private struct ThreadEvent: Decodable { let id: String?; let machine: String?; let parts: [String]?; let threads: Bool? }

    private struct DynamicKey: CodingKey {
        var stringValue: String
        var intValue: Int? { nil }
        init?(stringValue: String) { self.stringValue = stringValue }
        init?(intValue: Int) { nil }
    }

    private struct CursorEvent: Decodable {
        let key: String
        let payload: CursorChatState?

        init(from decoder: Decoder) throws {
            let c = try decoder.container(keyedBy: DynamicKey.self)
            if let kKey = DynamicKey(stringValue: "key"), let k = try? c.decode(String.self, forKey: kKey), !k.isEmpty {
                key = k
                payload = DynamicKey(stringValue: "payload").flatMap { try? c.decode(CursorChatState.self, forKey: $0) }
                return
            }
            for dk in c.allKeys where dk.stringValue.hasPrefix("cursor:") {
                key = dk.stringValue
                payload = try? c.decode(CursorChatState.self, forKey: dk)
                return
            }
            key = ""
            payload = nil
        }
    }

    private struct KindPeek: Codable { let kind: String }

    private struct ServerEvent: Decodable {
        let kind: String
        let sessions: [Lossy<Session>]?
        let session: Session?
        let id: String?
    }
    private struct PermEvent: Codable {
        let kind: String
        let request: PermissionRequest?
        let id: String?
    }
    private struct PaneEvent: Codable {
        let kind: String
        let registration: PaneRegistration?
        let agentId: String?
    }
    private struct TalkEvent: Codable {
        let kind: String
        let talk: Talk?
    }
    private struct ApprovalEvent: Decodable {
        let approval: Approval?
    }

    init?(data: Data) {
        let dec = JSONDecoder()
        guard let peek = try? dec.decode(KindPeek.self, from: data) else { return nil }
        switch peek.kind {
        case "snapshot":
            guard let e = try? dec.decode(ServerEvent.self, from: data), let raw = e.sessions else { return nil }
            let decoded = raw.compactMap(\.value)
            if !raw.isEmpty && decoded.isEmpty { return nil }
            self = .snapshot(decoded)
        case "upsert":
            guard let s = (try? dec.decode(ServerEvent.self, from: data))?.session else { return nil }
            self = .upsert(s)
        case "remove":
            self = .remove((try? dec.decode(ServerEvent.self, from: data))?.id ?? "")
        case "perm-add":
            guard let r = (try? dec.decode(PermEvent.self, from: data))?.request else { return nil }
            self = .permAdd(r)
        case "perm-remove":
            self = .permRemove((try? dec.decode(PermEvent.self, from: data))?.id ?? "")
        case "pane-register":
            guard let r = (try? dec.decode(PaneEvent.self, from: data))?.registration else { return nil }
            self = .paneRegister(r)
        case "pane-name":
            guard let r = (try? dec.decode(PaneEvent.self, from: data))?.registration else { return nil }
            self = .paneName(r)
        case "pane-forget":
            self = .paneForget((try? dec.decode(PaneEvent.self, from: data))?.agentId ?? "")
        case "talk-request":
            guard let t = (try? dec.decode(TalkEvent.self, from: data))?.talk else { return nil }
            self = .talkRequest(t)
        case "talk-resolved":
            guard let t = (try? dec.decode(TalkEvent.self, from: data))?.talk else { return nil }
            self = .talkResolved(t)
        case "approval":
            guard let a = (try? dec.decode(ApprovalEvent.self, from: data))?.approval else { return nil }
            self = .approval(a)
        case "approval-done":
            guard let a = (try? dec.decode(ApprovalEvent.self, from: data))?.approval else { return nil }
            self = .approvalDone(a)
        case "needs-you":
            self = .needsYou(threads: (try? dec.decode(ThreadEvent.self, from: data))?.threads ?? false)
        case "thread":
            guard let e = try? dec.decode(ThreadEvent.self, from: data), let id = e.id else { return nil }
            self = .thread(id, machine: e.machine, e.parts ?? [])
        case "cursor":
            let e = try? dec.decode(CursorEvent.self, from: data)
            self = .cursor(e?.key ?? "", e?.payload)
        case "claude-desk":
            struct E: Decodable { let key: String?; let payload: ClaudeDeskChatState? }
            let e = try? dec.decode(E.self, from: data)
            self = .claudeDesk(e?.key ?? "", e?.payload)
        default:
            self = .unknown(peek.kind)
        }
    }
}
