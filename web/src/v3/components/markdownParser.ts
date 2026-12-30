// Markdown to safe HTML: CommonMark blocks (fences, nested lists, blockquotes, headings, hr), GFM tables & tasks, inline formatting.

const esc = (s: string) =>
  s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;").replace(/'/g, "&#39;");

const BIDI = /[\u202A-\u202E\u2066-\u2069]/g;

const ESCAPABLE = /\\([\\`*_{}[\]()#+\-.!|>~<])/g;

function inlineEmph(s: string): string {
  return s
    .replace(/\*\*\*(?=\S)([\s\S]*?\S)\*\*\*(?!\*)/g, "<strong><em>$1</em></strong>")
    .replace(/(^|[^\w])___(?=\S)([\s\S]*?\S)___(?!\w)/g, "$1<strong><em>$2</em></strong>")
    .replace(/\*\*(?=\S)([\s\S]*?\S)\*\*(?!\*)/g, "<strong>$1</strong>")
    .replace(/(^|[^\w])__(?=\S)([\s\S]*?\S)__(?!\w)/g, "$1<strong>$2</strong>")
    .replace(/(^|[\s(["'>])\*(?=[^\s*])([^*\n]*?[^\s*])\*(?![\w*])/g, "$1<em>$2</em>")
    .replace(/(^|[\s(["'>])_(?=[^\s_])([^_\n]*?[^\s_])_(?!\w)/g, "$1<em>$2</em>")
    .replace(/~~(?=\S)([\s\S]*?\S)~~/g, "<del>$1</del>");
}

const UUID_TARGET = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const SESSION_TARGET = /^(?:cursor|cursor-agent|claude|codex|opencode|pi|grok):[A-Za-z0-9._-]+$/i;
const AGENT_TARGET = /^agent-[A-Za-z0-9._-]+$/i;

export function isSubagentTarget(u: string): boolean {
  return UUID_TARGET.test(u) || SESSION_TARGET.test(u) || AGENT_TARGET.test(u);
}

export function inline(raw: string): string {
  const codes: string[] = [];
  const escaped: string[] = [];
  let s = raw.replace(/[\u0000-\u0002]/g, "");
  s = s.replace(/(?<!`)(`+)([^`]|[^`][\s\S]*?[^`])\1(?!`)/g, (_m, _t, c: string) => {
    const body = c.length >= 2 && c.startsWith(" ") && c.endsWith(" ") && /[^ ]/.test(c) ? c.slice(1, -1) : c;
    codes.push(`<code>${esc(body)}</code>`);
    return `\u0000${codes.length - 1}\u0000`;
  });
  s = s.replace(ESCAPABLE, (_m, ch: string) => {
    escaped.push(esc(ch));
    return `\u0002${escaped.length - 1}\u0002`;
  });
  s = esc(s);
  const links: string[] = [];
  const keep = (h: string) => {
    links.push(h);
    return `\u0001${links.length - 1}\u0001`;
  };
  const anchor = (u: string, txt: string, isImg: boolean) => {
    const clean = txt.replace(BIDI, "\uFFFD");
    if (isImg) return `<a href="${u}" data-url="${u}" target="_blank" rel="noreferrer noopener">${inlineEmph(clean) || u}</a>`;
    const host = /^https?:\/\/([^/?#]+)/.exec(u)?.[1] || u;
    return `<a href="${u}" data-url="${u}" target="_blank" rel="noreferrer noopener">${inlineEmph(clean)}</a>${clean === u ? "" : `<span class="mdhost"> (${host})</span>`}`;
  };
  // Store target URL in data-url so WebKit does not render a dark native tooltip at window (0,0).
  s = replaceMdLinks(s, (isImg, txt, u) => {
    if (/^https?:\/\/\S/i.test(u)) return keep(anchor(u, txt, isImg));
    if (!isImg && isSubagentTarget(u)) {
      const clean = txt.replace(BIDI, "\uFFFD");
      return keep(
        `<a class="md-subagent" data-subagent-id="${u}" href="#subagent:${encodeURIComponent(u)}"><span class="md-subagent-ic" aria-hidden="true">↳</span>${inlineEmph(clean)}</a>`,
      );
    }
    if (/^(?:javascript|data|vbscript):/i.test(u)) return keep(`<span class="mdref">${inlineEmph(txt)}</span>`);
    return keep(`<span class="mdref" data-url="${u}">${inlineEmph(txt)}</span>`);
  });
  s = s.replace(/&lt;(https?:\/\/[^\s\u0000]+?)&gt;/g, (_m, u: string) =>
    keep(`<a href="${u}" data-url="${u}" target="_blank" rel="noreferrer noopener">${u}</a>`),
  );
  s = s.replace(/(^|[\s(>]|&quot;|&#39;|&lt;)(https?:\/\/[^\s<\u0000-\u0002]+)/g, (m, pre: string, rawUrl: string) => {
    let url = rawUrl;
    let trail = "";
    for (;;) {
      const ent = /(?:&gt;|&lt;|&quot;|&#39;)$/.exec(url);
      if (ent) {
        trail = ent[0] + trail;
        url = url.slice(0, -ent[0].length);
        continue;
      }
      const last = url[url.length - 1];
      if (!last || !".,;:!?)]}'\"".includes(last)) break;
      if (last === ")" && (url.match(/\(/g) || []).length >= (url.match(/\)/g) || []).length) break;
      trail = last + trail;
      url = url.slice(0, -1);
    }
    if (!/^https?:\/\/\S/.test(url)) return m;
    return pre + keep(`<a href="${url}" data-url="${url}" target="_blank" rel="noreferrer noopener">${url}</a>`) + trail;
  });
  s = inlineEmph(s);
  s = s.replace(/\u0001(\d+)\u0001/g, (_m, i: string) => links[Number(i)]);
  s = s.replace(/\u0002(\d+)\u0002/g, (_m, i: string) => escaped[Number(i)]);
  return s.replace(/\u0000(\d+)\u0000/g, (_m, i: string) => codes[Number(i)]);
}

function replaceMdLinks(s: string, render: (isImg: boolean, txt: string, u: string) => string): string {
  let out = "";
  let i = 0;
  while (i < s.length) {
    const isImg = s[i] === "!" && s[i + 1] === "[";
    if (s[i] !== "[" && !isImg) {
      out += s[i++];
      continue;
    }
    const textStart = isImg ? i + 2 : i + 1;
    let j = textStart;
    let bDepth = 1;
    while (j < s.length && j - textStart <= 2000 && bDepth > 0) {
      if (s[j] === "[") bDepth++;
      else if (s[j] === "]") bDepth--;
      if (bDepth === 0) break;
      j++;
    }
    if (bDepth === 0 && j > textStart && s[j + 1] === "(") {
      let k = j + 2;
      while (k < s.length && (s[k] === " " || s[k] === "\t")) k++;
      let u = "";
      if (s.startsWith("&lt;", k)) {
        const gt = s.indexOf("&gt;", k + 4);
        if (gt > k + 4) {
          const cand = s.slice(k + 4, gt);
          if (!/[\s\u0000-\u0002]/.test(cand)) {
            u = cand;
            k = gt + 4;
          }
        }
      } else {
        const uStart = k;
        let pDepth = 0;
        while (k < s.length && !/[\s\u0000-\u0002]/.test(s[k])) {
          if (s[k] === "(") pDepth++;
          else if (s[k] === ")") {
            if (pDepth === 0) break;
            pDepth--;
          }
          k++;
        }
        if (pDepth === 0 && k > uStart) u = s.slice(uStart, k);
      }
      if (u) {
        let end = k;
        while (end < s.length && (s[end] === " " || s[end] === "\t")) end++;
        if (end > k && (s.startsWith("&quot;", end) || s.startsWith("&#39;", end))) {
          const q = s.startsWith("&quot;", end) ? "&quot;" : "&#39;";
          const qEnd = s.indexOf(q, end + q.length);
          if (qEnd >= 0) {
            end = qEnd + q.length;
            while (end < s.length && (s[end] === " " || s[end] === "\t")) end++;
          }
        }
        if (s[end] === ")") {
          out += render(isImg, s.slice(textStart, j), u);
          i = end + 1;
          continue;
        }
      }
    }
    out += s[i++];
  }
  return out;
}

const MAX_DEPTH = 32;
const HR_RE = /^ {0,3}([-*_])(?:[ \t]*\1){2,}[ \t]*$/;
const HEAD_RE = /^ {0,3}(#{1,6})(?:[ \t]+(.*)|[ \t]*)$/;
const QUOTE_RE = /^ {0,3}>/;
const LIST_ITEM_RE = /^( {0,3})([-*+]|(\d{1,9})([.)]))(?:([ \t]+)(.*)|[ \t]*)$/;
const ANY_LIST_RE = /^([ \t]*)([-*+]|(\d{1,9})([.)]))(?:([ \t]+)(.*)|[ \t]*)$/;
const TASK_RE = /^\[([ xX])\](?:[ \t]+(.*)|[ \t]*)$/;

function expandCols(s: string): number {
  let col = 0;
  for (let i = 0; i < s.length; i++) {
    if (s[i] === "\t") col += 4 - (col % 4);
    else if (s[i] === " ") col++;
    else break;
  }
  return col;
}

function dedentCols(s: string, limit: number): string {
  let col = 0;
  let i = 0;
  while (i < s.length && col < limit) {
    if (s[i] === " ") {
      col++;
      i++;
    } else if (s[i] === "\t") {
      const next = col + (4 - (col % 4));
      if (next > limit) return " ".repeat(next - limit) + s.slice(i + 1);
      col = next;
      i++;
    } else break;
  }
  return s.slice(i);
}

interface FenceOpen {
  char: string;
  len: number;
  lang: string;
  lead: number;
}

function matchFenceOpen(line: string, maxLead = 3): FenceOpen | null {
  const lead = expandCols(line);
  if (lead > maxLead) return null;
  const trimmed = line.slice(line.search(/\S|$/));
  const m = /^(`{3,}|~{3,})(.*)$/.exec(trimmed);
  if (!m) return null;
  const char = m[1][0];
  const rest = m[2];
  if (char === "`" && rest.includes("`")) return null;
  const lang = rest.trim().split(/\s+/)[0] || "";
  return { char, len: m[1].length, lang, lead };
}

function isFenceClose(line: string, char: string, len: number, maxLead = 3): boolean {
  if (expandCols(line) > maxLead) return false;
  const t = line.trim();
  if (t.length < len) return false;
  for (let i = 0; i < t.length; i++) {
    if (t[i] !== char) return false;
  }
  return true;
}

function splitTableRow(line: string): string[] {
  const s = line.trim();
  if (s === "|") return [""];
  const cells: string[] = [];
  let cur = "";
  let i = s.startsWith("|") ? 1 : 0;
  while (i < s.length) {
    const ch = s[i];
    if (ch === "\\" && i + 1 < s.length && s[i + 1] === "|") {
      cur += "|";
      i += 2;
      continue;
    }
    if (ch === "\\" && i + 1 < s.length && s[i + 1] === "\\") {
      cur += "\\\\";
      i += 2;
      continue;
    }
    if (ch === "`") {
      let n = 1;
      while (i + n < s.length && s[i + n] === "`") n++;
      const tick = "`".repeat(n);
      let close = -1;
      let j = i + n;
      while (j <= s.length - n) {
        if (s.startsWith(tick, j) && (j === 0 || s[j - 1] !== "`") && (j + n === s.length || s[j + n] !== "`")) {
          close = j;
          break;
        }
        j++;
      }
      if (close >= 0) {
        cur += s.slice(i, close + n).replace(/\\\|/g, "|");
        i = close + n;
        continue;
      }
      cur += tick;
      i += n;
      continue;
    }
    if (ch === "|") {
      if (i === s.length - 1) break;
      cells.push(cur.trim());
      cur = "";
      i++;
      continue;
    }
    cur += ch;
    i++;
  }
  cells.push(cur.trim());
  return cells;
}

function parseTableSep(line: string, headLen: number): string[] | null {
  if (QUOTE_RE.test(line)) return null;
  if (!/^[ \t]*\|?[ \t]*:?-{1,}:?[ \t]*(?:\|[ \t]*:?-{1,}:?[ \t]*)*\|?[ \t]*$/.test(line)) return null;
  const cols = splitTableRow(line);
  if (cols.length !== headLen || headLen < 1) return null;
  if (headLen === 1 && !line.includes("|")) return null;
  const aligns: string[] = [];
  for (const c of cols) {
    if (!/^:?-{1,}:?$/.test(c)) return null;
    if (c.startsWith(":") && c.endsWith(":")) aligns.push("center");
    else if (c.endsWith(":")) aligns.push("right");
    else if (c.startsWith(":")) aligns.push("left");
    else aligns.push("");
  }
  return aligns;
}

const HL_MAX_LEN = 80_000;

const LANG_ALIASES: Record<string, string> = {
  js: "js", javascript: "js", mjs: "js", cjs: "js", ts: "js", typescript: "js", tsx: "js", jsx: "js",
  go: "go", golang: "go",
  rs: "rust", rust: "rust",
  py: "py", python: "py", py3: "py",
  swift: "swift",
  sh: "sh", bash: "sh", zsh: "sh", shell: "sh",
  json: "json", jsonc: "json",
  yaml: "yaml", yml: "yaml",
  css: "css", scss: "css",
  sql: "sql",
  html: "html", xml: "html", svg: "html",
};

interface TokRule {
  re: RegExp;
  cls: (m: RegExpExecArray) => string | null;
}

const KW_SETS: Record<string, Set<string>> = {
  js: new Set(["async","await","break","case","catch","class","const","continue","debugger","default","delete","do","else","enum","export","extends","false","finally","for","from","function","if","implements","import","in","instanceof","interface","let","new","null","of","private","protected","public","readonly","return","static","super","switch","this","throw","true","try","type","typeof","undefined","var","void","while","yield"]),
  go: new Set(["break","case","chan","const","continue","default","defer","else","fallthrough","false","for","func","go","goto","if","import","interface","iota","map","nil","package","range","return","select","struct","switch","true","type","var"]),
  rust: new Set(["as","async","await","break","const","continue","crate","dyn","else","enum","extern","false","fn","for","if","impl","in","let","loop","match","mod","move","mut","pub","ref","return","self","Self","static","struct","super","trait","true","type","unsafe","use","where","while"]),
  py: new Set(["and","as","assert","async","await","break","class","continue","def","del","elif","else","except","False","finally","for","from","global","if","import","in","is","lambda","None","nonlocal","not","or","pass","raise","return","True","try","while","with","yield"]),
  swift: new Set(["actor","as","async","await","break","case","catch","class","continue","default","defer","do","else","enum","extension","false","fileprivate","for","func","guard","if","import","in","init","inout","internal","is","let","nil","open","override","private","protocol","public","repeat","return","self","Self","static","struct","super","switch","throw","throws","true","try","typealias","var","where","while"]),
  sh: new Set(["case","do","done","elif","else","esac","exit","export","false","fi","for","function","if","in","local","readonly","return","set","shift","then","true","unset","until","while"]),
  sql: new Set(["all","alter","and","as","asc","between","by","case","create","delete","desc","distinct","drop","else","end","exists","false","foreign","from","group","having","in","index","inner","insert","into","is","join","key","left","like","limit","not","null","offset","on","or","order","outer","primary","references","right","select","set","table","then","true","union","update","values","when","where","with"]),
};

const TY_SETS: Record<string, Set<string>> = {
  js: new Set(["Array","Boolean","Date","Error","Map","Number","Object","Promise","Record","RegExp","Set","String","Symbol","Uint8Array","unknown","never","any","boolean","number","string","bigint"]),
  go: new Set(["any","bool","byte","comparable","complex64","complex128","error","float32","float64","int","int8","int16","int32","int64","rune","string","uint","uint8","uint16","uint32","uint64","uintptr"]),
  rust: new Set(["bool","char","f32","f64","i8","i16","i32","i64","i128","isize","str","u8","u16","u32","u64","u128","usize","Box","Option","Result","String","Vec"]),
  py: new Set(["bool","bytes","dict","float","frozenset","int","list","object","set","str","tuple","type"]),
  swift: new Set(["Any","AnyObject","Bool","Character","Double","Error","Float","Int","Never","Optional","Result","String","UInt","Void"]),
  sql: new Set(["bigint","bool","boolean","char","date","decimal","double","float","int","integer","json","jsonb","numeric","real","smallint","text","time","timestamp","uuid","varchar"]),
};

function scanTokens(code: string, re: RegExp, classify: (m: RegExpExecArray) => string | null): string {
  re.lastIndex = 0;
  let out = "";
  let pos = 0;
  let m: RegExpExecArray | null;
  while ((m = re.exec(code)) !== null) {
    if (m.index > pos) out += esc(code.slice(pos, m.index));
    const cls = classify(m);
    const raw = m[0];
    out += cls ? `<span class="${cls}">${esc(raw)}</span>` : esc(raw);
    pos = m.index + raw.length;
    if (raw.length === 0) re.lastIndex++;
  }
  if (pos < code.length) out += esc(code.slice(pos));
  return out;
}

const C_LIKE_RE = /(\/\/[^\n]*|\/\*[\s\S]*?\*\/)|("(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|`(?:\\.|[^`\\])*`)|\b(0x[0-9a-fA-F_]+|\d[\d_]*(?:\.[\d_]+)?(?:[eE][+-]?\d+)?)\b|\b([A-Za-z_]\w*)(?=\s*\()|\b([A-Za-z_]\w*)\b/g;
const PY_RE = /(#[^\n]*)|("""[\s\S]*?"""|'''[\s\S]*?'''|"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*')|\b(0x[0-9a-fA-F_]+|\d[\d_]*(?:\.[\d_]+)?(?:[eE][+-]?\d+)?)\b|\b([A-Za-z_]\w*)(?=\s*\()|\b([A-Za-z_]\w*)\b/g;
const SH_RE = /(#[^\n]*)|("(?:\\.|[^"\\])*"|'[^']*')|(\$\{[^}\n]+\}|\$[A-Za-z_]\w*)|\b(\d+(?:\.\d+)?)\b|\b([A-Za-z_][\w-]*)(?=\s*\()|\b([A-Za-z_]\w*)\b/g;
const JSON_RE = /(\/\/[^\n]*|\/\*[\s\S]*?\*\/)|("(?:\\.|[^"\\\n])*")(?=\s*:)|("(?:\\.|[^"\\\n])*")|\b(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)\b|\b(true|false|null)\b/g;
const YAML_RE = /(#[^\n]*)|("(?:\\.|[^"\\\n])*"|'[^'\n]*')|(^[\t -]*)([A-Za-z_][\w.-]*)(?=:)|\b(true|false|null|yes|no)\b|\b(\d+(?:\.\d+)?)\b/gm;
const CSS_RE = /(\/\*[\s\S]*?\*\/)|("(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*')|(@[A-Za-z-]+)|(#[0-9a-fA-F]{3,8}\b|\b\d+(?:\.\d+)?(?:px|em|rem|%|vh|vw|s|ms|deg|fr)?\b)|([A-Za-z-]+)(?=\s*:)|([A-Za-z_-][\w-]*)(?=\s*\()/g;
const SQL_RE = /(--[^\n]*|\/\*[\s\S]*?\*\/)|('(?:''|[^'])*'|"(?:\\.|[^"\\\n])*")|\b(\d+(?:\.\d+)?)\b|\b([A-Za-z_]\w*)(?=\s*\()|\b([A-Za-z_]\w*)\b/g;
const HTML_RE = /(<!--[\s\S]*?-->)|(<\/?[A-Za-z][\w:-]*)|("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')|\b([A-Za-z_:][\w:.-]*)(?=\s*=)/g;

const RULES: Record<string, TokRule> = {
  js: { re: C_LIKE_RE, cls: (m) => (m[1] ? "tok-cm" : m[2] ? "tok-str" : m[3] ? "tok-num" : m[4] ? (KW_SETS.js.has(m[4]) ? "tok-kw" : "tok-fn") : m[5] ? (KW_SETS.js.has(m[5]) ? "tok-kw" : TY_SETS.js.has(m[5]) || /^[A-Z][A-Za-z0-9_]*$/.test(m[5]) ? "tok-ty" : null) : null) },
  go: { re: C_LIKE_RE, cls: (m) => (m[1] ? "tok-cm" : m[2] ? "tok-str" : m[3] ? "tok-num" : m[4] ? (KW_SETS.go.has(m[4]) ? "tok-kw" : "tok-fn") : m[5] ? (KW_SETS.go.has(m[5]) ? "tok-kw" : TY_SETS.go.has(m[5]) || /^[A-Z][A-Za-z0-9_]*$/.test(m[5]) ? "tok-ty" : null) : null) },
  rust: { re: C_LIKE_RE, cls: (m) => (m[1] ? "tok-cm" : m[2] ? "tok-str" : m[3] ? "tok-num" : m[4] ? (KW_SETS.rust.has(m[4]) ? "tok-kw" : "tok-fn") : m[5] ? (KW_SETS.rust.has(m[5]) ? "tok-kw" : TY_SETS.rust.has(m[5]) || /^[A-Z][A-Za-z0-9_]*$/.test(m[5]) ? "tok-ty" : null) : null) },
  swift: { re: C_LIKE_RE, cls: (m) => (m[1] ? "tok-cm" : m[2] ? "tok-str" : m[3] ? "tok-num" : m[4] ? (KW_SETS.swift.has(m[4]) ? "tok-kw" : "tok-fn") : m[5] ? (KW_SETS.swift.has(m[5]) ? "tok-kw" : TY_SETS.swift.has(m[5]) || /^[A-Z][A-Za-z0-9_]*$/.test(m[5]) ? "tok-ty" : null) : null) },
  py: { re: PY_RE, cls: (m) => (m[1] ? "tok-cm" : m[2] ? "tok-str" : m[3] ? "tok-num" : m[4] ? (KW_SETS.py.has(m[4]) ? "tok-kw" : "tok-fn") : m[5] ? (KW_SETS.py.has(m[5]) ? "tok-kw" : TY_SETS.py.has(m[5]) || /^[A-Z][A-Za-z0-9_]*$/.test(m[5]) ? "tok-ty" : null) : null) },
  sh: { re: SH_RE, cls: (m) => (m[1] ? "tok-cm" : m[2] ? "tok-str" : m[3] ? "tok-ty" : m[4] ? "tok-num" : m[5] ? "tok-fn" : m[6] && KW_SETS.sh.has(m[6]) ? "tok-kw" : null) },
  json: { re: JSON_RE, cls: (m) => (m[1] ? "tok-cm" : m[2] ? "tok-kw" : m[3] ? "tok-str" : m[4] ? "tok-num" : m[5] ? "tok-kw" : null) },
  css: { re: CSS_RE, cls: (m) => (m[1] ? "tok-cm" : m[2] ? "tok-str" : m[3] ? "tok-kw" : m[4] ? "tok-num" : m[5] ? "tok-ty" : m[6] ? "tok-fn" : null) },
  sql: {
    re: SQL_RE,
    cls: (m) => {
      if (m[1]) return "tok-cm";
      if (m[2]) return "tok-str";
      if (m[3]) return "tok-num";
      if (m[4]) return KW_SETS.sql.has(m[4].toLowerCase()) ? "tok-kw" : "tok-fn";
      if (m[5]) {
        const lo = m[5].toLowerCase();
        return KW_SETS.sql.has(lo) ? "tok-kw" : TY_SETS.sql.has(lo) ? "tok-ty" : null;
      }
      return null;
    },
  },
  html: { re: HTML_RE, cls: (m) => (m[1] ? "tok-cm" : m[2] ? "tok-kw" : m[3] ? "tok-str" : m[4] ? "tok-ty" : null) },
};

/** Highlights common languages with semantic .tok-* classes; every character passes through esc(). */
export function highlightCode(code: string, lang: string): string {
  const fam = LANG_ALIASES[lang.trim().toLowerCase()];
  if (!fam || !code || code.length > HL_MAX_LEN) return esc(code);
  if (fam === "yaml") {
    YAML_RE.lastIndex = 0;
    let out = "";
    let pos = 0;
    let m: RegExpExecArray | null;
    while ((m = YAML_RE.exec(code)) !== null) {
      if (m.index > pos) out += esc(code.slice(pos, m.index));
      if (m[1]) out += `<span class="tok-cm">${esc(m[1])}</span>`;
      else if (m[2]) out += `<span class="tok-str">${esc(m[2])}</span>`;
      else if (m[4]) out += `${esc(m[3] || "")}<span class="tok-kw">${esc(m[4])}</span>`;
      else if (m[5]) out += `<span class="tok-kw">${esc(m[5])}</span>`;
      else if (m[6]) out += `<span class="tok-num">${esc(m[6])}</span>`;
      else out += esc(m[0]);
      pos = m.index + m[0].length;
      if (m[0].length === 0) YAML_RE.lastIndex++;
    }
    if (pos < code.length) out += esc(code.slice(pos));
    return out;
  }
  const rule = RULES[fam];
  return rule ? scanTokens(code, rule.re, rule.cls) : esc(code);
}

function renderCodeBlock(lang: string, body: string[], highlight = false): string {
  const nums = body.length ? Array.from({ length: body.length }, (_, idx) => String(idx + 1)).join("\n") : "";
  const gutter = nums ? `<div class="mdcode-ln" aria-hidden="true">${nums}</div>` : "";
  const shortAttr = body.length <= 15 ? ' data-short="1"' : "";
  const raw = body.join("\n");
  const codeHtml = highlight ? highlightCode(raw, lang) : esc(raw);
  return `<div class="mdcode-w"><div class="mdcode-h"><span class="mdlang">${esc(lang)}</span><button type="button" class="wcpy mdwrap" aria-pressed="false" title="Toggle line wrap">Wrap</button><button type="button" class="wcpy mdfill" title="Put this in the message box; it is not sent">Insert</button><button type="button" class="wcpy mdcpy" aria-label="Copy code" title="Copy code">Copy</button></div><div class="mdcode-b"${shortAttr}>${gutter}<pre class="mdcode"${lang ? ` data-lang="${esc(lang)}"` : ""}><code>${codeHtml}</code></pre></div></div>`;
}

function startsBlock(lines: string[], i: number): boolean {
  const l = lines[i];
  if (!l.trim()) return true;
  if (matchFenceOpen(l) || HR_RE.test(l) || HEAD_RE.test(l) || QUOTE_RE.test(l) || LIST_ITEM_RE.test(l)) return true;
  if (l.includes("|") && i + 1 < lines.length && parseTableSep(lines[i + 1], splitTableRow(l).length) !== null) return true;
  return false;
}

interface ParsedMarker {
  lead: number;
  ordered: boolean;
  delim: string;
  start: number;
  contentIndent: number;
  rest: string;
}

function parseMarker(line: string): ParsedMarker | null {
  const m = LIST_ITEM_RE.exec(line);
  if (!m) return null;
  const lead = m[1].length;
  const ordered = !!m[3];
  const delim = ordered ? m[4] : m[2];
  const start = ordered ? parseInt(m[3], 10) : 1;
  const sp = m[5] ? expandCols(m[5]) : 0;
  const rest = m[6] ?? "";
  const contentIndent = lead + m[2].length + (sp >= 1 && sp <= 4 && rest ? sp : 1);
  return { lead, ordered, delim, start, contentIndent, rest: sp > 4 && rest ? " ".repeat(sp - 1) + rest : rest };
}

function parseList(lines: string[], startIdx: number, depth: number, highlight = false): [string, number] {
  const first = parseMarker(lines[startIdx])!;
  const items: { lines: string[]; task: boolean | null }[] = [];
  let loose = false;
  let i = startIdx;

  while (i < lines.length) {
    if (HR_RE.test(lines[i])) break;
    const mk = parseMarker(lines[i]);
    if (!mk || mk.ordered !== first.ordered || mk.delim !== first.delim) break;

    let itemLines: string[] = [];
    let task: boolean | null = null;
    let firstRest = mk.rest;
    if (!mk.ordered) {
      const tm = TASK_RE.exec(firstRest);
      if (tm) {
        task = tm[1] === "x" || tm[1] === "X";
        firstRest = tm[2] ?? "";
      }
    }
    if (firstRest || task !== null) itemLines.push(firstRest);

    const minChildIndent = Math.min(mk.contentIndent, mk.lead + 2);
    let effectiveIndent = mk.contentIndent;
    let fence: FenceOpen | null = firstRest ? matchFenceOpen(firstRest, 3) : null;
    let endedOnPara = !fence && !!firstRest && !HEAD_RE.test(firstRest) && !HR_RE.test(firstRest) && !QUOTE_RE.test(firstRest) && !ANY_LIST_RE.test(firstRest);

    let j = i + 1;
    let hadBlank = false;
    while (j < lines.length) {
      const raw = lines[j];
      if (!raw.trim()) {
        let k = j + 1;
        while (k < lines.length && !lines[k].trim()) k++;
        if (k >= lines.length) break;
        const nls = expandCols(lines[k]);
        if (fence) {
          if (nls >= minChildIndent) {
            while (j < k) {
              itemLines.push("");
              j++;
            }
            continue;
          }
          break;
        }
        if (nls >= minChildIndent) {
          hadBlank = true;
          loose = true;
          itemLines.push("");
          j = k;
          endedOnPara = false;
          continue;
        }
        const nextMk = !HR_RE.test(lines[k]) ? parseMarker(lines[k]) : null;
        if (nextMk && nextMk.ordered === first.ordered && nextMk.delim === first.delim) {
          loose = true;
          j = k;
        }
        break;
      }

      const ls = expandCols(raw);
      if (fence) {
        if (isFenceClose(raw, fence.char, fence.len, ls >= minChildIndent ? mk.contentIndent + 3 : 3)) {
          itemLines.push(dedentCols(raw, Math.min(ls, effectiveIndent)));
          fence = null;
          endedOnPara = false;
          j++;
          continue;
        }
        if (ls >= minChildIndent) {
          itemLines.push(dedentCols(raw, Math.min(ls, effectiveIndent)));
          j++;
          continue;
        }
        break;
      }

      if (ls >= minChildIndent) {
        if (ls < effectiveIndent) effectiveIndent = ls;
        const child = dedentCols(raw, effectiveIndent);
        itemLines.push(child);
        const fOpen = matchFenceOpen(child, 99);
        if (fOpen) {
          fence = fOpen;
          endedOnPara = false;
        } else {
          endedOnPara = !child.includes("|") && !HEAD_RE.test(child) && !HR_RE.test(child) && !QUOTE_RE.test(child) && !ANY_LIST_RE.test(child);
        }
        hadBlank = false;
        j++;
        continue;
      }

      if (!hadBlank && endedOnPara && !startsBlock(lines, j)) {
        itemLines.push(raw.trim());
        j++;
        continue;
      }
      break;
    }

    items.push({ lines: itemLines, task });
    i = j;
  }

  const rendered = items.map(({ lines: il, task }) => {
    let body = il.length ? renderBlocks(il, depth + 1, highlight) : "";
    if (!loose) {
      const m = /^<p>((?:(?!<\/p>)[\s\S])*?)<\/p>(<(?:ul|ol)[\s>][\s\S]*)?$/.exec(body);
      if (m) body = m[1] + (m[2] || "");
    }
    if (task !== null) {
      const box = `<span class="mdchk${task ? " on" : ""}" aria-hidden="true">${task ? "✓" : ""}</span>`;
      return `<li class="mdtask">${box}<div class="mdtask-b">${body}</div></li>`;
    }
    return `<li>${body}</li>`;
  });

  const tag = first.ordered ? "ol" : "ul";
  const attrs = first.ordered && first.start !== 1 ? ` start="${first.start}"` : "";
  return [`<${tag}${attrs}>${rendered.join("")}</${tag}>`, i];
}

function renderBlocks(lines: string[], depth = 0, highlight = false): string {
  const out: string[] = [];
  let para: string[] = [];
  const flush = () => {
    if (para.length) out.push(`<p>${para.map(inline).join("<br>")}</p>`);
    para = [];
  };
  let i = 0;
  while (i < lines.length) {
    const l = lines[i];
    const fence = matchFenceOpen(l);
    if (fence) {
      flush();
      const body: string[] = [];
      i++;
      while (i < lines.length && !isFenceClose(lines[i], fence.char, fence.len)) {
        const line = lines[i++];
        body.push(fence.lead ? dedentCols(line, fence.lead) : line);
      }
      if (i < lines.length) i++;
      out.push(renderCodeBlock(fence.lang, body, highlight));
      continue;
    }
    if (!l.trim()) {
      flush();
      i++;
      continue;
    }
    if (HR_RE.test(l)) {
      flush();
      out.push("<hr>");
      i++;
      continue;
    }
    const h = HEAD_RE.exec(l);
    if (h) {
      flush();
      const lvl = h[1].length;
      const n = Math.min(lvl + 2, 6);
      const title = (h[2] ?? "").replace(/(?:^|[ \t]+)#+[ \t]*$/, "").trim();
      out.push(`<h${n} class="mdh mdh-${lvl}">${inline(title)}</h${n}>`);
      i++;
      continue;
    }
    if (depth < MAX_DEPTH && QUOTE_RE.test(l)) {
      flush();
      const q: string[] = [];
      while (i < lines.length && QUOTE_RE.test(lines[i])) q.push(lines[i++].replace(/^ {0,3}> ?/, ""));
      out.push(`<blockquote>${renderBlocks(q, depth + 1, highlight)}</blockquote>`);
      continue;
    }
    if (depth < MAX_DEPTH && LIST_ITEM_RE.test(l)) {
      flush();
      const [html, n] = parseList(lines, i, depth, highlight);
      out.push(html);
      i = n;
      continue;
    }
    if (l.includes("|") && i + 1 < lines.length) {
      const head = splitTableRow(l);
      const align = parseTableSep(lines[i + 1], head.length);
      if (align) {
        flush();
        i += 2;
        const rows: string[][] = [];
        while (i < lines.length) {
          const rl = lines[i];
          if (!rl.trim() || !rl.includes("|")) break;
          if (matchFenceOpen(rl) || HR_RE.test(rl) || HEAD_RE.test(rl) || QUOTE_RE.test(rl)) break;
          if (!rl.trimStart().startsWith("|") && LIST_ITEM_RE.test(rl)) break;
          rows.push(splitTableRow(rl));
          i++;
        }
        const td = (c: string, j: number, tag: string) => `<${tag}${align[j] ? ` style="text-align:${align[j]}"` : ""}>${inline(c)}</${tag}>`;
        out.push(
          `<div class="mdtable"><table><thead><tr>${head.map((c, j) => td(c, j, "th")).join("")}</tr></thead><tbody>${rows
            .map((r) => `<tr>${head.map((_, j) => td(r[j] || "", j, "td")).join("")}</tr>`)
            .join("")}</tbody></table></div>`,
        );
        continue;
      }
    }
    para.push(l.trim());
    i++;
  }
  flush();
  return out.join("");
}

/** Markdown to safe HTML: headings, paragraphs, emphasis, code, fenced code, nested lists, blockquotes, GFM tables, http(s) links. */
export function mdToHtml(src: string, opts?: { highlight?: boolean }): string {
  if (!src) return "";
  return renderBlocks(src.replace(/\r\n?/g, "\n").split("\n"), 0, !!opts?.highlight);
}
