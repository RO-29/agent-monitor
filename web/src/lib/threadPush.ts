// The daemon sends {kind:"thread", id, parts} when an open watched thread changes; polls then slow to a safety read.
import { onLiveEvent, threadPushOn } from "./ws";

export { threadPushOn };
export type ThreadPart = "items" | "queue" | "question";

/** Safety read interval while push is on. */
export const PUSHED_POLL_MS = 20_000;

/** Calls fn when the daemon reports a change in one of parts for any of ids, at most once per gap ms (the last change always runs). */
export function onThreadChange(ids: (string | undefined)[], parts: ThreadPart[], fn: () => void, gap = 500): () => void {
  const want = new Set(ids.filter(Boolean));
  let last = 0;
  let timer = 0;
  const fire = () => {
    timer = 0;
    last = Date.now();
    fn();
  };
  const off = onLiveEvent((e) => {
    const ev = e as { kind: string; id?: string; parts?: string[] };
    if (ev.kind !== "thread" || !ev.id || !want.has(ev.id) || !ev.parts?.some((p) => parts.includes(p as ThreadPart))) return;
    const wait = last + gap - Date.now();
    if (wait <= 0) fire();
    else if (!timer) timer = window.setTimeout(fire, wait);
  });
  return () => {
    off();
    window.clearTimeout(timer);
  };
}

/** everyVisible, except that while push is on it runs at most every PUSHED_POLL_MS. */
export function pollUnlessPushed(fn: () => void, ms: number): () => void {
  let last = 0;
  const run = () => {
    if (document.hidden) return;
    if (threadPushOn() && Date.now() - last < PUSHED_POLL_MS) return;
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
