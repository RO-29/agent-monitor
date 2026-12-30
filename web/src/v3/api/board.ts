// Task board: GET/POST /api/board/tasks; the socket sends {kind:"board"} on each change.
import { useEffect, useState, useSyncExternalStore } from "react";
import { onLiveEvent } from "../../lib/ws";

export type BStatus = "open" | "claimed" | "review" | "done" | "failed" | "cancelled";
export interface BTask {
  id: string;
  title: string;
  body?: string;
  labels: string[];
  after: string[];
  status: BStatus;
  claimer?: string;
  leaseUntil?: number;
  result?: string;
  cwd?: string;
  agent?: string;
  workspace?: string;
  threadId?: string;
  ext?: string;
  createdAt: number;
  updatedAt: number;
  blocked: boolean;
  stopping?: boolean;
  requireReview?: boolean;
  attempts?: { id: string; threadId?: string; startedAt: number; endedAt?: number; status: string; result?: string }[];
}
export interface BEvent {
  seq: number;
  at: number;
  who: string;
  kind: string;
  text?: string;
}
export interface BEdit {
  title?: string;
  body?: string;
  labels?: string[];
  after?: string[];
}

async function call<T>(method: string, url: string, body?: unknown): Promise<T> {
  const r = await fetch(url, { method, cache: "no-store", credentials: "same-origin", headers: body ? { "Content-Type": "application/json" } : undefined, body: body ? JSON.stringify(body) : undefined });
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error((j as { error?: string }).error || `HTTP ${r.status}`);
  return j as T;
}

export const boardApi = {
  list: () => call<{ tasks: BTask[]; paused?: boolean }>("GET", "/api/board/tasks"),
  pause: (paused: boolean) => call("POST", "/api/board/pause", { paused }),
  get: (id: string) => call<{ task: BTask; events: BEvent[] }>("GET", `/api/board/tasks/${encodeURIComponent(id)}`),
  create: (b: { title: string; body?: string; labels?: string[]; after?: string[]; cwd?: string; agent?: string; requireReview?: boolean }) => call<{ task: BTask }>("POST", "/api/board/tasks", b),
  act: (id: string, action: string, text = "") => call<{ task: BTask }>("POST", `/api/board/tasks/${encodeURIComponent(id)}/${action}`, { text }),
  importGitHub: (repo: string, label?: string) => call<{ created: number; skipped: number; errors: string[] }>("POST", "/api/board/import/github", { repo, label, state: "open" }),
  commentGitHub: (id: string, text: string) => call<{ ok: boolean }>("POST", `/api/board/tasks/${encodeURIComponent(id)}/github-comment`, { text }),
  edit: (id: string, e: BEdit) => call<{ task: BTask }>("POST", `/api/board/tasks/${encodeURIComponent(id)}/edit`, e),
};

// One shared copy of the list for the Tasks view and the top bar count.
let snapshot: { tasks: BTask[] | null; paused?: boolean; err: string } = { tasks: null, err: "" };
let generation = 0;
const subs = new Set<() => void>();
let users = 0;
let stop: (() => void) | null = null;
const emit = () => subs.forEach((f) => f());

export function reloadTasks() {
  const seq = ++generation;
  return boardApi.list().then(
    (t) => {
      if (seq !== generation) return;
      snapshot = { tasks: t.tasks || [], paused: t.paused, err: "" };
      emit();
    },
    (e: Error) => {
      if (seq !== generation) return;
      snapshot = { ...snapshot, err: e.message };
      emit();
    },
  );
}

function arm() {
  void reloadTasks();
  let lastWake = 0;
  const wakeReload = () => {
    if (document.hidden) return;
    const now = Date.now();
    if (now - lastWake < 300) return;
    lastWake = now;
    void reloadTasks();
  };
  const off = onLiveEvent((e) => {
    const k = (e as { kind: string }).kind;
    if (k === "board") void reloadTasks();
    else if (k === "snapshot" || k === "wake") wakeReload();
  });
  document.addEventListener("visibilitychange", wakeReload);
  // The socket can miss a change while it reconnects; one slow read covers that.
  const t = window.setInterval(() => !document.hidden && void reloadTasks(), 120_000);
  return () => {
    off();
    document.removeEventListener("visibilitychange", wakeReload);
    window.clearInterval(t);
  };
}

export function useTasks() {
  useEffect(() => {
    if (users++ === 0) stop = arm();
    return () => {
      if (--users === 0) {
        stop?.();
        stop = null;
      }
    };
  }, []);
  const snap = useSyncExternalStore(
    (f) => (subs.add(f), () => subs.delete(f)),
    () => snapshot,
  );
  return snap;
}

/** Tasks that wait for a person: an agent stopped and its result needs a look. */
export function useReviewCount(): number {
  const { tasks: t } = useTasks();
  return (t || []).filter((x) => x.status === "review").length;
}

export function useTaskEvents(id: string, ver: number): BEvent[] {
  const [ev, setEv] = useState<BEvent[]>([]);
  useEffect(() => {
    let live = true;
    boardApi.get(id).then(
      (r) => live && setEv(r.events),
      () => {},
    );
    return () => {
      live = false;
    };
  }, [id, ver]);
  return ev;
}

/** Issue page for a task key such as gh:owner/name#12, else null. */
export function ghIssueUrl(ext?: string): string | null {
  const m = /^gh:([\w.-]+\/[\w.-]+)#(\d+)$/.exec(ext || "");
  return m ? `https://github.com/${m[1]}/issues/${m[2]}` : null;
}
