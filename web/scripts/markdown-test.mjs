// Exercises web/src/v3/components/markdownParser.ts against Cursor/Claude/GFM edge cases: npm run test:markdown
import assert from "node:assert/strict";
import { inline, mdToHtml } from "../src/v3/components/markdownParser.ts";

let passed = 0;
function test(name, fn) {
  fn();
  passed++;
}

// Mirrors the exact structure of the reported Cursor transcript reply (anonymized paths/IPs).
const CURSOR_REPLY = `Yes, you can reboot now for the retry.

### Check these items before you reboot

1. **Do not click Activate first.** The \`00:11 IST\` record expired at \`00:41 IST\`, both daemons are still on disk, and \`/System/Volumes/Data\` has \`77 GiB\` free.
2. **One agent is still running:** pane \`%20\` (\`claude:0a75432a-ae84-4428-ba9d-5a9a573040b7\`, \`Audit -GCP IPs\`). Wait for it to finish or stop it before you reboot.
3. **Close \`personal\` cleanly before rebooting** so \`build-mac\` releases port \`1093\`:
   \`\`\`bash
   ~/bin/tunnel.sh personal down
   \`\`\`
4. **Two new sessions started after your earlier resume list:**
   \`\`\`bash
   # %9 | claude-work | Slack thread security and functionality
   cd /Users/dev && claude-work --resume d14741d4-afbb-4278-9829-8120de8681a3

   # %10 | claude-work | Default rate limits for public API
   cd /Users/dev && claude-work --resume 0250262b-7a68-4ecb-a7e3-01518dbfe0db
   \`\`\`

\`~/bin/proxy.py\` already has the fix to skip \`100.64.0.1\`, so the phone proxy will bind to \`192.0.2.10:8888\` after reboot.

### After reboot

Check if the stuck demotion plist is gone before you click Activate:

\`\`\`bash
ls -la /Library/LaunchDaemons/com.example.user-manager.*.plist
\`\`\`

If \`com.example.user-manager.demotion.dev.plist\` is gone, Activate will work. If it is still present, \`promotion.dev\` ran first again.

Current registered agent panes from \`agent-monitor\`:

| pane | who | tool | cwd | status | agent id |
|------|-----|------|-----|--------|----------|
| \`%2\` | - | claude | \`/Users/dev/project/sweep-2026-12-06/monitor\` | registered | \`claude:983d4c0e-9ea4-4e70-98ea-6e996d377ebf\` |
| \`%3\` | - | claude | \`/Users/dev\` | registered | \`claude:4fa051c3-64b6-4fe3-bc77-9982021d1ca7\` |`;

test("cursor transcript reply: indented fences inside list items and trailing table render cleanly", () => {
  const html = mdToHtml(CURSOR_REPLY);
  assert.ok(html.includes("<ol>"), "expected ordered list");
  assert.ok(html.includes('<div class="mdcode-w">'), "expected fenced code blocks");
  assert.equal((html.match(/<div class="mdcode-w">/g) || []).length, 3, "expected exactly 3 code blocks");
  assert.equal((html.match(/<div class="mdtable">/g) || []).length, 1, "expected 1 real table");
  assert.ok(html.includes("<table><thead><tr><th>pane</th><th>who</th><th>tool</th><th>cwd</th><th>status</th><th>agent id</th></tr></thead>"), "expected table header");
  assert.ok(html.includes("<td><code>%2</code></td>"), "expected table body code cell");
  assert.ok(!html.includes("<pre class=\"mdcode\" data-lang=\"bash\"><code>`~/bin/proxy.py`"), "prose must not be swallowed by inverted fence");
  assert.ok(html.includes('<div class="mdcode-ln" aria-hidden="true">1\n2\n3\n4\n5</div>'), "expected 5-line gutter preserving blank line");
  assert.ok(!html.includes("```"), "fence markers must not appear in output");
  assert.ok(html.includes("com.example.user-manager.*.plist"), "glob must not trigger italics");
});

test("fence closer requires matching char, length >= openLen, and empty info string", () => {
  const md = [
    "````markdown",
    "Here is a nested fence:",
    "```bash",
    "echo hello",
    "```",
    "| col1 | col2 |",
    "|------|------|",
    "| a    | b    |",
    "````",
    "",
    "| real | table |",
    "|------|-------|",
    "| 1    | 2     |",
  ].join("\n");
  const html = mdToHtml(md);
  assert.equal((html.match(/<div class="mdcode-w">/g) || []).length, 1);
  assert.equal((html.match(/<div class="mdtable">/g) || []).length, 1);
  assert.ok(html.includes("<td>1</td><td>2</td>"));
  assert.ok(html.includes("| col1 | col2 |"), "table inside fence stays inside code block");
});

test("tilde fences work and ignore backtick closers", () => {
  const md = ["~~~json", '{"ok": true}', "```", '{"still": "inside"}', "~~~"].join("\n");
  const html = mdToHtml(md);
  assert.equal((html.match(/<div class="mdcode-w">/g) || []).length, 1);
  assert.ok(html.includes("data-lang=\"json\""));
  assert.ok(html.includes("```"));
});

test("inline code backtick fence-like text on single line is not a block opener", () => {
  const html = mdToHtml("Run ```inline``` here.\n\nNext para.");
  assert.equal((html.match(/<div class="mdcode-w">/g) || []).length, 0);
  assert.ok(html.includes("<code>inline</code>"));
});

test("table with escaped pipes, code-span pipes, and column alignments", () => {
  const md = [
    "| Left | Center | Right | Expr |",
    "|:-----|:------:|------:|------|",
    "| a    | b      | 42    | `rg \"x|y\"` |",
    "| x \\| y | c    | 99    | ok \\| |",
  ].join("\n");
  const html = mdToHtml(md);
  assert.ok(html.includes('<th style="text-align:left">Left</th>'));
  assert.ok(html.includes('<th style="text-align:center">Center</th>'));
  assert.ok(html.includes('<th style="text-align:right">Right</th>'));
  assert.ok(html.includes("<td><code>rg &quot;x|y&quot;</code></td>"));
  assert.ok(html.includes('<td style="text-align:left">x | y</td>'));
  assert.ok(html.includes("<td>ok |</td>"));
});

test("paragraph with pipe followed by hr is NOT misparsed as a table", () => {
  const html = mdToHtml("a | b\n---");
  assert.equal((html.match(/<div class="mdtable">/g) || []).length, 0);
  assert.ok(html.includes("<p>a | b</p><hr>"));
});

test("nested lists, blockquotes with nested blocks, task lists, and headings", () => {
  const md = [
    "### C# & Issue #123 ###",
    "",
    "- [ ] open task",
    "- [x] done **item**",
    "  - nested bullet",
    "    1. nested ordered",
    "",
    "> ## Quoted",
    ">",
    "> - quoted item",
    "> ```sh",
    "> echo hi",
    "> ```",
  ].join("\n");
  const html = mdToHtml(md);
  assert.ok(html.includes('<h5 class="mdh mdh-3">C# &amp; Issue #123</h5>'));
  assert.ok(html.includes('<li class="mdtask"><span class="mdchk" aria-hidden="true"></span>'));
  assert.ok(html.includes('<li class="mdtask"><span class="mdchk on" aria-hidden="true">✓</span>'));
  assert.ok(html.includes("<ol><li>nested ordered</li></ol>"));
  assert.ok(html.includes("<blockquote><h4 class=\"mdh mdh-2\">Quoted</h4><ul><li>quoted item</li></ul><div class=\"mdcode-w\">"));
});

test("streaming partial fence and partial table never crash or swallow later fixes", () => {
  const partialFence = "1. Step\n   ```bash\n   echo streaming";
  const html1 = mdToHtml(partialFence);
  assert.ok(html1.includes("<ol><li><p>Step</p><div class=\"mdcode-w\">"));
  assert.ok(html1.includes("echo streaming"));

  const partialTable = "| a | b |\n|---";
  const html2 = mdToHtml(partialTable);
  assert.ok(html2.includes("<p>| a | b |<br>|---</p>"));

  const headerAndSep = "| a | b |\n|---|---|\n| 1";
  const html3 = mdToHtml(headerAndSep);
  assert.ok(html3.includes("<table><thead><tr><th>a</th><th>b</th></tr></thead><tbody><tr><td>1</td><td></td></tr></tbody></table>"));
});

test("inline formatting, links with balanced parens, autolinks, and XSS safety", () => {
  const s = inline("See **bold *em***, `mcp__clickstack__sql`, <https://example.com/a?x=1&y=2>, https://example.com/a_(b)., [wiki](https://en.wikipedia.org/wiki/Foo_(bar)), ![img](https://example.com/a.png), <script>alert(1)</script>");
  assert.ok(s.includes("<strong>bold <em>em</em></strong>"));
  assert.ok(s.includes("<code>mcp__clickstack__sql</code>"));
  assert.ok(s.includes('href="https://example.com/a?x=1&amp;y=2"'));
  assert.ok(s.includes('href="https://example.com/a_(b)"'));
  assert.ok(s.includes('href="https://en.wikipedia.org/wiki/Foo_(bar)"'));
  assert.ok(!s.includes("!<a"));
  assert.ok(s.includes("&lt;script&gt;alert(1)&lt;/script&gt;"));
  assert.ok(!s.includes("<script>"));
});

test("javascript: links are never emitted as clickable anchors or data-url", () => {
  const s = inline("[click](javascript:alert(1)) and [d](data:text/html,hi) and [v](vbscript:msgbox(1))");
  assert.ok(!s.includes("<a "));
  assert.ok(!s.includes("data-url"));
  assert.ok(s.includes('class="mdref"'));
});

test("subagent UUID and explicit session links render as safe clickable in-app links", () => {
  const uuid = "3ee13698-a4c5-42bb-b4b1-4accd7bf5057";
  const s1 = inline(`See [Node Accessibility App Check](${uuid}) for details.`);
  assert.ok(s1.includes(`<a class="md-subagent" data-subagent-id="${uuid}" href="#subagent:${uuid}">`), "expected md-subagent anchor");
  assert.ok(s1.includes("Node Accessibility App Check</a>"));
  assert.ok(!s1.includes('target="_blank"'), "subagent link must stay in-app");
  assert.ok(!s1.includes("data-url="), "subagent link must not emit external data-url");

  const s2 = inline(`Also [Check](cursor:${uuid}), [Host](cursor-agent:${uuid}), [Grok](grok:${uuid}), [Run](claude:abc_123), and [Fork](agent-afork001).`);
  assert.ok(s2.includes(`data-subagent-id="cursor:${uuid}"`));
  assert.ok(s2.includes(`data-subagent-id="cursor-agent:${uuid}"`));
  assert.ok(s2.includes(`data-subagent-id="grok:${uuid}"`));
  assert.ok(s2.includes('data-subagent-id="claude:abc_123"'));
  assert.ok(s2.includes('data-subagent-id="agent-afork001"'));

  // Relative paths, arbitrary schemes, and image syntax must not become subagent links.
  const s3 = inline(`[file](src/app.ts) [parent](../secret) ![img](${uuid})`);
  assert.ok(!s3.includes("md-subagent"));
  assert.ok(!s3.includes("<a "));

  // Code spans keep literal markdown text untouched.
  const s4 = inline(`\`[Node Accessibility App Check](${uuid})\``);
  assert.ok(!s4.includes("md-subagent"));
  assert.ok(s4.includes(`<code>[Node Accessibility App Check](${uuid})</code>`));
});

test("nested URL parentheses, linked inline code, and indented fence dedent", () => {
  const s = inline("[a](https://example.com/a(b(c))) and [`config.ts`](https://example.com)");
  assert.ok(s.includes('href="https://example.com/a(b(c))"'));
  assert.ok(s.includes("<code>config.ts</code></a>"));

  const py = mdToHtml("  ```python\n  print(1)\n  ```");
  assert.ok(py.includes('data-lang="python"><code>print(1)</code></pre>'));
});

test("unclosed list fence never swallows sibling item or later fence, and deep nesting stays bounded", () => {
  const md = "1. First\n   ```bash\n   echo 1\n2. Second\n```js\nconsole.log(2)\n```";
  const html = mdToHtml(md);
  assert.equal((html.match(/<div class="mdcode-w">/g) || []).length, 2);
  assert.ok(html.includes("<li>Second</li>"));
  assert.ok(html.includes('data-lang="js"><code>console.log(2)</code></pre>'));

  const deepQuote = `${"> ".repeat(60)}leaf`;
  const dqHtml = mdToHtml(deepQuote);
  assert.ok(dqHtml.includes("leaf"));

  const deepList = Array.from({ length: 60 }, (_, idx) => `${"  ".repeat(idx)}- item${idx}`).join("\n");
  assert.ok(mdToHtml(deepList).includes("item59"));
});

console.log(`all ${passed} markdown cases passed`);
