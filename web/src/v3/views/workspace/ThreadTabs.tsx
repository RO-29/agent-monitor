// Whisper-quiet 38px top tab strip tracking open/recent threads like Cursor.
import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { useNavigate } from "react-router-dom";
import type { Session } from "../../../api/types";
import { cleanMessageText, firstRealLine } from "../../../lib/format";
import type { WRow } from "./rows";
import { rowThreadStatus, STATUS_META } from "./threadStatus";

const TABS_KEY = "am-open-tabs";
const PINS_KEY = "am-pinned-tabs";
const CLOSED_KEY = "am-closed-tabs";
const RECENCY_KEY = "am-tab-recency";
const VISIBLE_TABS = 7;
const MAX_STORED_TABS = 24;
const MAX_CLOSED_TABS = 10;

interface ClosedTab {
  id: string;
  title: string;
}

function readJson<T>(key: string, fallback: T): T {
  try {
    const raw = localStorage.getItem(key);
    return raw ? (JSON.parse(raw) as T) : fallback;
  } catch {
    return fallback;
  }
}

function writeJson(key: string, val: unknown) {
  try {
    localStorage.setItem(key, JSON.stringify(val));
  } catch {
    /* storage blocked */
  }
}

function readTabs(): string[] {
  const arr = readJson<unknown>(TABS_KEY, []);
  return Array.isArray(arr) ? arr.filter((x): x is string => typeof x === "string" && x.length > 0).slice(0, MAX_STORED_TABS) : [];
}

function writeTabs(ids: string[]) {
  writeJson(TABS_KEY, ids.slice(0, MAX_STORED_TABS));
}

function readPins(): string[] {
  const arr = readJson<unknown>(PINS_KEY, []);
  return Array.isArray(arr) ? arr.filter((x): x is string => typeof x === "string" && x.length > 0) : [];
}

function readClosed(): ClosedTab[] {
  const arr = readJson<unknown>(CLOSED_KEY, []);
  if (!Array.isArray(arr)) return [];
  return arr
    .filter((x): x is ClosedTab => !!x && typeof x === "object" && typeof (x as ClosedTab).id === "string" && (x as ClosedTab).id.length > 0)
    .map((x) => ({ id: x.id, title: typeof x.title === "string" ? x.title : x.id }))
    .slice(0, MAX_CLOSED_TABS);
}

function readRecency(): Record<string, number> {
  const obj = readJson<unknown>(RECENCY_KEY, {});
  if (!obj || typeof obj !== "object" || Array.isArray(obj)) return {};
  const out: Record<string, number> = {};
  for (const [k, v] of Object.entries(obj as Record<string, unknown>)) {
    if (typeof v === "number" && Number.isFinite(v)) out[k] = v;
  }
  return out;
}

// Shared store keeps pins, recency, and recently-closed stack synced between useOpenTabs and ThreadTabs.
let pinnedList = readPins();
let closedList = readClosed();
let recencyMap = readRecency();
let storeVer = 0;
const storeListeners = new Set<() => void>();

function emitStore() {
  storeVer++;
  storeListeners.forEach((l) => l());
}

function useTabStoreVersion() {
  return useSyncExternalStore(
    (l) => {
      storeListeners.add(l);
      return () => storeListeners.delete(l);
    },
    () => storeVer,
    () => storeVer,
  );
}

function touchTab(id: string) {
  recencyMap = { ...recencyMap, [id]: Date.now() };
  writeJson(RECENCY_KEY, recencyMap);
  emitStore();
}

function togglePinTab(id: string) {
  pinnedList = pinnedList.includes(id) ? pinnedList.filter((x) => x !== id) : [...pinnedList, id];
  writeJson(PINS_KEY, pinnedList);
  emitStore();
}

function removePin(id: string) {
  if (!pinnedList.includes(id)) return;
  pinnedList = pinnedList.filter((x) => x !== id);
  writeJson(PINS_KEY, pinnedList);
}

function pushClosedTab(id: string, title: string) {
  closedList = [{ id, title }, ...closedList.filter((x) => x.id !== id)].slice(0, MAX_CLOSED_TABS);
  writeJson(CLOSED_KEY, closedList);
  emitStore();
}

function dropClosedTab(id: string) {
  if (!closedList.some((x) => x.id === id)) return;
  closedList = closedList.filter((x) => x.id !== id);
  writeJson(CLOSED_KEY, closedList);
  emitStore();
}

function popClosedTab(): ClosedTab | undefined {
  if (!closedList.length) return undefined;
  const [top, ...rest] = closedList;
  closedList = rest;
  writeJson(CLOSED_KEY, closedList);
  emitStore();
  return top;
}

export function useOpenTabs(sel: string | undefined, rows: WRow[], sessions?: Map<string, Session>, extraTitles?: Record<string, string>) {
  const [ids, setIds] = useState<string[]>(readTabs);
  const nav = useNavigate();
  useTabStoreVersion();

  useEffect(() => {
    if (!sel) return;
    touchTab(sel);
    dropClosedTab(sel);
    setIds((prev) => {
      if (prev.includes(sel)) return prev;
      const next = [...prev, sel];
      if (next.length > MAX_STORED_TABS) {
        // Evict the least-recently-used unpinned tab; pinned tabs are never auto-evicted.
        const pinSet = new Set(pinnedList);
        let victimIdx = -1;
        let oldest = Infinity;
        for (let i = 0; i < next.length - 1; i++) {
          const cid = next[i];
          if (pinSet.has(cid)) continue;
          const ts = recencyMap[cid] ?? 0;
          if (ts < oldest) {
            oldest = ts;
            victimIdx = i;
          }
        }
        if (victimIdx >= 0) next.splice(victimIdx, 1);
      }
      writeTabs(next);
      return next;
    });
  }, [sel]);

  const titleFor = (id: string) => {
    const row = rows.find((r) => r.id === id || r.openId === id);
    const sess = !row ? sessions?.get(id) : undefined;
    const sessTitle = sess ? cleanMessageText(sess.title || "") || firstRealLine(sess.firstMessage) : "";
    return row?.title || sessTitle || extraTitles?.[id] || id;
  };

  const closeTab = (id: string) => {
    const idx = ids.indexOf(id);
    if (idx < 0) return;
    pushClosedTab(id, titleFor(id));
    removePin(id);
    const next = ids.filter((x) => x !== id);
    setIds(next);
    writeTabs(next);
    if (id === sel) {
      const fallback = next[Math.min(idx, next.length - 1)];
      nav(fallback ? `/w/${encodeURIComponent(fallback)}` : "/w");
    }
  };

  const pinSet = new Set(pinnedList);
  const orderedIds = [...ids.filter((id) => pinSet.has(id)), ...ids.filter((id) => !pinSet.has(id))];
  const tabs: TabItem[] = orderedIds.map((id) => {
    const row = rows.find((r) => r.id === id || r.openId === id);
    const sess = !row ? sessions?.get(id) : undefined;
    const sessTitle = sess ? cleanMessageText(sess.title || "") || firstRealLine(sess.firstMessage) : "";
    return {
      id,
      title: row?.title || sessTitle || extraTitles?.[id] || id,
      dot: row ? STATUS_META[rowThreadStatus(row)].dotCls : sess?.state === "running" ? "run" : "ready",
      pinned: pinSet.has(id),
    };
  });

  return { tabs, closeTab };
}

export interface TabItem {
  id: string;
  title: string;
  dot: string;
  pinned?: boolean;
}

function PinIcon({ on }: { on: boolean }) {
  return (
    <svg width="11" height="11" viewBox="0 0 16 16" fill={on ? "currentColor" : "none"} stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M9.8 2.2 13.8 6.2 12.2 7.8 11.4 7 8.4 10 8.8 12.4 7.6 13.6 5.2 11.2 2.4 14 2 13.6 4.8 10.8 2.4 8.4 3.6 7.2 6 7.6 9 4.6 8.2 3.8Z" />
    </svg>
  );
}

export function ThreadTabs({
  tabs,
  activeId,
  activeNode,
  onClose,
}: {
  tabs: TabItem[];
  activeId?: string;
  activeNode?: React.ReactNode;
  onClose: (id: string) => void;
}) {
  const nav = useNavigate();
  useTabStoreVersion();
  const tabRefs = useRef<Map<string, HTMLDivElement>>(new Map());
  const pendingFocusId = useRef<string | null>(null);
  const moreRef = useRef<HTMLDivElement | null>(null);
  const [moreOpen, setMoreOpen] = useState(false);

  const { visibleTabs, overflowTabs } = useMemo(() => {
    const pinned = tabs.filter((t) => t.pinned);
    const unpinned = tabs.filter((t) => !t.pinned);
    const budget = Math.max(0, VISIBLE_TABS - pinned.length);
    if (unpinned.length <= budget) {
      return { visibleTabs: [...pinned, ...unpinned], overflowTabs: [] as TabItem[] };
    }
    const byRecent = [...unpinned].sort((a, b) => (recencyMap[b.id] ?? 0) - (recencyMap[a.id] ?? 0));
    const keepIds = new Set(byRecent.slice(0, budget).map((t) => t.id));
    if (activeId && unpinned.some((t) => t.id === activeId) && !keepIds.has(activeId)) {
      if (budget > 0) {
        const drop = byRecent[budget - 1];
        if (drop) keepIds.delete(drop.id);
        keepIds.add(activeId);
      }
    }
    const vis = [...pinned, ...unpinned.filter((t) => keepIds.has(t.id))];
    const over = byRecent.filter((t) => !keepIds.has(t.id));
    return { visibleTabs: vis, overflowTabs: over };
  }, [tabs, activeId]);

  const hasActiveTab = !!activeId && visibleTabs.some((tab) => tab.id === activeId);

  useEffect(() => {
    if (hasActiveTab && activeId) {
      tabRefs.current.get(activeId)?.scrollIntoView?.({ block: "nearest", inline: "nearest" });
    }
  }, [activeId, hasActiveTab]);

  useEffect(() => {
    const targetId = pendingFocusId.current;
    if (!targetId) return;
    const el = tabRefs.current.get(targetId);
    if (el) {
      el.focus();
      pendingFocusId.current = null;
    }
  }, [activeId, visibleTabs]);

  useEffect(() => {
    if (!moreOpen) return;
    const onDown = (e: MouseEvent) => {
      if (!moreRef.current?.contains(e.target as Node)) setMoreOpen(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setMoreOpen(false);
    };
    window.addEventListener("mousedown", onDown);
    window.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("mousedown", onDown);
      window.removeEventListener("keydown", onKey);
    };
  }, [moreOpen]);

  const lastClosed = closedList[0];

  const moveFocusAndNav = (targetId: string) => {
    pendingFocusId.current = targetId;
    tabRefs.current.get(targetId)?.focus();
    if (targetId !== activeId) nav(`/w/${encodeURIComponent(targetId)}`);
  };

  return (
    <div className="cn-tabs" role="tablist" aria-label="Open threads">
      {visibleTabs.map((tab, idx) => {
        const active = tab.id === activeId;
        const isFirstFocusable = active || (!hasActiveTab && idx === 0);
        return (
          <div
            key={tab.id}
            ref={(el) => {
              if (el) tabRefs.current.set(tab.id, el);
              else tabRefs.current.delete(tab.id);
            }}
            role="tab"
            aria-selected={active}
            tabIndex={isFirstFocusable ? 0 : -1}
            className={`cn-tab${active ? " is-active" : ""}${tab.pinned ? " is-pinned" : ""}`}
            title={tab.title}
            onClick={() => {
              if (!active) nav(`/w/${encodeURIComponent(tab.id)}`);
            }}
            onContextMenu={(e) => {
              e.preventDefault();
              togglePinTab(tab.id);
            }}
            onKeyDown={(e) => {
              if (e.target !== e.currentTarget) return;
              if ((e.key === "Enter" || e.key === " ") && !active) {
                e.preventDefault();
                nav(`/w/${encodeURIComponent(tab.id)}`);
              } else if (e.key === "ArrowRight" || e.key === "ArrowLeft") {
                const next = visibleTabs[(idx + (e.key === "ArrowRight" ? 1 : visibleTabs.length - 1)) % visibleTabs.length];
                if (next && next.id !== tab.id) {
                  e.preventDefault();
                  moveFocusAndNav(next.id);
                }
              } else if (e.key === "Home") {
                const first = visibleTabs[0];
                if (first) {
                  e.preventDefault();
                  moveFocusAndNav(first.id);
                }
              } else if (e.key === "End") {
                const last = visibleTabs[visibleTabs.length - 1];
                if (last) {
                  e.preventDefault();
                  moveFocusAndNav(last.id);
                }
              } else if (e.key === "Backspace" || e.key === "Delete" || e.key === "w") {
                e.preventDefault();
                const neighbor = visibleTabs[idx + 1] ?? visibleTabs[idx - 1] ?? overflowTabs[0];
                if (neighbor) pendingFocusId.current = neighbor.id;
                onClose(tab.id);
              }
            }}
          >
            <span className={`cn-tab-dot st-${tab.dot}`} aria-hidden="true" />
            <span className="cn-tab-title">{active && activeNode ? activeNode : tab.title}</span>
            <button
              type="button"
              className={`cn-tab-pin${tab.pinned ? " on" : ""}`}
              aria-label={tab.pinned ? `Unpin tab ${tab.title}` : `Pin tab ${tab.title}`}
              aria-pressed={!!tab.pinned}
              title={tab.pinned ? "Unpin tab" : "Pin tab"}
              onClick={(e) => {
                e.stopPropagation();
                togglePinTab(tab.id);
              }}
            >
              <PinIcon on={!!tab.pinned} />
            </button>
            <button
              type="button"
              className="cn-tab-x"
              aria-label={`Close tab ${tab.title}`}
              title="Close tab"
              onClick={(e) => {
                e.stopPropagation();
                onClose(tab.id);
              }}
            >
              ×
            </button>
          </div>
        );
      })}
      {overflowTabs.length > 0 && (
        <div className="cn-tab-more-w" ref={moreRef}>
          <button
            type="button"
            className={`cn-tab-more${moreOpen ? " on" : ""}`}
            aria-haspopup="menu"
            aria-expanded={moreOpen}
            aria-label={`${overflowTabs.length} more open tabs`}
            title={`${overflowTabs.length} more open tabs`}
            onClick={() => setMoreOpen((v) => !v)}
          >
            +{overflowTabs.length}
          </button>
          {moreOpen && (
            <div className="cn-tab-menu" role="menu" aria-label="Overflow tabs">
              {overflowTabs.map((t) => (
                <div key={t.id} className="cn-tab-menu-row">
                  <button
                    type="button"
                    role="menuitem"
                    className="cn-tab-menu-btn"
                    title={t.title}
                    onClick={() => {
                      setMoreOpen(false);
                      nav(`/w/${encodeURIComponent(t.id)}`);
                    }}
                  >
                    <span className={`cn-tab-dot st-${t.dot}`} aria-hidden="true" />
                    <span className="trunc">{t.title}</span>
                  </button>
                  <button
                    type="button"
                    className="cn-tab-pin"
                    aria-label={`Pin tab ${t.title}`}
                    title="Pin tab"
                    onClick={() => togglePinTab(t.id)}
                  >
                    <PinIcon on={false} />
                  </button>
                  <button
                    type="button"
                    className="cn-tab-x"
                    aria-label={`Close tab ${t.title}`}
                    title="Close tab"
                    onClick={() => onClose(t.id)}
                  >
                    ×
                  </button>
                </div>
              ))}
            </div>
          )}
        </div>
      )}
      {lastClosed && (
        <button
          type="button"
          className="cn-tab-reopen"
          aria-label={`Reopen closed tab ${lastClosed.title}`}
          title={`Reopen closed tab: ${lastClosed.title}`}
          onClick={() => {
            const item = popClosedTab();
            if (item) nav(`/w/${encodeURIComponent(item.id)}`);
          }}
        >
          ↺
        </button>
      )}
      <button
        type="button"
        className="cn-tab-add"
        aria-label="New thread"
        title="New thread (c)"
        onClick={() => nav("/w/new")}
      >
        +
      </button>
    </div>
  );
}
