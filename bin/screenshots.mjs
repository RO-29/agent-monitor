// Captures the web app with its sample data (?mock=1) in headless Chrome, for the site and README.
// Usage: node bin/screenshots.mjs <base url> <out dir>. bin/screenshots.sh runs it on the build Mac.
import { spawn } from "node:child_process";
import { mkdirSync, writeFileSync } from "node:fs";

const [base = "http://127.0.0.1:5199", out = "/tmp/am-shots"] = process.argv.slice(2);
const CHROME = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
// In-page click on the first element of a selector whose text contains the given text.
function pick(sel, text) {
  return `(() => { const e = [...document.querySelectorAll(${JSON.stringify(sel)})].find((x) => x.textContent.includes(${JSON.stringify(text)})); if (e) e.click(); })()`;
}
// New thread page: runs the steps in the page. chip("Model") opens a run-settings menu, opt("Codex") picks a menu row.
function nt(...steps) {
  const h = `const w = (ms) => new Promise((r) => setTimeout(r, ms)); const q = (s, t) => [...document.querySelectorAll(s)].find((x) => !t || x.textContent.includes(t)); const click = async (s, t) => { q(s, t)?.click(); await w(300); }; const chip = (l) => click('button.nt-chip[aria-label="' + l + '"]'); const opt = (t) => click(".nt-opt", t); const type = async (s, v, i = 0) => { const e = document.querySelectorAll(s)[i]; Object.getOwnPropertyDescriptor(Object.getPrototypeOf(e), "value").set.call(e, v); e.dispatchEvent(new Event("input", { bubbles: true })); await w(250); }; const prompt = (v) => type(".nt-comp textarea", v);`;
  return `(async () => { ${h} ${steps.join("; ")}; })()`;
}
const TASK = "prompt('Fix the flaky login redirect test and add a regression test.')";
function openGroups(sel) {
  return `(async () => { const w = (ms) => new Promise((r) => setTimeout(r, ms)); await w(800); if (!document.querySelector(${JSON.stringify(sel)})) for (const h of [...document.querySelectorAll("button, [role=button], .wgrp, .wgrp *")].filter((x) => /^Done\\s*\\d+$/.test(x.textContent.trim()))) { h.click(); await w(400); break; } for (let i = 0; i < 20 && !document.querySelector(${JSON.stringify(sel)}); i++) await w(250); const el = document.querySelector(${JSON.stringify(sel)}); if (el) el.scrollIntoView({ block: "center" }); else for (const l of document.querySelectorAll("[role=listbox], .wlist-body, .wlist")) l.scrollTop = l.scrollHeight; })()`;
}
function show(sel, n, pre = 0) {
  return `(async () => { await new Promise((r) => setTimeout(r, ${pre})); for (let i = 0; i < 40 && document.querySelectorAll(${JSON.stringify(sel)}).length <= ${n}; i++) await new Promise((r) => setTimeout(r, 250)); document.querySelectorAll(${JSON.stringify(sel)})[${n}]?.scrollIntoView({ block: "start" }); })()`;
}
// Like show(), then scrolls every scrollable ancestor so the element sits at the top (phone layout).
function showUp(sel) {
  return `(async () => { for (let i = 0; i < 40 && !document.querySelector(${JSON.stringify(sel)}); i++) await new Promise((r) => setTimeout(r, 250)); await new Promise((r) => setTimeout(r, 1200)); const el = document.querySelector(${JSON.stringify(sel)}); if (!el) return; el.scrollIntoView({ block: "start" }); for (let p = el.parentElement; p; p = p.parentElement) { if (p.scrollHeight > p.clientHeight + 4 && /auto|scroll/.test(getComputedStyle(p).overflowY)) p.scrollTop += el.getBoundingClientRect().top - p.getBoundingClientRect().top - 8; } })()`;
}
// Opens the row whose text matches, then scrolls it to the top.
function openUp(text) {
  return `(async () => { for (let i = 0; i < 40 && ![...document.querySelectorAll(".uv-hd")].some((x) => x.textContent.includes(${JSON.stringify(text)})); i++) await new Promise((r) => setTimeout(r, 250)); const b = [...document.querySelectorAll(".uv-hd")].find((x) => x.textContent.includes(${JSON.stringify(text)})); if (b && b.getAttribute("aria-expanded") !== "true") b.click(); await new Promise((r) => setTimeout(r, 400)); await new Promise((r) => setTimeout(r, 1200)); const el = document.querySelector(".uv-item.open"); if (!el) return; el.scrollIntoView({ block: "start" }); for (let p = el.parentElement; p; p = p.parentElement) { if (p.scrollHeight > p.clientHeight + 4 && /auto|scroll/.test(getComputedStyle(p).overflowY)) p.scrollTop += el.getBoundingClientRect().top - p.getBoundingClientRect().top - 8; } })()`;
}
const ONLY = process.env.SHOT_ONLY ? new RegExp(process.env.SHOT_ONLY) : null;
const SHOTS = [
  { name: "workspace", path: "/w/cmt" },
  { name: "approval", path: "/w/tok" },
  { name: "error", path: "/w/bad" },
  { name: "tasks", path: "/tasks" },
  { name: "split", path: "/w/cmt?beside=bad" },
  { name: "mcp", path: "/settings/mcp" },
  { name: "mcp-403", path: "/settings/mcp?mcp=403" },
  { name: "mcp-view", path: "/settings/mcp?mcp=view", act: pick("button", "Sign in") },
  { name: "usage-a", path: "/settings/limits", act: showUp(".uv") },
  { name: "usage-b", path: "/settings/limits", act: openUp("Max 5x") },
  { name: "usage-c", path: "/settings/limits", act: openUp("Pro") },
  { name: "limits-top", path: "/settings/limits" },
  { name: "limits-budgets", path: "/settings/limits", act: showUp("#lm-budgets") },
  { name: "limits-budgets-empty", path: "/settings/limits?bdg=empty", act: showUp("#lm-budgets") },
  { name: "limits-budget-form", path: "/settings/limits", act: `(async()=>{const w=(m)=>new Promise((r)=>setTimeout(r,m));await w(1200);[...document.querySelectorAll("button")].find((x)=>x.textContent.trim()==="Add budget")?.click();await w(300);const e=document.querySelector("#lm-budgets");let n=e;while(n&&n.scrollHeight<=n.clientHeight+1)n=n.parentElement;e?.scrollIntoView({block:"start"})})()` },
  { name: "limits-rates", path: "/settings/limits", act: showUp("#lm-rates") },
  { name: "tpl-list", path: "/settings/automations", act: show(".tp", 0, 600) },
  { name: "tpl-edit", path: "/settings/automations", act: `(async()=>{const w=(m)=>new Promise((r)=>setTimeout(r,m));await w(1500);[...document.querySelectorAll(".tp-item")].find((x)=>x.textContent.includes("Dependency check"))?.click();await w(500)})()` },
  { name: "tpl-builtin", path: "/settings/automations", act: `(async()=>{const w=(m)=>new Promise((r)=>setTimeout(r,m));await w(1500);[...document.querySelectorAll(".tp-item")].find((x)=>x.textContent.includes("Fix and review"))?.click();await w(500)})()` },
  { name: "tpl-new", path: "/settings/automations", act: `(async()=>{const w=(m)=>new Promise((r)=>setTimeout(r,m));await w(1500);[...document.querySelectorAll("button")].find((x)=>x.textContent.trim()==="New template")?.click();await w(500)})()` },
  { name: "new-disabled", path: "/w/new", act: nt("await prompt('')") },
  { name: "new-claude", path: "/w/new", act: nt("await chip('Agent')", "await opt('Claude Code')", TASK) },
  { name: "new-claude-model", path: "/w/new", act: nt("await chip('Agent')", "await opt('Claude Code')", TASK, "await chip('Model')") },
  { name: "new-claude-login", path: "/w/new", act: nt("await chip('Agent')", "await opt('Claude Code')", TASK, "await chip('Login')") },
  { name: "new-claude-mode", path: "/w/new", act: nt("await chip('Agent')", "await opt('Claude Code')", TASK, "await chip('Mode')") },
  { name: "new-codex", path: "/w/new", act: nt(TASK) },
  { name: "new-codex-where", path: "/w/new", act: nt(TASK, "await chip('Where it runs')", "await opt('Headless')") },
  { name: "new-cursor", path: "/w/new", act: nt("await chip('Agent')", "await opt('Cursor Agent')", TASK) },
  { name: "new-opencode", path: "/w/new", act: nt("await chip('Agent')", "await opt('OpenCode')", TASK, "await chip('Model')") },
  { name: "new-folder", path: "/w/new", act: nt("await chip('Folder')") },
  { name: "new-agents", path: "/w/new", act: nt("await chip('Agent')") },
  { name: "new-advanced", path: "/w/new", act: nt(TASK, "await click('button.nt-adv-h')", "await click('button', 'Add subagent')", "await type('.nt-adv input[aria-label=Title]', 'Tests for the token flow')", "await type('.nt-adv textarea[aria-label=Prompt]', 'Write unit tests for the device token refresh.')", "q('.nt-adv')?.scrollIntoView({ block: 'center' })") },
  { name: "threads", path: "/w" },
  { name: "threads-all", path: "/w?sbdemo=1" },
  { name: "threads-end", path: "/w?sbdemo=1", act: `(async()=>{await new Promise(r=>setTimeout(r,500));document.querySelector(".offline-bar")?.remove();const l=document.querySelector(".sb-list");if(l)l.scrollTop=l.scrollHeight})()` },
  { name: "workspace-all", path: "/w/cmt?sbdemo=1" },
  { name: "threads-gone", path: "/w", act: openGroups(".wth-w.wnotr") },
  { name: "chat-gone", path: "/w/claude%3Ashot-gone-1a2b" },
  { name: "chat-err", path: "/w/claude%3Ashot-err-7a8b", act: show(".werr", 0, 4500) },
  { name: "chat-login", path: "/w/claude%3Ashot-login-5e6f" },
];
const SIZES = [
  { tag: "desktop", width: 1440, height: 900, mobile: false },
  { tag: "phone", width: 390, height: 844, mobile: true },
];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

mkdirSync(out, { recursive: true });
const port = Number(process.env.AM_CDP_PORT || 9334);
const chrome = spawn(CHROME, ["--headless=new", "--disable-gpu", `--remote-debugging-port=${port}`, `--user-data-dir=/tmp/am-shots-profile-${Date.now()}`, "about:blank"], { stdio: "ignore" });
let tabs = [];
for (let i = 0; i < 50 && !tabs.length; i++) {
  try {
    tabs = (await (await fetch(`http://127.0.0.1:${port}/json`)).json()).filter((t) => t.type === "page");
  } catch {}
  await sleep(200);
}
const ws = new WebSocket(tabs[0].webSocketDebuggerUrl);
await new Promise((r) => (ws.onopen = r));
let seq = 0;
const wait = new Map();
ws.onmessage = (m) => {
  const d = JSON.parse(m.data);
  if (d.id && wait.has(d.id)) wait.get(d.id)(d.result), wait.delete(d.id);
};
const send = (method, params = {}) => new Promise((r) => { const i = ++seq; wait.set(i, r); ws.send(JSON.stringify({ id: i, method, params })); });

let n = 0;
try {
  await send("Page.navigate", { url: `${base}/w?mock=1` });
  await sleep(8000); // warm up: the first load compiles every module
  for (const theme of ["dark", "light"]) {
    for (const size of SIZES) {
      await send("Emulation.setDeviceMetricsOverride", { width: size.width, height: size.height, deviceScaleFactor: 2, mobile: size.mobile });
      for (const s of SHOTS) {
        if (ONLY && !ONLY.test(s.name)) continue;
        await send("Page.navigate", { url: `${base}${s.path}${s.path.includes("?") ? "&" : "?"}mock=1&theme=${theme}` });
        await sleep(2500); // the sample data loads as a separate chunk
        if (s.act) {
          await send("Runtime.evaluate", { expression: s.act, awaitPromise: true });
          await sleep(800);
        }
        const shot = await send("Page.captureScreenshot", { format: "png" });
        const file = `${out}/${s.name}-${size.tag}-${theme}.png`;
        writeFileSync(file, Buffer.from(shot.data, "base64"));
        n++;
      }
    }
  }
} finally {
  ws.close();
  chrome.kill();
}
console.log(`${n} screenshots in ${out}`);
