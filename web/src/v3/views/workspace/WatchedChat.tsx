import { deliver } from "../../api/delivery";
import { Delivery } from "./Delivery";
// Watched (terminal) sessions in the same conversation view as driven threads.
import { scrollFeedToBottom, ScrollJump, syncFeedTopAttr, useKeepPlace, useStickBottom } from "./ScrollJump";
import { clockOf, stripMarkdownSnippet } from "./ChatBlocks";
import { SessionLifeBtn } from "./SessionLife";
import { agentCommands } from "./agentCommands";
import { FillCtx, SubagentOpenCtx } from "../../components/Markdown";
import { openSubagentLink } from "../../lib/subagentLink";
import { CostBadge } from "../../components/SpendBits";
import { insertFor } from "../../../lib/insert";
import { DetailsBtn, ListShowBtn, TopBarItem, TopReveal } from "./barToggles";
import { ReaderBarControls, ReaderMenuItems, ThreadFindBar } from "./ReaderControls";
import { clearSent, useDraft } from "../../../lib/draft";
import { Fragment, useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { api } from "../../../api/client";
import type { Session } from "../../../api/types";
import { showToast } from "../../../app/toast";
import { cursorCliChat, fmtAgo, modelShort } from "../../../lib/format";
import { PromptCard } from "../../components/ApprovalCard";
import { dropNeedsYou, refreshNeedsYou, sessionKey, useNeedsYou, type NeedsYouItem } from "../../api/needsYou";
import { hostTitle } from "./rows";
import { useLive } from "../../../lib/ws";
import { continueSession, sendMessage, useOrch } from "../../api/orch";
import { useThreadCapabilities, type CapabilityDegraded } from "../../api/capabilities";
import { AgentIcon } from "../../components/AgentIcon";
import { SPLIT_SHORT } from "../../layout";
import { useShell } from "../../ctx";
import { agentName, approvalsByThread, useV3 } from "../../live";
import type { Row } from "../../model";
import { watchedThreadStatus } from "./threadStatus";
import { BarMenu, blocksOf, ChatAgentCtx, FoldItem, NarrowBarItems, RunBlock, useTick } from "./DrivenChat";
import { DiffDrawer } from "./DiffDrawer";
import { HandoffModal } from "./HandoffModal";
import { DiffOpenCtx } from "./InlineEditCard";
import { ComposerPills, ContextRing, DegradedBanner, requestMacAccessibility, type ControlPillSpec } from "./UnifiedComposer";
import { filesOf, useDiffNav } from "./git";
import { agentTerm, cwdTerm, TermDock, toggleTerm, useTermOpen } from "./TermDock";
import type { WatchedFeedState } from "./watched";
import { nativeSid } from "./handover";
import { p7 } from "../../api/p7";
import { isMissing, v3 } from "../../api/client";
import { Composer, useAttachments } from "./Composer";
import { EditTitle, PaneCtx, startRename } from "../../components/EditTitle";
import { cliApi, queueApi, useQueue } from "../../api/queue";
import { cursorApi, isCursorAlreadyResolved, useCursorChat, type CursorChat, type CursorNativeQueueAction } from "../../api/cursor";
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
import { seedNewThread } from "./NewThread";
import { MessageJumpRail } from "../../components/MessageJumpRail";
import { ThreadTabs, type TabItem } from "./ThreadTabs";
import { useRegisterDiffHandler, UtilityRailToggle } from "./RightUtilityRail";
import { onTitlebarDoubleClick, onTitlebarMouseDown } from "../../macDrag";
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
import { CodexInlineBar, launchClaudeDesktopDeeplink, TransportPill, useSentTransport, Wave5Drawer } from "./Wave5Controls";
import { wave5Api } from "../../api/wave5";

export const latestSession = (row: Row) => row.thread?.sessions[row.thread.sessions.length - 1] || row.session?.id || row.resolvedSessionId || "";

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

function fmtQueueAge(ms: number): string {
  const m = Math.floor(ms / 60_000);
  if (m < 60) return `${Math.max(1, m)}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h`;
  return `${Math.floor(h / 24)}d`;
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

export function WatchedChat({ row, feed, onBack, onSide, tab, onTab, hit, kids, linkedPage, onSplit, isSplit, openTabs, onCloseTab, externalFocusKey, onExternalFocusHandled }: { row: Row; feed: WatchedFeedState; onBack?: () => void; onSide?: () => void; tab?: string; onTab?: (id: string) => void; hit?: HitReq | null; kids?: SessionChildren | null; linkedPage?: boolean; onSplit?: () => void; isSplit?: boolean; openTabs?: TabItem[]; onCloseTab?: (id: string) => void; externalFocusKey?: string; onExternalFocusHandled?: () => void }) {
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
  const caps = useThreadCapabilities(row.id, true, latestSession(row));
  const [handoffOpen, setHandoffOpen] = useState(false);
  const [statusOpen, setStatusOpen] = useState(false);
  const editedFiles = useMemo(() => filesOf(feed.feed?.items || []), [feed.feed?.items]);
  const editedTotals = useMemo(
    () => ({ add: editedFiles.reduce((n, x) => n + (x.add || 0), 0), del: editedFiles.reduce((n, x) => n + (x.del || 0), 0) }),
    [editedFiles],
  );
  // The header Diff shows what this session changed, even after a commit; Uncommitted stays in the Git box.
  const openSessionDiff = async (focusFile?: string) => {
    const start = row.thread?.startedAt || 0;
    let paths = editedFiles.map((x) => x.path);
    let all = !feed.loadEarlier;
    try {
      paths = (await p7.sessionFiles(latestSession(row))).paths;
      all = true;
    } catch {
      // older daemons have no /files route: keep the loaded turns
    }
    // No start or no edited file: a repo-wide range would show other people's commits.
    if (!start || !paths.length) return dnav.open({ from: "head", to: "worktree", label: "Uncommitted", file: focusFile });
    dnav.open({ from: `since:${start}:${latestSession(row)}`, to: "worktree", label: all ? "Files this session edited" : "Files edited in the loaded turns", paths, file: focusFile });
  };
  useRegisterDiffHandler(paneOf === "main" && !!row.cwd ? () => void openSessionDiff() : null);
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
    () =>
      ny.items.filter(
        (i) =>
          i.kind === "prompt" &&
          (sessionKey(i) === sid ||
            sessionKey(i) === row.id ||
            i.threadId === row.id ||
            i.subagentSessionId === sid ||
            i.subagentSessionId === row.id),
      ),
    [ny.items, sid, row.id],
  );
  const cursorResumeItem = useMemo(
    () =>
      ny.items.find(
        (i) =>
          i.kind === "error" &&
          !!i.promptKey?.startsWith("cursor-resume:") &&
          (sessionKey(i) === sid || sessionKey(i) === row.id || i.threadId === row.id),
      ),
    [ny.items, sid, row.id],
  );
  const asks = useMemo(() => {
    const base = (approvalsByThread(v).get(row.id) || []).filter((a) => a.state === "pending");
    const seen = new Set(base.map((a) => a.id));
    const sids = new Set([sid, row.id, ...(row.thread?.sessions || [])].filter(Boolean));
    for (const it of ny.items) {
      if (it.kind !== "approval" || !it.approval || it.approval.state !== "pending" || seen.has(it.approval.id)) continue;
      if (sids.has(sessionKey(it)) || sids.has(it.approval.sessionId) || it.threadId === row.id) {
        seen.add(it.approval.id);
        base.push(it.approval);
      }
    }
    return base.map(askFromApproval);
  }, [v, row.id, row.thread?.sessions, sid, ny.items]);
  const runningKids = useMemo(() => (kids?.children || []).some((c) => c.status === "running"), [kids]);
  const now = useTick(running || runningKids);
  const [more, setMore] = useState(false);
  const f = feed.feed;
  const transcriptGone = !!(session?.transcriptMissing || t?.noTranscript);
  const blocks = useMemo(() => (f ? blocksOf(f.items, f.runs) : []), [f]);
  const kidCtx = useMemo(() => childCtxOf(tab || latestSession(row), kids || null), [tab, row, kids]);
  const [focusKidKey, setFocusKidKey] = useState("");
  const [hasFocusedKid, setHasFocusedKid] = useState(false);
  const clearFocusKid = useCallback(() => {
    setFocusKidKey("");
    onExternalFocusHandled?.();
  }, [onExternalFocusHandled]);
  useEffect(() => {
    if (!externalFocusKey) return;
    setHasFocusedKid(true);
    setFocusKidKey(externalFocusKey);
  }, [externalFocusKey]);
  useEffect(() => {
    setFocusKidKey("");
    setHasFocusedKid(false);
  }, [row.id, tab]);
  const subCtxRef = useRef({ agent: row.agent, kids: kids?.children, lv, v, orch, nav });
  subCtxRef.current = { agent: row.agent, kids: kids?.children, lv, v, orch, nav };
  const openSubagent = useCallback((targetId: string) => {
    const cur = subCtxRef.current;
    return openSubagentLink(targetId, {
      preferredAgent: cur.agent,
      kids: cur.kids,
      sessions: cur.lv.sessions,
      threads: cur.v.threads,
      threadOf: cur.v.threadOf,
      orchThreads: cur.orch.threads,
      navigate: (p) => cur.nav(p),
      onClaudeChild: (child) => {
        if (!child.agentId) return false;
        setHasFocusedKid(true);
        setFocusKidKey(child.key);
        return true;
      },
    });
  }, []);
  // The items endpoint pages on the daemon; the legacy path holds the whole transcript and slices here.
  const shownBlocks = useMemo(() => (more ? blocks : blocks.slice(-MAX_RUNS)), [more, blocks]);
  const hidden = blocks.length - shownBlocks.length;
  const [atBottom, setAtBottom] = useState(true);
  const sent = usePendingSends(f?.items, sid);
  const newMark = useNewMark(sid, f?.items, atBottom);

  const scroller = useRef<HTMLDivElement>(null);
  const keepPlace = useKeepPlace(scroller);
  const pinned = useRef(true);
  const lastItem = f?.items.length ? f.items[f.items.length - 1] : undefined;
  const lastText = lastItem?.text?.length || 0;
  const lastOut = lastItem?.output?.length || 0;
  const lastStatus = lastItem?.status || "";
  const size = `${f?.items.length || 0}:${asks.length}:${sent.list.length}:${lastText}:${lastOut}:${lastStatus}:${prompts.map((p) => p.key).join(",")}`;
  // Before paint, so a thread never shows its top for a frame on open.
  useLayoutEffect(() => {
    const el = scroller.current;
    if (!el) return;
    if (pinned.current) scrollFeedToBottom(el);
    else syncFeedTopAttr(el);
  }, [size, row.id, tab]);
  useEffect(() => {
    pinned.current = true;
    setAtBottom(true);
    setMore(false);
  }, [row.id, tab]);
  useStickBottom(scroller, pinned, `${row.id}|${tab}|${!!linkedPage}`, setAtBottom);

  const tabs = useSessionTabs(row);
  const curTab = tab || sid;
  const oldTab = curTab !== sid;
  const sel = useSelection(row.id + "|" + curTab);
  const hlId = useHitFocus({ hit: hit || null, items: f?.items || [], runs: f?.runs || [], scroller, pinned, loadEarlier: feed.loadEarlier, earlierBusy: feed.earlierBusy, onReveal: () => setMore(true) });

  const isCursorCli = !!session && cursorCliChat(session);
  const drivable = row.agent === "claude" || row.agent === "codex" || row.agent === "opencode" || row.agent === "pi" || isCursorCli || !!caps.data?.canResume;
  useViewing([row.id, curTab]);
  useEffect(() => {
    shell.setFind({ thread: row.id });
    return () => shell.setFind(undefined);
  }, [row.id]); // eslint-disable-line react-hooks/exhaustive-deps
  const continued = useMemo(() => [...orch.threads.values()].find((x) => x.nativeId && nativeSid(x) === sid), [orch.threads, sid]);
  // A Cursor desktop or Claude Code Desktop chat has no pane: messages go to its desktop bridge.
  const cursorCli = isCursorCli && !live.running;
  const cursorChat = row.agent === "cursor" && !pane.ok && !(cursorCli && !owned);
  const claudeDesk = row.agent === "claude" && (session?.entrypoint === "claude-desktop" || session?.entrypoint === "local-agent") && !pane.ok;
  const codexDesk = row.agent === "codex" && (session?.entrypoint === "codex-desktop" || caps.data?.kind === "codex-desktop");
  const codexRawId = session?.sessionId || (sid.includes(":") ? sid.slice(sid.indexOf(":") + 1) : sid);
  const [wave5Open, setWave5Open] = useState(false);
  const sentTransport = useSentTransport();
  const hasWave5Controls = ["claude", "codex", "cursor", "cursor-agent", "opencode", "pi"].includes(row.agent);
  const openCodexDesktop = async (wake = false) => {
    if (!codexRawId) return;
    if (wake) {
      try {
        const msg = textRef.current.trim() || "Continue from where you left off.";
        const r = await wave5Api.codexDesktopWake({ threadId: codexRawId, message: msg });
        if (textRef.current.trim()) setText(clearSent(msg));
        sentTransport.note(r.transport || "codex-desktop-wake");
        showToast("Woke Codex Desktop thread");
      } catch (e) {
        showToast("Wake failed", (e as Error).message, { kind: "alert" });
      }
      return;
    }
    window.location.href = `codex://threads/${encodeURIComponent(codexRawId)}`;
    showToast("Opening in Codex Desktop");
  };
  const capDirect = !cursorChat && !claudeDesk && !pane.ok && !!caps.data?.canSend;
  const mode: "tmux" | "continue" | "cursor" | "claude-desktop" | "off" = cursorChat ? "cursor" : claudeDesk ? "claude-desktop" : (pane.ok && pane.target) || capDirect ? "tmux" : owned ? "off" : drivable && orch.status !== "missing" ? "continue" : "off";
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
      if (isCursorCli || row.agent === "cursor" || capDirect) {
        await api.cancel(sid);
        showToast(capDirect ? `Stop sent to ${cliName}` : "Ctrl+C sent to Cursor CLI");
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
  const draft = (body: string, attachments?: string[]) => ({
    thread: row.id, text: body, attachments, receipts: q.receipts,
    generation: caps.data?.threadId === row.id ? caps.data.generation : undefined,
  });
  const amQueue = (body: string) => deliver(draft(body), "queue:" + sid, ({ generation, commandId }) =>
    queueApi.add(row.id, body, { session: pane.target || sid, generation, commandId }));
  const att = useAttachments(row.id, "new");
  const cur = useCursorChat(sid, mode === "cursor");
  const cd = useClaudeDeskChat(sid, mode === "claude-desktop");
  const [optQueued, setOptQueued] = useState<string[] | null>(null);
  const [optListening, setOptListening] = useState<boolean | null>(null);
  const [optStopCleared, setOptStopCleared] = useState(false);
  const [clearBusy, setClearBusy] = useState(false);
  const [endBusy, setEndBusy] = useState(false);
  const [contBusy, setContBusy] = useState(false);
  const [openBusy, setOpenBusy] = useState(false);
  const [stopCurBusy, setStopCurBusy] = useState(false);
  const [stopAllSubBusy, setStopAllSubBusy] = useState(false);
  const [resumeCurBusy, setResumeCurBusy] = useState(false);
  const [dismissStopBusy, setDismissStopBusy] = useState(false);
  const [nqBusy, setNqBusy] = useState("");
  const [nqErr, setNqErr] = useState("");
  const [cdBusy, setCdBusy] = useState("");
  useEffect(() => {
    setOptQueued(null);
    setOptListening(null);
    setOptStopCleared(false);
    setNqErr("");
  }, [sid]);
  useEffect(() => {
    setOptQueued(null);
    setOptListening(null);
    setOptStopCleared(false);
  }, [cur.chat]);
  const effectiveQueued = optQueued ?? cur.chat?.queued ?? [];
  const cursorNativeQueued = cur.chat?.cursorQueued ?? [];
  const queueNow = useTick(cursorNativeQueued.length > 0, 15_000);
  const effectiveListening = optListening ?? cur.chat?.listening ?? false;

  const stopCursor = async () => {
    if (stopCurBusy) return;
    setStopCurBusy(true);
    try {
      await cursorApi.stop(sid);
      showToast(cur.chat?.isSubagent ? "Stop sent to Cursor subagent" : "Stop sent to Cursor");
    } catch (e) {
      showToast("Could not stop Cursor", (e as Error).message, { kind: "alert" });
    } finally {
      setStopCurBusy(false);
      cur.reload();
    }
  };
  const stopAllSubagents = async () => {
    if (stopAllSubBusy) return;
    setStopAllSubBusy(true);
    try {
      await cursorApi.stopSubagents(sid);
      showToast("Stopped running Cursor subagents");
    } catch (e) {
      showToast("Could not stop Cursor subagents", (e as Error).message, { kind: "alert" });
    } finally {
      setStopAllSubBusy(false);
      cur.reload();
    }
  };
  const openParentChat = () => {
    const p = cur.chat?.parentSessionId;
    if (!p) return;
    nav(`/w/${encodeURIComponent(v.threadOf[p] || p)}`);
  };
  const resumeCursor = async (item?: NeedsYouItem) => {
    if (resumeCurBusy) return;
    setResumeCurBusy(true);
    try {
      const res = await cursorApi.resume(sid, item?.promptKey);
      setOptStopCleared(true);
      if (item) dropNeedsYou(item.key, item.promptKey);
      showToast(res?.alreadyRunning ? "Cursor chat is already running" : "Resumed in Cursor");
    } catch (e) {
      if (isCursorAlreadyResolved(e)) {
        setOptStopCleared(true);
        if (item) dropNeedsYou(item.key, item.promptKey);
        showToast("Stop already resolved elsewhere");
      } else {
        showToast("Could not resume Cursor", (e as Error).message, { kind: "alert" });
      }
    } finally {
      setResumeCurBusy(false);
      cur.reload();
      void refreshNeedsYou();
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
    setNqErr("");
    try {
      await cursorApi.nativeQueue(sid, { action, index, text: textVal });
      showToast(action === "steer" ? "Steering Cursor" : action === "send_now" ? "Sending now" : action === "remove" ? "Removed from Cursor queue" : "Updated Cursor queue");
    } catch (e) {
      const msg = (e as Error).message || "Queue action failed";
      setNqErr(msg);
      showToast("Cursor queue action failed", msg, { kind: "alert" });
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
      const r = await deliver(draft(body), "claude:" + sid, (cmd) => claudeDeskApi.send(sid, body, cmd));
      showToast(r.status === "queued" ? "Queued for Claude Desktop" : "Sent to Claude Desktop");
    } catch (e) {
      if (pendId) sent.drop(pendId);
      if (!textRef.current.trim()) setText(body);
      showToast("Send failed", (e as Error).message, { kind: "alert" });
    } finally {
      void caps.reload();
      void queueApi.load(row.id, sid, cliAll);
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
      const r = await deliver(draft(body), "cursor:" + sid, (cmd) => cursorApi.send(sid, body, cmd));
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
      if ((e as { status?: number }).status === 409 && !/command|delivery|receipt|generation|control changed/i.test((e as Error).message)) {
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
      void caps.reload();
      void queueApi.load(row.id, sid, cliAll);
      void cur.reload();
    }
  };
  const bashOk = mode === "tmux" && (row.agent === "claude" || row.agent === "codex");
  const slashOk = bashOk || (mode === "tmux" && (row.agent === "cursor" || row.agent === "opencode" || row.agent === "pi"));
  const cmdHist = useCmdHistory(sid, bashOk);
  const blockedSend = mode === "tmux" && caps.data?.canSend === false;
  const send = async (again?: string) => {
    const body = again ? "!" + again : text.trim();
    const ids = again ? [] : att.ids;
    if (busy || blockedSend || mode === "off" || att.uploading || (mode === "tmux" && !body && !ids.length)) return;
    if (mode === "cursor") {
      if (/^\/model(?:\s+|$)/i.test(body)) {
        showToast("Model switch unavailable", "Cursor Desktop bridge sessions cannot switch models via /model. Switch the model in Cursor.");
        return;
      }
      if (cursorIdleBlocked) {
        if (cur.chat?.isSubagent && cur.chat?.parentSessionId) openParentChat();
        else if (cur.chat?.canContinueAcp) void continueInBackground(body);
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
      if (/^\/model(?:\s+|$)/i.test(body)) {
        showToast("Model switch unavailable", "Claude Desktop bridge sessions cannot switch models via /model. Switch the model in Claude Desktop.");
        return;
      }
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
          const r = await deliver(draft(body, ids), "cli:" + sid, (cmd) => cliApi.sendFull(sid, body, ids, cmd));
          if (r.transport) sentTransport.note(r.transport);
          if (!again) sent.add(body, busyNow);
          if (r.panel) showToast(body.split(/\s/)[0], r.menu ? "A menu is open in the terminal. Answer it there." : undefined, { output: r.panel });
        } catch (e) {
          const st = (e as { status?: number }).status;
          // Files need the direct route: the fallbacks below type only text.
          if (ids.length) throw e;
          if (st === 409 && busyNow && q.status !== "missing" && /prompt is open|input box has text/i.test((e as Error).message)) {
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
      void caps.reload();
      void queueApi.load(row.id, sid, cliAll);
      setBusy(false);
    }
  };

  const tq = useTermQuestion(sid, owned && (row.agent === "claude" || row.agent === "codex" || ((row.agent === "cursor" || row.agent === "opencode" || row.agent === "pi") && pane.ok)) && !asks.length && (awaiting || running));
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
  const actionLabel = mode === "continue" ? "Continue"
    : mode === "cursor" && cursorIdleBlocked ? cur.chat?.isSubagent ? "Open parent" : cur.chat?.canContinueAcp ? "Continue" : "Open"
    : bashOk && text.trimStart().startsWith("!") ? "Run command"
    : cliQueues || (mode === "cursor" && cursorActive && !effectiveListening && !cursorDirectReady) || cdRunning ? "Queue next" : "Send";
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
    if (!document.querySelector(".hg-drawer")) requestAnimationFrame(() => document.querySelector<HTMLTextAreaElement>(".wchat textarea")?.focus());
  };

  // Degraded status only appears when transport or bridge is unavailable or blocked.
  const degraded: CapabilityDegraded | null = (() => {
    if (caps.data?.degraded) return caps.data.degraded;
    if (mode === "cursor" && cur.status === "error" && !cur.chat) {
      return { code: "cursor-error", message: "Could not read Cursor chat status.", actionLabel: "Retry", action: "cursor-retry" };
    }
    if (mode === "cursor" && cur.chat) {
      const c = cur.chat;
      if (c.cursorRunning === false) {
        return { code: "cursor-offline", message: "Cursor is not running.", actionLabel: text.trim() ? "Copy draft & open Cursor" : "Open in Cursor", action: "cursor-open" };
      }
      if (cursorIdleBlocked) {
        if (c.isSubagent) {
          return {
            code: "cursor-subagent",
            message: "Cursor Desktop subagents do not accept direct messages. Stop this subagent or message the parent chat.",
            actionLabel: c.parentSessionId ? "Open parent chat" : "",
            action: c.parentSessionId ? "open-parent" : "",
          };
        }
        if (c.archived) {
          return {
            code: "cursor-archived",
            message: "Archived Cursor Desktop chats are read-only.",
            actionLabel: c.canContinueAcp ? "Continue in Cursor ACP" : "",
            action: c.canContinueAcp ? "continue-acp" : "",
          };
        }
        if (c.draft) {
          return {
            code: "cursor-draft",
            message: "Send the first message in Cursor Desktop before messaging from agent-monitor.",
            actionLabel: "",
            action: "",
          };
        }
        return {
          code: "cursor-idle",
          message: c.deskConnected && !c.deskAxTrusted
            ? "Chat is idle. Grant Accessibility to agent-monitor.app, open in Cursor, or continue in background."
            : "Chat is idle. Open in Cursor or continue in background.",
          actionLabel: c.canContinueAcp ? "Continue in background" : "Open in Cursor",
          action: c.canContinueAcp ? "cursor-acp" : "cursor-open",
        };
      }
      const needsSetup = (!c.approvalMode || c.approvalMode === "manual") && !c.bridge;
      if (needsSetup) {
        return { code: "cursor-setup", message: "Remote approvals need Run Everything in Cursor or Accessibility for agent-monitor.app.", actionLabel: "Open in Cursor", action: "cursor-open" };
      }
    }
    if (mode === "claude-desktop" && cd.status === "error" && !cd.chat) {
      return { code: "cd-error", message: "Could not read Claude Desktop status.", actionLabel: "Retry", action: "cd-retry" };
    }
    if (mode === "claude-desktop" && cd.chat && (!cd.chat.bridgeReady || !cd.chat.canSend)) {
      return {
        code: "cd-offline",
        message: cd.chat.appRunning ? "Claude Desktop bridge is offline." : "Claude Desktop is not running.",
        actionLabel: "Open in Claude Desktop",
        action: "cd-open",
      };
    }
    return null;
  })();

  const handleDegradedAction = (action: string) => {
    if (action === "enable-ax" || action === "open-accessibility") {
      if (requestMacAccessibility()) {
        showToast("Accessibility prompt opened", "Enable agent-monitor.app in System Settings, then return here.");
        caps.reload();
      } else {
        showToast("Grant Accessibility on your Mac", "Open System Settings -> Privacy & Security -> Accessibility and enable agent-monitor.app.");
        nav("/settings");
      }
    } else if (action === "open-app") {
      if (mode === "claude-desktop" || caps.data?.kind === "claude-desktop") void runClaudeDeskAct("open");
      else if (mode === "cursor" || caps.data?.kind === "cursor-desktop") void openInCursor(text.trim());
      else if (codexDesk || caps.data?.kind === "codex-desktop") openCodexDesktop(false);
      else nav("/settings");
    } else if (action === "continue-acp" || action === "cursor-acp") {
      void continueInBackground(text.trim());
    } else if (action === "open-parent") {
      openParentChat();
    } else if (action === "open-settings") {
      nav("/settings");
    } else if (action === "open-desk") {
      showToast("Open agent-monitor.app on your Mac so desktop bridges stay online.");
      nav("/settings");
    } else if (action === "cursor-retry") cur.reload();
    else if (action === "cursor-open") void openInCursor(text.trim());
    else if (action === "cd-retry") cd.reload();
    else if (action === "cd-open") void runClaudeDeskAct("open");
    else if (action === "resume") void resumeCursor(cursorResumeItem);
    else if (action === "continue") setHandoffOpen(true);
    else caps.reload();
  };

  const modelPill: ControlPillSpec | undefined = (() => {
    if (caps.data?.controls.model.supported) {
      const m = caps.data.controls.model;
      return { supported: true, editable: m.editable, current: modelShort(m.current) || m.current, options: m.options.map((o) => ({ value: o, label: modelShort(o) || o })) };
    }
    const raw = mode === "claude-desktop" ? cd.chat?.model : t?.model;
    const lbl = modelShort(raw) || raw || "";
    if (!lbl) return undefined;
    return { supported: true, editable: false, current: lbl, options: [] };
  })();

  const modePill: ControlPillSpec | undefined = (() => {
    if (mode === "tmux" && row.agent === "claude") {
      return { supported: true, editable: true, current: session?.mode || "Mode", options: [], cycleOnly: true, title: "Cycle Claude Code permission mode (Shift+Tab)" };
    }
    if (caps.data?.controls.mode.supported) {
      const m = caps.data.controls.mode;
      return { supported: true, editable: m.editable, current: m.current, options: m.options.map((o) => ({ value: o, label: o })) };
    }
    if (mode === "claude-desktop" && cd.chat?.mode) {
      return { supported: true, editable: false, current: cd.chat.mode, options: [] };
    }
    return undefined;
  })();

  const effortPill: ControlPillSpec | undefined = (() => {
    if (caps.data?.controls.effort.supported) {
      const ef = caps.data.controls.effort;
      return { supported: true, editable: ef.editable, current: ef.current, options: ef.options.map((o) => ({ value: o, label: o })) };
    }
    if (mode === "claude-desktop" && cd.chat?.effort) {
      return { supported: true, editable: false, current: cd.chat.effort, options: [] };
    }
    return undefined;
  })();

  return (
    <FillCtx.Provider value={fillBox}>
    <DiffOpenCtx.Provider value={row.cwd ? (file) => void openSessionDiff(file) : null}>
    <SubagentOpenCtx.Provider value={openSubagent}>
    <section className="wchat" aria-label="Thread">
      <TopReveal />
      <div className="wbar" onMouseDown={onTitlebarMouseDown} onDoubleClick={onTitlebarDoubleClick}>
        {onBack && (
          <button className="btn sm ghost wback" onClick={onBack} aria-label="Back to threads">
            ‹
          </button>
        )}
        <ListShowBtn />
        {paneOf === "main" && openTabs && onCloseTab ? (
          <ThreadTabs
            tabs={openTabs}
            activeId={row.id}
            activeNode={renameId ? <EditTitle title={title} save={(v) => v3.renameSession(renameId, v)} /> : undefined}
            onClose={onCloseTab}
          />
        ) : (
          <>
            <AgentIcon agent={row.agent} size={15} />
            <div className="wcrumb">
              {renameId ? <EditTitle title={title} save={(v) => v3.renameSession(renameId, v)} /> : <b className="trunc" title={title}>{title}</b>}
              {t?.repo && <span className="rp hidephone">{t.repo}</span>}
            </div>
          </>
        )}
        {status && (quietMin >= 2 && session && owned && !cursorNoPane ? (
          <button className={`wstat ${status.cls} wstat-btn`} onClick={() => shell.openPane(session)} title={`No output since ${new Date(session.lastActivityAt).toLocaleTimeString()}. Open the pane to look.`}>
            {status.l}
          </button>
        ) : (
          <span className={`wstat ${status.cls}`}>{status.l}</span>
        ))}
        <LinkedChip list={linked} page={`/w/${encodeURIComponent(row.id)}/linked`} />
        <CostBadge cost={row.thread?.costUsd} est={row.thread?.costEstimated} tokens={row.thread?.tokens} />
        {!(paneOf === "main" && openTabs && onCloseTab) && <span className="sp" />}
        <div className="wbar-a">
          <ReaderBarControls feedRef={scroller} />
          {row.cwd && (
            <button
              type="button"
              className="hg-bar-pill"
              onClick={() => void openSessionDiff()}
              title="Open diff review drawer"
            >
              <span>Diff</span>
              {(editedTotals.add > 0 || editedTotals.del > 0) && (
                <>
                  {editedTotals.add > 0 && <span className="hg-bar-add">+{editedTotals.add}</span>}
                  {editedTotals.del > 0 && <span className="hg-bar-del">-{editedTotals.del}</span>}
                </>
              )}
            </button>
          )}
          {onSplit && (
            <button
              type="button"
              className={`hg-bar-pill hidephone${isSplit ? " on" : ""}`}
              onClick={onSplit}
              title={`Split view (${SPLIT_SHORT})`}
              aria-label="Toggle split view"
            >
              Split
            </button>
          )}
          <BarMenu>
            <ReaderMenuItems />
            <div className="wmenu-sep" />
            <TopBarItem />
            <NarrowBarItems status={status} onSide={onSide} />
            <button role="menuitem" onClick={() => shell.openPalette({ thread: row.id, scope: undefined })}>
              Find in thread
            </button>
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
            {onSplit && (
              <button role="menuitem" onClick={onSplit}>
                {isSplit ? "Close split view" : "Split view"}
                <kbd className="wkbd hidephone">{SPLIT_SHORT}</kbd>
              </button>
            )}
            <button role="menuitem" onClick={() => setHandoffOpen(true)}>
              Continue in...
            </button>
            {row.cwd && (
              <button role="menuitem" onClick={() => newThreadHere(text.trim())}>
                New thread in folder
              </button>
            )}
            {row.agent === "claude" && (
              <button
                role="menuitem"
                disabled={!!cdBusy}
                onClick={() =>
                  mode === "claude-desktop"
                    ? void runClaudeDeskAct("open")
                    : void launchClaudeDesktopDeeplink({ sessionId: sid, folder: row.cwd, needsInput: hasAction }).catch((e) =>
                        showToast("Deep link failed", (e as Error).message, { kind: "alert" }),
                      )
                }
              >
                Open in Claude Desktop
              </button>
            )}
            {codexDesk && codexRawId && (
              <>
                <button role="menuitem" onClick={() => void openCodexDesktop(false)}>
                  Open in Codex Desktop
                </button>
                <button role="menuitem" onClick={() => void openCodexDesktop(true)}>
                  Wake queued turn
                </button>
              </>
            )}
            {hasWave5Controls && (
              <button role="menuitem" onClick={() => setWave5Open(true)}>
                {row.agent === "claude"
                  ? "Claude Native (Cowork / Daemon)..."
                  : row.agent === "codex"
                    ? "Codex Native (Hooks / Wake / Bridge)..."
                    : row.agent === "cursor" || row.agent === "cursor-agent"
                      ? "Cursor Daemon & Queue..."
                      : row.agent === "opencode"
                        ? "OpenCode (Todos / Diff / VCS)..."
                        : "Pi Session Controls..."}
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
          {paneOf === "main" ? <UtilityRailToggle /> : onSide && <DetailsBtn onSide={onSide} />}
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
      <ThreadFindBar feedRef={scroller} threadKey={`${row.id}:${curTab}`} active={paneOf === "main"} />
      <div className="cn-feed-stage">
      <MessageJumpRail feedRef={scroller} threadKey={`${row.id}:${curTab}`} />
      <div
        className={`wfeed ${sel.on ? "wselecting" : ""}`}
        ref={scroller}
        data-scroll-at-top="true"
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
            .filter((p) => !asks.length || p.promptKey?.startsWith("cursor-wait:") || p.promptKey?.startsWith("claude-wait:"))
            .map((p) => {
              const pTitle = stripMarkdownSnippet(p.title || p.why || "Approval waiting", 120) || "Approval waiting";
              const pReply = stripMarkdownSnippet(p.message || "", 180);
              return (
                <div
                  key={p.key}
                  data-turn-id={`prompt:${p.key}`}
                  data-turn-role="approval"
                  data-turn-status="need"
                  data-turn-speaker={agentName(p.agent || row.agent)}
                  data-turn-prompt={pTitle}
                  data-turn-reply={pReply}
                  data-turn-snippet={(pReply || pTitle).slice(0, 120)}
                  data-turn-time={clockOf(p.at)}
                >
                  <Boundary what="This prompt">
                    <PromptCard
                      item={p}
                      onOpenPane={session && mode === "tmux" ? () => shell.openPane(session) : undefined}
                      onOpenCursor={mode === "cursor" || p.promptKey?.startsWith("cursor-wait:") || p.agent === "cursor" ? () => void openInCursor("") : undefined}
                      onOpenClaudeDesk={mode === "claude-desktop" || p.promptKey?.startsWith("claude-wait:") ? () => void runClaudeDeskAct("open") : undefined}
                    />
                  </Boundary>
                </div>
              );
            })}
        {!oldTab && threadSt === "working" && (q.activityDetail?.length || q.activity || running) && (
          <div className="wactivity-wrap" role="status" aria-live="polite">
            {!!q.activityDetail?.length && (
              <div className="wactivity-live">
                <div className="wactivity-live-h">
                  <span className="wic run wpulse">●</span>
                  <span className="wactivity-live-t">{q.activityDetail[0]}</span>
                </div>
                {q.activityDetail.length > 1 && <pre className="wactivity-live-o">{q.activityDetail.slice(1).join("\n")}</pre>}
              </div>
            )}
            {(q.activity || running) && (
              <div className="wactivity">
                <span className="wic run wpulse">●</span> {q.activity || `${cliName} is working…`}
              </div>
            )}
          </div>
        )}
        {!oldTab && endedTask && (
          <div className="wactivity wbg" role="region" aria-label="Output of the task that ended">
            <div className="wbg-hd">
              <span className="wbg-hd-tx">Output of the background task that ended</span>
              <button type="button" className="wbg-btn" onClick={() => setQp((p) => (p.delete("bgtask"), p), { replace: true })}>
                Close
              </button>
            </div>
            <BgOutput sid={qp.get("bgsession") || sid} task={endedTask} ended />
          </div>
        )}
        {!oldTab && !!session?.bgRunning?.length && (
          <BgLine sid={sid} runs={session.bgRunning} />
        )}
        {!oldTab && <AskAnnouncer asks={asks} />}
        {!oldTab && asks.map((a) => {
          const promptText = stripMarkdownSnippet(a.verb || "Approval required", 120) || "Approval required";
          const replyText = stripMarkdownSnippet(a.body || "", 180);
          return (
            <div
              key={a.approvalId}
              data-turn-id={`ask:${a.approvalId}`}
              data-turn-role="approval"
              data-turn-status="need"
              data-turn-speaker={agentName(a.agent || row.agent)}
              data-turn-prompt={promptText}
              data-turn-reply={replyText}
              data-turn-snippet={(replyText || promptText).slice(0, 120)}
              data-turn-time={clockOf(a.approval?.createdAt)}
            >
              <Boundary what="This request">
                <WsApproval ask={a} />
              </Boundary>
            </div>
          );
        })}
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
      <ScrollJump
        el={scroller}
        showNew={newMark.showJump}
        onSawNew={newMark.onSawNew}
        onJumpNew={newMark.onJumpNew}
        onPinBottom={() => {
          pinned.current = true;
          setAtBottom(true);
        }}
      />
      </div>
      </ChatAgentCtx.Provider>
      </HitCtx.Provider>
      </SelectCtx.Provider>
      </ChildCtx.Provider>
      <SelectBar sel={sel} blocks={blocks} title={title} />
      <div className="wdock">
      {(!oldTab || hasFocusedKid) && (
        <RunningKids
          sid={tab || latestSession(row)}
          data={kids}
          onStopAll={!oldTab && mode === "cursor" && !cur.chat?.isSubagent ? () => void stopAllSubagents() : undefined}
          stopAllBusy={stopAllSubBusy}
          focusKey={focusKidKey}
          onFocusHandled={clearFocusKid}
        />
      )}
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
        sendLabel={running && caps.data?.canSteer ? "Steer now" : "Send now"}
        steer={running && !!caps.data?.canSteer}
        onEdit={(body) => setText((cur) => (cur.trim() ? `${cur}\n${body}` : body))}
        cli={(row.agent === "claude" || row.agent === "codex" || row.agent === "cursor" || row.agent === "opencode" || row.agent === "pi") && owned ? { session: sid, name: cliName, showAll: cliAll, onShowAll: setCliAll } : undefined}
      />
      {(!!q.statusLine?.length || !!credits) && (
        <pre className={`wstatus ${statusOpen ? "open" : ""}`} aria-label="Agent status line" title={statusOpen ? "Show one line" : "Show the full status line"} onClick={() => setStatusOpen((o) => !o)}>
          {[...(q.statusLine || []), ...(credits ? [credits] : [])].slice(0, statusOpen ? undefined : 1).join("\n")}
        </pre>
      )}
      <DegradedBanner degraded={degraded} onAction={handleDegradedAction} busy={openBusy || contBusy || !!cdBusy} />
      {mode === "cursor" && cur.chat && (() => {
        const c = cur.chat;
        const isStopped = !!c.stopped && !effectiveListening && !optStopCleared;
        const hasQueue = effectiveQueued.length > 0 || cursorNativeQueued.length > 0;
        if (!effectiveListening && !isStopped && !hasQueue) return null;
        return (
          <div className="hg-tray" role="status">
            {effectiveListening && (
              <div className="hg-tray-row">
                <span className="wcur-pill wait">Waiting for your reply</span>
                <span className="sp" />
                <button type="button" className="btn sm ghost" disabled={endBusy} onClick={() => void endTurn()}>
                  {endBusy ? "Ending..." : "Done waiting"}
                </button>
              </div>
            )}
            {isStopped && (
              <>
                <div className="hg-tray-row">
                  <span className={`wcur-pill ${c.stopStatus === "error" ? "err" : ""}`}>
                    {c.stopReason || (c.stopStatus === "error" ? "Agent stopped retrying" : "Turn stopped")}
                  </span>
                  <span className="sp" />
                  {c.canResume ? (
                    <button type="button" className="btn sm pri" disabled={resumeCurBusy} onClick={() => void resumeCursor(cursorResumeItem)}>
                      {resumeCurBusy ? "Resuming..." : "Resume"}
                    </button>
                  ) : (
                    <button type="button" className="btn sm ghost" disabled={openBusy} onClick={() => void openInCursor(text.trim())}>
                      {openBusy ? "Opening..." : "Open in Cursor"}
                    </button>
                  )}
                  <button type="button" className="btn sm ghost" disabled={dismissStopBusy} onClick={() => void dismissCursorStop()}>
                    {dismissStopBusy ? "Dismissing..." : "Dismiss"}
                  </button>
                </div>
                {(c.stopDetail || c.stopReqId) && (
                  <div className="hg-tray-sub">
                    {c.stopDetail}
                    {c.stopReqId ? `${c.stopDetail ? " " : ""}Request ID: ${c.stopReqId}` : ""}
                  </div>
                )}
              </>
            )}
            {cursorNativeQueued.length > 0 && (() => {
              const chatIdle = !cursorActive && !effectiveListening;
              const allStale = chatIdle && cursorNativeQueued.every((it) => !!it.queuedAtMs && queueNow - it.queuedAtMs > 2 * 60_000);
              return (
              <div className="wcur-q" aria-label="Queued in Cursor">
                <div className="wcur-qh">
                  <span>{allStale ? "Stale in Cursor" : "Queued in Cursor"} · {cursorNativeQueued.length}</span>
                </div>
                {nqErr && (
                  <div className="hg-tray-sub" role="alert">
                    {nqErr}
                  </div>
                )}
                {cursorNativeQueued.map((it, i) => {
                  const ageMs = it.queuedAtMs ? Math.max(0, queueNow - it.queuedAtMs) : 0;
                  const showAge = !!it.queuedAtMs && ageMs > 2 * 60_000;
                  const isStale = showAge && chatIdle;
                  return (
                  <div key={it.id || `cq-${i}`} className="wcur-qi">
                    <span className="wcur-pos tab-num">{i === 0 ? "next" : `#${i + 1}`}</span>
                    <span className="wcur-qt">
                      {it.text || (it.images ? `(${it.images} ${it.images === 1 ? "image" : "images"})` : "(empty)")}
                    </span>
                    {!!it.images && !!it.text && (
                      <span className="wcur-pos">{it.images} {it.images === 1 ? "image" : "images"}</span>
                    )}
                    {showAge && (
                      <span className="wcur-pos">
                        {isStale ? `Stale in Cursor · queued ${fmtQueueAge(ageMs)} ago` : `queued ${fmtQueueAge(ageMs)} ago`}
                      </span>
                    )}
                    <span className="wcur-qa">
                      <button type="button" className="btn sm ghost" disabled={!!nqBusy} onClick={() => void runNativeQueue("steer", i)}>
                        {nqBusy === `steer:${i}` ? "Steering..." : "Steer"}
                      </button>
                      <button type="button" className="btn sm ghost" disabled={!!nqBusy} onClick={() => void runNativeQueue("send_now", i)}>
                        {nqBusy === `send_now:${i}` ? "Sending..." : "Send now"}
                      </button>
                      <button type="button" className="btn sm ghost" disabled={!!nqBusy} onClick={() => void runNativeQueue("remove", i)}>
                        {nqBusy === `remove:${i}` ? "Removing..." : "Remove"}
                      </button>
                    </span>
                  </div>
                  );
                })}
              </div>
              );
            })()}
            {effectiveQueued.length > 0 && (
              <div className="wcur-q" aria-label="Queued in agent-monitor">
                <div className="wcur-qh">
                  <span>Queued in agent-monitor · {effectiveQueued.length}</span>
                  <button type="button" className="btn sm ghost" disabled={clearBusy} onClick={() => void clearCursorQueue()}>
                    {clearBusy ? "Clearing..." : "Clear all"}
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
          </div>
        );
      })()}
      {mode === "claude-desktop" && cd.chat && cd.chat.queued.length > 0 && (
        <div className="hg-tray" role="status" aria-label="Queued for Claude Desktop">
          <div className="wcur-q">
            <div className="wcur-qh">
              <span>Queued for Claude Desktop · {cd.chat.queued.length}</span>
              <button type="button" className="btn sm ghost" disabled={!!cdBusy} onClick={() => void runClaudeDeskAct("clear")}>
                {cdBusy === "clear" ? "Clearing..." : "Clear all"}
              </button>
            </div>
            {cd.chat.queued.map((body, i) => (
              <div key={`cdq-${i}`} className="wcur-qi">
                <span className="wcur-pos tab-num">{i === 0 ? "next" : `#${i + 1}`}</span>
                <span className="wcur-qt">{body}</span>
              </div>
            ))}
          </div>
        </div>
      )}
      {row.agent === "codex" && (
        <CodexInlineBar
          codexSessionId={codexRawId}
          codexDesk={codexDesk}
          wakeEligible={!!caps.data?.wave5?.codexWakeEligible || (codexDesk && !running)}
          composerText={text}
          onClearComposer={() => setText(clearSent(text))}
          onOpenControls={() => setWave5Open(true)}
        />
      )}
      <details className="w-review-draft" key={asks[0]?.approvalId || "draft"} open={!asks.length || !window.matchMedia("(max-width: 760px)").matches}>
        <summary>{text ? "Show draft" : "Show composer"}</summary>
      <Delivery cap={caps.data} connected={lv.connected} q={q} target={`${agentName(row.agent)} · ${mode === "continue" ? "New thread" : caps.data?.kind || mode} · ${sid.slice(-8)}`} refresh={() => void queueApi.load(row.id, sid, cliAll)} />
      <Composer
        value={text}
        onChange={setText}
        onSubmit={() => void send()}
        bash={bashOk}
        history={bashOk ? cmdHist : undefined}
        promptSession={sid}
        agent={row.agent}
        skills={slashOk}
        commands={slashOk ? agentCommands(row.agent).map(([key, label]) => ({ key, label, run: () => setText(`/${key} `) })) : undefined}
        onRunCmd={bashOk ? (cmd) => void send(cmd) : undefined}
        onEmptyUp={() => qref.current?.selectNewest() ?? false}
        disabled={false}
        placeholder={
          cliQueues
            ? `${cliName} is working.${touch ? "" : " ⌘↵ adds the message to its own queue."} @ inserts a file`
            : mode === "tmux"
              ? bashOk
                ? "Message the agent · ! command · / commands · @ file"
                : slashOk
                  ? "Message the agent · / commands · @ file"
                  : "Message the agent · @ file"
              : mode === "cursor"
                ? cur.chat?.isSubagent
                  ? "Subagents do not accept direct messages. Open the parent chat or stop this subagent."
                  : cursorIdleBlocked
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
        footer={
          <>
            <span className="cn-foot-loc trunc" title={row.cwd}>
              This Mac{t?.repo ? ` · ${t.repo}` : ""}
            </span>
            <TransportPill
              agent={row.agent}
              caps={caps.data}
              claudeUdsReady={session?.claudeUdsReady || t?.claudeUdsReady}
              paneOk={pane.ok}
              sentTransport={sentTransport.sent}
              onOpenControls={hasWave5Controls ? () => setWave5Open(true) : undefined}
            />
            <ResumeChip tool={session?.tool || row.agent} sessionId={session?.sessionId || sid.slice(sid.indexOf(":") + 1)} cwd={session?.cwd || row.cwd} profile={session?.profile || row.thread?.profile} transcriptPath={session?.transcriptPath} />
            <span className="sp" />
            {threadSt === "working" && (
              <button
                type="button"
                className={`btn sm ghost wcd-bell ${doneBellOn ? "on" : ""}`}
                onClick={toggleDoneBell}
                aria-pressed={doneBellOn}
                title={doneBellOn ? "Cancel alert when this turn finishes" : "Alert me when this turn finishes"}
              >
                {doneBellOn ? "Alert on" : "Alert when done"}
              </button>
            )}
            {caps.data?.context && <ContextRing percent={caps.data.context.percent} used={caps.data.context.used} window={caps.data.context.window} source={caps.data.context.source} />}
          </>
        }
      >
          <ComposerPills
            agent={row.agent}
            agentLabel={agentName(row.agent)}
            model={modelPill}
            mode={modePill}
            effort={effortPill}
            disabled={!!keyBusy}
            onMode={mode === "tmux" && row.agent === "claude" ? () => void sendTermKey("mode") : undefined}
          />
          <span className="sp" />
          {(row.agent === "claude" || row.agent === "codex" || row.agent === "opencode" || row.agent === "pi" || cursorCli || !!caps.data?.canResume) && (
            <SessionLifeBtn sid={sid} live={mode === "tmux"} owned={owned} prompt={text} files={att.ids} onResumed={() => (setText(clearSent(text)), att.clear())} />
          )}
          {mode === "cursor" && cursorActive && (caps.data?.canStop ?? true) && (
            <button type="button" className="btn sm ghost" disabled={stopCurBusy} onClick={() => void stopCursor()} title={cur.chat?.isSubagent ? "Stop this running Cursor subagent" : "Stop the running Cursor turn"}>
              {stopCurBusy ? "Stopping…" : "■ Stop"}
            </button>
          )}
          {mode === "continue" ? (
            <button className="btn sm pri" onClick={() => void send()} disabled={busy || att.uploading} title="agent-monitor resumes this session in its folder">
              {busy ? "Continuing…" : "Continue here"}
            </button>
          ) : cursorIdleBlocked && cur.chat?.isSubagent ? (
            <>
              {cur.chat.parentSessionId && (
                <button type="button" className="btn sm pri" onClick={openParentChat} title={cur.chat.parentTitle ? `Open parent chat: ${cur.chat.parentTitle}` : "Open parent chat"}>
                  Open parent chat
                </button>
              )}
              {cur.chat.canContinueAcp && (
                <button type="button" className="btn sm ghost" onClick={() => void continueInBackground(text.trim())} disabled={contBusy || busy} title="Continue in Cursor ACP">
                  {contBusy ? "Starting…" : "Continue in Cursor ACP"}
                </button>
              )}
            </>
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
            {mode === "tmux" && busyNow && (caps.data?.canStop ?? pane.ok) && (
              <>
                <button className="btn sm ghost" disabled={escBusy} onClick={() => void pressStopKey()} title={capDirect ? `Stop the running ${cliName} turn` : isCursorCli || row.agent === "cursor" ? "Send Ctrl+C to Cursor CLI" : `Press Esc in the terminal: ${cliName} stops its turn`} aria-label={capDirect ? "Stop turn" : isCursorCli || row.agent === "cursor" ? "Stop with Ctrl+C" : "Stop with Esc"}>
                  {escBusy ? "Stopping…" : capDirect ? "■ Stop" : isCursorCli || row.agent === "cursor" ? "Ctrl+C" : "Esc"}
                </button>
                {pane.ok && !(isCursorCli || row.agent === "cursor") && (
                  <button type="button" className="btn sm ghost" disabled={!!keyBusy} onClick={() => void sendTermKey("ctrlc")} title="Kill the running command (Ctrl+C)">
                    {keyBusy === "ctrlc" ? "…" : "Ctrl+C"}
                  </button>
                )}
                {pane.ok && row.agent === "claude" && (
                  <button type="button" className="btn sm ghost" disabled={!!keyBusy} onClick={() => void sendTermKey("ctrlb")} title="Move running command to background (Ctrl+B)">
                    {keyBusy === "ctrlb" ? "…" : "Ctrl+B"}
                  </button>
                )}
              </>
            )}
            <button
              className="wsend"
              onClick={() => void send()}
              disabled={busy || blockedSend || mode === "off" || att.uploading || (mode === "cursor" && cur.status === "loading") || (mode === "claude-desktop" && (cd.status === "loading" || cd.chat?.canSend === false)) || (!text.trim() && (mode === "cursor" || mode === "claude-desktop" || !att.ids.length))}
              aria-label={actionLabel}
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
              {actionLabel}
            </button>
            </>
          )}
      </Composer>
      </details>
      </div>
      </>
      )}
      <TermDock target={mode === "tmux" && pane.target ? agentTerm(sid, row.cwd) : cwdTerm(row.cwd)} />
      {dnav.cur && row.cwd && <DiffDrawer threadId={`cwd:${row.cwd}`} nav={dnav.cur} onClose={dnav.close} onFile={dnav.setFile} />}
      <HandoffModal
        open={handoffOpen}
        mode="continue"
        onClose={() => setHandoffOpen(false)}
        sessionId={sid}
        threadId={row.id}
        cwd={caps.data?.cwd || row.cwd}
        cwdExists={caps.data?.cwdExists}
        cwdFallback={caps.data?.cwdFallback}
        currentAgent={row.agent}
        canContinueIn={caps.data?.canContinueIn}
      />
      <Wave5Drawer
        open={wave5Open}
        onClose={() => setWave5Open(false)}
        agent={row.agent}
        threadId={row.id}
        sessionId={sid}
        cwd={row.cwd}
        needsInput={hasAction}
        caps={caps.data}
        onReloadCaps={caps.reload}
      />
    </section>
    </SubagentOpenCtx.Provider>
    </DiffOpenCtx.Provider>
    </FillCtx.Provider>
  );
}
