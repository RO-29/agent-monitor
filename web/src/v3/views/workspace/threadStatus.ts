// Single canonical thread status derivation shared by chat headers, spinners, sidebar, rows and shell.
import type { Phase, Session, SessionState } from "../../../api/types";
import { toMs, type OThread } from "../../api/orch";
import type { WGroup, WRow } from "./rows";

export type ThreadStatus = "needs_action" | "waiting_reply" | "working" | "ready" | "error" | "done";

export interface StatusMeta {
  label: string;
  badgeCls: "need" | "wait" | "run" | "err" | "ok" | "mute";
  dotCls: "need" | "run" | "err" | "ready" | "done";
  group: WGroup;
}

export const STATUS_META: Record<ThreadStatus, StatusMeta> = {
  needs_action: { label: "Needs you", badgeCls: "need", dotCls: "need", group: "need" },
  waiting_reply: { label: "Waiting for reply", badgeCls: "wait", dotCls: "need", group: "need" },
  working: { label: "Working", badgeCls: "run", dotCls: "run", group: "working" },
  ready: { label: "Ready", badgeCls: "ok", dotCls: "ready", group: "ready" },
  error: { label: "Error", badgeCls: "err", dotCls: "err", group: "need" },
  done: { label: "Done", badgeCls: "mute", dotCls: "done", group: "settled" },
};

const DAY = 86_400_000;

export function startOfDay(now = Date.now()): number {
  const d = new Date(now);
  d.setHours(0, 0, 0, 0);
  return d.getTime();
}

export interface WatchedStatusInput {
  state?: SessionState;
  phase?: Phase;
  hasNeedsYou?: boolean;
  waitingReply?: boolean;
  hasError?: boolean;
  attention?: boolean;
  lastAt?: number;
  today?: number;
}

/** Canonical status for watched, local, and peer sessions; awaiting-input maps to Ready, not Needs you. */
export function watchedThreadStatus(i: WatchedStatusInput): ThreadStatus {
  const today = i.today ?? startOfDay();
  const recent = (i.lastAt ?? 0) >= today;
  const phase = i.phase;
  const st = i.state;
  const attNeed = !!i.attention && st !== "awaiting-input";
  if (i.hasNeedsYou || phase === "needs-you" || (!phase && (st === "awaiting-permission" || attNeed))) return "needs_action";
  if (i.hasError) return "error";
  if (i.waitingReply) return "waiting_reply";
  if (phase ? phase === "working" : st === "running") return "working";
  if (phase ? phase === "ready" : recent && (st === "idle" || st === "awaiting-input")) return "ready";
  return "done";
}

/** Canonical status for an orchestrator driven thread. */
export function drivenThreadStatus(
  t: OThread,
  openRequests: number,
  hasNeedsYou: boolean,
  kidState?: "need" | "working" | "ready",
  now = Date.now(),
): ThreadStatus {
  if (openRequests > 0 || hasNeedsYou || t.status === "waiting") return "needs_action";
  if (t.status === "error") return "error";
  if (t.status === "running" || t.status === "starting") return "working";
  if (kidState === "need") return "needs_action";
  if (kidState === "working") return "working";
  if ((t.snoozedUntil && toMs(t.snoozedUntil) > now) || t.settledAt || t.status === "closed") return "done";
  if (t.group === "settled") return "done";
  if (t.group === "need") return "needs_action";
  if (t.group === "working") return "working";
  if (t.group === "ready") return "ready";
  return now - toMs(t.updatedAt) > DAY ? "done" : "ready";
}

export function sessionThreadStatus(s: Session, today = startOfDay()): ThreadStatus {
  return watchedThreadStatus({ state: s.state, phase: s.phase, lastAt: s.lastActivityAt, today });
}

/** Active terminal/desktop session counted in the Shell status tooltip. */
export function isLiveSession(s: Session): boolean {
  const st = sessionThreadStatus(s);
  return st === "needs_action" || st === "waiting_reply" || st === "working" || s.state === "awaiting-input";
}

export function rowThreadStatus(r: WRow): ThreadStatus {
  if (r.threadStatus) return r.threadStatus;
  if (r.status === "Error") return "error";
  if (r.group === "need") return "needs_action";
  if (r.group === "working") return "working";
  if (r.group === "ready") return "ready";
  return "done";
}

export function statusToBucket(st: ThreadStatus, lastAt: number, today = startOfDay()): "needs-you" | "running" | "idle-today" | "done-today" | "older" {
  if (st === "needs_action" || st === "error" || st === "waiting_reply") return "needs-you";
  if (st === "working") return "running";
  if (st === "ready") return "idle-today";
  return lastAt >= today ? "done-today" : "older";
}
