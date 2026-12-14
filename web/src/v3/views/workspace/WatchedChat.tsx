// Watched (terminal) sessions in the same conversation view as driven threads.
import { ScrollJump, useKeepPlace, useStickBottom } from "./ScrollJump";
import { SessionLifeBtn } from "./SessionLife";
import { agentCommands } from "./agentCommands";
import { FillCtx } from "../../components/Markdown";
import { CostBadge } from "../../components/SpendBits";
import { insertFor } from "../../../lib/insert";
import { DetailsBtn, ListShowBtn, TopBarItem, TopReveal } from "./barToggles";
import { clearSent, useDraft } from "../../../lib/draft";
import { Fragment, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { api } from "../../../api/client";
import type { Session } from "../../../api/types";
import { showToast } from "../../../app/toast";
import { cursorCliChat, fmtAgo, modelShort } from "../../../lib/format";
import { PromptCard } from "../../components/ApprovalCard";
import { sessionKey, useNeedsYou } from "../../api/needsYou";
import { hostTitle } from "./rows";
import { useLive } from "../../../lib/ws";
import { agentCls, continueSession, sendMessage, useOrch } from "../../api/orch";
import { useShell } from "../../ctx";
import { agentName, approvalsByThread, useV3 } from "../../live";
import type { Row } from "../../model";
import { watchedThreadStatus } from "./threadStatus";
import { BarMenu, blocksOf, ChatAgentCtx, FoldItem, NarrowBarItems, RunBlock, useTick } from "./DrivenChat";
import { DiffView } from "./Diff";
import { filesOf, useDiffNav } from "./git";
import { agentTerm, cwdTerm, TermDock, toggleTerm, useTermOpen } from "./TermDock";
import type { WatchedFeedState } from "./watched";
import { nativeSid } from "./handover";
import { p7 } from "../../api/p7";
import { isMissing, v3 } from "../../api/client";
import { Composer, useAttachments } from "./Composer";
import { EditTitle, PaneCtx, startRename } from "../../components/EditTitle";
import { cliApi, queueApi, useQueue } from "../../api/queue";
import { cursorApi, useCursorChat, type CursorChat, type CursorNativeQueueAction } from "../../api/cursor";
import { claudeDeskApi, useClaudeDeskChat } from "../../api/claudeDesk";
import { fireDoneAlert, takeDoneWatch, useDoneWatch } from "../../api/notify";
import { QueueList, type QueueListHandle } from "./QueueList";
import { Boundary } from "../../components/Boundary";
import { askFromApproval, AskAnnouncer, WsApproval } from "./WsApproval";
import { HitCtx, useHitFocus, type HitReq } from "./hit";
import { firstRealLine } from "../../../lib/format";
import { TermQuestionCard, termQuestionShown, useTermQuestion } from "./TermQuestion";
import { ChildCtx, childCtxOf, RunningKids } from "./children";
import type { SessionChildren } from "../../api/p7";
import { ResumeChip, SelectBar, SelectCtx, useSelection } from "./MsgActions";
import { LinkedChip, LinkedPage, sessionLinks, type LinkedEntry } from "./linked";
import { NewThreadBtn, seedNewThread } from "./NewThread";
import { useCmdHistory } from "./bash";
import { NewLine, PendingBubbles, sinceText, useNewMark, usePendingSends } from "./sendMarks";
import { useDocTitle } from "../../../lib/title";
import { useUsageLimits } from "../../api/usage";
import { creditsLine } from "../../components/Usage";
import { useClaudeProfiles } from "../../api/orch";
import { BgLine, BgOutput } from "./bgtasks";
import { useViewing } from "../../../lib/viewing";
import { onLiveEvent } from "../../../lib/ws";
import { pollUnlessPushed } from "../../../lib/threadPush";

export const latestSession = (row: Row) => row.thread?.sessions[row.thread.sessions.length - 1] || row.session?.id || "";

export interface PaneInfo {
  target?: string; // the id the send route resolves
  paneId?: string;
  ok: boolean;
}
/** GET /api/session/{id}/pane, re-read every 15 s (60 s with thread push); an older daemon falls back to the pane status route. */
export function usePane(sessionId: string, on: boolean): PaneInfo {
  const [p, setP] = useState<PaneInfo>({ ok: false });
  useEffect(() => {
    setP({ ok: false });
    if (!sessionId || !on) return;
    let alive = true;
    let old = false;
    const look = async () => {
      try {
        if (!old) {
          const w = await p7.watchedPane(sessionId);
          if (alive) setP({ target: w.agentId || sessionId, paneId: w.paneId, ok: w.sendable });
          return;
        }
        const st = await api.paneStatus(sessionId);
        if (alive) setP({ target: sessionId, paneId: st.paneId, ok: !!st.ok });
      } catch (e) {
        if (!old && isMissing(e)) {
          old = true;
          return look();
        }
        if (alive) setP({ ok: false });
      }
    };
    void look();
    // Reachability changes rarely; with thread push on, other parts signal activity.
    const stop = pollUnlessPushed(() => void look(), 15_000, 60_000);
    // A resumed or ended session changes owner: look again on its updates, at most every 3 s.
    let lastLook = Date.now();
    const off = onLiveEvent((e) => {
      if (e.kind !== "upsert" || e.session.id !== sessionId || Date.now() - lastLook < 3000) return;
      lastLook = Date.now();
      void look();
    });
    return () => {
      alive = false;
      stop();
      off();
    };
  }, [sessionId, on]);
  return p;
}

/** A session the terminal no longer owns can be continued here. */
export function watchedLiveness(row: Row, connected: boolean) {
  const t = row.thread;
  const ss = row.session?.state;
  const live = ss === "running" || row.bucket === "running" || row.bucket === "needs-you";
  const owned = connected ? !!row.session && ss !== "completed" && ss !== "abandoned" : live || t?.state === "awaiting-input" || t?.state === "awaiting-permission";
  return { owned, running: ss === "running" || (!row.session && row.bucket === "running") };
}

const MAX_RUNS = 40;

interface TabInfo {
  id: string;
  startedAt: number;
  prompt: string;
  turns?: number;
}

/** Session tabs of a thread (after /clear or a resume), newest first. */
export function useSessionTabs(row: Row): TabInfo[] {
  const ids = row.thread?.sessions || [];
  const key = ids.join(",");
  const [meta, setMeta] = useState<{ sessions: Session[]; turns: Record<string, number> } | null>(null);
  useEffect(() => {
    setMeta(null);
    if (ids.length < 2) return;
    let alive = true;
    const fill = async () => {
      const r = await api.thread(row.id).catch(() => null);
      const turns = { ...(r?.turns || {}) };
      // Older daemons do not send turns: count the prompts in the search index instead.
      if (!r?.turns)
        await Promise.all(
          ids.slice(-8).map((id) =>
            v3.search({ q: `session:${id} kind:prompt`, limit: 1 }).then(
              (x) => (turns[id] = x.total),
              () => undefined,
            ),
          ),
        );
      if (alive) setMeta({ sessions: r?.sessions || [], turns });
    };
    void fill();
    return () => {
      alive = false;
    };
  }, [row.id, key]); // eslint-disable-line react-hooks/exhaustive-deps
  return useMemo(() => {
    if (ids.length < 2) return [];
    const by = new Map((meta?.sessions || []).map((s) => [s.id, s]));
    return [...ids].reverse().map((id) => {
      const s = by.get(id);
      return { id, startedAt: s?.startedAt || 0, prompt: firstRealLine(s?.firstMessage) || s?.title || "", turns: meta?.turns[id] };
    });
  }, [key, meta]); // eslint-disable-line react-hooks/exhaustive-deps
}

const fmtStart = (ms: number) => {
  if (!ms) return "";
  const d = new Date(ms);
  const t = d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  return d.toDateString() === new Date().toDateString() ? t : `${d.toLocaleDateString([], { month: "short", day: "numeric" })} ${t}`;
};

function SessionTabs({ tabs, cur, onTab }: { tabs: TabInfo[]; cur: string; onTab: (id: string) => void }) {
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    ref.current?.querySelector('[aria-selected="true"]')?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }, [cur]);
  return (
    <div className="wtabs" role="tablist" aria-label="Sessions in this thread" ref={ref}>
      {tabs.map((t, i) => (
        <button key={t.id} role="tab" aria-selected={t.id === cur} className="wtab" onClick={() => onTab(t.id)} title={`${t.prompt || t.id}${i === 0 ? " (newest)" : ""}`}>
          <span className="wtab-t">{fmtStart(t.startedAt) || (i === 0 ? "Newest" : `Session ${tabs.length - i}`)}</span>
          <span className="wtab-p trunc">{t.prompt || t.id.split(":").pop()?.slice(0, 8)}</span>
          {t.turns != null && <span className="wtab-n">{t.turns} {t.turns === 1 ? "turn" : "turns"}</span>}
        </button>
      ))}
    </div>
  );
}

function useTouch() {
  const [n, setN] = useState(() => window.matchMedia("(hover: none)").matches);
  useEffect(() => {
    const m = window.matchMedia("(hover: none)");
    const on = () => setN(m.matches);
    m.addEventListener("change", on);
    return () => m.removeEventListener("change", on);
  }, []);
  return n;
}

function cursorTransportDetails(c: CursorChat): string {
  const parts: string[] = [];
  if (c.deliveryMode === "official-bridge") parts.push("Send: Cursor bridge");
  else if (c.deliveryMode === "desk-ax") parts.push("Send: agent-monitor.app Accessibility");
  else if (c.deliveryMode === "hook-hold") parts.push("Send: reply hold");
  else if (c.deliveryMode === "running-queue") parts.push("Send: turn queue");
  else parts.push("Send: idle");
  if (c.approvalMode === "hook-gate") parts.push("Approvals: Hook-Gate");
  else if (c.approvalMode === "desk-ax") parts.push("Approvals: Accessibility");
  else if (c.approvalMode === "classic-ext") parts.push("Approvals: Bridge");
  else if (c.deskConnected && !c.deskAxTrusted) parts.push("Approvals: grant Accessibility to agent-monitor.app");
  else parts.push("Approvals: setup needed");
  return parts.join(" · ");
}

export function WatchedChat({ row, feed, onBack, onSide, tab, onTab, hit, kids, linkedPage }: { row: Row; feed: WatchedFeedState; onBack?: () => void; onSide?: () => void; tab?: string; onTab?: (id: string) => void; hit?: HitReq | null; kids?: SessionChildren | null; linkedPage?: boolean }) {
  const v = useV3();
  const lv = useLive();
  const orch = useOrch();
  const nav = useNavigate();
  const profiles = useClaudeProfiles();
  const unwired = row.agent === "claude" ? profiles.find((p) => !p.hooks && p.name === (row.session?.profile || row.thread?.profile || "") && profiles.length > 1) : undefined;
  const [qp, setQp] = useSearchParams();
  const endedTask = qp.get("bgtask") || "";
  const shell = useShell();
  const paneOf = useContext(PaneCtx);
  const dnav = useDiffNav();
  const [statusOpen, setStatusOpen] = useState(false);
  // The header Diff shows what this session changed, even after a commit; Uncommitted stays in the Git box.
  const openSessionDiff = async () => {
    const start = row.thread?.startedAt || 0;
    let paths = filesOf(feed.feed?.items || []).map((x) => x.path);
    let all = !feed.loadEarlier;
    try {
      paths = (await p7.sessionFiles(latestSession(row))).paths;
      all = true;
    } catch {
      // older daemons have no /files route: keep the loaded turns
    }
    // No start or no edited file: a repo-wide range would show other people's commits.
    if (!start || !paths.length) return dnav.open({ from: "head", to: "worktree", label: "Uncommitted" });
    dnav.open({ from: `since:${start}:${latestSession(row)}`, to: "worktree", label: all ? "Files this session edited" : "Files edited in the loaded turns", paths });
  };
  const t = row.thread;
  const sid = latestSession(row);
  const session: Session | undefined = row.session || lv.sessions.get(sid);
  const renameId = sid && lv.sessions.has(sid) ? sid : "";
  const live = watchedLiveness(row, lv.connected);
  const running = live.running;
  // A live registered pane owns the session even after an hour idle marks it completed.
  const pane = usePane(sid, !!sid);
  const owned = live.owned || pane.ok;
  const title = owned || row.id.startsWith("host:") ? hostTitle(row.title, row.agent, row.cwd, !!(session?.title?.trim() || t?.display?.trim())) : row.title;
  const touch = useTouch();
  const ny = useNeedsYou();
  const prompts = useMemo(
    () => ny.items.filter((i) => i.kind === "prompt" && (sessionKey(i) === sid || sessionKey(i) === row.id || i.threadId === row.id)),
    [ny.items, sid, row.id],
  );
  const asks = useMemo(() => (approvalsByThread(v).get(row.id) || []).filter((a) => a.state === "pending").map(askFromApproval), [v, row.id]);
  const runningKids = useMemo(() => (kids?.children || []).some((c) => c.status === "running"), [kids]);
  const now = useTick(running || runningKids);
  const [more, setMore] = useState(false);
  const f = feed.feed;
  const transcriptGone = !!(session?.transcriptMissing || t?.noTranscript);
  const blocks = useMemo(() => (f ? blocksOf(f.items, f.runs) : []), [f]);
  const kidCtx = useMemo(() => childCtxOf(tab || latestSession(row), kids || null), [tab, row, kids]);
  // The items endpoint pages on the daemon; the legacy path holds the whole transcript and slices here.
  const shownBlocks = useMemo(() => (more ? blocks : blocks.slice(-MAX_RUNS)), [more, blocks]);
  const hidden = blocks.length - shownBlocks.length;
  const [atBottom, setAtBottom] = useState(true);
  const sent = usePendingSends(f?.items, sid);
  const newMark = useNewMark(sid, f?.items, atBottom);

  const scroller = useRef<HTMLDivElement>(null);
  const keepPlace = useKeepPlace(scroller);
  const pinned = useRef(true);
  const lastText = f?.items.length ? f.items[f.items.length - 1].text?.length || 0 : 0;
  const size = `${f?.items.length || 0}:${asks.length}:${sent.list.length}:${lastText}:${prompts.map((p) => p.key).join(",")}`;
  // Before paint, so a thread never shows its top for a frame on open.
  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && pinned.current) el.scrollTop = el.scrollHeight;
  }, [size, row.id, tab]);
  useEffect(() => {
    pinned.current = true;
    setAtBottom(true);
    setMore(false);
  }, [row.id, tab]);
  useStickBottom(scroller, pinned, `${row.id}|${tab}|${!!linkedPage}`);

  const tabs = useSessionTabs(row);
  const curTab = tab || sid;
  const oldTab = curTab !== sid;
  const sel = useSelection(row.id + "|" + curTab);
  const hlId = useHitFocus({ hit: hit || null, items: f?.items || [], runs: f?.runs || [], scroller, pinned, loadEarlier: feed.loadEarlier, earlierBusy: feed.earlierBusy, onReveal: () => setMore(true) });

  const isCursorCli = !!session && cursorCliChat(session);
  const drivable = row.agent === "claude" || row.agent === "codex" || isCursorCli;
  useViewing([row.id, sid]);
  useEffect(() => {
    shell.setFind({ thread: row.id });
    return () => shell.setFind(undefined);
  }, [row.id]); // eslint-disable-line react-hooks/exhaustive-deps
  const continued = useMemo(() => [...orch.threads.values()].find((x) => x.nativeId && nativeSid(x) === sid), [orch.threads, sid]);
  // A Cursor desktop or Claude Code Desktop chat has no pane: messages go to its desktop bridge.
  const cursorCli = isCursorCli && !live.running;
  const cursorChat = row.agent === "cursor" && !pane.ok && !(cursorCli && !owned);
  const claudeDesk = row.agent === "claude" && (session?.entrypoint === "claude-desktop" || session?.entrypoint === "local-agent") && !pane.ok;
  const mode: "tmux" | "continue" | "cursor" | "claude-desktop" | "off" = cursorChat ? "cursor" : claudeDesk ? "claude-desktop" : owned ? (pane.ok && pane.target ? "tmux" : "off") : drivable && orch.status !== "missing" ? "continue" : "off";
  const offWhy = owned
    ? "Runs in a terminal agent-monitor cannot reach. Type in that terminal."
    : cursorCli
      ? "This Cursor chat has ended. Use Resume to open it in a terminal."
      : !drivable
      ? `${agentName(row.agent)} sessions cannot be continued here yet.`
      : "This daemon cannot continue sessions.";
  const termOpen = useTermOpen();
  const [text, setText] = useDraft("w:" + row.id);
  const textRef = useRef(text);
  textRef.current = text;
  useDocTitle(title);
  const [busy, setBusy] = useState(false);
  const awaiting = session?.state === "awaiting-permission" || session?.state === "awaiting-input";
  const cliName = row.agent === "claude" ? "Claude Code" : row.agent === "codex" ? "Codex" : agentName(row.agent);
  const [cliAll, setCliAll] = useState(false);
  const q = useQueue(row.id, sid, owned, { cliAll, bump: session?.cliQueued || 0, fast: running || sent.list.some((p) => Date.now() - p.at < 120_000) });
  const usage = useUsageLimits(60_000);
  const credits = creditsLine(usage.data?.agents.find((a) => a.agent === row.agent && (a.profile || "").split(",").includes(row.session?.profile || row.thread?.profile || "")));
  const qref = useRef<QueueListHandle>(null);
  // A reachable terminal gets the message at once, as if typed: a busy CLI queues it itself.
  const busyNow = running || session?.state === "awaiting-permission";
  const cliQueues = mode === "tmux" && busyNow;
  // Esc stops Claude/Codex turns; Cursor CLI uses Ctrl+C (/api/session/cancel).
  const [escBusy, setEscBusy] = useState(false);
  const [keyBusy, setKeyBusy] = useState("");
  const pressStopKey = async () => {
    if (escBusy) return;
    setEscBusy(true);
    try {
      if (isCursorCli || row.agent === "cursor") {
        await api.cancel(sid);
        showToast("Ctrl+C sent to Cursor CLI");
      } else {
        await api.sendKeys(sid, ["Escape"]);
        showToast("Esc sent to the terminal");
      }
    } catch (e) {
      showToast("Stop key not sent", e instanceof Error ? e.message : undefined, { kind: "alert" });
    } finally {
      setEscBusy(false);
    }
  };
  const sendTermKey = async (which: "mode" | "ctrlc" | "ctrlb") => {
    if (keyBusy) return;
    setKeyBusy(which);
    try {
      if (which === "mode") {
        await api.sendKeys(sid, ["BTab"]);
        showToast("Switched mode (Shift+Tab)");
      } else if (which === "ctrlc") {
        await api.cancel(sid);
        showToast("Ctrl+C sent to the terminal");
      } else {
        await api.sendKeys(sid, ["C-b"]);
        showToast("Ctrl+B sent to background task");
      }
    } catch (e) {
      showToast("Key not sent", e instanceof Error ? e.message : undefined, { kind: "alert" });
    } finally {
      setKeyBusy("");
    }
  };
  const amQueue = async (body: string) => {
    await queueApi.add(row.id, body, { session: pane.target || sid });
  };
  const att = useAttachments(row.id, "new");
  const cur = useCursorChat(sid, mode === "cursor");
  const cd = useClaudeDeskChat(sid, mode === "claude-desktop");
  const [optQueued, setOptQueued] = useState<string[] | null>(null);
  const [optListening, setOptListening] = useState<boolean | null>(null);
  const [clearBusy, setClearBusy] = useState(false);
  const [endBusy, setEndBusy] = useState(false);
  const [contBusy, setContBusy] = useState(false);
  const [openBusy, setOpenBusy] = useState(false);
  const [stopCurBusy, setStopCurBusy] = useState(false);
  const [resumeCurBusy, setResumeCurBusy] = useState(false);
  const [dismissStopBusy, setDismissStopBusy] = useState(false);
  const [nqBusy, setNqBusy] = useState("");
  const [cdBusy, setCdBusy] = useState("");
  const [cursorDetails, setCursorDetails] = useState(false);
  useEffect(() => {
    setOptQueued(null);
    setOptListening(null);
    setCursorDetails(false);
  }, [sid]);
  useEffect(() => {
    setOptQueued(null);
    setOptListening(null);
  }, [cur.chat]);
  const effectiveQueued = optQueued ?? cur.chat?.queued ?? [];
  const cursorNativeQueued = cur.chat?.cursorQueued ?? [];
  const effectiveListening = optListening ?? cur.chat?.listening ?? false;

  const stopCursor = async () => {
    if (stopCurBusy) return;
    setStopCurBusy(true);
    try {
      await cursorApi.stop(sid);
      showToast("Stop sent to Cursor");
    } catch (e) {
      showToast("Could not stop Cursor", (e as Error).message, { kind: "alert" });
    } finally {
      setStopCurBusy(false);
      cur.reload();
    }
  };
  const resumeCursor = async () => {
    if (resumeCurBusy) return;
    setResumeCurBusy(true);
    try {
      const res = await cursorApi.resume(sid);
      showToast(res?.alreadyRunning ? "Cursor chat is already running" : "Resumed in Cursor");
    } catch (e) {
      showToast("Could not resume Cursor", (e as Error).message, { kind: "alert" });
    } finally {
      setResumeCurBusy(false);
      cur.reload();
    }
  };
  const dismissCursorStop = async () => {
    if (dismissStopBusy) return;
    setDismissStopBusy(true);
    try {
      await cursorApi.dismissStop(sid);
    } catch (e) {
      showToast("Could not dismiss notice", (e as Error).message, { kind: "alert" });
    } finally {
      setDismissStopBusy(false);
      cur.reload();
    }
  };
  const runNativeQueue = async (action: CursorNativeQueueAction, index: number, textVal?: string) => {
    const tag = `${action}:${index}`;
    if (nqBusy) return;
    setNqBusy(tag);
    try {
      await cursorApi.nativeQueue(sid, { action, index, text: textVal });
      showToast(action === "steer" ? "Steering Cursor" : action === "send_now" ? "Sending now" : action === "remove" ? "Removed from Cursor queue" : "Updated Cursor queue");
    } catch (e) {
      showToast("Cursor queue action failed", (e as Error).message, { kind: "alert" });
    } finally {
      setNqBusy("");
      cur.reload();
    }
  };
  const sendClaudeDesk = async (body: string) => {
    const pendId = sent.add(body, !!cd.chat?.running);
    setText(clearSent(body));
    pinned.current = true;
    try {
      const r = await claudeDeskApi.send(sid, body);
      showToast(r.status === "queued" ? "Queued for Claude Desktop" : "Sent to Claude Desktop");
    } catch (e) {
      if (pendId) sent.drop(pendId);
      if (!textRef.current.trim()) setText(body);
      showToast("Send failed", (e as Error).message, { kind: "alert" });
    } finally {
      cd.reload();
    }
  };
  const runClaudeDeskAct = async (what: "stop" | "open" | "clear") => {
    if (cdBusy) return;
    setCdBusy(what);
    try {
      if (what === "stop") {
        await claudeDeskApi.stop(sid);
        showToast("Stop sent to Claude Desktop");
      } else if (what === "open") {
        await claudeDeskApi.open(sid, text.trim());
        showToast("Opened in Claude Desktop");
      } else {
        await claudeDeskApi.clear(sid);
        sent.dropQueued();
        showToast("Cleared Claude Desktop queue");
      }
    } catch (e) {
      showToast("Action failed", (e as Error).message, { kind: "alert" });
    } finally {
      setCdBusy("");
      cd.reload();
    }
  };

  const openInCursor = async (body: string) => {
    if (openBusy) return;
    setOpenBusy(true);
    try {
      const r = await cursorApi.open(sid, body);
      const paste = body ? "The text is on the Mac clipboard: paste it and press Enter." : undefined;
      showToast(r?.plain ? "Cursor is in front on the Mac" : "Opened in Cursor on the Mac", r?.plain && body ? "Select this chat there. " + paste : paste);
    } catch (e) {
      showToast("Not opened", (e as Error).message, { kind: "alert" });
    } finally {
      setOpenBusy(false);
    }
  };
  const newThreadHere = (body: string) => {
    seedNewThread(row.cwd || session?.cwd || "", body);
    nav("/w/new");
  };
  const continueInBackground = async (body: string) => {
    if (busy || contBusy) return;
    setContBusy(true);
    setBusy(true);
    try {
      const r = await cursorApi.continueAcp(sid, body);
      setText(clearSent(body));
      nav(`/w/${encodeURIComponent(r.thread.id)}`);
    } catch (e) {
      showToast("Could not continue in background", (e as Error).message, { kind: "alert" });
    } finally {
      setContBusy(false);
      setBusy(false);
    }
  };
  const clearCursorQueue = async () => {
    if (clearBusy) return;
    const prev = effectiveQueued;
    setClearBusy(true);
    setOptQueued([]);
    try {
      await cursorApi.clear(sid);
      sent.dropQueued();
    } catch (e) {
      setOptQueued(prev);
      showToast("Not cleared", (e as Error).message, { kind: "alert" });
    } finally {
      setClearBusy(false);
      cur.reload();
    }
  };
  const removeCursorQueued = async (index: number, putInBox = false) => {
    if (clearBusy) return;
    const prev = effectiveQueued;
    const body = prev[index] ?? "";
    setClearBusy(true);
    setOptQueued(prev.filter((_, i) => i !== index));
    try {
      await cursorApi.remove(sid, index, body);
      if (body) sent.dropQueuedText(body);
      if (putInBox && body) setText((curTxt) => (curTxt.trim() ? `${curTxt}\n${body}` : body));
    } catch (e) {
      setOptQueued(prev);
      showToast(putInBox ? "Could not edit it" : "Could not remove it", (e as Error).message, { kind: "alert" });
    } finally {
      setClearBusy(false);
      cur.reload();
    }
  };
  const endTurn = async () => {
    if (endBusy) return;
    setEndBusy(true);
    setOptListening(false);
    try {
      await cursorApi.release(sid);
    } catch (e) {
      setOptListening(true);
      showToast("Not ended", (e as Error).message, { kind: "alert" });
    } finally {
      setEndBusy(false);
      cur.reload();
    }
  };
  const cursorExplicitBlocked = cur.chat?.canSend === false;
  const cursorDirectReady = !cursorExplicitBlocked && (cur.chat?.deliveryMode === "desk-ax" || cur.chat?.deliveryMode === "official-bridge" || (cur.chat?.deliveryMode == null && !!cur.chat?.deskAx));
  const cursorActive = running || runningKids || !!cur.chat?.subagentRunning;
  const cursorIdleBlocked = mode === "cursor" && cursorExplicitBlocked;
  const prevCursorLiveRef = useRef<string>("");
  useEffect(() => {
    const k = `${sid}|${running ? 1 : 0}|${runningKids ? 1 : 0}`;
    if (prevCursorLiveRef.current && prevCursorLiveRef.current !== k && mode === "cursor") cur.reload();
    prevCursorLiveRef.current = k;
  }, [mode, sid, running, runningKids, cur.reload]);
  const sendCursor = async (body: string) => {
    const queuedNow = Boolean(
      cur.chat?.deliveryMode === "running-queue" ||
      (cursorActive && !effectiveListening && !cursorDirectReady) ||
      effectiveQueued.length > 0,
    );
    const pendId = sent.add(body, queuedNow);
    if (queuedNow) setOptQueued([...effectiveQueued, body]);
    setText(clearSent(body));
    pinned.current = true;
    try {
      const r = await cursorApi.send(sid, body);
      if (r.status === "sent") {
        setOptListening(false);
        setOptQueued(null);
      } else if (r.status === "queued" && !queuedNow) {
        setOptQueued([...effectiveQueued, body]);
      }
      showToast(r.status === "queued" ? "Queued · sends next turn" : "Sent to Cursor");
    } catch (e) {
      if (pendId) sent.drop(pendId);
      setOptQueued(null);
      const hasNewDraft = textRef.current.trim().length > 0;
      if (!hasNewDraft) setText(body);
      if ((e as { status?: number }).status === 409) {
        const openLbl = body ? "Copy draft & open Cursor" : "Open in Cursor";
        showToast(
          "Chat is idle",
          hasNewDraft ? "Your new draft was kept. Open in Cursor or continue with the failed message." : "Open in Cursor or continue this chat in the background.",
          { action: cur.chat?.canContinueAcp ? "Continue in background" : openLbl, onClick: () => void (cur.chat?.canContinueAcp ? continueInBackground(body) : openInCursor(body)), ms: 15000 },
        );
      } else {
        showToast(
          "Send failed",
          hasNewDraft ? `${(e as Error).message} Your new draft was kept.` : (e as Error).message,
          hasNewDraft ? { kind: "alert", action: "Copy failed message", onClick: () => void navigator.clipboard?.writeText(body), ms: 12000 } : { kind: "alert" },
        );
      }
    } finally {
      void cur.reload();
    }
  };
  const bashOk = mode === "tmux" && (row.agent === "claude" || row.agent === "codex");
  const slashOk = bashOk || (mode === "tmux" && row.agent === "cursor");
  const cmdHist = useCmdHistory(sid, bashOk);
  const send = async (again?: string) => {
    const body = again ? "!" + again : text.trim();
    const ids = again ? [] : att.ids;
    if (busy || mode === "off" || att.uploading || (mode === "tmux" && !body && !ids.length)) return;
    if (mode === "cursor") {
      if (cursorIdleBlocked) {
        if (cur.chat?.canContinueAcp) void continueInBackground(body);
        else void openInCursor(body);
        return;
      }
      if (!body || cur.status === "loading") return;
      setBusy(true);
      await sendCursor(body);
      setBusy(false);
      return;
    }
    if (mode === "claude-desktop") {
      if (!body || cd.status === "loading") return;
      if (cd.chat?.canSend === false) {
        void runClaudeDeskAct("open");
        return;
      }
      setBusy(true);
      await sendClaudeDesk(body);
      setBusy(false);
      return;
    }
    if (!again && att.failed) return void showToast("A file did not upload", "Retry it or remove it, then send.", { kind: "alert" });
    setBusy(true);
    try {
      if (mode === "tmux") {
        try {
          const r = await cliApi.sendFull(sid, body, ids);
          if (!again) sent.add(body, busyNow);
          if (r.panel) showToast(body.split(/\s/)[0], r.menu ? "A menu is open in the terminal. Answer it there." : undefined, { output: r.panel });
        } catch (e) {
          const st = (e as { status?: number }).status;
          // Files need the direct route: the fallbacks below type only text.
          if (ids.length) throw e;
          // An older daemon has no direct route; a prompt on screen (409) leaves it for agent-monitor's queue.
          if (isMissing(e)) {
            if (busyNow && q.status !== "missing") await amQueue(body);
            else await api.sendText(pane.target!, body, true);
          } else if (st === 409 && busyNow && q.status !== "missing") {
            await amQueue(body);
            showToast("Queued in agent-monitor", `${(e as Error).message}. It goes when the turn ends.`);
          } else throw e;
        }
        if (!again) {
          setText(clearSent(body));
          att.clear();
        }
        pinned.current = true;
      } else {
        const from = window.location.pathname;
        const d = await continueSession(row.id, ids.length ? undefined : body);
        if (!d) {
          if (!ids.length) setText(clearSent(body));
          showToast("Resumed in a terminal", ids.length ? "This session uses Code Mode, which runs only in a terminal. Send the message with its files there." : "This session uses Code Mode, which runs only in a terminal. Your message goes there.");
          return;
        }
        // The thread exists now: a failed file send must not make a retry start a second thread.
        if (ids.length) await sendMessage(d.id, body, ids).catch((e) => showToast("The thread started, but the files were not sent", (e as Error).message, { kind: "alert" }));
        setText(clearSent(body));
        att.clear();
        if (window.location.pathname === from) nav(`/w/${encodeURIComponent(d.id)}`); // not when the user went elsewhere meanwhile
      }
    } catch (e) {
      showToast(mode === "tmux" ? "Send failed" : "Could not continue here", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy(false);
    }
  };

  const tq = useTermQuestion(sid, owned && (row.agent === "claude" || row.agent === "codex" || (row.agent === "cursor" && pane.ok)) && !asks.length && awaiting);
  const tqShown = termQuestionShown(tq.q) && !oldTab;
  const cursorNoPane = mode === "cursor" || mode === "claude-desktop" || (row.agent === "cursor" && !owned && !pane.ok);
  const waitingInTerm = !cursorNoPane && !asks.length && !prompts.length && session?.state === "awaiting-permission" && !tqShown;
  useEffect(() => {
    const el = scroller.current;
    if (el && tqShown && pinned.current) el.scrollTop = el.scrollHeight;
  }, [tqShown]);
  // Single canonical thread status drives header badge and bottom activity spinner together.
  const hasAction = asks.length > 0 || prompts.length > 0 || waitingInTerm || tqShown;
  const basePhase = session?.phase || t?.phase;
  const cdRunning = mode === "claude-desktop" && !!cd.chat?.running;
  const threadSt = watchedThreadStatus({
    state: session?.state || (cursorActive || cdRunning ? "running" : t?.state),
    phase: (runningKids || cur.chat?.subagentRunning || cdRunning) && basePhase !== "needs-you" ? "working" : basePhase,
    hasNeedsYou: hasAction,
    waitingReply: mode === "cursor" && effectiveListening,
    lastAt: row.lastAt,
  });
  const [doneBellOn, toggleDoneBell] = useDoneWatch(row.id);
  const wasWorking = useRef(false);
  useEffect(() => {
    const workingNow = threadSt === "working";
    if (wasWorking.current && !workingNow && takeDoneWatch([row.id, sid])) {
      fireDoneAlert(title, `/w/${encodeURIComponent(row.id)}`);
    }
    wasWorking.current = workingNow;
  }, [threadSt, row.id, sid, title]);
  const quietMin = threadSt === "working" && session?.lastActivityAt ? Math.floor((now - session.lastActivityAt) / 60_000) : 0;
  const status =
    threadSt === "needs_action"
      ? { cls: "need", l: "Needs you" }
      : threadSt === "waiting_reply"
        ? { cls: "wait", l: "Waiting for reply" }
        : threadSt === "working"
          ? { cls: "run", l: quietMin >= 2 ? `Working · quiet ${quietMin} m` : "Working" }
          : threadSt === "error"
            ? { cls: "err", l: "Error" }
            : null;
  const linked = useMemo<LinkedEntry[]>(() => {
    const out = sessionLinks(curTab, kids?.children || []);
    if (!oldTab) for (const b of session?.bgRunning || []) out.unshift({ key: "bg:" + b.id, group: "Background", label: "running", title: b.label || b.tool, sub: fmtAgo(b.startedAt, ""), dot: "run", bg: { sid, task: b.task } });
    if (continued) out.unshift({ key: "cont:" + continued.id, group: "Threads", label: "thread", title: continued.title, sub: "continued in agent-monitor", href: `/w/${encodeURIComponent(continued.id)}` });
    return out;
  }, [kids, curTab, continued, oldTab, session?.bgRunning, sid]);

  const fillBox = (raw: string, lang: string) => {
    setText((cur: string) => insertFor(raw, lang, bashOk, cur));
    // The open diff is a modal: keep the focus in it, or its keys type into the hidden box.
    if (!document.querySelector(".wdiff")) requestAnimationFrame(() => document.querySelector<HTMLTextAreaElement>(".wchat textarea")?.focus());
  };
  return (
    <FillCtx.Provider value={fillBox}>
    <section className="wchat" aria-label="Thread">
      <TopReveal />
      <div className="wbar">
        {onBack && (
          <button className="btn sm ghost wback" onClick={onBack} aria-label="Back to threads">
            ‹
          </button>
        )}
        <ListShowBtn />
        <div className="wcrumb">
          {renameId ? <EditTitle title={title} save={(v) => v3.renameSession(renameId, v)} /> : <b className="trunc" title={title}>{title}</b>}
        </div>
        {status && (quietMin >= 2 && session && owned && !cursorNoPane ? (
          <button className={`wstat ${status.cls} wstat-btn`} onClick={() => shell.openPane(session)} title={`No output since ${new Date(session.lastActivityAt).toLocaleTimeString()}. Open the pane to look.`}>
            {status.l}
          </button>
        ) : (
          <span className={`wstat ${status.cls}`}>{status.l}</span>
        ))}
        <LinkedChip list={linked} page={`/w/${encodeURIComponent(row.id)}/linked`} />
        <CostBadge cost={row.thread?.costUsd} est={row.thread?.costEstimated} tokens={row.thread?.tokens} />
        <span className="sp" />
        <div className="wbar-a">
          <button className="btn sm ghost" onClick={() => shell.openPalette({ thread: row.id, scope: undefined })} title="Search only this thread (all its sessions)" aria-label="Search this thread">
            ⌕ Find
          </button>
          {row.cwd && (
            <button className="btn sm ghost wbar-diff" onClick={() => void openSessionDiff()} title="Changes to the files this session edited, since it started (committed or not)">
              Diff
            </button>
          )}
          <NewThreadBtn />
          <BarMenu>
            <TopBarItem />
            <NarrowBarItems status={status} onSide={onSide} />
            {renameId && (
              <button role="menuitem" onClick={() => startRename(paneOf)}>
                Rename
              </button>
            )}
            {row.cwd && (
              <button role="menuitem" className="wmenu-narrow" onClick={() => void openSessionDiff()}>
                Diff
              </button>
            )}
            {session && owned && !cursorNoPane && (
              <button role="menuitem" onClick={() => shell.openPane(session)}>
                Open pane
              </button>
            )}
            <button role="menuitem" onClick={() => nav(`/t/${encodeURIComponent(row.id)}`)}>
              Trace
            </button>
            <button role="menuitem" onClick={toggleTerm} disabled={!row.cwd}>
              {termOpen ? "Hide terminal" : mode === "tmux" && pane.target ? "Agent terminal (live)" : "Terminal"}
              <kbd className="wkbd hidephone">ctrl+`</kbd>
            </button>
            <FoldItem />
            <button role="menuitem" onClick={sel.start} disabled={!blocks.length}>
              Select prompts to export
            </button>
          </BarMenu>
          {onSide && <DetailsBtn onSide={onSide} />}
        </div>
      </div>
      {tabs.length > 1 && onTab && <SessionTabs tabs={tabs} cur={curTab} onTab={onTab} />}
      {linkedPage ? (
        <LinkedPage list={linked} back={`/w/${encodeURIComponent(row.id)}`} />
      ) : (
      <>
      <ChildCtx.Provider value={kidCtx}>
      <SelectCtx.Provider value={sel}>
      <HitCtx.Provider value={hlId}>
      <ChatAgentCtx.Provider value={row.agent}>
      <div
        className={`wfeed ${sel.on ? "wselecting" : ""}`}
        ref={scroller}
        onScroll={(e) => {
          const el = e.currentTarget;
          pinned.current = el.scrollHeight - el.scrollTop - el.clientHeight < 60;
          if (pinned.current !== atBottom) setAtBottom(pinned.current);
        }}
      >
        {!f && !feed.error && (
          <div className="skel">
            <i style={{ width: "60%" }} />
            <i style={{ width: "85%" }} />
            <i style={{ width: "40%" }} />
          </div>
        )}
        {!f && feed.error === "waiting" && (
          <div className="state">
            {row.agent === "cursor" ? "No messages yet. Waiting for first message…" : "No transcript yet. The agent is waiting on its terminal."}
          </div>
        )}
        {!f && feed.error && feed.error !== "waiting" && <div className="werr">Could not read this session: {feed.error}</div>}
        {f && feed.error && feed.error !== "waiting" && <div className="werr">Cannot refresh this session: {feed.error}. The page tries again.</div>}
        {continued && !oldTab && (
          <div className="wnote-tab">
            This session was also continued in agent-monitor. <Link to={`/w/${encodeURIComponent(continued.id)}`}>Open that thread</Link>
          </div>
        )}
        {unwired && (
          <div className="wnote-tab">
            The Claude login "{unwired.name}" has no agent-monitor hooks. Approval prompts from it show only in its terminal. <Link to="/settings/agents">Confirm the wiring</Link>, then start a new session.
          </div>
        )}
        {oldTab && <div className="wnote-tab">Earlier session of this thread. Messages you send go to the newest session.</div>}
        {f && blocks.length === 0 && transcriptGone && (
          <div className="state">
            <b>The transcript of this session is no longer on disk.</b>
            {agentName(row.agent)} removed it. The title, dates and cost stay available.
          </div>
        )}
        {f && blocks.length === 0 && !transcriptGone && <div className="state">No messages in this session yet.</div>}
        {hidden > 0 && (
          <button className="wearlier" onClick={() => (keepPlace(), setMore(true))}>
            Show {hidden} earlier {hidden === 1 ? "turn" : "turns"}
          </button>
        )}
        {feed.loadEarlier && (
          <button className="wearlier" disabled={feed.earlierBusy} onClick={() => (keepPlace(), setMore(true), feed.loadEarlier?.())}>
            {feed.earlierBusy ? "Loading earlier turns…" : "Show earlier turns"}
          </button>
        )}
        {shownBlocks.map((b) => (
          <Fragment key={b.key}>
            {b.key === newMark.mark && b !== shownBlocks[0] && <NewLine since={sinceText(f?.items, newMark.mark)} />}
            <RunBlock boxed run={b.run} items={b.items} now={now} idle={threadSt !== "working" || b !== shownBlocks[shownBlocks.length - 1]} />
          </Fragment>
        ))}
        {!oldTab && <PendingBubbles list={sent.list} drop={sent.drop} />}
        {/* After the turns: a prompt waits now, so it goes where the reader is. */}
        {!oldTab &&
          prompts
            .filter((p) => !asks.length || p.promptKey?.startsWith("cursor-wait:"))
            .map((p) => (
              <Boundary key={p.key} what="This prompt">
                <PromptCard
                  item={p}
                  onOpenPane={session && mode === "tmux" ? () => shell.openPane(session) : undefined}
                  onOpenCursor={mode === "cursor" || p.promptKey?.startsWith("cursor-wait:") || p.agent === "cursor" ? () => void openInCursor("") : undefined}
                />
              </Boundary>
            ))}
        {!oldTab && <RunningKids sid={tab || latestSession(row)} data={kids} />}
        {!oldTab && threadSt === "working" && (q.activity || running) && (
          <div className="wactivity" role="status" aria-live="polite">
            <span className="wic run wpulse">●</span> {q.activity || `${cliName} is working…`}
          </div>
        )}
        {!oldTab && endedTask && (
          <div className="wactivity wbg" role="region" aria-label="Output of the task that ended">
            <span>Output of the background task that ended</span>{" "}
            <button className="btn sm ghost" onClick={() => setQp((p) => (p.delete("bgtask"), p), { replace: true })}>
              Close
            </button>
            <BgOutput sid={qp.get("bgsession") || sid} task={endedTask} ended />
          </div>
        )}
        {!oldTab && !!session?.bgRunning?.length && (
          <BgLine sid={sid} runs={session.bgRunning} />
        )}
        {!oldTab && <AskAnnouncer asks={asks} />}
        {!oldTab && asks.map((a) => (
          <Boundary key={a.approvalId} what="This request">
            <WsApproval ask={a} />
          </Boundary>
        ))}
        {tqShown && (
          <Boundary what="This question">
            <TermQuestionCard sessionId={sid} st={tq} agent={agentName(row.agent)} onOpenPane={session ? () => shell.openPane(session) : undefined} />
          </Boundary>
        )}
        {waitingInTerm && !oldTab && (
          <div className="wwait">
            <span className="wsd need" aria-hidden />
            <span>Waiting for an answer in the terminal.</span>
            {session && (
              <button className="btn sm ghost" onClick={() => shell.openPane(session)}>
                Open pane
              </button>
            )}
          </div>
        )}
      </div>
      <ScrollJump el={scroller} showNew={newMark.showJump} onSawNew={newMark.onSawNew} onJumpNew={newMark.onJumpNew} />
      </ChatAgentCtx.Provider>
      </HitCtx.Provider>
      </SelectCtx.Provider>
      </ChildCtx.Provider>
      <SelectBar sel={sel} blocks={blocks} title={title} />
      <div className="wdock">
      {q.cli?.draft && mode === "tmux" && (
        <div className="wdraft" role="status">
          <span className="wdraft-k">In the terminal box</span>
          <pre className="wdraft-t">{q.cli.draft}</pre>
          <div className="wdraft-a">
            <button
              className="btn sm ghost"
              title="Move this text into the message box here and clear it in the terminal"
              onClick={() => {
                const d = q.cli?.draft || "";
                void cliApi
                  .clearDraft(row.id, sid)
                  .then(() => setText((cur: string) => (cur.trim() ? `${cur}\n${d}` : d)))
                  .catch((e: Error) => showToast("Not moved", e.message, { kind: "alert" }));
              }}
            >
              Edit here
            </button>
            <button className="btn sm ghost" title="Delete this text in the terminal box" onClick={() => void cliApi.clearDraft(row.id, sid).catch((e: Error) => showToast("Not cleared", e.message, { kind: "alert" }))}>
              Clear
            </button>
          </div>
        </div>
      )}
      <QueueList
        ref={qref}
        threadId={row.id}
        q={q}
        sendLabel="Send now"
        onEdit={(body) => setText((cur) => (cur.trim() ? `${cur}\n${body}` : body))}
        cli={(row.agent === "claude" || row.agent === "codex" || row.agent === "cursor") && owned ? { session: sid, name: cliName, showAll: cliAll, onShowAll: setCliAll } : undefined}
      />
      {(!!q.statusLine?.length || !!credits) && (
        <pre className={`wstatus ${statusOpen ? "open" : ""}`} aria-label="Agent status line" title={statusOpen ? "Show one line" : "Show the full status line"} onClick={() => setStatusOpen((o) => !o)}>
          {[...(q.statusLine || []), ...(credits ? [credits] : [])].slice(0, statusOpen ? undefined : 1).join("\n")}
        </pre>
      )}
      {mode === "cursor" && cur.status === "error" && !cur.chat && (
        <div className="wcur wcur-warn" role="status">
          <div className="wcur-row">
            <span>Could not read Cursor chat status</span>
            <button type="button" className="btn sm ghost" onClick={() => cur.reload()}>Retry</button>
          </div>
        </div>
      )}
      {mode === "cursor" && cur.chat && (() => {
        const c = cur.chat;
        const isStopped = !!c.stopped && !effectiveListening;
        const needsSetup = c.cursorRunning !== false && (!c.approvalMode || c.approvalMode === "manual") && !c.bridge;
        const hasWarn = isStopped || cursorIdleBlocked || c.cursorRunning === false || needsSetup;
        const hasQueue = effectiveQueued.length > 0 || cursorNativeQueued.length > 0;
        const hasRow = effectiveListening || hasWarn;
        if (!hasRow && !hasQueue) return null;
        const openLbl = text.trim() ? "Copy draft & open Cursor" : "Open in Cursor";
        const transport = cursorTransportDetails(c);
        return (
          <div className={`wcur ${hasWarn ? "wcur-warn" : ""}`} role="status" title={transport}>
            {hasRow && (
              <div className="wcur-row">
                {effectiveListening && (
                  <span className="wcur-item">
                    <span className="wcur-pill wait">Waiting for your reply</span>
                    <button type="button" className="btn sm ghost" disabled={endBusy} onClick={() => void endTurn()}>
                      {endBusy ? "Ending…" : "Done waiting"}
                    </button>
                  </span>
                )}
                {isStopped && (
                  <span className="wcur-msg">
                    <span className={`wcur-pill ${c.stopStatus === "error" ? "err" : ""}`}>
                      {c.stopReason || (c.stopStatus === "error" ? "Agent stopped retrying" : "Turn stopped")}
                    </span>
                    {c.canResume ? (
                      <button type="button" className="btn sm pri" disabled={resumeCurBusy} onClick={() => void resumeCursor()}>
                        {resumeCurBusy ? "Resuming…" : "Resume"}
                      </button>
                    ) : (
                      <button type="button" className="btn sm ghost" disabled={openBusy} onClick={() => void openInCursor(text.trim())}>
                        {openBusy ? "Opening…" : "Open in Cursor"}
                      </button>
                    )}
                    <button type="button" className="btn sm ghost" disabled={dismissStopBusy} onClick={() => void dismissCursorStop()}>
                      {dismissStopBusy ? "Dismissing…" : "Dismiss"}
                    </button>
                  </span>
                )}
                {c.cursorRunning === false ? (
                  <span className="wcur-msg">
                    Cursor is not running
                    <button type="button" className="btn sm ghost" disabled={openBusy} onClick={() => void openInCursor(text.trim())}>
                      {openBusy ? "Opening…" : openLbl}
                    </button>
                  </span>
                ) : cursorIdleBlocked ? (
                  <span className="wcur-msg">
                    {c.deskConnected && !c.deskAxTrusted
                      ? "Chat is idle: enable Accessibility for agent-monitor.app, open in Cursor, or continue in background"
                      : "Chat is idle: open in Cursor or continue in background"}
                    <button type="button" className="btn sm ghost" disabled={openBusy} onClick={() => void openInCursor(text.trim())}>
                      {openBusy ? "Opening…" : openLbl}
                    </button>
                    <button type="button" className="btn sm ghost" onClick={() => newThreadHere(text.trim())}>
                      New thread
                    </button>
                  </span>
                ) : needsSetup ? (
                  <span className="wcur-msg">
                    Setup needed for remote approvals
                    <button type="button" className="btn sm ghost" onClick={() => setCursorDetails((d) => !d)} aria-expanded={cursorDetails}>
                      {cursorDetails ? "Hide details" : "Details"}
                    </button>
                  </span>
                ) : null}
              </div>
            )}
            {isStopped && (c.stopDetail || c.stopReqId) && (
              <div className="wcur-det">
                {c.stopDetail}
                {c.stopReqId ? `${c.stopDetail ? " " : ""}Request ID: ${c.stopReqId}` : ""}
              </div>
            )}
            {cursorNativeQueued.length > 0 && (
              <div className="wcur-q" aria-label="Queued in Cursor">
                <div className="wcur-qh">
                  <span>Queued in Cursor · {cursorNativeQueued.length}</span>
                </div>
                {cursorNativeQueued.map((it, i) => (
                  <div key={it.id || `cq-${i}`} className="wcur-qi">
                    <span className="wcur-pos tab-num">{i === 0 ? "next" : `#${i + 1}`}</span>
                    <span className="wcur-qt">
                      {it.text || (it.images ? `(${it.images} ${it.images === 1 ? "image" : "images"})` : "(empty)")}
                    </span>
                    {!!it.images && !!it.text && (
                      <span className="wcur-pos">{it.images} {it.images === 1 ? "image" : "images"}</span>
                    )}
                    <span className="wcur-qa">
                      <button type="button" className="btn sm ghost" disabled={!!nqBusy} onClick={() => void runNativeQueue("steer", i)}>
                        {nqBusy === `steer:${i}` ? "Steering…" : "Steer"}
                      </button>
                      <button type="button" className="btn sm ghost" disabled={!!nqBusy} onClick={() => void runNativeQueue("send_now", i)}>
                        {nqBusy === `send_now:${i}` ? "Sending…" : "Send now"}
                      </button>
                      <button type="button" className="btn sm ghost" disabled={!!nqBusy} onClick={() => void runNativeQueue("remove", i)}>
                        {nqBusy === `remove:${i}` ? "Removing…" : "Remove"}
                      </button>
                    </span>
                  </div>
                ))}
              </div>
            )}
            {effectiveQueued.length > 0 && (
              <div className="wcur-q" aria-label="Queued in agent-monitor">
                <div className="wcur-qh">
                  <span>Queued in agent-monitor · {effectiveQueued.length}</span>
                  <button type="button" className="btn sm ghost" disabled={clearBusy} onClick={() => void clearCursorQueue()}>
                    {clearBusy ? "Clearing…" : "Clear all"}
                  </button>
                </div>
                {effectiveQueued.map((body, i) => (
                  <div key={`amq-${i}`} className="wcur-qi">
                    <span className="wcur-pos tab-num">{i === 0 && !cursorNativeQueued.length ? "next" : `#${i + 1}`}</span>
                    <span className="wcur-qt">{body}</span>
                    <span className="wcur-qa">
                      <button type="button" className="btn sm ghost" disabled={clearBusy} onClick={() => void removeCursorQueued(i, true)}>
                        Edit
                      </button>
                      <button type="button" className="btn sm ghost" disabled={clearBusy} onClick={() => void removeCursorQueued(i, false)}>
                        Remove
                      </button>
                    </span>
                  </div>
                ))}
              </div>
            )}
            {cursorDetails && needsSetup && (
              <div className="wcur-det">
                Enable Run Everything in Cursor Settings, or grant Accessibility access to agent-monitor.app on your Mac. ({transport})
              </div>
            )}
          </div>
        );
      })()}
      {mode === "claude-desktop" && cd.status === "error" && !cd.chat && (
        <div className="wcur wcur-warn" role="status">
          <div className="wcur-row">
            <span>Could not read Claude Desktop status</span>
            <button type="button" className="btn sm ghost" onClick={() => cd.reload()}>Retry</button>
          </div>
        </div>
      )}
      {mode === "claude-desktop" && cd.chat && (
        <div className={`wcur ${!cd.chat.bridgeReady || !cd.chat.canSend ? "wcur-warn" : ""}`} role="status">
          <div className="wcur-row">
            <span className="wcur-item">
              <span className="wcur-pill">{cd.chat.bridgeReady ? "Claude Desktop connected" : cd.chat.appRunning ? "Claude Desktop bridge offline" : "Claude Desktop not running"}</span>
              {cd.chat.model && <span className="wcur-pill">{modelShort(cd.chat.model) || cd.chat.model}</span>}
              {cd.chat.effort && <span className="wcur-pill">{cd.chat.effort}</span>}
              {cd.chat.mode && <span className="wcur-pill">{cd.chat.mode}</span>}
            </span>
            <span className="wcur-item">
              <button type="button" className="btn sm ghost" disabled={!!cdBusy} onClick={() => void runClaudeDeskAct("open")}>
                {cdBusy === "open" ? "Opening…" : "Open in Claude Desktop"}
              </button>
            </span>
          </div>
          {cd.chat.queued.length > 0 && (
            <div className="wcur-q" aria-label="Queued for Claude Desktop">
              <div className="wcur-qh">
                <span>Queued · {cd.chat.queued.length}</span>
                <button type="button" className="btn sm ghost" disabled={!!cdBusy} onClick={() => void runClaudeDeskAct("clear")}>
                  {cdBusy === "clear" ? "Clearing…" : "Clear all"}
                </button>
              </div>
              {cd.chat.queued.map((body, i) => (
                <div key={`cdq-${i}`} className="wcur-qi">
                  <span className="wcur-pos tab-num">{i === 0 ? "next" : `#${i + 1}`}</span>
                  <span className="wcur-qt">{body}</span>
                </div>
              ))}
            </div>
          )}
        </div>
      )}
      <Composer
        value={text}
        onChange={setText}
        onSubmit={() => void send()}
        bash={bashOk}
        history={bashOk ? cmdHist : undefined}
        promptSession={sid}
        agent={row.agent}
        skills={bashOk}
        commands={slashOk ? agentCommands(row.agent).map(([key, label]) => ({ key, label, run: () => setText(`/${key} `) })) : undefined}
        onRunCmd={bashOk ? (cmd) => void send(cmd) : undefined}
        onEmptyUp={() => qref.current?.selectNewest() ?? false}
        disabled={mode === "off"}
        placeholder={
          cliQueues
            ? `${cliName} is working.${touch ? "" : " ⌘↵ adds the message to its own queue."} @ inserts a file`
            : mode === "tmux"
              ? bashOk
                ? "Message the agent · ! command · / commands · @ file"
                : "Message the agent · @ file"
              : mode === "cursor"
                ? cursorIdleBlocked
                  ? "Continue in background (optional message)"
                  : effectiveListening
                    ? "Reply to Cursor…"
                    : cursorActive && !cursorDirectReady
                      ? "Queue a message for Cursor…"
                      : "Message the Cursor chat"
                : mode === "claude-desktop"
                  ? cd.chat?.canSend === false
                    ? "Open in Claude Desktop to message this session"
                    : cd.chat?.running
                      ? "Queue a message for Claude Desktop…"
                      : "Message Claude Desktop"
                  : mode === "continue"
                    ? `Continue this session here (message optional).${touch ? "" : " ⌘↵"}`
                    : offWhy
        }
        cwd={row.cwd}
        files
        attach={mode === "off" ? undefined : att}
        attachOff={mode === "cursor" || mode === "claude-desktop" ? "Attachments are not supported for desktop bridge chats" : undefined}
      >
          <span className="wchip" title={mode === "cursor" && cur.chat ? `${agentName(row.agent)} · ${cursorTransportDetails(cur.chat)}` : agentName(row.agent)}>
            <span className={`wag ${agentCls(row.agent)}`} />
            <span className="wagname">
              {agentName(row.agent)}
              {modelShort(t?.model) && !q.statusLine?.length ? ` · ${modelShort(t?.model)}` : ""}
            </span>
          </span>
          {mode === "tmux" && row.agent === "claude" && (
            <button
              type="button"
              className="wchip wcd-mode"
              disabled={!!keyBusy}
              onClick={() => void sendTermKey("mode")}
              title="Cycle Claude Code permission mode (Shift+Tab)"
            >
              {session?.mode || "Mode"} ↻
            </button>
          )}
          <ResumeChip tool={session?.tool || row.agent} sessionId={session?.sessionId || sid.slice(sid.indexOf(":") + 1)} cwd={session?.cwd || row.cwd} profile={session?.profile || row.thread?.profile} transcriptPath={session?.transcriptPath} />
          {threadSt === "working" && (
            <button
              type="button"
              className={`btn sm ghost wcd-bell ${doneBellOn ? "on" : ""}`}
              onClick={toggleDoneBell}
              aria-pressed={doneBellOn}
              title={doneBellOn ? "Cancel alert when this turn finishes" : "Alert me when this turn finishes"}
            >
              {doneBellOn ? "🔔 Alert on" : "🔔 Alert when done"}
            </button>
          )}
          <span className="sp" />
          {(row.agent === "claude" || row.agent === "codex" || cursorCli) && (
            <SessionLifeBtn sid={sid} live={mode === "tmux"} owned={owned} prompt={text} files={att.ids} onResumed={() => (setText(clearSent(text)), att.clear())} />
          )}
          {mode === "continue" ? (
            <button className="btn sm pri" onClick={() => void send()} disabled={busy || att.uploading} title="agent-monitor resumes this session in its folder">
              {busy ? "Continuing…" : "Continue here"}
            </button>
          ) : cursorIdleBlocked && cur.chat?.canContinueAcp ? (
            <button className="btn sm pri" onClick={() => void continueInBackground(text.trim())} disabled={contBusy || busy} title="Continue this idle Cursor chat in the background (⌘↵)">
              {contBusy ? "Starting…" : "Continue in background"}
            </button>
          ) : cursorIdleBlocked ? (
            <button className="btn sm pri" onClick={() => void openInCursor(text.trim())} disabled={openBusy} title="Open this chat in Cursor on your Mac (⌘↵)">
              {openBusy ? "Opening…" : text.trim() ? "Copy draft & open Cursor" : "Open in Cursor"}
            </button>
          ) : (
            <>
            {mode === "cursor" && cursorActive && (
              <button type="button" className="btn sm ghost" disabled={stopCurBusy} onClick={() => void stopCursor()} title="Stop the running Cursor turn">
                {stopCurBusy ? "Stopping…" : "■ Stop"}
              </button>
            )}
            {mode === "cursor" && !cursorActive && cur.chat?.canResume && !cur.chat?.stopped && (
              <button type="button" className="btn sm ghost" disabled={resumeCurBusy} onClick={() => void resumeCursor()} title="Resume a stopped or interrupted Cursor turn">
                {resumeCurBusy ? "Resuming…" : "↻ Resume"}
              </button>
            )}
            {mode === "claude-desktop" && cdRunning && (
              <button type="button" className="btn sm ghost" disabled={!!cdBusy} onClick={() => void runClaudeDeskAct("stop")} title="Stop the running Claude Desktop turn">
                {cdBusy === "stop" ? "Stopping…" : "■ Stop"}
              </button>
            )}
            {mode === "tmux" && busyNow && (
              <>
                <button className="btn sm ghost" disabled={escBusy} onClick={() => void pressStopKey()} title={isCursorCli || row.agent === "cursor" ? "Send Ctrl+C to Cursor CLI" : `Press Esc in the terminal: ${cliName} stops its turn`} aria-label={isCursorCli || row.agent === "cursor" ? "Stop with Ctrl+C" : "Stop with Esc"}>
                  {escBusy ? "Stopping…" : isCursorCli || row.agent === "cursor" ? "Ctrl+C" : "Esc"}
                </button>
                {!(isCursorCli || row.agent === "cursor") && (
                  <button type="button" className="btn sm ghost" disabled={!!keyBusy} onClick={() => void sendTermKey("ctrlc")} title="Kill the running command (Ctrl+C)">
                    {keyBusy === "ctrlc" ? "…" : "Ctrl+C"}
                  </button>
                )}
                {row.agent === "claude" && (
                  <button type="button" className="btn sm ghost" disabled={!!keyBusy} onClick={() => void sendTermKey("ctrlb")} title="Move running command to background (Ctrl+B)">
                    {keyBusy === "ctrlb" ? "…" : "Ctrl+B"}
                  </button>
                )}
              </>
            )}
            <button
              className="wsend"
              onClick={() => void send()}
              disabled={busy || mode === "off" || att.uploading || (mode === "cursor" && cur.status === "loading") || (mode === "claude-desktop" && (cd.status === "loading" || cd.chat?.canSend === false)) || (!text.trim() && (mode === "cursor" || mode === "claude-desktop" || !att.ids.length))}
              aria-label={cliQueues || (mode === "cursor" && cursorActive && !effectiveListening && !cursorDirectReady) || (mode === "claude-desktop" && cdRunning) ? "Queue" : "Send"}
              title={
                mode === "cursor"
                  ? `${cursorActive && !effectiveListening && !cursorDirectReady ? "Queue for Cursor" : "Send to Cursor"}${touch ? "" : " (⌘↵)"}${cur.chat ? ` · ${cursorTransportDetails(cur.chat)}` : ""}`
                  : mode === "claude-desktop"
                    ? `${cdRunning ? "Queue for Claude Desktop" : "Send to Claude Desktop"}${touch ? "" : " (⌘↵)"}`
                    : touch
                      ? cliQueues
                        ? `Add to the ${cliName} queue`
                        : "Send"
                      : cliQueues
                        ? `Add to the ${cliName} queue (⌘↵)`
                        : "Send (⌘↵)"
              }
            >
              ↑
            </button>
            </>
          )}
      </Composer>
      </div>
      </>
      )}
      <TermDock target={mode === "tmux" && pane.target ? agentTerm(sid, row.cwd) : cwdTerm(row.cwd)} />
      {dnav.cur && row.cwd && <DiffView threadId={`cwd:${row.cwd}`} nav={dnav.cur} onClose={dnav.close} onFile={dnav.setFile} />}
    </section>
    </FillCtx.Provider>
  );
}
