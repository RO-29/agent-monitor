import SwiftUI

/// Settings, MCP servers: each agent CLI's servers with a Sign in button; the sign-in card shows at the top.
struct McpServersView: View {
    struct Server: Decodable, Hashable {
        var name: String
        var transport: String?
        var host: String?
        var state: String
    }
    struct Group: Decodable, Hashable {
        var agent: String
        var profile: String?
        var servers: [Server]
        var at: Int64
        var refreshing: Bool?
        var error: String?
    }
    private struct Reply: Decodable { var groups: [Group] }

    @State private var groups: [Group]?
    @State private var error: String?
    @State private var note: String?
    @Environment(\.dynamicTypeSize) private var typeSize

    private static let agents = ["claude": "Claude Code", "codex": "Codex", "cursor": "Cursor Agent", "opencode": "OpenCode", "pi": "Pi"]

    var body: some View {
        List {
            Section { LoginCardsSection().environment(\.defaultMinListRowHeight, 0) }.listRowBackground(Color.clear).listRowInsets(EdgeInsets())
            if let error { Section { Text(error).foregroundStyle(Tok.err) } }
            if let note { Section { Text(note).font(.footnote) } }
            if groups?.isEmpty == true { Section { Text("No agent CLI with MCP support is installed on this Mac.") } }
            ForEach(groups ?? [], id: \.self) { g in
                Section {
                    if let e = g.error { Text(e).foregroundStyle(Tok.err) }
                    ForEach(g.servers, id: \.self) { s in
                        (typeSize.isAccessibilitySize ? AnyLayout(VStackLayout(alignment: .leading, spacing: 8)) : AnyLayout(HStackLayout())) {
                            VStack(alignment: .leading, spacing: 2) {
                                Text(s.name).font(.body).lineLimit(3)
                                Text(s.host ?? s.transport ?? "").font(.caption).foregroundStyle(.secondary).lineLimit(2).truncationMode(.middle)
                                Text(label(s.state)).font(.caption.weight(.semibold)).foregroundStyle(s.state == "ok" ? Tok.ok : s.state == "failed" ? Tok.err : Tok.need)
                            }
                            if !typeSize.isAccessibilitySize { Spacer(minLength: 8) }
                            if s.transport != "stdio" {
                                Button(s.state == "needs-auth" ? "Sign in" : "Sign in again") { Task { await signIn(g, s) } }
                                    .buttonStyle(.bordered).frame(minHeight: 44).fixedSize()
                            }
                        }
                    }
                } header: {
                    Text((Self.agents[g.agent] ?? agentName(g.agent)) + (g.profile.map { $0.isEmpty ? "" : " · \($0)" } ?? "") + (g.refreshing == true ? " · reading…" : ""))
                }
                .listRowBackground(Tok.panel)
            }
        }
        .scrollContentBackground(.hidden)
        .background(Tok.bg)
        .navigationTitle("MCP servers")
        .toolbar { Button("Refresh") { Task { await load(refresh: true) } } }
        .task {
            await load(refresh: false)
            while !Task.isCancelled {
                try? await Task.sleep(for: .seconds(2))
                if groups?.contains(where: { $0.refreshing == true }) == true { await load(refresh: false) }
            }
        }
    }

    private func label(_ s: String) -> String {
        ["ok": "Connected", "needs-auth": "Needs sign-in", "failed": "Failed"][s] ?? "Unknown"
    }

    private func load(refresh: Bool) async {
        #if DEBUG
        if DebugRoute.sample {
            let at = Int64(Date().timeIntervalSince1970 * 1000)
            groups = [Group(agent: "claude", profile: nil, servers: [
                Server(name: "docs", transport: "http", host: "docs.example.com", state: "ok"),
                Server(name: "issue-tracker-with-a-very-long-server-name-for-the-wrap-test", transport: "http", host: "mcp.internal-gateway.region-one.cluster.example.org/v1/streamable/endpoint", state: "needs-auth"),
                Server(name: "files", transport: "stdio", host: nil, state: "failed"),
                Server(name: "search", transport: "sse", host: "search.example.net", state: "unknown")], at: at),
                Group(agent: "codex", profile: nil, servers: [Server(name: "docs", transport: "http", host: "docs.example.com", state: "ok")], at: at, refreshing: true),
                Group(agent: "claude", profile: "work", servers: [], at: at, error: "The claude CLI did not answer in 20 seconds.")]
            return
        }
        #endif
        do {
            groups = try await APIClient.shared.get("/api/mcp/servers" + (refresh ? "?refresh=1" : ""), as: Reply.self).groups
            error = nil
        } catch let e as APIError {
            error = e.status == 403 ? "This device may not see MCP servers." : e.message
        } catch { self.error = error.localizedDescription }
    }

    private func signIn(_ g: Group, _ s: Server) async {
        do {
            try await APIClient.shared.post("/api/mcp/servers/login", body: ["agent": g.agent, "profile": g.profile ?? "", "server": s.name])
            note = "Sign-in started for \(s.name). Its card shows at the top."
        } catch let e as APIError {
            error = e.status == 403 ? "This device can only view. Starting a sign-in needs control access." : e.message
        } catch { self.error = error.localizedDescription }
    }
}
