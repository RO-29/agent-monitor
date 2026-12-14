import SwiftUI

/// Dedicated Needs you tab with Waiting cards and Recent alerts toggle.
struct NeedsTabView: View {
    @Environment(AppStore.self) private var store
    @State private var filter = ""

    var body: some View {
        @Bindable var store = store
        NavigationStack {
            VStack(spacing: 0) {
                Picker("View", selection: $store.needsRecent) {
                    Text("Waiting").tag(false)
                    Text("Recent").tag(true)
                }
                .pickerStyle(.segmented)
                .padding(.horizontal, 16)
                .padding(.top, 8)
                .padding(.bottom, 10)

                if store.needsRecent {
                    recentContent
                } else {
                    waitingContent
                }
            }
            .background(Tok.bg)
            .navigationTitle("Needs you")
            .toolbar {
                ToolbarItem(placement: .topBarLeading) { ConnectionChip(onlyWhenDown: true) }
                if store.needsRecent {
                    ToolbarItem(placement: .topBarTrailing) { AlertsMenu(filter: $filter) }
                } else {
                    ToolbarItem(placement: .topBarTrailing) { ComposeButton() }
                }
            }
        }
    }

    private var waitingContent: some View {
        ScrollViewReader { proxy in
            ScrollView {
                VStack(alignment: .leading, spacing: 16) {
                    NeedsCards()
                    if store.needsYouItems.isEmpty && store.remoteNeedCount == 0 {
                        EmptyHint(
                            icon: "checkmark.circle",
                            title: "All clear",
                            subtitle: "Approvals, questions, and stopped sessions appear here."
                        )
                    }
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 12)
            }
            .background(Tok.bg)
            .refreshable {
                await store.loadApprovals()
                await store.loadNeedsYou()
            }
            .onChange(of: store.focusApproval) { _, id in
                if let id { withAnimation { proxy.scrollTo(id, anchor: .top) } }
            }
            .onAppear {
                if let id = store.focusApproval {
                    DispatchQueue.main.asyncAfter(deadline: .now() + 0.15) {
                        withAnimation { proxy.scrollTo(id, anchor: .top) }
                    }
                }
            }
        }
    }

    private var recentContent: some View {
        ScrollView {
            RecentAlertsSection(filter: filter)
                .padding(.horizontal, 16)
                .padding(.bottom, 16)
        }
        .background(Tok.bg)
        .refreshable { await store.loadAlerts() }
        .task { await store.loadAlerts() }
    }
}
