// Slim collapsible Cursor-style right utility rail and docked Approvals panel.
import { lazy, Suspense, useEffect, useRef, useSyncExternalStore } from "react";
import { Link } from "react-router-dom";
import { toggleTerm, useTermOpen } from "./TermDock";
import { useNeedsYou } from "../../api/needsYou";
import { drawer } from "../../layout";

const ApprovalsView = lazy(() => import("../Approvals"));

const RAIL_KEY = "am-cn-rail-closed";

type DiffSlot = { fn: () => void };
let diffSlot: DiffSlot | null = null;
const diffSubs = new Set<() => void>();
const notifyDiff = () => diffSubs.forEach((f) => f());

export function useRegisterDiffHandler(handler: (() => void) | null) {
  const fnRef = useRef(handler);
  fnRef.current = handler;
  const active = !!handler;
  useEffect(() => {
    if (!active) return;
    const slot: DiffSlot = { fn: () => fnRef.current?.() };
    diffSlot = slot;
    notifyDiff();
    return () => {
      if (diffSlot === slot) {
        diffSlot = null;
        notifyDiff();
      }
    };
  }, [active]);
}

function useDiffHandler(): (() => void) | null {
  const slot = useSyncExternalStore(
    (f) => (diffSubs.add(f), () => diffSubs.delete(f)),
    () => diffSlot,
  );
  return slot ? slot.fn : null;
}

let railClosed = (() => {
  try {
    return localStorage.getItem(RAIL_KEY) === "1";
  } catch {
    return false;
  }
})();
const railSubs = new Set<() => void>();

export function toggleUtilityRail() {
  railClosed = !railClosed;
  try {
    localStorage.setItem(RAIL_KEY, railClosed ? "1" : "0");
  } catch {
    /* storage blocked */
  }
  railSubs.forEach((f) => f());
}

export function useUtilityRailOpen(): boolean {
  return !useSyncExternalStore(
    (f) => (railSubs.add(f), () => railSubs.delete(f)),
    () => railClosed,
  );
}



export function UtilityRailToggle() {
  const open = useUtilityRailOpen();
  const onClick = () => {
    if (!window.matchMedia("(min-width:1101px)").matches && drawer.open) {
      drawer.open();
      return;
    }
    toggleUtilityRail();
  };
  return (
    <button
      type="button"
      className={`cn-icon-btn${open ? " is-active" : ""}`}
      onClick={onClick}
      title={open ? "Hide utility rail" : "Show utility rail"}
      aria-label={open ? "Hide utility rail" : "Show utility rail"}
      aria-pressed={open}
    >
      <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="1.4" aria-hidden="true">
        <rect x="1.75" y="2.75" width="12.5" height="10.5" rx="2" />
        <path d="M10.5 3v10" />
      </svg>
    </button>
  );
}

export function RightUtilityRail({
  repo,
  filesOpen,
  hasFiles,
  approvalsOpen,
  isSplit,
  canSplit,
  hasTerminal,
  onFiles,
  onApprovals,
  onSplit,
}: {
  repo?: string;
  filesOpen: boolean;
  hasFiles: boolean;
  approvalsOpen: boolean;
  isSplit: boolean;
  canSplit: boolean;
  hasTerminal: boolean;
  onFiles: () => void;
  onApprovals: () => void;
  onSplit?: () => void;
}) {
  const railOpen = useUtilityRailOpen();
  const termOpen = useTermOpen();
  const openDiff = useDiffHandler();
  const ny = useNeedsYou();
  if (!railOpen) return null;

  return (
    <aside className="cn-rail" aria-label="Workspace utilities">
      <div className="cn-rail-head" title={repo ? `On ${repo}` : "Workspace"}>
        {repo ? `On ${repo}` : "Workspace"}
      </div>
      <div className="cn-rail-list">
        {hasFiles && (
          <button type="button" className={`cn-rail-item${filesOpen ? " is-active" : ""}`} onClick={onFiles} aria-pressed={filesOpen}>
            <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
              <path d="M3.5 2.5h5.2L12.5 6.3v7.2h-9z" strokeLinejoin="round" />
              <path d="M8.5 2.5v4h4" strokeLinejoin="round" />
            </svg>
            <span>Files</span>
          </button>
        )}
        <button type="button" className="cn-rail-item" disabled={!openDiff} onClick={() => openDiff?.()} title={openDiff ? "Open diff review drawer" : "No Git diff available for this thread"}>
          <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
            <path d="M8 3.2v9.6M3.2 8h9.6" strokeLinecap="round" />
          </svg>
          <span>Changes</span>
        </button>
        <button type="button" className={`cn-rail-item${approvalsOpen ? " is-active" : ""}`} onClick={onApprovals} aria-pressed={approvalsOpen}>
          <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
            <path d="M2.5 9.2 4.2 3.5h7.6l1.7 5.7v3.3h-11z" strokeLinejoin="round" />
            <path d="M2.5 9.2h3.1l.9 1.6h3l.9-1.6h3.1" strokeLinejoin="round" />
          </svg>
          <span>Approvals</span>
          {ny.count > 0 && <span className="cn-nav-badge">{ny.count > 99 ? "99+" : ny.count}</span>}
        </button>
        <button type="button" className={`cn-rail-item${termOpen && hasTerminal ? " is-active" : ""}`} disabled={!hasTerminal} onClick={toggleTerm} aria-pressed={termOpen && hasTerminal} title={hasTerminal ? "Toggle terminal (ctrl+`)" : "Select a thread with a folder to open terminal"}>
          <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
            <rect x="2" y="3" width="12" height="10" rx="1.8" />
            <path d="M4.8 6.4 6.8 8 4.8 9.6M8.2 9.8h3" strokeLinecap="round" strokeLinejoin="round" />
          </svg>
          <span>Terminal</span>
        </button>
        {canSplit && onSplit && (
          <button type="button" className={`cn-rail-item${isSplit ? " is-active" : ""}`} onClick={onSplit} aria-pressed={isSplit} title="Toggle split view (⇧⌘D)">
            <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
              <rect x="2" y="3" width="12" height="10" rx="1.8" />
              <path d="M8 3v10" />
            </svg>
            <span>Split</span>
          </button>
        )}
      </div>
    </aside>
  );
}

export function ApprovalsSidePanel({ onClose }: { onClose: () => void }) {
  const ny = useNeedsYou();
  return (
    <aside className="wside cn-appr-side" aria-label="Approvals">
      <div className="cn-appr-h">
        <b>Approvals{ny.count > 0 ? ` (${ny.count})` : ""}</b>
        <span className="sp" />
        <Link to="/needs" className="cn-appr-all">
          Full view →
        </Link>
        <button type="button" className="cn-icon-btn" onClick={onClose} aria-label="Close approvals panel" title="Close">
          ×
        </button>
      </div>
      <div className="cn-appr-body">
        <Suspense fallback={<div className="cn-appr-empty">Loading approvals...</div>}>
          <ApprovalsView embedded showEmpty />
        </Suspense>
      </div>
    </aside>
  );
}
