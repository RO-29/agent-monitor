import Foundation

// Exercises ios/AgentMonitor/Views/MarkdownParser.swift; run via ios/check-markdown.sh.
var passed = 0
func check(_ cond: Bool, _ msg: String) {
    if !cond {
        fputs("FAIL: \(msg)\n", stderr)
        exit(1)
    }
    passed += 1
}

let cursorReply = """
Yes, you can reboot now for the retry.

### Check these items before you reboot

1. **Do not click Activate first.** The `00:11 IST` record expired at `00:41 IST`.
2. **One agent is still running:** pane `%20`.
3. **Close `personal` cleanly before rebooting** so `build-mac` releases port `1093`:
   ```bash
   ~/bin/tunnel.sh personal down
   ```
4. **Two new sessions started after your earlier resume list:**
   ```bash
   # %9 | claude-work | Slack thread security
   cd /Users/dev && claude-work --resume d14741d4-afbb-4278-9829-8120de8681a3

   # %10 | claude-work | Default rate limits
   cd /Users/dev && claude-work --resume 0250262b-7a68-4ecb-a7e3-01518dbfe0db
   ```

`~/bin/proxy.py` already has the fix.

### After reboot

```bash
ls -la /Library/LaunchDaemons/com.example.user-manager.*.plist
```

| pane | who | tool | cwd | status | agent id |
|------|-----|------|-----|--------|----------|
| `%2` | - | claude | `/Users/dev/project/monitor` | registered | `claude:983d4c0e` |
"""

let blocks = MDParser.blocks(cursorReply)
check(blocks.count == 7, "expected 7 top-level blocks, got \(blocks.count)")
if case .list(let ordered, let items) = blocks[2] {
    check(ordered && items.count == 4, "expected 4 ordered items")
    check(items[2].blocks.count == 2, "item 3 has paragraph + nested code fence")
    check(items[3].blocks.count == 2, "item 4 has paragraph + nested code fence")
    if case .code(let lang, let code) = items[3].blocks[1] {
        check(lang == "bash", "item 4 fence lang should be bash")
        check(code.components(separatedBy: "\n").count == 5, "item 4 fence preserves 5 lines incl. blank")
        check(!code.hasPrefix("   "), "item 4 fence dedents list indentation")
    } else { check(false, "item 4 second block is not code") }
} else { check(false, "block 2 is not ordered list") }

if case .table(let headers, _, let rows) = blocks[6] {
    check(headers == ["pane", "who", "tool", "cwd", "status", "agent id"], "table headers")
    check(rows.count == 1 && rows[0][0] == "`%2`", "table body row")
} else { check(false, "block 6 is not table") }

let nestedFence = """
````markdown
```bash
echo hi
```
| a | b |
|---|---|
| 1 | 2 |
````
"""
let nb = MDParser.blocks(nestedFence)
check(nb.count == 1, "4-tick fence keeps nested 3-tick fence and table inside code")

let tblAlign = MDParser.blocks("""
| Left | Center | Right | Expr |
|:-----|:------:|------:|------|
| a    | b      | 1     | `rg "x|y"` |
| x \\| y | c    | 2     | ok \\| |
""")
if case .table(_, let align, let rows) = tblAlign.first {
    check(align == [.left, .center, .right, .left], "table alignments")
    check(rows[0][3] == "`rg \"x|y\"`", "pipe inside code span not split")
    check(rows[1][0] == "x | y" && rows[1][3] == "ok |", "escaped pipes unescaped")
} else { check(false, "aligned table not parsed") }

let paraRule = MDParser.blocks("a | b\n---")
check(paraRule.count == 2, "a | b followed by --- is para + rule, not table")

let quoteNested = MDParser.blocks("> ### C#\n> - [x] done\n> ```sh\n> ls\n> ```")
if case .quote(let qb) = quoteNested.first {
    check(qb.count == 3, "blockquote contains heading, list, code")
} else { check(false, "blockquote missing") }

let linkified = MDParser.linkifyBareURLs("See `config.ts` at https://example.com/a_(b). and `https://ignore.me`")
check(linkified == "See `config.ts` at <https://example.com/a_(b)>. and `https://ignore.me`", "linkifyBareURLs failed: \(linkified)")

let streaming = MDParser.blocks("1. Step\n   ```bash\n   echo hi")
check(streaming.count == 1, "streaming partial fence in list parses cleanly")

let unclosedList = MDParser.blocks("1. First\n   ```bash\n   echo 1\n2. Second\n```js\nconsole.log(2)\n```")
check(unclosedList.count == 2, "unclosed list fence does not swallow later js fence")
if case .list(_, let uItems) = unclosedList[0] {
    check(uItems.count == 2, "sibling item 2 stays outside item 1 unclosed fence")
} else { check(false, "first block not list") }

let linkedCode = MDParser.linkifyBareURLs("[`config.ts`](https://example.com) and [a](https://x/a(b(c)))")
check(linkedCode == "[`config.ts`](https://example.com) and [a](https://x/a(b(c)))", "linked code + nested parens kept: \(linkedCode)")

let dedentFence = MDParser.blocks("  ```python\n  print(1)\n  ```")
if case .code(let lang, let code) = dedentFence.first {
    check(lang == "python" && code == "print(1)", "indented fence strips opening indent: \(code)")
} else { check(false, "indented python fence missing") }

let repeatedNums = MDParser.blocks("1. A\n1. B\n1. C")
if case .list(true, let rItems) = repeatedNums.first {
    check(rItems.map(\.mark) == ["1.", "2.", "3."], "ordered list numbers sequentially: \(rItems.map(\.mark))")
} else { check(false, "repeated 1. list missing") }

let wideTable = MDParser.blocks("| a | b |\n|---|---|\n| 1 | 2 | 3 | 4 |")
if case .table(_, _, let rows) = wideTable.first {
    check(rows.first?.count == 2, "table body row normalized to header count")
} else { check(false, "wide table missing") }

let deepQuote = MDParser.blocks(String(repeating: "> ", count: 60) + "leaf")
check(!deepQuote.isEmpty, "deep blockquote caps recursion without crashing")

let subUUID = "3ee13698-a4c5-42bb-b4b1-4accd7bf5057"
let subPrepared = MDParser.prepareInlineMarkdown("See [Node Accessibility App Check](\(subUUID)), [Run](cursor:\(subUUID)), [Host](cursor-agent:\(subUUID)), [Grok](grok:\(subUUID)), [Fork](agent-afork001), and `[Literal](\(subUUID))`.")
check(subPrepared.contains("[Node Accessibility App Check](agentmonitor://subagent/\(subUUID))"), "UUID link rewrites to agentmonitor://subagent: \(subPrepared)")
check(subPrepared.contains("[Run](agentmonitor://subagent/cursor:\(subUUID))"), "explicit session link rewrites to agentmonitor://subagent: \(subPrepared)")
check(subPrepared.contains("[Host](agentmonitor://subagent/cursor-agent:\(subUUID))"), "cursor-agent session link rewrites to agentmonitor://subagent: \(subPrepared)")
check(subPrepared.contains("[Grok](agentmonitor://subagent/grok:\(subUUID))"), "grok session link rewrites to agentmonitor://subagent: \(subPrepared)")
check(subPrepared.contains("[Fork](agentmonitor://subagent/agent-afork001)"), "agent- id rewrites to agentmonitor://subagent: \(subPrepared)")
check(subPrepared.contains("`[Literal](\(subUUID))`"), "code span subagent link stays literal: \(subPrepared)")
check(MDParser.subagentTarget(from: URL(string: "agentmonitor://subagent/\(subUUID)")!) == subUUID, "subagentTarget extracts UUID")
check(MDParser.subagentTarget(from: URL(string: "agentmonitor://subagent/cursor:\(subUUID)")!) == "cursor:\(subUUID)", "subagentTarget extracts explicit session id")
check(MDParser.subagentTarget(from: URL(string: "agentmonitor://subagent/cursor-agent:\(subUUID)")!) == "cursor-agent:\(subUUID)", "subagentTarget extracts cursor-agent session id")
check(MDParser.subagentTarget(from: URL(string: "agentmonitor://subagent/grok:\(subUUID)")!) == "grok:\(subUUID)", "subagentTarget extracts grok session id")
check(MDParser.subagentTarget(from: URL(string: "agentmonitor://subagent/agent-afork001")!) == "agent-afork001", "subagentTarget extracts agent- id")
check(MDParser.subagentTarget(from: URL(string: "agentmonitor://approvals")!) == nil, "unrelated app deep link is rejected")
check(MDParser.subagentTarget(from: URL(string: "https://example.com/\(subUUID)")!) == nil, "https URL is not a subagent target")

let unsafePrepared = MDParser.prepareInlineMarkdown("[click](javascript:alert(1)) [d](data:text/html,hi) [rel](src/app.ts) ![img](\(subUUID)) [web](https://example.com)")
check(!unsafePrepared.contains("javascript:") && !unsafePrepared.contains("data:"), "unsafe schemes stripped: \(unsafePrepared)")
check(unsafePrepared.contains("click") && unsafePrepared.contains("d"), "unsafe link labels preserved: \(unsafePrepared)")
check(!unsafePrepared.contains("agentmonitor://subagent/src/app.ts"), "relative path must not rewrite to subagent link: \(unsafePrepared)")
check(!unsafePrepared.contains("![img](agentmonitor://"), "image syntax must not rewrite to subagent link: \(unsafePrepared)")
check(unsafePrepared.contains("[web](https://example.com)"), "normal https link preserved: \(unsafePrepared)")

print("all \(passed) iOS markdown checks passed")
