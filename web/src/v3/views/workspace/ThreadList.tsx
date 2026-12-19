import { AgentIcon } from "../../components/AgentIcon";
// Left column: Cursor Native sidebar with primary navigation, workspace folders, and calm thread rows.
import { ListHideBtn } from "./barToggles";
import { createContext, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Link, useLocation, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { showToast } from "../../../app/toast";
import { fmtAgo, fmtUsd, shortCwd } from "../../../lib/format";
import { pinThread, settleThread, snoozeThread, useOrch } from "../../api/orch";
import { typing, useShell } from "../../ctx";
import { overlayOpen } from "../../keys";
import { GROUPS, accountOf, profileOf, type WRow, type WTree } from "./rows";
import { rowThreadStatus, STATUS_META } from "./threadStatus";
import { agentKey } from "../../components/AgentIcon";
import { loadOlderThreads, loadThreads, useV3 } from "../../live";
import { v3 } from "../../api/client";
import { ChipRow, groupHits, hitHref, markedTerms, SessionHitRow, typedChips, useTitleOf, useTranscriptSearch, withoutChips } from "./search";
import { UsageMini } from "../../components/Usage";
import { useFleet } from "../../api/fleet";
import { FoldHead, useFold } from "../../components/fold";
import { BgAll } from "./bgtasks";
import { useNeedsYou } from "../../api/needsYou";
import { useReviewCount } from "../../api/board";
import { useTheme } from "../../../app/prefs";
import { onTitlebarDoubleClick, onTitlebarMouseDown } from "../../macDrag";
import { NavIcon } from "../../components/NavIcon";
import { seedNewThread } from "./NewThread";
import { buildWorkspaceView, sliceWorkspaceRows, WORKSPACE_SHOWN, workspaceLabel, type WorkspaceGroup } from "./workspaceGroups";

const HOUR = 3600_000;
export function tomorrowAt9(now = Date.now()): number {
  const d = new Date(now);
  d.setDate(d.getDate() + 1);
  d.setHours(9, 0, 0, 0);
  return d.getTime();
}
const fmtUntil = (ms: number) => {
  const d = new Date(ms);
  const hm = d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  return d.toDateString() === new Date().toDateString() ? hm : `${d.toLocaleDateString([], { weekday: "short" })} ${hm}`;
};

export type RowAction = "pin" | "settle" | "snooze1h" | "snoozeTomorrow" | "unsnooze";
// Terminal threads keep pin, done and snooze in the daemon (POST /api/v3/mark) for the thread and its sessions.
async function watchedAction(r: WRow, a: RowAction) {
  const ids = [r.id, ...(r.watched?.thread?.sessions || [])];
  const settle = settleLabel(r) === "Settle";
  const was = r.snoozedUntil || 0;
  const send = (b: { pinned?: boolean; settled?: boolean; snoozedUntil?: number }) => v3.mark({ ids, ...b }).then(() => loadThreads());
  try {
    let done: string, undo: () => Promise<unknown>;
    if (a === "pin") {
      await send({ pinned: !r.pinned });
      done = r.pinned ? "Unpinned" : "Pinned";
      undo = () => send({ pinned: !!r.pinned });
    } else if (a === "settle") {
      await send({ settled: settle });
      done = settle ? "Marked done" : "Back in Ready";
      undo = () => send({ settled: !settle });
    } else {
      const until = a === "snooze1h" ? Date.now() + HOUR : a === "snoozeTomorrow" ? tomorrowAt9() : 0;
      await send({ snoozedUntil: until });
      done = until ? `Snoozed until ${fmtUntil(until)}` : "Unsnoozed";
      undo = () => send({ snoozedUntil: was });
    }
    const run = () => void undo().catch((e: Error) => showToast("Could not undo", e.message, { kind: "alert" }));
    lastUndo = { run, until: Date.now() + 8000 };
    showToast(`${done}: ${r.title}`, undefined, { action: "Undo (u)", onClick: () => ((lastUndo = null), run()) });
  } catch (e) {
    showToast("Could not update the thread", (e as Error).message, { kind: "alert" });
  }
}

export async function rowAction(r: WRow, a: RowAction) {
  const t = r.driven;
  if (!t) return r.peer ? showToast("This thread runs on another machine", "Pin, done and snooze work only for threads on this machine.") : watchedAction(r, a);
  const settle = settleLabel(r) === "Settle";
  const was = r.snoozedUntil || 0;
  try {
    let done: string, undo: () => Promise<unknown>;
    if (a === "pin") {
      await pinThread(t.id, !t.pinned);
      done = t.pinned ? "Unpinned" : "Pinned";
      undo = () => pinThread(t.id, !!t.pinned);
    } else if (a === "settle") {
      await settleThread(t.id, settle);
      done = settle ? "Settled" : "Unsettled";
      undo = () => settleThread(t.id, !settle);
    } else {
      const until = a === "snooze1h" ? Date.now() + HOUR : a === "snoozeTomorrow" ? tomorrowAt9() : 0;
      await snoozeThread(t.id, until);
      done = until ? `Snoozed until ${fmtUntil(until)}` : "Unsnoozed";
      undo = () => snoozeThread(t.id, was);
    }
    const run = () => void undo().catch((e: Error) => showToast("Could not undo", e.message, { kind: "alert" }));
    lastUndo = { run, until: Date.now() + 8000 };
    showToast(`${done}: ${r.title}`, undefined, { action: "Undo (u)", onClick: () => ((lastUndo = null), run()) });
  } catch (e) {
    showToast("Could not update the thread", (e as Error).message, { kind: "alert" });
  }
}
// The last row action, for the u key while its toast shows.
let lastUndo: { run: () => void; until: number } | null = null;
// Settle on a settled (not snoozed) row means unsettle.
const settleLabel = (r: WRow) => (r.group === "settled" && !r.snoozedUntil && !(r.mode === "watched" && !r.watched?.thread?.mark?.settledAt) ? "Unsettle" : "Settle");

function PinIcon() {
  return (
    <svg className="wpin" viewBox="0 0 16 16" width="12" height="12" aria-label="Pinned" role="img">
      <path d="M10.5 1.5 14.5 5.5 12 6.5 9.5 9 9.8 12.2 8.6 13.4 5.8 10.2 2.5 13.5 2.5 13.5 5.8 10.2 2.6 7.4 3.8 6.2 7 6.5 9.5 4z" fill="currentColor" />
    </svg>
  );
}

// The group already says Needs you or Working; a row only adds what the group does not.
function noteOf(r: WRow): { text: string; cls: string } | null {
  if (r.snoozedUntil) return { text: `until ${fmtUntil(r.snoozedUntil)}`, cls: "mute" };
  if (r.note) return { text: r.note, cls: "mute" };
  if (r.status === "Error") return { text: "Error", cls: "err" };
  if (r.status === "Subagent needs you" || r.status === "Subagents running" || r.status === "Starting") return { text: r.status, cls: "" };
  const s = r.watched?.session;
  const n = s && s.state !== "completed" && s.state !== "abandoned" ? s.cliQueued || 0 : 0;
  if (n > 0) return { text: `${n} queued`, cls: "" };
  const bg = s && s.state !== "completed" && s.state !== "abandoned" ? s.bgRunning?.length || 0 : 0;
  if (bg > 0) return { text: `${bg} in background`, cls: "" };
  return null;
}
const ageOf = (r: WRow) => {
  const at = r.at || r.watched?.sinceAt || r.created || 0;
  return at && Date.now() - at < 5000 ? "now" : at ? fmtAgo(at, "") : "";
};
const dotCls = (r: WRow) => STATUS_META[rowThreadStatus(r)].dotCls;
const TOKEN_SHORT: Record<string, string> = { "Subagent needs you": "Subagent", "Subagents running": "Subagents" };
const DOT_LABEL: Record<string, string> = { need: "Needs you", run: "Working", err: "Error", ready: "Ready to review", done: "Done" };

/** One quiet full-width row that reveals more: same look and wording rule for every "show more" in the list. */
function MoreRow({ label, hint, title, onClick, to, disabled, expanded, nested }: { label: string; hint?: string; title?: string; onClick?: () => void; to?: string; disabled?: boolean; expanded?: boolean; nested?: boolean }) {
  const inner = (
    <>
      <span>{label}</span>
      {hint && <span className="sb-more-h">{hint}</span>}
    </>
  );
  const cls = `sb-more ${nested ? "nested" : ""}`;
  if (to) return <Link className={cls} to={to} title={title}>{inner}</Link>;
  return (
    <button type="button" className={cls} onClick={onClick} disabled={disabled} aria-expanded={expanded} title={title}>
      {inner}
    </button>
  );
}

const PLACE: Record<string, string> = { "claude-desktop": "Desktop", "codex-desktop": "Desktop", "local-agent": "Desktop", cli: "Terminal", "sdk-cli": "SDK", "sdk-ts": "SDK", "sdk-py": "SDK" };

/** Where a thread runs, in a word or two; a session that moved shows its path, for example "Desktop → Terminal". */
export function placeText(r: { driven?: unknown; watched?: { session?: { entrypoint?: string; places?: string[] } } }): string {
  if (r.driven) return ""; // the same word on every driven row told nothing
  const s = r.watched?.session;
  const steps = (s?.places || []).map((p) => PLACE[p] || p);
  if (steps.length > 1) return steps.slice(-3).join(" → ");
  return PLACE[s?.entrypoint || ""] || "";
}

export function TermIcon() {
  return (
    <svg className="wtermic" viewBox="0 0 16 16" width="12" height="12" aria-label="Runs in a terminal" role="img">
      <rect x="1.5" y="2.5" width="13" height="11" rx="2" fill="none" stroke="currentColor" strokeWidth="1.3" />
      <path d="M4.5 6.2 6.8 8 4.5 9.8M8.2 10h3.3" fill="none" stroke="currentColor" strokeWidth="1.3" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

const CostCtx = createContext<Map<string, number>>(new Map());

const enc = encodeURIComponent;
/** Opens id next to the open thread; false when no other thread is open. */
function useOpenBeside(): (id: string) => boolean {
  const { threadId } = useParams();
  const nav = useNavigate();
  return (id) => {
    if (!threadId || threadId === id) return false;
    if (!window.matchMedia("(min-width:1200px)").matches) {
      showToast("The window is too narrow", "Two threads side by side need a window at least 1200 px wide.");
      return true;
    }
    nav(`/w/${enc(threadId)}?beside=${enc(id)}`);
    return true;
  };
}

function RowBtn({ r, sel, child, inProj, inPinned, onMenu }: { r: WRow; sel: boolean; child?: boolean; inProj?: boolean; inPinned?: boolean; onMenu: (r: WRow, x: number, y: number, anchor?: HTMLElement) => void }) {
  const cost = useContext(CostCtx).get(r.id);
  const note = noteOf(r);
  const dc = dotCls(r);
  const menuBtn = !r.peer ? (
    <button
      className="sb-dots"
      aria-label={`Actions for ${r.title}`}
      aria-haspopup="menu"
      onClick={(e) => {
        e.preventDefault();
        e.stopPropagation();
        const b = e.currentTarget.getBoundingClientRect();
        onMenu(r, b.right, b.bottom + 4, e.currentTarget);
      }}
    >
      ⋯
    </button>
  ) : null;
  const ctx = (e: React.MouseEvent) => {
    if (r.peer) return;
    e.preventDefault();
    onMenu(r, e.clientX, e.clientY);
  };
  const status = r.snoozedUntil ? `Snoozed until ${fmtUntil(r.snoozedUntil)}` : r.status;
  const [sp] = useSearchParams();
  const openBeside = useOpenBeside();
  const rid = r.openId || r.id;
  const keep = sp.get("beside");
  const to = keep && keep !== rid ? `/w/${enc(rid)}?beside=${enc(keep)}` : `/w/${enc(rid)}`;
  const noTr = !!r.watched?.thread?.noTranscript;
  const tok = note ? { text: TOKEN_SHORT[note.text] || note.text, full: note.text, cls: note.cls === "err" ? "err" : /needs you/i.test(note.text) ? "need" : "mute" } : cost != null && cost >= 0.1 ? { text: fmtUsd(cost), full: "Spent in this thread", cls: "cost" } : null;
  const place = placeText(r);
  const wsName = workspaceLabel(r);
  const tipParts = [
    r.title,
    status,
    wsName,
    r.branch || "",
    r.machine || "",
    profileOf(r) ? [profileOf(r), accountOf(r)].filter(Boolean).join(" · ") : "",
    place && place !== "Terminal" ? place : "",
    tok ? tok.full : "",
    sel ? "" : "⌥-click opens beside",
  ].filter(Boolean);
  return (
    <div className={`wth-w sb-w ${child ? "wsubrow" : ""} ${noTr ? "wnotr" : ""} ${!r.peer ? "has-menu" : ""} ${inProj && r.group === "settled" && !sel ? "wrecede" : ""}`}>
      <Link to={to} className={`sb-row ${child ? "child" : ""} ${r.group === "need" ? "need" : ""}`} role="option" aria-selected={sel} data-id={r.id} onContextMenu={ctx} onClick={(e) => e.altKey && openBeside(rid) && e.preventDefault()} title={tipParts.join(" · ")}>
        <span className="sb-dot-slot">
          <span className={`sb-dot ${dc} ${dc === "run" ? "wpulse" : ""}`} role="img" title={DOT_LABEL[dc]} aria-label={DOT_LABEL[dc]} />
        </span>
        <span className="sb-ti">
          {child && <AgentIcon agent={r.agent} size={14} />}
          {r.pinned && !inPinned && <PinIcon />}
          <span className="sb-ti-t">{r.title}</span>
        </span>
        {tok && (tok.cls === "need" || tok.cls === "err") && <span className={`sb-tok ${tok.cls}`} title={tok.full}>{tok.text}</span>}
        <span className="sb-t">{ageOf(r)}</span>
      </Link>
      {menuBtn}
    </div>
  );
}

function Subtree({ r, tree, sel, depth, open, setOpen, onMenu, inProj, inPinned }: { r: WRow; tree: WTree; sel?: string; depth: number; open: Set<string>; setOpen: (id: string) => void; onMenu: (r: WRow, x: number, y: number, a?: HTMLElement) => void; inProj?: boolean; inPinned?: boolean }) {
  const kids = depth < 3 ? tree.kids.get(r.id) || [] : [];
  const expanded = open.has(r.id) || kids.length <= 3 || r.id === sel;
  // Collapsed: still show children that need you and the open thread's branch.
  const inSel = (k: WRow): boolean => k.id === sel || (tree.kids.get(k.id) || []).some(inSel);
  const shown = expanded ? kids : kids.filter((k) => k.group === "need" || inSel(k));
  const hidden = kids.length - shown.length;
  return (
    <>
      <RowBtn r={r} sel={r.id === sel || (!!r.openId && r.openId === sel)} child={depth > 0} inProj={inProj} inPinned={inPinned} onMenu={onMenu} />
      {kids.length > 0 && (
        <div className="sb-kids" role="group" aria-label={`Subagents of ${r.title}`}>
          {shown.map((k) => (
            <Subtree key={k.id} r={k} tree={tree} sel={sel} depth={depth + 1} open={open} setOpen={setOpen} onMenu={onMenu} />
          ))}
          {kids.length > 3 && (
            <MoreRow nested expanded={expanded} onClick={() => setOpen(r.id)} label={expanded ? "Show less" : `Show ${hidden} more ${hidden === 1 ? "subagent" : "subagents"}`} />
          )}
        </div>
      )}
    </>
  );
}

function RowMenu({ r, x, y, onClose }: { r: WRow; x: number; y: number; onClose: () => void }) {
  const ref = useRef<HTMLDivElement>(null);
  const [pos, setPos] = useState({ left: x, top: y });
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const w = el.offsetWidth;
    const h = el.offsetHeight;
    setPos({ left: Math.max(8, Math.min(x - w, window.innerWidth - w - 8)), top: Math.max(8, Math.min(y, window.innerHeight - h - 8)) });
    el.querySelector<HTMLButtonElement>("button")?.focus();
  }, [x, y]);
  useEffect(() => {
    const down = (e: MouseEvent) => {
      if (!ref.current?.contains(e.target as Node)) onClose();
    };
    const key = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("mousedown", down);
    window.addEventListener("keydown", key);
    window.addEventListener("resize", onClose);
    return () => {
      window.removeEventListener("mousedown", down);
      window.removeEventListener("keydown", key);
      window.removeEventListener("resize", onClose);
    };
  }, [onClose]);
  const act = (a: RowAction) => {
    onClose();
    void rowAction(r, a);
  };
  const { threadId } = useParams();
  const openBeside = useOpenBeside();
  const navTo = useNavigate();
  const rid = r.openId || r.id;
  const asTask = () => {
    onClose();
    const q = new URLSearchParams({ new: "1", title: r.title, body: `Follow-up of the thread "${r.title}" (${rid}).` });
    if (r.cwd) q.set("cwd", r.cwd);
    navTo(`/tasks?${q}`);
  };
  return (
    <div className="wmenu" role="menu" ref={ref} style={pos} aria-label={`Actions for ${r.title}`}>
      <button role="menuitem" onClick={asTask}>
        Add as task…
      </button>
      {threadId && threadId !== rid && (
        <button role="menuitem" onClick={() => (onClose(), openBeside(rid))}>
          Open beside <span className="kbd">⌥ click</span>
        </button>
      )}
      <button role="menuitem" onClick={() => act("pin")}>
        {r.pinned ? "Unpin" : "Pin"} <span className="kbd">p</span>
      </button>
      <button role="menuitem" onClick={() => act("settle")}>
        {settleLabel(r)} <span className="kbd">e</span>
      </button>
      <div className="sep" />
      <div className="lbl">Snooze</div>
      <button role="menuitem" onClick={() => act("snooze1h")}>
        For 1 hour <span className="kbd">z</span>
      </button>
      <button role="menuitem" onClick={() => act("snoozeTomorrow")}>
        Until tomorrow 9:00
      </button>
      {r.snoozedUntil && (
        <button role="menuitem" onClick={() => act("unsnooze")}>
          Clear snooze
        </button>
      )}
    </div>
  );
}

const SETTLED_SHOWN = 8;
const SETTLED_PAGE = 15;
const OLDER_PAGE = 200;

/** Rows whose own text or any descendant matches q; typed agent: and repo: chips filter too. */
function filterTree(tree: WTree, q: string): WTree {
  const k = withoutChips(q).toLowerCase();
  const chips = typedChips(q).filter((c) => c.key === "agent" || c.key === "repo");
  if (!k && !chips.length) return tree;
  const hit = (r: WRow) =>
    (!k || `${r.title} ${r.repo} ${r.branch} ${r.agent}`.toLowerCase().includes(k)) &&
    chips.every((c) => (c.key === "agent" ? agentKey(r.agent) === agentKey(c.value) : (r.repo || "").toLowerCase() === c.value));
  const memo = new Map<string, boolean>();
  const keep = (r: WRow, d = 0): boolean => {
    if (memo.has(r.id)) return memo.get(r.id)!;
    const v = hit(r) || (d < 4 && (tree.kids.get(r.id) || []).some((c) => keep(c, d + 1)));
    memo.set(r.id, v);
    return v;
  };
  const top = new Map([...tree.top].map(([g, list]) => [g, list.filter((r) => keep(r))]));
  const kids = new Map([...tree.kids].map(([id, list]) => [id, list.filter((r) => keep(r))]));
  return { top, kids };
}

/** A watched session with no message (an empty Cursor "New Agent", for one) is noise in the list. */
const isEmptyRow = (r: WRow) => r.mode === "watched" && r.watched?.session?.messageCount === 0 && (r.watched.thread?.sessions?.length ?? 1) <= 1;

function dropEmpty(tree: WTree, keep: string | undefined): { tree: WTree; n: number } {
  let n = 0;
  const top = new Map(
    [...tree.top].map(([g, list]) => [
      g,
      list.filter((r) => {
        const drop = g !== "need" && g !== "working" && isEmptyRow(r) && r.id !== keep;
        if (drop) n++;
        return !drop;
      }),
    ]),
  );
  return { tree: { top, kids: tree.kids }, n };
}

/** Rows of one machine only; "" keeps all. Local rows have no machine field. */
function byMachine(tree: WTree, m: string, self: string): WTree {
  if (!m) return tree;
  const keep = (r: WRow) => (r.machine || self) === m;
  return { top: new Map([...tree.top].map(([g, list]) => [g, list.filter(keep)])), kids: tree.kids };
}

/** Sample view only (?mock=1&sbdemo=1): clones done rows so every "show more" row appears. */
function demoTree(tree: WTree): WTree {
  const top = new Map(tree.top);
  const done = top.get("settled") || [];
  const extra = done.length ? Array.from({ length: 24 }, (_, i) => ({ ...done[i % done.length], id: `${done[i % done.length].id}~d${i}`, title: `${done[i % done.length].title} (${i + 1})` })) : [];
  top.set("settled", [...done, ...extra]);
  return { top, kids: tree.kids };
}

const TRANSCRIPT_SHOWN = 20;

function FolderIcon({ open }: { open: boolean }) {
  return open ? (
    <svg className="sb-ws-ic open" viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M2 12V4.5A1.5 1.5 0 0 1 3.5 3h2.8l1.3 1.5h4.4A1.5 1.5 0 0 1 13.5 6v1" />
      <path d="M2 12 3.4 7.6A1 1 0 0 1 4.35 7h9.55a.8.8 0 0 1 .76 1.04L13.3 12.1A1.2 1.2 0 0 1 12.16 13H3a1 1 0 0 1-1-1z" />
    </svg>
  ) : (
    <svg className="sb-ws-ic" viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M2 4.5A1.5 1.5 0 0 1 3.5 3h3l1.3 1.5h4.7A1.5 1.5 0 0 1 14 6v5.5A1.5 1.5 0 0 1 12.5 13h-9A1.5 1.5 0 0 1 2 11.5z" />
    </svg>
  );
}

function WorkspaceFolder({ w, index, sel, q, tree, open, setOpen, onMenu }: { w: WorkspaceGroup; index: number; sel?: string; q: string; tree: WTree; open: Set<string>; setOpen: (id: string) => void; onMenu: (r: WRow, x: number, y: number, a?: HTMLElement) => void }) {
  const nav = useNavigate();
  const [more, setMore] = useState(false);
  const keep = w.rows.filter((r) => !!sel && (r.id === sel || r.openId === sel));
  const defClosed = !w.dot && !w.hasReady && !keep.length && index >= 4;
  const [stored, toggle] = useFold(`threads:ws:${w.key}`, defClosed);
  const closed = stored && !q;
  const { shown, hidden } = sliceWorkspaceRows(w.rows, sel, more, !!q);
  const visible = closed ? keep : shown;
  const isOpen = !closed && visible.length > 0;
  return (
    <div className={`wgrp-w sb-ws-grp ${closed ? "fold-c" : ""}${isOpen ? " is-open" : ""}`}>
      <div className={`sb-ws-head${!w.peer && w.cwd ? " has-new" : ""}`}>
        <button
          type="button"
          className="sb-ws-btn"
          aria-expanded={!closed}
          onClick={toggle}
          title={w.cwd ? shortCwd(w.cwd) : w.name}
        >
          <FolderIcon open={!closed} />
          <span className="sb-ws-name">{w.name}</span>
          {w.sub && <span className="sb-ws-sub">{w.sub}</span>}
          {w.dot && <span className={`sb-dot ${w.dot} ${w.dot === "run" ? "wpulse" : ""}`} role="img" title={DOT_LABEL[w.dot]} aria-label={DOT_LABEL[w.dot]} />}
          {closed && <span className="sb-ws-cnt">{w.rows.length}</span>}
        </button>
        {!w.peer && w.cwd && (
          <button
            type="button"
            className="sb-ws-new"
            aria-label={`New chat in ${w.name}`}
            title={`New chat in ${w.name}`}
            onClick={(e) => {
              e.stopPropagation();
              seedNewThread(w.cwd!, "");
              nav("/w/new");
            }}
          >
            +
          </button>
        )}
      </div>
      {visible.length > 0 && (
        <div className="sb-ws-rows">
          {visible.map((r) => (
            <Subtree key={r.id} r={r} tree={tree} sel={sel} depth={0} open={open} setOpen={setOpen} onMenu={onMenu} inProj />
          ))}
          {!closed && hidden > 0 && <MoreRow onClick={() => setMore(true)} label="More" title={`Show ${hidden} more threads`} />}
          {!closed && more && !q && w.rows.length > WORKSPACE_SHOWN + 1 && <MoreRow onClick={() => setMore(false)} label="Show less" />}
        </div>
      )}
    </div>
  );
}

/** A thread group whose header folds it; closed keeps the open thread in view. A filter opens every group. */
function Group({ gkey, foldKey, label, count, filtering, keep, defClosed, forceOpen, children }: { gkey: string; foldKey?: string; label: React.ReactNode; count: number; filtering: boolean; keep: WRow[]; defClosed?: boolean; forceOpen?: boolean; children: (only: WRow[] | null) => React.ReactNode }) {
  const [stored, toggle] = useFold(`threads:${foldKey || gkey}`, defClosed);
  const closed = stored && !filtering && !forceOpen;
  return (
    <div className={`wgrp-w sb-gw ${closed ? "fold-c" : ""}`}>
      <div className={`sb-grp ${gkey}`}>
        <FoldHead closed={closed} onToggle={toggle} className="sb-gh">
          <span className="sb-gl">{label}</span>
          <span className="sb-gn">{count}</span>
        </FoldHead>
      </div>
      {children(closed ? keep : null)}
    </div>
  );
}

export function ThreadList({ rows, tree, sel, notice, liveLabel }: { rows: WRow[]; tree: WTree; sel?: string; notice?: React.ReactNode; liveLabel: string }) {
  const [menu, setMenu] = useState<{ r: WRow; x: number; y: number; anchor?: HTMLElement } | null>(null);
  const [open, setOpenSet] = useState<Set<string>>(new Set());
  const [q, setQ] = useState("");
  const [findOpen, setFindOpen] = useState(false);
  const findInputRef = useRef<HTMLInputElement>(null);
  const findToggleRef = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (findOpen) requestAnimationFrame(() => findInputRef.current?.focus());
  }, [findOpen]);
  const demo = import.meta.env.DEV && new URLSearchParams(window.location.search).get("sbdemo") === "1";
  const [settledShown, setSettledShown] = useState(demo ? 3 : SETTLED_SHOWN);
  const fleet = useFleet();
  const [onlyM, setOnlyM] = useState(() => {
    try {
      return localStorage.getItem("threads:machine") || "";
    } catch {
      return "";
    }
  });
  const pickM = (m: string) => {
    setOnlyM(m);
    try {
      localStorage.setItem("threads:machine", m);
    } catch {
      /* private mode */
    }
  };
  const [groupBy, setGroupBy] = useState<"state" | "workspace">(() => {
    try {
      return localStorage.getItem("threads:groupby:v2") === "state" ? "state" : "workspace";
    } catch {
      return "workspace";
    }
  });
  const pickGroupBy = (g: "state" | "workspace") => {
    setGroupBy(g);
    try {
      localStorage.setItem("threads:groupby:v2", g);
    } catch {
      /* private mode */
    }
  };
  const selfName = fleet.machines.find((m) => m.self)?.name || "";
  const mFilter = fleet.machines.length > 1 && fleet.machines.some((m) => m.name === onlyM) ? onlyM : "";
  const [showEmpty, setShowEmpty] = useState(() => {
    try {
      return localStorage.getItem("threads:empty") === "1";
    } catch {
      return false;
    }
  });
  const flipEmpty = () => {
    setShowEmpty(!showEmpty);
    try {
      localStorage.setItem("threads:empty", showEmpty ? "0" : "1");
    } catch {
      /* private mode */
    }
  };
  const mtree = useMemo(() => byMachine(tree, mFilter, selfName), [tree, mFilter, selfName]);
  const lean = useMemo(() => (showEmpty ? { tree: mtree, n: 0 } : dropEmpty(mtree, sel)), [mtree, showEmpty, sel]);
  const emptyN = useMemo(() => (showEmpty ? dropEmpty(mtree, sel).n : lean.n), [mtree, showEmpty, sel, lean.n]);
  const base = useMemo(() => (demo ? demoTree(lean.tree) : lean.tree), [demo, lean.tree]);
  const shown = useMemo(() => filterTree(base, q), [base, q]);
  const wsView = useMemo(() => (groupBy === "workspace" ? buildWorkspaceView(shown) : null), [groupBy, shown]);
  const active = (shown.top.get("need")?.length || 0) + (shown.top.get("working")?.length || 0) > 0;
  const nav = useNavigate();
  const v = useV3();
  const olderN = demo ? 400 : v.threadsOlder;
  const orch = useOrch();
  const orchStatus = orch.status;
  const ts = useTranscriptSearch(q);
  const titleOf = useTitleOf();
  const groups = useMemo(() => groupHits(ts.res?.hits || [], v.threadOf), [ts.res, v.threadOf]);
  const hrefOf = (g: (typeof groups)[number]) => hitHref(g.hits[0], markedTerms(g.hits), v.threadOf);
  const toggle = (id: string) =>
    setOpenSet((s) => {
      const n = new Set(s);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });
  const closeMenu = () => {
    menu?.anchor?.focus();
    setMenu(null);
  };

  // e settles, p pins, z snoozes the selected row for 1 hour (z again clears it).
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "u" && lastUndo && Date.now() < lastUndo.until && !typing(e) && !overlayOpen() && !e.metaKey && !e.ctrlKey && !e.altKey) {
        e.preventDefault();
        const u = lastUndo;
        lastUndo = null;
        u.run();
        return;
      }
      if (typing(e) || overlayOpen() || e.repeat || e.metaKey || e.ctrlKey || e.altKey || !["e", "p", "z"].includes(e.key)) return;
      const r = rows.find((x) => x.id === sel);
      if (!r) return;
      e.preventDefault();
      void rowAction(r, e.key === "p" ? "pin" : e.key === "e" ? "settle" : r.snoozedUntil ? "unsnooze" : "snooze1h");
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [rows, sel]);

  const total = GROUPS.reduce((n, g) => n + (shown.top.get(g.key) || []).length, 0);
  const ny = useNeedsYou();
  const reviewCount = useReviewCount();
  const [theme, toggleTheme] = useTheme();
  const shell = useShell();
  const loc = useLocation();
  const [mOpen, setMOpen] = useState(false);
  const mRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!mOpen) return;
    const down = (e: MouseEvent) => {
      if (!mRef.current?.contains(e.target as Node)) setMOpen(false);
    };
    const key = (e: KeyboardEvent) => {
      if (e.key === "Escape") setMOpen(false);
    };
    window.addEventListener("mousedown", down);
    window.addEventListener("keydown", key);
    return () => {
      window.removeEventListener("mousedown", down);
      window.removeEventListener("keydown", key);
    };
  }, [mOpen]);
  const machineLabel = !mFilter ? "All machines" : mFilter === selfName ? "This Mac" : mFilter;
  const needCount = ny.count;

  return (
    <CostCtx.Provider value={orch.costs}>
    <aside className="wlist-col sb-col" aria-label="Threads">
      <div className="cn-sb-safe" onMouseDown={onTitlebarMouseDown} onDoubleClick={onTitlebarDoubleClick}>
        {liveLabel && <small className="sb-live">{liveLabel}</small>}
        <span className="sp" />
        <button
          type="button"
          className="cn-icon-btn"
          onClick={toggleTheme}
          title={theme === "dark" ? "Switch to Light theme" : "Switch to Dark theme"}
          aria-label={theme === "dark" ? "Switch to Light theme" : "Switch to Dark theme"}
        >
          {theme === "dark" ? (
            <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
              <circle cx="8" cy="8" r="3.2" />
              <path d="M8 1.8v1.4M8 12.8v1.4M1.8 8h1.4M12.8 8h1.4M3.6 3.6l1 1M11.4 11.4l1 1M12.4 3.6l-1 1M4.6 11.4l-1 1" strokeLinecap="round" />
            </svg>
          ) : (
            <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
              <path d="M12.6 10.1A5.2 5.2 0 0 1 5.9 3.4a5.4 5.4 0 1 0 6.7 6.7Z" strokeLinecap="round" strokeLinejoin="round" />
            </svg>
          )}
        </button>
        <ListHideBtn />
      </div>
      <nav className="cn-sb-nav" aria-label="Primary navigation">
        <Link to="/w/new" className={`cn-sb-nav-row${loc.pathname === "/w/new" ? " is-active" : ""}`}>
          <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
            <path d="M11.2 2.4 13.6 4.8 6 12.4H3.6V10z" strokeLinejoin="round" />
          </svg>
          <span>New Chat</span>
        </Link>
        <Link to="/now" className="cn-sb-nav-row">
          <NavIcon name="now" strokeWidth={1.35} />
          <span>Now</span>
        </Link>
        <Link to="/needs" className="cn-sb-nav-row">
          <NavIcon name="needs" strokeWidth={1.35} />
          <span>Needs you</span>
          {needCount > 0 && <span className="cn-nav-badge">{needCount > 99 ? "99+" : needCount}</span>}
        </Link>
        <Link to="/tasks" className="cn-sb-nav-row">
          <NavIcon name="tasks" strokeWidth={1.35} />
          <span>Tasks</span>
          {reviewCount > 0 && <span className="cn-nav-badge">{reviewCount > 99 ? "99+" : reviewCount}</span>}
        </Link>
      </nav>
      <div className="sb-top">
        <div className="cn-sb-filters">
          {fleet.machines.length > 1 ? (
            <div className="cn-filter-wrap" ref={mRef}>
              <button
                type="button"
                className="cn-filter-btn"
                aria-haspopup="menu"
                aria-expanded={mOpen}
                onClick={() => setMOpen((v) => !v)}
                title="Filter by machine"
              >
                <span>{machineLabel}</span>
                <svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
                  <path d="M4.5 6.5 8 10l3.5-3.5" strokeLinecap="round" strokeLinejoin="round" />
                </svg>
              </button>
              {mOpen && (
                <div className="cn-filter-pop" role="menu" aria-label="Machine">
                  {[{ name: "", label: "All machines", off: false }, ...fleet.machines.map((m) => ({ name: m.name, label: m.self ? "This Mac" : m.name, off: m.status !== "online" }))].map((m) => (
                    <button
                      key={m.name || "all"}
                      type="button"
                      role="menuitemradio"
                      aria-checked={mFilter === m.name}
                      className={`cn-filter-opt${mFilter === m.name ? " is-active" : ""}${m.off ? " is-off" : ""}`}
                      onClick={() => {
                        pickM(m.name);
                        setMOpen(false);
                      }}
                    >
                      <span className={`cn-opt-dot${m.off ? " is-off" : ""}`} aria-hidden="true" />
                      <span>{m.label}</span>
                    </button>
                  ))}
                </div>
              )}
            </div>
          ) : (
            <button
              type="button"
              className="cn-group-btn"
              onClick={() => pickGroupBy(groupBy === "state" ? "workspace" : "state")}
              title={groupBy === "state" ? "Switch to By workspace" : "Switch to By state"}
            >
              {groupBy === "state" ? "By state" : "By workspace"}
            </button>
          )}
          <span className="sp" />
          {fleet.machines.length > 1 && (
            <button
              type="button"
              className="cn-group-btn"
              onClick={() => pickGroupBy(groupBy === "state" ? "workspace" : "state")}
              title={groupBy === "state" ? "Switch to By workspace" : "Switch to By state"}
            >
              {groupBy === "state" ? "By state" : "By workspace"}
            </button>
          )}
          <button
            ref={findToggleRef}
            type="button"
            data-sb-find-toggle=""
            className={`sb-find-tog${findOpen || q ? " is-active" : ""}`}
            aria-label={q ? "Clear and hide thread filter" : findOpen ? "Hide thread filter" : "Filter threads"}
            aria-expanded={findOpen || !!q}
            title={q ? "Clear and hide thread filter" : findOpen ? "Hide thread filter" : "Filter threads"}
            onClick={() => {
              if (findOpen || q) {
                setQ("");
                setFindOpen(false);
              } else {
                setFindOpen(true);
              }
            }}
          >
            <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
              <path d="M7 2.5a4.5 4.5 0 1 1 0 9 4.5 4.5 0 0 1 0-9zM10.4 10.4 13.5 13.5" fill="none" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" />
            </svg>
          </button>
        </div>
        {(findOpen || q.length > 0) && (
          <div className="sb-find">
            <svg className="sb-find-i" viewBox="0 0 16 16" width="14" height="14" aria-hidden>
              <path d="M7 2.5a4.5 4.5 0 1 1 0 9 4.5 4.5 0 0 1 0-9zM10.4 10.4 13.5 13.5" fill="none" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" />
            </svg>
            <input
              ref={findInputRef}
              className="sb-find-in"
              type="search"
              value={q}
              placeholder="Filter threads..."
              aria-label="Filter this list"
              onChange={(e) => setQ(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Escape") {
                  e.preventDefault();
                  setQ("");
                  setFindOpen(false);
                  requestAnimationFrame(() => findToggleRef.current?.focus());
                } else if (e.key === "Enter" && q.trim()) {
                  e.preventDefault();
                  const first = GROUPS.map((g) => (shown.top.get(g.key) || [])[0]).find(Boolean);
                  if (first && withoutChips(q)) nav(`/w/${encodeURIComponent(first.id)}`);
                  else if (groups[0] && ts.q === q.trim() && !ts.loading) nav(hrefOf(groups[0]));
                  else if (first) nav(`/w/${encodeURIComponent(first.id)}`);
                }
              }}
            />
            {q ? (
              <button type="button" className="sb-find-x" aria-label="Clear the filter" title="Clear the filter (Esc)" onClick={() => setQ("")}>
                <svg viewBox="0 0 16 16" width="11" height="11" aria-hidden>
                  <path d="M4 4l8 8M12 4l-8 8" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
                </svg>
              </button>
            ) : (
              <button type="button" className="cn-kbd-btn" onClick={() => shell.openPalette()} title="Quick search everything (⌘K)">
                ⌘K
              </button>
            )}
          </div>
        )}
      </div>
      {notice}
      <BgAll rows={rows} />
      <div className="wlist sb-list" role="listbox" aria-label="Threads">
        {total === 0 && !q && <div className="sb-none">{orchStatus === "loading" || v.threadsStatus === "loading" ? "Loading threads…" : "No threads yet. Start one with the + button."}</div>}
        {total === 0 && q && <div className="sb-none">No thread title matches.</div>}
        {groupBy === "workspace" && wsView && (
          <>
            {wsView.pinned.length > 0 && (
              <div className="sb-sect" role="group" aria-label="Pinned">
                <div className="sb-sect-h">Pinned</div>
                {wsView.pinned.map((r) => (
                  <Subtree key={r.id} r={r} tree={shown} sel={sel} depth={0} open={open} setOpen={toggle} onMenu={(r, x, y, anchor) => setMenu({ r, x, y, anchor })} inPinned />
                ))}
              </div>
            )}
            {wsView.workspaces.length > 0 && (
              <div className="sb-sect" role="group" aria-label="Workspaces">
                <div className="sb-sect-h">Workspaces</div>
                {wsView.workspaces.map((w, i) => (
                  <WorkspaceFolder key={w.key} w={w} index={i} sel={sel} q={q} tree={shown} open={open} setOpen={toggle} onMenu={(r, x, y, anchor) => setMenu({ r, x, y, anchor })} />
                ))}
              </div>
            )}
          </>
        )}
        {groupBy === "state" && GROUPS.map((g) => {
          const all = shown.top.get(g.key) || [];
          if (!all.length) return null;
          const cut = g.key === "settled" && !q && all.length > settledShown + 2;
          const hiddenN = cut ? all.length - all.filter((r, i) => i < settledShown || r.id === sel).length : 0;
          const step = Math.min(SETTLED_PAGE, hiddenN);
          const list = cut ? all.filter((r, i) => i < settledShown || r.id === sel) : all;
          return (
            <Group key={g.key} gkey={g.key} label={g.label} count={all.length} filtering={!!q} forceOpen={demo} defClosed={g.key === "settled" && active} keep={list.filter((r) => !!sel && (r.id === sel || r.openId === sel))}>
              {(rowsIn) => (
                <>
                  {(rowsIn || list).map((r) => (
                    <Subtree key={r.id} r={r} tree={shown} sel={sel} depth={0} open={open} setOpen={toggle} onMenu={(r, x, y, anchor) => setMenu({ r, x, y, anchor })} />
                  ))}
                  {cut && !rowsIn && <MoreRow onClick={() => setSettledShown((n) => n + SETTLED_PAGE)} label={`Show ${step} more`} hint={hiddenN > step ? `(${hiddenN - step} hidden)` : undefined} />}
                  {g.key === "settled" && !q && !rowsIn && !cut && settledShown > SETTLED_SHOWN && all.length > SETTLED_SHOWN + 2 && <MoreRow onClick={() => setSettledShown(SETTLED_SHOWN)} label="Show less" />}
                </>
              )}
            </Group>
          );
        })}
        {((emptyN > 0 && !q) || olderN > 0) && (
          <div className="sb-foot-more">
            {emptyN > 0 && !q && (
              <MoreRow onClick={flipEmpty} label={showEmpty ? `Hide ${emptyN} empty sessions` : `Show ${emptyN} empty sessions`} />
            )}
            {olderN > 0 && !q && <MoreRow onClick={() => void loadOlderThreads()} disabled={v.olderLoading} label={v.olderLoading ? "Loading…" : `Load ${Math.min(OLDER_PAGE, olderN)} older threads`} />}
            {olderN > 0 && q.trim() && <MoreRow to={`/w/search?q=${encodeURIComponent(q.trim())}`} label="Older threads are not loaded." hint="Search all threads" />}
          </div>
        )}
        {q.trim().length >= 2 && (
          <div className="wgrp-w wtrans" aria-busy={ts.loading}>
            <div className="sb-grp">
              <span className="sb-gh"><span className="sb-gl">In transcripts</span></span>
              {ts.res && <span className="sb-gn">{groups.length}{ts.res.total > ts.res.hits.length ? "+" : ""}</span>}
            </div>
            {ts.res && <ChipRow chips={ts.res.query.chips} />}
            {ts.loading && !ts.res && <div className="sb-none">Searching transcripts…</div>}
            {ts.missing && <div className="sb-none">Transcript search is not available on this daemon.</div>}
            {ts.err && !ts.missing && <div className="sb-none err">Search failed: {ts.err}</div>}
            {ts.res && !groups.length && <div className="sb-none">No transcript matches.</div>}
            {groups.slice(0, TRANSCRIPT_SHOWN).map((g) => (
              <SessionHitRow key={g.session} g={g} title={titleOf(g)} href={hrefOf(g)} compact />
            ))}
            {ts.res && (
              <MoreRow to={`/w/search?q=${encodeURIComponent(q.trim())}`} label={groups.length > TRANSCRIPT_SHOWN ? `All ${groups.length} sessions in Search` : "Open in Search"} />
            )}
          </div>
        )}
      </div>
      <UsageMini focus={rows.find((r) => r.id === sel || (!!r.openId && r.openId === sel))?.agent} />
      {menu && <RowMenu r={rows.find((x) => x.id === menu.r.id) || menu.r} x={menu.x} y={menu.y} onClose={closeMenu} />}
    </aside>
    </CostCtx.Provider>
  );
}
