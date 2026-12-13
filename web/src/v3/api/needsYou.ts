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
// Keys answered on this page: a read that started before the answer must not bring the card back.
const dropped = new Map<string, number>();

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
    for (const [k, at] of dropped) if (t0 - at > 30_000) dropped.delete(k);
    const items = (d.items || []).filter((i) => !((dropped.get(i.key) ?? 0) > t0));
    const sig = (l: NeedsYouItem[]) => l.map((i) => `${i.key}:${i.answerable ? 1 : 0}:${i.question?.step ?? ""}:${i.question?.sentAt ?? ""}:${i.message ?? ""}:${i.promptKey ?? ""}`).join("|");
    if (st.status !== "ok" || st.error || sig(items) !== sig(st.items)) emit({ items, count: items.length < (d.items || []).length ? items.length : (d.count ?? items.length), status: "ok", error: "" });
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
    const onVis = () => !document.hidden && void refreshNeedsYou();
    document.addEventListener("visibilitychange", onVis);
    stopTimer = () => {
      window.clearInterval(t);
      document.removeEventListener("visibilitychange", onVis);
    };
    offLive = onLiveEvent((e) => {
      if ((e as { kind: string }).kind === "needs-you" && !document.hidden) void refreshNeedsYou();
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

/** Drops one item at once, for example after an answer, until the next read confirms it. */
export function dropNeedsYou(key: string) {
  dropped.set(key, Date.now());
  if (!st.items.some((i) => i.key === key)) return;
  const items = st.items.filter((i) => i.key !== key);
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
