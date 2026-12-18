import Foundation

enum MDTableAlign: String, Hashable {
    case left, center, right
}

struct MDListItem: Hashable {
    let mark: String
    let isTask: Bool
    let blocks: [MDBlock]
}

indirect enum MDBlock: Hashable {
    case para(String)
    case heading(String, Int)
    case list(ordered: Bool, items: [MDListItem])
    case code(lang: String, code: String)
    case rule
    case quote([MDBlock])
    case table(headers: [String], align: [MDTableAlign], rows: [[String]])

    var kindTag: String {
        switch self {
        case .para: return "p"
        case .heading: return "h"
        case .list: return "l"
        case .code: return "c"
        case .rule: return "r"
        case .quote: return "q"
        case .table: return "t"
        }
    }
}

enum MDParser {
    static func blocks(_ src: String) -> [MDBlock] {
        guard !src.isEmpty else { return [] }
        let norm = src.replacingOccurrences(of: "\r\n", with: "\n").replacingOccurrences(of: "\r", with: "\n")
        return parseBlocks(norm.components(separatedBy: "\n"))
    }

    static func expandCols(_ s: String) -> Int {
        var col = 0
        for ch in s {
            if ch == "\t" { col += 4 - (col % 4) }
            else if ch == " " { col += 1 }
            else { break }
        }
        return col
    }

    static func dedentCols(_ s: String, _ limit: Int) -> String {
        var col = 0
        var i = s.startIndex
        while i < s.endIndex && col < limit {
            let ch = s[i]
            if ch == " " {
                col += 1
                i = s.index(after: i)
            } else if ch == "\t" {
                let next = col + (4 - (col % 4))
                if next > limit {
                    return String(repeating: " ", count: next - limit) + String(s[s.index(after: i)...])
                }
                col = next
                i = s.index(after: i)
            } else {
                break
            }
        }
        return String(s[i...])
    }

    private struct FenceOpen {
        let char: Character
        let len: Int
        let lang: String
        let lead: Int
    }

    private static let maxDepth = 32

    private static func matchFenceOpen(_ line: String, maxLead: Int = 3) -> FenceOpen? {
        let lead = expandCols(line)
        guard lead <= maxLead else { return nil }
        let t = line.drop { $0 == " " || $0 == "\t" }
        guard let ch = t.first, ch == "`" || ch == "~" else { return nil }
        let len = t.prefix { $0 == ch }.count
        guard len >= 3 else { return nil }
        let rest = String(t.dropFirst(len))
        if ch == "`" && rest.contains("`") { return nil }
        let lang = rest.trimmingCharacters(in: .whitespaces).split(whereSeparator: \.isWhitespace).first.map(String.init) ?? ""
        return FenceOpen(char: ch, len: len, lang: lang, lead: lead)
    }

    private static func isFenceClose(_ line: String, char: Character, len: Int, maxLead: Int = 3) -> Bool {
        guard expandCols(line) <= maxLead else { return false }
        let t = line.trimmingCharacters(in: .whitespaces)
        return t.count >= len && t.allSatisfy { $0 == char }
    }

    static func splitTableRow(_ line: String) -> [String] {
        let s = Array(line.trimmingCharacters(in: .whitespaces))
        if s == ["|"] { return [""] }
        var cells: [String] = []
        var cur = ""
        var i = s.first == "|" ? 1 : 0
        while i < s.count {
            let ch = s[i]
            if ch == "\\", i + 1 < s.count, s[i + 1] == "|" {
                cur.append("|")
                i += 2
                continue
            }
            if ch == "\\", i + 1 < s.count, s[i + 1] == "\\" {
                cur.append("\\\\")
                i += 2
                continue
            }
            if ch == "`" {
                var n = 1
                while i + n < s.count && s[i + n] == "`" { n += 1 }
                var close = -1
                var j = i + n
                while j <= s.count - n {
                    let prevOK = j == 0 || s[j - 1] != "`"
                    let nextOK = j + n == s.count || s[j + n] != "`"
                    if prevOK && nextOK && (0..<n).allSatisfy({ s[j + $0] == "`" }) {
                        close = j
                        break
                    }
                    j += 1
                }
                if close >= 0 {
                    let span = String(s[i..<(close + n)]).replacingOccurrences(of: "\\|", with: "|")
                    cur.append(span)
                    i = close + n
                    continue
                }
                cur.append(String(repeating: "`", count: n))
                i += n
                continue
            }
            if ch == "|" {
                if i == s.count - 1 { break }
                cells.append(cur.trimmingCharacters(in: .whitespaces))
                cur = ""
                i += 1
                continue
            }
            cur.append(ch)
            i += 1
        }
        cells.append(cur.trimmingCharacters(in: .whitespaces))
        return cells
    }

    private static func isQuote(_ line: String) -> Bool {
        guard expandCols(line) <= 3 else { return false }
        return line.drop { $0 == " " || $0 == "\t" }.first == ">"
    }

    private static func isRule(_ line: String) -> Bool {
        guard expandCols(line) <= 3 else { return false }
        let chars = line.filter { $0 != " " && $0 != "\t" }
        guard chars.count >= 3, let first = chars.first, first == "-" || first == "*" || first == "_" else { return false }
        return chars.allSatisfy { $0 == first }
    }

    private static func parseHeading(_ line: String) -> (Int, String)? {
        guard expandCols(line) <= 3 else { return nil }
        let t = line.drop { $0 == " " || $0 == "\t" }
        let lvl = t.prefix { $0 == "#" }.count
        guard lvl >= 1 && lvl <= 6 else { return nil }
        let after = t.dropFirst(lvl)
        if !after.isEmpty && after.first != " " && after.first != "\t" { return nil }
        var title = String(after).trimmingCharacters(in: .whitespaces)
        if title.hasSuffix("#") {
            let core = title.dropLast(title.reversed().prefix { $0 == "#" }.count)
            if core.isEmpty || core.last == " " || core.last == "\t" {
                title = String(core).trimmingCharacters(in: .whitespaces)
            }
        }
        return (lvl, title)
    }

    private static func parseTableSep(_ line: String, headLen: Int) -> [MDTableAlign]? {
        guard !isQuote(line), headLen >= 1 else { return nil }
        guard line.allSatisfy({ $0 == " " || $0 == "\t" || $0 == "|" || $0 == ":" || $0 == "-" }) else { return nil }
        if headLen == 1 && !line.contains("|") { return nil }
        let cols = splitTableRow(line)
        guard cols.count == headLen else { return nil }
        var aligns: [MDTableAlign] = []
        for c in cols {
            guard !c.isEmpty else { return nil }
            let left = c.hasPrefix(":")
            let right = c.hasSuffix(":")
            var inner = Substring(c)
            if left { inner = inner.dropFirst() }
            if right && !inner.isEmpty { inner = inner.dropLast() }
            guard !inner.isEmpty && inner.allSatisfy({ $0 == "-" }) else { return nil }
            if left && right { aligns.append(.center) }
            else if right { aligns.append(.right) }
            else { aligns.append(.left) }
        }
        return aligns
    }

    private struct Marker {
        let lead: Int
        let ordered: Bool
        let delim: String
        let num: String
        let contentIndent: Int
        let rest: String
    }

    private static func parseMarker(_ line: String, maxLead: Int = 3) -> Marker? {
        let lead = expandCols(line)
        guard lead <= maxLead else { return nil }
        let t = line.drop { $0 == " " || $0 == "\t" }
        guard let first = t.first else { return nil }
        var ordered = false
        var delim = ""
        var num = ""
        var markerLen = 0
        var afterMarker: Substring = ""
        if first == "-" || first == "*" || first == "+" {
            delim = String(first)
            markerLen = 1
            afterMarker = t.dropFirst()
        } else if first.isASCII && first.isNumber {
            let digits = t.prefix { $0.isASCII && $0.isNumber }
            guard digits.count >= 1 && digits.count <= 9 else { return nil }
            let rem = t.dropFirst(digits.count)
            guard let punc = rem.first, punc == "." || punc == ")" else { return nil }
            ordered = true
            num = String(digits)
            delim = String(punc)
            markerLen = digits.count + 1
            afterMarker = rem.dropFirst()
        } else {
            return nil
        }
        let sp = expandCols(String(afterMarker))
        if !afterMarker.isEmpty && sp == 0 { return nil }
        let trimmedRest = String(afterMarker.drop { $0 == " " || $0 == "\t" })
        let contentIndent = lead + markerLen + ((sp >= 1 && sp <= 4 && !trimmedRest.isEmpty) ? sp : 1)
        let rest = (sp > 4 && !trimmedRest.isEmpty) ? String(repeating: " ", count: sp - 1) + trimmedRest : trimmedRest
        return Marker(lead: lead, ordered: ordered, delim: delim, num: num, contentIndent: contentIndent, rest: rest)
    }

    private static func startsBlock(_ lines: [String], _ i: Int) -> Bool {
        let l = lines[i]
        if l.trimmingCharacters(in: .whitespaces).isEmpty { return true }
        if matchFenceOpen(l) != nil || isRule(l) || parseHeading(l) != nil || isQuote(l) || parseMarker(l) != nil { return true }
        if l.contains("|"), i + 1 < lines.count, parseTableSep(lines[i + 1], headLen: splitTableRow(l).count) != nil { return true }
        return false
    }

    private static func stripTaskPrefix(_ s: String) -> (checked: Bool, rest: String)? {
        if s == "[ ]" { return (false, "") }
        if s == "[x]" || s == "[X]" { return (true, "") }
        if s.hasPrefix("[ ] ") || s.hasPrefix("[ ]\t") { return (false, String(s.dropFirst(3)).trimmingCharacters(in: .whitespaces)) }
        if s.hasPrefix("[x] ") || s.hasPrefix("[X] ") || s.hasPrefix("[x]\t") || s.hasPrefix("[X]\t") {
            return (true, String(s.dropFirst(3)).trimmingCharacters(in: .whitespaces))
        }
        return nil
    }

    private static func parseList(_ lines: [String], _ startIdx: Int, depth: Int) -> (MDBlock, Int) {
        let first = parseMarker(lines[startIdx])!
        let firstNum = Int(first.num) ?? 1
        var items: [MDListItem] = []
        var i = startIdx

        while i < lines.count {
            if isRule(lines[i]) { break }
            guard let mk = parseMarker(lines[i]), mk.ordered == first.ordered, mk.delim == first.delim else { break }

            var itemLines: [String] = []
            var isTask = false
            var taskMark = ""
            var firstRest = mk.rest
            if !mk.ordered, let t = stripTaskPrefix(firstRest) {
                isTask = true
                taskMark = t.checked ? "☑" : "☐"
                firstRest = t.rest
            }
            if !firstRest.isEmpty || isTask { itemLines.append(firstRest) }

            let minChildIndent = min(mk.contentIndent, mk.lead + 2)
            var effectiveIndent = mk.contentIndent
            var fence = firstRest.isEmpty ? nil : matchFenceOpen(firstRest, maxLead: 3)
            var endedOnPara = fence == nil && !firstRest.isEmpty && !firstRest.contains("|")
                && parseHeading(firstRest) == nil && !isRule(firstRest) && !isQuote(firstRest) && parseMarker(firstRest, maxLead: 99) == nil

            var j = i + 1
            var hadBlank = false
            while j < lines.count {
                let raw = lines[j]
                if raw.trimmingCharacters(in: .whitespaces).isEmpty {
                    var k = j + 1
                    while k < lines.count && lines[k].trimmingCharacters(in: .whitespaces).isEmpty { k += 1 }
                    if k >= lines.count { break }
                    let nls = expandCols(lines[k])
                    if fence != nil {
                        if nls >= minChildIndent {
                            while j < k { itemLines.append(""); j += 1 }
                            continue
                        }
                        break
                    }
                    if nls >= minChildIndent {
                        hadBlank = true
                        itemLines.append("")
                        j = k
                        endedOnPara = false
                        continue
                    }
                    if !isRule(lines[k]), let nextMk = parseMarker(lines[k]), nextMk.ordered == first.ordered, nextMk.delim == first.delim {
                        j = k
                    }
                    break
                }

                let ls = expandCols(raw)
                if let f = fence {
                    if isFenceClose(raw, char: f.char, len: f.len, maxLead: ls >= minChildIndent ? mk.contentIndent + 3 : 3) {
                        itemLines.append(dedentCols(raw, min(ls, effectiveIndent)))
                        fence = nil
                        endedOnPara = false
                        j += 1
                        continue
                    }
                    if ls >= minChildIndent {
                        itemLines.append(dedentCols(raw, min(ls, effectiveIndent)))
                        j += 1
                        continue
                    }
                    break
                }

                if ls >= minChildIndent {
                    if ls < effectiveIndent { effectiveIndent = ls }
                    let child = dedentCols(raw, effectiveIndent)
                    itemLines.append(child)
                    if let fOpen = matchFenceOpen(child, maxLead: 99) {
                        fence = fOpen
                        endedOnPara = false
                    } else {
                        endedOnPara = !child.contains("|") && parseHeading(child) == nil && !isRule(child) && !isQuote(child) && parseMarker(child, maxLead: 99) == nil
                    }
                    hadBlank = false
                    j += 1
                    continue
                }

                if !hadBlank && endedOnPara && !startsBlock(lines, j) {
                    itemLines.append(raw.trimmingCharacters(in: .whitespaces))
                    j += 1
                    continue
                }
                break
            }

            let mark = isTask ? taskMark : (mk.ordered ? "\(firstNum + items.count)\(first.delim)" : mk.delim)
            let parsedChildren = itemLines.isEmpty ? [] : parseBlocks(itemLines, depth: depth + 1)
            items.append(MDListItem(mark: mark, isTask: isTask, blocks: parsedChildren))
            i = j
        }

        return (.list(ordered: first.ordered, items: items), i)
    }

    private static func parseBlocks(_ lines: [String], depth: Int = 0) -> [MDBlock] {
        var out: [MDBlock] = []
        var para: [String] = []
        func flush() {
            if !para.isEmpty {
                out.append(.para(para.joined(separator: "\n")))
                para = []
            }
        }
        var i = 0
        while i < lines.count {
            let l = lines[i]
            if let f = matchFenceOpen(l) {
                flush()
                var body: [String] = []
                i += 1
                while i < lines.count && !isFenceClose(lines[i], char: f.char, len: f.len) {
                    let line = lines[i]
                    body.append(f.lead > 0 ? dedentCols(line, f.lead) : line)
                    i += 1
                }
                if i < lines.count { i += 1 }
                out.append(.code(lang: f.lang, code: body.joined(separator: "\n")))
                continue
            }
            if l.trimmingCharacters(in: .whitespaces).isEmpty {
                flush()
                i += 1
                continue
            }
            if isRule(l) {
                flush()
                out.append(.rule)
                i += 1
                continue
            }
            if let (lvl, title) = parseHeading(l) {
                flush()
                out.append(.heading(title, lvl))
                i += 1
                continue
            }
            if depth < maxDepth, isQuote(l) {
                flush()
                var q: [String] = []
                while i < lines.count && isQuote(lines[i]) {
                    var s = String(lines[i].drop { $0 == " " || $0 == "\t" }.dropFirst())
                    if s.hasPrefix(" ") { s.removeFirst() }
                    q.append(s)
                    i += 1
                }
                out.append(.quote(parseBlocks(q, depth: depth + 1)))
                continue
            }
            if depth < maxDepth, parseMarker(l) != nil {
                flush()
                let (blk, next) = parseList(lines, i, depth: depth)
                out.append(blk)
                i = next
                continue
            }
            if l.contains("|"), i + 1 < lines.count {
                let head = splitTableRow(l)
                if let align = parseTableSep(lines[i + 1], headLen: head.count) {
                    flush()
                    i += 2
                    var rows: [[String]] = []
                    while i < lines.count {
                        let rl = lines[i]
                        if rl.trimmingCharacters(in: .whitespaces).isEmpty || !rl.contains("|") { break }
                        if matchFenceOpen(rl) != nil || isRule(rl) || parseHeading(rl) != nil || isQuote(rl) { break }
                        if !rl.trimmingCharacters(in: .whitespaces).hasPrefix("|"), parseMarker(rl) != nil { break }
                        let rawRow = splitTableRow(rl)
                        rows.append((0..<head.count).map { $0 < rawRow.count ? rawRow[$0] : "" })
                        i += 1
                    }
                    out.append(.table(headers: head, align: align, rows: rows))
                    continue
                }
            }
            para.append(l.trimmingCharacters(in: .whitespaces))
            i += 1
        }
        flush()
        return out
    }

    private static let reHoldCode = try! NSRegularExpression(pattern: #"(?<!`)(`+)([^`]|[^`][\s\S]*?[^`])\1(?!`)"#)
    private static let reHoldLink = try! NSRegularExpression(pattern: #"!?\[(?:[^\[\]]|\[[^\]]*\])*\]\((?:[^\s()]|\((?:[^\s()]|\([^\s()]*\))*\))+\)"#)
    private static let reHoldAuto = try! NSRegularExpression(pattern: #"<(?:https?://|mailto:)[^>\s]+>"#)
    private static let reBareURL = try! NSRegularExpression(pattern: #"(?<!\]\()(?<![<\u0000])\b(https?://[^\s<>\u0000]+)"#)
    private static let reUUIDTarget = try! NSRegularExpression(pattern: #"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$"#)
    private static let reSessionTarget = try! NSRegularExpression(pattern: #"^(?:cursor|cursor-agent|claude|codex|opencode|pi|grok):[A-Za-z0-9._-]+$"#, options: [.caseInsensitive])
    private static let reAgentTarget = try! NSRegularExpression(pattern: #"^agent-[A-Za-z0-9._-]+$"#, options: [.caseInsensitive])
    private static let reUnsafeScheme = try! NSRegularExpression(pattern: #"^(?:javascript|data|vbscript):"#, options: [.caseInsensitive])
    private static let reMdLinkParts = try! NSRegularExpression(pattern: #"^(!?)\[((?:[^\[\]]|\[[^\]]*\])*)\]\((.+)\)$"#)

    static let subagentScheme = "agentmonitor"
    static let subagentHost = "subagent"

    static func isSubagentTarget(_ s: String) -> Bool {
        let range = NSRange(location: 0, length: (s as NSString).length)
        return reUUIDTarget.firstMatch(in: s, range: range) != nil
            || reSessionTarget.firstMatch(in: s, range: range) != nil
            || reAgentTarget.firstMatch(in: s, range: range) != nil
    }

    static func subagentTarget(from url: URL) -> String? {
        guard url.scheme?.lowercased() == subagentScheme,
              url.host?.lowercased() == subagentHost else { return nil }
        let raw = url.path.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        guard !raw.isEmpty, isSubagentTarget(raw) else { return nil }
        return raw
    }

    /// Rewrites subagent UUID/session links to agentmonitor://subagent/<id>, strips unsafe schemes, and linkifies bare URLs.
    static func prepareInlineMarkdown(_ raw: String) -> String {
        transformInline(raw, rewriteLinks: true)
    }

    /// Wraps bare http(s) URLs in `<...>` while keeping inline code spans and markdown links untouched.
    static func linkifyBareURLs(_ raw: String) -> String {
        transformInline(raw, rewriteLinks: false)
    }

    private static func transformInline(_ raw: String, rewriteLinks: Bool) -> String {
        var keep: [String] = []
        var s = raw.replacingOccurrences(of: "\u{0}", with: "")
        func sub(_ input: String, _ re: NSRegularExpression, _ fn: ([String]) -> String) -> String {
            let ns = input as NSString
            let matches = re.matches(in: input, range: NSRange(location: 0, length: ns.length))
            guard !matches.isEmpty else { return input }
            var out = ""
            var last = 0
            for m in matches {
                out += ns.substring(with: NSRange(location: last, length: m.range.location - last))
                let groups = (0..<m.numberOfRanges).map { idx -> String in
                    let r = m.range(at: idx)
                    return r.location == NSNotFound ? "" : ns.substring(with: r)
                }
                out += fn(groups)
                last = m.range.location + m.range.length
            }
            out += ns.substring(from: last)
            return out
        }
        func hold(_ text: String) -> String {
            keep.append(text)
            return "\u{0}\(keep.count - 1)\u{0}"
        }
        s = sub(s, reHoldCode) { hold($0[0]) }
        s = sub(s, reHoldLink) { g in
            guard rewriteLinks else { return hold(g[0]) }
            let full = g[0]
            let ns = full as NSString
            guard let m = reMdLinkParts.firstMatch(in: full, range: NSRange(location: 0, length: ns.length)),
                  m.numberOfRanges >= 4 else { return hold(full) }
            let bang = ns.substring(with: m.range(at: 1))
            let label = ns.substring(with: m.range(at: 2))
            var target = ns.substring(with: m.range(at: 3)).trimmingCharacters(in: .whitespaces)
            if target.hasPrefix("<") && target.hasSuffix(">") && target.count >= 2 {
                target = String(target.dropFirst().dropLast())
            }
            if bang.isEmpty && isSubagentTarget(target) {
                return hold("[\(label)](\(subagentScheme)://\(subagentHost)/\(target))")
            }
            let tr = NSRange(location: 0, length: (target as NSString).length)
            if reUnsafeScheme.firstMatch(in: target, range: tr) != nil {
                return hold(label)
            }
            return hold(full)
        }
        s = sub(s, reHoldAuto) { hold($0[0]) }
        s = sub(s, reBareURL) { g in
            var url = g[1]
            var trail = ""
            while let last = url.last, ".,;:!?)]}'\"".contains(last) {
                if last == ")" && url.filter({ $0 == "(" }).count >= url.filter({ $0 == ")" }).count { break }
                trail = String(last) + trail
                url.removeLast()
            }
            return url.count > 8 ? "<\(url)>\(trail)" : g[0]
        }
        let reRestore = try! NSRegularExpression(pattern: "\u{0}(\\d+)\u{0}")
        for _ in 0..<4 {
            let next = sub(s, reRestore) { g in Int(g[1]).flatMap { $0 < keep.count ? keep[$0] : nil } ?? g[0] }
            if next == s { break }
            s = next
        }
        return s
    }

    private static let reVisLink = try! NSRegularExpression(pattern: #"!?\[([^\]]*)\]\([^\)]*\)"#)

    /// Strips inline markdown markers for column-width measurement without losing visible text.
    static func visibleCellText(_ s: String) -> String {
        let ns = s as NSString
        var out = reVisLink.stringByReplacingMatches(in: s, range: NSRange(location: 0, length: ns.length), withTemplate: "$1")
        out = out.replacingOccurrences(of: "`", with: "")
            .replacingOccurrences(of: "**", with: "")
            .replacingOccurrences(of: "__", with: "")
            .replacingOccurrences(of: "~~", with: "")
        return out
    }
}
