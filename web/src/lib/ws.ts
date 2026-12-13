// Live store: one WebSocket to /ws, mirrored into React via useSyncExternalStore.
// Holds sessions, permission requests, talk inbox, connection state, and a
// small pub/sub for trace events (segment / chapter) so any view can react.
import { useSyncExternalStore } from "react";
import type { PermissionRequest, Session, Talk, WsEvent } from "../api/types";
import { isAttention } from "./format";

export interface LiveState {
  connected: boolean;
  sessions: Map<string, Session>;
  perms: Map<string, PermissionRequest>;
  talks: Map<string, Talk>;
  version: number; // bumps on every change (cheap selector invalidation)
}

type Listener = () => void;
type EventListener = (e: WsEvent) => void;

const state: LiveState = { connected: false, sessions: new Map(), perms: new Map(), talks: new Map(), version: 0 };
const listeners = new Set<Listener>();
const eventListeners = new Set<EventListener>();
let snapshot: LiveState = { ...state };
let ws: WebSocket | null = null;
let retryTimer: number | undefined;
let retryMs = 1500;

// Coalesce bursts of session upsert/remove frames into one Map clone per microtask.
const pendingSessions = new Map<string, Session | null>();
let flushScheduled = false;

function emit() {
  state.version++;
  snapshot = { ...state, sessions: state.sessions, perms: state.perms, talks: state.talks };
  listeners.forEach((l) => l());
}

function sessionEqual(a: Session, b: Session): boolean {
  if (
    a.id !== b.id ||
    a.tool !== b.tool ||
    a.sessionId !== b.sessionId ||
    a.cwd !== b.cwd ||
    a.state !== b.state ||
    a.phase !== b.phase ||
    a.pid !== b.pid ||
    a.startedAt !== b.startedAt ||
    a.lastActivityAt !== b.lastActivityAt ||
    a.lastMessage !== b.lastMessage ||
    a.permissionMessage !== b.permissionMessage ||
    a.title !== b.title ||
    a.firstMessage !== b.firstMessage ||
    a.model !== b.model ||
    a.branch !== b.branch ||
    a.mode !== b.mode ||
    a.entrypoint !== b.entrypoint ||
    a.origin !== b.origin ||
    a.messageCount !== b.messageCount ||
    a.subagentCount !== b.subagentCount ||
    a.filesTouched !== b.filesTouched ||
    a.bgTasksCount !== b.bgTasksCount ||
    a.transcriptPath !== b.transcriptPath ||
    a.profile !== b.profile ||
    a.account !== b.account ||
    a.cliQueued !== b.cliQueued ||
    a.transcriptMissing !== b.transcriptMissing
  ) {
    return false;
  }
  const ta = a.tokens;
  const tb = b.tokens;
  if (
    ta.input !== tb.input ||
    ta.output !== tb.output ||
    ta.cacheRead !== tb.cacheRead ||
    ta.cacheCreate !== tb.cacheCreate ||
    ta.webSearch !== tb.webSearch ||
    ta.webFetch !== tb.webFetch
  ) {
    return false;
  }
  const pa = a.places;
  const pb = b.places;
  if ((pa?.length || 0) !== (pb?.length || 0)) return false;
  if (pa && pb) for (let i = 0; i < pa.length; i++) if (pa[i] !== pb[i]) return false;
  const ba = a.bgRunning;
  const bb = b.bgRunning;
  if ((ba?.length || 0) !== (bb?.length || 0)) return false;
  if (ba && bb) {
    for (let i = 0; i < ba.length; i++) {
      if (ba[i].id !== bb[i].id || ba[i].label !== bb[i].label || ba[i].tool !== bb[i].tool || ba[i].startedAt !== bb[i].startedAt || ba[i].task !== bb[i].task) {
        return false;
      }
    }
  }
  const ra = a.recentEvents;
  const rb = b.recentEvents;
  if ((ra?.length || 0) !== (rb?.length || 0)) return false;
  if (ra && rb) {
    for (let i = 0; i < ra.length; i++) {
      if (ra[i].ts !== rb[i].ts || ra[i].kind !== rb[i].kind || ra[i].text !== rb[i].text) return false;
    }
  }
  const ua = a.toolUsage;
  const ub = b.toolUsage;
  if (!!ua !== !!ub) return false;
  if (ua && ub) {
    const ka = Object.keys(ua);
    const kb = Object.keys(ub);
    if (ka.length !== kb.length) return false;
    for (const k of ka) if (ua[k] !== ub[k]) return false;
  }
  return true;
}

function flushSessions() {
  flushScheduled = false;
  if (pendingSessions.size === 0) return;
  let next: Map<string, Session> | null = null;
  for (const [id, sess] of pendingSessions) {
    if (sess === null) {
      if ((next ?? state.sessions).has(id)) {
        if (!next) next = new Map(state.sessions);
        next.delete(id);
      }
    } else {
      const old = (next ?? state.sessions).get(id);
      if (!old || !sessionEqual(old, sess)) {
        if (!next) next = new Map(state.sessions);
        next.set(id, sess);
      }
    }
  }
  pendingSessions.clear();
  if (next) {
    state.sessions = next;
    emit();
  }
}

function scheduleFlush() {
  if (flushScheduled) return;
  flushScheduled = true;
  queueMicrotask(flushSessions);
}

// Only a change to sessions, prompts or talks re-renders live views; other kinds go to event listeners alone.
function handle(e: WsEvent) {
  let changed = true;
  // A new socket sends the snapshot, then a hello saying whether the daemon pushes open-thread changes.
  const k = (e as { kind: string; threads?: boolean }).kind;
  if (k === "snapshot") threadPush = false;
  else if (k === "needs-you" && (e as { threads?: boolean }).threads) threadPush = true;
  switch (e.kind) {
    case "snapshot":
      pendingSessions.clear();
      state.sessions = new Map(e.sessions.map((s) => [s.id, s]));
      break;
    case "upsert":
      pendingSessions.set(e.session.id, e.session);
      scheduleFlush();
      changed = false;
      break;
    case "remove":
      pendingSessions.set(e.id, null);
      scheduleFlush();
      changed = false;
      break;
    case "perm-add":
      flushSessions();
      state.perms = new Map(state.perms);
      state.perms.set(e.request.id, e.request);
      break;
    case "perm-remove":
      flushSessions();
      state.perms = new Map(state.perms);
      state.perms.delete(e.id);
      break;
    case "talk-request":
      flushSessions();
      state.talks = new Map(state.talks);
      state.talks.set(e.talk.id, e.talk);
      break;
    case "talk-resolved":
      flushSessions();
      state.talks = new Map(state.talks);
      state.talks.delete(e.talk.id);
      break;
    default:
      changed = false;
  }
  if (changed) emit();
  eventListeners.forEach((l) => {
    try {
      l(e);
    } catch {
      /* listener errors never break the feed */
    }
  });
}

export function connectLive() {
  if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) return;
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  ws = new WebSocket(`${proto}//${location.host}/ws`);
  ws.onopen = () => {
    // The daemon replays every open MCP prompt and talk on connect; drop what a missed remove left behind.
    pendingSessions.clear();
    state.perms = new Map();
    state.talks = new Map();
    state.connected = true;
    retryMs = 1500;
    emit();
  };
  ws.onmessage = (m) => {
    try {
      handle(JSON.parse(m.data) as WsEvent);
    } catch {
      /* ignore malformed frame */
    }
  };
  ws.onclose = () => {
    state.connected = false;
    emit();
    window.clearTimeout(retryTimer);
    retryTimer = window.setTimeout(connectLive, retryMs);
    retryMs = Math.min(retryMs * 2, 10_000);
  };
  ws.onerror = () => ws?.close();
}

export function useLive(): LiveState {
  return useSyncExternalStore(
    (l) => {
      listeners.add(l);
      return () => listeners.delete(l);
    },
    () => snapshot,
    () => snapshot,
  );
}

export const liveConnected = () => state.connected;
let threadPush = false;
/** True while the socket is open to a daemon that pushes open-thread changes. */
export const threadPushOn = () => threadPush && state.connected;

/** Subscribe to raw WS events (segment, chapter, perm-add, …). Returns unsubscribe. */
export function onLiveEvent(l: EventListener): () => void {
  eventListeners.add(l);
  return () => eventListeners.delete(l);
}

/** One definition of "needs attention", shared by the rail count, the threads
 *  filter and the side panel. A session with a pending MCP request is counted
 *  once, as the request. */
export interface AttentionSet {
  perms: PermissionRequest[];
  waiting: Session[];
  talks: Talk[];
  total: number;
}
export function attentionOf(live: LiveState): AttentionSet {
  const perms = [...live.perms.values()].sort((a, b) => a.createdAt - b.createdAt);
  const claimed = new Set(perms.map((p) => p.sessionId || ""));
  const waiting = [...live.sessions.values()]
    .filter((s) => isAttention(s.state) && !claimed.has(s.sessionId))
    .sort((a, b) => (a.state === "awaiting-permission" ? 0 : 1) - (b.state === "awaiting-permission" ? 0 : 1) || b.lastActivityAt - a.lastActivityAt);
  const talks = [...live.talks.values()].sort((a, b) => a.createdAt - b.createdAt);
  return { perms, waiting, talks, total: perms.length + waiting.length + talks.length };
}

/** Optimistic local removals (after a successful respond call). */
export function dropPerm(id: string) {
  state.perms = new Map(state.perms);
  state.perms.delete(id);
  emit();
}
export function dropTalk(id: string) {
  state.talks = new Map(state.talks);
  state.talks.delete(id);
  emit();
}
