import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent, type PointerEvent as ReactPointerEvent, type RefObject } from "react";
import { unpinFeed } from "../views/workspace/ScrollJump";

type TurnStatus = "need" | "err" | "run" | "ok";

type Turn = {
  id: string;
  el: HTMLElement;
  role: "turn" | "approval" | "error";
  status: TurnStatus;
  prompt: string;
  reply: string;
  time: string;
  steps: number;
  speaker: string;
  group?: string;
};

type AnimRec = { anim: Animation | null; from: number; to: number };
type TrackAnimRec = { anim: Animation; fromY: number };

const PITCH_PX = 10;
const PAD_Y = 4;
const BASE_W = 6;
const BUMP_STEPS = [4, 3, 2, 1] as const;
const MAX_SLOTS = 31;
const EASE = "cubic-bezier(0.165, 0.84, 0.44, 1)";

const prefersReducedMotion = () =>
  typeof window !== "undefined" && window.matchMedia("(prefers-reduced-motion: reduce)").matches;

// Piecewise-linear Cursor wave: distances 0..4 yield 16 / 12 / 9 / 7 / 6 px.
function widthForDist(d: number): number {
  let w = BASE_W;
  for (let i = 0; i < BUMP_STEPS.length; i++) {
    const frac = Math.max(0, Math.min(1, i + 1 - d));
    w += BUMP_STEPS[i] * frac;
  }
  return w;
}

function normStatus(raw: string | undefined, role: string): TurnStatus {
  if (raw === "need" || raw === "err" || raw === "run" || raw === "ok") return raw;
  if (role === "approval") return "need";
  if (role === "error") return "err";
  return "ok";
}

function computeWindowStart(total: number, size: number, centerIdx: number): number {
  if (total <= size) return 0;
  return Math.max(0, Math.min(total - size, centerIdx - Math.floor(size / 2)));
}

function sameTurnGroup(a: string | undefined, b: string | undefined): boolean {
  if (a && b) return a === b;
  return !a && !b;
}

function collectTurns(feed: HTMLElement): Turn[] {
  const nodes = feed.querySelectorAll<HTMLElement>("[data-turn-id]");
  const out: Turn[] = [];
  let lastUnboxedUser: Turn | null = null;
  for (const el of nodes) {
    const id = el.dataset.turnId || "";
    if (!id) continue;
    const role = el.dataset.turnRole || "";
    const group = el.dataset.turnGroup || "";
    if (role === "turn") {
      lastUnboxedUser = null;
      out.push({
        id,
        el,
        role: "turn",
        status: normStatus(el.dataset.turnStatus, role),
        prompt: el.dataset.turnPrompt || el.dataset.turnSnippet || "Turn",
        reply: el.dataset.turnReply || "",
        time: el.dataset.turnTime || "",
        steps: Math.max(0, Number.parseInt(el.dataset.turnSteps || "0", 10) || 0),
        speaker: el.dataset.turnSpeaker || "",
      });
      continue;
    }
    if (el.closest('[data-turn-role="turn"], .wrun')) continue;
    if (role === "approval" || role === "error") {
      // Keep unboxed work questions inside their owning turn instead of splitting the final answer.
      if (role === "approval" && group && lastUnboxedUser && lastUnboxedUser.group === group) {
        if (normStatus(el.dataset.turnStatus, role) === "need") lastUnboxedUser.status = "need";
        continue;
      }
      lastUnboxedUser = null;
      const fallback = role === "error" ? "Thread error" : "Approval required";
      out.push({
        id,
        el,
        role,
        status: normStatus(el.dataset.turnStatus, role),
        prompt: el.dataset.turnPrompt || el.dataset.turnSnippet || fallback,
        reply: el.dataset.turnReply || "",
        time: el.dataset.turnTime || "",
        steps: 0,
        speaker: el.dataset.turnSpeaker || "",
      });
      continue;
    }
    if (id.startsWith("u:")) {
      // Multiple user/command rows inside one unboxed run collapse to the first tick of that run.
      if (group && lastUnboxedUser && lastUnboxedUser.group === group) continue;
      const turn: Turn = {
        id,
        el,
        role: "turn",
        status: normStatus(el.dataset.turnStatus, "turn"),
        prompt: el.dataset.turnPrompt || el.dataset.turnSnippet || "Message",
        reply: "",
        time: el.dataset.turnTime || "",
        steps: 0,
        speaker: el.dataset.turnSpeaker || "You",
        group,
      };
      out.push(turn);
      lastUnboxedUser = turn;
      continue;
    }
    if (id.startsWith("a:")) {
      const reply = el.dataset.turnReply || el.dataset.turnSnippet || "";
      if (lastUnboxedUser && sameTurnGroup(lastUnboxedUser.group, group)) {
        if (reply) lastUnboxedUser.reply = reply;
        if (el.dataset.turnSpeaker) lastUnboxedUser.speaker = el.dataset.turnSpeaker;
        if (el.dataset.turnStatus === "run") lastUnboxedUser.status = "run";
      } else {
        lastUnboxedUser = null;
        out.push({
          id,
          el,
          role: "turn",
          status: normStatus(el.dataset.turnStatus, "turn"),
          prompt: el.dataset.turnSpeaker || "Assistant",
          reply,
          time: el.dataset.turnTime || "",
          steps: 0,
          speaker: el.dataset.turnSpeaker || "",
          group,
        });
      }
    }
  }
  return out;
}

function statusPillLabel(st: TurnStatus): string {
  if (st === "need") return "Needs you";
  if (st === "err") return "Error";
  if (st === "run") return "Working";
  return "";
}

function liveWidth(rec: AnimRec | undefined): number {
  if (!rec) return BASE_W;
  const anim = rec.anim;
  if (!anim || anim.playState === "finished" || anim.playState === "idle") return rec.to;
  const raw = anim.effect?.getComputedTiming().progress;
  const p = typeof raw === "number" && Number.isFinite(raw) ? raw : 1;
  return rec.from + (rec.to - rec.from) * p;
}

function liveTrackOffset(rec: TrackAnimRec | null): number {
  if (!rec) return 0;
  const { anim, fromY } = rec;
  if (anim.playState === "finished" || anim.playState === "idle") return 0;
  const raw = anim.effect?.getComputedTiming().progress;
  const p = typeof raw === "number" && Number.isFinite(raw) ? raw : 1;
  return fromY * (1 - p);
}

/** Cursor-style continuous-Y wave turn scrubber with semantic Agent Monitor states. */
export function MessageJumpRail({
  feedRef,
  threadKey,
}: {
  feedRef: RefObject<HTMLDivElement | null>;
  threadKey: string;
}) {
  const [turns, setTurns] = useState<Turn[]>([]);
  const [activeIdx, setActiveIdx] = useState(-1);
  const [previewIdx, setPreviewIdx] = useState<number | null>(null);
  const [retargeted, setRetargeted] = useState(false);
  const [focusedIdx, setFocusedIdx] = useState<number | null>(null);
  const [maxSlots, setMaxSlots] = useState(MAX_SLOTS);
  const [tight, setTight] = useState(false);
  const [dragging, setDragging] = useState(false);

  const railRef = useRef<HTMLDivElement>(null);
  const clipRef = useRef<HTMLDivElement>(null);
  const trackRef = useRef<HTMLDivElement>(null);
  const prevPosRef = useRef<HTMLDivElement>(null);
  const prevCardRef = useRef<HTMLDivElement>(null);
  const btnRefs = useRef<Map<string, HTMLButtonElement>>(new Map());
  const barRefs = useRef<Map<string, HTMLSpanElement>>(new Map());
  const animsRef = useRef<WeakMap<HTMLElement, AnimRec>>(new WeakMap());
  const trackAnimRef = useRef<TrackAnimRec | null>(null);

  const turnsRef = useRef<Turn[]>([]);
  turnsRef.current = turns;
  const activeIdxRef = useRef(-1);
  activeIdxRef.current = activeIdx;
  const previewIdxRef = useRef<number | null>(null);
  previewIdxRef.current = previewIdx;
  const hoverFloatRef = useRef<number | null>(null);
  const prevWindowRef = useRef<{ thread: string; start: number }>({ thread: threadKey, start: 0 });
  const dragRef = useRef<{ id: number; startY: number; startIdx: number; dragging: boolean; lastIdx: number } | null>(null);
  const dragRafRef = useRef(0);
  const pendingDragIdxRef = useRef<number | null>(null);
  const clickLockRef = useRef<{ x: number; y: number; until: number } | null>(null);
  const pendingFocusIdxRef = useRef<number | null>(null);
  const flashTimerRef = useRef<{ el: HTMLElement; t: number } | null>(null);

  const windowSize = Math.min(turns.length, Math.max(2, maxSlots));
  const anchorIdx =
    dragging && previewIdx !== null
      ? previewIdx
      : focusedIdx !== null
        ? focusedIdx
        : activeIdx >= 0
          ? activeIdx
          : Math.max(0, turns.length - 1);
  const windowStart = computeWindowStart(turns.length, windowSize, anchorIdx);
  const visibleTurns = useMemo(
    () => turns.slice(windowStart, windowStart + windowSize),
    [turns, windowStart, windowSize],
  );
  const windowMetaRef = useRef({ start: 0, size: 0 });
  windowMetaRef.current = { start: windowStart, size: windowSize };

  const animateBar = useCallback((bar: HTMLElement, d: number, instant = false) => {
    const reduced = instant || prefersReducedMotion();
    const target = d < 4 ? Math.round(widthForDist(d) * 100) / 100 : BASE_W;
    if (d < 4) bar.style.setProperty("--cn-tick-dist", d.toFixed(2));
    else bar.style.removeProperty("--cn-tick-dist");

    const map = animsRef.current;
    const rec = map.get(bar);
    if (reduced || typeof bar.animate !== "function") {
      if (rec?.anim) {
        try { rec.anim.cancel(); } catch {}
      }
      if (target === BASE_W) {
        bar.style.width = "";
        map.delete(bar);
      } else {
        bar.style.width = `${target}px`;
        map.set(bar, { anim: null, from: target, to: target });
      }
      return;
    }

    if (rec && Math.abs(rec.to - target) < 0.05) return;
    const from = liveWidth(rec);
    if (rec?.anim) {
      try { rec.anim.cancel(); } catch {}
    }

    if (Math.abs(from - target) < 0.05) {
      if (target === BASE_W) {
        bar.style.width = "";
        map.delete(bar);
      } else {
        bar.style.width = `${target}px`;
        map.set(bar, { anim: null, from: target, to: target });
      }
      return;
    }

    const anim = bar.animate([{ width: `${from}px` }, { width: `${target}px` }], {
      duration: 100,
      easing: EASE,
      fill: "forwards",
    });
    const nextRec: AnimRec = { anim, from, to: target };
    map.set(bar, nextRec);
    if (target === BASE_W) {
      anim.onfinish = () => {
        if (map.get(bar)?.anim === anim) {
          try { anim.cancel(); } catch {}
          bar.style.width = "";
          map.delete(bar);
        }
      };
    }
  }, []);

  const applyWave = useCallback(
    (floatGlobalIdx: number | null, instant = false) => {
      hoverFloatRef.current = floatGlobalIdx;
      const { start, size } = windowMetaRef.current;
      const list = turnsRef.current;
      for (let slot = 0; slot < size; slot++) {
        const idx = start + slot;
        const turn = list[idx];
        if (!turn) continue;
        const bar = barRefs.current.get(turn.id);
        if (!bar) continue;
        const d = floatGlobalIdx === null ? 4 : Math.abs(idx - floatGlobalIdx);
        animateBar(bar, d, instant);
      }
    },
    [animateBar],
  );

  const showPreview = useCallback((next: number | null) => {
    const prev = previewIdxRef.current;
    if (next === prev) return;
    setRetargeted(next !== null && prev !== null && next !== prev);
    previewIdxRef.current = next;
    setPreviewIdx(next);
  }, []);

  const positionPreview = useCallback((idx: number | null) => {
    const posEl = prevPosRef.current;
    const clipEl = clipRef.current;
    const stageEl = railRef.current?.parentElement;
    if (idx === null || !posEl || !clipEl || !stageEl) return;
    const { start, size } = windowMetaRef.current;
    const slot = Math.max(0, Math.min(size - 1, idx - start));
    const stageRect = stageEl.getBoundingClientRect();
    const baseTop = trackRef.current ? trackRef.current.getBoundingClientRect().top : clipEl.getBoundingClientRect().top + PAD_Y;
    const tickY = baseTop - stageRect.top + (slot + 0.5) * PITCH_PX;
    const cardH = prevCardRef.current?.offsetHeight || 72;
    const maxY = Math.max(8, stageRect.height - cardH - 8);
    const y = Math.max(8, Math.min(maxY, Math.round(tickY - cardH / 2)));
    posEl.style.setProperty("--cn-prev-y", `${y}px`);
  }, []);

  const scrollToTurn = useCallback(
    (idx: number, mode: "click" | "scrub") => {
      const feed = feedRef.current;
      const turn = turnsRef.current[idx];
      if (!feed || !turn) return;
      // Unpin before starting navigation so streaming cannot cancel an upward jump.
      unpinFeed(feed);
      const feedRect = feed.getBoundingClientRect();
      const turnRect = turn.el.getBoundingClientRect();
      const top = Math.max(0, feed.scrollTop + (turnRect.top - feedRect.top) - 16);
      const behavior: ScrollBehavior = mode === "scrub" || prefersReducedMotion() ? "auto" : "smooth";
      feed.scrollTo({ top, behavior });
      setActiveIdx(idx);
      if (mode === "click") {
        if (flashTimerRef.current) {
          flashTimerRef.current.el.classList.remove("cn-turn-flash");
          window.clearTimeout(flashTimerRef.current.t);
        }
        turn.el.classList.remove("cn-turn-flash");
        void turn.el.offsetWidth;
        turn.el.classList.add("cn-turn-flash");
        const el = turn.el;
        const t = window.setTimeout(() => {
          el.classList.remove("cn-turn-flash");
          if (flashTimerRef.current?.el === el) flashTimerRef.current = null;
        }, 1100);
        flashTimerRef.current = { el, t };
      }
    },
    [feedRef],
  );

  // Reset transient state when switching threads or watched session tabs.
  useEffect(() => {
    cancelAnimationFrame(dragRafRef.current);
    dragRafRef.current = 0;
    pendingDragIdxRef.current = null;
    if (trackAnimRef.current) {
      try { trackAnimRef.current.anim.cancel(); } catch {}
      trackAnimRef.current = null;
    }
    setPreviewIdx(null);
    previewIdxRef.current = null;
    setRetargeted(false);
    setFocusedIdx(null);
    setDragging(false);
    hoverFloatRef.current = null;
    dragRef.current = null;
    clickLockRef.current = null;
    prevWindowRef.current = { thread: threadKey, start: 0 };
  }, [threadKey]);

  // Drop focus and preview when the gutter shrinks below the hysteresis hide threshold.
  useEffect(() => {
    if (!tight) return;
    if (railRef.current?.contains(document.activeElement)) {
      (document.activeElement as HTMLElement | null)?.blur();
    }
    setFocusedIdx(null);
    applyWave(null, true);
    showPreview(null);
  }, [tight, applyWave, showPreview]);

  // Observe feed mutations, active scroll position, stage height, and left gutter width.
  useEffect(() => {
    const feed = feedRef.current;
    if (!feed) return;
    const stage = feed.parentElement;

    const measureStage = (list: Turn[]) => {
      const box = stage || feed;
      const stageRect = box.getBoundingClientRect();
      const hCap = Math.min(stageRect.height * 0.5, 320);
      const slots = Math.max(2, Math.min(MAX_SLOTS, Math.floor((hCap - PAD_Y * 2) / PITCH_PX)));
      setMaxSlots((prev) => (prev === slots ? prev : slots));

      const sample = list[0]?.el;
      let gutter = 0;
      if (sample) {
        gutter = Math.round(sample.getBoundingClientRect().left - stageRect.left);
      } else {
        const cs = window.getComputedStyle(feed);
        const pl = Number.parseFloat(cs.paddingLeft) || 0;
        const pr = Number.parseFloat(cs.paddingRight) || 0;
        const inner = Math.max(0, stageRect.width - pl - pr);
        gutter = Math.round(pl + Math.max(0, (inner - 740) / 2));
      }
      setTight((prev) => (prev ? gutter < 56 : gutter < 52));
    };

    const syncActive = (list: Turn[]) => {
      if (dragRef.current?.dragging) return;
      if (!list.length) {
        setActiveIdx(-1);
        return;
      }
      const fRect = feed.getBoundingClientRect();
      const anchor = fRect.top + Math.min(180, fRect.height * 0.28);
      let idx = 0;
      for (let i = 0; i < list.length; i++) {
        if (list[i].el.getBoundingClientRect().top <= anchor) idx = i;
        else break;
      }
      if (feed.scrollHeight - feed.scrollTop - feed.clientHeight < 28) idx = list.length - 1;
      setActiveIdx((prev) => (prev === idx ? prev : idx));
    };

    let mutRaf = 0;
    const scan = () => {
      cancelAnimationFrame(mutRaf);
      mutRaf = requestAnimationFrame(() => {
        const list = collectTurns(feed);
        turnsRef.current = list;
        setTurns(list);
        measureStage(list);
        syncActive(list);
      });
    };

    let scrollRaf = 0;
    const onScroll = () => {
      cancelAnimationFrame(scrollRaf);
      scrollRaf = requestAnimationFrame(() => syncActive(turnsRef.current));
    };

    scan();
    feed.addEventListener("scroll", onScroll, { passive: true });
    const mo = new MutationObserver(scan);
    mo.observe(feed, { childList: true, subtree: true, attributes: true, attributeFilter: ["data-turn-status", "data-turn-reply", "data-turn-steps"] });
    const ro = new ResizeObserver(() => {
      measureStage(turnsRef.current);
      syncActive(turnsRef.current);
      if (previewIdxRef.current !== null) positionPreview(previewIdxRef.current);
    });
    ro.observe(feed);
    if (stage && stage !== feed) ro.observe(stage);

    return () => {
      cancelAnimationFrame(mutRaf);
      cancelAnimationFrame(scrollRaf);
      cancelAnimationFrame(dragRafRef.current);
      dragRafRef.current = 0;
      pendingDragIdxRef.current = null;
      feed.removeEventListener("scroll", onScroll);
      mo.disconnect();
      ro.disconnect();
    };
  }, [feedRef, threadKey, positionPreview]);

  // Clean up any active flash timer on unmount.
  useEffect(() => {
    return () => {
      if (flashTimerRef.current) {
        flashTimerRef.current.el.classList.remove("cn-turn-flash");
        window.clearTimeout(flashTimerRef.current.t);
      }
    };
  }, []);

  // Animate overlapping 31-slot shifts while preserving any mid-flight track offset.
  useLayoutEffect(() => {
    const prev = prevWindowRef.current;
    const delta = prev.thread === threadKey ? windowStart - prev.start : 0;
    prevWindowRef.current = { thread: threadKey, start: windowStart };
    const track = trackRef.current;
    if (delta !== 0 && track && !prefersReducedMotion() && typeof track.animate === "function") {
      const curY = liveTrackOffset(trackAnimRef.current);
      if (trackAnimRef.current) {
        try { trackAnimRef.current.anim.cancel(); } catch {}
        trackAnimRef.current = null;
      }
      if (Math.abs(delta) < windowSize) {
        const maxShift = windowSize * PITCH_PX;
        const fromY = Math.max(-maxShift, Math.min(maxShift, curY + delta * PITCH_PX));
        const anim = track.animate(
          [{ transform: `translateY(${fromY}px)` }, { transform: "translateY(0px)" }],
          { duration: 150, easing: EASE },
        );
        trackAnimRef.current = { anim, fromY };
        anim.onfinish = () => {
          if (trackAnimRef.current?.anim === anim) trackAnimRef.current = null;
        };
      }
    }
    if (hoverFloatRef.current !== null) applyWave(hoverFloatRef.current, true);
    if (previewIdxRef.current !== null) positionPreview(previewIdxRef.current);
    if (pendingFocusIdxRef.current !== null && !tight) {
      const target = turnsRef.current[pendingFocusIdxRef.current];
      pendingFocusIdxRef.current = null;
      if (target) btnRefs.current.get(target.id)?.focus();
    }
  }, [windowStart, windowSize, threadKey, tight, applyWave, positionPreview]);

  useLayoutEffect(() => {
    if (previewIdx !== null) positionPreview(previewIdx);
  }, [previewIdx, visibleTurns, positionPreview]);

  const mapPointer = useCallback((clientY: number, dragStart?: { startY: number; startIdx: number } | null) => {
    const clipEl = clipRef.current;
    const list = turnsRef.current;
    const { start, size } = windowMetaRef.current;
    if (!clipEl || !list.length || !size) return null;
    const rect = clipEl.getBoundingClientRect();
    const topY = rect.top + PAD_Y;
    const botY = rect.bottom - PAD_Y;
    if (dragStart && list.length > size) {
      let floatIdx = dragStart.startIdx;
      if (clientY < dragStart.startY) {
        const span = Math.max(1, dragStart.startY - topY);
        const t = Math.max(0, Math.min(1, (dragStart.startY - clientY) / span));
        floatIdx = dragStart.startIdx * (1 - t);
      } else if (clientY > dragStart.startY) {
        const span = Math.max(1, botY - dragStart.startY);
        const t = Math.max(0, Math.min(1, (clientY - dragStart.startY) / span));
        floatIdx = dragStart.startIdx + (list.length - 1 - dragStart.startIdx) * t;
      }
      return { floatIdx, nearest: Math.round(floatIdx) };
    }
    // Use the live transformed track top so hits match visible ticks during a 150ms slide.
    const liveTop = trackRef.current ? trackRef.current.getBoundingClientRect().top : topY;
    const rawSlot = (clientY - liveTop) / PITCH_PX - 0.5;
    const clampedSlot = Math.max(0, Math.min(size - 1, rawSlot));
    const nearestSlot = Math.max(0, Math.min(size - 1, Math.round(clampedSlot)));
    return { floatIdx: start + clampedSlot, nearest: start + nearestSlot };
  }, []);

  const scheduleDragScroll = useCallback(
    (idx: number) => {
      pendingDragIdxRef.current = idx;
      if (dragRafRef.current) return;
      dragRafRef.current = requestAnimationFrame(() => {
        dragRafRef.current = 0;
        const target = pendingDragIdxRef.current;
        pendingDragIdxRef.current = null;
        if (target !== null) scrollToTurn(target, "scrub");
      });
    },
    [scrollToTurn],
  );

  const onPointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (tight) return;
    if (e.button !== 0 && e.pointerType === "mouse") return;
    const hit = mapPointer(e.clientY, null);
    if (!hit) return;
    e.preventDefault();
    clickLockRef.current = null;
    setFocusedIdx(null);
    dragRef.current = { id: e.pointerId, startY: e.clientY, startIdx: hit.nearest, dragging: false, lastIdx: hit.nearest };
    try {
      e.currentTarget.setPointerCapture(e.pointerId);
    } catch {}
    applyWave(hit.floatIdx);
    showPreview(hit.nearest);
    positionPreview(hit.nearest);
  };

  const onPointerMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (tight) return;
    const d = dragRef.current;
    if (d && d.id === e.pointerId) {
      if (!d.dragging && Math.abs(e.clientY - d.startY) >= 4) {
        d.dragging = true;
        setDragging(true);
      }
      const hit = mapPointer(e.clientY, d.dragging ? d : null);
      if (!hit) return;
      applyWave(hit.floatIdx);
      showPreview(hit.nearest);
      positionPreview(hit.nearest);
      if (d.dragging && hit.nearest !== d.lastIdx) {
        d.lastIdx = hit.nearest;
        scheduleDragScroll(hit.nearest);
      }
      return;
    }

    const lock = clickLockRef.current;
    if (lock) {
      if (Date.now() < lock.until && Math.hypot(e.clientX - lock.x, e.clientY - lock.y) < 2) return;
      clickLockRef.current = null;
    }

    const hit = mapPointer(e.clientY, null);
    if (!hit) return;
    applyWave(hit.floatIdx);
    showPreview(hit.nearest);
    positionPreview(hit.nearest);
  };

  const endPointer = (e: ReactPointerEvent<HTMLDivElement>, cancelled: boolean) => {
    const d = dragRef.current;
    if (!d || d.id !== e.pointerId) return;
    dragRef.current = null;
    try {
      if (e.currentTarget.hasPointerCapture(e.pointerId)) e.currentTarget.releasePointerCapture(e.pointerId);
    } catch {}
    const wasDragging = d.dragging;
    setDragging(false);
    if (cancelled) {
      applyWave(null);
      showPreview(null);
      return;
    }
    if (!wasDragging) {
      const hit = mapPointer(e.clientY, null);
      const idx = hit ? hit.nearest : d.lastIdx;
      clickLockRef.current = { x: e.clientX, y: e.clientY, until: Date.now() + 260 };
      scrollToTurn(idx, "click");
    } else {
      scrollToTurn(d.lastIdx, "scrub");
    }
    if (e.pointerType !== "mouse") {
      applyWave(null);
      showPreview(null);
    }
  };

  const onPointerLeave = () => {
    if (dragRef.current?.dragging) return;
    clickLockRef.current = null;
    if (focusedIdx === null) {
      applyWave(null);
      showPreview(null);
    }
  };

  const onTickFocus = (globalIdx: number) => {
    if (tight) return;
    setFocusedIdx(globalIdx);
    applyWave(globalIdx);
    showPreview(globalIdx);
    positionPreview(globalIdx);
  };

  const onTickBlur = (e: React.FocusEvent<HTMLDivElement>) => {
    if (e.currentTarget.contains(e.relatedTarget as Node | null)) return;
    setFocusedIdx(null);
    if (!dragRef.current?.dragging) {
      applyWave(null);
      showPreview(null);
    }
  };

  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    if (tight) return;
    const total = turnsRef.current.length;
    if (!total) return;
    const cur = focusedIdx ?? (activeIdx >= 0 ? activeIdx : total - 1);
    let next: number | null = null;
    if (e.key === "ArrowUp") next = Math.max(0, cur - 1);
    else if (e.key === "ArrowDown") next = Math.min(total - 1, cur + 1);
    else if (e.key === "Home") next = 0;
    else if (e.key === "End") next = total - 1;
    else if (e.key === "Escape") {
      e.preventDefault();
      (document.activeElement as HTMLElement | null)?.blur();
      setFocusedIdx(null);
      applyWave(null);
      showPreview(null);
      return;
    } else if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      scrollToTurn(cur, "click");
      return;
    }
    if (next === null || next === cur) return;
    e.preventDefault();
    setFocusedIdx(next);
    const { start, size } = windowMetaRef.current;
    if (next < start || next >= start + size) {
      pendingFocusIdxRef.current = next;
    } else {
      const target = turnsRef.current[next];
      if (target) btnRefs.current.get(target.id)?.focus();
    }
  };

  if (turns.length < 2) return null;

  const rovingIdx =
    focusedIdx !== null && focusedIdx >= windowStart && focusedIdx < windowStart + windowSize
      ? focusedIdx
      : activeIdx >= windowStart && activeIdx < windowStart + windowSize
        ? activeIdx
        : windowStart + windowSize - 1;
  const previewTurn = previewIdx !== null ? turns[previewIdx] || null : null;
  const pillText = previewTurn ? statusPillLabel(previewTurn.status) : "";

  return (
    <>
      <div
        ref={railRef}
        className={`cn-jump-rail${tight ? " is-tight" : ""}${dragging ? " is-dragging" : ""}`}
        role="toolbar"
        aria-label="Jump to turn"
        aria-orientation="vertical"
        aria-hidden={tight || undefined}
        onPointerDown={onPointerDown}
        onPointerMove={onPointerMove}
        onPointerUp={(e) => endPointer(e, false)}
        onPointerCancel={(e) => endPointer(e, true)}
        onPointerLeave={onPointerLeave}
        onBlur={onTickBlur}
        onKeyDown={onKeyDown}
      >
        <div ref={clipRef} className={`cn-jump-clip${tight ? " is-tight" : ""}`}>
          <div ref={trackRef} className="cn-jump-track">
            {visibleTurns.map((turn, slot) => {
              const globalIdx = windowStart + slot;
              const isAct = globalIdx === activeIdx;
              const label = `Turn ${globalIdx + 1}: ${turn.prompt}`;
              return (
                <button
                  key={turn.id}
                  ref={(el) => {
                    if (el) btnRefs.current.set(turn.id, el);
                    else btnRefs.current.delete(turn.id);
                  }}
                  type="button"
                  className="cn-tick-hit"
                  disabled={tight}
                  tabIndex={tight ? -1 : globalIdx === rovingIdx ? 0 : -1}
                  aria-label={label}
                  aria-pressed={isAct}
                  onFocus={() => onTickFocus(globalIdx)}
                  onClick={(e) => {
                    if (!tight && e.detail === 0) scrollToTurn(globalIdx, "click");
                  }}
                >
                  <span
                    ref={(el) => {
                      if (el) barRefs.current.set(turn.id, el);
                      else barRefs.current.delete(turn.id);
                    }}
                    className={`cn-tick-bar st-${turn.status}${isAct ? " is-active" : ""}`}
                    aria-hidden="true"
                  />
                </button>
              );
            })}
          </div>
        </div>
      </div>
      {previewTurn && previewIdx !== null && !tight && (
        <div
          ref={prevPosRef}
          className="cn-jump-prev-pos"
          data-retargeted={retargeted ? "true" : "false"}
          role="tooltip"
        >
          <div ref={prevCardRef} className="cn-jump-prev">
            <div className="cn-jump-prev-title">{previewTurn.prompt}</div>
            {previewTurn.reply && <div className="cn-jump-prev-reply">{previewTurn.reply}</div>}
            <div className="cn-jump-prev-meta">
              <span className="cn-jump-prev-num">#{previewIdx + 1}</span>
              {previewTurn.time && <span className="cn-jump-prev-time">{previewTurn.time}</span>}
              {previewTurn.steps > 0 && (
                <span className="cn-jump-prev-steps">
                  {previewTurn.steps} {previewTurn.steps === 1 ? "step" : "steps"}
                </span>
              )}
              {pillText && <span className={`cn-jump-prev-st st-${previewTurn.status}`}>{pillText}</span>}
            </div>
          </div>
        </div>
      )}
    </>
  );
}
