import SwiftUI

// MARK: - Diagram AST and Parsers

enum FlowDirection: String {
    case td, lr, rl, bt
    var isHorizontal: Bool { self == .lr || self == .rl }
    var isReversed: Bool { self == .rl || self == .bt }
}

enum FlowNodeShape {
    case rect, round, stadium, circle, diamond, hex, cyl
}

struct FlowNode: Identifiable {
    let id: String
    var label: String
    var detail: String?
    var shape: FlowNodeShape = .rect
    var subgraph: String?
}

struct FlowEdge: Identifiable {
    let id: Int
    let from: String
    let to: String
    var label: String = ""
    var dashed: Bool = false
    var thick: Bool = false
    var bidirectional: Bool = false
}

struct FlowSubgraph: Identifiable {
    let id: String
    let label: String
    var nodes: [String]
}

struct FlowDiagram {
    let direction: FlowDirection
    let nodes: [FlowNode]
    let edges: [FlowEdge]
    let subgraphs: [FlowSubgraph]
    let title: String?
}

struct SeqParticipant: Identifiable {
    let id: String
    let label: String
    let isActor: Bool
}

struct SeqMessage: Identifiable {
    let id: Int
    let from: String
    let to: String
    let label: String
    let dashed: Bool
}

struct SeqBlock: Identifiable {
    let id: Int
    let kind: String
    let label: String
    let startIdx: Int
    var endIdx: Int
}

struct SeqDiagram {
    let participants: [SeqParticipant]
    let messages: [SeqMessage]
    let blocks: [SeqBlock]
    let title: String?
}

struct MatrixPoint: Identifiable {
    let id: Int
    let label: String
    let detail: String?
    let x: Double
    let y: Double
}

struct MatrixDiagram {
    let title: String?
    let xLabel: String?
    let yLabel: String?
    let quadrants: [String]
    let points: [MatrixPoint]
}

struct VennSet: Identifiable {
    let id: Int
    let label: String
    let detail: String?
}

struct VennDiagram {
    let title: String?
    let sets: [VennSet]
    let overlap: String?
}

enum DiagramKind {
    case flow(FlowDiagram)
    case sequence(SeqDiagram)
    case matrix(MatrixDiagram)
    case venn(VennDiagram)
}

struct DiagramSpec {
    let title: String
    let kindLabel: String
    let kind: DiagramKind

    private static let explicitLangs: Set<String> = ["mermaid", "mmd", "diagram", "cursor-diagram", "diagram-json"]

    static func parse(lang: String, source: String) -> DiagramSpec? {
        let key = lang.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let trimmed = source.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, trimmed.count <= 24_000 else { return nil }
        if !explicitLangs.contains(key) && key != "json" { return nil }
        if trimmed.hasPrefix("{") || trimmed.hasPrefix("[") {
            return parseStructured(trimmed)
        }
        guard explicitLangs.contains(key) else { return nil }
        return parseMermaid(trimmed)
    }

    private static func parseStructured(_ text: String) -> DiagramSpec? {
        guard let data = text.data(using: .utf8),
              let raw = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return nil }
        let title = (raw["title"] as? String)?.trimmingCharacters(in: .whitespacesAndNewlines)

        if let sets = raw["sets"] as? [[String: Any]], (2...3).contains(sets.count) {
            let parsed = sets.enumerated().map { idx, s in
                VennSet(
                    id: idx,
                    label: cleanLabel((s["label"] as? String) ?? (s["name"] as? String) ?? "Set \(idx + 1)"),
                    detail: (s["detail"] as? String)?.trimmingCharacters(in: .whitespacesAndNewlines)
                )
            }
            return DiagramSpec(
                title: title ?? "Diagram",
                kindLabel: "Venn",
                kind: .venn(VennDiagram(title: title, sets: parsed, overlap: raw["overlap"] as? String))
            )
        }

        if let points = raw["points"] as? [[String: Any]], !points.isEmpty {
            let axes = raw["axes"] as? [String: Any]
            let xAxis = axes?["x"] as? [String: Any]
            let yAxis = axes?["y"] as? [String: Any]
            let parsed = points.enumerated().map { idx, p in
                MatrixPoint(
                    id: idx,
                    label: cleanLabel((p["label"] as? String) ?? (p["name"] as? String) ?? "Item"),
                    detail: p["detail"] as? String,
                    x: max(0, min(1, (p["x"] as? Double) ?? Double(p["x"] as? Int ?? 50) / 100.0)),
                    y: max(0, min(1, (p["y"] as? Double) ?? Double(p["y"] as? Int ?? 50) / 100.0))
                )
            }
            let quads = (raw["quadrants"] as? [String]) ?? []
            return DiagramSpec(
                title: title ?? "Matrix",
                kindLabel: "Matrix",
                kind: .matrix(MatrixDiagram(
                    title: title,
                    xLabel: xAxis?["label"] as? String,
                    yLabel: yAxis?["label"] as? String,
                    quadrants: quads,
                    points: parsed
                ))
            )
        }

        if let rawNodes = raw["nodes"] as? [[String: Any]],
           let rawEdges = raw["edges"] as? [[String: Any]],
           !rawNodes.isEmpty {
            var nodes: [FlowNode] = []
            var seen = Set<String>()
            for (idx, n) in rawNodes.enumerated() {
                let id = ((n["id"] as? String) ?? (n["id"] as? Int).map(String.init) ?? "n\(idx)")
                    .trimmingCharacters(in: .whitespacesAndNewlines)
                guard !id.isEmpty, seen.insert(id).inserted else { continue }
                let label = cleanLabel((n["label"] as? String) ?? (n["title"] as? String) ?? id)
                let shapeStr = (n["shape"] as? String ?? "").lowercased()
                let shape: FlowNodeShape = shapeStr == "diamond" ? .diamond
                    : shapeStr == "circle" ? .circle
                    : shapeStr == "round" || shapeStr == "stadium" ? .round
                    : .rect
                nodes.append(FlowNode(id: id, label: label, detail: n["detail"] as? String, shape: shape, subgraph: n["group"] as? String))
            }
            var edges: [FlowEdge] = []
            for (idx, e) in rawEdges.enumerated() {
                let from = (e["from"] as? String) ?? (e["source"] as? String) ?? ""
                let to = (e["to"] as? String) ?? (e["target"] as? String) ?? ""
                guard !from.isEmpty, !to.isEmpty else { continue }
                if !seen.contains(from) { seen.insert(from); nodes.append(FlowNode(id: from, label: from)) }
                if !seen.contains(to) { seen.insert(to); nodes.append(FlowNode(id: to, label: to)) }
                let style = (e["style"] as? String ?? "").lowercased()
                edges.append(FlowEdge(
                    id: idx,
                    from: from,
                    to: to,
                    label: cleanLabel((e["label"] as? String) ?? ""),
                    dashed: style == "dashed" || style == "dotted",
                    thick: style == "thick",
                    bidirectional: (e["bidirectional"] as? Bool) ?? false
                ))
            }
            guard !nodes.isEmpty else { return nil }
            let dirStr = ((raw["direction"] as? String) ?? "TD").uppercased()
            let dir: FlowDirection = dirStr == "LR" ? .lr : dirStr == "RL" ? .rl : dirStr == "BT" ? .bt : .td
            return DiagramSpec(
                title: title ?? "Diagram",
                kindLabel: "Diagram",
                kind: .flow(FlowDiagram(direction: dir, nodes: nodes, edges: edges, subgraphs: [], title: title))
            )
        }
        return nil
    }

    private static func parseMermaid(_ text: String) -> DiagramSpec? {
        var lines = text.split(separator: "\n", omittingEmptySubsequences: false).map { String($0) }
        var frontTitle: String?
        if lines.first?.trimmingCharacters(in: .whitespaces) == "---",
           let endIdx = lines.dropFirst().firstIndex(where: { $0.trimmingCharacters(in: .whitespaces) == "---" }) {
            for l in lines[1..<endIdx] {
                if let r = l.range(of: #"^\s*title\s*:\s*(.+)$"#, options: .regularExpression) {
                    let line = String(l[r])
                    if let colon = line.firstIndex(of: ":") {
                        frontTitle = line[line.index(after: colon)...].trimmingCharacters(in: CharacterSet(charactersIn: " \"'"))
                    }
                }
            }
            lines = Array(lines[(endIdx + 1)...])
        }

        let clean = lines
            .map { $0.replacingOccurrences(of: "%%.*$", with: "", options: .regularExpression).trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }
        guard let header = clean.first else { return nil }
        let low = header.lowercased()
        if low.hasPrefix("sequencediagram") {
            return parseSequence(Array(clean.dropFirst()), title: frontTitle)
        }
        if low.hasPrefix("statediagram") {
            return parseState(Array(clean.dropFirst()), title: frontTitle)
        }
        if low.hasPrefix("classdiagram") {
            return parseClass(Array(clean.dropFirst()), title: frontTitle)
        }
        if low.hasPrefix("flowchart") || low.hasPrefix("graph") {
            let parts = header.split(whereSeparator: \.isWhitespace)
            let dirToken = parts.count > 1 ? String(parts[1]).uppercased() : "TD"
            let dir: FlowDirection = dirToken == "LR" ? .lr : dirToken == "RL" ? .rl : dirToken == "BT" ? .bt : .td
            return parseFlow(Array(clean.dropFirst()), dir: dir, title: frontTitle)
        }
        return nil
    }

    private static func cleanLabel(_ s: String) -> String {
        s.replacingOccurrences(of: #"<br\s*/?>"#, with: "\n", options: [.regularExpression, .caseInsensitive])
            .replacingOccurrences(of: #"<[^>]+>"#, with: "", options: .regularExpression)
            .trimmingCharacters(in: CharacterSet(charactersIn: " \"'`"))
    }

    private static func parseNodeToken(_ raw: String) -> (id: String, label: String?, shape: FlowNodeShape) {
        let s = raw.trimmingCharacters(in: .whitespaces)
        let shapes: [(String, String, FlowNodeShape)] = [
            ("([", "])", .stadium),
            ("((", "))", .circle),
            ("[(", ")]", .cyl),
            ("{{", "}}", .hex),
            ("(", ")", .round),
            ("{", "}", .diamond),
            ("[", "]", .rect),
        ]
        for (open, close, shape) in shapes {
            if let r = s.range(of: open), s.hasSuffix(close), r.upperBound <= s.index(s.endIndex, offsetBy: -close.count) {
                let id = String(s[..<r.lowerBound]).trimmingCharacters(in: .whitespaces)
                let inner = String(s[r.upperBound..<s.index(s.endIndex, offsetBy: -close.count)])
                if !id.isEmpty, id.range(of: #"^[A-Za-z0-9_.:-]+$"#, options: .regularExpression) != nil {
                    return (id, cleanLabel(inner), shape)
                }
            }
        }
        let id = s.split(whereSeparator: \.isWhitespace).first.map(String.init) ?? s
        return (id, nil, .rect)
    }

    private static func splitEdgeChain(_ line: String) -> [(left: String, arrow: String, label: String, right: String)] {
        guard let re = try? NSRegularExpression(pattern: #"(\s*)(<-->|<==>|==>|-\.->|-->|---)(?:\|([^|]+)\|)?(\s*)"#) else {
            return []
        }
        let ns = line as NSString
        let matches = re.matches(in: line, range: NSRange(location: 0, length: ns.length))
        guard !matches.isEmpty else { return [] }
        var segments: [String] = []
        var arrows: [(arrow: String, label: String)] = []
        var last = 0
        for m in matches {
            let chunk = ns.substring(with: NSRange(location: last, length: m.range.location - last)).trimmingCharacters(in: .whitespaces)
            segments.append(chunk)
            let arrow = ns.substring(with: m.range(at: 2))
            let lbl = m.range(at: 3).location != NSNotFound ? cleanLabel(ns.substring(with: m.range(at: 3))) : ""
            arrows.append((arrow, lbl))
            last = m.range.location + m.range.length
        }
        segments.append(ns.substring(from: last).trimmingCharacters(in: .whitespaces))
        var out: [(String, String, String, String)] = []
        for i in 0..<arrows.count {
            let l = segments[i], r = segments[i + 1]
            if !l.isEmpty && !r.isEmpty {
                out.append((l, arrows[i].arrow, arrows[i].label, r))
            }
        }
        return out
    }

    private static func parseFlow(_ lines: [String], dir: FlowDirection, title: String?) -> DiagramSpec? {
        var nodes: [FlowNode] = []
        var idxMap: [String: Int] = [:]
        var edges: [FlowEdge] = []
        var subgraphs: [FlowSubgraph] = []
        var subStack: [Int] = []

        func upsert(_ tok: String) -> String {
            let (id, lbl, shp) = parseNodeToken(tok)
            guard !id.isEmpty else { return "" }
            if let idx = idxMap[id] {
                if let lbl, !lbl.isEmpty, nodes[idx].label == id { nodes[idx].label = lbl }
                if shp != .rect { nodes[idx].shape = shp }
                if nodes[idx].subgraph == nil, let top = subStack.last {
                    nodes[idx].subgraph = subgraphs[top].id
                    if !subgraphs[top].nodes.contains(id) { subgraphs[top].nodes.append(id) }
                }
                return id
            }
            let sg = subStack.last.map { subgraphs[$0].id }
            let node = FlowNode(id: id, label: lbl ?? id, shape: shp, subgraph: sg)
            idxMap[id] = nodes.count
            nodes.append(node)
            if let top = subStack.last { subgraphs[top].nodes.append(id) }
            return id
        }

        let skipPrefixes = ["classdef ", "class ", "style ", "linkstyle ", "click "]
        for raw in lines {
            for stmt in raw.split(separator: ";").map({ $0.trimmingCharacters(in: .whitespaces) }) where !stmt.isEmpty {
                let low = stmt.lowercased()
                if skipPrefixes.contains(where: { low.hasPrefix($0) }) { continue }
                if low.hasPrefix("direction ") { continue }
                if low.hasPrefix("subgraph ") {
                    let rest = String(stmt.dropFirst(9)).trimmingCharacters(in: .whitespaces)
                    let sgId = rest.split(whereSeparator: \.isWhitespace).first.map(String.init) ?? "sg\(subgraphs.count)"
                    let sgLbl = rest.contains("[")
                        ? cleanLabel(rest.replacingOccurrences(of: #"^[^\[]*\["#, with: "", options: .regularExpression).replacingOccurrences(of: #"\]$"#, with: "", options: .regularExpression))
                        : cleanLabel(rest)
                    subStack.append(subgraphs.count)
                    subgraphs.append(FlowSubgraph(id: sgId, label: sgLbl.isEmpty ? sgId : sgLbl, nodes: []))
                    continue
                }
                if low == "end" {
                    if !subStack.isEmpty { subStack.removeLast() }
                    continue
                }
                let chain = splitEdgeChain(stmt)
                if !chain.isEmpty {
                    for seg in chain {
                        let lefts = seg.left.split(separator: "&").map { upsert(String($0)) }.filter { !$0.isEmpty }
                        let rights = seg.right.split(separator: "&").map { upsert(String($0)) }.filter { !$0.isEmpty }
                        for l in lefts {
                            for r in rights {
                                edges.append(FlowEdge(
                                    id: edges.count,
                                    from: l,
                                    to: r,
                                    label: seg.label,
                                    dashed: seg.arrow.contains("."),
                                    thick: seg.arrow.contains("="),
                                    bidirectional: seg.arrow.hasPrefix("<")
                                ))
                            }
                        }
                    }
                    continue
                }
                _ = upsert(stmt)
            }
        }
        guard !nodes.isEmpty else { return nil }
        return DiagramSpec(
            title: title ?? "Flowchart",
            kindLabel: "Flowchart",
            kind: .flow(FlowDiagram(direction: dir, nodes: nodes, edges: edges, subgraphs: subgraphs, title: title))
        )
    }

    private static func parseSequence(_ lines: [String], title: String?) -> DiagramSpec? {
        var parts: [SeqParticipant] = []
        var seen = Set<String>()
        var msgs: [SeqMessage] = []
        var blocks: [SeqBlock] = []
        var stack: [Int] = []

        func ensure(_ raw: String, isActor: Bool = false) -> String {
            let id = raw.trimmingCharacters(in: .whitespaces)
            guard !id.isEmpty else { return "" }
            if seen.insert(id).inserted { parts.append(SeqParticipant(id: id, label: cleanLabel(id), isActor: isActor)) }
            return id
        }

        for line in lines {
            let low = line.lowercased()
            if low.hasPrefix("participant ") || low.hasPrefix("actor ") {
                let isActor = low.hasPrefix("actor ")
                let rest = String(line.dropFirst(isActor ? 6 : 12)).trimmingCharacters(in: .whitespaces)
                if let asRange = rest.range(of: #"\s+as\s+"#, options: [.regularExpression, .caseInsensitive]) {
                    let id = String(rest[..<asRange.lowerBound]).trimmingCharacters(in: .whitespaces)
                    let lbl = cleanLabel(String(rest[asRange.upperBound...]))
                    if seen.insert(id).inserted { parts.append(SeqParticipant(id: id, label: lbl, isActor: isActor)) }
                } else {
                    _ = ensure(rest, isActor: isActor)
                }
                continue
            }
            if ["alt ", "opt ", "loop ", "par ", "critical "].contains(where: { low.hasPrefix($0) }) {
                let comps = line.split(maxSplits: 1, whereSeparator: \.isWhitespace)
                let kind = comps.first.map(String.init) ?? "block"
                let lbl = comps.count > 1 ? cleanLabel(String(comps[1])) : ""
                stack.append(blocks.count)
                blocks.append(SeqBlock(id: blocks.count, kind: kind, label: lbl, startIdx: msgs.count, endIdx: msgs.count - 1))
                continue
            }
            if low == "end" {
                if let b = stack.popLast() { blocks[b].endIdx = max(blocks[b].startIdx, msgs.count - 1) }
                continue
            }
            if low.hasPrefix("note ") || low.hasPrefix("activate ") || low.hasPrefix("deactivate ") || low == "autonumber" {
                continue
            }
            let ops = ["-->>", "->>", "-->", "->"]
            var matched: (String, String, String, String)?
            for op in ops {
                if let r = line.range(of: op) {
                    let from = String(line[..<r.lowerBound]).trimmingCharacters(in: .whitespaces)
                    let rest = String(line[r.upperBound...])
                    if let c = rest.firstIndex(of: ":") {
                        let to = String(rest[..<c]).trimmingCharacters(in: .whitespaces)
                        let lbl = cleanLabel(String(rest[rest.index(after: c)...]))
                        matched = (from, op, to, lbl)
                    } else {
                        matched = (from, op, rest.trimmingCharacters(in: .whitespaces), "")
                    }
                    break
                }
            }
            if let m = matched {
                let f = ensure(m.0), t = ensure(m.2)
                if !f.isEmpty, !t.isEmpty {
                    msgs.append(SeqMessage(id: msgs.count, from: f, to: t, label: m.3, dashed: m.1.hasPrefix("--")))
                }
            }
        }
        guard !parts.isEmpty else { return nil }
        return DiagramSpec(
            title: title ?? "Sequence",
            kindLabel: "Sequence",
            kind: .sequence(SeqDiagram(participants: parts, messages: msgs, blocks: blocks, title: title))
        )
    }

    private static func parseState(_ lines: [String], title: String?) -> DiagramSpec? {
        var nodes: [FlowNode] = []
        var seen = Set<String>()
        var edges: [FlowEdge] = []

        func ensure(_ raw: String) -> String {
            let trimmed = raw.trimmingCharacters(in: .whitespaces)
            let id = trimmed == "[*]" ? "__start__" : trimmed
            guard !id.isEmpty else { return "" }
            if seen.insert(id).inserted {
                let isTerm = id == "__start__"
                nodes.append(FlowNode(id: id, label: isTerm ? "Start / End" : cleanLabel(id), shape: isTerm ? .circle : .round))
            }
            return id
        }

        for line in lines {
            if let r = line.range(of: "-->") {
                let from = String(line[..<r.lowerBound]).trimmingCharacters(in: .whitespaces)
                let rest = String(line[r.upperBound...])
                let to: String
                let lbl: String
                if let c = rest.firstIndex(of: ":") {
                    to = String(rest[..<c]).trimmingCharacters(in: .whitespaces)
                    lbl = cleanLabel(String(rest[rest.index(after: c)...]))
                } else {
                    to = rest.trimmingCharacters(in: .whitespaces)
                    lbl = ""
                }
                let f = ensure(from), t = ensure(to)
                if !f.isEmpty, !t.isEmpty {
                    edges.append(FlowEdge(id: edges.count, from: f, to: t, label: lbl))
                }
            }
        }
        guard !nodes.isEmpty else { return nil }
        return DiagramSpec(
            title: title ?? "State Diagram",
            kindLabel: "State",
            kind: .flow(FlowDiagram(direction: .td, nodes: nodes, edges: edges, subgraphs: [], title: title))
        )
    }

    private static func parseClass(_ lines: [String], title: String?) -> DiagramSpec? {
        var nodes: [FlowNode] = []
        var idxMap: [String: Int] = [:]
        var edges: [FlowEdge] = []
        var curClass: String?
        var members: [String: [String]] = [:]

        func ensure(_ id: String) -> String {
            let c = id.trimmingCharacters(in: .whitespaces)
            guard !c.isEmpty else { return "" }
            if idxMap[c] == nil {
                idxMap[c] = nodes.count
                nodes.append(FlowNode(id: c, label: c, shape: .rect))
            }
            return c
        }

        for line in lines {
            if line.hasPrefix("class "), line.hasSuffix("{") {
                let nm = String(line.dropFirst(6).dropLast()).trimmingCharacters(in: .whitespaces)
                curClass = ensure(nm)
                continue
            }
            if line == "}" { curClass = nil; continue }
            if let c = curClass {
                members[c, default: []].append(line)
                continue
            }
            let ops = ["<|--", "--|>", "<|..", "..|>", "*--", "o--", "<-->", "-->", "..>", "--"]
            for op in ops {
                if let r = line.range(of: op) {
                    let from = String(line[..<r.lowerBound]).trimmingCharacters(in: .whitespaces)
                    let rest = String(line[r.upperBound...])
                    let to: String
                    let lbl: String
                    if let c = rest.firstIndex(of: ":") {
                        to = String(rest[..<c]).trimmingCharacters(in: .whitespaces)
                        lbl = cleanLabel(String(rest[rest.index(after: c)...]))
                    } else {
                        to = rest.trimmingCharacters(in: .whitespaces)
                        lbl = ""
                    }
                    let f = ensure(from), t = ensure(to)
                    if !f.isEmpty, !t.isEmpty {
                        edges.append(FlowEdge(id: edges.count, from: f, to: t, label: lbl, dashed: op.contains(".")))
                    }
                    break
                }
            }
        }
        for i in nodes.indices {
            if let m = members[nodes[i].id], !m.isEmpty {
                nodes[i].detail = m.prefix(3).joined(separator: "\n")
            }
        }
        guard !nodes.isEmpty else { return nil }
        return DiagramSpec(
            title: title ?? "Class Diagram",
            kindLabel: "Class",
            kind: .flow(FlowDiagram(direction: .td, nodes: nodes, edges: edges, subgraphs: [], title: title))
        )
    }
}

// MARK: - Flow Layout Engine

private struct FlowLayoutResult {
    struct EdgeRoute: Identifiable {
        let id: Int
        let edge: FlowEdge
        let p0: CGPoint
        let c1: CGPoint
        let c2: CGPoint
        let p1: CGPoint
        let mid: CGPoint
        let arrowTip: CGPoint
        let arrowAngle: CGFloat
    }

    let size: CGSize
    let boxes: [String: CGRect]
    let routes: [EdgeRoute]
    let subgraphBoxes: [(id: String, label: String, rect: CGRect)]

    static func compute(_ flow: FlowDiagram) -> FlowLayoutResult {
        var adj: [String: [String]] = [:]
        var inDeg: [String: Int] = [:]
        for n in flow.nodes { adj[n.id] = []; inDeg[n.id] = 0 }
        for e in flow.edges {
            adj[e.from, default: []].append(e.to)
            inDeg[e.to, default: 0] += 1
        }

        // Cycle-safe longest-path rank assignment.
        var rank: [String: Int] = [:]
        var state: [String: Int] = [:]
        func dfs(_ u: String) {
            state[u] = 1
            let r = rank[u] ?? 0
            for v in adj[u] ?? [] {
                if state[v] != 1 {
                    rank[v] = max(rank[v] ?? 0, r + 1)
                    if state[v] == nil { dfs(v) }
                }
            }
            state[u] = 2
        }
        for n in flow.nodes where (inDeg[n.id] ?? 0) == 0 {
            if rank[n.id] == nil { rank[n.id] = 0 }
            dfs(n.id)
        }
        for n in flow.nodes where state[n.id] == nil {
            if rank[n.id] == nil { rank[n.id] = 0 }
            dfs(n.id)
        }

        var maxRank = 0
        for r in rank.values { maxRank = max(maxRank, r) }
        var layers = Array(repeating: [FlowNode](), count: maxRank + 1)
        for n in flow.nodes { layers[rank[n.id] ?? 0].append(n) }

        if flow.direction.isReversed { layers.reverse() }

        // Light barycenter ordering to reduce edge crossings.
        for _ in 0..<2 {
            var pos: [String: Int] = [:]
            for l in layers {
                for (i, n) in l.enumerated() { pos[n.id] = i }
            }
            for i in 1..<layers.count {
                layers[i].sort { a, b in
                    let pa = flow.edges.filter { $0.to == a.id }.compactMap { pos[$0.from] }
                    let pb = flow.edges.filter { $0.to == b.id }.compactMap { pos[$0.from] }
                    let avgA = pa.isEmpty ? Double(pos[a.id] ?? 0) : Double(pa.reduce(0, +)) / Double(pa.count)
                    let avgB = pb.isEmpty ? Double(pos[b.id] ?? 0) : Double(pb.reduce(0, +)) / Double(pb.count)
                    return avgA < avgB
                }
            }
        }

        var dims: [String: CGSize] = [:]
        for n in flow.nodes {
            let lines = n.label.split(separator: "\n", omittingEmptySubsequences: false)
            let maxChars = lines.map(\.count).max() ?? 4
            let detLines = (n.detail ?? "").split(separator: "\n", omittingEmptySubsequences: false)
            let detMax = detLines.map(\.count).max() ?? 0
            let w = max(92, min(198, CGFloat(max(maxChars, detMax)) * 7.6 + 28))
            let h = max(36, CGFloat(lines.count) * 16 + CGFloat(detLines.count) * 14 + (detLines.isEmpty ? 18 : 24))
            dims[n.id] = n.shape == .diamond ? CGSize(width: w + 14, height: h + 12) : CGSize(width: w, height: h)
        }

        let horiz = flow.direction.isHorizontal
        let pad: CGFloat = 20
        let layerGap: CGFloat = horiz ? 56 : 44
        let nodeGap: CGFloat = 18

        var layerExtents: [CGFloat] = []
        var layerSpans: [CGFloat] = []
        for l in layers {
            var extent: CGFloat = 40
            var spanSum: CGFloat = 0
            for n in l {
                let d = dims[n.id] ?? CGSize(width: 100, height: 40)
                extent = max(extent, horiz ? d.width : d.height)
                spanSum += horiz ? d.height : d.width
            }
            let span = spanSum + CGFloat(max(0, l.count - 1)) * nodeGap
            layerExtents.append(extent)
            layerSpans.append(span)
        }

        let maxSpan = layerSpans.max() ?? 120
        var boxes: [String: CGRect] = [:]
        var cursor = pad
        for (li, l) in layers.enumerated() {
            let span = layerSpans[li]
            var cross = pad + (maxSpan - span) / 2
            for n in l {
                let d = dims[n.id] ?? CGSize(width: 100, height: 40)
                if horiz {
                    let y = cross
                    let x = cursor + (layerExtents[li] - d.width) / 2
                    boxes[n.id] = CGRect(x: x, y: y, width: d.width, height: d.height)
                    cross += d.height + nodeGap
                } else {
                    let x = cross
                    let y = cursor + (layerExtents[li] - d.height) / 2
                    boxes[n.id] = CGRect(x: x, y: y, width: d.width, height: d.height)
                    cross += d.width + nodeGap
                }
            }
            cursor += layerExtents[li] + layerGap
        }

        let totalW = (horiz ? cursor - layerGap + pad : maxSpan + pad * 2)
        let totalH = (horiz ? maxSpan + pad * 2 : cursor - layerGap + pad)

        var routes: [EdgeRoute] = []
        for e in flow.edges {
            guard let a = boxes[e.from], let b = boxes[e.to] else { continue }
            let (p0, c1, c2, p1, mid): (CGPoint, CGPoint, CGPoint, CGPoint, CGPoint)
            if e.from == e.to {
                let sp = CGPoint(x: a.maxX, y: a.midY - 6)
                let ep = CGPoint(x: a.maxX, y: a.midY + 6)
                let cp1 = CGPoint(x: a.maxX + 36, y: a.minY - 12)
                let cp2 = CGPoint(x: a.maxX + 36, y: a.maxY + 12)
                p0 = sp; c1 = cp1; c2 = cp2; p1 = ep
                mid = CGPoint(x: a.maxX + 28, y: a.midY)
            } else if horiz {
                let forward = b.midX >= a.midX
                p0 = CGPoint(x: forward ? a.maxX : a.minX, y: a.midY)
                p1 = CGPoint(x: forward ? b.minX : b.maxX, y: b.midY)
                let dx = max(24, abs(p1.x - p0.x) * 0.48) * (forward ? 1 : -1)
                c1 = CGPoint(x: p0.x + dx, y: p0.y)
                c2 = CGPoint(x: p1.x - dx, y: p1.y)
                mid = CGPoint(x: (p0.x + p1.x) / 2, y: (p0.y + p1.y) / 2)
            } else {
                let forward = b.midY >= a.midY
                p0 = CGPoint(x: a.midX, y: forward ? a.maxY : a.minY)
                p1 = CGPoint(x: b.midX, y: forward ? b.minY : b.maxY)
                let dy = max(22, abs(p1.y - p0.y) * 0.48) * (forward ? 1 : -1)
                c1 = CGPoint(x: p0.x, y: p0.y + dy)
                c2 = CGPoint(x: p1.x, y: p1.y - dy)
                mid = CGPoint(x: (p0.x + p1.x) / 2, y: (p0.y + p1.y) / 2)
            }
            let angle = atan2(p1.y - c2.y, p1.x - c2.x)
            routes.append(EdgeRoute(id: e.id, edge: e, p0: p0, c1: c1, c2: c2, p1: p1, mid: mid, arrowTip: p1, arrowAngle: angle))
        }

        var sgBoxes: [(String, String, CGRect)] = []
        for sg in flow.subgraphs {
            let rects = sg.nodes.compactMap { boxes[$0] }
            guard let first = rects.first else { continue }
            let union = rects.dropFirst().reduce(first) { $0.union($1) }
            sgBoxes.append((sg.id, sg.label, union.insetBy(dx: -10, dy: -16).offsetBy(dx: 0, dy: -6)))
        }

        return FlowLayoutResult(
            size: CGSize(width: max(260, totalW), height: max(120, totalH)),
            boxes: boxes,
            routes: routes,
            subgraphBoxes: sgBoxes
        )
    }
}

// MARK: - Animated SwiftUI Diagram View

struct AnimatedDiagramView: View {
    let spec: DiagramSpec
    let raw: String
    let lang: String

    @State private var showCode = false
    @State private var progress: CGFloat = 0
    @State private var animGen = 0
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            HStack(spacing: 6) {
                Text(spec.title)
                    .font(Typo.mono(11.5, .medium))
                    .foregroundStyle(Tok.muted)
                    .lineLimit(1)
                Spacer(minLength: 4)
                if !showCode {
                    Button("Replay") { replay() }
                        .font(Typo.ui(11.5, .medium))
                        .foregroundStyle(Tok.muted)
                        .padding(.horizontal, 7).padding(.vertical, 4)
                        .contentShape(Rectangle())
                }
                Button(showCode ? "Diagram" : "Code") {
                    showCode.toggle()
                    if !showCode { replay() }
                }
                .font(Typo.ui(11.5, .medium))
                .foregroundStyle(showCode ? Tok.fg : Tok.muted)
                .padding(.horizontal, 7).padding(.vertical, 4)
                .contentShape(Rectangle())
                CopyButton(markdown: raw, isCode: true)
            }
            .padding(.leading, Tok.s3).padding(.trailing, Tok.s1)
            .frame(minHeight: 32)
            .background(Tok.panel2.opacity(0.65))

            Rectangle().fill(Tok.line).frame(height: 1)

            if showCode {
                ScrollView(.horizontal, showsIndicators: false) {
                    Text(raw)
                        .font(Typo.mono(12.5))
                        .lineSpacing(3)
                        .foregroundStyle(Tok.fg2)
                        .fixedSize(horizontal: true, vertical: false)
                        .padding(.horizontal, Tok.s3).padding(.vertical, 10)
                }
                .background(Tok.panel2.opacity(0.45))
            } else {
                ScrollView(.horizontal, showsIndicators: false) {
                    diagramStage
                        .padding(.horizontal, 12)
                        .padding(.vertical, 12)
                }
                .background(Tok.panel)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Tok.panel, in: RoundedRectangle(cornerRadius: Radius.box, style: .continuous))
        .clipShape(RoundedRectangle(cornerRadius: Radius.box, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: Radius.box, style: .continuous).stroke(Tok.line, lineWidth: 1))
        .task(id: animGen) {
            if reduceMotion {
                progress = 1
                return
            }
            progress = 0
            try? await Task.sleep(for: .milliseconds(30))
            withAnimation(.timingCurve(0.22, 1, 0.36, 1, duration: 0.72)) {
                progress = 1
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityLabel("\(spec.kindLabel): \(spec.title)")
    }

    private func replay() {
        progress = reduceMotion ? 1 : 0
        animGen += 1
    }

    @ViewBuilder private var diagramStage: some View {
        switch spec.kind {
        case .flow(let f):
            FlowDiagramStage(flow: f, progress: progress)
        case .sequence(let s):
            SeqDiagramStage(seq: s, progress: progress)
        case .matrix(let m):
            MatrixDiagramStage(matrix: m, progress: progress)
        case .venn(let v):
            VennDiagramStage(venn: v, progress: progress)
        }
    }
}

private func stagger(_ progress: CGFloat, index: Int, total: Int, span: CGFloat = 0.55) -> CGFloat {
    let count = max(1, total)
    let start = (1 - span) * CGFloat(index) / CGFloat(count)
    return max(0, min(1, (progress - start) / span))
}

// MARK: - Stage Renderers

private struct BezierEdgeShape: Shape {
    let p0: CGPoint, c1: CGPoint, c2: CGPoint, p1: CGPoint
    func path(in rect: CGRect) -> Path {
        var p = Path()
        p.move(to: p0)
        p.addCurve(to: p1, control1: c1, control2: c2)
        return p
    }
}

private struct ArrowHeadShape: Shape {
    let tip: CGPoint
    let angle: CGFloat
    func path(in rect: CGRect) -> Path {
        let len: CGFloat = 7
        let spread: CGFloat = 0.46
        let pA = CGPoint(x: tip.x - len * cos(angle - spread), y: tip.y - len * sin(angle - spread))
        let pB = CGPoint(x: tip.x - len * cos(angle + spread), y: tip.y - len * sin(angle + spread))
        var p = Path()
        p.move(to: tip)
        p.addLine(to: pA)
        p.move(to: tip)
        p.addLine(to: pB)
        return p
    }
}

private struct DiamondShape: Shape {
    func path(in rect: CGRect) -> Path {
        var p = Path()
        p.move(to: CGPoint(x: rect.midX, y: rect.minY))
        p.addLine(to: CGPoint(x: rect.maxX, y: rect.midY))
        p.addLine(to: CGPoint(x: rect.midX, y: rect.maxY))
        p.addLine(to: CGPoint(x: rect.minX, y: rect.midY))
        p.closeSubpath()
        return p
    }
}

private struct FlowDiagramStage: View, Animatable {
    let flow: FlowDiagram
    var progress: CGFloat
    private let layout: FlowLayoutResult

    init(flow: FlowDiagram, progress: CGFloat) {
        self.flow = flow
        self.progress = progress
        self.layout = FlowLayoutResult.compute(flow)
    }

    var animatableData: CGFloat {
        get { progress }
        set { progress = newValue }
    }

    var body: some View {
        ZStack(alignment: .topLeading) {
            ForEach(Array(layout.subgraphBoxes.enumerated()), id: \.offset) { _, sg in
                RoundedRectangle(cornerRadius: 8, style: .continuous)
                    .fill(Tok.panel2.opacity(0.65))
                    .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).stroke(Tok.line, style: StrokeStyle(lineWidth: 1, dash: [4, 3])))
                    .overlay(alignment: .topLeading) {
                        Text(sg.label).font(Typo.ui(10.5, .medium)).foregroundStyle(Tok.muted).padding(.horizontal, 8).padding(.top, 4)
                    }
                    .frame(width: sg.rect.width, height: sg.rect.height)
                    .offset(x: sg.rect.minX, y: sg.rect.minY)
            }

            ForEach(layout.routes) { r in
                let ep = stagger(progress, index: r.id, total: layout.routes.count, span: 0.48)
                let style = StrokeStyle(
                    lineWidth: r.edge.thick ? 2.0 : 1.4,
                    lineCap: .round,
                    lineJoin: .round,
                    dash: r.edge.dashed ? [5, 4] : []
                )
                BezierEdgeShape(p0: r.p0, c1: r.c1, c2: r.c2, p1: r.p1)
                    .trim(from: 0, to: ep)
                    .stroke(r.edge.thick ? Tok.accent : Tok.fg2.opacity(0.7), style: style)
                    .frame(width: layout.size.width, height: layout.size.height)

                ArrowHeadShape(tip: r.arrowTip, angle: r.arrowAngle)
                    .stroke(r.edge.thick ? Tok.accent : Tok.fg2.opacity(0.82), style: StrokeStyle(lineWidth: 1.5, lineCap: .round, lineJoin: .round))
                    .opacity(Double(max(0, (ep - 0.65) / 0.35)))
                    .frame(width: layout.size.width, height: layout.size.height)

                if !r.edge.label.isEmpty {
                    Text(r.edge.label)
                        .font(Typo.ui(10.5, .medium))
                        .foregroundStyle(Tok.fg2)
                        .padding(.horizontal, 6).padding(.vertical, 2)
                        .background(Tok.panel, in: RoundedRectangle(cornerRadius: 4))
                        .overlay(RoundedRectangle(cornerRadius: 4).stroke(Tok.line, lineWidth: 0.75))
                        .position(x: r.mid.x, y: r.mid.y)
                        .opacity(Double(max(0, (ep - 0.5) / 0.5)))
                }
            }

            ForEach(Array(flow.nodes.enumerated()), id: \.element.id) { idx, node in
                if let rect = layout.boxes[node.id] {
                    let np = stagger(progress, index: idx, total: flow.nodes.count, span: 0.42)
                    nodeView(node, size: rect.size)
                        .position(x: rect.midX, y: rect.midY + (1 - np) * 4)
                        .opacity(Double(np))
                }
            }
        }
        .frame(width: layout.size.width, height: layout.size.height)
    }

    @ViewBuilder private func nodeView(_ n: FlowNode, size: CGSize) -> some View {
        let isTerm = n.shape == .circle
        let isDec = n.shape == .diamond
        let fill: Color = isDec ? Tok.accentSoft : isTerm ? Tok.panel2 : Tok.panel
        let stroke: Color = isDec ? Tok.accent.opacity(0.55) : Tok.line2

        ZStack {
            if isDec {
                DiamondShape().fill(fill).overlay(DiamondShape().stroke(stroke, lineWidth: 1.1))
            } else {
                let rad: CGFloat = (n.shape == .stadium || isTerm) ? size.height / 2 : (n.shape == .round ? 10 : 7)
                RoundedRectangle(cornerRadius: rad, style: .continuous)
                    .fill(fill)
                    .overlay(RoundedRectangle(cornerRadius: rad, style: .continuous).stroke(stroke, lineWidth: 1.1))
            }
            VStack(spacing: 2) {
                Text(n.label)
                    .font(Typo.ui(12, .medium))
                    .foregroundStyle(Tok.fg)
                    .multilineTextAlignment(.center)
                if let d = n.detail, !d.isEmpty {
                    Text(d)
                        .font(Typo.ui(10.5))
                        .foregroundStyle(Tok.muted)
                        .multilineTextAlignment(.center)
                }
            }
            .padding(.horizontal, 10)
            .padding(.vertical, 6)
        }
        .frame(width: size.width, height: size.height)
    }
}

private struct LineSegmentShape: Shape {
    let a: CGPoint, b: CGPoint
    func path(in rect: CGRect) -> Path {
        var p = Path()
        p.move(to: a)
        p.addLine(to: b)
        return p
    }
}

private struct SeqDiagramStage: View, Animatable {
    let seq: SeqDiagram
    var progress: CGFloat

    var animatableData: CGFloat {
        get { progress }
        set { progress = newValue }
    }

    var body: some View {
        let count = max(1, seq.participants.count)
        let colW: CGFloat = 126
        let leftPad: CGFloat = 18
        let totalW = leftPad * 2 + CGFloat(count) * colW
        let msgTop: CGFloat = 58
        let rowH: CGFloat = 46
        let totalH = msgTop + CGFloat(max(1, seq.messages.count)) * rowH + 26
        let colX: [String: CGFloat] = Dictionary(uniqueKeysWithValues: seq.participants.enumerated().map { idx, p in
            (p.id, leftPad + (CGFloat(idx) + 0.5) * colW)
        })

        ZStack(alignment: .topLeading) {
            ForEach(seq.blocks) { b in
                let y = msgTop + CGFloat(b.startIdx) * rowH - 18
                let h = CGFloat(max(1, b.endIdx - b.startIdx + 1)) * rowH + 14
                RoundedRectangle(cornerRadius: 8)
                    .fill(Tok.panel2.opacity(0.5))
                    .overlay(RoundedRectangle(cornerRadius: 8).stroke(Tok.line, style: StrokeStyle(lineWidth: 1, dash: [4, 3])))
                    .overlay(alignment: .topLeading) {
                        Text("\(b.kind) \(b.label)").font(Typo.ui(10.5, .medium)).foregroundStyle(Tok.muted).padding(.horizontal, 8).padding(.top, 3)
                    }
                    .frame(width: totalW - 16, height: h)
                    .offset(x: 8, y: y)
            }

            ForEach(Array(seq.participants.enumerated()), id: \.element.id) { idx, p in
                let x = leftPad + (CGFloat(idx) + 0.5) * colW
                let np = stagger(progress, index: idx, total: count, span: 0.35)
                LineSegmentShape(a: CGPoint(x: x, y: 42), b: CGPoint(x: x, y: totalH - 12))
                    .stroke(Tok.line2, style: StrokeStyle(lineWidth: 1, dash: [4, 3]))
                    .frame(width: totalW, height: totalH)
                    .opacity(Double(np))

                Text(p.label)
                    .font(Typo.ui(12, .medium))
                    .foregroundStyle(Tok.fg)
                    .lineLimit(1)
                    .padding(.horizontal, 10).padding(.vertical, 6)
                    .frame(width: colW - 18)
                    .background(p.isActor ? Tok.panel2 : Tok.panel, in: RoundedRectangle(cornerRadius: p.isActor ? 14 : 7))
                    .overlay(RoundedRectangle(cornerRadius: p.isActor ? 14 : 7).stroke(Tok.line2, lineWidth: 1))
                    .position(x: x, y: 22)
                    .opacity(Double(np))
            }

            ForEach(seq.messages) { m in
                let x1 = colX[m.from] ?? 60
                let x2 = colX[m.to] ?? 60
                let y = msgTop + (CGFloat(m.id) + 0.5) * rowH
                let mp = stagger(progress, index: m.id, total: max(1, seq.messages.count), span: 0.45)

                if abs(x1 - x2) < 1 {
                    let loopEnd = CGPoint(x: x1, y: y + 18)
                    BezierEdgeShape(p0: CGPoint(x: x1, y: y), c1: CGPoint(x: x1 + 42, y: y - 4), c2: CGPoint(x: x1 + 42, y: y + 22), p1: loopEnd)
                        .trim(from: 0, to: mp)
                        .stroke(Tok.fg2.opacity(0.75), style: StrokeStyle(lineWidth: 1.4, lineCap: .round, dash: m.dashed ? [5, 4] : []))
                        .frame(width: totalW, height: totalH)
                    ArrowHeadShape(tip: loopEnd, angle: .pi)
                        .stroke(Tok.fg2.opacity(0.85), style: StrokeStyle(lineWidth: 1.4, lineCap: .round))
                        .opacity(Double(max(0, (mp - 0.65) / 0.35)))
                        .frame(width: totalW, height: totalH)
                } else {
                    LineSegmentShape(a: CGPoint(x: x1, y: y), b: CGPoint(x: x2, y: y))
                        .trim(from: 0, to: mp)
                        .stroke(Tok.fg2.opacity(0.75), style: StrokeStyle(lineWidth: 1.4, lineCap: .round, dash: m.dashed ? [5, 4] : []))
                        .frame(width: totalW, height: totalH)
                    ArrowHeadShape(tip: CGPoint(x: x2, y: y), angle: x2 > x1 ? 0 : .pi)
                        .stroke(Tok.fg2.opacity(0.85), style: StrokeStyle(lineWidth: 1.4, lineCap: .round))
                        .opacity(Double(max(0, (mp - 0.65) / 0.35)))
                        .frame(width: totalW, height: totalH)
                }

                if !m.label.isEmpty {
                    Text(m.label)
                        .font(Typo.ui(10.5, .medium))
                        .foregroundStyle(Tok.fg2)
                        .padding(.horizontal, 6).padding(.vertical, 2)
                        .background(Tok.panel, in: RoundedRectangle(cornerRadius: 4))
                        .position(x: x1 == x2 ? x1 + 26 : (x1 + x2) / 2, y: y - 12)
                        .opacity(Double(max(0, (mp - 0.45) / 0.55)))
                }
            }
        }
        .frame(width: totalW, height: totalH)
    }
}

private struct MatrixDiagramStage: View, Animatable {
    let matrix: MatrixDiagram
    var progress: CGFloat

    var animatableData: CGFloat {
        get { progress }
        set { progress = newValue }
    }

    var body: some View {
        let w: CGFloat = 310
        let h: CGFloat = 230
        ZStack(alignment: .topLeading) {
            RoundedRectangle(cornerRadius: 8).fill(Tok.panel2.opacity(0.45))
                .overlay(RoundedRectangle(cornerRadius: 8).stroke(Tok.line, lineWidth: 1))
                .frame(width: w, height: h)
            LineSegmentShape(a: CGPoint(x: w / 2, y: 8), b: CGPoint(x: w / 2, y: h - 8))
                .stroke(Tok.line2, style: StrokeStyle(lineWidth: 1, dash: [4, 3]))
                .frame(width: w, height: h)
            LineSegmentShape(a: CGPoint(x: 8, y: h / 2), b: CGPoint(x: w - 8, y: h / 2))
                .stroke(Tok.line2, style: StrokeStyle(lineWidth: 1, dash: [4, 3]))
                .frame(width: w, height: h)

            if let yl = matrix.yLabel {
                Text(yl).font(Typo.ui(10, .medium)).foregroundStyle(Tok.muted).position(x: w / 2, y: 12)
            }
            if let xl = matrix.xLabel {
                Text(xl).font(Typo.ui(10, .medium)).foregroundStyle(Tok.muted).position(x: w - 42, y: h / 2 - 10)
            }

            ForEach(matrix.points) { pt in
                let px = 26 + CGFloat(pt.x) * (w - 52)
                let py = h - 24 - CGFloat(pt.y) * (h - 48)
                let np = stagger(progress, index: pt.id, total: matrix.points.count, span: 0.45)
                VStack(spacing: 2) {
                    Circle().fill(Tok.accent).frame(width: 9, height: 9)
                    Text(pt.label).font(Typo.ui(10.5, .medium)).foregroundStyle(Tok.fg)
                }
                .position(x: px, y: py)
                .scaleEffect(0.75 + 0.25 * np)
                .opacity(Double(np))
            }
        }
        .frame(width: w, height: h)
    }
}

private struct VennDiagramStage: View, Animatable {
    let venn: VennDiagram
    var progress: CGFloat

    var animatableData: CGFloat {
        get { progress }
        set { progress = newValue }
    }

    var body: some View {
        let count = venn.sets.count
        let w: CGFloat = 310
        let h: CGFloat = count == 3 ? 236 : 186
        let centers: [CGPoint] = count == 3
            ? [CGPoint(x: 112, y: 92), CGPoint(x: 198, y: 92), CGPoint(x: 155, y: 152)]
            : [CGPoint(x: 116, y: 93), CGPoint(x: 194, y: 93)]
        let colors: [Color] = [Tok.accent, Tok.ok, Tok.need]

        ZStack(alignment: .topLeading) {
            ForEach(Array(venn.sets.enumerated()), id: \.element.id) { idx, s in
                let c = centers[min(idx, centers.count - 1)]
                let np = stagger(progress, index: idx, total: count, span: 0.5)
                ZStack {
                    Circle()
                        .fill(colors[idx % colors.count].opacity(0.12))
                        .overlay(Circle().stroke(colors[idx % colors.count].opacity(0.45), lineWidth: 1.2))
                    VStack(spacing: 2) {
                        Text(s.label).font(Typo.ui(11.5, .semibold)).foregroundStyle(Tok.fg)
                        if let d = s.detail {
                            Text(d).font(Typo.ui(10)).foregroundStyle(Tok.fg2).multilineTextAlignment(.center)
                        }
                    }
                    .padding(14)
                    .offset(y: count == 3 && idx == 2 ? 18 : count == 3 ? -14 : 0)
                }
                .frame(width: 132, height: 132)
                .position(x: c.x, y: c.y)
                .scaleEffect(0.88 + 0.12 * np)
                .opacity(Double(np))
            }
            if let ov = venn.overlap, !ov.isEmpty {
                Text(ov)
                    .font(Typo.ui(10.5, .semibold))
                    .foregroundStyle(Tok.fg)
                    .padding(.horizontal, 6).padding(.vertical, 2)
                    .background(Tok.panel, in: RoundedRectangle(cornerRadius: 4))
                    .position(x: w / 2, y: count == 3 ? 112 : h / 2)
                    .opacity(Double(max(0, (progress - 0.55) / 0.45)))
            }
        }
        .frame(width: w, height: h)
    }
}
