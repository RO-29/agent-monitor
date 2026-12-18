// Resolve and open clickable [Subagent Name](<uuid-or-session-id>) links across Web and Mac Desk.
import type { Session } from "../../api/types";
import { showToast } from "../../app/toast";
import { peerKey, type PeerThread } from "../api/fleet";
import type { OThread } from "../api/orch";
import { p7, type ResolvedSession, type SessionChild } from "../api/p7";
import type { V3Thread } from "../api/types";

export interface SubagentLinkLookup {
  preferredAgent?: string;
  peer?: string;
  peerThreads?: PeerThread[];
  kids?: SessionChild[];
  sessions?: Map<string, Session>;
  threads?: V3Thread[];
  threadOf?: Record<string, string>;
  orchThreads?: Map<string, OThread>;
  navigate?: (path: string) => void;
  onClaudeChild?: (child: SessionChild) => boolean;
  resolveSession?: (id: string, prefer?: string, machine?: string) => Promise<ResolvedSession>;
  onNotFound?: () => void;
}

function deskOpen(path: string): boolean {
  const wk = (window as unknown as { webkit?: { messageHandlers?: { open?: { postMessage: (v: string) => void } } } }).webkit;
  if (!wk?.messageHandlers?.open) return false;
  wk.messageHandlers.open.postMessage(path);
  return true;
}

// Prefer SPA navigate inside the main Workspace (both Web and Mac Desk); use native open from standalone popups.
export function openWorkspacePath(path: string, navigate?: (p: string) => void) {
  if (navigate) {
    navigate(path);
    return;
  }
  if (deskOpen(path)) return;
  window.location.assign(path);
}

function rawTail(id: string): string {
  const i = id.indexOf(":");
  return i > 0 ? id.slice(i + 1) : id;
}

function wrapDest(id: string, peer?: string): string {
  if (!peer || id.startsWith("@")) return id;
  return peerKey(peer, id);
}

export function resolveLocalSubagent(targetId: string, ctx: SubagentLinkLookup): { path?: string; fallbackPath?: string; child?: SessionChild } {
  const raw = targetId.trim();
  const low = raw.toLowerCase();
  const tailLow = rawTail(raw).toLowerCase();
  const hasPrefix = raw.includes(":");
  const toPath = (id: string) => `/w/${encodeURIComponent(wrapDest(id, ctx.peer))}`;

  if (ctx.kids?.length) {
    for (const c of ctx.kids) {
      if (c.sessionId && (c.sessionId.toLowerCase() === low || (!hasPrefix && rawTail(c.sessionId).toLowerCase() === low))) {
        return { path: toPath(c.sessionId) };
      }
    }
    for (const c of ctx.kids) {
      if (!c.agentId) continue;
      const aid = c.agentId.toLowerCase();
      if (aid === low || aid === tailLow || `agent-${aid}` === low || `agent-${aid}` === tailLow) {
        return { child: c };
      }
    }
  }

  let fallbackPath: string | undefined;
  if (ctx.peer) {
    for (const pt of ctx.peerThreads || []) {
      if (pt.machine !== ctx.peer) continue;
      if (pt.id.toLowerCase() === low || (!hasPrefix && (rawTail(pt.id).toLowerCase() === low || pt.sessions?.some((sid) => rawTail(sid).toLowerCase() === low)))) {
        const p = toPath(pt.id);
        if (!ctx.preferredAgent || pt.tools?.some((tool) => tool === ctx.preferredAgent)) return { path: p };
        fallbackPath = fallbackPath || p;
      }
    }
    return fallbackPath ? { fallbackPath } : {};
  }

  if (ctx.sessions?.size) {
    const pick = (s: Session | undefined) => (s ? toPath(s.id) : undefined);
    if (hasPrefix) {
      const exact = ctx.sessions.get(raw) || ctx.sessions.get(low);
      if (exact) return { path: pick(exact) };
      // Explicit tool prefix must not silently match another tool locally; let /resolve check disk.
      return {};
    }
    if (ctx.preferredAgent) {
      const pref = ctx.sessions.get(`${ctx.preferredAgent}:${raw}`) || ctx.sessions.get(`${ctx.preferredAgent}:${low}`);
      if (pref) return { path: pick(pref) };
    }
    for (const s of ctx.sessions.values()) {
      if (s.id.toLowerCase() === low || s.sessionId.toLowerCase() === low || rawTail(s.id).toLowerCase() === low) {
        const p = pick(s);
        if (!ctx.preferredAgent) return { path: p };
        fallbackPath = fallbackPath || p;
      }
    }
  }

  if (ctx.orchThreads?.size) {
    const exact = ctx.orchThreads.get(raw);
    if (exact) return { path: toPath(exact.id) };
    if (!hasPrefix) {
      for (const t of ctx.orchThreads.values()) {
        if (t.nativeId && t.nativeId.toLowerCase() === low) return { path: toPath(t.id) };
      }
    }
  }

  if (!hasPrefix && ctx.threadOf) {
    const direct = ctx.threadOf[raw] || ctx.threadOf[low];
    if (direct) return ctx.preferredAgent ? { fallbackPath: fallbackPath || toPath(direct) } : { path: toPath(direct) };
  }

  if (ctx.threads?.length) {
    for (const t of ctx.threads) {
      if (t.id.toLowerCase() === low || (!hasPrefix && t.sessions?.some((sid) => rawTail(sid).toLowerCase() === low))) {
        const p = toPath(t.id);
        if (!ctx.preferredAgent || t.tools?.some((tool) => tool === ctx.preferredAgent)) return { path: p };
        fallbackPath = fallbackPath || p;
      }
    }
  }

  return fallbackPath ? { fallbackPath } : {};
}

let navSeq = 0;

// Invalidate in-flight async subagent resolution when the user manually navigates elsewhere.
export function cancelPendingSubagentNav() {
  navSeq++;
}

export async function openSubagentLink(targetId: string, ctx: SubagentLinkLookup): Promise<void> {
  const id = targetId.trim();
  if (!id) return;
  const seq = ++navSeq;
  const hit = resolveLocalSubagent(id, ctx);
  if (hit.path) {
    openWorkspacePath(hit.path, ctx.navigate);
    return;
  }
  if (hit.child && ctx.onClaudeChild?.(hit.child)) {
    return;
  }
  const resolveFn = ctx.resolveSession || p7.resolveSession;
  try {
    const res = await resolveFn(id, ctx.preferredAgent, ctx.peer);
    if (seq !== navSeq) return;
    if (res.resolved && (res.id || res.threadId)) {
      const dest = wrapDest(res.id || res.threadId || "", ctx.peer);
      openWorkspacePath(`/w/${encodeURIComponent(dest)}`, ctx.navigate);
      return;
    }
  } catch {
    if (seq !== navSeq) return;
  }
  if (hit.fallbackPath) {
    openWorkspacePath(hit.fallbackPath, ctx.navigate);
    return;
  }
  if (ctx.onNotFound) ctx.onNotFound();
  else showToast("Subagent not found", "That subagent transcript is not available.");
}
