import type { WGroup, WRow, WTree } from "./rows";

export const NO_REPO = "No Repo";
export const WORKSPACE_SHOWN = 6;

const GROUP_KEYS: readonly WGroup[] = ["need", "working", "ready", "settled"];
const RANK: Record<string, number> = { need: 0, working: 1, ready: 2, settled: 3 };

function folderBase(p?: string): string {
  const s = (p || "").replace(/\/+$/, "");
  if (!s) return "";
  if (s === "~" || /^\/(Users|home)\/[^/]+$/.test(s)) return "home";
  return s.split("/").filter(Boolean).pop() || "";
}

function rowDot(r: WRow): "need" | "err" | "run" | "" {
  const st = r.threadStatus;
  if (st === "needs_action" || st === "waiting_reply") return "need";
  if (st === "error") return "err";
  if (st === "working") return "run";
  if (st) return "";
  if (r.status === "Error") return "err";
  if (r.group === "need") return "need";
  if (r.group === "working") return "run";
  return "";
}

export interface WorkspaceGroup {
  key: string;
  name: string;
  sub?: string;
  cwd?: string;
  noRepo: boolean;
  peer: boolean;
  rows: WRow[];
  at: number;
  dot: string;
  hasReady: boolean;
}

export interface WorkspaceSidebarView {
  pinned: WRow[];
  workspaces: WorkspaceGroup[];
}

const TMP_RE = /^\/(?:private\/)?var\/folders\/[^/]+\/[^/]+\/T(?:\/|$)/;

export function cleanCwd(cwd?: string): string {
  const s = (cwd || "").replace(/\/+/g, "/").replace(/\/+$/, "");
  if (!s || s === "/" || TMP_RE.test(s)) return "";
  return s;
}

export function workspaceLabel(r: Pick<WRow, "repo" | "cwd">): string {
  const rawCwd = (r.cwd || "").replace(/\/+/g, "/").replace(/\/+$/, "");
  if (rawCwd && TMP_RE.test(rawCwd)) return "";
  const repo = (r.repo || "").trim();
  if (repo && repo !== "/") return repo;
  return folderBase(cleanCwd(r.cwd));
}

function parentFolder(cwd?: string): string {
  const s = cleanCwd(cwd);
  if (!s) return "";
  const parts = s.split("/").filter(Boolean);
  if (parts.length < 2) return "";
  const parent = parts[parts.length - 2];
  return parent === "Users" ? "" : parent;
}

function sortRows(rows: WRow[]): WRow[] {
  return [...rows].sort((a, b) => RANK[a.group] - RANK[b.group] || b.at - a.at);
}

/** Splits top-level rows into Pinned and Workspaces, keeping urgent folders first and disambiguating same-basename paths. */
export function buildWorkspaceView(tree: WTree): WorkspaceSidebarView {
  const pinned: WRow[] = [];
  const rest: WRow[] = [];
  for (const g of GROUP_KEYS) {
    for (const r of tree.top.get(g) || []) {
      if (r.pinned) pinned.push(r);
      else rest.push(r);
    }
  }

  const byKey = new Map<string, WorkspaceGroup>();
  const localByName = new Map<string, WorkspaceGroup[]>();
  const peerLater: WRow[] = [];

  const addTo = (key: string, name: string, cwd: string | undefined, noRepo: boolean, r: WRow): WorkspaceGroup => {
    let g = byKey.get(key);
    if (!g) {
      g = { key, name, cwd, noRepo, peer: true, rows: [], at: 0, dot: "", hasReady: false };
      byKey.set(key, g);
      if (!r.peer && !noRepo) {
        const low = name.toLowerCase();
        localByName.set(low, [...(localByName.get(low) || []), g]);
      }
    }
    if (!r.peer) {
      g.peer = false;
      if (cwd && !g.cwd) g.cwd = cwd;
    }
    g.rows.push(r);
    g.at = Math.max(g.at, r.at);
    if (r.group === "ready") g.hasReady = true;
    return g;
  };

  // First pass: local rows establish exact folder paths; driven git repos unify worktrees with their main checkout.
  for (const r of rest) {
    if (r.peer) {
      peerLater.push(r);
      continue;
    }
    const cwd = cleanCwd(r.cwd);
    const name = workspaceLabel(r);
    if (!name) {
      addTo("__no_repo__", NO_REPO, undefined, true, r);
      continue;
    }
    const cwdBase = folderBase(cwd);
    const key = cwd && cwdBase.toLowerCase() === name.toLowerCase() ? cwd : `repo:${name.toLowerCase()}`;
    addTo(key, name, cwd || undefined, false, r);
  }

  // Merge driven worktree groups whose repo matches a single local checkout of the same repo.
  for (const [key, g] of [...byKey.entries()]) {
    if (!key.startsWith("repo:")) continue;
    const low = g.name.toLowerCase();
    const matches = (localByName.get(low) || []).filter((x) => x !== g);
    if (matches.length === 1) {
      const dst = matches[0];
      dst.rows.push(...g.rows);
      dst.at = Math.max(dst.at, g.at);
      dst.hasReady = dst.hasReady || g.hasReady;
      byKey.delete(key);
      localByName.set(low, matches);
    }
  }

  // Second pass: peer rows attach to a matching local workspace when unambiguous, else form a peer workspace.
  for (const r of peerLater) {
    const name = workspaceLabel(r);
    if (!name) {
      addTo("__no_repo__", NO_REPO, undefined, true, r);
      continue;
    }
    const matches = localByName.get(name.toLowerCase()) || [];
    if (matches.length === 1) {
      addTo(matches[0].key, matches[0].name, matches[0].cwd, false, r);
    } else {
      addTo(`repo:${name.toLowerCase()}`, name, undefined, false, r);
    }
  }

  // Disambiguate distinct workspace folders that share a basename.
  const nameCounts = new Map<string, number>();
  for (const g of byKey.values()) {
    const low = g.name.toLowerCase();
    nameCounts.set(low, (nameCounts.get(low) || 0) + 1);
  }
  for (const g of byKey.values()) {
    g.rows = sortRows(g.rows);
    g.dot = g.rows.some((r) => rowDot(r) === "need")
      ? "need"
      : g.rows.some((r) => rowDot(r) === "err")
        ? "err"
        : g.rows.some((r) => rowDot(r) === "run")
          ? "run"
          : "";
    if ((nameCounts.get(g.name.toLowerCase()) || 0) > 1 && g.cwd) {
      g.sub = parentFolder(g.cwd) || undefined;
    }
  }

  const urgent = (g: WorkspaceGroup) => (g.dot === "need" ? 0 : g.dot === "err" ? 1 : g.dot === "run" ? 2 : 3);
  const workspaces = [...byKey.values()].sort((a, b) => urgent(a) - urgent(b) || b.at - a.at || a.name.localeCompare(b.name));

  return { pinned: sortRows(pinned), workspaces };
}

/** Keeps all urgent rows and the selected row visible, slicing older rows behind a More row. */
export function sliceWorkspaceRows(rows: WRow[], sel: string | undefined, expanded: boolean, filtering: boolean, limit = WORKSPACE_SHOWN): { shown: WRow[]; hidden: number } {
  if (expanded || filtering || rows.length <= limit + 1) {
    return { shown: rows, hidden: 0 };
  }
  const urgent = rows.filter((r) => r.group === "need" || r.group === "working");
  const cap = Math.max(limit, urgent.length);
  if (rows.length <= cap + 1) {
    return { shown: rows, hidden: 0 };
  }
  const shown = rows.filter((r, i) => i < cap || (!!sel && (r.id === sel || r.openId === sel)));
  return { shown, hidden: rows.length - shown.length };
}
