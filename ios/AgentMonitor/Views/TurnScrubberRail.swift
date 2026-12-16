import SwiftUI
import UIKit

struct TurnScrubberEntry: Identifiable, Equatable {
    enum Status: Equatable {
        case ok, run, need, err
    }

    let id: String
    let scrollId: String
    let number: Int
    let prompt: String
    let reply: String
    let time: String
    let status: Status
    let steps: Int
}

enum TurnScrubberBuilder {
    static func build(
        top: [WItem],
        kids: [String: [WItem]],
        running: Bool,
        threadError: String?,
        asks: [Approval],
        prompts: [NeedsYouItem]
    ) -> [TurnScrubberEntry] {
        var out: [TurnScrubberEntry] = []
        var curItems: [WItem] = []
        var curRunId = ""

        func flush(isLast: Bool) {
            guard let first = curItems.first else { return }
            let userItem = curItems.first { $0.kind == "user" }
            let leadCmd = curItems.first { $0.kind == "command" || $0.kind == "bang" }
            let rawPrompt: String
            if let u = userItem {
                if u.by == "schedule" {
                    rawPrompt = WakeFold.title(u.text)
                } else {
                    let note = FileNote.split(u.text)
                    let trimmed = collapseWhitespace(note.text)
                    rawPrompt = trimmed.isEmpty ? (note.files.isEmpty ? "Message" : "Attached file") : trimmed
                }
            } else if let cmd = leadCmd {
                let rawCmd = (cmd.command?.isEmpty == false ? cmd.command : nil) ?? cmd.text
                let c = collapseWhitespace(rawCmd)
                rawPrompt = c.isEmpty ? "Command" : c
            } else {
                rawPrompt = "Turn"
            }

            let lastAgent = curItems.last { $0.kind == "agent" && !$0.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
            let firstErr = curItems.first { $0.kind == "error" && !$0.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
            let reply = stripMarkdownSnippet(lastAgent?.text ?? firstErr?.text ?? "", maxLen: 160)

            var stepCount = 0
            var hasErr = false
            var hasRunning = false
            var hasNeed = false
            for item in curItems {
                if item.kind != "user" && item.kind != "agent" && item.kind != "error" {
                    stepCount += 1
                }
                if let sub = kids[item.id] {
                    stepCount += sub.count
                }
                if item.kind == "error" || item.status == "failed" { hasErr = true }
                if item.status == "started" {
                    if item.kind == "question" || item.kind == "approval" { hasNeed = true }
                    else { hasRunning = true }
                }
            }

            let st: TurnScrubberEntry.Status
            if hasNeed { st = .need }
            else if hasRunning || (isLast && running) { st = .run }
            else if hasErr { st = .err }
            else { st = .ok }

            let prompt = truncate(rawPrompt, maxLen: 180)
            let stamp = first.startedAt > 0 ? clock(first.startedAt) : ""
            out.append(TurnScrubberEntry(
                id: "turn:\(first.id)",
                scrollId: first.id,
                number: out.count + 1,
                prompt: prompt.isEmpty ? "Turn" : prompt,
                reply: reply,
                time: stamp,
                status: st,
                steps: stepCount
            ))
            curItems.removeAll(keepingCapacity: true)
            curRunId = ""
        }

        for it in top {
            let startsNew: Bool
            if curItems.isEmpty {
                startsNew = false
            } else if it.kind == "user" {
                startsNew = true
            } else if !it.runId.isEmpty && !curRunId.isEmpty && it.runId != curRunId {
                startsNew = true
            } else {
                startsNew = false
            }
            if startsNew { flush(isLast: false) }
            curItems.append(it)
            if curRunId.isEmpty && !it.runId.isEmpty { curRunId = it.runId }
        }
        flush(isLast: true)

        if let err = threadError, !err.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            out.append(TurnScrubberEntry(
                id: "turn:err:thread",
                scrollId: "err:thread",
                number: out.count + 1,
                prompt: "Thread error",
                reply: stripMarkdownSnippet(err, maxLen: 160),
                time: "",
                status: .err,
                steps: 0
            ))
        }

        for a in asks {
            let title = collapseWhitespace(a.summary.isEmpty ? a.toolName : a.summary)
            let body = stripMarkdownSnippet(a.message ?? "", maxLen: 160)
            out.append(TurnScrubberEntry(
                id: "turn:ask:\(a.id)",
                scrollId: "ask:\(a.id)",
                number: out.count + 1,
                prompt: truncate(title.isEmpty ? "Approval required" : title, maxLen: 140),
                reply: body,
                time: a.createdAt > 0 ? clock(a.createdAt) : "",
                status: .need,
                steps: 0
            ))
        }

        for p in prompts {
            let title = collapseWhitespace((p.why?.isEmpty == false ? p.why : nil) ?? p.displayTitle)
            let body = stripMarkdownSnippet(p.message ?? "", maxLen: 160)
            out.append(TurnScrubberEntry(
                id: "turn:prompt:\(p.id)",
                scrollId: "prompt:\(p.id)",
                number: out.count + 1,
                prompt: truncate(title.isEmpty ? "Approval waiting" : title, maxLen: 140),
                reply: body,
                time: p.at > 0 ? clock(p.at) : "",
                status: .need,
                steps: 0
            ))
        }

        return out
    }

    // Tracks fence character and length (including blockquoted fences) before stripping inline markdown.
    static func stripMarkdownSnippet(_ raw: String, maxLen: Int) -> String {
        guard !raw.isEmpty else { return "" }
        var pieces: [String] = []
        var fenceChar: Character? = nil
        var fenceLen = 0
        for rawLine in raw.replacingOccurrences(of: "\r\n", with: "\n").split(separator: "\n", omittingEmptySubsequences: false) {
            let line = String(rawLine)
            let unquoted = line.replacingOccurrences(of: #"^\s*(?:>\s*)+"#, with: "", options: .regularExpression)
                .trimmingCharacters(in: .whitespaces)
            if let firstCh = unquoted.first, firstCh == "`" || firstCh == "~" {
                let runLen = unquoted.prefix { $0 == firstCh }.count
                if runLen >= 3 {
                    let rest = unquoted.dropFirst(runLen).trimmingCharacters(in: .whitespaces)
                    if fenceChar == nil {
                        fenceChar = firstCh
                        fenceLen = runLen
                        continue
                    } else if fenceChar == firstCh && runLen >= fenceLen && rest.isEmpty {
                        fenceChar = nil
                        fenceLen = 0
                        continue
                    }
                }
            }
            if fenceChar != nil { continue }
            var s = line.trimmingCharacters(in: .whitespaces)
            s = s.replacingOccurrences(of: #"^(?:#{1,6}\s+|>\s*|[-*+]\s+|\d+[.)]\s+)+"#, with: "", options: .regularExpression)
            s = s.replacingOccurrences(of: #"!\[([^\]]*)\]\([^)]*\)"#, with: "$1", options: .regularExpression)
            s = s.replacingOccurrences(of: #"\[([^\]]+)\]\([^)]*\)"#, with: "$1", options: .regularExpression)
            s = s.replacingOccurrences(of: #"[*_`~]+"#, with: "", options: .regularExpression)
            let clean = s.trimmingCharacters(in: .whitespacesAndNewlines)
            if !clean.isEmpty { pieces.append(clean) }
        }
        return truncate(collapseWhitespace(pieces.joined(separator: " ")), maxLen: maxLen)
    }

    private static func collapseWhitespace(_ s: String) -> String {
        s.replacingOccurrences(of: #"\s+"#, with: " ", options: .regularExpression)
            .trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private static func truncate(_ s: String, maxLen: Int) -> String {
        guard s.count > maxLen else { return s }
        return String(s.prefix(maxLen)).trimmingCharacters(in: .whitespacesAndNewlines) + "…"
    }
}

struct TurnScrubberRail: View {
    let turns: [TurnScrubberEntry]
    let onSelect: (TurnScrubberEntry, Bool) -> Void

    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @State private var hoverFloat: CGFloat? = nil
    @State private var activeIdx: Int? = nil
    @State private var selectedIdx: Int = 0
    @State private var dragStart: (y: CGFloat, idx: Int)? = nil
    @State private var cardHeight: CGFloat = 92
    @State private var haptic = UISelectionFeedbackGenerator()

    private let pitch: CGFloat = 10
    private let baseW: CGFloat = 6
    private let bumpSteps: [CGFloat] = [4, 3, 2, 1]
    private let maxSlots = 31

    // Same piecewise-linear wave as Web: distances 0..4 yield 16 / 12 / 9 / 7 / 6 pt.
    private func barWidth(distance d: CGFloat) -> CGFloat {
        var w = baseW
        for (i, step) in bumpSteps.enumerated() {
            let frac = max(0, min(1, CGFloat(i + 1) - d))
            w += step * frac
        }
        return w
    }

    private func tickColor(_ turn: TurnScrubberEntry, isSelected: Bool, dist: CGFloat) -> Color {
        switch turn.status {
        case .need: return Tok.need
        case .err: return Tok.err
        case .run: return Tok.run
        case .ok:
            if isSelected { return Tok.fg }
            let prox = max(0, min(1, 1 - dist / 3.5))
            return Tok.fg.opacity(0.22 + 0.58 * prox)
        }
    }

    private func windowRange(maxHeight: CGFloat) -> (start: Int, count: Int) {
        let cap = max(2, min(maxSlots, Int(floor(min(maxHeight * 0.52, 310) / pitch))))
        let count = min(turns.count, cap)
        if turns.count <= count { return (0, count) }
        let center = activeIdx ?? min(selectedIdx, turns.count - 1)
        let start = max(0, min(turns.count - count, center - count / 2))
        return (start, count)
    }

    var body: some View {
        GeometryReader { geo in
            let win = windowRange(maxHeight: geo.size.height)
            let visible = Array(turns[win.start..<(win.start + win.count)])
            let trackH = CGFloat(win.count) * pitch
            let trackTop = (geo.size.height - trackH) / 2

            ZStack(alignment: .topTrailing) {
                if let idx = activeIdx, turns.indices.contains(idx) {
                    let slot = CGFloat(max(0, min(win.count - 1, idx - win.start)))
                    let tickY = trackTop + (slot + 0.5) * pitch
                    let clampedH = min(cardHeight, max(40, geo.size.height - 16))
                    let cardY = max(8, min(max(8, geo.size.height - clampedH - 8), tickY - clampedH / 2))
                    previewCard(turns[idx])
                        .background(
                            GeometryReader { cGeo in
                                Color.clear
                                    .onAppear { cardHeight = cGeo.size.height }
                                    .onChange(of: cGeo.size.height) { _, h in cardHeight = h }
                            }
                        )
                        .padding(.trailing, 42)
                        .offset(y: cardY)
                        .allowsHitTesting(false)
                        .transition(.opacity)
                }

                VStack(alignment: .trailing, spacing: 0) {
                    ForEach(Array(visible.enumerated()), id: \.element.id) { slot, turn in
                        let gIdx = win.start + slot
                        let dist: CGFloat = hoverFloat.map { abs(CGFloat(gIdx) - $0) } ?? 4
                        let width = barWidth(distance: dist)
                        let isSel = gIdx == (activeIdx ?? min(selectedIdx, turns.count - 1))
                        Capsule(style: .continuous)
                            .fill(tickColor(turn, isSelected: isSel, dist: dist))
                            .frame(width: width, height: 2)
                            .frame(width: 34, height: pitch, alignment: .trailing)
                            .padding(.trailing, 6)
                            .animation(reduceMotion ? nil : .easeOut(duration: 0.1), value: width)
                    }
                }
                .padding(.vertical, 6)
                .contentShape(Rectangle())
                .coordinateSpace(name: "amTurnScrubberTrack")
                .gesture(
                    DragGesture(minimumDistance: 0, coordinateSpace: .named("amTurnScrubberTrack"))
                        .onChanged { value in
                            let localY = value.location.y - 6
                            let isFirst = dragStart == nil
                            if isFirst {
                                haptic.prepare()
                                let rawSlot = max(0, min(CGFloat(win.count - 1), localY / pitch - 0.5))
                                let startIdx = win.start + Int(round(rawSlot))
                                dragStart = (localY, startIdx)
                            }
                            let floatIdx: CGFloat
                            if turns.count > win.count, let ds = dragStart {
                                if localY < ds.y {
                                    let span = max(1, ds.y)
                                    let t = max(0, min(1, (ds.y - localY) / span))
                                    floatIdx = CGFloat(ds.idx) * (1 - t)
                                } else if localY > ds.y {
                                    let span = max(1, trackH - ds.y)
                                    let t = max(0, min(1, (localY - ds.y) / span))
                                    floatIdx = CGFloat(ds.idx) + CGFloat(turns.count - 1 - ds.idx) * t
                                } else {
                                    floatIdx = CGFloat(ds.idx)
                                }
                            } else {
                                let rawSlot = max(0, min(CGFloat(win.count - 1), localY / pitch - 0.5))
                                floatIdx = CGFloat(win.start) + rawSlot
                            }
                            let nearest = max(0, min(turns.count - 1, Int(round(floatIdx))))
                            hoverFloat = floatIdx
                            if activeIdx != nearest {
                                activeIdx = nearest
                                selectedIdx = nearest
                                haptic.selectionChanged()
                                haptic.prepare()
                                onSelect(turns[nearest], !isFirst)
                            }
                        }
                        .onEnded { _ in
                            dragStart = nil
                            withAnimation(reduceMotion ? nil : .easeOut(duration: 0.14)) {
                                hoverFloat = nil
                                activeIdx = nil
                            }
                        }
                )
                .offset(y: max(0, trackTop - 6))
                .accessibilityElement(children: .ignore)
                .accessibilityLabel("Turn scrubber")
                .accessibilityValue(turns.indices.contains(selectedIdx) ? "Turn \(selectedIdx + 1) of \(turns.count): \(turns[selectedIdx].prompt)" : "")
                .accessibilityAdjustableAction { dir in
                    let cur = min(selectedIdx, turns.count - 1)
                    let next = dir == .increment ? min(turns.count - 1, cur + 1) : max(0, cur - 1)
                    guard next != cur else { return }
                    selectedIdx = next
                    haptic.selectionChanged()
                    onSelect(turns[next], false)
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topTrailing)
        }
        .onAppear {
            selectedIdx = max(0, turns.count - 1)
        }
        .onChange(of: turns.count) { _, newCount in
            if selectedIdx >= newCount { selectedIdx = max(0, newCount - 1) }
        }
    }

    @ViewBuilder private func previewCard(_ turn: TurnScrubberEntry) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(turn.prompt)
                .font(.footnote.weight(.medium))
                .foregroundStyle(Tok.fg)
                .lineLimit(2)
            if !turn.reply.isEmpty {
                Text(turn.reply)
                    .font(.caption)
                    .foregroundStyle(Tok.fg2)
                    .lineLimit(3)
            }
            HStack(spacing: 6) {
                Text("#\(turn.number)")
                    .font(.caption2.monospacedDigit().weight(.medium))
                    .foregroundStyle(Tok.fg2)
                if !turn.time.isEmpty {
                    Text(turn.time)
                        .font(.caption2.monospacedDigit())
                        .foregroundStyle(Tok.muted)
                }
                if turn.steps > 0 {
                    Text("\(turn.steps) \(turn.steps == 1 ? "step" : "steps")")
                        .font(.caption2.monospacedDigit())
                        .foregroundStyle(Tok.muted)
                }
                Spacer(minLength: 4)
                if let pill = statusPill(turn.status) {
                    Text(pill.label)
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(pill.color)
                        .padding(.horizontal, 6)
                        .padding(.vertical, 1.5)
                        .background(pill.color.opacity(0.14), in: Capsule())
                }
            }
            .padding(.top, 1)
        }
        .padding(.horizontal, 11)
        .padding(.vertical, 9)
        .frame(width: 224, alignment: .leading)
        .glassSurface(cornerRadius: Radius.box, border: Tok.line2)
    }

    private func statusPill(_ st: TurnScrubberEntry.Status) -> (label: String, color: Color)? {
        switch st {
        case .need: return ("Needs you", Tok.need)
        case .err: return ("Error", Tok.err)
        case .run: return ("Working", Tok.run)
        case .ok: return nil
        }
    }
}
