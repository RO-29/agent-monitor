import { useCallback, useEffect, useRef, useState, type RefObject } from "react";
import { exitFocusReader, setProseFont, setReaderMode, useProseFont, useReaderMode, type ReaderMode } from "../../../app/prefs";

const LABELS: Record<ReaderMode, string> = { calm: "Calm", technical: "Technical", focus: "Focus" };
const NEXT: Record<ReaderMode, ReaderMode> = { calm: "technical", technical: "focus", focus: "calm" };

function jumpAnswer(feed: HTMLElement | null, dir: -1 | 1) {
  if (!feed) return;
  const nodes = Array.from(feed.querySelectorAll<HTMLElement>('[data-turn-role="assistant"]'));
  if (!nodes.length) return;
  const top = feed.getBoundingClientRect().top + 28;
  let cur = -1;
  for (let i = 0; i < nodes.length; i++) {
    if (nodes[i].getBoundingClientRect().top <= top + 8) cur = i;
  }
  const target = dir > 0 ? Math.min(nodes.length - 1, cur + 1) : Math.max(0, cur <= 0 ? 0 : cur - 1);
  nodes[target]?.scrollIntoView({ behavior: "smooth", block: "start" });
}

/** Quick reading mode controls for the workspace header bar. */
export function ReaderBarControls({ feedRef }: { feedRef?: RefObject<HTMLDivElement | null> }) {
  const mode = useReaderMode();
  if (mode === "focus") {
    return (
      <span className="wfocus-nav">
        {feedRef && (
          <>
            <button type="button" className="wread-pick" onClick={() => jumpAnswer(feedRef.current, -1)} title="Previous answer">
              ↑ Prev
            </button>
            <button type="button" className="wread-pick" onClick={() => jumpAnswer(feedRef.current, 1)} title="Next answer">
              ↓ Next
            </button>
          </>
        )}
        <button type="button" className="wread-pick on" onClick={exitFocusReader} title="Exit Focus Reader">
          Exit Focus
        </button>
      </span>
    );
  }
  return (
    <button
      type="button"
      className="wread-pick"
      onClick={() => setReaderMode(NEXT[mode])}
      title={`Reading mode: ${LABELS[mode]}. Click to switch to ${LABELS[NEXT[mode]]}.`}
    >
      {LABELS[mode]}
    </button>
  );
}

/** Reading mode and prose font items for the workspace "..." menu. */
export function ReaderMenuItems() {
  const mode = useReaderMode();
  const font = useProseFont();
  return (
    <>
      <div className="wread-row">
        <span>Reading</span>
        <span className="wread-seg" role="group" aria-label="Reading mode">
          {(["calm", "technical", "focus"] as const).map((m) => (
            <button key={m} type="button" className={mode === m ? "on" : ""} onClick={() => setReaderMode(m)}>
              {LABELS[m]}
            </button>
          ))}
        </span>
      </div>
      <div className="wread-row">
        <span>Prose</span>
        <span className="wread-seg" role="group" aria-label="Prose font">
          <button type="button" className={font === "serif" ? "on" : ""} onClick={() => setProseFont("serif")}>
            Serif
          </button>
          <button type="button" className={font === "sans" ? "on" : ""} onClick={() => setProseFont("sans")}>
            Sans
          </button>
        </span>
      </div>
    </>
  );
}

const MATCH_SEL = ".witem, .wgroup, .mdcode-w, p, li, tr, h3, h4, h5, h6, pre, .wu, .werrcard";

function clearFindMarks(feed: HTMLElement | null) {
  if (!feed) return;
  feed.querySelectorAll(".wfind-hit, .wfind-cur").forEach((el) => {
    el.classList.remove("wfind-hit", "wfind-cur");
  });
}

function expandCollapsedFor(el: HTMLElement): boolean {
  let expanded = false;
  let cur: HTMLElement | null = el;
  while (cur) {
    if (cur.classList.contains("wgroup") || cur.classList.contains("witem") || cur.classList.contains("wcmdg")) {
      const btn = cur.querySelector<HTMLButtonElement>('button[aria-expanded="false"]');
      if (btn) {
        btn.click();
        expanded = true;
      }
    }
    cur = cur.parentElement;
  }
  return expanded;
}

/** Lightweight in-thread find bar opened by Cmd+F or window.__amBridge.openFind(). */
export function ThreadFindBar({
  feedRef,
  threadKey,
  active = true,
}: {
  feedRef: RefObject<HTMLDivElement | null>;
  threadKey: string;
  active?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [total, setTotal] = useState(0);
  const [idx, setIdx] = useState(0);
  const inputRef = useRef<HTMLInputElement>(null);
  const matchesRef = useRef<HTMLElement[]>([]);
  const expandedOnce = useRef("");

  const focusInput = useCallback(() => {
    requestAnimationFrame(() => {
      inputRef.current?.focus();
      inputRef.current?.select();
    });
  }, []);

  const close = useCallback(() => {
    setOpen(false);
    setQuery("");
    setTotal(0);
    setIdx(0);
    matchesRef.current = [];
    expandedOnce.current = "";
    clearFindMarks(feedRef.current);
  }, [feedRef]);

  useEffect(() => {
    close();
  }, [threadKey, close]);

  useEffect(() => {
    if (!active) return;
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === "f") {
        e.preventDefault();
        setOpen(true);
        focusInput();
      }
    };
    const onBridgeFind = (e: Event) => {
      e.preventDefault();
      setOpen(true);
      focusInput();
    };
    window.addEventListener("keydown", onKey);
    window.addEventListener("am-open-find", onBridgeFind);
    return () => {
      window.removeEventListener("keydown", onKey);
      window.removeEventListener("am-open-find", onBridgeFind);
    };
  }, [active, focusInput]);

  const highlightAt = useCallback((nextIdx: number) => {
    const list = matchesRef.current;
    list.forEach((el, i) => el.classList.toggle("wfind-cur", i === nextIdx));
    const target = list[nextIdx];
    if (target) {
      expandCollapsedFor(target);
      target.scrollIntoView({ behavior: "smooth", block: "center" });
    }
    setIdx(nextIdx);
  }, []);

  const runSearch = useCallback(
    (rawQ: string) => {
      const feed = feedRef.current;
      clearFindMarks(feed);
      const q = rawQ.trim().toLowerCase();
      if (!feed || !q) {
        matchesRef.current = [];
        setTotal(0);
        setIdx(0);
        return;
      }
      const seen = new Set<HTMLElement>();
      const found: HTMLElement[] = [];
      let didExpand = false;
      const walker = document.createTreeWalker(feed, NodeFilter.SHOW_TEXT);
      let node: Node | null;
      while ((node = walker.nextNode())) {
        const val = node.nodeValue;
        if (!val || !val.toLowerCase().includes(q)) continue;
        const parent = node.parentElement;
        if (!parent || parent.tagName === "SCRIPT" || parent.tagName === "STYLE") continue;
        const block = (parent.closest(MATCH_SEL) as HTMLElement | null) || parent;
        if (seen.has(block)) continue;
        seen.add(block);
        block.classList.add("wfind-hit");
        if (expandedOnce.current !== q && expandCollapsedFor(block)) didExpand = true;
        found.push(block);
      }
      matchesRef.current = found;
      setTotal(found.length);
      if (found.length > 0) {
        found[0].classList.add("wfind-cur");
        found[0].scrollIntoView({ behavior: "smooth", block: "center" });
        setIdx(0);
      } else {
        setIdx(0);
      }
      if (didExpand) {
        expandedOnce.current = q;
        requestAnimationFrame(() => runSearch(rawQ));
      }
    },
    [feedRef],
  );

  useEffect(() => {
    if (!open) return;
    const t = window.setTimeout(() => runSearch(query), 60);
    return () => window.clearTimeout(t);
  }, [open, query, runSearch]);

  useEffect(() => () => clearFindMarks(feedRef.current), [feedRef]);

  if (!open) return null;

  const step = (dir: -1 | 1) => {
    const n = matchesRef.current.length;
    if (!n) return;
    highlightAt((idx + dir + n) % n);
  };

  return (
    <div className="wfind" role="search" aria-label="Find in thread">
      <input
        ref={inputRef}
        type="search"
        className="wfind-in"
        value={query}
        onChange={(e) => {
          expandedOnce.current = "";
          setQuery(e.target.value);
        }}
        onKeyDown={(e) => {
          if (e.key === "Escape") {
            e.preventDefault();
            close();
          } else if (e.key === "Enter") {
            e.preventDefault();
            step(e.shiftKey ? -1 : 1);
          }
        }}
        placeholder="Find in thread..."
        aria-label="Find in thread"
      />
      <span className="wfind-cnt tab-num" aria-live="polite">
        {query.trim() ? (total > 0 ? `${idx + 1} / ${total}` : "0 / 0") : ""}
      </span>
      <button type="button" className="wfind-btn" onClick={() => step(-1)} disabled={total === 0} title="Previous match (Shift+Enter)" aria-label="Previous match">
        ↑
      </button>
      <button type="button" className="wfind-btn" onClick={() => step(1)} disabled={total === 0} title="Next match (Enter)" aria-label="Next match">
        ↓
      </button>
      <button type="button" className="wfind-btn" onClick={close} title="Close find bar (Esc)" aria-label="Close find bar">
        ×
      </button>
    </div>
  );
}
