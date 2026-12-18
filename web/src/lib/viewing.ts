// Tells the daemon which thread this tab shows while the tab is visible, so a finished turn there does not push.
import { useEffect } from "react";
import { onLiveEvent } from "./ws";

const client = (() => {
  try {
    const k = "am.viewClient";
    let v = sessionStorage.getItem(k);
    if (!v) sessionStorage.setItem(k, (v = "tab-" + Math.random().toString(36).slice(2, 10)));
    return v;
  } catch {
    return "tab-" + Math.random().toString(36).slice(2, 10);
  }
})();

// Reports go out one at a time, so an empty report from a closing page can never land after the next page's list.
let chain: Promise<unknown> = Promise.resolve();
let clearTimer = 0;
const active = new Map<symbol, string[]>();
let heartbeat = 0;
let offLive: (() => void) | undefined;

const post = (ids: string[]) =>
  (chain = chain.then(() =>
    fetch("/api/viewing", { method: "POST", credentials: "same-origin", keepalive: true, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ client, ids }) }).catch(() => {}),
  ));
const send = (ids: string[]) => {
  window.clearTimeout(clearTimer);
  // A page that closes and opens another at once must not clear the new report: wait a moment first.
  if (!ids.length) clearTimer = window.setTimeout(() => void post([]), 400);
  else void post(ids);
};

function unionIds(): string[] {
  const seen = new Set<string>();
  for (const list of active.values()) {
    for (const id of list) if (id) seen.add(id);
  }
  return [...seen];
}

function report() {
  send(document.hidden ? [] : unionIds());
}

function syncListeners() {
  if (active.size > 0 && !heartbeat) {
    heartbeat = window.setInterval(() => !document.hidden && report(), 30_000);
    document.addEventListener("visibilitychange", report);
    window.addEventListener("focus", report);
    offLive = onLiveEvent((e) => {
      if (document.hidden) return;
      const k = (e as { kind: string; threads?: boolean }).kind;
      if (k === "snapshot" || k === "wake" || (k === "needs-you" && (e as { threads?: boolean }).threads)) report();
    });
  } else if (active.size === 0 && heartbeat) {
    window.clearInterval(heartbeat);
    heartbeat = 0;
    document.removeEventListener("visibilitychange", report);
    window.removeEventListener("focus", report);
    offLive?.();
    offLive = undefined;
  }
}

export function useViewing(ids: (string | undefined)[]) {
  const key = ids.filter(Boolean).join("|");
  useEffect(() => {
    const list = key ? key.split("|") : [];
    if (!list.length) return;
    const token = Symbol();
    active.set(token, list);
    syncListeners();
    report();
    return () => {
      active.delete(token);
      syncListeners();
      report();
    };
  }, [key]);
}
