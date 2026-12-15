// Left-edge clickable message-jump tick rail matching Cursor Native.
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";

interface TurnEntry {
  id: string;
  index: number;
  role: "user" | "assistant" | "approval";
  speaker: string;
  snippet: string;
  time: string;
  el: HTMLElement;
}

function readTurns(root: HTMLElement): TurnEntry[] {
  const nodes = root.querySelectorAll<HTMLElement>("[data-turn-id]");
  const out: TurnEntry[] = [];
  let idx = 0;
  nodes.forEach((el) => {
    const id = el.dataset.turnId || "";
    if (!id) return;
    const rawRole = el.dataset.turnRole;
    const role: TurnEntry["role"] = rawRole === "user" || rawRole === "approval" ? rawRole : "assistant";
    const speaker = el.dataset.turnSpeaker || (role === "user" ? "You" : role === "approval" ? "Approval" : "Assistant");
    const snippet = (el.dataset.turnSnippet || el.textContent || "").replace(/\s+/g, " ").trim().slice(0, 120);
    const time = el.dataset.turnTime || "";
    idx += 1;
    out.push({ id, index: idx, role, speaker, snippet, time, el });
  });
  return out;
}

export function MessageJumpRail({ feedRef, threadKey }: { feedRef: React.RefObject<HTMLDivElement | null>; threadKey: string }) {
  const [turns, setTurns] = useState<TurnEntry[]>([]);
  const [activeId, setActiveId] = useState("");
  const [hover, setHover] = useState<{ turn: TurnEntry; rawTop: number; top: number; maxWidth: number } | null>(null);
  const railRef = useRef<HTMLDivElement>(null);
  const previewRef = useRef<HTMLDivElement>(null);
  const turnsRef = useRef<TurnEntry[]>([]);
  turnsRef.current = turns;

  const updateActive = useCallback(() => {
    const feed = feedRef.current;
    const list = turnsRef.current;
    if (!feed || !list.length) return;
    const feedRect = feed.getBoundingClientRect();
    const anchor = feedRect.top + Math.min(140, feedRect.height * 0.28);
    let best = list[0].id;
    let bestDist = Infinity;
    for (const t of list) {
      const r = t.el.getBoundingClientRect();
      if (r.bottom < feedRect.top - 40) continue;
      if (r.top <= anchor && r.bottom >= feedRect.top) {
        best = t.id;
        bestDist = 0;
      } else {
        const d = Math.abs(r.top - anchor);
        if (d < bestDist) {
          bestDist = d;
          best = t.id;
        }
      }
    }
    setActiveId((prev) => (prev === best ? prev : best));
  }, [feedRef]);

  useEffect(() => {
    const feed = feedRef.current;
    if (!feed) return;
    let scanRaf = 0;
    let scrollRaf = 0;

    const scan = () => {
      scanRaf = 0;
      const next = readTurns(feed);
      setTurns((prev) => {
        if (
          prev.length === next.length &&
          prev.every((p, i) => p.id === next[i].id && p.role === next[i].role && p.snippet === next[i].snippet && p.el === next[i].el)
        ) {
          return prev;
        }
        return next;
      });
      if (!scrollRaf) {
        scrollRaf = requestAnimationFrame(() => {
          scrollRaf = 0;
          updateActive();
        });
      }
    };

    const scheduleScan = () => {
      if (!scanRaf) scanRaf = requestAnimationFrame(scan);
    };

    const onScroll = () => {
      if (!scrollRaf) {
        scrollRaf = requestAnimationFrame(() => {
          scrollRaf = 0;
          updateActive();
        });
      }
    };

    scan();
    const mo = new MutationObserver(scheduleScan);
    mo.observe(feed, { childList: true, subtree: true, attributes: true, attributeFilter: ["data-turn-id", "data-turn-snippet", "data-turn-role"] });
    const ro = new ResizeObserver(onScroll);
    ro.observe(feed);
    feed.addEventListener("scroll", onScroll, { passive: true });
    return () => {
      mo.disconnect();
      ro.disconnect();
      feed.removeEventListener("scroll", onScroll);
      if (scanRaf) cancelAnimationFrame(scanRaf);
      if (scrollRaf) cancelAnimationFrame(scrollRaf);
    };
  }, [feedRef, threadKey, updateActive]);

  useEffect(() => {
    setHover(null);
  }, [threadKey]);

  useEffect(() => {
    const onResize = () => setHover(null);
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);

  useLayoutEffect(() => {
    if (!hover || !railRef.current || !previewRef.current) return;
    const rr = railRef.current.getBoundingClientRect();
    const half = Math.ceil(previewRef.current.offsetHeight / 2) + 4;
    const minTop = Math.max(half, 8 - rr.top + half);
    const maxTop = Math.min(rr.height - half, window.innerHeight - 8 - rr.top - half);
    const clamped = minTop <= maxTop ? Math.max(minTop, Math.min(maxTop, hover.rawTop)) : Math.max(half, rr.height / 2);
    if (Math.abs(clamped - hover.top) > 1) {
      setHover((prev) => (prev ? { ...prev, top: clamped } : null));
    }
  }, [hover]);

  const jumpTo = (turn: TurnEntry) => {
    const feed = feedRef.current;
    if (!feed || !turn.el.isConnected) return;
    const feedRect = feed.getBoundingClientRect();
    const elRect = turn.el.getBoundingClientRect();
    const targetTop = Math.max(0, feed.scrollTop + (elRect.top - feedRect.top) - 20);
    feed.scrollTo({ top: targetTop, behavior: "smooth" });
    setActiveId(turn.id);
    turn.el.classList.remove("cn-turn-flash");
    void turn.el.offsetWidth;
    turn.el.classList.add("cn-turn-flash");
    window.setTimeout(() => turn.el.classList.remove("cn-turn-flash"), 1250);
  };

  if (turns.length < 2) return null;

  const dense = turns.length > 36;
  const showPreview = (turn: TurnEntry, el: HTMLButtonElement) => {
    const rail = railRef.current;
    if (!rail) return;
    const rr = rail.getBoundingClientRect();
    const br = el.getBoundingClientRect();
    const rawTop = br.top - rr.top + br.height / 2;
    const half = Math.min(44, rr.height / 2);
    const top = Math.max(half, Math.min(Math.max(half, rr.height - half), rawTop));
    const feedWidth = feedRef.current?.getBoundingClientRect().width || window.innerWidth;
    const maxWidth = Math.max(160, Math.min(264, Math.floor(feedWidth - 52)));
    setHover({ turn, rawTop, top, maxWidth });
  };

  return (
    <div
      ref={railRef}
      className="cn-jump-rail"
      role="navigation"
      aria-label="Jump to message"
      onMouseLeave={() => setHover(null)}
    >
      <div className={`cn-jump-list${dense ? " is-dense" : ""}`} onScroll={() => setHover(null)}>
        {turns.map((turn) => {
          const isActive = turn.id === activeId;
          const hitCls = `cn-tick-hit${turn.role === "user" ? " is-user" : turn.role === "approval" ? " is-approval" : ""}${isActive ? " is-active" : ""}`;
          return (
            <button
              key={turn.id}
              type="button"
              className={hitCls}
              aria-label={`Jump to turn ${turn.index}, ${turn.speaker}: ${turn.snippet || "message"}`}
              aria-current={isActive ? "location" : undefined}
              onMouseEnter={(e) => showPreview(turn, e.currentTarget)}
              onFocus={(e) => showPreview(turn, e.currentTarget)}
              onBlur={() => setHover(null)}
              onClick={() => jumpTo(turn)}
            >
              <span className="cn-tick-bar" aria-hidden="true" />
            </button>
          );
        })}
      </div>
      {hover && (
        <div ref={previewRef} className="cn-tick-preview" style={{ top: hover.top, maxWidth: hover.maxWidth }} role="tooltip">
          <div className="cn-tick-prev-h">
            <span className={`cn-tick-role${hover.turn.role === "approval" ? " is-need" : ""}`}>
              #{hover.turn.index} · {hover.turn.speaker}
            </span>
            {hover.turn.time && <span className="cn-tick-time">{hover.turn.time}</span>}
          </div>
          <div className="cn-tick-prev-b">{hover.turn.snippet || "(no text)"}</div>
        </div>
      )}
    </div>
  );
}
