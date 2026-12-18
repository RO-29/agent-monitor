// Workspace (/w, the home page): one thread list and one conversation view for driven and watched threads.
import { lazy, Suspense, useEffect, useMemo, useState } from "react";
import { useLocation, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useLive } from "../../../lib/ws";
import { useOrch, useOrchThread } from "../../api/orch";
import { typing } from "../../ctx";
import { overlayOpen } from "../../keys";
import { useV3 } from "../../live";
import { buildRows } from "../../model";
import { DrivenChat, NotFoundChat, useTick } from "./DrivenChat";
import { NewThread } from "./NewThread";
import { SetupCard } from "./SetupCard";
import { buildWRows, peerRows, treeOf, visualOrder } from "./rows";
import { parsePeerKey, useFleet } from "../../api/fleet";
import { rowFromSession } from "./handover";
import { p7, type ResolvedSession } from "../../api/p7";
import type { Row } from "../../model";
import { DrivenSide, WatchedSide } from "./Side";
import { latestSession, usePane, WatchedChat, watchedLiveness } from "./WatchedChat";
import { useWatchedFeed } from "./watched";
import { useSessionChildren } from "./children";
import { ThreadList } from "./ThreadList";
import { Boundary } from "../../components/Boundary";
import { PageFallback } from "../../components/PageFallback";
import { useTermHotkey } from "./TermDock";
import { hitFromParams } from "./hit";
import { EdgeBtns, ListShowBtn } from "./barToggles";
import { barForKey, drawer, isSplitKey, setHidden, toggleBar, useLayout, wide } from "../../layout";
import { showToast } from "../../../app/toast";
import "../../styles/workspace.css";
import "../../styles/sidebar.css";
import "../../styles/p7.css";
import { useNeedsYou, drivenNeedIds } from "../../api/needsYou";
import { ThreadTabs, useOpenTabs } from "./ThreadTabs";
import { ApprovalsSidePanel, RightUtilityRail, UtilityRailToggle } from "./RightUtilityRail";
import { onTitlebarDoubleClick, onTitlebarMouseDown } from "../../macDrag";

const SPLIT_MQ = "(min-width:1200px)";
function useSplitFits(): boolean {
  const [fits, setFits] = useState(() => window.matchMedia(SPLIT_MQ).matches);
  useEffect(() => {
    const mq = window.matchMedia(SPLIT_MQ);
    const on = () => setFits(mq.matches);
    mq.addEventListener("change", on);
    return () => mq.removeEventListener("change", on);
  }, []);
  return fits;
}

const SearchView = lazy(() => import("./SearchView").then((m) => ({ default: m.SearchView })));
const PeerChat = lazy(() => import("./PeerChat").then((m) => ({ default: m.PeerChat })));
const BesideChat = lazy(() => import("./Beside").then((m) => ({ default: m.BesideChat })));

export default function Workspace() {
  const { threadId } = useParams();
  const loc = useLocation();
  const nav = useNavigate();
  const isNew = loc.pathname === "/w/new";
  const isSearch = loc.pathname === "/w/search";
  const linkedPage = /^\/w\/[^/]+\/linked\/?$/.test(loc.pathname);
  const sel = isNew || isSearch ? undefined : threadId;
  const [sp] = useSearchParams();
  const hit = useMemo(() => (sel ? hitFromParams(sp) : null), [sp, sel]);
  const orch = useOrch();
  const v = useV3();
  const live = useLive();
  const ny = useNeedsYou();
  const watchedRows = useMemo(() => buildRows(v, live, ny), [v.version, live.version, ny.version]); // eslint-disable-line react-hooks/exhaustive-deps
  const needIds = useMemo(() => drivenNeedIds(ny.items, v.approvals.values()), [ny.version, v.approvals]); // eslint-disable-line react-hooks/exhaustive-deps
  // Snoozes expire on the client too, so recompute once a minute.
  const minute = useTick(true, 60_000);
  const fleet = useFleet();
  const peerSel = parsePeerKey(sel);
  // Threads on other machines join the same list; their ids start with "@".
  const rows = useMemo(
    () => [...buildWRows(orch, watchedRows, needIds, Date.now(), Infinity, live.sessions), ...peerRows(fleet.threads)].sort((a, b) => b.at - a.at),
    [orch, watchedRows, needIds, minute, fleet.at], // eslint-disable-line react-hooks/exhaustive-deps
  );
  const tree = useMemo(() => treeOf(rows), [rows]);
  const selRow = rows.find((r) => r.id === sel);
  const bareSession = sel && !peerSel && !selRow && !orch.threads.has(sel) ? live.sessions.get(sel) : undefined;
  const directWatched =
    peerSel ? undefined : selRow?.mode === "watched" ? selRow.watched : !orch.threads.has(sel || "") ? watchedRows.find((r) => r.id === sel) || (bareSession ? rowFromSession(bareSession) : undefined) : undefined;
  // Fallback resolve lets links to older or decayed subagent transcripts open instead of NotFound.
  const [resolved, setResolved] = useState<{ sel: string; data: ResolvedSession | null } | null>(null);
  const [resolvedTitles, setResolvedTitles] = useState<Record<string, string>>({});
  const needResolve = !!sel && !peerSel && !directWatched && !orch.threads.has(sel);
  useEffect(() => {
    if (!needResolve || !sel) return;
    let alive = true;
    void p7.resolveSession(sel).then(
      (r) => {
        if (!alive) return;
        const ok = r.resolved && r.id ? r : null;
        setResolved({ sel, data: ok });
        if (ok?.title) setResolvedTitles((prev) => (prev[sel] === ok.title ? prev : { ...prev, [sel]: ok.title! }));
      },
      () => {
        if (alive) setResolved({ sel, data: null });
      },
    );
    return () => {
      alive = false;
    };
  }, [needResolve, sel]);
  const resolvedRow = useMemo<Row | undefined>(() => {
    if (!needResolve || !sel || resolved?.sel !== sel || !resolved.data?.resolved) return undefined;
    const d = resolved.data;
    return {
      id: d.id,
      title: d.title || d.id,
      agent: d.agent,
      cwd: d.cwd || "",
      approvals: [],
      perms: [],
      needs: false,
      bucket: "older",
      lastAt: 0,
      sinceAt: 0,
    };
  }, [needResolve, sel, resolved]);
  const resolvingSel = needResolve && resolved?.sel !== sel;
  const watchedSel = directWatched || resolvedRow;
  const drivenId = sel && !watchedSel && !peerSel ? sel : undefined;
  const { detail, status } = useOrchThread(drivenId);
  const wl = watchedSel ? watchedLiveness(watchedSel, live.connected) : null;
  // Session tab of a watched thread: the one picked, else the hit's session, else the newest.
  const [tab, setTab] = useState("");
  useEffect(() => setTab(""), [sel, hit?.key]);
  const members = watchedSel?.thread?.sessions || [];
  const newest = watchedSel ? latestSession(watchedSel) : "";
  const wpane = usePane(newest, !!watchedSel && !!newest);
  const tabSid = (tab && members.includes(tab) && tab) || (hit?.session && members.includes(hit.session) && hit.session) || newest;
  const onNewest = tabSid === newest;
  const wfeed = useWatchedFeed(tabSid, watchedSel?.id || "", onNewest && !!wl?.running, onNewest && !!(wl?.owned || wl?.running || wpane.ok));
  const kids = useSessionChildren(watchedSel ? tabSid : "", onNewest && !!(wl?.running || wpane.ok));
  // Below 1200px the right panel is a drawer opened from the top bar.
  const [sideOpen, setSideOpen] = useState(false);
  useEffect(() => setSideOpen(false), [sel]);
  const closeSide = () => setSideOpen(false);
  const lay = useLayout();
  const [rightMode, setRightMode] = useState<"files" | "approvals">("files");
  const onSide = () => {
    setRightMode("files");
    toggleBar("right");
  };
  const { tabs, closeTab } = useOpenTabs(sel, rows, live.sessions, resolvedTitles);
  const hasThreadSide = !!(watchedSel || detail);
  useEffect(() => {
    drawer.open = () => {
      if (!hasThreadSide) setRightMode("approvals");
      setSideOpen((v) => !v);
    };
    return () => void (drawer.open = null);
  }, [hasThreadSide]);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const b = barForKey(e);
      if (!b || !wide()) return;
      e.preventDefault();
      toggleBar(b);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  useTermHotkey();

  // j/k move through the list.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.defaultPrevented || typing(e) || e.metaKey || e.ctrlKey || e.altKey || (e.key !== "j" && e.key !== "k")) return;
      if (!rows.length || overlayOpen()) return;
      const order = visualOrder(tree);
      const i = order.findIndex((r) => r.id === sel);
      const n = order[Math.max(0, Math.min(order.length - 1, i < 0 ? 0 : i + (e.key === "j" ? 1 : -1)))];
      if (n) nav(`/w/${encodeURIComponent(n.id)}`);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [rows, tree, sel, nav]);

  const liveLabel = orch.mock ? "sample data" : "";
  const notice =
    orch.status === "missing" ? (
      <div className="wmissing sm">
        <b>Orchestrator API not available on this daemon</b>
        <span>Watched threads still show. Driven threads need a newer daemon.</span>
      </div>
    ) : orch.status === "error" ? (
      <div className="wmissing sm err">
        <b>Orchestrator API error</b>
        <span>{orch.error}</span>
      </div>
    ) : !orch.connected && orch.status === "ok" ? (
      <div className="wmissing sm">
        <span>Reconnecting to the orchestrator stream…</span>
      </div>
    ) : null;

  const back = () => nav("/w");
  const besideId = sp.get("beside") || "";
  const fits = useSplitFits();
  const split = !!sel && !!besideId && besideId !== sel && fits;
  const closeBeside = () => nav(`/w/${encodeURIComponent(sel || "")}`);
  const swap = () => nav(`/w/${encodeURIComponent(besideId)}?beside=${encodeURIComponent(sel || "")}`);
  const toggleSplit = () => {
    if (!sel) return;
    if (split) {
      closeBeside();
      return;
    }
    if (!fits) {
      showToast("Split view needs a wider window");
      return;
    }
    const order = visualOrder(tree);
    const other = order.find((r) => r.id !== sel && !r.machine) || order.find((r) => r.id !== sel);
    if (!other) {
      showToast("Open or start a second thread to use split view");
      return;
    }
    nav(`/w/${encodeURIComponent(sel)}?beside=${encodeURIComponent(other.id)}`);
  };

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (!isSplitKey(e) || !sel) return;
      e.preventDefault();
      toggleSplit();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [sel, split, fits, tree, nav]); // eslint-disable-line react-hooks/exhaustive-deps
  const openRightMode = (mode: "files" | "approvals") => {
    if (!fits) {
      if (sideOpen && rightMode === mode) setSideOpen(false);
      else {
        setRightMode(mode);
        setSideOpen(true);
      }
      return;
    }
    if (!lay.right && rightMode === mode) {
      setHidden("right", true);
    } else {
      setRightMode(mode);
      setHidden("right", false);
    }
  };
  const closeRightPanel = () => {
    setSideOpen(false);
    if (fits) setHidden("right", true);
  };

  let main: React.ReactNode;
  let side: React.ReactNode = null;
  if (isNew) main = <NewThread onBack={back} />;
  else if (isSearch)
    main = (
      <Suspense fallback={<PageFallback />}>
        <SearchView onBack={back} />
      </Suspense>
    );
  else if (!sel)
    main = (
      <section className="wchat wempty">
        {(tabs.length > 0 || lay.left) && (
          <div className="wbar" onMouseDown={onTitlebarMouseDown} onDoubleClick={onTitlebarDoubleClick}>
            <ListShowBtn />
            <ThreadTabs tabs={tabs} activeId={undefined} onClose={closeTab} />
            <div className="wbar-a">
              <UtilityRailToggle />
            </div>
          </div>
        )}
        <div className="state">
          <b>Pick a thread, or start one</b>
          <div>Sessions you run in a terminal show here too.</div>
          <button className="btn" onClick={() => nav("/w/new")}>
            New thread
          </button>
          <SetupCard sessions={rows.length} />
        </div>
      </section>
    );
  else if (peerSel)
    main = selRow?.peer ? (
      <Suspense fallback={<PageFallback />}>
        <PeerChat key={selRow.id} row={selRow} onBack={back} />
      </Suspense>
    ) : (
      <NotFoundChat status={fleet.at ? (fleet.machines.some((m) => m.name === peerSel.machine && m.status === "online") ? "missing" : "error") : "loading"} onBack={back} />
    );
  else if (watchedSel) {
    main = <WatchedChat key={watchedSel.id} row={watchedSel} feed={wfeed} onBack={back} onSide={onSide} onSplit={fits ? toggleSplit : undefined} isSplit={split} tab={tabSid} onTab={setTab} hit={hit && (!hit.session || hit.session === tabSid || !members.includes(hit.session)) ? hit : null} kids={kids.data} linkedPage={linkedPage} openTabs={tabs} onCloseTab={closeTab} />;
    side = <WatchedSide key={"side:" + watchedSel.id} row={watchedSel} feed={wfeed.feed} onClose={closeRightPanel} sid={tabSid} kids={kids.data} kidsMissing={kids.missing} />;
  } else if (detail) {
    main = <DrivenChat key={detail.thread.id} detail={detail} onBack={back} onSide={onSide} onSplit={fits ? toggleSplit : undefined} isSplit={split} hit={hit} linkedPage={linkedPage} tabs={tabs} onCloseTab={closeTab} />;
    side = <DrivenSide key={"side:" + detail.thread.id} detail={detail} onClose={closeRightPanel} />;
  } else main = <NotFoundChat status={(v.threadsStatus === "loading" && status !== "missing") || resolvingSel ? "loading" : status} onBack={back} />;

  const activeRightPanel = rightMode === "approvals" ? <ApprovalsSidePanel onClose={closeRightPanel} /> : side;
  const panelVisible = !split && !!activeRightPanel && (fits ? !lay.right : sideOpen);
  const activeRepo = watchedSel?.thread?.repo || detail?.thread?.repo || selRow?.repo;
  const hasTerminal = !!(watchedSel?.cwd || detail?.thread?.cwd);

  return (
    <div className={`ws ${sel || isNew || isSearch ? "has-sel" : ""} ${split ? "split" : ""} ${sideOpen && activeRightPanel ? "side-open" : ""} ${lay.left ? "lay-l" : ""} ${lay.right ? "lay-r" : ""} ${lay.top ? "lay-t" : ""}`}>
      <ThreadList rows={rows} tree={tree} sel={sel} notice={notice} liveLabel={liveLabel} />
      <Boundary key={sel || (isNew ? "new" : isSearch ? "search" : "none")} what={isSearch ? "Search" : "This thread"} className="wchat">
        {main}
      </Boundary>
      {split ? (
        <Boundary key={"beside:" + besideId} what="The second thread" className="wchat">
          <Suspense fallback={<PageFallback />}>
            <BesideChat id={besideId} rows={rows} watchedRows={watchedRows} onClose={closeBeside} onSwap={swap} />
          </Suspense>
        </Boundary>
      ) : (
        <div className="cn-ws-right">
          {panelVisible && activeRightPanel}
          <RightUtilityRail
            repo={activeRepo}
            filesOpen={panelVisible && rightMode === "files"}
            hasFiles={!!side}
            approvalsOpen={panelVisible && rightMode === "approvals"}
            isSplit={split}
            canSplit={fits && !!sel}
            hasTerminal={hasTerminal}
            onFiles={() => openRightMode("files")}
            onApprovals={() => openRightMode("approvals")}
            onSplit={fits && sel ? toggleSplit : undefined}
          />
        </div>
      )}
      {!split && sideOpen && activeRightPanel && <div className="wside-scrim" onClick={closeSide} aria-hidden />}
      <EdgeBtns side={false} />
    </div>
  );
}
