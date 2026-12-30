// Resume all sessions & post-reboot restore API wrappers + live WS job subscription.
import { useCallback, useEffect, useState } from "react";
import { onLiveEvent } from "../../lib/ws";
import { ApiError } from "./client";
import type { ResumeSettings } from "./settings";

export type ResumeScope = "last-boot" | "recent";
export type ResumeJobStatus = "running" | "done" | "cancelled";
export type ResumeItemStatus = "queued" | "starting" | "started" | "skipped" | "failed" | "cancelled";

export interface ResumeCandidate {
  agentId: string;
  tool: string;
  sessionId: string;
  threadId?: string;
  title: string;
  cwd: string;
  repo?: string;
  branch?: string;
  model?: string;
  lastActivityAt: number;
  source: string;
  eligible: boolean;
  reason?: string;
}

export interface ResumeBootInfo {
  currentBootId: string;
  currentBootSec: number;
  lastBootId?: string;
  lastBootCapturedAt?: number;
  lastBootDetectedAt?: number;
  lastBootCount: number;
  unresumedLastBoot: number;
  hasUnresumedLastBoot: boolean;
  bannerDismissed: boolean;
  autoResumedThisBoot: boolean;
  autoResumedAt?: number;
}

export interface ResumeCounts {
  lastBootTotal: number;
  lastBootEligible: number;
  recentTotal: number;
  recentEligible: number;
}

export interface ResumeJobItem {
  readiness?: "launched" | "connected" | "ready" | "unverified";
  agentId: string;
  tool: string;
  sessionId: string;
  threadId?: string;
  title?: string;
  cwd: string;
  status: ResumeItemStatus;
  reason?: string;
  error?: string;
  hostId?: string;
  tmux?: string;
  attach?: string;
  startedAt?: number;
  endedAt?: number;
}

export interface ResumeJob {
  id: string;
  trigger: string;
  scope: string;
  status: ResumeJobStatus;
  startedAt: number;
  finishedAt?: number;
  total: number;
  queued: number;
  starting: number;
  started: number;
  skipped: number;
  failed: number;
  cancelled: number;
  maxSessions: number;
  truncated?: number;
  items: ResumeJobItem[];
}

export interface ResumeCandidatesResponse {
  defaultScope: ResumeScope;
  scope: ResumeScope;
  hours: number;
  boot: ResumeBootInfo;
  settings: ResumeSettings;
  counts: ResumeCounts;
  candidates: ResumeCandidate[];
  activeJob?: ResumeJob | null;
  lastBootRun?: ResumeJob | null;
}

export interface ResumeStatusResponse {
  job?: ResumeJob | null;
  lastBootRun?: ResumeJob | null;
}

export interface ResumeStartRequest {
  scope?: ResumeScope;
  sessionIds?: string[];
  hours?: number;
  maxSessions?: number;
}

export const RESUME_REASON_LABEL: Record<string, string> = {
  "already-running": "Already running",
  starting: "Starting",
  "cwd-missing": "Folder missing",
  "desktop-session": "Desktop app",
  "unsupported-tool": "Unsupported tool",
  "driven-thread": "Driven thread",
  "internal-session": "Internal session",
  subagent: "Subagent",
  "not-found": "Not found",
  cancelled: "Cancelled",
};

export function resumeReasonLabel(reason?: string): string {
  if (!reason) return "";
  return RESUME_REASON_LABEL[reason] || reason;
}

export function resumeJobProcessed(job?: ResumeJob | null): number {
  if (!job) return 0;
  return (job.started || 0) + (job.skipped || 0) + (job.failed || 0) + (job.cancelled || 0);
}

async function req<T>(method: string, url: string, body?: unknown): Promise<T> {
  let r: Response;
  try {
    r = await fetch(url, {
      method,
      cache: "no-store",
      credentials: "same-origin",
      headers: body !== undefined ? { "Content-Type": "application/json" } : undefined,
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });
  } catch (e) {
    throw new ApiError(0, `daemon unreachable (${(e as Error).message})`);
  }
  const text = await r.text();
  let j: unknown;
  try {
    j = text ? JSON.parse(text) : undefined;
  } catch {
    j = undefined;
  }
  if (!r.ok) {
    const errObj = j as { error?: string } | undefined;
    throw new ApiError(r.status, errObj?.error || text.slice(0, 200) || `HTTP ${r.status}`, j);
  }
  if (j === undefined && text.trimStart().startsWith("<")) {
    throw new ApiError(404, "endpoint not available");
  }
  return (j ?? {}) as T;
}

export const resumeApi = {
  candidates: (opts?: { scope?: ResumeScope; hours?: number }) => {
    const p = new URLSearchParams();
    if (opts?.scope) p.set("scope", opts.scope);
    if (opts?.hours) p.set("hours", String(opts.hours));
    const q = p.toString();
    return req<ResumeCandidatesResponse>("GET", `/api/v3/resume/candidates${q ? `?${q}` : ""}`);
  },
  start: (body: ResumeStartRequest) => req<ResumeJob>("POST", "/api/v3/resume/all", body),
  status: () => req<ResumeStatusResponse>("GET", "/api/v3/resume/status"),
  cancel: () => req<ResumeJob | { ok: boolean; job?: ResumeJob | null }>("POST", "/api/v3/resume/cancel"),
  dismissBanner: () => req<{ ok: boolean }>("POST", "/api/v3/resume/dismiss-banner"),
};

function asResumeJob(raw: unknown): ResumeJob | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Partial<ResumeJob>;
  if (typeof r.id !== "string" || !r.id) return null;
  return {
    ...(r as ResumeJob),
    total: Number(r.total) || 0,
    queued: Number(r.queued) || 0,
    starting: Number(r.starting) || 0,
    started: Number(r.started) || 0,
    skipped: Number(r.skipped) || 0,
    failed: Number(r.failed) || 0,
    cancelled: Number(r.cancelled) || 0,
    items: Array.isArray(r.items) ? r.items : [],
  };
}

export function useResumeJob() {
  const [job, setJob] = useState<ResumeJob | null>(null);
  const [lastBootRun, setLastBootRun] = useState<ResumeJob | null>(null);

  const refresh = useCallback(() => {
    return resumeApi
      .status()
      .then((res) => {
        setJob(asResumeJob(res.job));
        setLastBootRun(asResumeJob(res.lastBootRun));
      })
      .catch(() => {});
  }, []);

  useEffect(() => {
    void refresh();
    return onLiveEvent((ev) => {
      if (ev.kind !== "resume-all") return;
      const next = asResumeJob((ev as { resume?: unknown }).resume);
      if (!next) return;
      setJob(next);
      if (next.trigger === "boot") setLastBootRun(next);
    });
  }, [refresh]);

  return { job, lastBootRun, setJob, refresh };
}
