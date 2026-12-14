import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toMs, type OItem } from "../../api/orch";

export type Pending = { id: string; text: string; at: number; queued: boolean };

const norm = (s: string) => s.replace(/\s+/g, " ").trim();
let pendingSeq = 0;

// Messages sent from here until the transcript shows them; the iOS app has the same rule.
export function usePendingSends(items: OItem[] | undefined, reset: string) {
  const [list, setList] = useState<Pending[]>([]);
  useEffect(() => setList([]), [reset]);
  useEffect(() => {
    if (!list.length || !items) return;
    const users = items.filter((i) => i.kind === "user");
    // Each transcript message clears one bubble, so two quick "continue" sends keep the second.
    const used = new Set<OItem>();
    const left = list.filter((p) => {
      const u = users.find((u) => !used.has(u) && toMs(u.startedAt) >= p.at - 120_000 && norm(u.text || "").startsWith(norm(p.text)));
      if (u) used.add(u);
      return !u;
    });
    if (left.length !== list.length) setList(left);
  }, [items, list]);
  const add = (text: string, queued: boolean): string | undefined => {
    if (!text.trim() || /^[/!]/.test(text.trim())) return undefined;
    const id = `p${Date.now()}-${++pendingSeq}`;
    setList((l) => [...l, { id, text, at: Date.now(), queued }]);
    return id;
  };
  const drop = (id: string) => setList((l) => l.filter((p) => p.id !== id));
  const dropQueued = () => setList((l) => l.filter((p) => !p.queued));
  const dropQueuedText = (text: string) => {
    const want = norm(text);
    setList((l) => {
      const idx = l.findIndex((p) => p.queued && norm(p.text) === want);
      return idx < 0 ? l : [...l.slice(0, idx), ...l.slice(idx + 1)];
    });
  };
  return { list, add, drop, dropQueued, dropQueuedText };
}

export function PendingBubbles({ list, drop }: { list: Pending[]; drop: (id: string) => void }) {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!list.length) return;
    const t = setInterval(() => setNow(Date.now()), 5000);
    return () => clearInterval(t);
  }, [list.length]);
  return (
    <>
      {list.map((p) => {
        const late = now - p.at > (p.queued ? 600_000 : 90_000);
        const st = late ? "Not in the transcript yet." : p.queued ? "Queued · sends next turn" : "Sent. Waiting for the transcript…";
        return (
          <div key={p.id} className="wu-wrap wpend">
            <div className="wu">{p.text}</div>
            <div className={`wmeta wmeta-u ${late ? "wpend-late" : ""}`} role="status">
              {st}
              <button className="btn sm ghost" onClick={() => drop(p.id)} aria-label="Hide this message">Hide</button>
            </div>
          </div>
        );
      })}
    </>
  );
}

const readSeen = (sk: string) => {
  try {
    return Number(localStorage.getItem(sk)) || 0;
  } catch {
    return 0;
  }
};

export interface NewMarkState {
  mark: string;
  showJump: boolean;
  onSawNew: () => void;
  onJumpNew: () => void;
}

// The "New" line: the first agent item after the last time this chat was read to the bottom.
export function useNewMark(key: string, items: OItem[] | undefined, atBottom: boolean): NewMarkState {
  const sk = "chat.seen:" + key;
  const [visit, setVisit] = useState(() => ({
    key,
    seenAtOpen: readSeen(sk),
    openLast: 0,
    leftBottom: false,
    sawUnread: false,
    jumped: false,
  }));
  const prevKey = useRef(key);
  const last = useMemo(() => (items || []).reduce((m, i) => Math.max(m, toMs(i.startedAt)), 0), [items]);

  // Reset visit state in an effect when key changes (never setState during render).
  useEffect(() => {
    if (prevKey.current === key) return;
    prevKey.current = key;
    setVisit({ key, seenAtOpen: readSeen("chat.seen:" + key), openLast: 0, leftBottom: false, sawUnread: false, jumped: false });
  }, [key]);

  useEffect(() => {
    if (!last) return;
    setVisit((v) => (v.key === key && !v.openLast ? { ...v, openLast: last } : v));
  }, [key, last]);

  useEffect(() => {
    if (!atBottom) setVisit((v) => (v.key === key && !v.leftBottom ? { ...v, leftBottom: true } : v));
  }, [atBottom, key]);

  useEffect(() => {
    if (!atBottom || !last) return;
    try {
      if (last > readSeen(sk)) localStorage.setItem(sk, String(last));
    } catch {
      /* storage blocked: the line still shows for this visit */
    }
  }, [atBottom, last, sk]);

  // Clear only after the user views the unread range and settles back at bottom.
  useEffect(() => {
    if (!atBottom || !visit.seenAtOpen || !visit.sawUnread) return;
    const t = window.setTimeout(() => {
      setVisit((v) => (v.key === key && v.sawUnread && v.seenAtOpen ? { ...v, seenAtOpen: 0 } : v));
    }, 350);
    return () => window.clearTimeout(t);
  }, [atBottom, visit.sawUnread, visit.seenAtOpen, key]);

  const mark = useMemo(() => {
    if (visit.key !== key || !visit.seenAtOpen || !visit.openLast || !items) return "";
    const first = [...items]
      .sort((a, b) => toMs(a.startedAt) - toMs(b.startedAt))
      .find((i) => i.kind !== "user" && toMs(i.startedAt) > visit.seenAtOpen && toMs(i.startedAt) <= visit.openLast);
    return first ? first.runId || "_" : "";
  }, [items, key, visit.key, visit.seenAtOpen, visit.openLast]);

  const onSawNew = useCallback(() => {
    setVisit((v) => (v.key === key && v.leftBottom && !v.sawUnread ? { ...v, sawUnread: true } : v));
  }, [key]);

  const onJumpNew = useCallback(() => {
    setVisit((v) => (v.key === key ? { ...v, leftBottom: true, sawUnread: true, jumped: true } : v));
  }, [key]);

  return { mark, showJump: !!mark && !visit.jumped, onSawNew, onJumpNew };
}

// "Since you left": turns, files changed and errors from the New line down.
export function sinceText(items: OItem[] | undefined, mark: string): string {
  if (!items || !mark) return "";
  const sorted = [...items].sort((a, b) => toMs(a.startedAt) - toMs(b.startedAt));
  const i = sorted.findIndex((x) => (x.runId || "_") === mark);
  if (i < 0) return "";
  const after = sorted.slice(i);
  const turns = new Set(after.map((x) => x.runId)).size;
  const files = new Set(after.flatMap((x) => (x.files || []).map((f) => f.path))).size;
  const errs = after.filter((x) => x.kind === "error" || x.status === "failed" || (x.exitCode !== undefined && x.exitCode !== 0)).length;
  const n = (k: number, one: string) => `${k} ${one}${k === 1 ? "" : "s"}`;
  return [n(turns, "turn"), files ? n(files, "file") + " changed" : "", errs ? n(errs, "error") : ""].filter(Boolean).join(" · ");
}

export const NewLine = ({ since }: { since?: string }) => (
  <div className="wnewline" role="separator" aria-label={since ? `New since you left: ${since}` : "New messages"}>
    <span>{since ? `New since you left · ${since}` : "New"}</span>
  </div>
);
