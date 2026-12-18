// Whisper-quiet 38px top tab strip tracking open/recent threads like Cursor.
import { useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import type { Session } from "../../../api/types";
import { cleanMessageText, firstRealLine } from "../../../lib/format";
import type { WRow } from "./rows";
import { rowThreadStatus, STATUS_META } from "./threadStatus";

const TABS_KEY = "am-open-tabs";
const MAX_TABS = 8;

function readTabs(): string[] {
  try {
    const arr = JSON.parse(localStorage.getItem(TABS_KEY) || "[]");
    return Array.isArray(arr) ? arr.filter((x): x is string => typeof x === "string" && x.length > 0).slice(0, MAX_TABS) : [];
  } catch {
    return [];
  }
}

function writeTabs(ids: string[]) {
  try {
    localStorage.setItem(TABS_KEY, JSON.stringify(ids.slice(0, MAX_TABS)));
  } catch {
    /* storage blocked */
  }
}

export function useOpenTabs(sel: string | undefined, rows: WRow[], sessions?: Map<string, Session>, extraTitles?: Record<string, string>) {
  const [ids, setIds] = useState<string[]>(readTabs);
  const nav = useNavigate();

  useEffect(() => {
    if (!sel) return;
    setIds((prev) => {
      if (prev.includes(sel)) return prev;
      const next = [...prev, sel];
      if (next.length > MAX_TABS) next.shift();
      writeTabs(next);
      return next;
    });
  }, [sel]);

  const closeTab = (id: string) => {
    setIds((prev) => {
      const idx = prev.indexOf(id);
      if (idx < 0) return prev;
      const next = prev.filter((x) => x !== id);
      writeTabs(next);
      if (id === sel) {
        const fallback = next[Math.min(idx, next.length - 1)];
        nav(fallback ? `/w/${encodeURIComponent(fallback)}` : "/w");
      }
      return next;
    });
  };

  const tabs = ids.map((id) => {
    const row = rows.find((r) => r.id === id || r.openId === id);
    const sess = !row ? sessions?.get(id) : undefined;
    const sessTitle = sess ? cleanMessageText(sess.title || "") || firstRealLine(sess.firstMessage) : "";
    return {
      id,
      title: row?.title || sessTitle || extraTitles?.[id] || id,
      dot: row ? STATUS_META[rowThreadStatus(row)].dotCls : sess?.state === "running" ? "running" : "ready",
    };
  });

  return { tabs, closeTab };
}

export interface TabItem {
  id: string;
  title: string;
  dot: string;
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
  const activeTabRef = useRef<HTMLDivElement | null>(null);
  const hasActiveTab = !!activeId && tabs.some((tab) => tab.id === activeId);

  useEffect(() => {
    if (hasActiveTab) activeTabRef.current?.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }, [activeId, hasActiveTab]);

  return (
    <div className="cn-tabs" role="tablist" aria-label="Open threads">
      {tabs.map((tab) => {
        const active = tab.id === activeId;
        return (
          <div
            key={tab.id}
            ref={active ? activeTabRef : undefined}
            role="tab"
            aria-selected={active}
            tabIndex={active ? 0 : -1}
            className={`cn-tab${active ? " is-active" : ""}`}
            title={tab.title}
            onClick={() => {
              if (!active) nav(`/w/${encodeURIComponent(tab.id)}`);
            }}
            onKeyDown={(e) => {
              if (e.target !== e.currentTarget) return;
              if ((e.key === "Enter" || e.key === " ") && !active) {
                e.preventDefault();
                nav(`/w/${encodeURIComponent(tab.id)}`);
              } else if (e.key === "ArrowRight" || e.key === "ArrowLeft") {
                const i = tabs.findIndex((t) => t.id === tab.id);
                const next = tabs[(i + (e.key === "ArrowRight" ? 1 : tabs.length - 1)) % tabs.length];
                if (next && next.id !== tab.id) {
                  e.preventDefault();
                  nav(`/w/${encodeURIComponent(next.id)}`);
                }
              }
            }}
          >
            <span className={`cn-tab-dot st-${tab.dot}`} aria-hidden="true" />
            <span className="cn-tab-title">{active && activeNode ? activeNode : tab.title}</span>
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
