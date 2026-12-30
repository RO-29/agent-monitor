// Live thread capabilities from GET /api/thread/{id}/capabilities, with 404 fallback for older daemons.
import { useCallback, useEffect, useSyncExternalStore } from "react";
import { onLiveEvent } from "../../lib/ws";
import { isMissing } from "./client";
import { mockWanted, req } from "./orch";

export interface CapabilityControl {
  supported: boolean;
  editable: boolean;
  current: string;
  options: string[];
}

export interface CapabilityContext {
  used: number;
  window: number;
  percent: number;
  source: string;
}

export interface CapabilityUsage {
  fiveHourPct: number | null;
  sevenDayPct: number | null;
  profile: string;
}

export interface CapabilityDegraded {
  code: string;
  message: string;
  actionLabel: string;
  action: string;
}

export interface AcpConfigOption {
  id: string;
  name?: string;
  category?: string;
  currentValue?: string;
  value?: string;
  options?: unknown;
}

export interface CursorGlassHookCaps {
  version?: string;
  appPath?: string;
  events?: string[];
  hasPreCompact?: boolean;
  hasSessionStart?: boolean;
  hasPostToolUseFailure?: boolean;
  hasBeforeSubmitPrompt?: boolean;
}

export interface CursorPersistSession {
  socketPath: string;
  sessionName: string;
  chatId?: string;
  workspaceHash?: string;
  paneId?: string;
  attached?: boolean;
}

export interface ThreadWave5Cap {
  claudeUdsReady?: boolean;
  claudeLiveStatus?: string;
  claudeLiveName?: string;
  codexHooksActive?: boolean;
  codexBridgeActive?: boolean;
  codexWakeEligible?: boolean;
  cursorDaemonLive?: boolean;
  cursorGlassHooks?: CursorGlassHookCaps;
  cursorPersist?: CursorPersistSession[];
  modelConfig?: AcpConfigOption[];
  opencodeVcsBranch?: string;
  opencodeTodoCount?: number;
  transports?: string[];
}

export interface ThreadCapabilities {
  machine?: string;
  nativeId?: string;
  generation?: string;
  observedAt?: string;
  controller?: string;
  reasons?: Record<string, string>;
  threadId: string;
  kind: string;
  agent: string;
  cwd?: string;
  cwdExists?: boolean;
  cwdFallback?: string;
  canSend: boolean;
  canStop: boolean;
  canResume: boolean;
  canQueue: boolean;
  canSteer: boolean;
  canFork: boolean;
  canRevert?: boolean;
  canReview?: boolean;
  canCompact?: boolean;
  canContinueIn: string[];
  controls: {
    model: CapabilityControl;
    mode: CapabilityControl;
    effort: CapabilityControl;
  };
  context: CapabilityContext;
  usage: CapabilityUsage;
  degraded: CapabilityDegraded | null;
  wave5?: ThreadWave5Cap;
}

export interface CapabilitiesState {
  data: ThreadCapabilities | null;
  loading: boolean;
  missing: boolean;
  reload: () => Promise<void>;
}

const GLOBAL_EVENTS = new Set(["snapshot", "wake", "needs-you"]);

export async function fetchThreadCapabilities(id: string): Promise<{ data: ThreadCapabilities | null; missing: boolean }> {
  if (!id || mockWanted()) return { data: null, missing: false };
  try {
    const data = await req<ThreadCapabilities>("GET", `/api/thread/${encodeURIComponent(id)}/capabilities`);
    return { data, missing: false };
  } catch (e) {
    if (isMissing(e)) return { data: null, missing: true };
    return { data: null, missing: false };
  }
}

interface CapSnap {
  data: ThreadCapabilities | null;
  loading: boolean;
  missing: boolean;
}

const EMPTY_SNAP: CapSnap = { data: null, loading: false, missing: false };

interface CapEntry {
  id: string;
  snap: CapSnap;
  seq: number;
  listeners: Set<() => void>;
  sessionIds: Map<string, number>;
  throttle: number | undefined;
  cleanup: (() => void) | null;
}

const capEntries = new Map<string, CapEntry>();

function emitCap(e: CapEntry) {
  for (const fn of e.listeners) fn();
}

async function loadCapEntry(e: CapEntry, force: boolean) {
  if (e.snap.missing && !force) return;
  const seq = ++e.seq;
  e.snap = { ...e.snap, loading: true };
  emitCap(e);
  const res = await fetchThreadCapabilities(e.id);
  if (e.seq !== seq || capEntries.get(e.id) !== e) return;
  e.snap = { data: res.data, loading: false, missing: res.missing };
  emitCap(e);
}

function capTargets(e: CapEntry): Set<string> {
  const targets = new Set<string>([e.id]);
  const bareId = e.id.includes(":") ? e.id.slice(e.id.indexOf(":") + 1) : e.id;
  if (bareId) targets.add(bareId);
  for (const sid of e.sessionIds.keys()) {
    targets.add(sid);
    const bareSess = sid.includes(":") ? sid.slice(sid.indexOf(":") + 1) : sid;
    if (bareSess) targets.add(bareSess);
  }
  return targets;
}

function startCapEntry(e: CapEntry) {
  if (e.cleanup) return;
  const schedule = () => {
    if (document.hidden || e.snap.missing || e.throttle !== undefined) return;
    e.throttle = window.setTimeout(() => {
      e.throttle = undefined;
      void loadCapEntry(e, false);
    }, 1500);
  };
  const off = onLiveEvent((evRaw) => {
    const ev = evRaw as unknown as { kind?: string; session?: { id?: string; sessionId?: string }; sessionId?: string; key?: string };
    const kind = ev.kind || "";
    if (GLOBAL_EVENTS.has(kind)) {
      schedule();
      return;
    }
    const targets = capTargets(e);
    if (kind === "upsert") {
      if ((ev.session?.id && targets.has(ev.session.id)) || (ev.session?.sessionId && targets.has(ev.session.sessionId))) schedule();
      return;
    }
    if (kind === "context") {
      if (!ev.sessionId || targets.has(ev.sessionId)) schedule();
      return;
    }
    if (kind === "cursor" || kind === "claude-desk" || kind === "codex-desk") {
      if (!ev.key || targets.has(ev.key)) schedule();
    }
  });
  const timer = window.setInterval(() => {
    if (!document.hidden && !e.snap.missing) void loadCapEntry(e, false);
  }, 30_000);
  const onVis = () => {
    if (!document.hidden && !e.snap.missing) void loadCapEntry(e, false);
  };
  document.addEventListener("visibilitychange", onVis);
  e.cleanup = () => {
    off();
    window.clearInterval(timer);
    document.removeEventListener("visibilitychange", onVis);
    if (e.throttle !== undefined) {
      window.clearTimeout(e.throttle);
      e.throttle = undefined;
    }
    e.cleanup = null;
  };
  void loadCapEntry(e, true);
}

function getOrCreateCapEntry(id: string): CapEntry {
  let e = capEntries.get(id);
  if (!e) {
    e = { id, snap: { data: null, loading: false, missing: false }, seq: 0, listeners: new Set(), sessionIds: new Map(), throttle: undefined, cleanup: null };
    capEntries.set(id, e);
  }
  return e;
}

// Shared per-thread subscription keeps chat and sidebar on one poller and cache entry.
export function useThreadCapabilities(id: string | undefined, enabled = true, sessionId?: string): CapabilitiesState {
  const activeId = enabled && id ? id : "";

  const subscribe = useCallback(
    (onStoreChange: () => void) => {
      if (!activeId) return () => {};
      const e = getOrCreateCapEntry(activeId);
      e.listeners.add(onStoreChange);
      if (sessionId) e.sessionIds.set(sessionId, (e.sessionIds.get(sessionId) || 0) + 1);
      startCapEntry(e);
      return () => {
        e.listeners.delete(onStoreChange);
        if (sessionId) {
          const n = (e.sessionIds.get(sessionId) || 1) - 1;
          if (n <= 0) e.sessionIds.delete(sessionId);
          else e.sessionIds.set(sessionId, n);
        }
        if (e.listeners.size === 0) {
          e.cleanup?.();
          if (capEntries.get(activeId) === e) capEntries.delete(activeId);
        }
      };
    },
    [activeId, sessionId],
  );

  const getSnap = useCallback(() => {
    if (!activeId) return EMPTY_SNAP;
    return capEntries.get(activeId)?.snap ?? EMPTY_SNAP;
  }, [activeId]);

  const snap = useSyncExternalStore(subscribe, getSnap, getSnap);

  const reload = useCallback(async () => {
    if (!activeId) return;
    const e = capEntries.get(activeId);
    if (e) await loadCapEntry(e, true);
  }, [activeId]);

  useEffect(() => {
    if (!activeId) return;
    const e = capEntries.get(activeId);
    if (e && !e.cleanup) startCapEntry(e);
  }, [activeId]);

  return { data: snap.data, loading: snap.loading, missing: snap.missing, reload };
}
