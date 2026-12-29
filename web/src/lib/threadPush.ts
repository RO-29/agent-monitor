// The daemon sends {kind:"thread", id, parts} when an open watched thread changes; polls then slow to a safety read.
import { onLiveEvent, threadPushOn } from "./ws";

export { threadPushOn };
export type ThreadPart = "items" | "queue" | "question" | "children";

/** Safety read interval while push is on. */
export const PUSHED_POLL_MS = 20_000;

/** Calls fn when the daemon reports a change in one of parts for any of ids (on machine, or here), at most once per gap ms (the last change always runs). */
export function onThreadChange(ids: (string | undefined)[], parts: ThreadPart[], fn: () => void, gap = 500, machine?: string): () => void {
  const want = new Set(ids.filter(Boolean));
  let last = 0;
  let timer = 0;
  const fire = () => {
    timer = 0;
    last = Date.now();
    fn();
  };
  const off = onLiveEvent((e) => {
    const ev = e as { kind: string; id?: string; machine?: string; parts?: string[] };
    // A peer's thread comes through this daemon's relay with its machine name.
    if (ev.kind !== "thread" || !ev.id || !want.has(ev.id) || (ev.machine || "") !== (machine || "") || !ev.parts?.some((p) => parts.includes(p as ThreadPart))) return;
    const wait = last + gap - Date.now();
    if (wait <= 0) fire();
    else if (!timer) timer = window.setTimeout(fire, wait);
  });
  return () => {
    off();
    window.clearTimeout(timer);
  };
}

/** everyVisible, except that while push is on it runs at most every pushedMs. */
export function pollUnlessPushed(fn: () => void, ms: number, pushedMs = PUSHED_POLL_MS, machine?: string): () => void {
  let last = 0;
  const run = () => {
    if (document.hidden) return;
    if (threadPushOn(machine) && Date.now() - last < pushedMs) return;
    last = Date.now();
    fn();
  };
  const t = window.setInterval(run, ms);
  const onVis = () => {
    if (!document.hidden) {
      last = Date.now();
      fn();
    }
  };
  document.addEventListener("visibilitychange", onVis);
  return () => {
    window.clearInterval(t);
    document.removeEventListener("visibilitychange", onVis);
  };
}
