// Tells the daemon which thread this tab shows while the tab is visible, so a finished turn there does not push.
import { useEffect } from "react";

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

const send = (ids: string[]) =>
  fetch("/api/viewing", { method: "POST", credentials: "same-origin", keepalive: true, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ client, ids }) }).catch(() => {});

export function useViewing(ids: (string | undefined)[]) {
  const key = ids.filter(Boolean).join("|");
  useEffect(() => {
    const list = key ? key.split("|") : [];
    if (!list.length) return;
    const report = () => void send(document.hidden ? [] : list);
    report();
    const t = window.setInterval(() => !document.hidden && report(), 30_000);
    document.addEventListener("visibilitychange", report);
    return () => {
      window.clearInterval(t);
      document.removeEventListener("visibilitychange", report);
      void send([]);
    };
  }, [key]);
}
