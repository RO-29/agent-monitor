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
    let xAxis: [String]
    let yAxis: [String]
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

    private static let maxNodes = 80
    private static let maxEdges = 240

    static func parse(lang: String, source: String) -> DiagramSpec? {
        let key = lang.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let trimmed = source.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, trimmed.count <= 24_000 else { return nil }
        if !explicitLangs.contains(key) && key != "json" { return nil }
        if trimmed.hasPrefix("{") || trimmed.hasPrefix("[") {
            return parseStructured(trimmed, strictJson: key == "json")
        }
        guard explicitLangs.contains(key) else { return nil }
        return parseMermaid(trimmed)
    }

    private static func numVal(_ v: Any?) -> Double? {
        if let d = v as? Double, d.isFinite { return d }
        if let i = v as? Int { return Double(i) }
        return nil
    }

    private static func axisPair(_ v: Any?, fallback: [String]) -> [String]? {
        if let arr = v as? [String], arr.count == 2 { return arr }
        if let obj = v as? [String: Any], let lbl = (obj["label"] as? String)?.trimmingCharacters(in: .whitespacesAndNewlines), !lbl.isEmpty {
            return ["", lbl]
        }
        return nil
    }

    private static func parseStructured(_ text: String, strictJson: Bool) -> DiagramSpec? {
        guard let data = text.data(using: .utf8),
              let raw = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return nil }
        let title = (raw["title"] as? String)?.trimmingCharacters(in: .whitespacesAndNewlines)
        let typeTag = ((raw["type"] as? String) ?? "").lowercased()

        if let sets = raw["sets"] as? [[String: Any]], (2...3).contains(sets.count) {
            if strictJson && raw["overlap"] == nil && typeTag != "venn" && typeTag != "diagram" { return nil }
            var parsed: [VennSet] = []
            for (idx, s) in sets.enumerated() {
                guard let lbl = (s["label"] as? String) ?? (s["name"] as? String) else { return nil }
                parsed.append(VennSet(
                    id: idx,
                    label: cleanLabel(lbl),
                    detail: (s["detail"] as? String)?.trimmingCharacters(in: .whitespacesAndNewlines)
                ))
            }
            let overlapStr: String?
            if let ov = raw["overlap"] as? String { overlapStr = ov }
            else if let ov = raw["overlap"] as? Int { overlapStr = String(ov) }
            else if let ov = raw["overlap"] as? Double { overlapStr = String(ov) }
            else { overlapStr = nil }
            return DiagramSpec(
                title: title ?? "Diagram",
                kindLabel: "Venn",
                kind: .venn(VennDiagram(title: title, sets: parsed, overlap: overlapStr))
            )
        }

        if let axes = raw["axes"] as? [String: Any],
           let xPair = axisPair(axes["x"], fallback: ["Low", "High"]),
           let points = raw["points"] as? [[String: Any]], !points.isEmpty {
            let yPair = axisPair(axes["y"], fallback: ["Low", "High"]) ?? ["Low", "High"]
            let quads = (raw["quadrants"] as? [String]) ?? []
            if strictJson && quads.count != 4 && typeTag != "matrix" && typeTag != "quadrant" && typeTag != "diagram" {
                return nil
            }
            var rawPts: [(label: String, detail: String?, x: Double, y: Double)] = []
            var usePct = false
            for p in points {
                guard let rx = numVal(p["x"]), let ry = numVal(p["y"]) else { return nil }
                guard let lbl = (p["label"] as? String) ?? (p["name"] as? String), !lbl.isEmpty else { return nil }
                if rx > 1 || ry > 1 { usePct = true }
                rawPts.append((cleanLabel(lbl), p["detail"] as? String, rx, ry))
            }
            var parsed: [MatrixPoint] = []
            for (idx, pt) in rawPts.enumerated() {
                let nx = max(0, min(1, usePct ? pt.x / 100.0 : pt.x))
                let ny = max(0, min(1, usePct ? pt.y / 100.0 : pt.y))
                parsed.append(MatrixPoint(id: idx, label: pt.label, detail: pt.detail, x: nx, y: ny))
            }
            return DiagramSpec(
                title: title ?? "Matrix",
                kindLabel: "Matrix",
                kind: .matrix(MatrixDiagram(title: title, xAxis: xPair, yAxis: yPair, quadrants: quads, points: parsed))
            )
        }

        if let rawNodes = raw["nodes"] as? [[String: Any]],
           let rawEdges = raw["edges"] as? [[String: Any]],
           !rawNodes.isEmpty,
           rawNodes.count <= maxNodes,
           rawEdges.count <= maxEdges {
            if strictJson {
                let validDirs: Set<String> = ["TD", "TB", "LR", "RL", "BT", "VERTICAL", "HORIZONTAL"]
                let validDir = (raw["direction"] as? String).map { validDirs.contains($0.uppercased()) } ?? false
                let explicit = typeTag == "diagram" || typeTag == "flow" || typeTag == "flowchart"
                    || (raw["diagram"] as? Bool) == true || validDir
                if !explicit || rawEdges.isEmpty { return nil }
            }
            var nodes: [FlowNode] = []
            var seen = Set<String>()
            for n in rawNodes {
                guard let idRaw = (n["id"] as? String) ?? (n["id"] as? Int).map(String.init),
                      let rawLabel = (n["label"] as? String) ?? (n["title"] as? String) else { return nil }
                let id = idRaw.trimmingCharacters(in: .whitespacesAndNewlines)
                guard !id.isEmpty, seen.insert(id).inserted else { continue }
                let shapeStr = ((n["shape"] as? String) ?? (n["kind"] as? String) ?? "").lowercased()
                let shape: FlowNodeShape = shapeStr == "diamond" || shapeStr == "decision" ? .diamond
                    : shapeStr == "circle" ? .circle
                    : shapeStr == "round" || shapeStr == "stadium" || shapeStr == "terminal" ? .round
                    : .rect
                nodes.append(FlowNode(id: id, label: cleanLabel(rawLabel), detail: n["detail"] as? String, shape: shape, subgraph: n["group"] as? String))
            }
            var edges: [FlowEdge] = []
            for (idx, e) in rawEdges.enumerated() {
                let from = (e["from"] as? String) ?? (e["source"] as? String) ?? ""
                let to = (e["to"] as? String) ?? (e["target"] as? String) ?? ""
                guard !from.isEmpty, !to.isEmpty else { return nil }
                if strictJson && (!seen.contains(from) || !seen.contains(to)) { return nil }
                if !seen.contains(from) {
                    guard nodes.count < maxNodes else { return nil }
                    seen.insert(from); nodes.append(FlowNode(id: from, label: from))
                }
                if !seen.contains(to) {
                    guard nodes.count < maxNodes else { return nil }
                    seen.insert(to); nodes.append(FlowNode(id: to, label: to))
                }
                let style = (e["style"] as? String ?? "").lowercased()
                edges.append(FlowEdge(
                    id: idx,
                    from: from,
                    to: to,
                    label: cleanLabel((e["label"] as? String) ?? (e["detail"] as? String) ?? ""),
                    dashed: style == "dashed" || style == "dotted" || ((e["dashed"] as? Bool) ?? false),
                    thick: style == "thick" || ((e["thick"] as? Bool) ?? false),
                    bidirectional: (e["bidirectional"] as? Bool) ?? false
                ))
            }
            guard !nodes.isEmpty else { return nil }
            let dirStr = ((raw["direction"] as? String) ?? "TD").uppercased()
            let dir: FlowDirection = (dirStr == "LR" || dirStr == "HORIZONTAL") ? .lr : dirStr == "RL" ? .rl : dirStr == "BT" ? .bt : .td
            return DiagramSpec(
                title: title ?? "Diagram",
                kindLabel: "Diagram",
                kind: .flow(FlowDiagram(direction: dir, nodes: nodes, edges: edges, subgraphs: [], title: title))
            )
        }
        return nil
    }

    private static func splitHeaderRest(_ header: String) -> (head: String, rest: String?) {
        if let semi = header.firstIndex(of: ";") {
            let h = String(header[..<semi]).trimmingCharacters(in: .whitespaces)
            let r = String(header[header.index(after: semi)...]).trimmingCharacters(in: .whitespaces)
            return (h, r.isEmpty ? nil : r)
        }
        return (header, nil)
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
        guard let headerRaw = clean.first else { return nil }
        let (header, inlineRest) = splitHeaderRest(headerRaw)
        var body = Array(clean.dropFirst())
        if let inlineRest { body.insert(inlineRest, at: 0) }
        let low = header.lowercased()
        if low.hasPrefix("sequencediagram") {
            return parseSequence(body, title: frontTitle)
        }
        if low.hasPrefix("statediagram") {
            return parseState(body, title: frontTitle)
        }
        if low.hasPrefix("classdiagram") {
            return parseClass(body, title: frontTitle)
        }
        if low.hasPrefix("flowchart") || low.hasPrefix("graph") {
            let parts = header.split(whereSeparator: \.isWhitespace)
            let dirToken = parts.count > 1 ? String(parts[1]).uppercased() : "TD"
            let dir: FlowDirection = dirToken == "LR" ? .lr : dirToken == "RL" ? .rl : dirToken == "BT" ? .bt : .td
            return parseFlow(body, dir: dir, title: frontTitle)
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
        let chars = Array(line)
        let n = chars.count
        let ops = ["<-->", "<==>", "-.->", "==>", "-->", "---"]
        var segments: [String] = []
        var arrows: [(arrow: String, label: String)] = []
        var segStart = 0
        var i = 0
        var depth = 0
        var quote: Character? = nil

        while i < n {
            let ch = chars[i]
            if let q = quote {
                if ch == q && (i == 0 || chars[i - 1] != "\\") { quote = nil }
                i += 1
                continue
            }
            if ch == "\"" || ch == "'" {
                quote = ch
                i += 1
                continue
            }
            if ch == "[" || ch == "(" || ch == "{" { depth += 1; i += 1; continue }
            if ch == "]" || ch == ")" || ch == "}" { depth = max(0, depth - 1); i += 1; continue }
            if depth > 0 { i += 1; continue }

            var matchedOp: String? = nil
            for op in ops {
                let opChars = Array(op)
                if i + opChars.count <= n && Array(chars[i..<(i + opChars.count)]) == opChars {
                    matchedOp = op
                    break
                }
            }
            if let op = matchedOp {
                let chunk = String(chars[segStart..<i]).trimmingCharacters(in: .whitespaces)
                var j = i + op.count
                var lbl = ""
                if j < n && chars[j] == "|" {
                    var k = j + 1
                    while k < n && chars[k] != "|" { k += 1 }
                    if k < n {
                        lbl = cleanLabel(String(chars[(j + 1)..<k]))
                        j = k + 1
                    }
                }
                segments.append(chunk)
                arrows.append((op, lbl))
                segStart = j
                i = j
                continue
            }
            i += 1
        }
        guard !arrows.isEmpty else { return [] }
        segments.append(String(chars[segStart..<n]).trimmingCharacters(in: .whitespaces))
        var out: [(String, String, String, String)] = []
        for idx in 0..<arrows.count {
            let l = segments[idx], r = segments[idx + 1]
            if !l.isEmpty && !r.isEmpty {
                out.append((l, arrows[idx].arrow, arrows[idx].label, r))
            }
        }
        return out
    }

    private static func splitTopLevel(_ line: String, sep: Character) -> [String] {
        var out: [String] = []
        var cur = ""
        var depth = 0
        var quote: Character? = nil
        var prev: Character? = nil
        for ch in line {
            if let q = quote {
                cur.append(ch)
                if ch == q && prev != "\\" { quote = nil }
                prev = ch
                continue
            }
            if ch == "\"" || ch == "'" {
                quote = ch
                cur.append(ch)
                prev = ch
                continue
            }
            if ch == "[" || ch == "(" || ch == "{" { depth += 1 }
            else if ch == "]" || ch == ")" || ch == "}" { depth = max(0, depth - 1) }
            else if ch == sep && depth == 0 {
                let t = cur.trimmingCharacters(in: .whitespaces)
                if !t.isEmpty { out.append(t) }
                cur = ""
                prev = ch
                continue
            }
            cur.append(ch)
            prev = ch
        }
        let tail = cur.trimmingCharacters(in: .whitespaces)
        if !tail.isEmpty { out.append(tail) }
        return out
    }

    private static func parseFlow(_ lines: [String], dir initialDir: FlowDirection, title: String?) -> DiagramSpec? {
        var dir = initialDir
        var nodes: [FlowNode] = []
        var idxMap: [String: Int] = [:]
        var edges: [FlowEdge] = []
        var subgraphs: [FlowSubgraph] = []
        var subStack: [Int] = []
        var overflow = false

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
            if nodes.count >= maxNodes {
                overflow = true
                return ""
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
            for stmt in splitTopLevel(raw, sep: ";") {
                let low = stmt.lowercased()
                if skipPrefixes.contains(where: { low.hasPrefix($0) }) { continue }
                if low.hasPrefix("direction ") {
                    if subStack.isEmpty {
                        let tok = low.dropFirst(10).trimmingCharacters(in: .whitespaces).uppercased()
                        if tok == "LR" { dir = .lr }
                        else if tok == "RL" { dir = .rl }
                        else if tok == "BT" { dir = .bt }
                        else if tok == "TD" || tok == "TB" { dir = .td }
                    }
                    continue
                }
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
                        let lefts = splitTopLevel(seg.left, sep: "&").map { upsert($0) }.filter { !$0.isEmpty }
                        let rights = splitTopLevel(seg.right, sep: "&").map { upsert($0) }.filter { !$0.isEmpty }
                        if overflow { return nil }
                        for l in lefts {
                            for r in rights {
                                if edges.count >= maxEdges { return nil }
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
                if overflow { return nil }
            }
        }
        guard !overflow, !nodes.isEmpty else { return nil }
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
        var overflow = false

        func ensure(_ raw: String, isActor: Bool = false) -> String {
            let id = raw.trimmingCharacters(in: .whitespaces)
            guard !id.isEmpty else { return "" }
            if !seen.contains(id) {
                if seen.count >= maxNodes {
                    overflow = true
                    return ""
                }
                seen.insert(id)
                parts.append(SeqParticipant(id: id, label: cleanLabel(id), isActor: isActor))
            }
            return id
        }

        let msgRe = try? NSRegularExpression(pattern: #"^([A-Za-z0-9_.:-]+?)\s*(-->>|->>|--x|-x|-->|->)[+-]?\s*([A-Za-z0-9_.:-]+?)(?:\s*:\s*(.*))?$"#)

        for line in lines {
            let low = line.lowercased()
            if low.hasPrefix("participant ") || low.hasPrefix("actor ") {
                let isActor = low.hasPrefix("actor ")
                let rest = String(line.dropFirst(isActor ? 6 : 12)).trimmingCharacters(in: .whitespaces)
                if let asRange = rest.range(of: #"\s+as\s+"#, options: [.regularExpression, .caseInsensitive]) {
                    let id = String(rest[..<asRange.lowerBound]).trimmingCharacters(in: .whitespaces)
                    let lbl = cleanLabel(String(rest[asRange.upperBound...]))
                    guard !id.isEmpty else { continue }
                    if !seen.contains(id) {
                        if seen.count >= maxNodes { return nil }
                        seen.insert(id)
                        parts.append(SeqParticipant(id: id, label: lbl, isActor: isActor))
                    }
                } else {
                    _ = ensure(rest, isActor: isActor)
                    if overflow { return nil }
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
            if let msgRe {
                let ns = line as NSString
                if let m = msgRe.firstMatch(in: line, range: NSRange(location: 0, length: ns.length)) {
                    let rawFrom = ns.substring(with: m.range(at: 1))
                    let op = ns.substring(with: m.range(at: 2))
                    let rawTo = ns.substring(with: m.range(at: 3))
                    let lbl = m.range(at: 4).location != NSNotFound ? cleanLabel(ns.substring(with: m.range(at: 4))) : ""
                    let f = ensure(rawFrom), t = ensure(rawTo)
                    if overflow { return nil }
                    if !f.isEmpty, !t.isEmpty {
                        if msgs.count >= maxEdges { return nil }
                        msgs.append(SeqMessage(id: msgs.count, from: f, to: t, label: lbl, dashed: op.hasPrefix("--")))
                    }
                }
            }
        }
        guard !overflow, !parts.isEmpty, !msgs.isEmpty else { return nil }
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
        var overflow = false

        func ensure(_ raw: String) -> String {
            let trimmed = raw.trimmingCharacters(in: .whitespaces)
            let id = trimmed == "[*]" ? "__start__" : trimmed
            guard !id.isEmpty else { return "" }
            if !seen.contains(id) {
                if seen.count >= maxNodes {
                    overflow = true
                    return ""
                }
                seen.insert(id)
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
                if overflow { return nil }
                if !f.isEmpty, !t.isEmpty {
                    if edges.count >= maxEdges { return nil }
                    edges.append(FlowEdge(id: edges.count, from: f, to: t, label: lbl))
                }
            }
        }
        guard !overflow, !nodes.isEmpty else { return nil }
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
        var overflow = false

        func ensure(_ id: String) -> String {
            let c = id.trimmingCharacters(in: .whitespaces)
            guard !c.isEmpty else { return "" }
            if idxMap[c] == nil {
                if nodes.count >= maxNodes {
                    overflow = true
                    return ""
                }
                idxMap[c] = nodes.count
                nodes.append(FlowNode(id: c, label: c, shape: .rect))
            }
            return c
        }

        for line in lines {
            if line.hasPrefix("class "), line.hasSuffix("{") {
                let nm = String(line.dropFirst(6).dropLast()).trimmingCharacters(in: .whitespaces)
                curClass = ensure(nm)
                if overflow { return nil }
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
                    if overflow { return nil }
                    if !f.isEmpty, !t.isEmpty {
                        if edges.count >= maxEdges { return nil }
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
        guard !overflow, !nodes.isEmpty else { return nil }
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
        let startTip: CGPoint
        let startAngle: CGFloat
    }

    let size: CGSize
    let boxes: [String: CGRect]
    let routes: [EdgeRoute]
    let subgraphBoxes: [(id: String, label: String, rect: CGRect)]

    static func compute(_ flow: FlowDiagram) -> FlowLayoutResult {
        var adj: [String: [String]] = [:]
        for n in flow.nodes { adj[n.id] = [] }
        for e in flow.edges where e.from != e.to && adj[e.to] != nil {
            adj[e.from, default: []].append(e.to)
        }

        // Break cycles via DFS back-edge removal, then propagate ranks via Kahn topological order.
        var state: [String: Int] = [:]
        var dagEdges: [(String, String)] = []
        func dfs(_ u: String) {
            state[u] = 1
            for v in adj[u] ?? [] {
                let st = state[v] ?? 0
                if st == 1 { continue }
                dagEdges.append((u, v))
                if st == 0 { dfs(v) }
            }
            state[u] = 2
        }
        for n in flow.nodes where state[n.id] == nil {
            dfs(n.id)
        }

        var dagAdj: [String: [String]] = [:]
        var inDeg: [String: Int] = [:]
        var rank: [String: Int] = [:]
        for n in flow.nodes {
            dagAdj[n.id] = []
            inDeg[n.id] = 0
            rank[n.id] = 0
        }
        for (u, v) in dagEdges {
            dagAdj[u, default: []].append(v)
            inDeg[v, default: 0] += 1
        }
        var queue: [String] = []
        for n in flow.nodes where (inDeg[n.id] ?? 0) == 0 {
            queue.append(n.id)
        }
        var qIdx = 0
        while qIdx < queue.count {
            let u = queue[qIdx]
            qIdx += 1
            let ur = rank[u] ?? 0
            for v in dagAdj[u] ?? [] {
                if (rank[v] ?? 0) < ur + 1 { rank[v] = ur + 1 }
                let nxt = (inDeg[v] ?? 1) - 1
                inDeg[v] = nxt
                if nxt <= 0 { queue.append(v) }
            }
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
                    var sumA = 0, cntA = 0, sumB = 0, cntB = 0
                    for (u, v) in dagEdges {
                        if v == a.id, let p = pos[u] { sumA += p; cntA += 1 }
                        if v == b.id, let p = pos[u] { sumB += p; cntB += 1 }
                    }
                    let avgA = cntA == 0 ? Double(pos[a.id] ?? 0) : Double(sumA) / Double(cntA)
                    let avgB = cntB == 0 ? Double(pos[b.id] ?? 0) : Double(sumB) / Double(cntB)
                    return avgA < avgB
                }
            }
        }

        var dims: [String: CGSize] = [:]
        for n in flow.nodes {
            let lines = n.label.split(separator: "\n", omittingEmptySubsequences: false)
            var maxChars = 4
            for ln in lines { maxChars = max(maxChars, ln.count) }
            let detLines = (n.detail ?? "").split(separator: "\n", omittingEmptySubsequences: false)
            var detMax = 0
            for ln in detLines { detMax = max(detMax, ln.count) }
            let w = max(92, min(198, CGFloat(max(maxChars, detMax)) * 7.6 + 28))
            let h = max(36, CGFloat(lines.count) * 16 + CGFloat(detLines.count) * 14 + (detLines.isEmpty ? 18 : 24))
            dims[n.id] = n.shape == .diamond ? CGSize(width: w + 14, height: h + 12) : CGSize(width: w, height: h)
        }

        let horiz = flow.direction.isHorizontal
        let rev = flow.direction.isReversed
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

        var routes: [EdgeRoute] = []
        for e in flow.edges {
            guard let a = boxes[e.from], let b = boxes[e.to] else { continue }
            var p0 = CGPoint.zero, c1 = CGPoint.zero, c2 = CGPoint.zero, p1 = CGPoint.zero
            if e.from == e.to {
                p0 = CGPoint(x: a.maxX, y: a.midY - 6)
                p1 = CGPoint(x: a.maxX, y: a.midY + 6)
                c1 = CGPoint(x: a.maxX + 34, y: a.minY - 12)
                c2 = CGPoint(x: a.maxX + 34, y: a.maxY + 12)
            } else if horiz {
                let forward = rev ? (b.maxX <= a.minX + 4) : (b.minX >= a.maxX - 4)
                if forward {
                    p0 = CGPoint(x: rev ? a.minX : a.maxX, y: a.midY)
                    p1 = CGPoint(x: rev ? b.maxX : b.minX, y: b.midY)
                    let dx = max(24, abs(p1.x - p0.x) * 0.48) * (rev ? -1 : 1)
                    let loX = min(p0.x, p1.x) + 2, hiX = max(p0.x, p1.x) - 2
                    let loY = min(p0.y, p1.y) - 10, hiY = max(p0.y, p1.y) + 10
                    var hasBlock = false
                    var topMin = CGFloat.greatestFiniteMagnitude
                    var botMax = -CGFloat.greatestFiniteMagnitude
                    for (mid, rect) in boxes where mid != e.from && mid != e.to {
                        if rect.maxX > loX && rect.minX < hiX && rect.maxY >= loY && rect.minY <= hiY {
                            hasBlock = true
                            topMin = min(topMin, rect.minY)
                            botMax = max(botMax, rect.maxY)
                        }
                    }
                    if hasBlock {
                        let midY = (p0.y + p1.y) / 2
                        let topLane = topMin - 24
                        let botLane = botMax + 24
                        let targetY = abs(topLane - midY) <= abs(botLane - midY) ? topLane : botLane
                        let laneY = midY + (targetY - midY) / 0.75
                        c1 = CGPoint(x: p0.x + dx, y: laneY)
                        c2 = CGPoint(x: p1.x - dx, y: laneY)
                    } else {
                        c1 = CGPoint(x: p0.x + dx, y: p0.y)
                        c2 = CGPoint(x: p1.x - dx, y: p1.y)
                    }
                } else {
                    p0 = CGPoint(x: rev ? a.maxX : a.minX, y: a.midY)
                    p1 = CGPoint(x: rev ? b.minX : b.maxX, y: b.midY)
                    let laneY = min(a.minY, b.minY) - 34
                    let dir: CGFloat = rev ? 1 : -1
                    c1 = CGPoint(x: p0.x + dir * 32, y: laneY)
                    c2 = CGPoint(x: p1.x - dir * 32, y: laneY)
                }
            } else {
                let forward = rev ? (b.maxY <= a.minY + 4) : (b.minY >= a.maxY - 4)
                if forward {
                    p0 = CGPoint(x: a.midX, y: rev ? a.minY : a.maxY)
                    p1 = CGPoint(x: b.midX, y: rev ? b.maxY : b.minY)
                    let dy = max(22, abs(p1.y - p0.y) * 0.48) * (rev ? -1 : 1)
                    let loY = min(p0.y, p1.y) + 2, hiY = max(p0.y, p1.y) - 2
                    let loX = min(p0.x, p1.x) - 10, hiX = max(p0.x, p1.x) + 10
                    var hasBlock = false
                    var leftMin = CGFloat.greatestFiniteMagnitude
                    var rightMax = -CGFloat.greatestFiniteMagnitude
                    for (mid, rect) in boxes where mid != e.from && mid != e.to {
                        if rect.maxY > loY && rect.minY < hiY && rect.maxX >= loX && rect.minX <= hiX {
                            hasBlock = true
                            leftMin = min(leftMin, rect.minX)
                            rightMax = max(rightMax, rect.maxX)
                        }
                    }
                    if hasBlock {
                        let midX = (p0.x + p1.x) / 2
                        let leftLane = leftMin - 24
                        let rightLane = rightMax + 24
                        let targetX = abs(rightLane - midX) <= abs(midX - leftLane) ? rightLane : leftLane
                        let laneX = midX + (targetX - midX) / 0.75
                        c1 = CGPoint(x: laneX, y: p0.y + dy)
                        c2 = CGPoint(x: laneX, y: p1.y - dy)
                    } else {
                        c1 = CGPoint(x: p0.x, y: p0.y + dy)
                        c2 = CGPoint(x: p1.x, y: p1.y - dy)
                    }
                } else {
                    p0 = CGPoint(x: a.midX, y: rev ? a.maxY : a.minY)
                    p1 = CGPoint(x: b.midX, y: rev ? b.minY : b.maxY)
                    let laneX = max(a.maxX, b.maxX) + 46
                    let dir: CGFloat = rev ? 1 : -1
                    c1 = CGPoint(x: laneX, y: p0.y + dir * 24)
                    c2 = CGPoint(x: laneX, y: p1.y - dir * 24)
                }
            }
            let mid = CGPoint(x: (p0.x + 3 * c1.x + 3 * c2.x + p1.x) / 8, y: (p0.y + 3 * c1.y + 3 * c2.y + p1.y) / 8)
            let endAngle = atan2(p1.y - c2.y, p1.x - c2.x)
            let startAngle = atan2(p0.y - c1.y, p0.x - c1.x)
            routes.append(EdgeRoute(
                id: e.id, edge: e, p0: p0, c1: c1, c2: c2, p1: p1,
                mid: mid, arrowTip: p1, arrowAngle: endAngle, startTip: p0, startAngle: startAngle
            ))
        }

        var sgBoxes: [(String, String, CGRect)] = []
        for sg in flow.subgraphs {
            let rects = sg.nodes.compactMap { boxes[$0] }
            guard let first = rects.first else { continue }
            let union = rects.dropFirst().reduce(first) { $0.union($1) }
            sgBoxes.append((sg.id, sg.label, union.insetBy(dx: -10, dy: -16).offsetBy(dx: 0, dy: -6)))
        }

        var minX: CGFloat = 0, minY: CGFloat = 0
        var maxX: CGFloat = horiz ? cursor - layerGap + pad : maxSpan + pad * 2
        var maxY: CGFloat = horiz ? maxSpan + pad * 2 : cursor - layerGap + pad
        for (_, rect) in boxes {
            minX = min(minX, rect.minX - 12); minY = min(minY, rect.minY - 12)
            maxX = max(maxX, rect.maxX + 12); maxY = max(maxY, rect.maxY + 12)
        }
        for (_, _, rect) in sgBoxes {
            minX = min(minX, rect.minX - 12); minY = min(minY, rect.minY - 12)
            maxX = max(maxX, rect.maxX + 12); maxY = max(maxY, rect.maxY + 12)
        }
        for r in routes {
            for pt in [r.p0, r.c1, r.c2, r.p1, r.mid] {
                minX = min(minX, pt.x - 18); minY = min(minY, pt.y - 18)
                maxX = max(maxX, pt.x + 18); maxY = max(maxY, pt.y + 18)
            }
        }
        let sx = minX < 0 ? -minX : 0
        let sy = minY < 0 ? -minY : 0
        if sx > 0 || sy > 0 {
            for (k, r) in boxes { boxes[k] = r.offsetBy(dx: sx, dy: sy) }
            for i in sgBoxes.indices { sgBoxes[i].2 = sgBoxes[i].2.offsetBy(dx: sx, dy: sy) }
            routes = routes.map { r in
                let off = CGSize(width: sx, height: sy)
                return EdgeRoute(
                    id: r.id, edge: r.edge,
                    p0: CGPoint(x: r.p0.x + off.width, y: r.p0.y + off.height),
                    c1: CGPoint(x: r.c1.x + off.width, y: r.c1.y + off.height),
                    c2: CGPoint(x: r.c2.x + off.width, y: r.c2.y + off.height),
                    p1: CGPoint(x: r.p1.x + off.width, y: r.p1.y + off.height),
                    mid: CGPoint(x: r.mid.x + off.width, y: r.mid.y + off.height),
                    arrowTip: CGPoint(x: r.arrowTip.x + off.width, y: r.arrowTip.y + off.height),
                    arrowAngle: r.arrowAngle,
                    startTip: CGPoint(x: r.startTip.x + off.width, y: r.startTip.y + off.height),
                    startAngle: r.startAngle
                )
            }
        }

        return FlowLayoutResult(
            size: CGSize(width: max(260, maxX + sx), height: max(120, maxY + sy)),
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

                if r.edge.bidirectional {
                    ArrowHeadShape(tip: r.startTip, angle: r.startAngle)
                        .stroke(r.edge.thick ? Tok.accent : Tok.fg2.opacity(0.82), style: StrokeStyle(lineWidth: 1.5, lineCap: .round, lineJoin: .round))
                        .opacity(Double(max(0, (ep - 0.65) / 0.35)))
                        .frame(width: layout.size.width, height: layout.size.height)
                }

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

            if matrix.yAxis.count == 2 {
                Text(matrix.yAxis[1]).font(Typo.ui(10, .medium)).foregroundStyle(Tok.muted).position(x: w / 2, y: 14)
                if !matrix.yAxis[0].isEmpty {
                    Text(matrix.yAxis[0]).font(Typo.ui(10, .medium)).foregroundStyle(Tok.muted).position(x: w / 2, y: h - 12)
                }
            }
            if matrix.xAxis.count == 2 {
                if !matrix.xAxis[0].isEmpty {
                    Text(matrix.xAxis[0]).font(Typo.ui(10, .medium)).foregroundStyle(Tok.muted).position(x: 42, y: h / 2 - 10)
                }
                if !matrix.xAxis[1].isEmpty {
                    Text(matrix.xAxis[1]).font(Typo.ui(10, .medium)).foregroundStyle(Tok.muted).position(x: w - 42, y: h / 2 - 10)
                }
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
