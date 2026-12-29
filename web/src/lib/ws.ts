// Live store: one WebSocket to /ws, mirrored into React via useSyncExternalStore.
import { useSyncExternalStore } from "react";
import type { PermissionRequest, Session, Talk, WsEvent } from "../api/types";
import { isAttention } from "./format";

export type ServerEvent = WsEvent;

declare global {
  interface Window {
    __amWake?: () => void;
  }
}

export interface LiveState {
  connected: boolean;
  sessions: Map<string, Session>;
  perms: Map<string, PermissionRequest>;
  talks: Map<string, Talk>;
  version: number; // bumps on every change (cheap selector invalidation)
}

type Listener = () => void;
type EventListener = (e: ServerEvent) => void;

const state: LiveState = { connected: false, sessions: new Map(), perms: new Map(), talks: new Map(), version: 0 };
const listeners = new Set<Listener>();
const eventListeners = new Set<EventListener>();
const muxCapabilities = new Set<string>();
const muxListeners = new Set<Listener>();
let snapshot: LiveState = { ...state };
let ws: WebSocket | null = null;
let retryTimer: number | undefined;
let watchdogTimer: number | undefined;
let watchdogProbeTimer: number | undefined;
let wakeProbeTimer: number | undefined;
let retryMs = 1500;
let lastMsgAt = 0;
let connectStartedAt = 0;
let lastWakeAt = 0;
let seenSnapshot = false;
let liveStarted = false;
let wakeListenersArmed = false;
const bootAt = Date.now();

// Coalesce bursts of session upsert/remove frames into one Map clone per microtask.
const pendingSessions = new Map<string, Session | null>();
let flushScheduled = false;

function emit() {
  state.version++;
  snapshot = { ...state, sessions: state.sessions, perms: state.perms, talks: state.talks };
  listeners.forEach((l) => l());
}

function notifyMux() {
  muxListeners.forEach((l) => {
    try {
      l();
    } catch {
      /* listener errors never break mux tracking */
    }
  });
}

function dispatchEvent(e: ServerEvent) {
  eventListeners.forEach((l) => {
    try {
      l(e);
    } catch {
      /* listener errors never break the feed */
    }
  });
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
function handle(e: ServerEvent) {
  if (e.kind === "pong") return;
  if (e.kind === "upsert") {
    const pending = pendingSessions.get(e.session.id);
    const old = pending === undefined ? state.sessions.get(e.session.id) : pending ?? undefined;
    if (old && sessionEqual(old, e.session)) return;
  }
  let changed = true;
  let muxChanged = false;
  // A new socket sends the snapshot, then a hello saying whether the daemon pushes open-thread changes.
  const hello = e as { kind: string; threads?: boolean; apiVersion?: number; features?: string[]; peerPush?: Record<string, boolean> };
  if (hello.kind === "snapshot") {
    threadPush = false;
    daemonApiVersion = 0;
    daemonFeatures.clear();
    peerPushMap.clear();
  } else if (hello.kind === "needs-you") {
    if (hello.threads) threadPush = true;
    if (typeof hello.apiVersion === "number") daemonApiVersion = hello.apiVersion;
    if (Array.isArray(hello.features)) {
      daemonFeatures.clear();
      for (const f of hello.features) if (typeof f === "string") daemonFeatures.add(f);
    }
    if (hello.peerPush && typeof hello.peerPush === "object") {
      peerPushMap.clear();
      for (const [m, ok] of Object.entries(hello.peerPush)) peerPushMap.set(m, !!ok);
    }
  }
  switch (e.kind) {
    case "snapshot":
      seenSnapshot = true;
      muxCapabilities.clear();
      if (Array.isArray(e.mux)) {
        for (const m of e.mux) if (typeof m === "string") muxCapabilities.add(m);
      }
      muxChanged = true;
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
  if (muxChanged) notifyMux();
  dispatchEvent(e);
}

function forceReconnect() {
  window.clearTimeout(retryTimer);
  retryTimer = undefined;
  window.clearTimeout(watchdogProbeTimer);
  watchdogProbeTimer = undefined;
  window.clearTimeout(wakeProbeTimer);
  wakeProbeTimer = undefined;
  if (ws) {
    const old = ws;
    ws = null;
    old.onopen = null;
    old.onmessage = null;
    old.onclose = null;
    old.onerror = null;
    try {
      old.close();
    } catch {
      /* ignore close errors on dead sockets */
    }
  }
  retryMs = 1500;
  if (state.connected || muxCapabilities.size > 0) {
    muxCapabilities.clear();
    state.connected = false;
    emit();
    notifyMux();
  }
  connectLive();
}

function ensureWatchdog() {
  if (watchdogTimer !== undefined) return;
  watchdogTimer = window.setInterval(() => {
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    if (Date.now() - lastMsgAt > 50_000) {
      forceReconnect();
      return;
    }
    const sentAt = Date.now();
    try {
      ws.send(JSON.stringify({ kind: "ping" }));
    } catch {
      forceReconnect();
      return;
    }
    if (watchdogProbeTimer === undefined) {
      watchdogProbeTimer = window.setTimeout(() => {
        watchdogProbeTimer = undefined;
        if (ws && ws.readyState === WebSocket.OPEN && lastMsgAt < sentAt) forceReconnect();
      }, 5000);
    }
  }, 20_000);
}

export function wakeLive() {
  if (!liveStarted) return;
  if (ws && ws.readyState === WebSocket.OPEN) {
    const sentAt = Date.now();
    try {
      ws.send(JSON.stringify({ kind: "ping" }));
    } catch {
      forceReconnect();
    }
    if (ws && ws.readyState === WebSocket.OPEN && wakeProbeTimer === undefined) {
      wakeProbeTimer = window.setTimeout(() => {
        wakeProbeTimer = undefined;
        if (ws && ws.readyState === WebSocket.OPEN && lastMsgAt < sentAt) forceReconnect();
      }, 1500);
    }
  } else if (ws && ws.readyState === WebSocket.CONNECTING) {
    if (Date.now() - connectStartedAt > 5000) forceReconnect();
  } else {
    forceReconnect();
  }
  const now = Date.now();
  if (now - lastWakeAt >= 400) {
    lastWakeAt = now;
    dispatchEvent({ kind: "wake" });
  }
}

function ensureWakeListeners() {
  if (wakeListenersArmed || typeof window === "undefined") return;
  wakeListenersArmed = true;
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) wakeLive();
  });
  window.addEventListener("focus", () => wakeLive());
  window.addEventListener("online", () => wakeLive());
  window.addEventListener("pageshow", (e) => {
    if (e.persisted || (!document.hidden && Date.now() - bootAt > 2000)) wakeLive();
  });
}

if (typeof window !== "undefined") window.__amWake = wakeLive;

export function connectLive() {
  liveStarted = true;
  ensureWatchdog();
  ensureWakeListeners();
  if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) return;
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  connectStartedAt = Date.now();
  const sock = new WebSocket(`${proto}//${location.host}/ws`);
  ws = sock;
  sock.onopen = () => {
    if (ws !== sock) return;
    // The daemon replays every open MCP prompt and talk on connect; drop what a missed remove left behind.
    pendingSessions.clear();
    state.perms = new Map();
    state.talks = new Map();
    state.connected = true;
    lastMsgAt = Date.now();
    retryMs = 1500;
    emit();
  };
  sock.onmessage = (m) => {
    if (ws !== sock) return;
    lastMsgAt = Date.now();
    if (watchdogProbeTimer !== undefined) {
      window.clearTimeout(watchdogProbeTimer);
      watchdogProbeTimer = undefined;
    }
    if (wakeProbeTimer !== undefined) {
      window.clearTimeout(wakeProbeTimer);
      wakeProbeTimer = undefined;
    }
    try {
      handle(JSON.parse(m.data) as ServerEvent);
    } catch {
      /* ignore malformed frame */
    }
  };
  sock.onclose = () => {
    if (ws !== sock) return;
    ws = null;
    window.clearTimeout(watchdogProbeTimer);
    watchdogProbeTimer = undefined;
    window.clearTimeout(wakeProbeTimer);
    wakeProbeTimer = undefined;
    muxCapabilities.clear();
    state.connected = false;
    emit();
    notifyMux();
    window.clearTimeout(retryTimer);
    retryTimer = window.setTimeout(connectLive, retryMs);
    retryMs = Math.min(retryMs * 2, 10_000);
  };
  sock.onerror = () => {
    if (ws === sock) sock.close();
  };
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
export const hasLiveMux = (name: string) => state.connected && muxCapabilities.has(name);
export const liveMuxPending = () => !seenSnapshot && ws !== null && (ws.readyState === WebSocket.CONNECTING || ws.readyState === WebSocket.OPEN);
export function onLiveMuxChange(cb: Listener): () => void {
  muxListeners.add(cb);
  return () => muxListeners.delete(cb);
}
let threadPush = false;
let daemonApiVersion = 0;
const daemonFeatures = new Set<string>();
const peerPushMap = new Map<string, boolean>();
/** True while the socket is open to a daemon (or push-capable peer) that pushes open-thread changes. */
export const threadPushOn = (machine?: string) => {
  if (!threadPush || !state.connected) return false;
  if (!machine) return true;
  return peerPushMap.get(machine) === true;
};
export const daemonVersion = () => daemonApiVersion;
export const hasDaemonFeature = (name: string) => daemonFeatures.has(name);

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
