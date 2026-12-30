import Foundation

struct OAttachment: Codable, Equatable {
    let id: String
}

@MainActor
func checkDrafts() {
    let url = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: url) }
    let key = "chat:root"
    let peer = "chat:@peer:root"
    let first = DraftStore(url: url).prepareSend(key, text: "hello", attachments: [], useQueue: true)
    let store = DraftStore(url: url)
    let other = store.prepareSend(peer, text: "hello", attachments: [], useQueue: true)
    precondition(first.id != other.id)
    store.reconcile(key, id: other.id, state: "failed")
    for state in ["unknown", "pending", "sent", "queued"] {
        store.reconcile(key, id: first.id, state: state)
        let retry = store.prepareSend(key, text: "hello", attachments: [], useQueue: false)
        precondition(retry.id == first.id && retry.useQueue)
    }
    store.reconcile(key, id: first.id, state: "failed")
    let next = store.prepareSend(key, text: "hello", attachments: [], useQueue: false)
    precondition(next.id != first.id && !next.useQueue)
    store.reconcile(key, id: next.id, state: "cancelled")
    let replacement = store.prepareSend(key, text: "hello", attachments: [], useQueue: true)
    precondition(replacement.id != next.id && replacement.useQueue)
    let edited = store.prepareSend(key, text: "hello", attachments: [OAttachment(id: "1")], useQueue: false)
    precondition(edited.id != replacement.id && !edited.useQueue)
    precondition(store.get(peer)?.commandId == other.id)
    print("Draft retry checks passed")
}

checkDrafts()
