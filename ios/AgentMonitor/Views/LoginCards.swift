import SwiftUI
import UIKit
import WebKit

/// A terminal on the Mac that waits for a sign-in, a password, or an answer to an agent's run.
struct LoginFlow: Decodable, Identifiable, Hashable {
    var id: String
    var kind: String
    var cli: String?
    var url: String?
    var code: String?
    var port: Int?
    var needEnter: Bool?
    var prompt: String?
    var screen: String?
    var runId: String?
    var command: String?
    var reason: String?
    var agent: String?
    var cwd: String?
    var at: Int64
}

private struct LoginList: Decodable { var logins: [LoginFlow] }

struct LoginCardsSection: View {
    @Environment(AppStore.self) private var store
    @State private var list: [LoginFlow] = []

    var body: some View {
        VStack(spacing: 12) {
            ForEach(list) { f in
                LoginCard(f: f) { list.removeAll { $0.id == f.id } }
            }
        }
        .task(id: store.cardsTick) {
            // A "login" event reloads at once; run cards also change their screen, so the loop stays short while one shows.
            while !Task.isCancelled {
                if let r = try? await APIClient.shared.get("/api/logins", as: LoginList.self), r.logins != list { list = r.logins }
                try? await Task.sleep(for: .seconds(list.contains { $0.kind == "run" } ? 2 : 20))
            }
        }
    }
}

private struct LoginCard: View {
    let f: LoginFlow
    let done: () -> Void
    @State private var value = ""
    @State private var hide = false
    @State private var busy = false
    @State private var note: String?
    @State private var error: String?
    @State private var web = false

    private var who: String { f.cli ?? f.agent ?? ((f.cwd ?? "") as NSString).lastPathComponent }
    private var title: String {
        switch f.kind {
        case "password": return "\(who) asks for a password"
        case "run": return "\(who) runs a command that may wait for you"
        default: return "\(who) waits for you to sign in"
        }
    }
    private var link: URL? { f.url.flatMap(URL.init(string:)) }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Label {
                Text(title).font(Typo.ui(13, .semibold))
            } icon: { Image(systemName: f.kind == "password" ? "key.fill" : f.kind == "run" ? "terminal" : "person.badge.key").foregroundStyle(Tok.need) }
            if let r = f.reason, !r.isEmpty { Text(r).font(Typo.ui(13)).foregroundStyle(Tok.fg2) }
            if let c = f.command { Text(c).font(Typo.mono(12)).foregroundStyle(Tok.fg2).lineLimit(3) }
            content
            if let note { Text(note).font(Typo.ui(12.5)).foregroundStyle(Tok.ok) }
            if let error { Text(error).font(Typo.ui(12.5)).foregroundStyle(Tok.err) }
        }
        .padding(14)
        .background(Tok.panel, in: RoundedRectangle(cornerRadius: 8))
        .sheet(isPresented: $web) {
            if let link {
                LoginWebSheet(url: link) { cb in
                    web = false
                    Task { await callback(cb.absoluteString) }
                }
            }
        }
    }

    @ViewBuilder private var content: some View {
        switch f.kind {
        case "callback":
            Button("Sign in here") { web = true }.buttonStyle(.am(.pri, full: true)).disabled(busy || link == nil)
            Text("The page opens in this app. When the sign-in ends, the app sends the result to the CLI on the Mac.")
                .font(Typo.ui(11.5)).foregroundStyle(Tok.muted)
            if let link { Link("Open in Safari instead", destination: link).font(Typo.ui(13)) }
            field("http://localhost:\(f.port ?? 0)/…", secure: false)
            HStack {
                Button("Paste") { value = UIPasteboard.general.string ?? "" }
                Button(busy ? "Sending…" : "Send address to the Mac") { Task { await callback(value) } }
                    .buttonStyle(.am(.pri)).disabled(busy || value.isEmpty)
            }
            Text("From Safari: after you sign in, the page does not load. Copy its address and paste it here.")
                .font(Typo.ui(11.5)).foregroundStyle(Tok.muted)
            dismissButton
        case "device":
            if let c = f.code {
                HStack {
                    Text(c).font(Typo.mono(24, .semibold)).textSelection(.enabled)
                    Spacer()
                    Button("Copy") { UIPasteboard.general.string = c; note = "Code copied" }.buttonStyle(.am())
                }
            }
            if let link { Link("Open the sign-in page", destination: link).font(Typo.ui(14, .semibold)) }
            if f.needEnter == true {
                Button("Press Enter on the Mac") { Task { await act("key", ["key": "Enter"], finish: false) } }.disabled(busy)
            }
            Text("Sign in and enter the code. The CLI on the Mac sees it by itself.").font(Typo.ui(11.5)).foregroundStyle(Tok.muted)
            dismissButton
        case "paste":
            if let link { Link("Open the sign-in page", destination: link).font(Typo.ui(14, .semibold)) }
            field("Code from the browser", secure: false)
            Button(busy ? "Sending…" : "Type it into the terminal") { Task { await act("type", ["text": value], finish: true) } }
                .buttonStyle(.am(.pri)).disabled(busy || value.isEmpty)
            dismissButton
        case "password":
            if let p = f.prompt { Text(p).font(Typo.mono(12)).foregroundStyle(Tok.fg2) }
            field("Password", secure: true)
            Button(busy ? "Sending…" : "Type it into the terminal") { Task { await act("type", ["text": value, "secret": true], finish: true) } }
                .buttonStyle(.am(.pri)).disabled(busy || value.isEmpty)
            Text("It goes to the terminal through a tmux buffer. It never goes into the chat or a transcript.")
                .font(Typo.ui(11.5)).foregroundStyle(Tok.muted)
            dismissButton
        default:
            if let s = f.screen, !s.isEmpty {
                ScrollView(.horizontal) {
                    Text(s).font(Typo.mono(11)).foregroundStyle(Tok.fg).textSelection(.enabled).fixedSize()
                }
                .frame(maxHeight: 200)
                .padding(8)
                .background(Tok.panel2, in: RoundedRectangle(cornerRadius: 6))
            }
            field("Answer", secure: hide)
            Toggle("Hide what I type", isOn: $hide).font(Typo.ui(12.5))
            HStack {
                Button("Send") { Task { await act("type", ["text": value, "secret": hide], finish: false) } }
                    .buttonStyle(.am(.pri)).disabled(busy || value.isEmpty)
                Button("Enter") { Task { await act("key", ["key": "Enter"], finish: false) } }.disabled(busy)
                Button("Stop") { Task { await act("key", ["key": "C-c"], finish: false) } }.disabled(busy)
            }
        }
    }

    @ViewBuilder private func field(_ hint: String, secure: Bool) -> some View {
        Group {
            if secure { SecureField(hint, text: $value).textContentType(.password) } else { TextField(hint, text: $value) }
        }
        .font(Typo.mono(13))
        .autocorrectionDisabled()
        .textInputAutocapitalization(.never)
        .padding(10)
        .background(Tok.panel2, in: RoundedRectangle(cornerRadius: 8))
    }

    private var dismissButton: some View {
        Button("Dismiss") { Task { await act("dismiss", [:], finish: true) } }.font(Typo.ui(12.5)).foregroundStyle(Tok.muted).disabled(busy)
    }

    private func act(_ action: String, _ body: [String: Any], finish: Bool) async {
        busy = true
        error = nil
        defer { busy = false }
        do {
            _ = try await APIClient.shared.post("/api/logins/\(f.id)/\(action)", body: body)
            value = ""
            if finish { done() }
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func callback(_ raw: String) async {
        busy = true
        error = nil
        defer { busy = false }
        do {
            let data = try await APIClient.shared.post("/api/logins/\(f.id)/callback", body: ["url": raw.trimmingCharacters(in: .whitespacesAndNewlines)], timeout: 30)
            let obj = (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:]
            if obj["ok"] as? Bool == true {
                value = ""
                UINotificationFeedbackGenerator().notificationOccurred(.success)
                done()
            } else {
                error = "The CLI answered \(obj["status"] ?? "?"): \(obj["text"] ?? "")"
            }
        } catch {
            self.error = error.localizedDescription
        }
    }
}

/// The sign-in page in a web view; the redirect to the Mac's localhost is caught and handed back, never loaded.
private struct LoginWebSheet: View {
    let url: URL
    let onCallback: (URL) -> Void
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            LoginWebView(url: url, onCallback: onCallback)
                .ignoresSafeArea(edges: .bottom)
                .navigationTitle(url.host ?? "Sign in")
                .navigationBarTitleDisplayMode(.inline)
                .toolbar { ToolbarItem(placement: .cancellationAction) { Button("Close") { dismiss() } } }
        }
    }
}

private struct LoginWebView: UIViewRepresentable {
    let url: URL
    let onCallback: (URL) -> Void

    func makeCoordinator() -> Coordinator { Coordinator(onCallback) }

    func makeUIView(context: Context) -> WKWebView {
        let w = WKWebView(frame: .zero, configuration: WKWebViewConfiguration())
        // Google refuses sign-in in an embedded web view that names itself; the Safari agent string passes.
        w.customUserAgent = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1"
        w.navigationDelegate = context.coordinator
        w.load(URLRequest(url: url))
        return w
    }

    func updateUIView(_ uiView: WKWebView, context: Context) {}

    final class Coordinator: NSObject, WKNavigationDelegate {
        let onCallback: (URL) -> Void
        var sent = false
        init(_ cb: @escaping (URL) -> Void) { onCallback = cb }

        @MainActor
        func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction) async -> WKNavigationActionPolicy {
            guard let u = navigationAction.request.url, u.scheme == "http", ["localhost", "127.0.0.1", "::1"].contains(u.host ?? "") else { return .allow }
            if !sent {
                sent = true
                onCallback(u)
            }
            return .cancel
        }
    }
}

/// Starts a command in a terminal on the Mac, for example a CLI sign-in; its card then shows above.
struct RunStarterSection: View {
    @State private var command = ""
    @State private var folder = ""
    @State private var busy = false
    @State private var error: String?

    var body: some View {
        DisclosureGroup("Run a command on the Mac") {
            VStack(alignment: .leading, spacing: 8) {
                TextField("atlas auth login", text: $command)
                    .font(Typo.mono(13)).autocorrectionDisabled().textInputAutocapitalization(.never)
                    .padding(10).background(Tok.panel2, in: RoundedRectangle(cornerRadius: 8))
                TextField("Folder (default ~)", text: $folder)
                    .font(Typo.mono(13)).autocorrectionDisabled().textInputAutocapitalization(.never)
                    .padding(10).background(Tok.panel2, in: RoundedRectangle(cornerRadius: 8))
                Button(busy ? "Starting…" : "Run") { Task { await start() } }
                    .buttonStyle(.am(.pri)).disabled(busy || command.trimmingCharacters(in: .whitespaces).isEmpty)
                Text("A card shows its output, sign-in links and password prompts. It stops after 1 hour.")
                    .font(Typo.ui(11.5)).foregroundStyle(Tok.muted)
                if let error { Text(error).font(Typo.ui(12.5)).foregroundStyle(Tok.err) }
            }
            .padding(.top, 8)
        }
        .font(Typo.ui(13, .semibold))
        .padding(14)
        .background(Tok.panel, in: RoundedRectangle(cornerRadius: 8))
    }

    private func start() async {
        busy = true
        error = nil
        defer { busy = false }
        do {
            _ = try await APIClient.shared.post("/api/runs/start", body: ["command": command, "cwd": folder])
            command = ""
        } catch {
            self.error = error.localizedDescription
        }
    }
}
