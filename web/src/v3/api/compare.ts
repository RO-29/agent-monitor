// Parallel compare API (/api/compare): kept separate from Compare.tsx so the Compare route lazy-loads cleanly.
import { ApiError } from "./client";
import type { OAgent, OThread } from "./orch";

export interface CompareRun {
  threadId: string;
  agent: OAgent;
  model: string;
  state: string;
  cost: number;
  durationMs: number;
  stat: { files: number; add: number; del: number };
  diffStat: { path: string; status: string; add: number; del: number }[];
  tests: "pass" | "fail" | "";
  branch?: string;
  worktree: boolean;
  merged: boolean;
  diffError?: string;
}

export interface CompareRunIn {
  agent: OAgent;
  model?: string;
  sandbox?: string;
  permissionMode?: string;
}

async function jreq<T>(method: string, url: string, body?: unknown): Promise<T> {
  let r: Response;
  try {
    r = await fetch(url, { method, cache: "no-store", headers: body ? { "Content-Type": "application/json" } : undefined, body: body ? JSON.stringify(body) : undefined });
  } catch (e) {
    throw new ApiError(0, `daemon unreachable (${(e as Error).message})`);
  }
  const t = await r.text();
  let j: { error?: string } | undefined;
  try {
    j = t ? JSON.parse(t) : undefined;
  } catch {
    j = undefined;
  }
  if (!r.ok) throw new ApiError(r.status, j?.error || `${method} ${url}: ${r.status}`, j);
  return j as T;
}

export const startCompare = (b: { cwd: string; prompt: string; attachments?: string[]; runs: CompareRunIn[] }) =>
  jreq<{ group: string; threads: OThread[] }>("POST", "/api/compare", b);

export const loadCompare = (group: string) => jreq<{ group: string; runs: CompareRun[] }>("GET", `/api/compare/${encodeURIComponent(group)}`);
