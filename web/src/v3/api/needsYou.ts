// GET /api/needs-you: the one list of things that wait for the user. Every count and list on the web reads it.
import { useEffect, useSyncExternalStore } from "react";
import type { PermissionRequest } from "../../api/types";
import { mockWanted, type OHostPrompt } from "./orch";
import type { TermQuestion } from "./p7";
import type { Approval } from "./types";
import { onLiveEvent, liveConnected } from "../../lib/ws";

export type NeedsYouKind = "approval" | "mcp" | "question" | "prompt" | "error";
export interface NeedsYouItem {
  kind: NeedsYouKind;
  key: string;
  sessionId?: string;
  threadId?: string;
  agent?: string;
  cwd?: string;
  title?: string;
  subagent?: string;
  subagentSessionId?: string;
  queueIndex?: number;
  queueTotal?: number;
  at: number;
  answerable: boolean;
  why?: string;
  approval?: Approval;
  mcp?: PermissionRequest & { risk?: Approval["risk"]; riskReason?: string };
  question?: TermQuestion;
  message?: string;
  promptKey?: string;
  /** A menu on the terminal screen: answer with one of its options. */
  menu?: OHostPrompt;
}
export interface NeedsYouState {
  items: NeedsYouItem[];
  count: number;
  status: "loading" | "ok" | "error";
  error: string;
  version: number;
}

let st: NeedsYouState = { items: [], count: 0, status: "loading", error: "", version: 0 };
const subs = new Set<() => void>();
let users = 0;
let fastUsers = 0;
let paused = 0;
let armedEvery = 0;
let stopTimer: (() => void) | undefined;
let inflight = false;
let again = false;
let offLive: (() => void) | undefined;
// Answered items stay suppressed for up to 8s or until the server clears or advances promptKey.
interface DroppedEntry {
  at: number;
  until: number;
  promptKey?: string;
}
const dropped = new Map<string, DroppedEntry>();
const DROP_TTL_MS = 8000;
const isCursorWaitPK = (promptKey?: string) => !!promptKey?.startsWith("cursor-wait:");
const dropId = (key: string, promptKey?: string) => (isCursorWaitPK(promptKey) ? `pk:${promptKey}` : `k:${key}`);

const emit = (n: Partial<NeedsYouState>) => {
  st = { ...st, ...n, version: st.version + 1 };
  subs.forEach((f) => f());
};

/** Reads the list now; a call during a read queues one more read. */
export async function refreshNeedsYou(): Promise<void> {
  if (inflight) {
    again = true;
    return;
  }
  inflight = true;
  const t0 = Date.now();
  try {
    if (mockWanted()) return emit({ items: [], count: 0, status: "ok", error: "" });
    const r = await fetch("/api/needs-you", { cache: "no-store", credentials: "same-origin" });
    if (!r.ok) throw new Error(`HTTP ${r.status}`);
    const d = (await r.json()) as { items?: NeedsYouItem[]; count?: number };
    const now = Date.now();
    const raw = d.items || [];
    const byId = new Map(raw.map((i) => [dropId(i.key, i.promptKey), i]));
    for (const [k, entry] of dropped) {
      const cur = byId.get(k);
      if (now >= entry.until) dropped.delete(k);
      else if (!cur && t0 >= entry.at) dropped.delete(k);
      else if (cur && entry.promptKey && cur.promptKey && cur.promptKey !== entry.promptKey) dropped.delete(k);
    }
    const items = raw.filter((i) => {
      const entry = dropped.get(dropId(i.key, i.promptKey));
      if (!entry || now >= entry.until) return true;
      if (entry.promptKey && i.promptKey && entry.promptKey !== i.promptKey) return true;
      return false;
    });
    const sig = (l: NeedsYouItem[]) =>
      l
        .map(
          (i) =>
            `${i.key}:${i.answerable ? 1 : 0}:${i.question?.step ?? ""}:${i.question?.sentAt ?? ""}:${i.message ?? ""}:${i.promptKey ?? ""}:${i.subagent ?? ""}:${i.subagentSessionId ?? ""}:${i.queueIndex ?? ""}/${i.queueTotal ?? ""}`,
        )
        .join("|");
    if (st.status !== "ok" || st.error || sig(items) !== sig(st.items)) emit({ items, count: items.length < raw.length ? items.length : (d.count ?? items.length), status: "ok", error: "" });
  } catch (e) {
    // A failed read keeps the last list, so a short daemon hiccup does not empty every badge; error marks it as old.
    if (!st.error) emit({ status: st.status === "ok" ? "ok" : "error", error: (e as Error).message });
  } finally {
    inflight = false;
    if (again) {
      again = false;
      void refreshNeedsYou();
    }
  }
}

// The daemon sends "needs-you" when the list changes; the timer is a fallback and runs fast only while the socket is down.
function arm() {
  const want = users > 0 && paused === 0 ? (fastUsers > 0 ? 2000 : 3000) : 0;
  if (want === armedEvery) return;
  stopTimer?.();
  offLive?.();
  stopTimer = offLive = undefined;
  armedEvery = want;
  if (want > 0) {
    void refreshNeedsYou();
    let n = 0;
    const t = window.setInterval(() => {
      n++;
      if (!document.hidden && (!liveConnected() || n % 10 === 0)) void refreshNeedsYou();
    }, want);
    let lastWake = 0;
    const wakeRefresh = () => {
      if (document.hidden) return;
      const now = Date.now();
      if (now - lastWake < 300) return;
      lastWake = now;
      void refreshNeedsYou();
    };
    document.addEventListener("visibilitychange", wakeRefresh);
    stopTimer = () => {
      window.clearInterval(t);
      document.removeEventListener("visibilitychange", wakeRefresh);
    };
    offLive = onLiveEvent((e) => {
      const k = (e as { kind: string }).kind;
      if (k === "needs-you" && !document.hidden) void refreshNeedsYou();
      else if (k === "snapshot" || k === "wake") wakeRefresh();
    });
  }
}

/** The shared list: read on each change event, and every 3 s (2 s with fast) while the socket is down. */
export function useNeedsYou(opts: { fast?: boolean; paused?: boolean } = {}): NeedsYouState {
  const { fast = false, paused: off = false } = opts;
  useEffect(() => {
    users++;
    if (fast) fastUsers++;
    arm();
    return () => {
      users--;
      if (fast) fastUsers--;
      arm();
    };
  }, [fast]);
  useEffect(() => {
    if (!off) return;
    paused++;
    arm();
    return () => {
      paused--;
      arm();
    };
  }, [off]);
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => void subs.delete(f);
    },
    () => st,
  );
}

/** Drops one item at once after an answer, suppressing resurrection until cleared or 8s elapses. */
export function dropNeedsYou(key: string, promptKey?: string) {
  const now = Date.now();
  const cur = isCursorWaitPK(promptKey) ? st.items.find((i) => i.promptKey === promptKey) : st.items.find((i) => i.key === key);
  // If a newer prompt already replaced the answered one under the same key, do not drop or suppress it.
  if (promptKey && cur?.promptKey && cur.promptKey !== promptKey) return;
  const pk = promptKey ?? cur?.promptKey;
  dropped.set(dropId(key, pk), { at: now, until: now + DROP_TTL_MS, promptKey: pk });
  if (!cur) return;
  const items = st.items.filter((i) => i !== cur);
  emit({ items, count: items.length });
}

export const sessionKey = (i: NeedsYouItem) => {
  const sid = i.sessionId || i.mcp?.sessionId || "";
  return sid && !sid.includes(":") && i.kind === "mcp" ? `claude:${sid}` : sid;
};

/** The thread ids that hold an item, mapped the same way the thread list maps sessions. */
export function needThreadIds(items: NeedsYouItem[], threadOf: Record<string, string>, drivenRowOf: Record<string, string>): Set<string> {
  const out = new Set<string>();
  for (const i of items) {
    const d = i.approval?.drivenId || i.threadId;
    if (d) out.add(d);
    if (d && drivenRowOf[d]) out.add(drivenRowOf[d]);
    const sid = sessionKey(i);
    if (sid) out.add(threadOf[sid] || sid);
    if (i.subagentSessionId) out.add(threadOf[i.subagentSessionId] || i.subagentSessionId);
  }
  return out;
}

/** Driven threads that need you: pending hook approvals plus the needs-you items (approvals and failed threads). */
export function drivenNeedIds(items: NeedsYouItem[], approvals: Iterable<Approval>): Set<string> {
  const out = new Set<string>();
  for (const a of approvals) if (a.drivenId && a.state === "pending") out.add(a.drivenId);
  for (const i of items) {
    if (i.approval?.drivenId) out.add(i.approval.drivenId);
    if (i.threadId) out.add(i.threadId);
  }
  return out;
}
