// Spotlight-style global Quick Switcher HUD (Ctrl+Option+K) for threads, pending items, and actions.
import Carbon
import Cocoa

let kQuickSwitcherHotkeyLabel = "⌃⌥K"

private final class QuickSwitcherPanel: NSPanel {
    var onEscape: (() -> Void)?
    var onCommandReturn: (() -> Void)?

    override var canBecomeKey: Bool { true }
    override var canBecomeMain: Bool { false }
    override func cancelOperation(_ sender: Any?) { onEscape?() }

    override func performKeyEquivalent(with e: NSEvent) -> Bool {
        let mods = e.modifierFlags.intersection(.deviceIndependentFlagsMask)
        if e.keyCode == UInt16(kVK_Escape) {
            onEscape?()
            return true
        }
        if mods.contains(.command) && (e.keyCode == UInt16(kVK_Return) || e.keyCode == UInt16(kVK_ANSI_KeypadEnter)) {
            onCommandReturn?()
            return true
        }
        // Route standard edit shortcuts into the search field when the panel is non-activating.
        if mods == .command, let k = e.charactersIgnoringModifiers?.lowercased() {
            let map: [String: Selector] = [
                "x": #selector(NSText.cut(_:)),
                "c": #selector(NSText.copy(_:)),
                "v": #selector(NSText.paste(_:)),
                "a": #selector(NSText.selectAll(_:)),
                "z": Selector(("undo:")),
            ]
            if k == "w" { onEscape?(); return true }
            if let sel = map[k], NSApp.sendAction(sel, to: nil, from: self) { return true }
        }
        return super.performKeyEquivalent(with: e)
    }
}

private final class QuickSwitcherRowView: NSTableRowView {
    override func drawSelection(in dirtyRect: NSRect) {
        guard selectionHighlightStyle != .none else { return }
        let rect = bounds.insetBy(dx: 8, dy: 2)
        let path = NSBezierPath(roundedRect: rect, xRadius: 10, yRadius: 10)
        NSColor.controlAccentColor.withAlphaComponent(0.22).setFill()
        path.fill()
    }
}

private final class QuickSwitcherCellView: NSTableCellView {
    private let dot = NSView()
    private let titleLabel = NSTextField(labelWithString: "")
    private let subtitleLabel = NSTextField(labelWithString: "")
    private let badgeLabel = NSTextField(labelWithString: "")

    override init(frame frameRect: NSRect) {
        super.init(frame: frameRect)
        build()
    }
    required init?(coder: NSCoder) { fatalError("unused") }

    private func build() {
        dot.translatesAutoresizingMaskIntoConstraints = false
        dot.wantsLayer = true
        dot.layer?.cornerRadius = 4
        addSubview(dot)

        titleLabel.translatesAutoresizingMaskIntoConstraints = false
        titleLabel.font = NSFont.systemFont(ofSize: 13.5, weight: .medium)
        titleLabel.textColor = .labelColor
        titleLabel.lineBreakMode = .byTruncatingTail
        addSubview(titleLabel)

        subtitleLabel.translatesAutoresizingMaskIntoConstraints = false
        subtitleLabel.font = NSFont.systemFont(ofSize: 11.5)
        subtitleLabel.textColor = .secondaryLabelColor
        subtitleLabel.lineBreakMode = .byTruncatingTail
        addSubview(subtitleLabel)

        badgeLabel.translatesAutoresizingMaskIntoConstraints = false
        badgeLabel.font = NSFont.monospacedSystemFont(ofSize: 10.5, weight: .medium)
        badgeLabel.textColor = .secondaryLabelColor
        badgeLabel.setContentHuggingPriority(.required, for: .horizontal)
        badgeLabel.setContentCompressionResistancePriority(.required, for: .horizontal)
        addSubview(badgeLabel)

        NSLayoutConstraint.activate([
            dot.leadingAnchor.constraint(equalTo: leadingAnchor, constant: 18),
            dot.centerYAnchor.constraint(equalTo: centerYAnchor),
            dot.widthAnchor.constraint(equalToConstant: 8),
            dot.heightAnchor.constraint(equalToConstant: 8),

            titleLabel.leadingAnchor.constraint(equalTo: dot.trailingAnchor, constant: 10),
            titleLabel.topAnchor.constraint(equalTo: topAnchor, constant: 7),
            titleLabel.trailingAnchor.constraint(lessThanOrEqualTo: badgeLabel.leadingAnchor, constant: -10),

            subtitleLabel.leadingAnchor.constraint(equalTo: titleLabel.leadingAnchor),
            subtitleLabel.topAnchor.constraint(equalTo: titleLabel.bottomAnchor, constant: 2),
            subtitleLabel.trailingAnchor.constraint(lessThanOrEqualTo: badgeLabel.leadingAnchor, constant: -10),

            badgeLabel.trailingAnchor.constraint(equalTo: trailingAnchor, constant: -18),
            badgeLabel.centerYAnchor.constraint(equalTo: centerYAnchor),
        ])
    }

    func configure(_ item: QuickItem) {
        dot.layer?.backgroundColor = item.dotColor.cgColor
        titleLabel.stringValue = item.title
        subtitleLabel.stringValue = item.subtitle
        badgeLabel.stringValue = item.hintBadge
    }
}

private enum QuickItemKind {
    case needsYou(NeedsYouRow)
    case thread(CompactThreadRow)
    case openPath(String)
    case toggleApprovals
}

private struct QuickItem {
    let id: String
    let title: String
    let subtitle: String
    let searchBlob: String
    let hintBadge: String
    let dotColor: NSColor
    let priority: Int
    let kind: QuickItemKind
}

final class QuickSwitcher: NSObject, NSWindowDelegate, NSTextFieldDelegate, NSTableViewDataSource, NSTableViewDelegate {
    private static let hotKeySig = OSType(0x414D_5153) // "AMQS"
    private static let hotKeyID: UInt32 = 2
    private static let cellID = NSUserInterfaceItemIdentifier("QuickSwitcherCell")

    var onOpen: ((String) -> Void)?
    var onToggleApprovals: (() -> Void)?
    var onDidAct: (() -> Void)?

    private let panel: QuickSwitcherPanel
    private let effectView = NSVisualEffectView()
    private let searchField = NSTextField()
    private let tableView = NSTableView()
    private let scrollView = NSScrollView()
    private let statusLabel = NSTextField(labelWithString: "")

    private var hotKey: EventHotKeyRef?
    private var hotKeyHandler: EventHandlerRef?
    private var threads: [CompactThreadRow] = []
    private var needsYou: [NeedsYouRow] = []
    private var filtered: [QuickItem] = []
    private var ignoringResign = false

    var isShown: Bool { panel.isVisible }

    override init() {
        panel = QuickSwitcherPanel(
            contentRect: NSRect(x: 0, y: 0, width: 600, height: 420),
            styleMask: [.borderless, .fullSizeContentView, .nonactivatingPanel],
            backing: .buffered,
            defer: false
        )
        super.init()
        configurePanel()
        buildUI()
    }

    func start() {
        installHotKey()
    }

    func stop() {
        hide()
        if let hk = hotKey {
            UnregisterEventHotKey(hk)
            hotKey = nil
        }
        if let h = hotKeyHandler {
            RemoveEventHandler(h)
            hotKeyHandler = nil
        }
    }

    func applyAppearance(_ mode: String) {
        panel.appearance = mode == "light" ? NSAppearance(named: .aqua) : mode == "dark" ? NSAppearance(named: .darkAqua) : nil
    }

    func toggle() {
        if panel.isVisible { hide() } else { show() }
    }

    func show() {
        placeOnActiveScreen()
        searchField.stringValue = ""
        rebuildItems()
        panel.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .ignoresCycle]
        panel.alphaValue = 0
        panel.makeKeyAndOrderFront(nil)
        panel.makeFirstResponder(searchField)
        NSAnimationContext.runAnimationGroup { ctx in
            ctx.duration = 0.12
            ctx.timingFunction = CAMediaTimingFunction(name: .easeOut)
            panel.animator().alphaValue = 1
        }
        fetchData()
    }

    func hide() {
        guard panel.isVisible else { return }
        panel.orderOut(nil)
    }

    private func configurePanel() {
        panel.isFloatingPanel = true
        panel.level = .floating
        panel.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .ignoresCycle]
        panel.isOpaque = false
        panel.backgroundColor = .clear
        panel.hasShadow = true
        panel.hidesOnDeactivate = false
        panel.isReleasedWhenClosed = false
        panel.isMovableByWindowBackground = true
        panel.delegate = self
        panel.onEscape = { [weak self] in self?.hide() }
        panel.onCommandReturn = { [weak self] in self?.executeSelected(primaryAction: true) }
    }

    private func buildUI() {
        effectView.material = .hudWindow
        effectView.blendingMode = .behindWindow
        effectView.state = .active
        effectView.wantsLayer = true
        effectView.layer?.cornerRadius = 16
        effectView.layer?.cornerCurve = .continuous
        effectView.layer?.masksToBounds = true
        effectView.layer?.borderWidth = 1
        effectView.layer?.borderColor = NSColor.separatorColor.withAlphaComponent(0.38).cgColor
        panel.contentView = effectView

        let icon = NSImageView()
        icon.translatesAutoresizingMaskIntoConstraints = false
        let iconCfg = NSImage.SymbolConfiguration(pointSize: 16, weight: .medium)
        icon.image = NSImage(systemSymbolName: "magnifyingglass", accessibilityDescription: "Search")?.withSymbolConfiguration(iconCfg)
        icon.contentTintColor = .secondaryLabelColor
        effectView.addSubview(icon)

        searchField.translatesAutoresizingMaskIntoConstraints = false
        searchField.isBordered = false
        searchField.drawsBackground = false
        searchField.focusRingType = .none
        searchField.font = NSFont.systemFont(ofSize: 16, weight: .regular)
        searchField.textColor = .labelColor
        searchField.placeholderString = "Search threads, pending items, or actions..."
        searchField.delegate = self
        effectView.addSubview(searchField)

        let shortcutTag = NSTextField(labelWithString: kQuickSwitcherHotkeyLabel)
        shortcutTag.translatesAutoresizingMaskIntoConstraints = false
        shortcutTag.font = NSFont.monospacedSystemFont(ofSize: 11, weight: .medium)
        shortcutTag.textColor = .tertiaryLabelColor
        effectView.addSubview(shortcutTag)

        let topDiv = makeDivider()
        effectView.addSubview(topDiv)

        let col = NSTableColumn(identifier: NSUserInterfaceItemIdentifier("main"))
        col.width = 600
        col.resizingMask = .autoresizingMask
        tableView.addTableColumn(col)
        tableView.columnAutoresizingStyle = .uniformColumnAutoresizingStyle
        tableView.headerView = nil
        tableView.backgroundColor = .clear
        tableView.rowHeight = 50
        tableView.intercellSpacing = .zero
        tableView.allowsEmptySelection = false
        tableView.selectionHighlightStyle = .regular
        tableView.dataSource = self
        tableView.delegate = self
        tableView.target = self
        tableView.action = #selector(rowClicked)
        tableView.doubleAction = #selector(rowDoubleClicked)

        scrollView.translatesAutoresizingMaskIntoConstraints = false
        scrollView.drawsBackground = false
        scrollView.borderType = .noBorder
        scrollView.hasVerticalScroller = true
        scrollView.autohidesScrollers = true
        scrollView.documentView = tableView
        effectView.addSubview(scrollView)

        let botDiv = makeDivider()
        effectView.addSubview(botDiv)

        let hints = NSTextField(labelWithString: "Up/Down Select   Return Open   Cmd+Return Approve or Resume   Esc Close")
        hints.translatesAutoresizingMaskIntoConstraints = false
        hints.font = NSFont.systemFont(ofSize: 11)
        hints.textColor = .secondaryLabelColor
        effectView.addSubview(hints)

        statusLabel.translatesAutoresizingMaskIntoConstraints = false
        statusLabel.font = NSFont.systemFont(ofSize: 11, weight: .medium)
        statusLabel.textColor = .secondaryLabelColor
        statusLabel.alignment = .right
        effectView.addSubview(statusLabel)

        NSLayoutConstraint.activate([
            icon.leadingAnchor.constraint(equalTo: effectView.leadingAnchor, constant: 16),
            icon.topAnchor.constraint(equalTo: effectView.topAnchor, constant: 17),
            icon.widthAnchor.constraint(equalToConstant: 20),
            icon.heightAnchor.constraint(equalToConstant: 20),

            searchField.leadingAnchor.constraint(equalTo: icon.trailingAnchor, constant: 10),
            searchField.trailingAnchor.constraint(equalTo: shortcutTag.leadingAnchor, constant: -10),
            searchField.centerYAnchor.constraint(equalTo: icon.centerYAnchor),

            shortcutTag.trailingAnchor.constraint(equalTo: effectView.trailingAnchor, constant: -16),
            shortcutTag.centerYAnchor.constraint(equalTo: icon.centerYAnchor),

            topDiv.topAnchor.constraint(equalTo: effectView.topAnchor, constant: 54),
            topDiv.leadingAnchor.constraint(equalTo: effectView.leadingAnchor),
            topDiv.trailingAnchor.constraint(equalTo: effectView.trailingAnchor),
            topDiv.heightAnchor.constraint(equalToConstant: 1),

            scrollView.topAnchor.constraint(equalTo: topDiv.bottomAnchor, constant: 4),
            scrollView.leadingAnchor.constraint(equalTo: effectView.leadingAnchor),
            scrollView.trailingAnchor.constraint(equalTo: effectView.trailingAnchor),
            scrollView.bottomAnchor.constraint(equalTo: botDiv.topAnchor, constant: -4),

            botDiv.leadingAnchor.constraint(equalTo: effectView.leadingAnchor),
            botDiv.trailingAnchor.constraint(equalTo: effectView.trailingAnchor),
            botDiv.bottomAnchor.constraint(equalTo: effectView.bottomAnchor, constant: -32),
            botDiv.heightAnchor.constraint(equalToConstant: 1),

            hints.leadingAnchor.constraint(equalTo: effectView.leadingAnchor, constant: 16),
            hints.centerYAnchor.constraint(equalTo: effectView.bottomAnchor, constant: -16),

            statusLabel.trailingAnchor.constraint(equalTo: effectView.trailingAnchor, constant: -16),
            statusLabel.centerYAnchor.constraint(equalTo: hints.centerYAnchor),
        ])
    }

    private func makeDivider() -> NSView {
        let d = NSView()
        d.translatesAutoresizingMaskIntoConstraints = false
        d.wantsLayer = true
        d.layer?.backgroundColor = NSColor.separatorColor.withAlphaComponent(0.35).cgColor
        return d
    }

    private func placeOnActiveScreen() {
        let mouse = NSEvent.mouseLocation
        let screen = NSScreen.screens.first { NSMouseInRect(mouse, $0.frame, false) } ?? NSScreen.main ?? NSScreen.screens.first
        let vf = screen?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1440, height: 900)
        let w: CGFloat = min(600, vf.width - 40)
        let h: CGFloat = min(420, vf.height - 80)
        let x = vf.midX - w / 2
        let y = vf.minY + vf.height * 0.62 - h / 2
        panel.setFrame(NSRect(x: x, y: max(vf.minY + 24, min(y, vf.maxY - h - 24)), width: w, height: h), display: false)
        tableView.sizeLastColumnToFit()
    }

    private func fetchData() {
        statusLabel.stringValue = "Syncing..."
        let group = DispatchGroup()
        var freshNeeds: NeedsYouList?
        var freshThreads: CompactThreadsResponse?

        group.enter()
        getDaemonJSON("/api/needs-you", timeout: 6) { (res: NeedsYouList?) in
            freshNeeds = res
            group.leave()
        }

        group.enter()
        getDaemonJSON("/api/v3/threads?compact=1&driven=1&days=14&limit=120", timeout: 6) { (res: CompactThreadsResponse?) in
            freshThreads = res
            group.leave()
        }

        group.notify(queue: .main) { [weak self] in
            guard let self else { return }
            if let freshNeeds { self.needsYou = freshNeeds.items }
            if let freshThreads { self.threads = freshThreads.threads }
            self.statusLabel.stringValue = ""
            self.rebuildItems()
        }
    }

    private func rebuildItems() {
        let q = searchField.stringValue.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let terms = q.split(whereSeparator: \.isWhitespace).map(String.init)
        var all: [QuickItem] = []

        for row in needsYou {
            let isResume = (row.promptKey ?? "").hasPrefix("cursor-resume:")
            let rawTitle = row.title?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            let title = !rawTitle.isEmpty ? rawTitle : (shortProjectName(row.cwd).isEmpty ? "Needs you" : shortProjectName(row.cwd))
            let rawDetail: String = row.approval?.summary ?? row.mcp?.summary ?? row.message ?? row.approval?.toolName ?? "Pending request"
            let detail = rawDetail.split(separator: "\n").first.map(String.init) ?? "Pending request"
            let agent = row.approval?.agent ?? row.agent ?? (isResume ? "cursor" : "agent")
            let badge = isResume ? "⌘↩ Resume" : canQuickApprove(row) ? "⌘↩ Approve" : "↩ Open"
            let color: NSColor = (isResume || row.kind == "error") ? .systemRed : .systemOrange
            let blob = [title, detail, agent, row.cwd ?? "", isResume ? "stopped resume cursor" : "needs you approval pending"].joined(separator: " ").lowercased()
            all.append(QuickItem(
                id: "ny:" + row.key,
                title: title,
                subtitle: "\(agent.capitalized): \(detail)",
                searchBlob: blob,
                hintBadge: badge,
                dotColor: color,
                priority: 0,
                kind: .needsYou(row)
            ))
        }

        let actions: [QuickItem] = [
            QuickItem(
                id: "act:now",
                title: "Open Now",
                subtitle: "Action: Open Now overview (/now)",
                searchBlob: "open now mission control dashboard overview action",
                hintBadge: "↩ Action",
                dotColor: .systemIndigo,
                priority: 1,
                kind: .openPath("/now")
            ),
            QuickItem(
                id: "act:new",
                title: "New thread",
                subtitle: "Action: Start a new agent thread (/w/new)",
                searchBlob: "new thread start agent compose action",
                hintBadge: "↩ Action",
                dotColor: .systemIndigo,
                priority: 1,
                kind: .openPath("/w/new")
            ),
            QuickItem(
                id: "act:approvals",
                title: "Toggle Approvals panel",
                subtitle: "Action: Show or hide floating approvals (\(kApprovalsHotkeyLabel))",
                searchBlob: "toggle approvals panel floating window action",
                hintBadge: "↩ Action",
                dotColor: .systemIndigo,
                priority: 1,
                kind: .toggleApprovals
            ),
        ]
        all.append(contentsOf: actions)

        let sortedThreads = threads.sorted { ($0.lastAt ?? 0) > ($1.lastAt ?? 0) }
        for t in sortedThreads {
            let title = [t.display, t.title, t.repo, shortProjectName(t.cwd), t.id]
                .compactMap { $0?.trimmingCharacters(in: .whitespacesAndNewlines) }
                .first(where: { !$0.isEmpty }) ?? t.id
            let agent = (t.tools?.first ?? t.kind ?? "thread").capitalized
            let repo = [t.repo, shortProjectName(t.cwd)].compactMap { $0 }.first(where: { !$0.isEmpty }) ?? ""
            let activity = t.liveActivity?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            let subParts = [agent, repo, activity].filter { !$0.isEmpty }
            let phase = t.phase ?? t.state ?? ""
            let color: NSColor = phase == "needs-you" ? .systemOrange
                : (phase == "working" || t.state == "running" || t.status == "running") ? .systemBlue
                : phase == "ready" ? .systemGreen : .tertiaryLabelColor
            let blob = [title, repo, t.cwd ?? "", agent, activity, t.id].joined(separator: " ").lowercased()
            all.append(QuickItem(
                id: "th:" + t.id,
                title: title,
                subtitle: subParts.joined(separator: " / "),
                searchBlob: blob,
                hintBadge: "↩ Open",
                dotColor: color,
                priority: (phase == "working" || phase == "needs-you") ? 2 : 3,
                kind: .thread(t)
            ))
        }

        if terms.isEmpty {
            filtered = all
        } else {
            let scored: [(QuickItem, Int)] = all.compactMap { item in
                guard terms.allSatisfy({ item.searchBlob.contains($0) }) else { return nil }
                let lowerTitle = item.title.lowercased()
                var score = item.priority * 10
                if lowerTitle.hasPrefix(q) { score -= 30 }
                else if lowerTitle.contains(q) { score -= 15 }
                return (item, score)
            }
            filtered = scored.sorted { $0.1 < $1.1 }.map { $0.0 }
        }

        tableView.reloadData()
        if !filtered.isEmpty {
            tableView.selectRowIndexes(IndexSet(integer: 0), byExtendingSelection: false)
            tableView.scrollRowToVisible(0)
        }
    }

    private func canQuickApprove(_ row: NeedsYouRow) -> Bool {
        if let a = row.approval { return (a.kind ?? "permission").lowercased() != "question" }
        if row.mcp != nil { return true }
        return row.kind == "prompt" && row.answerable == true && !(row.promptKey ?? "").isEmpty && !(row.sessionId ?? "").isEmpty
    }

    private func moveSelection(delta: Int) {
        guard !filtered.isEmpty else { return }
        let cur = tableView.selectedRow
        let next = cur < 0 ? 0 : min(max(0, cur + delta), filtered.count - 1)
        tableView.selectRowIndexes(IndexSet(integer: next), byExtendingSelection: false)
        tableView.scrollRowToVisible(next)
    }

    private func executeSelected(primaryAction: Bool) {
        let row = tableView.selectedRow
        guard row >= 0, row < filtered.count else { return }
        let item = filtered[row]
        switch item.kind {
        case .needsYou(let ny):
            if primaryAction {
                performPendingPrimaryAction(ny)
            } else {
                let target = ny.threadId?.isEmpty == false ? ny.threadId! : (ny.sessionId ?? "")
                let path = target.isEmpty ? "/needs" : "/w/" + encodePathSegment(target)
                hide()
                onOpen?(path)
            }
        case .thread(let t):
            hide()
            onOpen?("/w/" + encodePathSegment(t.id))
        case .openPath(let path):
            hide()
            onOpen?(path)
        case .toggleApprovals:
            hide()
            onToggleApprovals?()
        }
    }

    private func performPendingPrimaryAction(_ row: NeedsYouRow) {
        if (row.promptKey ?? "").hasPrefix("cursor-resume:") {
            let raw = extractCursorRawID(promptKey: row.promptKey, sessionId: row.sessionId, threadId: row.threadId)
            guard !raw.isEmpty else { NSSound.beep(); return }
            statusLabel.stringValue = "Resuming..."
            postDaemonJSON("/api/cursor/chat/\(encodePathSegment(raw))/resume", body: [:]) { [weak self] ok in
                if !ok { NSSound.beep() }
                self?.onDidAct?()
                self?.hide()
            }
            return
        }
        if let approval = row.approval, (approval.kind ?? "permission").lowercased() != "question" {
            ignoringResign = true
            TouchIDGate.confirm("approve an agent request") { [weak self] ok in
                guard let self else { return }
                self.ignoringResign = false
                guard ok else { return }
                postDaemonJSON("/api/approvals/\(encodePathSegment(approval.id))/decide", body: ["behavior": "allow", "surface": "mac"]) { ok in
                    if !ok { NSSound.beep() }
                    self.onDidAct?()
                    self.hide()
                }
            }
            return
        }
        if let mcp = row.mcp {
            ignoringResign = true
            TouchIDGate.confirm("approve an agent request") { [weak self] ok in
                guard let self else { return }
                self.ignoringResign = false
                guard ok else { return }
                postDaemonJSON("/api/permission/\(encodePathSegment(mcp.id))/respond", body: ["behavior": "allow"]) { ok in
                    if !ok { NSSound.beep() }
                    self.onDidAct?()
                    self.hide()
                }
            }
            return
        }
        if row.kind == "prompt", row.answerable == true, let sid = row.sessionId, !sid.isEmpty, let pk = row.promptKey, !pk.isEmpty {
            ignoringResign = true
            TouchIDGate.confirm("approve an agent request") { [weak self] ok in
                guard let self else { return }
                self.ignoringResign = false
                guard ok else { return }
                postDaemonJSON("/api/session/prompt/\(encodePathSegment(sid))", body: ["answer": "yes", "key": pk]) { ok in
                    if !ok { NSSound.beep() }
                    self.onDidAct?()
                    self.hide()
                }
            }
            return
        }
        // Fallback: open item in the workspace when no inline approve/resume applies.
        let target = row.threadId?.isEmpty == false ? row.threadId! : (row.sessionId ?? "")
        hide()
        onOpen?(target.isEmpty ? "/needs" : "/w/" + encodePathSegment(target))
    }

    // MARK: Delegates

    func windowDidResignKey(_ notification: Notification) {
        if !ignoringResign { hide() }
    }

    func controlTextDidChange(_ obj: Notification) {
        rebuildItems()
    }

    func control(_ control: NSControl, textView: NSTextView, doCommandBy commandSelector: Selector) -> Bool {
        switch commandSelector {
        case #selector(NSResponder.moveUp(_:)):
            moveSelection(delta: -1)
            return true
        case #selector(NSResponder.moveDown(_:)):
            moveSelection(delta: 1)
            return true
        case #selector(NSResponder.insertNewline(_:)):
            let cmd = NSApp.currentEvent?.modifierFlags.contains(.command) ?? false
            executeSelected(primaryAction: cmd)
            return true
        case #selector(NSResponder.cancelOperation(_:)):
            hide()
            return true
        default:
            return false
        }
    }

    func numberOfRows(in tableView: NSTableView) -> Int { filtered.count }

    func tableView(_ tableView: NSTableView, rowViewForRow row: Int) -> NSTableRowView? {
        QuickSwitcherRowView()
    }

    func tableView(_ tableView: NSTableView, viewFor tableColumn: NSTableColumn?, row: Int) -> NSView? {
        guard row >= 0, row < filtered.count else { return nil }
        let cell = (tableView.makeView(withIdentifier: QuickSwitcher.cellID, owner: self) as? QuickSwitcherCellView)
            ?? QuickSwitcherCellView(frame: .zero)
        cell.identifier = QuickSwitcher.cellID
        cell.configure(filtered[row])
        return cell
    }

    @objc private func rowClicked() {
        let r = tableView.clickedRow
        guard r >= 0, r < filtered.count else { return }
        tableView.selectRowIndexes(IndexSet(integer: r), byExtendingSelection: false)
        panel.makeFirstResponder(searchField)
    }

    @objc private func rowDoubleClicked() {
        let r = tableView.clickedRow
        guard r >= 0, r < filtered.count else { return }
        tableView.selectRowIndexes(IndexSet(integer: r), byExtendingSelection: false)
        let cmd = NSApp.currentEvent?.modifierFlags.contains(.command) ?? false
        executeSelected(primaryAction: cmd)
    }

    // MARK: Hotkey

    // Global Carbon hotkey Ctrl+Option+K checks its EventHotKeyID so Approvals Ctrl+Option+Space still fires.
    private func installHotKey() {
        guard hotKey == nil else { return }
        var spec = EventTypeSpec(eventClass: OSType(kEventClassKeyboard), eventKind: UInt32(kEventHotKeyPressed))
        InstallEventHandler(GetApplicationEventTarget(), { _, event, ud in
            guard let event, let ud else { return OSStatus(eventNotHandledErr) }
            var hk = EventHotKeyID()
            let err = GetEventParameter(
                event,
                EventParamName(kEventParamDirectObject),
                EventParamType(typeEventHotKeyID),
                nil,
                MemoryLayout<EventHotKeyID>.size,
                nil,
                &hk
            )
            guard err == noErr, hk.signature == QuickSwitcher.hotKeySig, hk.id == QuickSwitcher.hotKeyID else {
                return OSStatus(eventNotHandledErr)
            }
            let qs = Unmanaged<QuickSwitcher>.fromOpaque(ud).takeUnretainedValue()
            DispatchQueue.main.async { qs.toggle() }
            return noErr
        }, 1, &spec, Unmanaged.passUnretained(self).toOpaque(), &hotKeyHandler)
        let id = EventHotKeyID(signature: QuickSwitcher.hotKeySig, id: QuickSwitcher.hotKeyID)
        let st = RegisterEventHotKey(UInt32(kVK_ANSI_K), UInt32(controlKey | optionKey), id, GetApplicationEventTarget(), 0, &hotKey)
        if st != noErr {
            NSLog("agent-monitor: \(kQuickSwitcherHotkeyLabel) is taken by another app (status \(st)); use Window > Quick Switcher")
        }
    }
}
