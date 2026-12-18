import { createContext, useState } from "react";
import { api } from "../../api/client";
import type { PermissionRequest, Session } from "../../api/types";
import { showToast } from "../../app/toast";
import { projectName, shortCwd } from "../../lib/format";
import { dropPerm } from "../../lib/ws";
import { ApiError, v3 } from "../api/client";
import { claudeDeskApi } from "../api/claudeDesk";
import { cursorApi } from "../api/cursor";
import { dropNeedsYou, refreshNeedsYou, useNeedsYou, type NeedsYouItem } from "../api/needsYou";
import { isWave5ApprovalId, resolveWave5Approval } from "../api/wave5";
import type { Approval, DecideBody } from "../api/types";
import { agentName, applyDecision, loadApprovals, useV3 } from "../live";
import { confirmKey } from "../keys";
import { AgentIcon } from "./AgentIcon";
import { sentToTerminal } from "./TermShown";

export type Line = { k: "a" | "r" | "h" | "c"; t: string };
const str = (v: unknown) => (typeof v === "string" ? v : v == null ? "" : Array.isArray(v) ? v.join(" ") : JSON.stringify(v, null, 2));

const LCS_MAX_CELLS = 250_000;

/** Compact LCS line diff with context lines around each changed hunk. */
function lcsDiff(oldText: string, newText: string, context = 3): Line[] {
  if (oldText === newText) return [{ k: "h", t: "  (no text changes)" }];
  const a = oldText === "" ? [] : oldText.split("\n");
  const b = newText === "" ? [] : newText.split("\n");
  let pre = 0;
  while (pre < a.length && pre < b.length && a[pre] === b[pre]) pre++;
  let suf = 0;
  while (suf < a.length - pre && suf < b.length - pre && a[a.length - 1 - suf] === b[b.length - 1 - suf]) suf++;

  const aMid = a.slice(pre, a.length - suf);
  const bMid = b.slice(pre, b.length - suf);
  const ops: Line[] = [];
  for (let i = 0; i < pre; i++) ops.push({ k: "c", t: "  " + a[i] });

  if (aMid.length === 0) {
    for (const t of bMid) ops.push({ k: "a", t: "+ " + t });
  } else if (bMid.length === 0) {
    for (const t of aMid) ops.push({ k: "r", t: "- " + t });
  } else if (aMid.length * bMid.length <= LCS_MAX_CELLS) {
    const m = aMid.length;
    const n = bMid.length;
    const w = n + 1;
    const dp = new Uint32Array((m + 1) * w);
    for (let i = m - 1; i >= 0; i--) {
      const row = i * w;
      const next = (i + 1) * w;
      for (let j = n - 1; j >= 0; j--) {
        dp[row + j] = aMid[i] === bMid[j] ? dp[next + j + 1] + 1 : Math.max(dp[next + j], dp[row + j + 1]);
      }
    }
    let i = 0;
    let j = 0;
    while (i < m && j < n) {
      if (aMid[i] === bMid[j]) {
        ops.push({ k: "c", t: "  " + aMid[i] });
        i++;
        j++;
      } else if (dp[(i + 1) * w + j] >= dp[i * w + j + 1]) {
        ops.push({ k: "r", t: "- " + aMid[i] });
        i++;
      } else {
        ops.push({ k: "a", t: "+ " + bMid[j] });
        j++;
      }
    }
    while (i < m) ops.push({ k: "r", t: "- " + aMid[i++] });
    while (j < n) ops.push({ k: "a", t: "+ " + bMid[j++] });
  } else {
    for (const t of aMid) ops.push({ k: "r", t: "- " + t });
    for (const t of bMid) ops.push({ k: "a", t: "+ " + t });
  }

  for (let i = a.length - suf; i < a.length; i++) ops.push({ k: "c", t: "  " + a[i] });

  // Keep only changed lines and `context` lines around them.
  const keep = new Uint8Array(ops.length);
  for (let i = 0; i < ops.length; i++) {
    if (ops[i].k === "a" || ops[i].k === "r") {
      const lo = Math.max(0, i - context);
      const hi = Math.min(ops.length - 1, i + context);
      for (let k = lo; k <= hi; k++) keep[k] = 1;
    }
  }
  const out: Line[] = [];
  let skip = 0;
  for (let i = 0; i < ops.length; i++) {
    if (keep[i]) {
      if (skip > 0) {
        out.push({ k: "h", t: `… ${skip} unchanged ${skip === 1 ? "line" : "lines"}` });
        skip = 0;
      }
      out.push(ops[i]);
    } else {
      skip++;
    }
  }
  if (skip > 0) out.push({ k: "h", t: `… ${skip} unchanged ${skip === 1 ? "line" : "lines"}` });
  return out;
}

/** Diff lines for Edit, MultiEdit, Write, NotebookEdit and apply_patch inputs; null when not a file change. */
export function diffLines(tool: string, input: Record<string, unknown>, max = 200): Line[] | null {
  const cap = (ls: Line[]) => (ls.length > max ? [...ls.slice(0, max), { k: "h" as const, t: `… ${ls.length - max} more lines` }] : ls);
  const fp = str(input.file_path || input.notebook_path || input.path);
  if ((tool === "Edit" || tool === "StrReplace") && (input.old_string !== undefined || input.new_string !== undefined)) {
    return cap([{ k: "h", t: `@@ ${shortCwd(fp)}` }, ...lcsDiff(str(input.old_string), str(input.new_string), 3)]);
  }
  if (tool === "MultiEdit" && Array.isArray(input.edits)) {
    const out: Line[] = [{ k: "h", t: `@@ ${shortCwd(fp)}` }];
    (input.edits as Record<string, unknown>[]).forEach((e, idx) => {
      if (idx > 0) out.push({ k: "h", t: `@@ edit ${idx + 1}` });
      out.push(...lcsDiff(str(e.old_string), str(e.new_string), 3));
    });
    return cap(out);
  }
  if (tool === "NotebookEdit" && input.new_source !== undefined) {
    if (input.old_string !== undefined) {
      return cap([{ k: "h", t: `@@ ${shortCwd(fp)}` }, ...lcsDiff(str(input.old_string), str(input.new_source), 3)]);
    }
    return cap([{ k: "h", t: `@@ ${shortCwd(fp)}` }, ...str(input.new_source).split("\n").map((t) => ({ k: "a" as const, t: "+ " + t }))]);
  }
  if (tool === "Write" && input.content !== undefined) {
    return cap([{ k: "h", t: `@@ new content · ${shortCwd(fp)}` }, ...str(input.content).split("\n").map((t) => ({ k: "a" as const, t: "+ " + t }))]);
  }
  if ((tool === "Edit" || tool === "Write" || tool === "StrReplace") && typeof input.diff_string === "string" && input.diff_string.trim()) {
    return cap([
      { k: "h", t: `@@ ${shortCwd(fp)}` },
      ...input.diff_string.split("\n").map((t): Line => {
        if (/^(\*\*\*|@@)/.test(t)) return { k: "h", t };
        if (t.startsWith("+") && !t.startsWith("+++")) return { k: "a", t };
        if (t.startsWith("-") && !t.startsWith("---")) return { k: "r", t };
        return { k: "c", t };
      }),
    ]);
  }
  if (tool === "Delete" && fp) {
    return [{ k: "h", t: `@@ delete · ${shortCwd(fp)}` }, { k: "r", t: `- ${fp}` }];
  }
  const patch = tool === "apply_patch" || tool === "ApplyPatch" ? str(input.patch || input.input || input.command) : "";
  if (patch) {
    return cap(
      patch.split("\n").map((t): Line => {
        if (/^(\*\*\*|@@)/.test(t)) return { k: "h", t };
        if (t.startsWith("+")) return { k: "a", t };
        if (t.startsWith("-")) return { k: "r", t };
        return { k: "c", t };
      }),
    );
  }
  return null;
}
export function DiffView({ lines }: { lines: Line[] }) {
  return (
    <div className="diff">
      {lines.map((l, i) => (
        <div key={i} className={l.k === "c" ? "" : l.k}>
          {l.t || " "}
        </div>
      ))}
    </div>
  );
}

/** The daemon decides: alwaysOk is false for high risk and for chained or piped shell commands. */
export function canAlways(a: Approval): boolean {
  return a.kind === "permission" && (a.alwaysOk ?? a.risk !== "high");
}

/** Approval ids whose command is being edited in a card; shortcuts must not approve the original. */

/** High risk and plans need a second press of the same key; the first press only explains. */
export function needsSecond(a: Approval, key: string): boolean {
  if (a.risk !== "high" && a.kind !== "plan") return false;
  if (confirmKey(a.id, key)) return false;
  showToast(a.kind === "plan" ? "Approve this plan?" : "High-risk request", `Press ${key} again within 4 seconds to ${a.kind === "plan" ? "approve the plan" : "allow it"}, or use the button.`);
  return true;
}

// A key press within this window of the last one is ignored, so a double tap never answers the next request.
const QUICK_SETTLE_MS = 600;
let lastQuick = 0;
const quickBusy = new Set<string>();

/** Keyboard path: allow or always-allow without the card. Questions need the card. */
export async function quickDecide(a: Approval, how: "allow" | "always") {
  const now = Date.now();
  if (now - lastQuick < QUICK_SETTLE_MS || quickBusy.has(a.id)) return;
  lastQuick = now;
  if (sentToTerminal(a)) return showToast("Sent to the terminal", "Waiting for the terminal to confirm.");
  if (a.kind === "question") return showToast("Pick an answer", "Questions need an option or a typed answer.");
  if (how === "always" && !canAlways(a)) return showToast("No always here", "High-risk, chained or piped commands, questions and plans are answered once.");
  const b: DecideBody = a.kind === "plan" ? { behavior: "allow", updatedInput: a.agent === "claude" ? a.input : undefined } : { behavior: "allow", always: how === "always" || undefined };
  quickBusy.add(a.id);
  try {
    if (isWave5ApprovalId(a.id)) {
      const res = await resolveWave5Approval(a.id, b);
      dropNeedsYou(a.id);
      void refreshNeedsYou();
      if (res === "elsewhere") showToast("Already answered", "Another surface or the terminal answered first.");
      else applyDecision({ ...a, state: "allowed" });
    } else {
      const r = await v3.decide(a.id, b);
      applyDecision(r && r.id ? r : { ...a, state: "allowed" });
    }
  } catch (e) {
    if (e instanceof ApiError && e.status === 409) showToast("Already answered", "Another surface or the terminal answered first.");
    else showToast("Decision failed", (e as Error).message, { kind: "alert" });
    void loadApprovals();
  } finally {
    quickBusy.delete(a.id);
  }
}

/** "Allow these N": pending requests that one Always rule would cover; the list shows before anything is sent. */
export function AllowGroup({ a }: { a: Approval }) {
  const { approvals } = useV3();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  if (!a.group || a.state !== "pending") return null;
  const same = [...approvals.values()].filter((x) => x.group === a.group && x.state === "pending" && x.risk !== "high" && !sentToTerminal(x));
  if (same.length < 2) return null;
  const all = async () => {
    setBusy(true);
    let failed = 0;
    for (const x of same) {
      try {
        if (isWave5ApprovalId(x.id)) {
          const res = await resolveWave5Approval(x.id, { behavior: "allow" });
          dropNeedsYou(x.id);
          if (res === "elsewhere") failed++;
          else applyDecision({ ...x, state: "allowed" });
        } else {
          const r = await v3.decide(x.id, { behavior: "allow" });
          applyDecision(r && r.id ? r : { ...x, state: "allowed" });
        }
      } catch {
        failed++;
      }
    }
    if (same.some((x) => isWave5ApprovalId(x.id))) void refreshNeedsYou();
    setBusy(false);
    setOpen(false);
    if (failed) showToast(`${same.length - failed} allowed, ${failed} not`, "Another surface may have answered first.", { kind: "alert" });
    else showToast(`Allowed ${same.length} requests`, a.groupPattern || a.toolName);
    void loadApprovals();
  };
  if (!open)
    return (
      <button className="btn sm" onClick={() => setOpen(true)} aria-expanded={false}>
        Allow these {same.length}…
      </button>
    );
  return (
    <div className="agroup" role="group" aria-label={`${same.length} similar requests`}>
      <div className="xs muted">
        {same.length} requests match <code>{a.groupPattern || a.toolName}</code> in {shortCwd(a.cwd)}. Each one is allowed once; no rule is added.
      </div>
      <ul>
        {same.map((x) => (
          <li key={x.id}>
            <code>{x.summary}</code>
          </li>
        ))}
      </ul>
      <div className="row" style={{ gap: 6 }}>
        <button className="btn sm pri" disabled={busy} onClick={() => void all()}>
          Allow all {same.length}
        </button>
        <button className="btn sm ghost" disabled={busy} onClick={() => setOpen(false)}>
          Cancel
        </button>
      </div>
    </div>
  );
}

/** Lets a keyboard handler open the deny box of a card it does not render. */
export const DenyTarget = createContext<{ id: string | null; clear: () => void }>({ id: null, clear: () => {} });



/** Old MCP permission request (/api/permissions), answered through the legacy endpoint. */
export function LegacyPermCard({ p, compact }: { p: PermissionRequest; compact?: boolean }) {
  const [busy, setBusy] = useState(false);
  const [armed, setArmed] = useState(false);
  const high = p.risk === "high";
  const one = str(p.input.command || p.input.file_path || p.input.url || p.input.query) || JSON.stringify(p.input, null, 2);
  const go = async (b: "allow" | "deny") => {
    if (b === "allow" && high && !armed) {
      setArmed(true);
      window.setTimeout(() => setArmed(false), 4000);
      return;
    }
    setArmed(false);
    setBusy(true);
    try {
      await api.respondPerm(p.id, b);
      dropPerm(p.id);
    } catch (e) {
      showToast("Respond failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className={`appr${compact ? " compact" : ""}`}>
      <div className="why">
        <span className={`risk ${high ? "hi" : "md"}`}>{high ? "High risk" : "MCP prompt"}</span>
        <span>{p.toolName}</span>
        {p.cwd && <span className="muted">in {shortCwd(p.cwd)}</span>}
      </div>
      {p.riskReason && <div className="wnote-s">{p.riskReason}</div>}
      <pre>{one}</pre>
      {armed && <div className="warmed" role="status">Click Allow again to allow this high-risk request.</div>}
      <div className="acts">
        <button className="btn allow" disabled={busy} onClick={() => void go("allow")}>
          {armed ? "Confirm allow" : high ? "Allow once" : "Allow"}
        </button>
        <button className="btn deny" disabled={busy} onClick={() => void go("deny")}>
          Deny
        </button>
      </div>
    </div>
  );
}

/** A session that shows a permission prompt in its terminal, with no agent-monitor request; it reads GET /api/needs-you. */
export function PaneAnswerCard({ s, onOpenPane, compact }: { s: Session; onOpenPane: () => void; compact?: boolean }) {
  const ny = useNeedsYou();
  const item = ny.items.find((i) => i.kind === "prompt" && i.sessionId === s.id);
  if (ny.status !== "loading" && !item) return null;
  return <PromptCard item={item || { kind: "prompt", key: `tp:${s.id}`, sessionId: s.id, agent: s.tool, at: s.lastActivityAt, answerable: false, message: s.permissionMessage || s.lastMessage }} onOpenPane={onOpenPane} compact={compact} />;
}

export const isCursorPrompt = (item: NeedsYouItem): boolean => !!item.promptKey?.startsWith("cursor-wait:") || item.agent === "cursor";
export const isClaudeDeskPrompt = (item: NeedsYouItem): boolean => !!item.promptKey?.startsWith("claude-wait:");

export interface PromptMeta {
  cursor: boolean;
  claudeDesk: boolean;
  isCmd: boolean;
  subagent?: string;
  verb: string;
  body: string;
  allowLabel: string;
  allowBusy: string;
  denyLabel: string;
  denyBusy: string;
  unanswerableHint: string;
}

const SUBAGENT_PREFIX = /^\[([^\]]+)\]\s+/;
const RUN_CMD_PREFIX = /^Run command:\s*\n?/i;
const SHELL_PROMPT_RE = /^(?:Run command\b|Run\s+(?:shell|terminal)\b)/i;
const EDIT_PROMPT_RE = /^Edit\s+/i;
const SHELL_PREAMBLE_RE = /^(?:set\s+-[a-z]+|export\s+PATH=|PATH=|#)/i;

/** Contextual labels and parsed command body for terminal, Cursor, and Claude Desktop prompts. */
export function promptMeta(item: NeedsYouItem): PromptMeta {
  const cursor = isCursorPrompt(item);
  const claudeDesk = !cursor && isClaudeDeskPrompt(item);
  const desktop = cursor || claudeDesk;
  const menu = item.menu?.options.length ? item.menu : undefined;
  let raw = (item.message || (menu ? [menu.title, menu.text].filter(Boolean).join("\n") : "")).trim();
  let subagent = item.subagent?.trim() || undefined;
  if (cursor) {
    const m = raw.match(SUBAGENT_PREFIX);
    if (m) {
      if (!subagent) subagent = m[1].trim() || undefined;
      raw = raw.slice(m[0].length).trim();
    }
  }
  const hasRunPrefix = RUN_CMD_PREFIX.test(raw);
  const isCmd = hasRunPrefix || (desktop && SHELL_PROMPT_RE.test(raw));
  const isEdit = !isCmd && desktop && EDIT_PROMPT_RE.test(raw);
  const body = hasRunPrefix ? raw.replace(RUN_CMD_PREFIX, "").trim() : raw;
  const unanswerableHint =
    item.why ||
    (cursor
      ? "Respond in Cursor on your Mac."
      : claudeDesk
        ? "Respond in Claude Desktop on your Mac."
        : "Answer it in the terminal.");
  if (claudeDesk) {
    return {
      cursor: false,
      claudeDesk: true,
      isCmd,
      subagent,
      verb: isCmd ? "wants to run" : isEdit ? "wants to edit" : "needs approval",
      body,
      allowLabel: isCmd ? "Run" : isEdit ? "Apply" : "Approve",
      allowBusy: isCmd ? "Running…" : isEdit ? "Applying…" : "Approving…",
      denyLabel: "Reject",
      denyBusy: "Rejecting…",
      unanswerableHint,
    };
  }
  if (!cursor) {
    return { cursor: false, claudeDesk: false, isCmd: false, subagent, verb: "asks in the terminal", body, allowLabel: "Yes", allowBusy: "Sending…", denyLabel: "No", denyBusy: "Sending…", unanswerableHint };
  }
  if (isCmd) {
    return { cursor: true, claudeDesk: false, isCmd: true, subagent, verb: "wants to run", body, allowLabel: "Run", allowBusy: "Running…", denyLabel: "Skip", denyBusy: "Skipping…", unanswerableHint };
  }
  if (isEdit) {
    return { cursor: true, claudeDesk: false, isCmd: false, subagent, verb: "wants to edit", body, allowLabel: "Apply", allowBusy: "Applying…", denyLabel: "Reject", denyBusy: "Rejecting…", unanswerableHint };
  }
  return { cursor: true, claudeDesk: false, isCmd: false, subagent, verb: "needs approval", body, allowLabel: "Approve", allowBusy: "Approving…", denyLabel: "Reject", denyBusy: "Rejecting…", unanswerableHint };
}

/** One-line queue preview showing the real command or tool detail instead of "Run command:". */
export function promptPreviewLine(item: NeedsYouItem): string {
  const meta = promptMeta(item);
  const lines = meta.body.split("\n").map((l) => l.trim()).filter(Boolean);
  let pick = lines[0] || (meta.cursor ? "Cursor approval" : meta.claudeDesk ? "Claude Desktop approval" : "Asks in the terminal");
  if (meta.isCmd && lines.length > 1) {
    const meaningful = lines.find((l) => !SHELL_PREAMBLE_RE.test(l));
    if (meaningful) pick = meaningful;
  }
  return meta.subagent ? `[${meta.subagent}] ${pick}` : pick;
}

/** Monospace preview block with a visible Show all toggle instead of silent truncation. */
export function PromptPreview({ text, label = "Prompt", lines = 8, chars: max = 600, preClass }: { text: string; label?: string; lines?: number; chars?: number; preClass?: string }) {
  const chars = typeof window !== "undefined" && window.matchMedia("(max-width: 760px)").matches ? Math.min(max, 240) : max;
  const [all, setAll] = useState(false);
  const ls = text.split("\n");
  const long = ls.length > lines || text.length > chars;
  let shown = text;
  if (long && !all) {
    shown = ls.slice(0, lines).join("\n");
    if (shown.length > chars) shown = shown.slice(0, chars);
  }
  const hidden = text.length - shown.length;
  return (
    <div className="wfull">
      <pre aria-label={label} className={`${preClass || ""}${all ? " all" : ""}`.trim()}>
        {shown}
        {long && !all && <span className="wcut">{`\n… ${hidden.toLocaleString()} more characters not shown`}</span>}
      </pre>
      {long && (
        <button type="button" className="btn sm ghost" onClick={() => setAll(!all)} aria-expanded={all}>
          {all ? "Show less" : `Show all (${ls.length.toLocaleString()} ${ls.length === 1 ? "line" : "lines"}, ${text.length.toLocaleString()} characters)`}
        </button>
      )}
    </div>
  );
}

/** A needs-you item of kind "prompt": terminal, Cursor, or Claude Desktop prompt styled to match workspace .wask cards. */
export function PromptCard({
  item,
  onOpenPane,
  onOpenCursor,
  onOpenClaudeDesk,
  compact,
  onSent,
}: {
  item: NeedsYouItem;
  onOpenPane?: () => void;
  onOpenCursor?: () => void;
  onOpenClaudeDesk?: () => void;
  compact?: boolean;
  onSent?: (r: "ok" | string) => void;
}) {
  const [busyAct, setBusyAct] = useState<string | null>(null);
  const [movedCursor, setMovedCursor] = useState(false);
  const [reply, setReply] = useState("");
  const busy = busyAct !== null;
  const sid = item.sessionId || "";
  const menu = item.menu?.options.length ? item.menu : undefined;
  const safe = menu?.options.find((o) => o.id !== "deny");
  const meta = promptMeta(item);
  const isTerminal = !meta.cursor && !meta.claudeDesk;
  const who = meta.claudeDesk ? "Claude Desktop" : agentName(item.agent || "claude");
  const proj = projectName(item.cwd || "");

  const sendKeys = async (keys: string[], label: string) => {
    if (!item.answerable || !sid) return;
    setBusyAct(label);
    try {
      await api.sendKeys(sid, keys);
      if (keys[0] === "Up" || keys[0] === "Down") setMovedCursor(true);
      else if (keys[0] === "Enter") {
        setMovedCursor(false);
        dropNeedsYou(item.key, item.promptKey);
        onSent?.("ok");
      }
    } catch (e) {
      if (onSent) onSent((e as Error).message);
      else showToast("Not sent", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyAct(null);
      void refreshNeedsYou();
    }
  };
  const sendReply = async () => {
    const body = reply.trim();
    if (!body || !item.answerable || !sid) return;
    setBusyAct("reply");
    try {
      await api.sendText(sid, body, true);
      setReply("");
      setMovedCursor(false);
      dropNeedsYou(item.key, item.promptKey);
      onSent?.("ok");
    } catch (e) {
      if (onSent) onSent((e as Error).message);
      else showToast("Not sent", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyAct(null);
      void refreshNeedsYou();
    }
  };

  const go = async (answer: "yes" | "no" | "option", option?: string) => {
    if (!item.answerable || !sid) return;
    if (answer === "yes" && movedCursor && isTerminal) return sendKeys(["Enter"], "yes");
    setMovedCursor(false);
    setBusyAct(option ? `opt:${option}` : answer);
    try {
      await api.answerPrompt(sid, answer, item.promptKey, option);
      dropNeedsYou(item.key, item.promptKey);
      onSent?.("ok");
    } catch (e) {
      if (onSent) onSent((e as Error).message);
      else showToast("Not sent", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyAct(null);
      void refreshNeedsYou();
    }
  };
  const dismiss = async () => {
    if (!sid) return;
    setBusyAct("dismiss");
    try {
      await api.answerPrompt(sid, "dismiss", item.promptKey);
      dropNeedsYou(item.key, item.promptKey);
    } catch (e) {
      showToast("Not dismissed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyAct(null);
      void refreshNeedsYou();
    }
  };
  const openCursor = async () => {
    if (onOpenCursor) return onOpenCursor();
    if (!sid) return;
    setBusyAct("open");
    try {
      await cursorApi.open(sid);
      showToast("Opened in Cursor", "Switched to this chat in Cursor on your Mac.");
    } catch (e) {
      showToast("Could not open Cursor", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyAct(null);
    }
  };
  const openClaudeDesk = async () => {
    if (onOpenClaudeDesk) return onOpenClaudeDesk();
    if (!sid) return;
    setBusyAct("open");
    try {
      await claudeDeskApi.open(sid);
      showToast("Opened in Claude Desktop", "Switched to this chat in Claude Desktop on your Mac.");
    } catch (e) {
      showToast("Could not open Claude Desktop", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyAct(null);
    }
  };

  const hasSecondary = ((meta.cursor || meta.claudeDesk) && !!sid) || (isTerminal && !!onOpenPane) || !item.answerable;

  return (
    <div className={`wask wprompt${compact ? " compact" : ""}`} role="group" aria-label={`${who} ${meta.verb}`}>
      <div className="hd">
        <span className="st need">● Needs you</span>
        <AgentIcon agent={item.agent || "claude"} size={14} />
        <span className="wprompt-who">{who}</span>
        <span className="wprompt-verb">{meta.verb}</span>
        {meta.subagent && <span className="muted xs">[{meta.subagent}]</span>}
        {item.queueTotal && item.queueTotal > 1 && item.queueIndex ? (
          <span className="muted xs tab-num">#{item.queueIndex} of {item.queueTotal}</span>
        ) : null}
        {proj && <span className="muted xs">in {proj}</span>}
      </div>
      {meta.body && (
        <PromptPreview text={meta.body} label={meta.isCmd ? "Command" : "Prompt"} preClass={meta.isCmd ? "wprompt-cmd" : undefined} />
      )}
      {!item.answerable && <div className="wnote-s">{meta.unanswerableHint}</div>}
      {menu && item.answerable ? (
        <div className="btns-sec">
          {menu.options.map((o) => (
            <button
              key={o.id}
              type="button"
              className={`btn ${o.id === "deny" ? "deny" : o.id === safe?.id ? "allow" : "ghost"}`}
              disabled={busy}
              onClick={() => void go("option", o.id)}
            >
              {busyAct === `opt:${o.id}` ? "Sending…" : o.label}
            </button>
          ))}
        </div>
      ) : item.answerable ? (
        <>
          <div className="btns">
            {isTerminal && sid && (
              <>
                <button type="button" className="btn sm ghost" disabled={busy} onClick={() => void sendKeys(["Up"], "up")} aria-label="Up" title="Move cursor up in terminal">
                  ↑
                </button>
                <button type="button" className="btn sm ghost" disabled={busy} onClick={() => void sendKeys(["Down"], "down")} aria-label="Down" title="Move cursor down in terminal">
                  ↓
                </button>
              </>
            )}
            <button type="button" className="btn allow" disabled={busy} onClick={() => void go("yes")}>
              {busyAct === "yes" ? meta.allowBusy : movedCursor && isTerminal ? "Enter" : meta.allowLabel}
            </button>
            <button type="button" className="btn deny" disabled={busy} onClick={() => void go("no")}>
              {busyAct === "no" ? meta.denyBusy : meta.denyLabel}
            </button>
          </div>
          {isTerminal && sid && (
            <div className="wa-reply">
              <input
                className="inp"
                value={reply}
                disabled={busy}
                placeholder="Type a reply to the terminal…"
                onChange={(e) => setReply(e.target.value)}
                onKeyDown={(e) => {
                  e.stopPropagation();
                  if (e.key === "Enter" && !e.nativeEvent.isComposing && reply.trim()) void sendReply();
                }}
              />
              <button type="button" className="btn sm" disabled={busy || !reply.trim()} onClick={() => void sendReply()}>
                {busyAct === "reply" ? "Sending…" : "Send"}
              </button>
            </div>
          )}
        </>
      ) : null}
      {hasSecondary && (
        <div className="btns-sec">
          {meta.cursor && sid && (
            <button type="button" className="btn sm ghost" disabled={busy} onClick={() => void openCursor()}>
              {busyAct === "open" ? "Opening…" : "Open in Cursor"}
            </button>
          )}
          {meta.claudeDesk && sid && (
            <button type="button" className="btn sm ghost" disabled={busy} onClick={() => void openClaudeDesk()}>
              {busyAct === "open" ? "Opening…" : "Open in Claude Desktop"}
            </button>
          )}
          {isTerminal && onOpenPane && (
            <button type="button" className="btn sm ghost" disabled={busy} onClick={onOpenPane}>
              Open terminal
            </button>
          )}
          {(!item.answerable || meta.cursor || meta.claudeDesk) && sid && (
            <button type="button" className="btn sm ghost" disabled={busy} onClick={() => void dismiss()}>
              {busyAct === "dismiss" ? "Dismissing…" : "Dismiss"}
            </button>
          )}
        </div>
      )}
    </div>
  );
}
