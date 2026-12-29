// Shared chat item renderers, run blocks, and subagent cards used by DrivenChat and WatchedChat.
import { createContext, Fragment, memo, useContext, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { useReaderMode } from "../../../app/prefs";
import { splitFileNote } from "../../../lib/fileNote";
import { cleanMessageText, fmtDuration, fmtUsd } from "../../../lib/format";
import { agentCls, agentLabel, agentVar, toMs, type OItem, type ORun, type OThread } from "../../api/orch";
import { IMAGE_TYPES, PLAYABLE } from "../../api/p7";
import { AgentIcon, agentKey } from "../../components/AgentIcon";
import { Markdown } from "../../components/Markdown";
import { agentName } from "../../live";
import { ChildChips } from "./children";
import { extOf } from "./Composer";
import { type DiffNav } from "./git";
import { HitCtx } from "./hit";
import { CmdCopy, MsgCopy, OutCopy, SelectBox, useSelectCtx } from "./MsgActions";
import { cmdLabel, WORKSPACE_LABEL, workspaceOf } from "./rows";
import { InlineEditCard } from "./InlineEditCard";
import { layoutRun, type RunSeg } from "./runSegments";
import { isAsk, StepTrail, TrailBar, trailSegments } from "./StepTrail";

export const isReviewItem = (it: OItem) => it.kind === "review" || (it.kind === "other" && it.command === "review");

/** The chat's agent, for the icon on its answers. */
export const ChatAgentCtx = createContext("");
const TurnGroupCtx = createContext("");

export const clockOf = (v?: number | string) => {
  const ms = toMs(v);
  return ms ? new Date(ms).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }) : "";
};

// Strips fenced code blocks (including blockquoted/4+ char fences) and markdown syntax for previews.
export function stripMarkdownSnippet(raw: string, maxLen = 180): string {
  if (!raw) return "";
  const lines = raw.replace(/\r\n?/g, "\n").split("\n");
  const out: string[] = [];
  let fenceChar = "";
  let fenceLen = 0;
  for (const line of lines) {
    const unquoted = line.replace(/^\s*(?:>\s*)+/, "");
    const fm = /^\s*(`{3,}|~{3,})(.*)$/.exec(unquoted);
    if (fm) {
      const ch = fm[1][0];
      const len = fm[1].length;
      if (!fenceChar) {
        fenceChar = ch;
        fenceLen = len;
        continue;
      }
      if (ch === fenceChar && len >= fenceLen && /^\s*$/.test(fm[2])) {
        fenceChar = "";
        fenceLen = 0;
        continue;
      }
    }
    if (fenceChar) continue;
    const clean = line
      .replace(/^\s*(?:#{1,6}\s+|>\s*|[-*+]\s+|\d+[.)]\s+)+/, "")
      .replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1")
      .replace(/\[([^\]]+)\]\([^)]*\)/g, "$1")
      .replace(/[*_`~]+/g, "")
      .trim();
    if (clean) out.push(clean);
  }
  const text = out.join(" ").replace(/\s+/g, " ").trim();
  return text.length > maxLen ? text.slice(0, maxLen).trimEnd() + "…" : text;
}

export function cleanPromptSnippet(raw: string, maxLen = 280): string {
  const note = splitFileNote(raw || "");
  const clean = cleanMessageText(note.text).replace(/\s+/g, " ").trim();
  return clean.length > maxLen ? clean.slice(0, maxLen).trimEnd() + "…" : clean;
}

function PersonIcon() {
  return (
    <svg viewBox="0 0 16 16" width={12} height={12} fill="none" stroke="currentColor" strokeWidth="1.5" aria-hidden>
      <circle cx="8" cy="5.2" r="2.7" />
      <path d="M2.8 14c.6-2.8 2.6-4.3 5.2-4.3s4.6 1.5 5.2 4.3" strokeLinecap="round" />
    </svg>
  );
}

/** Who wrote a message and when: a person for yours, the agent's glyph for its answers. */
export function MsgMeta({ it, mine }: { it: OItem; mine?: boolean }) {
  const ctx = useContext(ChatAgentCtx);
  const agent = ctx || agentKey(it.threadId);
  const at = clockOf(it.startedAt);
  const label = mine && it.by === "peer" ? "Peer" : mine ? "You" : agentName(agent);
  return (
    <div className={`wmeta ${mine ? "wmeta-u" : ""}`} title={toMs(it.startedAt) ? new Date(toMs(it.startedAt)).toLocaleString() : undefined}>
      {mine ? <span className="wmeta-i" role="img" aria-label={label}><PersonIcon /></span> : <AgentIcon agent={agent} size={12} />}
      <span>{label}</span>
      {at && <span className="muted">· {at}</span>}
    </div>
  );
}

export const ItemRow = memo(function ItemRow({ it, now, hideMeta }: { it: OItem; now?: number; hideMeta?: boolean }) {
  const hl = useContext(HitCtx) === it.id;
  if (isReviewItem(it)) return null;
  return (
    <div className={`wit ${hl ? "whit" : ""}`} data-iid={it.id}>
      <ItemBody it={it} hl={hl} now={now} hideMeta={hideMeta} />
      <ChildChips itemId={it.id} />
    </div>
  );
});

function ItemBody({ it, hl, now, hideMeta }: { it: OItem; hl: boolean; now?: number; hideMeta?: boolean }) {
  const [open, setOpen] = useState(false);
  const [cmdAll, setCmdAll] = useState(false);
  const full = useCmdPref();
  const chatAgent = useContext(ChatAgentCtx);
  const turnGroup = useContext(TurnGroupCtx);
  useEffect(() => {
    if (hl && (it.kind === "command" || it.kind === "reasoning" || it.kind === "mcp" || it.kind === "web" || it.kind === "other")) setOpen(true);
  }, [hl, it.kind]);
  const dur = it.endedAt ? toMs(it.endedAt) - toMs(it.startedAt) : 0;
  const liveDur = it.status === "started" && now && toMs(it.startedAt) ? Math.max(0, now - toMs(it.startedAt)) : 0;
  const runMeta = liveDur >= 1000 ? fmtDuration(liveDur) : "running";
  if (it.kind === "command" && !full) {
    const fail = it.status === "failed" || (it.exitCode !== undefined && it.exitCode !== 0);
    const running = it.status === "started";
    const rawCmd = (it.command || "").trim();
    const rawDesc = (it.text || "").trim();
    const desc = rawCmd && rawDesc && rawDesc !== rawCmd && rawDesc !== "Shell command" && rawDesc !== "You ran" ? rawDesc : "";
    return (
      <div className={`witem ${fail ? "fail" : ""}`}>
        <div className="wih-row">
          <button className="wih" onClick={() => setOpen(!open)} aria-expanded={open}>
            <span className={`wic ${running ? "run wpulse" : fail ? "err" : "ok"}`}>{running ? "●" : fail ? "✗" : "✓"}</span>
            {running && desc ? <span className="trunc" title={rawCmd}>{desc}</span> : <code className="trunc" title={it.command || it.text}>{cmdLabel(it.command || it.text || "")}</code>}
            <span className="wim">{running ? runMeta : fail ? `exit ${it.exitCode ?? "?"}` : dur > 0 ? fmtDuration(dur) : ""}</span>
            <span className="wchev">{open ? "▾" : "▸"}</span>
          </button>
          <CmdCopy cmd={(it.command || it.text || "").trim()} out={it.output} />
        </div>
        {open && (
          <>
            {(it.command || "").includes("\n") || (it.command || "").length > 90 || cmdLabel(it.command || "") !== it.command ? <pre className="wcmd-c">{it.command}</pre> : null}
            <pre className="wout">{(it.output || "").trim() || "No output"}</pre>
          </>
        )}
      </div>
    );
  }
  if (it.kind === "command") {
    const fail = it.status === "failed" || (it.exitCode !== undefined && it.exitCode !== 0);
    const running = it.status === "started";
    const cmd = (it.command || it.text || "").trim();
    const desc = it.command && it.text && it.text.trim() !== cmd ? it.text.trim() : "";
    const out = (it.output || "").replace(/\s+$/, "");
    const lines = out ? out.split("\n") : [];
    const cmdLines = cmd.split("\n");
    const longCmd = cmdLines.length > 6 || cmd.length > 600;
    return (
      <div className={`witem wcmd ${fail ? "fail" : ""}`}>
        <div className="wcmd-h">
          <span className={`wic ${running ? "run wpulse" : fail ? "err" : "ok"}`}>{running ? "●" : fail ? "✗" : "✓"}</span>
          <span className="wcmd-d">{desc || "Command"}</span>
          <span className="wim">{running ? runMeta : fail ? `exit ${it.exitCode ?? "?"}` : dur > 0 ? fmtDuration(dur) : ""}</span>
          <CmdCopy cmd={cmd} out={out} />
        </div>
        <pre className={`wcmd-c ${longCmd && !cmdAll ? "clip" : ""}`}>
          <span className="wcmd-p">$ </span>
          {longCmd && !cmdAll ? cmdLines.slice(0, 6).join("\n").slice(0, 600) : cmd}
        </pre>
        {longCmd && (
          <button className="wcmd-more" onClick={() => setCmdAll(!cmdAll)}>
            {cmdAll ? "Show less" : "Show the whole command"}
          </button>
        )}
        {lines.length > 0 && (
          <>
            <pre className="wcmd-o">{open || lines.length <= 6 ? out : "…\n" + lines.slice(-6).join("\n")}</pre>
            {lines.length > 6 && (
              <button className="wcmd-more" onClick={() => setOpen(!open)} aria-expanded={open}>
                {open ? "Show the last 6 lines" : `Show all ${lines.length} lines of output`}
              </button>
            )}
          </>
        )}
        {!running && lines.length === 0 && <div className="wcmd-none">No output</div>}
      </div>
    );
  }
  if (it.kind === "fileChange") {
    return <InlineEditCard it={it} />;
  }
  if (it.kind === "agent") {
    const who = agentName(chatAgent || agentKey(it.threadId));
    const snippet = stripMarkdownSnippet(it.text || "", 180);
    return (
      <div
        className={`wagent ${it.status === "started" ? "streaming" : ""}`}
        data-turn-id={`a:${it.id}`}
        data-turn-role="assistant"
        data-turn-group={turnGroup || it.runId || undefined}
        data-turn-speaker={who}
        data-turn-reply={snippet}
        data-turn-snippet={snippet.slice(0, 120)}
        data-turn-status={it.status === "started" ? "run" : "ok"}
        data-turn-time={clockOf(it.startedAt)}
      >
        {!hideMeta && <MsgMeta it={it} />}
        {it.text ? <Markdown text={it.text} collapseAt={0} /> : <span className="wcaret" />}
        {it.text && it.status !== "started" && <MsgCopy text={it.text} />}
      </div>
    );
  }
  if (it.kind === "error")
    return (
      <div className="werr">
        {it.text || "Error"}
        {(it.repeat || 0) > 1 && (
          <span className="werr-n" title={it.endedAt ? `Last at ${new Date(it.endedAt).toLocaleString()}` : undefined}>
            {" "}×{it.repeat}
          </span>
        )}
      </div>
    );
  if (it.kind === "reasoning") {
    const raw = (it.text || "").trim();
    const first = (raw.split("\n")[0] || "").replace(/^#+\s*/, "").replace(/[*_`]+/g, "").trim();
    const running = it.status === "started";
    const timeLabel = running ? "" : dur >= 1000 ? fmtDuration(dur) : raw ? "briefly" : "";
    return (
      <div className={`wthink ${open ? "open" : ""}`}>
        <button className="wih" onClick={() => setOpen(!open)} aria-expanded={open}>
          {running && <span className="wthink-dot wpulse" aria-hidden />}
          <span className="wthink-tx">
            <span className="wthink-lbl">{running ? "Thinking" : "Thought"}</span>
            {timeLabel ? <span className="muted">{` ${timeLabel}`}</span> : null}
            {!open && first ? <span className="wthink-prev"> · {first}</span> : null}
          </span>
          <span className="wchev">{open ? "▾" : "▸"}</span>
        </button>
        {open && <div className="wthink-b">{raw ? <Markdown text={raw} collapseAt={0} /> : "No text"}</div>}
      </div>
    );
  }
  if (it.kind === "plan") {
    const todos = parseTodos(it.text);
    if (!todos) return <div className="wnote"><span className="muted">Plan</span> {it.text}</div>;
    const done = todos.filter((t) => t.status === "completed").length;
    return (
      <div className="wtodo">
        <div className="wtodo-h">
          <span className="wic">☰</span>
          <span>Plan</span>
          <span className="wim">
            {done}/{todos.length} done
          </span>
        </div>
        <ul>
          {todos.map((t, i) => (
            <li key={i} className={t.status}>
              <span className="bx" aria-hidden>
                {t.status === "completed" ? "✓" : t.status === "in_progress" ? "●" : ""}
              </span>
              <span>{t.status === "in_progress" && t.activeForm ? t.activeForm : t.content}</span>
            </li>
          ))}
        </ul>
      </div>
    );
  }
  if (isAsk(it)) {
    const answers = [...(it.output || "").matchAll(/"((?:[^"\\]|\\.)*)"="((?:[^"\\]|\\.)*)"/g)].map((m) => m[2]);
    const askPrompt = stripMarkdownSnippet(it.text || "Question", 180) || "Question";
    return (
      <div
        className="wagent wqa"
        data-turn-id={`q:${it.id}`}
        data-turn-role="approval"
        data-turn-group={turnGroup || it.runId || undefined}
        data-turn-status={it.status === "started" ? "need" : "ok"}
        data-turn-speaker="Question"
        data-turn-prompt={askPrompt}
        data-turn-reply={answers.length > 0 ? `Answered: ${answers.join(", ")}` : it.status === "started" ? "Waiting for your answer" : ""}
        data-turn-snippet={askPrompt.slice(0, 120)}
        data-turn-time={clockOf(it.startedAt)}
      >
        <MsgMeta it={it} />
        <Markdown text={it.text || "Question"} collapseAt={0} />
        {answers.length > 0 ? (
          <div className="wqa-a">
            <span className="muted">You answered</span> {answers.join(" · ")}
          </div>
        ) : it.status === "started" ? (
          <div className="wqa-a muted">Waiting for your answer</div>
        ) : it.status === "failed" ? (
          <div className="wqa-a muted">Not answered</div>
        ) : null}
      </div>
    );
  }
  if (it.kind === "other" && GIT_CMDS.has(it.command || "")) {
    const failed = it.status === "failed";
    const skip = failed && it.command === "checkpoint";
    return (
      <div className={`witem wgitem ${failed ? (skip ? "warn" : "fail") : ""}`}>
        <button className="wih" onClick={() => setOpen(!open)} aria-expanded={open}>
          <span className={`wic ${failed ? (skip ? "wn" : "err") : "git"}`}>{skip ? "!" : failed ? "✗" : "⎇"}</span>
          <span className="trunc">
            <span className="wtl">{skip ? "Checkpoint skipped" : it.command}</span> {(it.text || "").split("\n")[0].replace(/^checkpoint skipped:?\s*/i, "")}
          </span>
          <span className="wchev">{open ? "▾" : "▸"}</span>
        </button>
        {open && <OutBox text={[it.text, it.output].filter(Boolean).join("\n\n")} />}
      </div>
    );
  }
  const tool = toolLabel(it);
  const running = it.status === "started";
  const fail = it.status === "failed" || it.status === "declined";
  return (
    <div className={`witem ${fail ? "fail" : ""}`}>
      <button className="wih" onClick={() => setOpen(!open)} aria-expanded={open}>
        <span className={`wic ${running ? "run wpulse" : fail ? "err" : tool.cls}`}>{running ? "●" : fail ? "✗" : tool.icon}</span>
        <span className="trunc">
          <span className="wtl">{tool.label}</span> {tool.detail}
        </span>
        {running ? <span className="wim">{runMeta}</span> : it.status === "declined" ? <span className="wim">declined</span> : dur > 0 ? <span className="wim">{fmtDuration(dur)}</span> : null}
        <span className="wchev">{open ? "▾" : "▸"}</span>
      </button>
      {open && <OutBox text={[it.text, it.output].filter(Boolean).join("\n\n")} />}
    </div>
  );
}

/** Tool output with a hover Copy menu. */
function OutBox({ text }: { text: string }) {
  return (
    <div className="wout-w">
      <pre className="wout">{text || "No output"}</pre>
      <OutCopy text={text} />
    </div>
  );
}

const GIT_CMDS = new Set(["git commit", "git push", "gh pr create", "restore", "git worktree remove", "checkpoint"]);

interface Todo {
  content: string;
  status: "pending" | "in_progress" | "completed";
  activeForm?: string;
}
/** Reads a TodoWrite payload ({todos:[...]} or an array) or a markdown checklist; null when the text is prose. */
export function parseTodos(text: string): Todo[] | null {
  const t = (text || "").trim();
  if (!t) return null;
  if (t.startsWith("{") || t.startsWith("[")) {
    try {
      const j = JSON.parse(t) as unknown;
      const arr = Array.isArray(j) ? j : (j as { todos?: unknown; plan?: unknown }).todos || (j as { plan?: unknown }).plan;
      if (Array.isArray(arr) && arr.length) {
        return arr.map((x) => {
          const o = (typeof x === "string" ? { content: x } : x) as Record<string, string>;
          const st = o.status === "completed" || o.status === "in_progress" ? o.status : o.status === "inProgress" ? "in_progress" : "pending";
          return { content: o.content || o.step || o.text || "", status: st, activeForm: o.activeForm };
        });
      }
    } catch {
      /* not JSON */
    }
  }
  const lines = t.split("\n").map((l) => l.trim()).filter(Boolean);
  const re = /^(?:[-*]|\d+[.)])\s+(?:\[([ xX~>])\]\s*)?(.+)$/;
  if (lines.length < 2 || !lines.every((l) => re.test(l))) return null;
  return lines.map((l) => {
    const m = l.match(re)!;
    const box = (m[1] || " ").toLowerCase();
    return { content: m[2], status: box === "x" ? "completed" : box === "~" || box === ">" ? "in_progress" : "pending" };
  });
}

// Claude tool items: command holds the tool name when the backend knows it (mcp__server__tool, WebFetch, Task).
function toolLabel(it: OItem): { icon: string; cls: string; label: string; detail: string } {
  const name = it.command || "";
  const first = (it.text || "").trim().split("\n")[0];
  if (it.kind === "mcp") {
    const m = name.match(/^mcp__(.+?)__(.+)$/);
    return { icon: "·", cls: "mcp", label: m ? `${m[1]} · ${m[2]}` : name || "MCP", detail: first };
  }
  if (it.kind === "web") {
    const fetch = /fetch/i.test(name) || /^https?:\/\//.test(first);
    return { icon: fetch ? "↗" : "·", cls: "web", label: fetch ? "Fetch" : "Web search", detail: first };
  }
  if (name === "Task" || name === "Agent") return { icon: "↳", cls: "sub", label: "Subagent", detail: first };
  if (name === "Read") return { icon: "·", cls: "", label: "Read", detail: first };
  if (name === "Grep" || name === "Glob") return { icon: "·", cls: "", label: "Search", detail: first };
  return { icon: "·", cls: "", label: name || "Step", detail: name && first === name ? "" : first };
}

const FOLD_KEY = "am-fold-turns";
function readFold(): boolean {
  try {
    return localStorage.getItem(FOLD_KEY) !== "0";
  } catch {
    return true;
  }
}
const CMD_KEY = "am-cmd-full";
function readCmd(): boolean {
  try {
    return localStorage.getItem(CMD_KEY) === "1";
  } catch {
    return false;
  }
}
/** Bash rows are compact unless the user chose full commands with output. */
export function useCmdPref(): boolean {
  const [v, setV] = useState(readCmd);
  useEffect(() => {
    const on = () => setV(readCmd());
    window.addEventListener("am-cmd", on);
    return () => window.removeEventListener("am-cmd", on);
  }, []);
  return v;
}
function setCmdPref(v: boolean) {
  try {
    localStorage.setItem(CMD_KEY, v ? "1" : "0");
  } catch {}
  window.dispatchEvent(new Event("am-cmd"));
}
const isSlash = (it: OItem) => it.by === "user" && it.text.startsWith("/");
/** A ! command or slash command the user ran in the agent CLI, shown on the user side with its output. */
const UserShell = memo(function UserShell({ it }: { it: OItem }) {
  const [all, setAll] = useState(false);
  const hl = useContext(HitCtx) === it.id;
  const turnGroup = useContext(TurnGroupCtx);
  const out = (it.output || "").replace(/\s+$/, "");
  const lines = out ? out.split("\n") : [];
  const slash = isSlash(it);
  const args = slash ? (it.command || "").slice(it.text.length).trim() : "";
  const cmdPrompt = cleanPromptSnippet(it.command || it.text || "", 280) || "Command";
  return (
    <div
      className={`wu-wrap wbang ${hl ? "whit" : ""}`}
      data-iid={it.id}
      data-turn-id={`u:${it.id}`}
      data-turn-role="user"
      data-turn-group={turnGroup || it.runId || undefined}
      data-turn-speaker="You"
      data-turn-prompt={cmdPrompt}
      data-turn-time={clockOf(it.startedAt)}
    >
      <div className="wu wbang-b">
        {slash ? (
          <div className="wbang-c">
            <span className="chip wslash">{it.text}</span>
            {args && <span className="wslash-a">{args}</span>}
          </div>
        ) : (
          <div className="wbang-c">
            <span className="wcmd-p">! </span>
            {it.command}
            <CmdCopy cmd={(it.command || "").trim()} out={it.output} prompt="!" />
          </div>
        )}
        {it.bg && it.status === "started" && <div className="wcmd-none">Running in the background.{lines.length === 0 && " The output shows here as it is written."}</div>}
        {lines.length > 0 && <pre className={`wbang-o ${all ? "tall" : ""}`}>{out}</pre>}
        {lines.length > 24 && (
          <button className="wcmd-more" onClick={() => setAll(!all)}>
            {all ? "Smaller box" : `Taller box (${lines.length} lines)`}
          </button>
        )}
        {it.status === "started" && !it.bg && <div className="wcmd-none">Running in the terminal. The output shows when the command ends.</div>}
        <ChildChips itemId={it.id} />
      </div>
    </div>
  );
});
/** Finished turns show their steps unless the user chose to fold them. */
export function useFoldPref(): boolean {
  const [v, setV] = useState(readFold);
  useEffect(() => {
    const on = () => setV(readFold());
    window.addEventListener("am-fold", on);
    return () => window.removeEventListener("am-fold", on);
  }, []);
  return v;
}
export function FoldItem() {
  const fold = useFoldPref();
  const full = useCmdPref();
  return (
    <>
      <button role="menuitem" onClick={() => setFoldPref(!fold)}>
        {fold ? "Unfold finished turns" : "Fold finished turns"}
      </button>
      <button role="menuitem" onClick={() => setCmdPref(!full)}>
        {full ? "Compact Bash rows" : "Show Bash commands with output"}
      </button>
    </>
  );
}
export function setFoldPref(v: boolean) {
  try {
    localStorage.setItem(FOLD_KEY, v ? "1" : "0");
  } catch {}
  window.dispatchEvent(new Event("am-fold"));
}

/** Splits a Code Mode script's tool calls from the list: they show inside their script's row. */
function scriptTree(items: OItem[]): { top: OItem[]; kids: Map<string, OItem[]> } {
  const ids = new Set(items.map((i) => i.id));
  const kids = new Map<string, OItem[]>();
  const top: OItem[] = [];
  for (const i of items) {
    if (i.parentId && ids.has(i.parentId)) kids.set(i.parentId, [...(kids.get(i.parentId) || []), i]);
    else top.push(i);
  }
  return { top, kids };
}

function ScriptGroup({ it, kids, now }: { it: OItem; kids: OItem[]; now?: number }) {
  const hl = useContext(HitCtx);
  const running = it.status === "started" || kids.some((k) => k.status === "started");
  const failed = kids.filter((k) => k.status === "failed" || (k.exitCode !== undefined && k.exitCode !== 0)).length;
  const [open, setOpen] = useState<boolean | null>(null);
  const shown = open ?? (running || (!!hl && kids.some((k) => k.id === hl)));
  return (
    <div className="wcmdg wscript">
      <ItemRow it={it} now={it.status === "started" ? now : undefined} />
      <button className="wih wcmdg-h" onClick={() => setOpen(!shown)} aria-expanded={shown}>
        <span className={`wic ${running ? "run wpulse" : failed ? "err" : "ok"}`}>{running ? "●" : failed ? "✗" : "✓"}</span>
        <span className="trunc">
          Script ran {kids.length} {kids.length === 1 ? "tool call" : "tool calls"}
          {failed > 0 && <span className="muted"> · {failed} failed</span>}
        </span>
        <span className="wchev">{shown ? "▾" : "▸"}</span>
      </button>
      {shown && (
        <div className="wcmdg-b">
          {kids.map((k) => (
            <ItemRow key={k.id} it={k} now={k.status === "started" ? now : undefined} />
          ))}
        </div>
      )}
    </div>
  );
}

const LONG_LINES = 14;
// A long pasted prompt folds to its first lines; terminal output keeps its columns in mono.
function UserText({ text }: { text: string }) {
  const [all, setAll] = useState(false);
  const clean = cleanMessageText(text);
  const lines = clean.split("\n");
  const long = lines.length > LONG_LINES || clean.length > 1500;
  const paste = lines.length >= 3 && lines.filter((l) => /^ {2,}|[│─┌└├╭╰]/.test(l)).length >= 2;
  const shown = long && !all ? lines.slice(0, LONG_LINES).join("\n").slice(0, 1500) : clean;
  return (
    <>
      <span className={paste ? "wu-paste" : undefined}>{shown}</span>
      {long && (
        <button type="button" className="wu-more" onClick={(e) => (e.stopPropagation(), setAll(!all))}>
          {all ? "Show less" : `Show all ${lines.length} lines`}
        </button>
      )}
    </>
  );
}

const isInlineNote = (i: OItem) => (i.kind === "agent" && !!i.text?.trim()) || i.kind === "error" || isAsk(i);

type FoldChunk = { kind: "item"; item: OItem } | { kind: "work"; items: OItem[] };

// Keeps interim agent notes, errors, and questions in chronological order when work is folded.
function splitFoldChunks(items: OItem[]): FoldChunk[] {
  const out: FoldChunk[] = [];
  let buf: OItem[] = [];
  const flush = () => {
    if (buf.length) {
      out.push({ kind: "work", items: buf });
      buf = [];
    }
  };
  for (const it of items) {
    if (isInlineNote(it)) {
      flush();
      out.push({ kind: "item", item: it });
    } else {
      buf.push(it);
    }
  }
  flush();
  return out;
}

function WorkGroup({
  items,
  kids,
  now,
  running,
  took,
  tail,
  cost,
  diff,
  onDiff,
  runIndex,
  stepRow,
}: {
  items: OItem[];
  kids: Map<string, OItem[]>;
  now: number;
  running: boolean;
  took?: string;
  tail?: string;
  cost?: string;
  diff?: DiffNav | null;
  onDiff?: (d: DiffNav) => void;
  runIndex?: number;
  stepRow: (g: OItem) => React.ReactNode;
}) {
  const [open, setOpen] = useState<boolean | null>(null);
  const hl = useContext(HitCtx);
  const fold = useFoldPref();
  const reader = useReaderMode();
  const segAll = items.flatMap((it) => [it, ...(kids.get(it.id) || [])]);
  const hitInside = !!hl && segAll.some((i) => i.id === hl);
  const expanded = open ?? (reader === "focus" ? hitInside : running || !fold || hitInside);
  const segStart = toMs(segAll[0]?.startedAt);
  const segEnd = running ? now : segAll.reduce((m, i) => Math.max(m, toMs(i.endedAt) || toMs(i.startedAt)), segStart);
  const durLabel = took !== undefined ? took : segStart && segEnd > segStart ? fmtDuration(segEnd - segStart) : "";
  if (!expanded) {
    const chunks = splitFoldChunks(items);
    const workChunks = chunks.filter((c): c is Extract<FoldChunk, { kind: "work" }> => c.kind === "work");
    const lastWork = workChunks[workChunks.length - 1];
    let seenAgent = false;
    return (
      <>
        {chunks.map((c) => {
          if (c.kind === "item") {
            const hide = c.item.kind === "agent" && seenAgent;
            if (c.item.kind === "agent") seenAgent = true;
            return <ItemRow key={c.item.id} it={c.item} hideMeta={hide} />;
          }
          const cAll = c.items.flatMap((it) => [it, ...(kids.get(it.id) || [])]);
          const isLastChunk = c === lastWork;
          const cStart = toMs(cAll[0]?.startedAt);
          const cActive = running && isLastChunk;
          const cEnd = cActive ? now : cAll.reduce((m, i) => Math.max(m, toMs(i.endedAt) || toMs(i.startedAt)), cStart);
          const cDur = workChunks.length === 1 ? durLabel : cStart && cEnd > cStart ? fmtDuration(cEnd - cStart) : "";
          if (reader === "focus") {
            return (
              <div className="wgroup" key={c.items[0].id}>
                <div className="worked-row">
                  <button className="wfocus-pill" onClick={() => setOpen(true)} aria-expanded={false}>
                    {running && isLastChunk ? <span className="wpulse run-t">●</span> : null}
                    {cAll.length} {cAll.length === 1 ? "step" : "steps"}
                    {cDur && ` · ${cDur}`}
                    <TrailBar items={cAll} />
                  </button>
                  {isLastChunk && diff && onDiff && (
                    <button className="wdiffl" onClick={() => onDiff(diff)} title={`Diff of turn ${runIndex ?? ""}`}>
                      Diff
                    </button>
                  )}
                </div>
              </div>
            );
          }
          return (
            <div className="wgroup" key={c.items[0].id}>
              <div className="worked-row">
                <button className="worked" onClick={() => setOpen(true)} aria-expanded={false}>
                  {running && isLastChunk ? <span className="wpulse run-t">●</span> : null}
                  {running && isLastChunk ? "Working" : "Worked"}
                  {cDur && ` for ${cDur}`}
                  {isLastChunk ? tail : ""}
                  <span className="muted"> · {cAll.length} {cAll.length === 1 ? "step" : "steps"}</span>
                  {isLastChunk && cost && <span className="muted"> · {cost}</span>}
                  <TrailBar items={cAll} />
                  <span className="wchev">▸</span>
                </button>
                {isLastChunk && diff && onDiff && (
                  <button className="wdiffl" onClick={() => onDiff(diff)} title={`Diff of turn ${runIndex ?? ""}`}>
                    Diff
                  </button>
                )}
              </div>
            </div>
          );
        })}
      </>
    );
  }
  return (
    <div className="wgroup">
      <div className="worked-row">
        <button className="worked" onClick={() => setOpen(false)} aria-expanded={true}>
          {running ? <span className="wpulse run-t">●</span> : null}
          {running ? "Working" : "Worked"}
          {durLabel && ` for ${durLabel}`}
          {tail}
          <span className="muted"> · {segAll.length} {segAll.length === 1 ? "step" : "steps"}</span>
          {cost && <span className="muted"> · {cost}</span>}
          <span className="wchev">▾</span>
        </button>
        {diff && onDiff && (
          <button className="wdiffl" onClick={() => onDiff(diff)} title={`Diff of turn ${runIndex ?? ""}`}>
            Diff
          </button>
        )}
      </div>
      <div className="wsteps">
        {(() => {
          let seenAgent = false;
          return trailSegments(items).map((g) => {
            if (Array.isArray(g)) {
              return <StepTrail key={g[0].id} items={g} kids={kids} now={now} live={running} row={stepRow} />;
            }
            if (g.kind === "agent" && g.text?.trim()) {
              const hide = seenAgent;
              seenAgent = true;
              return <ItemRow key={g.id} it={g} now={g.status === "started" ? now : undefined} hideMeta={hide} />;
            }
            return <Fragment key={g.id}>{stepRow(g)}</Fragment>;
          });
        })()}
      </div>
    </div>
  );
}

type RunBlockProps = { run?: ORun; items: OItem[]; now: number; after?: React.ReactNode; diff?: DiffNav | null; onDiff?: (d: DiffNav) => void; idle?: boolean; boxed?: boolean };
const sameItems = (a: OItem[], b: OItem[]) => a === b || (a.length === b.length && a.every((x, i) => x === b[i]));
const sameRun = (a?: ORun, b?: ORun) => a === b || (!!a && !!b && a.id === b.id && a.status === b.status && a.endedAt === b.endedAt && a.usage === b.usage);
const sameDiff = (a?: DiffNav | null, b?: DiffNav | null) => a === b || (!!a && !!b && a.run === b.run && a.label === b.label && a.from === b.from && a.to === b.to);
const blockLive = (p: RunBlockProps) => !p.idle && (p.run?.status === "running" || p.items.some((i) => i.status === "started"));
// The 1 s tick only matters while a block is live; settled blocks skip it.
const sameBlock = (a: RunBlockProps, b: RunBlockProps) =>
  sameRun(a.run, b.run) && sameItems(a.items, b.items) && a.after === b.after && sameDiff(a.diff, b.diff) && a.onDiff === b.onDiff && a.idle === b.idle && a.boxed === b.boxed && (a.now === b.now || !(blockLive(a) || blockLive(b)));
export const RunBlock = memo(RunBlockImpl, sameBlock);
function RunBlockImpl({ run, items, now, after, diff, onDiff, idle, boxed }: RunBlockProps) {
  // idle: the session is not running, so a run with no end record must not show as working.
  const running = !idle && (run?.status === "running" || items.some((i) => i.status === "started" && !i.bg));
  const { lead, users, work, final, beforeFinal, afterFinal, hasLaterAfterLastWork } = layoutRun(items, running);
  const firstPrompt = users.find((i) => i.by !== "schedule");
  const rest = items.filter((i) => i.kind !== "user" && i.by !== "user");
  const { kids } = scriptTree(work);
  const stepRow = (g: OItem) =>
    kids.has(g.id) ? <ScriptGroup it={g} kids={kids.get(g.id)!} now={now} /> : <ItemRow it={g} now={g.status === "started" ? now : undefined} />;
  const hl = useContext(HitCtx);
  const sel = useSelectCtx();
  const start = toMs(run?.startedAt) || toMs(items[0]?.startedAt);
  const end = run?.endedAt ? toMs(run.endedAt) : running ? now : toMs(items[items.length - 1]?.endedAt) || start;
  const took = start && end > start ? fmtDuration(end - start) : "";
  const tail = run?.status === "interrupted" ? " · stopped" : run?.status === "failed" ? " · failed" : "";
  const cost = run?.usage?.costUsd != null && run.status !== "running" ? fmtUsd(run.usage.costUsd) : "";
  const turnKey = run?.id || items[0]?.id || "turn";
  const bubble = (u0: OItem) => {
    if (u0.by === "schedule") {
      const schedTitle = wakeTitle(u0.text || "") || "Scheduled task";
      return (
        <div
          key={u0.id}
          className="wwake"
          data-iid={u0.id}
          data-turn-id={`u:${u0.id}`}
          data-turn-role="user"
          data-turn-group={turnKey}
          data-turn-speaker="Scheduled"
          data-turn-prompt={schedTitle}
          data-turn-time={clockOf(u0.startedAt)}
          title={u0.text}
        >
          <span className="wwake-t">{schedTitle}</span>
          {u0.wakeRuns && <span className="wwake-n"> · {u0.wakeRuns.n} runs since {new Date(u0.wakeRuns.since).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })}, same answer</span>}
        </div>
      );
    }
    const note = splitFileNote(u0.text || "");
    const u = note.files.length ? { ...u0, text: note.text, attachments: [...(u0.attachments || []), ...note.files] } : u0;
    const uPrompt = cleanMessageText(u.text || "").replace(/\s+/g, " ").trim().slice(0, 280);
    return (
    <div
      key={u.id}
      data-turn-id={`u:${u.id}`}
      data-turn-role="user"
      data-turn-group={turnKey}
      data-turn-speaker={u.by === "peer" ? "Peer" : "You"}
      data-turn-prompt={uPrompt || (u.attachments?.length ? "Attached file" : "")}
      data-turn-snippet={uPrompt.slice(0, 120)}
      data-turn-time={clockOf(u.startedAt)}
    >
    <div className={`wu-wrap ${hl === u.id ? "whit" : ""} ${sel?.on ? "wsel-on" : ""} ${sel?.picked.has(u.id) ? "wsel-y" : ""}`} data-iid={u.id} onClick={sel?.on ? () => sel.toggle(u.id) : undefined}>
      <SelectBox id={u.id} />
      <div className="wu">
        {u.attachments && u.attachments.length > 0 && (
          <span className="wu-att">
            {u.attachments.map((x) => PLAYABLE(x.mime) ? (
              <span key={x.id} className="wu-media" title={x.name || x.mime}>
                {x.mime.startsWith("video/") ? <video src={x.url} controls preload="metadata" /> : <audio src={x.url} controls preload="metadata" />}
                <a href={x.url} target="_blank" rel="noopener" className="trunc">{x.name || "media"}</a>
              </span>
            ) : (
              <a key={x.id} href={x.url} target="_blank" rel="noopener" title={x.name || x.mime} className={IMAGE_TYPES.includes(x.mime) ? "" : "wu-file"}>
                {IMAGE_TYPES.includes(x.mime) ? <img src={x.url} alt={x.name || "attached image"} /> : <><b>{extOf(x.name || `.${x.mime.split("/")[1] || ""}`)}</b><span className="trunc">{x.name || "file"}</span></>}
              </a>
            ))}
          </span>
        )}
        <UserText text={u.text || ""} />
      </div>
      {!sel?.on && u.text?.trim() && <MsgCopy text={u.text} className="wu-cp" title="Copy this prompt" />}
    </div>
    <MsgMeta it={u} mine />
    </div>
    );
  };
  const workSegs = [...beforeFinal, ...afterFinal].filter((s): s is Extract<RunSeg, { kind: "work" }> => s.kind === "work");
  const singleWork = workSegs.length === 1;
  const lastWorkSeg = workSegs[workSegs.length - 1];
  const renderSeg = (seg: RunSeg) => {
    if (seg.kind === "user") return bubble(seg.item);
    if (seg.kind === "bang") return <UserShell key={seg.item.id} it={seg.item} />;
    const isLast = seg === lastWorkSeg;
    const segHasRunning = !idle && seg.items.some((i) => (i.status === "started" && !i.bg) || !!kids.get(i.id)?.some((k) => k.status === "started" && !k.bg));
    const segRunning = segHasRunning || (running && isLast && !hasLaterAfterLastWork);
    return (
      <WorkGroup
        key={seg.items[0].id}
        items={seg.items}
        kids={kids}
        now={now}
        running={segRunning}
        took={singleWork ? took : undefined}
        tail={isLast ? tail : ""}
        cost={isLast ? cost : ""}
        diff={isLast ? diff : null}
        onDiff={isLast ? onDiff : undefined}
        runIndex={run?.index}
        stepRow={stepRow}
      />
    );
  };
  const chatAgent = useContext(ChatAgentCtx);
  const turnSpeaker = agentName(chatAgent || agentKey(items[0]?.threadId || ""));
  const schedUser = users.find((u) => u.by === "schedule");
  const leadCmd = lead[0] || items.find((i) => i.by === "user");
  const rawPrompt = firstPrompt
    ? cleanPromptSnippet(firstPrompt.text || "", 280) || (firstPrompt.attachments?.length ? "Attached file" : "")
    : schedUser
      ? wakeTitle(schedUser.text || "") || "Scheduled task"
      : leadCmd
        ? cleanPromptSnippet(leadCmd.command || leadCmd.text || "", 280) || "Command"
        : run?.prompt
          ? cleanPromptSnippet(run.prompt, 280)
          : "";
  const turnPrompt = rawPrompt || (schedUser ? "Scheduled task" : leadCmd ? "Command" : "Turn");
  const lastAgent = final || [...rest].reverse().find((i) => i.kind === "agent" && i.text?.trim());
  const firstErr = rest.find((i) => i.kind === "error" && i.text?.trim());
  const turnReply = stripMarkdownSnippet(lastAgent?.text || firstErr?.text || "", 180);
  const turnStatus: "need" | "err" | "run" | "ok" = items.some((i) => isAsk(i) && i.status === "started")
    ? "need"
    : running
      ? "run"
      : run?.status === "failed" || items.some((i) => i.kind === "error")
        ? "err"
        : "ok";
  const turnTime = clockOf(run?.startedAt || items[0]?.startedAt);
  const Box = boxed ? "div" : Fragment;
  const boxProps = boxed
    ? {
        className: `wrun${running || (!!hl && items.some((i) => i.id === hl)) ? " wrun-live" : ""}`,
        "data-turn-id": `run:${run?.id || items[0]?.id || "turn"}`,
        "data-turn-role": "turn",
        "data-turn-prompt": turnPrompt,
        "data-turn-reply": turnReply,
        "data-turn-time": turnTime,
        "data-turn-status": turnStatus,
        "data-turn-steps": String(work.length),
        "data-turn-speaker": turnSpeaker,
      }
    : {};
  const lastBeforeFinal = beforeFinal[beforeFinal.length - 1];
  const finalHasPrevAgent = !!lastBeforeFinal && lastBeforeFinal.kind === "work" && lastBeforeFinal.items.some((i) => i.kind === "agent" && !!i.text?.trim());
  return (
    <Box {...boxProps}>
      <TurnGroupCtx.Provider value={turnKey}>
      {lead.map((b) => (
        <UserShell key={b.id} it={b} />
      ))}
      {users.map(bubble)}
      {beforeFinal.map(renderSeg)}
      {final && <ItemRow it={final} hideMeta={finalHasPrevAgent} />}
      {afterFinal.map(renderSeg)}
      {work.length === 0 && final && (cost || (diff && onDiff)) && (
        <div className="wrunmeta">
          {cost}
          {diff && onDiff && (
            <button className="wdiffl" onClick={() => onDiff(diff)}>
              Diff
            </button>
          )}
        </div>
      )}
      {after}
      </TurnGroupCtx.Provider>
    </Box>
  );
}

/** Items grouped per run, runs in order; items without a run form their own block. */
export function blocksOf(list: OItem[], runList: ORun[]): { key: string; run?: ORun; items: OItem[] }[] {
  const byRun = new Map<string, OItem[]>();
  const order: string[] = [];
  const items = [...list].sort((a, b) => toMs(a.startedAt) - toMs(b.startedAt));
  for (const i of items) {
    const k = i.runId || "";
    if (!byRun.has(k)) {
      byRun.set(k, []);
      order.push(k);
    }
    byRun.get(k)!.push(i);
  }
  const runs = new Map(runList.map((r) => [r.id, r]));
  order.sort((a, b) => (runs.get(a)?.index ?? 1e9) - (runs.get(b)?.index ?? 1e9) || toMs(byRun.get(a)![0].startedAt) - toMs(byRun.get(b)![0].startedAt));
  return foldWakeRepeats(order.map((k) => ({ key: k || "_", run: runs.get(k), items: byRun.get(k)! })));
}

type Block = { key: string; run?: ORun; items: OItem[] };
const wakeOf = (b: Block) => b.items.find((i) => i.kind === "user" && i.by === "schedule");
const answerOf = (b: Block) => [...b.items].reverse().find((i) => i.kind === "agent")?.text?.trim() || "";

// Back-to-back runs of one scheduled task with the same answer show as the newest run plus a count.
function foldWakeRepeats(blocks: Block[]): Block[] {
  const out: Block[] = [];
  for (const b of blocks) {
    const prev = out[out.length - 1];
    const w = wakeOf(b), pw = prev && wakeOf(prev);
    if (w && pw && b.run?.status !== "running" && w.text === pw.text && answerOf(b) && answerOf(b) === answerOf(prev)) {
      const since = pw.wakeRuns?.since ?? toMs(prev.run?.startedAt ?? pw.startedAt);
      const n = (pw.wakeRuns?.n ?? 1) + 1;
      out[out.length - 1] = { ...b, items: b.items.map((i) => (i === w ? { ...i, wakeRuns: { n, since } } : i)) };
      continue;
    }
    out.push(b);
  }
  return out;
}

// "Scheduled task: X watch (long instructions…)" shows as "Scheduled task: X watch"; the tooltip keeps all of it.
function wakeTitle(t: string): string {
  const head = t.indexOf(": ");
  const body = head > 0 ? t.slice(head + 2) : t;
  const cut = body.search(/ \(|\. /);
  const short = cut >= 8 ? body.slice(0, cut) : body;
  return (head > 0 ? t.slice(0, head + 2) : "") + (short.length > 80 ? short.slice(0, 80) + "…" : short);
}

type KidState = "need" | "run" | "done" | "err" | "closed";
export function kidState(c: OThread, needIds: Set<string>): KidState {
  if (needIds.has(c.id) || c.status === "waiting") return "need";
  if (c.status === "running" || c.status === "starting") return "run";
  if (c.status === "error") return "err";
  return c.status === "closed" ? "closed" : "done";
}
export const KID_DOT: Record<KidState, string> = { need: "var(--need)", run: "var(--run)", done: "var(--ok)", err: "var(--err)", closed: "var(--line-2)" };
const KID_LABEL: Record<KidState, string> = { need: "Needs you", run: "Working", done: "Done", err: "Error", closed: "Closed" };
const kidTime = (c: OThread, st: KidState, now: number) => {
  const a = toMs(c.createdAt);
  const b = st === "run" || st === "need" ? now : toMs(c.updatedAt);
  return a && b > a ? fmtDuration(b - a) : "";
};

function KidRow({ c, kids, needIds, now, depth }: { c: OThread; kids: Map<string, OThread[]>; needIds: Set<string>; now: number; depth: number }) {
  const st = kidState(c, needIds);
  const grand = depth < 3 ? kids.get(c.id) || [] : [];
  return (
    <>
      <Link to={`/w/${encodeURIComponent(c.id)}`} className={`wkid ${depth > 1 ? "deep" : ""}`} style={depth > 1 ? { paddingLeft: 12 + (depth - 1) * 18 } : undefined}>
        <span className={`wdot ${st === "run" || st === "need" ? "wpulse" : ""}`} style={{ background: KID_DOT[st] }} aria-hidden />
        <span className="nm">
          {depth > 1 && <span className="muted">↳ </span>}
          {c.title}
          <small>{WORKSPACE_LABEL[workspaceOf(c)]}</small>
        </span>
        <span className={`wag ${agentCls(c.agent)} wagl`}>{agentLabel(c.agent)}</span>
        <span className="tm">{kidTime(c, st, now)}</span>
        <span className={`kst ${st}`}>{KID_LABEL[st]}</span>
      </Link>
      {grand.map((g) => (
        <KidRow key={g.id} c={g} kids={kids} needIds={needIds} now={now} depth={depth + 1} />
      ))}
    </>
  );
}

export function SubagentCard({ list, kids, needIds, now }: { list: OThread[]; kids: Map<string, OThread[]>; needIds: Set<string>; now: number }) {
  const [open, setOpen] = useState(true);
  const states = list.map((c) => kidState(c, needIds));
  const n = (k: KidState[]) => states.filter((s) => k.includes(s)).length;
  const done = n(["done", "closed"]);
  const need = n(["need", "err"]);
  const run = n(["run"]);
  const meta = [done && `${done} done`, need && `${need} ${need === 1 ? "needs" : "need"} you`, run && `${run} running`].filter(Boolean).join(" · ");
  const start = Math.min(...list.map((c) => toMs(c.createdAt) || now));
  const end = run || need ? now : Math.max(...list.map((c) => toMs(c.updatedAt)));
  return (
    <div className="wsub" role="group" aria-label={`${list.length} subagents`}>
      <button className="wsub-h" onClick={() => setOpen(!open)} aria-expanded={open}>
        <span className="wstack" aria-hidden>
          {list.slice(0, 5).map((c) => (
            <i key={c.id} style={{ background: agentVar(c.agent) }} />
          ))}
        </span>
        <span className="x">
          <b>
            {list.length} {list.length === 1 ? "subagent" : "subagents"}
          </b>
          <small>{meta}</small>
        </span>
        <span className="tm">
          {end > start ? fmtDuration(end - start) : ""} {open ? "▾" : "▸"}
        </span>
      </button>
      {open && list.map((c) => <KidRow key={c.id} c={c} kids={kids} needIds={needIds} now={now} depth={1} />)}
    </div>
  );
}

export function useTick(on: boolean, ms = 1000) {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!on) return;
    const t = window.setInterval(() => setNow(Date.now()), ms);
    return () => window.clearInterval(t);
  }, [on, ms]);
  return now;
}

