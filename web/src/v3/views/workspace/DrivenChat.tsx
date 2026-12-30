import { Delivery } from "./Delivery";
// Chat for a driven (orchestrator) thread: items grouped per run, inline approvals, composer.
import { Fragment, useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { showToast } from "../../../app/toast";
import { clearSent, useDraft } from "../../../lib/draft";
import { shortCwd } from "../../../lib/format";
import { insertFor } from "../../../lib/insert";
import { useDocTitle } from "../../../lib/title";
import { useViewing } from "../../../lib/viewing";
import { useLive } from "../../../lib/ws";
import { ReaderBarControls, ReaderMenuItems, ThreadFindBar } from "./ReaderControls";
import { ApiError } from "../../api/client";
import { useThreadCapabilities } from "../../api/capabilities";
import { drivenNeedIds, useNeedsYou } from "../../api/needsYou";
import { agentLabel, allowOnce, closeThread, continueInParent, interruptThread, modelsOf, pinThread, renameThread, sendMessage, setEffort, setThreadMode, setThreadModel, settleThread, spendBlockOf, toMs, useAgents, useClaudeProfiles, useOrch, type ODetail, type OItem, type ORun, type OThread, type SpendBlock } from "../../api/orch";
import { fireDoneAlert, takeDoneWatch, useDoneWatch } from "../../api/notify";
import { queueApi, useQueue } from "../../api/queue";
import { Boundary } from "../../components/Boundary";
import { copyWithToast } from "../../components/CopyBtn";
import { EditTitle, PaneCtx, startRename } from "../../components/EditTitle";
import { FillCtx, SubagentOpenCtx } from "../../components/Markdown";
import { openSubagentLink } from "../../lib/subagentLink";
import { usd } from "../../components/Spend";
import { CostBadge } from "../../components/SpendBits";
import { useShell } from "../../ctx";
import { agentName, useV3 } from "../../live";
import { DetailsBtn, ListShowBtn, TopBarItem, TopReveal } from "./barToggles";
import { agentCommands } from "./agentCommands";
import { blocksOf, ChatAgentCtx, clockOf, FoldItem, isReviewItem, kidState, RunBlock, stripMarkdownSnippet, SubagentCard, useTick } from "./ChatBlocks";
import { Composer, useAttachments, type PickCommand } from "./Composer";
import { DiffDrawer } from "./DiffDrawer";
import { gitKey, isLoopback, runDiff, useDiffNav, useGit } from "./git";
import { openIn } from "./GitBox";
import { HandoffModal } from "./HandoffModal";
import { handoverOf, nativeSid, serverDrivenRow, terminalTarget } from "./handover";
import { HitCtx, useHitFocus, type HitReq } from "./hit";
import { DiffOpenCtx } from "./InlineEditCard";
import { LinkedChip, LinkedPage, type LinkedEntry } from "./linked";
import { ResumeChip, SelectBar, SelectCtx, useSelection } from "./MsgActions";
import { claudeModelList } from "./NewThread";
import { QueueList, type QueueListHandle } from "./QueueList";
import { ReviewCard, ReviewStart } from "./Review";
import { childMap, descendants, drivenLabel, drivenThreads, PERM_MODES, WORKSPACE_LABEL, workspaceOf } from "./rows";
import { scrollFeedToBottom, ScrollJump, syncFeedTopAttr, useKeepPlace, useStickBottom } from "./ScrollJump";
import { NewLine, PendingBubbles, sinceText, useNewMark, usePendingSends } from "./sendMarks";
import { drivenTerm, TermDock, toggleTerm, useTermOpen } from "./TermDock";
import { ComposerPills, ContextRing, DegradedBanner, requestMacAccessibility, type ControlPillSpec } from "./UnifiedComposer";
import { useWatchedFeed } from "./watched";
import { askFromApproval, askFromRequest, AskAnnouncer, WsApproval, type AskInfo } from "./WsApproval";
import { SPLIT_SHORT } from "../../layout";
import { MessageJumpRail } from "../../components/MessageJumpRail";
import { ThreadTabs, type TabItem } from "./ThreadTabs";
import { useRegisterDiffHandler, UtilityRailToggle } from "./RightUtilityRail";
import { onTitlebarDoubleClick, onTitlebarMouseDown } from "../../macDrag";
import { AcpConfigPills, launchClaudeDesktopDeeplink, TransportPill, Wave5Drawer } from "./Wave5Controls";

export { blocksOf, ChatAgentCtx, FoldItem, isReviewItem, ItemRow, KID_DOT, kidState, MsgMeta, parseTodos, RunBlock, setFoldPref, SubagentCard, useCmdPref, useFoldPref, useTick } from "./ChatBlocks";

export function DrivenChat({ detail, onBack, onSide, hit, linkedPage, onSplit, isSplit, tabs, onCloseTab }: { detail: ODetail; onBack?: () => void; onSide?: () => void; hit?: HitReq | null; linkedPage?: boolean; onSplit?: () => void; isSplit?: boolean; tabs?: TabItem[]; onCloseTab?: (id: string) => void }) {
  const v = useV3();
  const git = useGit(detail.thread.id, gitKey(detail));
  const dnav = useDiffNav();
  const caps = useThreadCapabilities(detail.thread.id, true);
  const [handoff, setHandoff] = useState<null | "continue" | "fork">(null);
  const [wave5Open, setWave5Open] = useState(false);
  const local = isLoopback();
  const termOpen = useTermOpen();
  const cps = git.data?.checkpoints || [];
  const noGit = git.status === "nogit" || git.status === "missing" || !!detail.thread.worktree?.removed;
  const orch = useOrch();
  const t = detail.thread;
  const threads = useMemo(() => {
    const m = drivenThreads(orch);
    for (const c of detail.children || []) if (!m.has(c.id)) m.set(c.id, c);
    return m;
  }, [orch, detail.children]);
  const kids = useMemo(() => childMap(threads), [threads]);
  const myKids = kids.get(t.id) || [];
  const desc = useMemo(() => descendants(t.id, kids), [t.id, kids]);
  const ny = useNeedsYou();
  const needIds = useMemo(() => drivenNeedIds(ny.items, v.approvals.values()), [ny.version, v.approvals]); // eslint-disable-line react-hooks/exhaustive-deps
  const parent = t.parentId ? threads.get(t.parentId) : undefined;
  const running = t.status === "running" || t.status === "starting";
  // A "!" command runs outside the agent turn; Stop ends it first.
  const bashRun = detail.runs.some((r) => r.status === "running" && r.id.startsWith("ob_"));
  const waitingOn = myKids.filter((c) => c.status === "running" || c.status === "starting" || c.status === "waiting");
  const now = useTick(running || waitingOn.length > 0 || detail.runs.some((r) => r.status === "running"));
  const feed = useRef<HTMLDivElement>(null);
  const keepPlace = useKeepPlace(feed);
  const [text, setText] = useDraft("d:" + t.id);
  useDocTitle(t.title);
  const shell = useShell();
  const findSid = nativeSid(t);
  useViewing([t.id, findSid]);
  useEffect(() => {
    shell.setFind(findSid ? { thread: findSid, label: t.title } : undefined);
    return () => shell.setFind(undefined);
  }, [findSid, t.title]); // eslint-disable-line react-hooks/exhaustive-deps
  const [busy, setBusy] = useState(false);

  const blocks = useMemo(() => blocksOf(detail.items, detail.runs), [detail.items, detail.runs]);
  const diffOk = git.status === "ok";
  const viewBlocks = useMemo(
    () => blocks.map((b) => ({ key: b.key, run: b.run, items: b.items.some(isReviewItem) ? b.items.filter((i) => !isReviewItem(i)) : b.items, diff: b.run && diffOk ? runDiff(cps, b.run, b.items.some((i) => i.kind === "fileChange" && i.status === "completed")) : null })),
    [blocks, diffOk, git.data?.checkpoints], // eslint-disable-line react-hooks/exhaustive-deps
  );
  const [atBottom, setAtBottom] = useState(true);
  const sent = usePendingSends(detail.items, t.id);
  const newMark = useNewMark(t.id, detail.items, atBottom);

  // A continued session: its earlier conversation, read-only, and who owns the session now.
  const lv = useLive();
  const ho = handoverOf(t, serverDrivenRow(v.threads, t.id), t.nativeId ? lv.sessions.get(`${t.agent}:${t.nativeId}`) : undefined, detail.runs);
  const [liveRefused, setLiveRefused] = useState(false);
  useEffect(() => setLiveRefused(false), [t.id]);
  const termLive = ho.live || liveRefused;
  const termTo = `/w/${encodeURIComponent(terminalTarget(ho.sid, v.threads))}`;
  const past = useWatchedFeed(t.agent === "claude" || t.agent === "codex" || t.agent === "cursor" || t.agent === "opencode" || t.agent === "pi" ? ho.sid : "", t.id, false, false);
  const regAgents = useAgents();
  const claudeLogins = useClaudeProfiles();
  const [pickBusy, setPickBusy] = useState(false);
  const agentRow = regAgents.list.find((a) => a.id === t.agent);
  const claudeModels = t.agent === "claude" ? (claudeLogins.find((p) => (t.profile ? p.name === t.profile : p.default)) ?? claudeLogins[0])?.models : undefined;
  const modelChoices = useMemo(() => {
    const base = t.agent === "claude" ? claudeModelList(modelsOf(agentRow), claudeModels) : modelsOf(agentRow);
    const list = base.slice();
    for (const id of caps.data?.controls.model.options || []) {
      if (id && !list.some((m) => m.id === id)) list.push({ id, name: id });
    }
    if (t.agent === "codex" && !list.length) {
      for (const id of ["gpt-5.4", "gpt-5.3-codex", "o3"]) list.push({ id, name: id });
    }
    const curModel = caps.data?.controls.model.current || t.model;
    if (curModel && !list.some((m) => m.id === curModel)) list.unshift({ id: curModel, name: curModel });
    return list;
  }, [t.agent, t.model, agentRow, claudeModels, caps.data]);
  const modeLabel = (id: string) =>
    PERM_MODES.find((p) => p.key === id)?.label ||
    ({ "read-only": "Read only", "workspace-write": "Workspace write", build: "Build", plan: "Plan", ask: "Ask", agent: "Agent" } as Record<string, string>)[id] ||
    id;
  const modeChoices = useMemo(() => {
    if (caps.data && !caps.data.controls.mode.supported) return [];
    const capOpts = caps.data?.controls.mode.options;
    if (capOpts?.length) return capOpts.map((id) => ({ id, label: modeLabel(id) }));
    if (t.agent === "pi") return [];
    if (t.agent === "opencode") return [{ id: "build", label: "Build" }, { id: "plan", label: "Plan" }];
    if (t.agent === "codex") return [{ id: "read-only", label: "Read only" }, { id: "workspace-write", label: "Workspace write" }];
    if (t.agent === "cursor" || t.agent === "cursor-agent") return [{ id: "agent", label: "Agent" }, { id: "plan", label: "Plan" }, { id: "ask", label: "Ask" }];
    return PERM_MODES.map((m) => ({ id: m.key, label: m.label }));
  }, [t.agent, caps.data]);
  const currentMode =
    caps.data?.controls.mode.current ||
    (t.agent === "pi"
      ? ""
      : t.agent === "opencode"
        ? t.permissionMode || "build"
        : t.agent === "codex"
          ? t.sandbox || "read-only"
          : t.agent === "cursor" || t.agent === "cursor-agent"
            ? (t.permissionMode === "plan" ? "plan" : t.permissionMode === "manual" ? "ask" : "agent")
            : t.permissionMode || "manual");
  const currentModel = caps.data?.controls.model.current || t.model || "";
  const effortCtrl = caps.data?.controls.effort;
  const effortOptions = useMemo(() => {
    if (effortCtrl && !effortCtrl.supported) return [];
    if (effortCtrl?.options?.length) return effortCtrl.options;
    if (t.agent === "claude") return ["off", "low", "medium", "high", "xhigh", "max"];
    if (t.agent === "codex") return ["none", "minimal", "low", "medium", "high", "xhigh", "max"];
    if (t.agent === "opencode") return ["low", "medium", "high", "max"];
    if (t.agent === "pi") return ["off", "minimal", "low", "medium", "high", "xhigh"];
    return [];
  }, [effortCtrl, t.agent]);
  const currentEffort = effortCtrl?.current || t.effort || (effortOptions.includes("medium") ? "medium" : effortOptions[0] || "");
  const pickModel = async (val: string) => {
    if (!val || val === currentModel || pickBusy) return;
    setPickBusy(true);
    try {
      await setThreadModel(t.id, val);
      caps.reload();
    } catch (e) {
      showToast("Could not change model", (e as Error).message, { kind: "alert" });
    } finally {
      setPickBusy(false);
    }
  };
  const pickMode = async (val: string) => {
    if (!val || val === currentMode || pickBusy) return;
    setPickBusy(true);
    try {
      await setThreadMode(t.id, val);
      caps.reload();
    } catch (e) {
      showToast("Could not change mode", (e as Error).message, { kind: "alert" });
    } finally {
      setPickBusy(false);
    }
  };
  const pickEffort = async (val: string) => {
    if (!val || val === currentEffort || pickBusy) return;
    setPickBusy(true);
    try {
      await setEffort(t.id, val);
      caps.reload();
    } catch (e) {
      showToast("Could not change effort", (e as Error).message, { kind: "alert" });
    } finally {
      setPickBusy(false);
    }
  };
  const gitTotals = useMemo(() => {
    const fs = git.data?.files || [];
    return { count: fs.length, add: fs.reduce((n, f) => n + (f.add || 0), 0), del: fs.reduce((n, f) => n + (f.del || 0), 0) };
  }, [git.data]);
  const workingNow = running || bashRun || t.status === "waiting" || waitingOn.length > 0;
  const [doneBellOn, toggleDoneBell] = useDoneWatch(t.id);
  const wasWorking = useRef(false);
  useEffect(() => {
    if (wasWorking.current && !workingNow && takeDoneWatch([t.id])) {
      fireDoneAlert(t.title, `/w/${encodeURIComponent(t.id)}`);
    }
    wasWorking.current = workingNow;
  }, [workingNow, t.id, t.title]);
  const pastBlocks = useMemo(() => {
    const f = past.feed;
    if (!f) return [];
    const born = toMs(t.createdAt);
    const items = f.items.filter((i) => toMs(i.startedAt) < born);
    const ids = new Set(items.map((i) => i.runId));
    return blocksOf(items, f.runs.filter((r) => ids.has(r.id)));
  }, [past.feed, t.createdAt]);

  const ownAsks: AskInfo[] = useMemo(
    () =>
      detail.requests
        .filter((r) => r.state === "open")
        .map((r) => askFromRequest(r, v.approvals.get(r.approvalId), detail.items.find((i) => i.id === r.itemId), t.agent)),
    [detail.requests, detail.items, v.approvals, t.agent],
  );
  // Requests of subagents at any depth, decided here and labelled with the subagent's title.
  const kidAsks: AskInfo[] = useMemo(() => {
    const ids = new Map(desc.map((d) => [d.id, d]));
    const own = new Set(ownAsks.map((a) => a.approvalId));
    return [...v.approvals.values()]
      .filter((a) => a.state === "pending" && a.drivenId && !own.has(a.id) && (ids.has(a.drivenId) || (a.rootId === t.id && a.drivenId !== t.id)))
      .sort((a, b) => a.createdAt - b.createdAt)
      .map((a) => {
        const c = ids.get(a.drivenId!) || threads.get(a.drivenId!);
        return { ...askFromApproval(a), from: { id: a.drivenId!, title: c?.title || "Subagent" } };
      });
  }, [v.approvals, desc, ownAsks, t.id, threads]);
  const asks = useMemo(() => {
    const list = [...ownAsks, ...kidAsks];
    const seen = new Set(list.map((a) => a.approvalId));
    for (const it of ny.items) {
      if (it.kind !== "approval" || !it.approval || it.approval.state !== "pending" || seen.has(it.approval.id)) continue;
      if (it.threadId === t.id || it.approval.drivenId === t.id || (findSid && (it.sessionId === findSid || it.approval.sessionId === findSid))) {
        seen.add(it.approval.id);
        list.push(askFromApproval(it.approval));
      }
    }
    return list;
  }, [ownAsks, kidAsks, ny.items, t.id, findSid]);
  const hasWave5Controls = ["claude", "codex", "cursor", "cursor-agent", "opencode", "pi"].includes(t.agent);

  // One card per run that delegated: a child goes to the run whose time span holds its start.
  const cards = useMemo(() => {
    const m = new Map<string, OThread[]>();
    const runs = [...detail.runs].sort((a, b) => toMs(a.startedAt) - toMs(b.startedAt));
    for (const c of myKids) {
      const at = toMs(c.createdAt);
      let key = "_end";
      for (const r of runs) if (toMs(r.startedAt) <= at + 1000) key = r.id;
      m.set(key, [...(m.get(key) || []), c]);
    }
    return m;
  }, [myKids, detail.runs]);

  // Stick to the bottom while new content arrives, unless the reader scrolled up.
  const pinned = useRef(true);
  const lastLen = detail.items.reduce((n, i) => n + (i.text?.length || 0), 0) + detail.items.length + asks.length + pastBlocks.length + sent.list.length;
  // Before paint, so a thread never shows its top for a frame on open.
  useLayoutEffect(() => {
    const el = feed.current;
    if (!el) return;
    if (pinned.current) scrollFeedToBottom(el);
    else syncFeedTopAttr(el);
  }, [lastLen, t.id]);
  useEffect(() => {
    pinned.current = true;
    setAtBottom(true);
  }, [t.id]);
  useStickBottom(feed, pinned, t.id, setAtBottom);
  const hlId = useHitFocus({ hit: hit || null, items: detail.items, runs: detail.runs, scroller: feed, pinned });
  const sel = useSelection(t.id);
  const allBlocks = useMemo(() => [...pastBlocks, ...blocks], [pastBlocks, blocks]);


  const closed = t.status === "closed";
  const wtGone = !!t.worktree?.removed;
  const canSend = caps.data ? caps.data.canSend : !closed;
  const canStop = caps.data ? caps.data.canStop : running || t.status === "waiting";
  const canQueue = caps.data ? caps.data.canQueue : true;
  const canSteer = caps.data ? caps.data.canSteer : t.agent === "codex" || t.agent === "claude";
  const canFork = caps.data ? caps.data.canFork : !noGit;
  const att = useAttachments(t.id);
  const q = useQueue(t.id);
  const qref = useRef<QueueListHandle>(null);
  // Queue while working when supported; if canQueue is false and canSteer is true, send steers live.
  const queueing = canQueue && q.status !== "missing" && !closed && (running || t.status === "waiting" || termLive || q.items.some((i) => i.state === "queued" || i.state === "sending"));
  const actionLabel = !att.ids.length && text.trimStart().startsWith("!") ? "Run command"
    : !att.ids.length && /^\/side\s+\S/.test(text.trim()) ? "Ask separately"
    : !att.ids.length && /^\/model(?:\s|$)/i.test(text.trim()) ? "Model"
    : queueing ? "Queue next" : running && canSteer ? "Steer now" : "Send";
  const retry = useRef<{ key: string; id: ReturnType<Crypto["randomUUID"]> } | null>(null);
  const send = async () => {
    const body = text.trim();
    if ((!body && !att.ids.length) || busy || closed || wtGone || !canSend || att.uploading) return;
    if (att.failed) return void showToast("A file did not upload", "Retry it or remove it, then send.", { kind: "alert" });
    const key = JSON.stringify([t.id, body, att.ids, actionLabel, caps.data?.generation]);
    const commandId = retry.current?.key === key ? retry.current.id : crypto.randomUUID?.();
    setBusy(true);
    try {
      // A side question, /model hook, and ! command never wait for the agent: none starts a turn in this thread.
      const side = /^\/side\s+\S/.test(body) && !att.ids.length;
      const modelMatch = !att.ids.length ? body.match(/^\/model(?:\s+(.*))?$/i) : null;
      const bang = body.startsWith("!") && !att.ids.length;
      if (modelMatch) {
        const nextModel = (modelMatch[1] || "").trim();
        if (!nextModel) {
          const sample = modelChoices.slice(0, 4).map((m) => m.id).join(", ");
          showToast("Current model", `${currentModel || "Default"}. Usage: /model <name>${sample ? ` (${sample})` : ""}`);
          setText(clearSent(body));
          return;
        }
        await setThreadModel(t.id, nextModel);
        setText(clearSent(body));
        showToast("Model switched", nextModel);
        return;
      }
      if (side) {
        await sendMessage(t.id, body, undefined, caps.data?.generation, commandId);
        retry.current = null;
        setText(clearSent(body));
        showToast("Side question sent", `A read-only ${agentName(t.agent)} answers it. This thread keeps working.`);
        return;
      }
      if (queueing && !bang) {
        await queueApi.add(t.id, body, { attachments: att.ids, generation: caps.data?.generation, commandId });
        retry.current = null;
        setText(clearSent(body));
        att.clear();
        return;
      }
      await sendMessage(t.id, body, att.ids, caps.data?.generation, commandId);
      retry.current = null;
      sent.add(body, false);
      setText(clearSent(body));
      att.clear();
      pinned.current = true;
    } catch (e) {
      if (spendBlockOf(e)) return;
      if (commandId && (!(e instanceof ApiError) || !e.status || e.status >= 500)) retry.current = { key, id: commandId };
      if (e instanceof ApiError && e.status === 409 && (e.body as { error?: string } | undefined)?.error === "live") setLiveRefused(true);
      else if (e instanceof ApiError && e.status === 409) showToast("Action blocked", e.message, { kind: "alert" });
      else showToast("Send failed", (e as Error).message, { kind: "alert" });
    } finally {
      void queueApi.load(t.id);
      setBusy(false);
    }
  };
  const stop = async (cascade?: boolean) => {
    try {
      await interruptThread(t.id, cascade);
    } catch (e) {
      showToast("Stop failed", (e as Error).message, { kind: "alert" });
    }
  };
  const [confirmClose, setConfirmClose] = useState(false);
  const [reviewing, setReviewing] = useState(false);
  useEffect(() => setReviewing(false), [t.id]);
  const nav = useNavigate();
  const [degradedBusy, setDegradedBusy] = useState(false);
  const handleDegradedAction = (action: string) => {
    if (action === "retry") {
      const usable = (p?: string) => !!p?.trim() && !p.trim().startsWith("!") && !p.trim().startsWith("/side ") && !/^\/model(?:\s+|$)/i.test(p.trim());
      const last =
        [...detail.runs].sort((a, b) => b.index - a.index).find((r) => usable(r.prompt))?.prompt ||
        [...detail.items].reverse().find((i) => i.kind === "user" && usable(i.text))?.text ||
        "";
      if (!last) {
        showToast("Send a message to retry this thread");
        caps.reload();
        return;
      }
      setDegradedBusy(true);
      void sendMessage(t.id, last)
        .catch((e) => showToast("Retry failed", (e as Error).message, { kind: "alert" }))
        .finally(() => setDegradedBusy(false));
      return;
    }
    if (action === "enable-ax" || action === "open-accessibility") {
      if (requestMacAccessibility()) {
        showToast("Accessibility prompt opened", "Enable agent-monitor.app in System Settings, then return here.");
        caps.reload();
      } else {
        showToast("Grant Accessibility on your Mac", "Open System Settings -> Privacy & Security -> Accessibility and enable agent-monitor.app.");
        nav("/settings");
      }
      return;
    }
    if (action === "open-settings" || action === "open-desk" || action === "open-app") {
      if (action === "open-desk") showToast("Open agent-monitor.app on your Mac so desktop bridges stay online.");
      nav("/settings");
      return;
    }
    if (action === "continue") {
      setHandoff("continue");
      return;
    }
    caps.reload();
  };
  const pane = useContext(PaneCtx);
  const canReview = !closed && !noGit && t.review?.state !== "running";
  const baseCommands: PickCommand[] = [
    ...(canReview ? [{ key: "review", label: "Review the changes", run: () => setReviewing(true) }] : []),
    ...(noGit ? [] : [{ key: "diff", label: "Show the thread diff", run: () => dnav.open({ from: "base", to: "worktree", label: "Thread" }) }]),
    ...(running || bashRun ? [{ key: "stop", label: bashRun ? "Stop the running ! command" : "Stop the running turn", run: () => void stop() }] : []),
    { key: "terminal", label: termOpen ? "Hide the terminal" : "Open a terminal here", run: toggleTerm },
    { key: "side", label: "Ask a side question (the agent keeps working)", run: () => setText("/side ") },
    { key: "rename", label: "Rename this thread", run: () => startRename(pane) },
    { key: t.pinned ? "unpin" : "pin", label: t.pinned ? "Unpin this thread" : "Pin this thread", run: () => void pinThread(t.id, !t.pinned).catch((e: Error) => showToast("Pin failed", e.message, { kind: "alert" })) },
    { key: t.group === "settled" ? "unsettle" : "settle", label: t.group === "settled" ? "Move back to the active list" : "Settle this thread", run: () => void settleThread(t.id, t.group !== "settled").catch((e: Error) => showToast("Settle failed", e.message, { kind: "alert" })) },
    ...(closed ? [] : [{ key: "close", label: "Close this thread", run: () => setConfirmClose(true) }]),
    { key: "new", label: "Start a new thread", run: () => nav("/w/new") },
    { key: "template", label: "Templates", run: () => nav("/settings/automations") },
  ];
  const baseKeys = new Set(baseCommands.map((c) => c.key));
  const commands: PickCommand[] = [
    ...baseCommands,
    ...agentCommands(t.agent)
      .filter(([k]) => !baseKeys.has(k))
      .map(([key, label]) => ({ key, label, run: () => setText(`/${key} `) })),
  ];
  const openDesc = desc.filter((d) => d.status !== "closed");
  const close = async () => {
    setConfirmClose(false);
    try {
      await closeThread(t.id);
    } catch (e) {
      showToast("Close failed", (e as Error).message, { kind: "alert" });
    }
  };
  const linked = useMemo<LinkedEntry[]>(() => {
    const dot = (c: OThread) => ({ need: "need", run: "run wpulse", done: "done", err: "err", closed: "" })[kidState(c, needIds)];
    const out: LinkedEntry[] = [];
    if (parent) out.push({ key: "p:" + parent.id, group: "Parent", label: "parent", title: parent.title, sub: agentLabel(parent.agent), dot: dot(parent), href: `/w/${encodeURIComponent(parent.id)}` });
    for (const c of desc) out.push({ key: "c:" + c.id, group: "Subagents", label: "subagent", title: c.title, sub: `${agentLabel(c.agent)} · ${c.status}`, dot: dot(c), href: `/w/${encodeURIComponent(c.id)}` });
    if (ho.sid && (ho.terminal || pastBlocks.length > 0)) out.push({ key: "s:" + ho.sid, group: "Threads", label: "terminal session", title: "The terminal session of this thread", sub: termLive ? "live" : "ended", href: termTo });
    return out;
  }, [parent, desc, needIds, ho.sid, ho.terminal, pastBlocks.length, termLive, termTo]);
  const block = orch.blocked.get(t.id);
  const label = drivenLabel(t, ownAsks.length, kidAsks.length ? "need" : waitingOn.length ? "working" : null);
  const stCls = asks.length || t.status === "waiting" ? "need" : running || waitingOn.length ? "run" : t.status === "error" ? "err" : "ok";
  const usedCards = new Set<string>();
  const cardFor = (key: string) => {
    const list = cards.get(key);
    if (!list) return null;
    usedCards.add(key);
    return <SubagentCard list={list} kids={kids} needIds={needIds} now={now} />;
  };
  // The review card sits after the run that holds the review item, else at the end of the feed.
  const reviewRun = t.review ? [...detail.items].reverse().find(isReviewItem)?.runId : undefined;
  const reviewInBlock = !!reviewRun && blocks.some((b) => b.run?.id === reviewRun);
  const reviewCard = t.review ? <ReviewCard t={t} now={now} onDiff={noGit ? undefined : dnav.open} onAgain={canReview ? () => setReviewing(true) : undefined} /> : null;

  const fillBox = (raw: string, lang: string) => {
    setText((cur: string) => insertFor(raw, lang, false, cur));
    if (!document.querySelector(".hg-drawer")) requestAnimationFrame(() => document.querySelector<HTMLTextAreaElement>(".wchat textarea")?.focus());
  };
  const modelPill: ControlPillSpec = {
    supported: caps.data ? caps.data.controls.model.supported : modelChoices.length > 0 || !!currentModel,
    editable: !closed && (caps.data ? caps.data.controls.model.editable : modelChoices.length > 0),
    current: currentModel,
    options: [
      ...(!currentModel ? [{ value: "", label: "Default" }] : []),
      ...modelChoices.map((m) => ({ value: m.id, label: m.name || m.id })),
    ],
  };
  const modePill: ControlPillSpec = {
    supported: caps.data ? caps.data.controls.mode.supported : modeChoices.length > 0,
    editable: !closed && (caps.data ? caps.data.controls.mode.editable : modeChoices.length > 0),
    current: currentMode,
    options: modeChoices.map((m) => ({ value: m.id, label: m.label })),
  };
  const effortPill: ControlPillSpec = {
    supported: effortCtrl ? effortCtrl.supported : effortOptions.length > 0,
    editable: !closed && (effortCtrl ? effortCtrl.editable : effortOptions.length > 0),
    current: currentEffort,
    options: effortOptions.map((e) => ({ value: e, label: e.charAt(0).toUpperCase() + e.slice(1) })),
  };
  const openDiffFor = (file?: string) => dnav.open({ from: "base", to: "worktree", label: "Thread", file });
  const [trayCollapsed, setTrayCollapsed] = useState(false);
  useRegisterDiffHandler(pane === "main" && !noGit ? () => openDiffFor() : null);
  const subCtxRef = useRef({ agent: t.agent, lv, v, orch, nav });
  subCtxRef.current = { agent: t.agent, lv, v, orch, nav };
  const openSubagent = useCallback((targetId: string) => {
    const cur = subCtxRef.current;
    return openSubagentLink(targetId, {
      preferredAgent: cur.agent,
      sessions: cur.lv.sessions,
      threads: cur.v.threads,
      threadOf: cur.v.threadOf,
      orchThreads: cur.orch.threads,
      navigate: (p) => cur.nav(p),
    });
  }, []);
  const showTabs = pane === "main" && !!tabs && !!onCloseTab;
  const repoLabel = t.repo || shortCwd(t.cwd);
  return (
    <FillCtx.Provider value={fillBox}>
    <DiffOpenCtx.Provider value={noGit ? null : openDiffFor}>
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
        {showTabs ? (
          <ThreadTabs tabs={tabs} activeId={t.id} activeNode={<EditTitle title={t.title} save={(v) => renameThread(t.id, v)} />} onClose={onCloseTab} />
        ) : (
          <div className="wcrumb">
            <EditTitle title={t.title} save={(v) => renameThread(t.id, v)} />
            {parent && (
              <Link className="rp wparent trunc hidephone" to={`/w/${encodeURIComponent(parent.id)}`} title={`Subagent of ${parent.title}`}>
                ↳ {parent.title}
              </Link>
            )}
          </div>
        )}
        {stCls !== "ok" || closed ? <span className={`wstat ${closed ? "mute" : stCls}`}>{label}</span> : null}
        <LinkedChip list={linked} page={`/w/${encodeURIComponent(t.id)}/linked`} />
        <CostBadge cost={detail.runs.reduce((n, r) => n + (r.usage?.costUsd || 0), 0)} />
        {!showTabs && <span className="sp" />}
        <div className="wbar-a">
          <ReaderBarControls feedRef={feed} />
          {!noGit && (
            <button
              type="button"
              className="hg-bar-pill"
              title="Open diff review drawer"
              onClick={() => openDiffFor()}
            >
              <span>Diff</span>
              {(gitTotals.add > 0 || gitTotals.del > 0) && (
                <>
                  {gitTotals.add > 0 && <span className="hg-bar-add">+{gitTotals.add}</span>}
                  {gitTotals.del > 0 && <span className="hg-bar-del">-{gitTotals.del}</span>}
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
            <NarrowBarItems status={stCls !== "ok" || closed ? { cls: closed ? "mute" : stCls, l: label } : null} onSide={onSide} />
            {nativeSid(t) && (
              <button role="menuitem" onClick={() => shell.openPalette({ thread: nativeSid(t), label: t.title, scope: undefined })}>
                Find in thread
              </button>
            )}
            <button role="menuitem" className="wmenu-narrow" disabled={noGit} onClick={() => openDiffFor()}>
              Diff
            </button>
            {onSplit && (
              <button role="menuitem" onClick={onSplit}>
                {isSplit ? "Close split view" : "Split view"}
                <kbd className="wkbd hidephone">{SPLIT_SHORT}</kbd>
              </button>
            )}
            <button role="menuitem" onClick={() => setHandoff("continue")}>
              Continue in...
            </button>
            {canFork && (
              <button role="menuitem" onClick={() => setHandoff("fork")}>
                Fork thread...
              </button>
            )}
            {t.agent === "claude" && (
              <button
                role="menuitem"
                onClick={() =>
                  void launchClaudeDesktopDeeplink({ sessionId: findSid || t.nativeId, folder: t.cwd, needsInput: asks.length > 0 }).catch((e) =>
                    showToast("Deep link failed", (e as Error).message, { kind: "alert" }),
                  )
                }
              >
                Open in Claude Desktop
              </button>
            )}
            {hasWave5Controls && (
              <button role="menuitem" onClick={() => setWave5Open(true)}>
                {t.agent === "claude"
                  ? "Claude Native (Cowork / Daemon)..."
                  : t.agent === "codex"
                    ? "Codex Native (Hooks / Wake / Bridge)..."
                    : t.agent === "cursor" || t.agent === "cursor-agent"
                      ? "Cursor Daemon & ACP..."
                      : t.agent === "opencode"
                        ? "OpenCode (Todos / Diff / VCS)..."
                        : "Pi Session Controls..."}
              </button>
            )}
            <button role="menuitem" onClick={toggleTerm}>
              {termOpen ? "Hide terminal" : "Terminal"}
              <kbd className="wkbd hidephone">ctrl+`</kbd>
            </button>
            <FoldItem />
            <button role="menuitem" onClick={sel.start} disabled={!allBlocks.length}>
              Select prompts to export
            </button>
            {local && (
              <>
                <button role="menuitem" onClick={() => openIn(t.id, "terminal")}>
                  Open a terminal here
                </button>
                <button role="menuitem" onClick={() => openIn(t.id, "editor")}>
                  Open in editor
                </button>
              </>
            )}
            {canReview && (
              <button role="menuitem" onClick={() => setReviewing(true)}>
                Review…
                <kbd className="wkbd hidephone">/review</kbd>
              </button>
            )}
            {!closed && (
              <button role="menuitem" onClick={() => setConfirmClose(true)}>
                Close thread
              </button>
            )}
          </BarMenu>
          {pane === "main" ? <UtilityRailToggle /> : onSide && <DetailsBtn onSide={onSide} />}
        </div>
      </div>
      {linkedPage ? (
        <LinkedPage list={linked} back={`/w/${encodeURIComponent(t.id)}`} />
      ) : (
      <>
      {reviewing && canReview && <ReviewStart t={t} onDone={() => setReviewing(false)} />}
      {confirmClose && !closed && (
        <div className="wconfirm" role="group" aria-label="Confirm close">
          <span>
            {openDesc.length
              ? `Close this thread and its ${openDesc.length} ${openDesc.length === 1 ? "subagent" : "subagents"}? Their processes stop too. Worktrees and branches stay.`
              : `Close this thread? The ${agentName(t.agent)} process stops.`}
          </span>
          <button className="btn sm deny" onClick={close}>
            {openDesc.length ? `Close all ${openDesc.length + 1}` : "Close thread"}
          </button>
          <button className="btn sm ghost" onClick={() => setConfirmClose(false)}>
            Cancel
          </button>
        </div>
      )}
      <SelectCtx.Provider value={sel}>
      <HitCtx.Provider value={hlId}>
      <ChatAgentCtx.Provider value={t.agent}>
      <ThreadFindBar feedRef={feed} threadKey={t.id} active={pane === "main"} />
      <div className="cn-feed-stage">
      <MessageJumpRail feedRef={feed} threadKey={t.id} />
      <div
        className={`wfeed ${sel.on ? "wselecting" : ""}`}
        ref={feed}
        data-scroll-at-top="true"
      >
        {parent && (
          <div className="wsubof">
            <span className="muted">↳ Subagent of</span>
            <Link to={`/w/${encodeURIComponent(parent.id)}`} className="trunc">
              {parent.title}
            </Link>
            <span className="muted nowrap">· {WORKSPACE_LABEL[workspaceOf(t)]}</span>
          </div>
        )}
        {past.loadEarlier && (
          <button className="wearlier" disabled={past.earlierBusy} onClick={() => (keepPlace(), past.loadEarlier?.())}>
            {past.earlierBusy ? "Loading earlier turns…" : "Show earlier turns"}
          </button>
        )}
        {pastBlocks.length > 0 && (
          <div className="wpast" aria-label="Earlier conversation of this session">
            {pastBlocks.map((b) => (
              <RunBlock key={"past:" + b.key} run={b.run} items={b.items} now={now} />
            ))}
          </div>
        )}
        {ho.sid && (pastBlocks.length > 0 || past.loadEarlier) && <div className="wcontinued"><span>Continued in agent-monitor</span></div>}
        {blocks.length === 0 &&
          (t.status === "starting" || detail.runs.some((r) => r.status === "running") ? (
            <div className="state">Starting {agentName(t.agent)}…</div>
          ) : ho.terminal ? null : (
            <div className="state">{ho.sid ? "Send a message to continue this session." : "Send a message to start."}</div>
          ))}
        {viewBlocks.map((b, bi) => {
          const card = b.run ? cardFor(b.run.id) : null;
          const rev = reviewInBlock && b.run?.id === reviewRun ? reviewCard : null;
          return (
          <Fragment key={b.key}>
          {b.key === newMark.mark && bi > 0 && <NewLine since={sinceText(detail.items, newMark.mark)} />}
          <RunBlock boxed run={b.run} items={b.items} now={now} after={card || rev ? <>{card}{rev}</> : undefined} diff={b.diff} onDiff={dnav.open} />
          </Fragment>
          );
        })}
        <PendingBubbles list={sent.list} drop={sent.drop} />
        {t.error && t.status === "error" && !running && (
          <div
            data-turn-id="err:thread"
            data-turn-role="error"
            data-turn-status="err"
            data-turn-speaker={agentName(t.agent)}
            data-turn-prompt="Thread error"
            data-turn-reply={stripMarkdownSnippet(t.error, 180)}
            data-turn-time={clockOf(t.updatedAt)}
          >
            <ErrorCard t={t} runs={detail.runs} items={detail.items} />
          </div>
        )}
        {[...cards.keys()].filter((k) => !usedCards.has(k)).map((k) => (
          <SubagentCard key={k} list={cards.get(k)!} kids={kids} needIds={needIds} now={now} />
        ))}
        {!reviewInBlock && reviewCard}
        <AskAnnouncer asks={asks} />
        {asks.map((a) => {
          const promptText = stripMarkdownSnippet(a.verb || "Approval required", 120) || "Approval required";
          const replyText = stripMarkdownSnippet(a.body || "", 180);
          return (
            <div
              key={a.approvalId}
              data-turn-id={`ask:${a.approvalId}`}
              data-turn-role="approval"
              data-turn-status="need"
              data-turn-speaker={agentName(a.agent || t.agent)}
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
      </div>
      <ScrollJump
        el={feed}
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
      <SelectBar sel={sel} blocks={allBlocks} title={t.title} />
      <div className="wdock">
      <QueueList
        ref={qref}
        threadId={t.id}
        q={q}
        sendLabel={running && canSteer ? "Steer now" : "Send now"}
        steer={running && canSteer}
        pausedNote={q.paused === "terminal" && q.items.length ? "Paused: a terminal uses this session. Queued messages wait until you send one now." : undefined}
        onEdit={(body) => setText((cur) => (cur.trim() ? `${cur}\n${body}` : body))}
      />
      <DegradedBanner degraded={caps.data?.degraded} onAction={handleDegradedAction} busy={degradedBusy} />
      {waitingOn.length > 0 && !closed && (
        <div className="cn-subtray" role="region" aria-label="Running subagents">
          <div className="cn-subtray-card">
            <div className="cn-subtray-h" role="status" aria-live="polite">
              <span className="cn-subtray-cnt">
                {waitingOn.length === 1 ? "1 Agent" : `${waitingOn.length} Agents`}
              </span>
              <button type="button" className="cn-subtray-stop" onClick={() => void stop(true)} title="Stop this thread and waiting subagents">
                Stop All
              </button>
              <span className="sp" />
              <button
                type="button"
                className="cn-subtray-min"
                onClick={() => setTrayCollapsed((v) => !v)}
                aria-expanded={!trayCollapsed}
                aria-label={trayCollapsed ? "Expand subagents" : "Collapse subagents"}
              >
                {trayCollapsed ? "+" : "−"}
              </button>
            </div>
            {!trayCollapsed && (
              <div className="cn-subtray-body">
                {waitingOn.map((c) => (
                  <Link key={c.id} className="wrkids-r" to={`/w/${encodeURIComponent(c.id)}`} title={c.title}>
                    <span className="wic run wpulse" aria-hidden>●</span>
                    <span className="wrkids-t">{agentLabel(c.agent)}</span>
                    <span className="trunc">{c.title}</span>
                  </Link>
                ))}
              </div>
            )}
          </div>
          <button type="button" className="cn-work-pill" onClick={() => setTrayCollapsed((v) => !v)} aria-expanded={!trayCollapsed}>
            <span className="wic run wpulse" aria-hidden>●</span>
            <span>Working {waitingOn.length}</span>
          </button>
        </div>
      )}
      <details className="w-review-draft" key={asks[0]?.approvalId || "draft"} open={!asks.length || !window.matchMedia("(max-width: 760px)").matches}>
        <summary>{text ? "Show draft" : "Show composer"}</summary>
      <Delivery cap={caps.data} connected={lv.connected} q={q} target={[agentLabel(t.agent), t.branch, t.title].filter(Boolean).join(" · ")} refresh={() => void queueApi.load(t.id)} />
      <Composer
        value={text}
        onChange={setText}
        onSubmit={send}
        onEmptyUp={() => qref.current?.selectNewest() ?? false}
        disabled={closed || wtGone}
        autoFocus={!closed && !wtGone && canSend && detail.runs.length === 0 && !ho.terminal}
        placeholder={closed ? "This thread is closed." : wtGone ? `The worktree was removed. The branch ${t.worktree?.branch || ""} stays.` : !canSend ? "This thread cannot accept messages right now." : queueing ? (narrowScreen() ? "Queue a message. /side asks now" : "Queue a message. /side asks now, ! runs a command") : running && canSteer ? "Steer the current turn. /side asks separately" : `Ask a follow-up. @ files${t.agent === "claude" || t.agent === "codex" || t.agent === "cursor" || t.agent === "opencode" || t.agent === "pi" ? ", $ skills" : ""}, / commands`}
        cwd={t.worktree && !t.worktree.removed ? t.worktree.path : t.cwd}
        agent={t.agent}
        files
        skills={t.agent === "claude" || t.agent === "codex" || t.agent === "cursor" || t.agent === "opencode" || t.agent === "pi"}
        commands={commands}
        bash
        attach={att}
        top={
          <>
            {block && !closed && <SpendBlocked id={t.id} b={block} />}
            {(ho.terminal || liveRefused) && !closed && (
              <div className="wmoved" role="status">
                <span>{termLive ? "The terminal is using this session. Messages here wait until it ends." : "Continued in a terminal. Newer turns are in the terminal session."}</span>
                <Link className="btn sm pri" to={termTo}>
                  Open the terminal session
                </Link>
              </div>
            )}
            {wtGone && !closed && <ParentCheckout t={t} />}
          </>
        }
        footer={
          <>
            <span className="cn-foot-loc trunc" title={t.cwd}>
              This Mac{repoLabel ? ` · ${repoLabel}` : ""}
            </span>
            <TransportPill
              agent={t.agent}
              caps={caps.data}
              driven
              onOpenControls={hasWave5Controls ? () => setWave5Open(true) : undefined}
            />
            <ResumeChip tool={t.agent} sessionId={t.nativeId} cwd={t.worktree && !t.worktree.removed ? t.worktree.path : t.cwd} profile={t.profile} />
            <span className="sp" />
            {workingNow && !closed && (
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
            agent={t.agent}
            agentLabel={agentLabel(t.agent)}
            model={modelPill}
            mode={modePill}
            effort={effortPill}
            disabled={pickBusy || closed}
            onModel={(v) => void pickModel(v)}
            onMode={(v) => void pickMode(v)}
            onEffort={(v) => void pickEffort(v)}
          />
          <AcpConfigPills
            threadId={t.id}
            options={caps.data?.wave5?.modelConfig}
            disabled={pickBusy || closed}
            onUpdated={caps.reload}
          />
          <span className="sp" />
          {(running || bashRun || t.status === "waiting") && (canStop || bashRun) && (
            <button className="btn sm" onClick={() => stop(t.status === "waiting")} title={bashRun ? "Stop the running ! command" : t.status === "waiting" ? "Stop this thread and waiting subagents" : "Interrupt the running turn"}>
              ■ Stop
            </button>
          )}
          <button
            className="wsend"
            onClick={send}
            disabled={busy || closed || wtGone || !canSend || !!block || att.uploading || (!text.trim() && !att.ids.length)}
            aria-label={actionLabel}
            title={att.uploading ? "Wait for the files to upload" : queueing ? (canSteer ? "Queue (⌘↵). Select it and press ctrl+s to steer now" : "Queue (⌘↵). Select it and press ctrl+s to send now") : running && canSteer ? "Steer now (⌘↵)" : "Send (⌘↵)"}
          >
            {actionLabel}
          </button>
      </Composer>
      </details>
      </div>
      </>
      )}
      <TermDock target={drivenTerm(t.id, t.cwd)} />
      {dnav.cur && <DiffDrawer threadId={t.id} nav={dnav.cur} onClose={dnav.close} onFile={dnav.setFile} detail={detail} git={git} />}
      <HandoffModal
        open={handoff !== null}
        mode={handoff || "continue"}
        onClose={() => setHandoff(null)}
        threadId={t.id}
        cwd={caps.data?.cwd || (t.worktree && !t.worktree.removed ? t.worktree.path : t.cwd)}
        cwdExists={caps.data?.cwdExists}
        cwdFallback={caps.data?.cwdFallback}
        currentAgent={t.agent}
        canContinueIn={caps.data?.canContinueIn}
      />
      <Wave5Drawer
        open={wave5Open}
        onClose={() => setWave5Open(false)}
        agent={t.agent}
        threadId={t.id}
        sessionId={findSid || t.nativeId || ""}
        cwd={t.worktree && !t.worktree.removed ? t.worktree.path : t.cwd}
        driven
        needsInput={asks.length > 0}
        caps={caps.data}
        onReloadCaps={caps.reload}
      />
    </section>
    </SubagentOpenCtx.Provider>
    </DiffOpenCtx.Provider>
    </FillCtx.Provider>
  );
}

function SpendBlocked({ id, b }: { id: string; b: SpendBlock }) {
  const [busy, setBusy] = useState(false);
  const day = b.scope === "day";
  const go = async () => {
    setBusy(true);
    try {
      await allowOnce(id);
      showToast("One more turn allowed", "Send your message now. The limit applies again after this turn.");
    } catch (e) {
      showToast("Could not allow the turn", (e as Error).message, { kind: "alert" });
    }
    setBusy(false);
  };
  return (
    <div className="wblock" role="alert">
      <div className="x">
        <b>{day ? "Today's spend limit is reached" : "This thread reached its spend limit"}</b>
        <span>
          {usd(b.spent)} of {usd(b.limit)} spent. agent-monitor stopped the turn and holds new ones.
        </span>
      </div>
      <div className="a">
        <button className="btn sm pri" disabled={busy} onClick={go}>
          {busy ? "Allowing…" : "Allow this thread once more"}
        </button>
        <Link className="btn sm ghost" to="/settings/limits">
          Change limits
        </Link>
      </div>
    </div>
  );
}

function ParentCheckout({ t }: { t: OThread }) {
  const [busy, setBusy] = useState(false);
  const go = async () => {
    setBusy(true);
    try {
      await continueInParent(t.id);
    } catch (e) {
      showToast("Could not move the thread", (e as Error).message, { kind: "alert" });
    }
    setBusy(false);
  };
  return (
    <div className="wmoved">
      <span>
        The worktree is gone. The branch <code>{t.worktree?.branch}</code> stays. Continue in <code>{shortCwd(t.worktree?.origin || t.cwd)}</code> to keep talking to this agent there.
      </span>
      <button className="btn sm pri" disabled={busy} onClick={go}>
        {busy ? "Moving…" : "Continue in the parent checkout"}
      </button>
    </div>
  );
}

/** A quiet ⋯ menu for the less used thread actions. */
export function BarMenu({ children }: { children: React.ReactNode }) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const off = (e: MouseEvent) => !ref.current?.contains(e.target as Node) && setOpen(false);
    const key = (e: KeyboardEvent) => e.key === "Escape" && setOpen(false);
    window.addEventListener("mousedown", off);
    window.addEventListener("keydown", key);
    return () => {
      window.removeEventListener("mousedown", off);
      window.removeEventListener("keydown", key);
    };
  }, [open]);
  return (
    <div className="wopen" ref={ref}>
      <button className="btn sm ghost" aria-haspopup="menu" aria-expanded={open} aria-label="More actions" onClick={() => setOpen(!open)}>
        ⋯
      </button>
      {open && (
        <div className="wopen-m" role="menu" onClick={() => setOpen(false)}>
          {children}
        </div>
      )}
    </div>
  );
}

/** Menu items that stand in for the header's status label, Details and + on narrow screens. */
export function NarrowBarItems({ status, onSide }: { status?: { cls: string; l: string } | null; onSide?: () => void }) {
  const nav = useNavigate();
  return (
    <>
      {status && (
        <div className={`wmenu-narrow wmenu-st wstat ${status.cls}`} role="presentation">
          {status.l}
        </div>
      )}
      {onSide && (
        <button role="menuitem" className="wmenu-narrow" onClick={onSide}>
          Details
        </button>
      )}
      <button role="menuitem" className="wmenu-narrow" onClick={() => nav("/w/new")}>
        New thread
      </button>
    </>
  );
}

export function NotFoundChat({ status, onBack, onRetry, error }: { status: string; onBack?: () => void; onRetry?: () => void; error?: string }) {
  return (
    <section className="wchat">
      {onBack && (
        <div className="wbar">
          <button className="btn sm ghost wback" onClick={onBack} aria-label="Back to threads">
            ‹
          </button>
        </div>
      )}
      <div className="wfeed">
        {status === "loading" ? (
          <div className="skel">
            <i style={{ width: "60%" }} />
            <i style={{ width: "85%" }} />
            <i style={{ width: "40%" }} />
          </div>
        ) : status === "missing" ? (
          <div className="state">
            <b>Orchestrator API not available on this daemon</b>
            <div>This build of agent-monitor does not serve /api/orch yet. Watched threads still work.</div>
          </div>
        ) : status === "error" ? (
          <div className="state err">
            <b>Could not load thread</b>
            {error && <div>{error}</div>}
            {onRetry && (
              <button type="button" className="btn" onClick={onRetry}>
                Retry
              </button>
            )}
            <Link to="/w">Back to the Workspace</Link>
          </div>
        ) : (
          <div className="state">
            <b>Thread not found</b>
            <Link to="/w">Back to the Workspace</Link>
          </div>
        )}
      </div>
    </section>
  );
}

/** The error that ended the thread, at the end of the chat where the reader is, with a retry of the last prompt. */
function ErrorCard({ t, runs, items }: { t: OThread; runs: ORun[]; items: OItem[] }) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const usable = (p?: string) => !!p?.trim() && !p.trim().startsWith("!") && !p.trim().startsWith("/side ");
  const last =
    [...runs].sort((a, b) => b.index - a.index).find((r) => usable(r.prompt))?.prompt ||
    [...items].reverse().find((i) => i.kind === "user" && usable(i.text))?.text ||
    "";
  const lines = t.error!.split("\n");
  const long = lines.length > 6;
  const retry = async () => {
    setBusy(true);
    try {
      await sendMessage(t.id, last);
    } catch (e) {
      showToast("Retry failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="werrcard" role="alert">
      <div className="werrcard-h">
        <span className="werrcard-t">{agentName(t.agent)} stopped with an error</span>
        <button className="btn sm ghost" onClick={() => void copyWithToast(t.error!).then((ok) => ok && showToast("Error copied"))}>
          Copy error
        </button>
      </div>
      <pre className="werrcard-m">{open || !long ? t.error : lines.slice(0, 6).join("\n")}</pre>
      {long && (
        <button className="btn sm ghost" onClick={() => setOpen(!open)}>
          {open ? "Show less" : `Show all ${lines.length} lines`}
        </button>
      )}
      <div className="werrcard-a">
        {last && (
          <button className="btn sm pri" disabled={busy} onClick={() => void retry()} title={last}>
            {busy ? "Sending…" : "Try again"}
          </button>
        )}
        <span className="muted">{last ? "Sends your last message again." : "Send a message to start the agent again."}</span>
      </div>
    </div>
  );
}

const narrowScreen = () => typeof window !== "undefined" && window.matchMedia("(max-width: 760px)").matches;
