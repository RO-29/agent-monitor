import { useLayoutEffect, useRef, useEffect, useState, type MutableRefObject, type RefObject } from "react";

const smoothUntil = new WeakMap<HTMLElement, number>();
const unpinHooks = new WeakMap<HTMLElement, () => void>();
const prefersReducedMotion = () => typeof window !== "undefined" && window.matchMedia("(prefers-reduced-motion: reduce)").matches;

// Flips data-scroll-at-top only when crossing 4px so top-edge fade does not thrash styles per pixel.
export function syncFeedTopAttr(el: HTMLElement) {
  const next = el.scrollTop <= 4 ? "true" : "false";
  if (el.dataset.scrollAtTop !== next) el.dataset.scrollAtTop = next;
}

// Follows bottom without cutting short an active smooth scroll from ScrollJump.
export function scrollFeedToBottom(el: HTMLElement) {
  if (el.scrollHeight - el.scrollTop - el.clientHeight <= 1) {
    syncFeedTopAttr(el);
    return;
  }
  if (Date.now() < (smoothUntil.get(el) || 0)) {
    el.scrollTo({ top: el.scrollHeight, behavior: "smooth" });
  } else {
    el.scrollTop = el.scrollHeight;
  }
  syncFeedTopAttr(el);
}

// Suspends bottom-follow before explicit upward jumps (e.g. turn scrubber click or drag).
export function unpinFeed(el: HTMLElement) {
  smoothUntil.delete(el);
  unpinHooks.get(el)?.();
}

function hasScrollableUpwardAncestor(target: EventTarget | null, boundary: HTMLElement): boolean {
  let node = target instanceof HTMLElement ? target : null;
  while (node && node !== boundary) {
    if (node.scrollTop > 0 && node.scrollHeight > node.clientHeight + 1) {
      const oy = window.getComputedStyle(node).overflowY;
      if (oy === "auto" || oy === "scroll" || oy === "overlay") return true;
    }
    node = node.parentElement;
  }
  return false;
}

/** Top and Bottom buttons over a chat feed; each shows only when that end is far away. */
export function ScrollJump({
  el,
  showNew = true,
  onSawNew,
  onJumpNew,
  onPinBottom,
}: {
  el: RefObject<HTMLDivElement | null>;
  showNew?: boolean;
  onSawNew?: () => void;
  onJumpNew?: () => void;
  onPinBottom?: () => void;
}) {
  const [pos, setPos] = useState({ top: false, bottom: false, fresh: "" as "" | "up" | "down" });
  const sawRef = useRef(onSawNew);
  sawRef.current = onSawNew;
  useEffect(() => {
    const f = el.current;
    if (!f) return;
    const read = () => {
      syncFeedTopAttr(f);
      const far = Math.max(300, f.clientHeight);
      const nl = f.querySelector<HTMLElement>(".wnewline");
      const y = nl ? nl.getBoundingClientRect().top - f.getBoundingClientRect().top : 0;
      const fresh = !nl ? "" : y < 0 ? "up" : y > f.clientHeight ? "down" : "";
      if (nl && !fresh) sawRef.current?.();
      setPos((p) => {
        const below = f.scrollHeight - f.scrollTop - f.clientHeight;
        // At the bottom, where people read, a Top button only covers the newest text.
        const n = { top: f.scrollTop > far && below > 160, bottom: below > far, fresh } as const;
        return p.top === n.top && p.bottom === n.bottom && p.fresh === n.fresh ? p : n;
      });
    };
    let raf = 0;
    const soon = () => (cancelAnimationFrame(raf), (raf = requestAnimationFrame(read)));
    read();
    f.addEventListener("scroll", soon, { passive: true });
    const ro = new ResizeObserver(soon);
    ro.observe(f);
    // New messages change the content height, which the ResizeObserver on the box does not see.
    const mo = new MutationObserver(soon);
    mo.observe(f, { childList: true, subtree: true });
    return () => (cancelAnimationFrame(raf), f.removeEventListener("scroll", soon), ro.disconnect(), mo.disconnect());
  }, [el]);
  const go = (to: "top" | "bottom") => {
    const f = el.current;
    if (!f) return;
    const behavior: ScrollBehavior = prefersReducedMotion() ? "auto" : "smooth";
    if (to === "bottom") {
      if (behavior === "smooth") smoothUntil.set(f, Date.now() + 380);
      onPinBottom?.();
    } else {
      unpinFeed(f);
    }
    f.scrollTo({ top: to === "top" ? 0 : f.scrollHeight, behavior });
  };
  const toNew = () => {
    const f = el.current;
    if (f) unpinFeed(f);
    const behavior: ScrollBehavior = prefersReducedMotion() ? "auto" : "smooth";
    f?.querySelector<HTMLElement>(".wnewline")?.scrollIntoView({ block: "start", inline: "nearest", behavior });
    onJumpNew?.();
  };
  const wantNew = showNew && !!pos.fresh;
  if (!pos.top && !pos.bottom && !wantNew) return null;
  const chev = (up: boolean) => (
    <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true"><path d={up ? "M8 13V3M3.5 7.5L8 3l4.5 4.5" : "M8 3v10M3.5 8.5L8 13l4.5-4.5"} fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" /></svg>
  );
  return (
    <div className="wjump">
      <div className="wjump-b" role="group" aria-label="Scroll">
        {wantNew && (
          <button type="button" className="wjump-new" onClick={toNew} title="Go to the first new message">
            New {chev(pos.fresh === "up")}
          </button>
        )}
        {pos.top && (
          <button type="button" onClick={() => go("top")} aria-label="Go to top" title="Go to top">
            {chev(true)}
          </button>
        )}
        {pos.bottom && (
          <button type="button" onClick={() => go("bottom")} aria-label="Go to bottom" title="Go to bottom">
            {chev(false)}
          </button>
        )}
      </div>
    </div>
  );
}

// Older turns added above the reader: keep the turn on screen where it was, as no WebKit view anchors at the top.
export function useKeepPlace(el: RefObject<HTMLDivElement | null>) {
  const at = useRef<{ h: number; top: number; t: number } | null>(null);
  useLayoutEffect(() => {
    const f = el.current, a = at.current;
    if (a && Date.now() - a.t > 15_000) at.current = null; // the load failed: forget the mark
    if (!f || !at.current || !a || f.scrollHeight === a.h) return;
    f.scrollTop = a.top + f.scrollHeight - a.h;
    syncFeedTopAttr(f);
    at.current = null;
  });
  return () => {
    const f = el.current;
    if (f) at.current = { h: f.scrollHeight, top: f.scrollTop, t: Date.now() };
  };
}

// Tracks scroll-up intent so streaming never fights the user; re-pins within 16px of bottom.
export function useStickBottom(
  el: RefObject<HTMLDivElement | null>,
  pinned: MutableRefObject<boolean>,
  key: unknown,
  onAtBottom?: (atBottom: boolean) => void,
) {
  const onBottomRef = useRef(onAtBottom);
  onBottomRef.current = onAtBottom;
  useEffect(() => {
    const f = el.current;
    if (!f) return;
    let raf = 0;
    let prevTop = f.scrollTop;
    let prevH = f.scrollHeight;
    let prevC = f.clientHeight;
    let lastReported: boolean | null = null;
    let touchWasPinned = false;
    let touchMovedUp = false;
    syncFeedTopAttr(f);

    const report = (val: boolean) => {
      if (lastReported !== val) {
        lastReported = val;
        onBottomRef.current?.(val);
      }
    };
    const unpin = () => {
      smoothUntil.delete(f);
      pinned.current = false;
      report(false);
    };
    unpinHooks.set(f, unpin);

    const onWheel = (e: WheelEvent) => {
      if (e.deltaY < 0 && !hasScrollableUpwardAncestor(e.target, f)) unpin();
    };
    const onTouchStart = () => {
      touchWasPinned = pinned.current;
      touchMovedUp = false;
      if (pinned.current) {
        smoothUntil.delete(f);
        pinned.current = false;
      }
    };
    const onTouchEnd = () => {
      if (!touchWasPinned) return;
      const below = f.scrollHeight - f.scrollTop - f.clientHeight;
      if (!touchMovedUp && below <= 16) {
        pinned.current = true;
        report(true);
      } else {
        report(false);
      }
      touchWasPinned = false;
    };
    const onScroll = () => {
      const top = f.scrollTop;
      const h = f.scrollHeight;
      const c = f.clientHeight;
      const below = h - top - c;
      const shrank = h < prevH || c > prevC;
      const movedUp = top < prevTop - 0.5 && !(shrank && below <= 16);
      prevTop = top;
      prevH = h;
      prevC = c;
      syncFeedTopAttr(f);
      if (movedUp) {
        touchMovedUp = true;
        unpin();
      } else if (below <= 16) {
        smoothUntil.delete(f);
        pinned.current = true;
        report(true);
      } else {
        // Keep UI unread tracking aligned even if another hook mutated pinned.current directly.
        report(pinned.current);
      }
    };
    const stick = () => {
      cancelAnimationFrame(raf);
      raf = requestAnimationFrame(() => {
        if (pinned.current) {
          scrollFeedToBottom(f);
          prevTop = f.scrollTop;
          prevH = f.scrollHeight;
          prevC = f.clientHeight;
        } else {
          syncFeedTopAttr(f);
        }
        report(pinned.current);
      });
    };

    f.addEventListener("wheel", onWheel, { passive: true });
    f.addEventListener("touchstart", onTouchStart, { passive: true });
    f.addEventListener("touchend", onTouchEnd, { passive: true });
    f.addEventListener("touchcancel", onTouchEnd, { passive: true });
    f.addEventListener("scroll", onScroll, { passive: true });
    const ro = new ResizeObserver(stick);
    ro.observe(f);
    const mo = new MutationObserver(stick);
    mo.observe(f, { childList: true, subtree: true, characterData: true });
    return () => {
      cancelAnimationFrame(raf);
      if (unpinHooks.get(f) === unpin) unpinHooks.delete(f);
      f.removeEventListener("wheel", onWheel);
      f.removeEventListener("touchstart", onTouchStart);
      f.removeEventListener("touchend", onTouchEnd);
      f.removeEventListener("touchcancel", onTouchEnd);
      f.removeEventListener("scroll", onScroll);
      ro.disconnect();
      mo.disconnect();
    };
  }, [el, pinned, key]);
}
