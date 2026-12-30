import SwiftUI

// MARK: - One chat item

struct SendPosition {
    let ids: Set<String>
    let latest: Int64

    init(_ items: [WItem]) {
        ids = Set(items.filter { $0.kind == "user" }.map(\.id))
        latest = items.last?.startedAt ?? 0
    }
}

struct PendingMsg: Identifiable {
    let position: SendPosition
    let id = UUID()
    let text: String
    let queued: Bool
    var destination = "the terminal"
    let at = Date()
    static func norm(_ s: String) -> String { s.trimmingCharacters(in: .whitespacesAndNewlines) }
}

/// A sent message the transcript does not show yet: where it is, and a warning when it does not arrive.
struct PendingBubble: View {
    @Environment(\.horizontalSizeClass) private var sizeClass
    let msg: PendingMsg
    private var isCompact: Bool { sizeClass == .compact }
    var body: some View {
        let bubbleRadius: CGFloat = isCompact ? 16 : Radius.bubble
        TimelineView(.periodic(from: .now, by: 5)) { ctx in
            let late = ctx.date.timeIntervalSince(msg.at) > (msg.queued ? 600 : 90)
            let dest = msg.destination
            VStack(alignment: .trailing, spacing: 4) {
                Text(msg.text)
                    .font(Typo.ui(sizeClass, compact: 17, regular: 15)).foregroundStyle(Tok.fg).lineSpacing(3)
                    .padding(.horizontal, isCompact ? 14 : 13).padding(.vertical, isCompact ? 10 : 9)
                    .background(Tok.bubbleUser.opacity(0.65), in: RoundedRectangle(cornerRadius: bubbleRadius, style: .continuous))
                    .overlay {
                        if late {
                            RoundedRectangle(cornerRadius: bubbleRadius, style: .continuous)
                                .stroke(Tok.err, style: StrokeStyle(lineWidth: 1, dash: [4, 3]))
                        }
                    }
                Label(late ? "Not in the transcript yet. Check \(dest). Tap to hide." : msg.queued ? "Queued in \(dest)" : "Sent to \(dest)",
                      systemImage: late ? "exclamationmark.triangle" : msg.queued ? "tray.and.arrow.down" : "paperplane")
                    .font(.caption2).foregroundStyle(late ? Tok.err : Tok.muted)
            }
            .frame(maxWidth: .infinity, alignment: .trailing)
            .padding(.leading, isCompact ? 24 : 40)
        }
    }
}

/// The line above the first message that arrived since the last visit.
struct NewLine: View {
    var body: some View {
        HStack(spacing: 12) {
            Rectangle().fill(Tok.accent.opacity(0.24)).frame(height: 1)
            Text("New").font(.caption).foregroundStyle(Tok.accent)
            Rectangle().fill(Tok.accent.opacity(0.24)).frame(height: 1)
        }
        .padding(.vertical, 6)
        .accessibilityLabel("New messages start here")
    }
}

/// Pulsing run dot (`.d-run`).
struct WorkingPulse: View {
    var size: CGFloat = 7
    @State private var on = false
    var body: some View {
        StatusDot(color: Tok.run, size: size)
            .background(Circle().fill(Tok.runSoft).scaleEffect(on ? 2.2 : 1.2))
            .onAppear { withAnimation(.easeInOut(duration: 0.8).repeatForever()) { on = true } }
    }
}

struct ChatItemView: View {
    @Environment(\.horizontalSizeClass) private var sizeClass
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.focusReader) private var focusReader
    @Environment(\.readerMode) private var readerMode
    @ScaledMetric(relativeTo: .subheadline) private var compactIconWidth: CGFloat = 16
    @ScaledMetric(relativeTo: .subheadline) private var compactDotBaseline: CGFloat = 4.5
    let item: WItem
    let expanded: Bool
    var agent = "claude"
    var selecting = false
    var selected = false
    let toggle: () -> Void
    var onSelect: () -> Void = {}

    private var isCompact: Bool { sizeClass == .compact }
    private var running: Bool { ["started", "running", "inProgress"].contains(item.status) }
    private var dur: Int64 { item.endedAt.map { max(0, $0 - item.startedAt) } ?? 0 }

    var body: some View {
        switch item.kind {
        case "user" where item.by == "schedule":
            Text(WakeFold.title(item.text) + (item.wakeRuns.map { n in " · \(n) runs since \(Date(timeIntervalSince1970: Double(item.wakeSince ?? item.startedAt) / 1000).formatted(date: .omitted, time: .shortened)), same answer" } ?? ""))
                .font(.caption).foregroundStyle(Tok.muted).lineLimit(1)
                .frame(maxWidth: .infinity, alignment: .leading)
        case "user":
            let note = FileNote.split(item.text)
            let att = (item.attachments ?? []) + note.files
            let shown = note.text
            HStack(alignment: .center, spacing: 10) {
            if selecting {
                Image(systemName: selected ? "checkmark.circle.fill" : "circle")
                    .font(.title2)
                    .foregroundStyle(selected ? Tok.accent : Tok.line2)
                    .frame(width: 32)
                    .transition(.move(edge: .leading).combined(with: .opacity))
            }
            VStack(alignment: .trailing, spacing: 4) {
                if !att.isEmpty {
                    ForEach(att.filter { $0.mime.hasPrefix("image/") && $0.mime != "image/heic" }) { a in
                        OpenAttachment(att: a) { UploadThumb(att: a) }.allowsHitTesting(!selecting)
                    }
                    ForEach(att.filter { !$0.mime.hasPrefix("image/") || $0.mime == "image/heic" }) { a in
                        OpenAttachment(att: a) {
                            Label(a.name ?? "Attachment", systemImage: attachmentIcon(a.mime))
                                .font(.footnote.weight(.medium)).foregroundStyle(Tok.fg2).lineLimit(1)
                                .padding(.horizontal, 10).padding(.vertical, 6)
                                .background(Tok.panel2, in: Capsule())
                                .overlay(Capsule().stroke(Tok.line, lineWidth: 0.5))
                        }
                        .allowsHitTesting(!selecting)
                    }
                }
                if !shown.isEmpty {
                    Text(shown)
                        .font(Typo.ui(sizeClass, compact: 17, regular: 15))
                        .foregroundStyle(Tok.fg)
                        .lineSpacing(3)
                        .textSelection(.enabled)
                        .padding(.horizontal, isCompact ? 14 : 13).padding(.vertical, isCompact ? 10 : 9)
                        .background(Tok.bubbleUser, in: RoundedRectangle(cornerRadius: isCompact ? 16 : Radius.bubble, style: .continuous))
                        .contextMenu { CopyMenuItems(markdown: shown) }
                    if !selecting {
                        HStack(spacing: 4) {
                            Image(systemName: "person.fill").font(.caption2).foregroundStyle(Tok.fg2)
                                .accessibilityLabel("You")
                            Text(clock(item.startedAt)).font(.caption2.monospacedDigit()).foregroundStyle(Tok.muted)
                            CopyButton(markdown: shown)
                        }
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .trailing)
            .padding(.leading, selecting ? 0 : (isCompact ? 24 : 40))
            }
            .contentShape(Rectangle())
            .onTapGesture { if selecting { onSelect() } }
            .accessibilityAddTraits(selecting && selected ? .isSelected : [])
        case "agent":
            VStack(alignment: .leading, spacing: 4) {
                HStack(spacing: 5) {
                    AgentGlyph(agent: agent, size: 11)
                    Text(agentName(agent)).font(.caption.weight(.medium)).foregroundStyle(Tok.muted)
                    Text(clock(item.startedAt)).font(.caption2.monospacedDigit()).foregroundStyle(Tok.muted)
                }
                .accessibilityElement(children: .combine)
                let proseSize: CGFloat = switch readerMode {
                case .technical: isCompact ? 15.5 : 14
                case .calm: isCompact ? 17 : 15.5
                case .focus: isCompact ? 17.5 : 17
                }
                FoldedProse(text: item.text, size: proseSize)
                    .fontDesign(readerMode == .technical ? .default : .serif)
                    .contextMenu { CopyMenuItems(markdown: item.text) }
                if !selecting && !item.text.isEmpty {
                    HStack(spacing: 2) {
                        CopyButton(markdown: item.text)
                        Menu {
                            CopyMenuItems(markdown: item.text)
                        } label: {
                            Image(systemName: "ellipsis").font(.footnote.weight(.medium)).foregroundStyle(Tok.muted)
                                .frame(width: 32, height: 32).contentShape(Rectangle())
                        }
                        .accessibilityLabel("More copy options")
                    }
                    .padding(.leading, -8)
                }
            }
            .padding(.vertical, 2)
            .opacity(selecting ? 0.55 : 1)
        case "error":
            Text((item.text.isEmpty ? "Error" : item.text) + ((item.`repeat` ?? 0) > 1 ? "  ×\(item.`repeat`!) · last \(relativeTime(item.endedAt ?? item.startedAt))" : ""))
                .font(.subheadline).foregroundStyle(Tok.err)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, 12).padding(.vertical, 9)
                .background(Tok.errSoft, in: RoundedRectangle(cornerRadius: 8))
                .overlay(RoundedRectangle(cornerRadius: 8).stroke(Tok.err.opacity(0.4), lineWidth: 1))
        case "reasoning":
            thinking
        case "plan":
            if let todos = parseTodos(item.text) { todoBox(todos) } else { toolLine }
        default:
            toolLine
        }
    }

    private var commandDesc: String? {
        let rawCmd = (item.command ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let rawDesc = item.text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !rawCmd.isEmpty, !rawDesc.isEmpty, rawDesc != rawCmd, rawDesc != "Shell command", rawDesc != "You ran" else { return nil }
        return rawDesc
    }

    // Glyph, colour, label and right-hand meta, as DrivenChat.tsx renders a `.witem` row.
    private var row: (icon: String, color: Color, label: String, detail: String, meta: String, mono: Bool) {
        let first = item.text.trimmingCharacters(in: .whitespacesAndNewlines).components(separatedBy: "\n").first ?? ""
        let name = item.command ?? ""
        let failIcon = ("✗", Tok.err)
        switch item.kind {
        case "command":
            let (i, c) = running ? ("●", Tok.run) : item.failed ? failIcon : ("✓", Tok.muted)
            let cmd = (name.isEmpty ? item.text : name).components(separatedBy: "\n").first ?? ""
            let meta = running ? "running" : item.failed ? "exit \(item.exitCode.map(String.init) ?? "?")" : dur > 0 ? fmtDuration(dur) : ""
            if running, let desc = commandDesc {
                return (i, c, "", desc, meta, false)
            }
            return (i, c, "", cmd, meta, true)
        case "fileChange":
            let fs = item.files ?? []
            let add = fs.reduce(0) { $0 + $1.add }, del = fs.reduce(0) { $0 + $1.del }
            let what = fs.count == 1 ? (fs[0].path as NSString).lastPathComponent : fs.isEmpty ? first : "\(fs.count) files"
            let meta = fs.isEmpty && add == 0 && del == 0 ? "" : "+\(add) -\(del)"
            return ("±", Tok.need, item.status == "declined" ? "Edit declined" : "Edited", what, meta, true)
        case "mcp":
            let parts = name.components(separatedBy: "__")
            let label = parts.count >= 3 && parts[0] == "mcp" ? "\(parts[1]) · \(parts[2...].joined(separator: "__"))" : (name.isEmpty ? "MCP" : name)
            if running { return ("●", Tok.run, label, first, "running", false) }
            return item.failed ? (failIcon.0, failIcon.1, label, first, "", false) : ("·", Tok.muted, label, first, dur > 0 ? fmtDuration(dur) : "", false)
        case "web":
            let fetch = name.lowercased().contains("fetch") || first.hasPrefix("http")
            if running { return ("●", Tok.run, fetch ? "Fetch" : "Web search", first, "running", false) }
            return (fetch ? "↗" : "·", item.failed ? Tok.err : Tok.muted, fetch ? "Fetch" : "Web search", first, dur > 0 ? fmtDuration(dur) : "", false)
        default:
            if running { return ("●", Tok.run, name.isEmpty ? "Step" : name, first, "running", false) }
            if item.failed { return ("✗", Tok.err, name.isEmpty ? "Step" : name, first, item.status == "declined" ? "declined" : "", false) }
            switch name {
            case "Task", "Agent", "spawn_agent": return ("↳", Tok.muted, "Subagent", first, dur > 0 ? fmtDuration(dur) : "", false)
            case "Read": return ("·", Tok.muted, "Read", first, "", false)
            case "Grep", "Glob": return ("·", Tok.muted, "Search", first, "", false)
            default: return ("·", Tok.muted, name.isEmpty ? "Step" : name, first == name ? "" : first, "", false)
            }
        }
    }

    /// What VoiceOver reads for a tool row: kind, state and the line, never the glyph.
    private func spokenRow(_ r: (icon: String, color: Color, label: String, detail: String, meta: String, mono: Bool)) -> String {
        let kind = item.kind == "command" ? "Command" : item.kind == "fileChange" ? "File edit" : r.label.isEmpty ? "Step" : r.label
        let state = running ? "running" : item.failed ? "failed" : "done"
        return [kind, state, r.detail, r.meta == "running" ? "" : r.meta].filter { !$0.isEmpty }.joined(separator: ", ")
    }

    private var detail: String {
        var parts: [String] = []
        if item.kind == "command", let c = item.command, c.contains("\n") || c.count > 60 { parts.append("$ " + c) }
        if item.kind != "command", item.kind != "fileChange", !item.text.isEmpty { parts.append(item.text) }
        if let fs = item.files, !fs.isEmpty {
            parts.append(fs.map { "\($0.kind == "add" ? "new " : $0.kind == "delete" ? "deleted " : "")\($0.path)  +\($0.add) -\($0.del)" }.joined(separator: "\n"))
        }
        if let o = item.output?.trimmingCharacters(in: .whitespacesAndNewlines), !o.isEmpty { parts.append(o) }
        return parts.joined(separator: "\n\n")
    }

    /// A shell command this row ran: Bash or a ! command.
    private var copyableCommand: String? {
        guard item.kind == "command" else { return nil }
        let c = (item.command?.isEmpty == false ? item.command! : item.text).trimmingCharacters(in: .whitespacesAndNewlines)
        return c.isEmpty ? nil : c
    }

    private var isSubagent: Bool { item.kind != "command" && ["Task", "Agent", "spawn_agent"].contains(item.command ?? "") }

    @ViewBuilder private var copyMenu: some View {
        if let c = copyableCommand {
            Button { copyToPasteboard(cleanCommand(c), label: "Command copied") } label: { Label("Copy Command", systemImage: "terminal") }
        }
        if let o = item.output?.trimmingCharacters(in: .whitespacesAndNewlines), !o.isEmpty {
            Button { copyToPasteboard(o) } label: { Label("Copy Output", systemImage: "doc.on.doc") }
            Button { copyToPasteboard(isSubagent ? SlackFormat.toSlack(o) : "```\n\(o)\n```", label: "Copied for Slack") } label: {
                Label("Copy Output for Slack", systemImage: "number.square")
            }
            if let c = copyableCommand {
                Button { copyToPasteboard("```\n$ \(cleanCommand(c))\n\(o)\n```", label: "Copied as Markdown") } label: {
                    Label("Copy Command and Output", systemImage: "text.badge.plus")
                }
            }
            Button { Share.present([o]) } label: { Label("Share Output…", systemImage: "square.and.arrow.up") }
        }
        if item.kind != "command", !item.text.isEmpty {
            Button { copyToPasteboard(item.text) } label: { Label("Copy", systemImage: "doc.on.doc") }
        }
        if let fs = item.files, !fs.isEmpty {
            Button { copyToPasteboard(fs.map(\.path).joined(separator: "\n")) } label: { Label("Copy Paths", systemImage: "folder") }
        }
    }

    private var toolLine: some View {
        let r = row
        return VStack(alignment: .leading, spacing: 2) {
            Button(action: toggle) {
                HStack(spacing: 6) {
                    Text(r.icon).font(Typo.ui(sizeClass, compact: 14, regular: 12, .regular)).foregroundStyle(r.color).frame(width: isCompact ? compactIconWidth : 12)
                        .accessibilityHidden(true)
                    HStack(spacing: 5) {
                        if !r.label.isEmpty {
                            Text(r.label).font(Typo.ui(sizeClass, compact: 14.5, regular: 13, .regular)).foregroundStyle(item.failed ? Tok.err : Tok.muted)
                        }
                        if !r.detail.isEmpty {
                            Text(r.detail).font(r.mono ? Typo.mono(sizeClass, compact: 14, regular: 12.5) : Typo.ui(sizeClass, compact: 14.5, regular: 13))
                                .foregroundStyle(item.failed ? Tok.err : Tok.fg2)
                        }
                    }
                    .lineLimit(isCompact && dynamicTypeSize.isAccessibilitySize ? nil : 1)
                    .truncationMode(.tail)
                    Spacer(minLength: 4)
                    if running && item.startedAt > 0 {
                        TimelineView(.periodic(from: .now, by: 1)) { ctx in
                            let ms = max(0, Int64(ctx.date.timeIntervalSince1970 * 1000) - item.startedAt)
                            Text(ms >= 1000 ? fmtDuration(ms) : "running")
                                .font(.caption.monospaced()).foregroundStyle(Tok.muted)
                        }
                    } else if !r.meta.isEmpty {
                        Text(r.meta).font(.caption.monospaced()).foregroundStyle(item.failed ? Tok.err : Tok.muted)
                    }
                    Image(systemName: "chevron.right")
                        .font(.caption2)
                        .foregroundStyle(Tok.muted)
                        .rotationEffect(.degrees(expanded ? 90 : 0))
                }
                .padding(.horizontal, 4)
                .frame(minHeight: isCompact ? 44 : 36)
                .contentShape(Rectangle())
            }
            .buttonStyle(RowPress())
            .accessibilityLabel(spokenRow(r))
            .accessibilityValue(expanded ? "Expanded" : "Collapsed")
            .background(isSubagent ? Tok.subSoft : .clear, in: RoundedRectangle(cornerRadius: Radius.row))
            .contextMenu { copyMenu }
            if expanded, isSubagent, let o = item.output, !o.isEmpty {
                VStack(alignment: .leading, spacing: 6) {
                    if !item.text.isEmpty {
                        Text(item.text).font(.footnote).foregroundStyle(Tok.fg2).lineLimit(6)
                    }
                    FoldedProse(text: o, size: isCompact ? 16 : 15)
                    HStack { Spacer(); CopyButton(markdown: o) }
                }
                .padding(12)
                .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Radius.box))
                .overlay(alignment: .leading) { Rectangle().fill(Tok.sub).frame(width: 3).clipShape(RoundedRectangle(cornerRadius: 2)) }
                .overlay(RoundedRectangle(cornerRadius: Radius.box).stroke(Tok.line, lineWidth: 1))
                .contextMenu { CopyMenuItems(markdown: o) }
                .padding(.leading, 24)
            } else if expanded {
                ScrollView {
                    Text(detail.isEmpty ? "No output" : detail)
                        .font(isCompact ? Typo.mono(13) : .caption.monospaced())
                        .foregroundStyle(Tok.fg)
                        .lineSpacing(2)
                        .textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.horizontal, 10).padding(.vertical, 8)
                }
                .frame(maxHeight: 320)
                .background(Tok.panel2, in: RoundedRectangle(cornerRadius: Radius.row))
                .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
                .overlay(alignment: .topTrailing) {
                    Menu { copyMenu } label: {
                        Image(systemName: "doc.on.doc")
                            .font(.footnote.weight(.semibold))
                            .foregroundStyle(Tok.fg2)
                            .frame(width: 36, height: 36)
                            .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 8))
                    } primaryAction: {
                        if let c = copyableCommand { copyToPasteboard(cleanCommand(c), label: "Command copied") }
                        else { copyToPasteboard(detail) }
                    }
                    .padding(4)
                    .accessibilityLabel(copyableCommand == nil ? "Copy" : "Copy command")
                    .accessibilityHint("Long-press for output and Slack")
                }
                .padding(.leading, isCompact ? 12 : 32)
                .padding(.bottom, 4)
            }
        }
    }

    // Collapsed reasoning pill; expands inline on tap.
    private var thinking: some View {
        let raw = item.text.trimmingCharacters(in: .whitespacesAndNewlines)
        let first = (raw.components(separatedBy: "\n").first ?? "")
            .replacingOccurrences(of: #"^#+\s*"#, with: "", options: .regularExpression)
            .replacingOccurrences(of: "[*_`]+", with: "", options: .regularExpression)
            .trimmingCharacters(in: .whitespaces)
        let timeText = running ? "" : dur >= 1000 ? fmtDuration(dur) : !raw.isEmpty ? "briefly" : ""
        let label = (running ? "Thinking" : "Thought") + (timeText.isEmpty ? "" : " \(timeText)")
        return VStack(alignment: .leading, spacing: 4) {
            Button(action: toggle) {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    if running {
                        StatusDot(color: Tok.run, size: isCompact ? 6 : 5)
                            .alignmentGuide(.firstTextBaseline) { $0.height / 2 + (isCompact ? compactDotBaseline : 3.5) }
                    }
                    (Text(label).foregroundStyle(Tok.muted)
                        + Text(expanded || first.isEmpty ? "" : " · \(first)").foregroundStyle(Tok.muted))
                        .font(Typo.ui(sizeClass, compact: 14.5, regular: 13))
                        .fixedSize(horizontal: false, vertical: true)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    Image(systemName: "chevron.right")
                        .font(.caption2)
                        .foregroundStyle(Tok.muted)
                        .rotationEffect(.degrees(expanded ? 90 : 0))
                }
                .padding(.vertical, 4)
                .frame(minHeight: isCompact ? 42 : 34)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityValue(expanded ? "Expanded" : "Collapsed")
            if expanded {
                Group {
                    if raw.isEmpty {
                        Text("No text").font(.subheadline).foregroundStyle(Tok.fg2)
                    } else {
                        Prose(text: raw, size: isCompact ? 15 : 13.5, color: Tok.fg2)
                    }
                }
                .padding(.leading, 12)
                .padding(.vertical, 4)
                .overlay(alignment: .leading) { Rectangle().fill(Tok.line2).frame(width: 2) }
            }
        }
    }

    // `.wtodo`: the TodoWrite checklist.
    private func todoBox(_ todos: [Todo]) -> some View {
        let done = todos.filter { $0.status == "completed" }.count
        return VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 8) {
                Text("☰").foregroundStyle(Tok.muted).accessibilityHidden(true)
                Text("Plan").foregroundStyle(Tok.fg2)
                Spacer()
                Text("\(done)/\(todos.count) done").font(Typo.mono(11.5)).foregroundStyle(Tok.muted)
            }
            .font(Typo.ui(12.5, .semibold))
            ForEach(Array(todos.enumerated()), id: \.offset) { _, t in
                HStack(alignment: .firstTextBaseline, spacing: 8) {
                    ZStack {
                        RoundedRectangle(cornerRadius: 4)
                            .fill(t.status == "completed" ? Tok.ok : .clear)
                        RoundedRectangle(cornerRadius: 4)
                            .stroke(t.status == "completed" ? Tok.ok : t.status == "in_progress" ? Tok.run : Tok.line2, lineWidth: 1.5)
                        if t.status == "completed" {
                            Text("✓").font(Typo.ui(9, .bold)).foregroundStyle(Tok.panel)
                        } else if t.status == "in_progress" {
                            Circle().fill(Tok.run).frame(width: 5, height: 5)
                        }
                    }
                    .frame(width: 14, height: 14)
                    .alignmentGuide(.firstTextBaseline) { $0[.bottom] - 3 }
                    Text(t.content)
                        .font(Typo.ui(13, t.status == "in_progress" ? .semibold : .regular))
                        .foregroundStyle(t.status == "completed" ? Tok.muted : Tok.fg)
                        .strikethrough(t.status == "completed", color: Tok.muted)
                }
            }
        }
        .padding(.horizontal, 10).padding(.top, 6).padding(.bottom, 8)
        .overlay(RoundedRectangle(cornerRadius: Radius.row).stroke(Tok.line, lineWidth: 1))
    }
}

struct Todo { var content: String; var status: String }

/// "14:05" for a unix-millis time today, else "Mar 3".
func clock(_ ms: Int64) -> String {
    guard ms > 0 else { return "" }
    let d = Date(timeIntervalSince1970: Double(ms) / 1000)
    return Calendar.current.isDateInToday(d) ? d.formatted(date: .omitted, time: .shortened) : d.formatted(.dateTime.month(.abbreviated).day())
}

/// A TodoWrite payload ({todos:[...]} or an array) or a markdown checklist; nil when the text is prose.
func parseTodos(_ text: String) -> [Todo]? {
    let t = text.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !t.isEmpty else { return nil }
    if t.hasPrefix("{") || t.hasPrefix("["), let data = t.data(using: .utf8), let j = try? JSONSerialization.jsonObject(with: data) {
        let arr = (j as? [Any]) ?? ((j as? [String: Any])?["todos"] as? [Any]) ?? ((j as? [String: Any])?["plan"] as? [Any])
        if let arr, !arr.isEmpty {
            return arr.map { x in
                if let s = x as? String { return Todo(content: s, status: "pending") }
                let o = x as? [String: Any] ?? [:]
                let st = o["status"] as? String ?? ""
                let status = st == "completed" ? "completed" : (st == "in_progress" || st == "inProgress") ? "in_progress" : "pending"
                let c = (o["status"] as? String == "in_progress" ? o["activeForm"] as? String : nil)
                    ?? o["content"] as? String ?? o["step"] as? String ?? o["text"] as? String ?? ""
                return Todo(content: c, status: status)
            }
        }
    }
    let lines = t.components(separatedBy: "\n").map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
    let re = try? NSRegularExpression(pattern: #"^(?:[-*]|\d+[.)])\s+(?:\[([ xX~>])\]\s*)?(.+)$"#)
    guard lines.count >= 2, let re else { return nil }
    var out: [Todo] = []
    for l in lines {
        let ns = l as NSString
        guard let m = re.firstMatch(in: l, range: NSRange(location: 0, length: ns.length)) else { return nil }
        let box = m.range(at: 1).location == NSNotFound ? " " : ns.substring(with: m.range(at: 1)).lowercased()
        out.append(Todo(content: ns.substring(with: m.range(at: 2)),
                        status: box == "x" ? "completed" : (box == "~" || box == ">") ? "in_progress" : "pending"))
    }
    return out
}

/// Two-finger tap toggles full screen; in full screen a long scroll up brings the bars back (iOS 18 and later).
struct FullscreenGestures: ViewModifier {
    @Binding var fullscreen: Bool
    @State private var anchor: CGFloat?
    @State private var dragging = false

    func body(content: Content) -> some View {
        if #available(iOS 18.0, *) {
            content
                .gesture(TwoFingerTap { withAnimation(.snappy) { fullscreen.toggle() } })
                .onScrollPhaseChange { _, phase in
                    dragging = phase == .interacting || phase == .decelerating
                    if !dragging { anchor = nil }
                }
                .onScrollGeometryChange(for: CGFloat.self) { $0.contentOffset.y } action: { old, new in
                    // Only a scroll the reader drives counts; layout shifts from hiding the bars do not.
                    guard fullscreen, dragging else { anchor = nil; return }
                    if new > old { anchor = new; return }
                    if let a = anchor, a - new > 160 { withAnimation(.snappy) { fullscreen = false }; anchor = nil }
                }
        } else {
            content
        }
    }
}

@available(iOS 18.0, *)
struct TwoFingerTap: UIGestureRecognizerRepresentable {
    let action: () -> Void
    func makeUIGestureRecognizer(context: Context) -> UITapGestureRecognizer {
        let g = UITapGestureRecognizer()
        g.numberOfTouchesRequired = 2
        g.cancelsTouchesInView = false
        return g
    }
    func handleUIGestureRecognizerAction(_ recognizer: UITapGestureRecognizer, context: Context) {
        if recognizer.state == .ended { action() }
    }
}

/// The chip icon for an attachment's type.
func attachmentIcon(_ mime: String) -> String {
    if mime.hasPrefix("image/") { return "photo" }
    if mime.hasPrefix("video/") { return "film" }
    if mime.hasPrefix("audio/") { return "waveform" }
    if mime.contains("zip") || mime.contains("compressed") || mime.contains("rar") || mime.contains("tar") || mime.contains("gzip") { return "doc.zipper" }
    if mime.contains("spreadsheet") || mime.contains("excel") || mime == "text/csv" { return "tablecells" }
    return "doc"
}

/// Find in Chat and streaming follow, kept apart so the chat body stays small enough for the type checker.
struct FindFollow: ViewModifier {
    let view: ThreadChatView
    let proxy: ScrollViewProxy
    func body(content: Content) -> some View {
        let f = view.findState
        content
            .onChange(of: f.text) { _, _ in view.onFindText(proxy) }
            .onChange(of: f.at) { _, _ in view.jump(proxy) }
            .onChange(of: f.hits) { _, n in view.clampFind(n) }
            // A streamed reply grows one item: follow its text, not only new ids.
            .onChange(of: view.lastLen) { _, _ in view.follow(proxy) }
            .onChange(of: view.searchCacheKey) { _, _ in if f.on { view.refreshFind() } }
            .onChange(of: f.on) { _, _ in view.refreshFind() }
            .safeAreaInset(edge: .top, spacing: 0) { if f.on { view.findBarView } }
            .environment(\.chatAPI, view.chatAPI)
    }
}

/// Thread menu item: alert once when this thread's turn ends, even with "Finished" alerts off.
struct DoneBellItem: View {
    @Environment(AppStore.self) private var store
    let threadID: String
    var body: some View {
        let on = store.doneWatchTick >= 0 && DoneWatch.has(threadID)
        Button {
            DoneWatch.set(threadID, !on)
            store.doneWatchTick += 1
        } label: {
            Label(on ? "Stop Alert When Done" : "Alert Me When Done", systemImage: on ? "bell.slash" : "bell.badge")
        }
    }
}

/// Composer chip: the same bell, shown while the agent works.
struct DoneBellChip: View {
    @Environment(AppStore.self) private var store
    let threadID: String
    var body: some View {
        let on = store.doneWatchTick >= 0 && DoneWatch.has(threadID)
        Button {
            DoneWatch.set(threadID, !on)
            store.doneWatchTick += 1
        } label: {
            Label(on ? "Alert when done: on" : "Alert me when done", systemImage: on ? "bell.fill" : "bell")
                .font(.footnote.weight(.medium))
                .foregroundStyle(on ? Tok.accent : Tok.fg2)
                .frame(minHeight: 44)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .sensoryFeedback(.selection, trigger: on)
        .accessibilityValue(on ? "On" : "Off")
    }
}

/// Last item read per thread, in one UserDefaults entry kept to the 500 newest threads.
enum ChatSeen {
    private static let key = "chat.seenAll"
    static func get(_ id: String) -> Int64 {
        if let v = (UserDefaults.standard.dictionary(forKey: key)?[id] as? Double) { return Int64(v) }
        return Int64(UserDefaults.standard.double(forKey: "chat.seen:" + id)) // before the single entry
    }
    static func set(_ id: String, _ at: Int64) {
        var all = UserDefaults.standard.dictionary(forKey: key) as? [String: Double] ?? [:]
        all[id] = Double(at)
        if all.count > 500 {
            for (k, _) in all.sorted(by: { $0.value < $1.value }).prefix(all.count - 500) { all[k] = nil }
        }
        UserDefaults.standard.set(all, forKey: key)
        UserDefaults.standard.removeObject(forKey: "chat.seen:" + id)
    }
}

/// A terminal waiting on a first-run menu: the menu's own options, then the thread once the agent links.
struct HostWaitCard: View {
    @Environment(AppStore.self) private var store
    let hostID: String
    /// Started by Resume for the thread on screen: on link, stay here instead of opening the thread again.
    var resumed = false
    @State private var prompt: OHostPrompt?
    @State private var tail: [String] = []
    @State private var answering = false
    @State private var error: String?
    @State private var gone = false

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            if let p = prompt {
                Label(p.kind == "trust" ? "\(agentName(p.agent)) asks whether you trust this folder" : (p.title ?? "\(agentName(p.agent)) asks a question"),
                      systemImage: p.kind == "trust" ? "lock.shield" : "questionmark.circle")
                    .font(.headline).foregroundStyle(Tok.fg)
                if let f = p.folder {
                    Text(f).font(.caption.monospaced()).foregroundStyle(Tok.muted).lineLimit(1).truncationMode(.head)
                }
                if let error {
                    Label(error, systemImage: "exclamationmark.triangle.fill").font(.caption).foregroundStyle(Tok.err)
                }
                VStack(spacing: 8) {
                    // Deny-like options go last and red, whatever order the terminal lists them in.
                    ForEach(p.options.filter { !isDeny($0) } + p.options.filter(isDeny), id: \.id) { o in
                        Button { Task { await answer(o.id) } } label: { Text(o.label).multilineTextAlignment(.center) }
                            .buttonStyle(.am(isDeny(o) ? .deny : .allow, big: true, full: true))
                    }
                }
                .disabled(answering)
            } else {
                HStack(spacing: 8) {
                    if !gone { ProgressView() }
                    Text(gone ? "This terminal closed before the agent started." : "Starting. The thread opens when the agent links its session.")
                        .font(.subheadline).foregroundStyle(Tok.muted)
                }
                if !tail.isEmpty {
                    Text(tail.suffix(12).joined(separator: "\n"))
                        .font(.caption.monospaced()).foregroundStyle(Tok.fg2)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(10)
                        .background(Tok.panel2, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                }
            }
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(prompt != nil ? Tok.needSoft : Tok.panel, in: RoundedRectangle(cornerRadius: 8, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke(prompt != nil ? Tok.need : Tok.line, lineWidth: 1))
        .task(id: hostID) { await poll() }
    }

    private func isDeny(_ o: OHostPrompt.Option) -> Bool {
        let l = o.label.lowercased()
        return o.id == "deny" || o.id == "cancel" || l.hasPrefix("no") || l.contains("exit") || l.contains("cancel")
    }

    private func poll() async {
        while !Task.isCancelled {
            do {
                let h = try await APIClient.shared.hostInfo(hostID)
                gone = false
                if let aid = h.agentId, !aid.isEmpty {
                    await store.loadThreads()
                    if resumed { await store.loadNeedsYou() } else { store.openThread(aid) }
                    return
                }
                if !answering, h.prompt != prompt { prompt = h.prompt; error = nil }
                tail = h.screenTail ?? []
            } catch let e as APIError where e.status == 404 {
                gone = true; prompt = nil
            } catch {}
            try? await Task.sleep(nanoseconds: 1_500_000_000)
        }
    }

    private func answer(_ option: String) async {
        answering = true
        defer { answering = false }
        do {
            try await APIClient.shared.answerHost(hostID, option: option)
            prompt = nil
            await store.loadNeedsYou()
        } catch {
            self.error = error.localizedDescription
        }
    }
}
