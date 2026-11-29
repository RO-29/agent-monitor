// A timer that skips hidden tabs and runs once at once when the tab shows again, so background tabs cost nothing.
export function everyVisible(fn: () => void, ms: number): () => void {
  const t = window.setInterval(() => !document.hidden && fn(), ms);
  const onVis = () => !document.hidden && fn();
  document.addEventListener("visibilitychange", onVis);
  return () => {
    window.clearInterval(t);
    document.removeEventListener("visibilitychange", onVis);
  };
}

/** Runs fn now, or when the tab next shows if it is hidden. */
export function whenVisible(fn: () => void) {
  if (!document.hidden) return fn();
  const on = () => {
    if (document.hidden) return;
    document.removeEventListener("visibilitychange", on);
    fn();
  };
  document.addEventListener("visibilitychange", on);
}
