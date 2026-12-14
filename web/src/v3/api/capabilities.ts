// Live thread capabilities from GET /api/thread/{id}/capabilities, with 404 fallback for older daemons.
import { useCallback, useEffect, useRef, useState } from "react";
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

export interface ThreadCapabilities {
  threadId: string;
  kind: string;
  agent: string;
  canSend: boolean;
  canStop: boolean;
  canResume: boolean;
  canQueue: boolean;
  canSteer: boolean;
  canFork: boolean;
  canContinueIn: string[];
  controls: {
    model: CapabilityControl;
    mode: CapabilityControl;
    effort: CapabilityControl;
  };
  context: CapabilityContext;
  usage: CapabilityUsage;
  degraded: CapabilityDegraded | null;
}

export interface CapabilitiesState {
  data: ThreadCapabilities | null;
  loading: boolean;
  missing: boolean;
  reload: () => void;
}

const WATCHED_EVENTS = new Set(["snapshot", "upsert", "cursor", "claude-desk", "needs-you", "context"]);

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

export function useThreadCapabilities(id: string | undefined, enabled = true): CapabilitiesState {
  const [data, setData] = useState<ThreadCapabilities | null>(null);
  const [loading, setLoading] = useState(false);
  const [missing, setMissing] = useState(false);
  const reqIdRef = useRef(0);
  const missingRef = useRef(false);
  const throttleRef = useRef<number | undefined>(undefined);

  const load = useCallback(async (force = false) => {
    if (!id || !enabled) return;
    if (missingRef.current && !force) return;
    const seq = ++reqIdRef.current;
    setLoading(true);
    const res = await fetchThreadCapabilities(id);
    if (reqIdRef.current !== seq) return;
    missingRef.current = res.missing;
    setMissing(res.missing);
    setData(res.data);
    setLoading(false);
  }, [id, enabled]);

  useEffect(() => {
    missingRef.current = false;
    setMissing(false);
    setData(null);
    if (!id || !enabled) {
      setLoading(false);
      return;
    }
    void load(true);
  }, [id, enabled, load]);

  useEffect(() => {
    if (!id || !enabled) return;
    const schedule = () => {
      if (document.hidden || missingRef.current || throttleRef.current !== undefined) return;
      throttleRef.current = window.setTimeout(() => {
        throttleRef.current = undefined;
        void load(false);
      }, 1500);
    };
    const off = onLiveEvent((e) => {
      const kind = (e as { kind?: string }).kind || "";
      if (WATCHED_EVENTS.has(kind)) schedule();
    });
    const timer = window.setInterval(() => {
      if (!document.hidden && !missingRef.current) void load(false);
    }, 30_000);
    const onVis = () => {
      if (!document.hidden && !missingRef.current) void load(false);
    };
    document.addEventListener("visibilitychange", onVis);
    return () => {
      off();
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", onVis);
      if (throttleRef.current !== undefined) {
        window.clearTimeout(throttleRef.current);
        throttleRef.current = undefined;
      }
    };
  }, [id, enabled, load]);

  const reload = useCallback(() => {
    void load(true);
  }, [load]);

  return { data, loading, missing, reload };
}
