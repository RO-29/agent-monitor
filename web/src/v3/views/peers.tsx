// Other machines in the main views: their requests and sessions, read through this Mac's grants (/api/m/...).
import { useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { machinesApi, type PeerInfo } from "../api/machines";
import { showToast } from "../../app/toast";
import { fmtAgo } from "../../lib/format";
import { everyVisible } from "../../lib/poll";
import "../styles/settings.css";

export interface PeerNeedApproval {
  approvalId?: string;
  id?: string;
  kind?: string;
  tool?: string;
  toolName?: string;
  summary?: string;
  risk?: "low" | "medium" | "high" | string;
  riskReason?: string;
  input?: Record<string, unknown>;
  options?: { optionId: string; name: string; kind: string }[];
}

export interface PeerNeed {
  kind: string;
  answerable?: boolean;
  key: string;
  title?: string;
  message?: string;
  agent?: string;
  sessionId?: string;
  threadId?: string;
  approval?: PeerNeedApproval;
}

const PEER_HIGH_RISK_TOOLS = new Set(["Bash", "Shell", "Write", "Edit", "MultiEdit", "NotebookEdit", "exec_command", "shell_command"]);

function canDecidePeer(n: PeerNeed) {
  const a = n.approval;
  if (n.kind !== "approval" || n.answerable === false || !a || a.options?.length || a.kind === "question" || a.kind === "plan") return false;
  const id = a.approvalId || a.id || n.key;
  return /^(?:[A-Za-z0-9_-]{1,80}|codex-hook:[A-Za-z0-9_-]{1,80}|codex-bridge:[1-9][0-9]{0,9}:(?:s:[A-Za-z0-9_.-]{1,128}|n:-?[0-9]{1,20})|cursor-daemon:[A-Za-z0-9_-]{1,128}:[A-Za-z0-9_.-]{1,128})$/.test(id);
}

function isPeerHighRisk(n: PeerNeed): boolean {
  const a = n.approval;
  if (!a) return false;
  if (!a.risk || a.risk === "high" || a.kind === "plan") return true;
  const tool = a.toolName || a.tool || "";
  return !a.risk && PEER_HIGH_RISK_TOOLS.has(tool);
}

function peerInputPreview(a?: PeerNeedApproval): string {
  const inp = a?.input;
  if (!inp || typeof inp !== "object") return "";
  return Object.keys(inp).length ? JSON.stringify(inp, null, 2) : "";
}

/** Two-press confirmation guard (4 s window) for high-risk peer approvals. */
function usePeerConfirm() {
  const [armedKey, setArmedKey] = useState<string | null>(null);
  const armedRef = useRef<{ key: string; at: number } | null>(null);
  const timer = useRef<number>(0);
  const clear = () => {
    window.clearTimeout(timer.current);
    armedRef.current = null;
    setArmedKey(null);
  };
  useEffect(() => clear, []);
  const check = (key: string): boolean => {
    const cur = armedRef.current;
    if (cur && cur.key === key && Date.now() - cur.at < 4000) {
      clear();
      return true;
    }
    window.clearTimeout(timer.current);
    armedRef.current = { key, at: Date.now() };
    setArmedKey(key);
    timer.current = window.setTimeout(clear, 4000);
    return false;
  };
  return { armedKey, check, clear };
}
export interface PeerSession {
  id: string;
  title?: string;
  firstMessage?: string;
  state: string;
  cwd: string;
  lastActivityAt: number;
  entrypoint?: string;
}
export const PEER_PLACE: Record<string, string> = { "claude-desktop": "Desktop", "codex-desktop": "Desktop", "local-agent": "Desktop", cli: "Terminal", "sdk-cli": "SDK" };

export async function decidePeer(peer: string, n: PeerNeed, behavior: "allow" | "deny") {
  if (!canDecidePeer(n)) return false;
  const id = n.approval?.approvalId || n.approval?.id || n.key;
  try {
    await machinesApi.peer(peer, "POST", `approvals/${encodeURIComponent(id)}/decide`, { behavior, surface: "peer" });
    return true;
  } catch (e) {
    showToast(behavior === "allow" ? "Not allowed" : "Not denied", `${peer}: ${(e as Error).message}`, { kind: "alert" });
    return false;
  }
}

interface Feed {
  peers: PeerInfo[];
  needs: Record<string, PeerNeed[]>;
  sessions: Record<string, PeerSession[]>;
  /** Peer name to the time its first failed read in a row started; absent when the last read worked. */
  down: Record<string, number>;
  retry: () => void;
}

/** Online peers with their open requests (every 5 s) and recent sessions (every 15 s); no peers, no requests. */
export function usePeerFeed(withSessions = false): Feed {
  const [peers, setPeers] = useState<PeerInfo[]>([]);
  const [needs, setNeeds] = useState<Record<string, PeerNeed[]>>({});
  const [sessions, setSessions] = useState<Record<string, PeerSession[]>>({});
  const [down, setDown] = useState<Record<string, number>>({});
  const [kick, setKick] = useState(0);
  const ok = (p: string) =>
    setDown((d) => {
      if (!(p in d)) return d;
      const n = { ...d };
      delete n[p];
      return n;
    });
  const bad = (p: string) => setDown((d) => (p in d ? d : { ...d, [p]: Date.now() }));
  useEffect(() => {
    let live = true;
    const load = () => machinesApi.peers().then((l) => live && setPeers(l.filter((p) => p.status === "online"))).catch(() => {});
    void load();
    const stop = everyVisible(load, 30000);
    return () => ((live = false), stop());
  }, [kick]);
  const names = peers.map((p) => p.name).join(",");
  useEffect(() => {
    if (!names) return;
    let live = true;
    const loadNeeds = () =>
      names.split(",").forEach((p) =>
        machinesApi
          .peer<{ items: PeerNeed[] }>(p, "GET", "needs-you")
          .then((r) => {
            if (!live) return;
            setNeeds((m) => ({ ...m, [p]: r.items || [] }));
            ok(p);
          })
          .catch(() => live && bad(p)),
      );
    const loadSessions = () =>
      names.split(",").forEach((p) =>
        machinesApi
          .peer<PeerSession[] | { sessions: PeerSession[] }>(p, "GET", "sessions?slim=1")
          .then((r) => {
            const l = (Array.isArray(r) ? r : r.sessions || []).sort((a, b) => b.lastActivityAt - a.lastActivityAt);
            if (live) setSessions((m) => ({ ...m, [p]: l.slice(0, 40) }));
          })
          .catch(() => live && bad(p)),
      );
    loadNeeds();
    if (withSessions) loadSessions();
    const a = everyVisible(loadNeeds, 5000);
    const b = withSessions ? everyVisible(loadSessions, 15000) : () => {};
    return () => {
      live = false;
      a();
      b();
    };
  }, [names, withSessions, kick]);
  return { peers, needs, sessions, down, retry: () => setKick((k) => k + 1) };
}

/** A machine that stopped answering: when it stopped, and a Retry. Its last good data stays on screen. */
export function PeerDown({ since, retry }: { since?: number; retry: () => void }) {
  if (!since) return null;
  return (
    <span className="peer-down" role="status">
      Not reachable since {new Date(since).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}
      <button className="btn xs ghost" onClick={(e) => (e.preventDefault(), retry())}>
        Retry
      </button>
    </span>
  );
}

/** Requests waiting on other machines, each with its machine name; Allow and Deny go through that machine's grant. */
export function PeerNeedsBox({ feed, compact }: { feed: Feed; compact?: boolean }) {
  const [gone, setGone] = useState<Record<string, true>>({});
  const confirm = usePeerConfirm();
  const all = feed.peers.flatMap((p) => (feed.needs[p.name] || []).filter((n) => !gone[p.name + n.key]).map((n) => ({ peer: p, n })));
  const downs = feed.peers.filter((p) => feed.down[p.name]);
  if (!all.length && !downs.length) return null;
  const allowPeer = (peerName: string, n: PeerNeed, key: string) => {
    if (isPeerHighRisk(n) && !confirm.check(key)) return;
    void decidePeer(peerName, n, "allow").then((ok) => ok && setGone((g) => ({ ...g, [key]: true })));
  };
  const denyPeer = (peerName: string, n: PeerNeed, key: string) => {
    confirm.clear();
    void decidePeer(peerName, n, "deny").then((ok) => ok && setGone((g) => ({ ...g, [key]: true })));
  };
  return (
    <section className={`peer-needs ${compact ? "compact" : ""}`} aria-label="Requests on other machines">
      <div className="peer-needs-h">On other machines · {all.length}</div>
      {downs.map((p) => (
        <div key={p.name} className="peer-need">
          <span className="peer-chip">{p.name}</span>
          <PeerDown since={feed.down[p.name]} retry={feed.retry} />
        </div>
      ))}
      {all.map(({ peer, n }) => {
        const key = peer.name + n.key;
        const high = isPeerHighRisk(n);
        const risk = n.approval?.risk || (high ? "high" : "");
        const riskCls = risk === "high" ? "p-err" : risk === "low" ? "p-ok" : "p-need";
        const preview = peerInputPreview(n.approval);
        const armed = confirm.armedKey === key;
        return (
          <div key={key} className="peer-need">
            <div style={{ minWidth: 0 }}>
              <span className="peer-chip">{peer.name}</span> <b>{n.title || n.agent || n.kind}</b>{" "}
              {risk && <span className={`pill ${riskCls}`}>{risk} risk</span>}
              <div className="muted sm">{n.approval?.summary || n.message || n.kind}</div>
              {n.approval?.riskReason && <div className="sm">{n.approval.riskReason}</div>}
              {preview && (
                <div className="muted sm mono" style={{ maxHeight: "26vh", overflow: "auto", whiteSpace: "pre-wrap", overflowWrap: "anywhere" }}>
                  {preview}
                </div>
              )}
              {armed && <div className="muted xs">Press again within 4 s to confirm high-risk allow</div>}
            </div>
            {canDecidePeer(n) && peer.level !== "view" ? (
              <div className="btns">
                <button
                  className="btn sm allow"
                  onKeyDown={(e) => {
                    if (e.repeat && e.key === "Enter") e.preventDefault();
                  }}
                  onClick={() => allowPeer(peer.name, n, key)}
                >
                  {armed ? "Confirm Allow" : "Allow"}
                </button>
                <button className="btn sm deny" onClick={() => denyPeer(peer.name, n, key)}>
                  Deny
                </button>
              </div>
            ) : (
              <Link className="btn sm ghost" to={`/m/${encodeURIComponent(peer.name)}`} title={peer.level === "view" ? `This Mac has view access on ${peer.name}: answer it there` : undefined}>
                Open on host
              </Link>
            )}
          </div>
        );
      })}
    </section>
  );
}

/** This session's open requests on a peer, polled every 4 s, with Allow and Deny when the grant allows. */
export function PeerSessionNeeds({ peer, ids, act }: { peer: string; ids: string[]; act: boolean }) {
  const [items, setItems] = useState<PeerNeed[]>([]);
  const [gone, setGone] = useState<Record<string, true>>({});
  const [since, setSince] = useState(0);
  const [kick, setKick] = useState(0);
  const confirm = usePeerConfirm();
  const key = ids.join(",");
  useEffect(() => {
    let live = true;
    const raw = (id: string) => id.slice(id.lastIndexOf(":") + 1); // "claude:<id>" and "<id>" name one session
    const want = new Set(key.split(",").filter(Boolean).map(raw));
    const load = () =>
      machinesApi
        .peer<{ items: PeerNeed[] }>(peer, "GET", "needs-you")
        .then((r) => {
          if (!live) return;
          setItems((r.items || []).filter((n) => (!!n.sessionId && want.has(raw(n.sessionId))) || (!!n.threadId && want.has(raw(n.threadId)))));
          setSince(0);
        })
        .catch(() => live && setSince((s) => s || Date.now()));
    void load();
    const stop = everyVisible(load, 4000);
    return () => ((live = false), stop());
  }, [peer, key, kick]);
  const shown = items.filter((n) => !gone[n.key]);
  if (since) return (
    <section className="peer-needs compact" aria-label={`Requests on ${peer}`}>
      <PeerDown since={since} retry={() => setKick((k) => k + 1)} />
    </section>
  );
  if (!shown.length) return null;
  const decide = (n: PeerNeed, b: "allow" | "deny") => {
    if (b === "allow" && isPeerHighRisk(n) && !confirm.check(n.key)) return;
    if (b === "deny") confirm.clear();
    void decidePeer(peer, n, b).then((ok) => ok && setGone((g) => ({ ...g, [n.key]: true })));
  };
  return (
    <section className="peer-needs compact" aria-label={`Requests on ${peer}`}>
      {shown.map((n) => {
        const high = isPeerHighRisk(n);
        const risk = n.approval?.risk || (high ? "high" : "");
        const riskCls = risk === "high" ? "p-err" : risk === "low" ? "p-ok" : "p-need";
        const preview = peerInputPreview(n.approval);
        const armed = confirm.armedKey === n.key;
        return (
          <div key={n.key} className="peer-need">
            <div style={{ minWidth: 0 }}>
              <b>{n.title || n.agent || n.kind}</b>{" "}
              {risk && <span className={`pill ${riskCls}`}>{risk} risk</span>}
              <div className="muted sm">{n.approval?.summary || n.message || n.kind}</div>
              {n.approval?.riskReason && <div className="sm">{n.approval.riskReason}</div>}
              {preview && (
                <div className="muted sm mono" style={{ maxHeight: "26vh", overflow: "auto", whiteSpace: "pre-wrap", overflowWrap: "anywhere" }}>
                  {preview}
                </div>
              )}
              {armed && <div className="muted xs">Press again within 4 s to confirm high-risk allow</div>}
            </div>
            {canDecidePeer(n) && act ? (
              <div className="btns">
                <button
                  className="btn sm allow"
                  onKeyDown={(e) => {
                    if (e.repeat && e.key === "Enter") e.preventDefault();
                  }}
                  onClick={() => decide(n, "allow")}
                >
                  {armed ? "Confirm Allow" : "Allow"}
                </button>
                <button className="btn sm deny" onClick={() => decide(n, "deny")}>Deny</button>
              </div>
            ) : (
              <span className="muted sm">Answer on {peer}</span>
            )}
          </div>
        );
      })}
    </section>
  );
}

const ACTIVE = new Set(["running", "awaiting-input", "awaiting-permission"]);

/** Each online peer's active sessions, then its latest ones, under the thread list. */
export function PeerThreads() {
  const feed = usePeerFeed(true);
  if (!feed.peers.length) return null;
  return (
    <div className="peer-threads" aria-label="Other machines">
      {feed.peers.map((p) => {
        const l = feed.sessions[p.name] || [];
        const shown = [...l.filter((s) => ACTIVE.has(s.state)), ...l.filter((s) => !ACTIVE.has(s.state)).slice(0, 5)].slice(0, 12);
        const waiting = (feed.needs[p.name] || []).length;
        return (
          <div key={p.name} className="peer-tgroup">
            <Link className="peer-thead" to={`/m/${encodeURIComponent(p.name)}`}>
              <span className="peer-chip">{p.name}</span>
              <span className="muted sm">{p.level}</span>
              {waiting > 0 && <span className="peer-wait">{waiting} need you</span>}
              <PeerDown since={feed.down[p.name]} retry={feed.retry} />
            </Link>
            {shown.map((s) => (
              <Link key={s.id} className="peer-trow" to={`/m/${encodeURIComponent(p.name)}?s=${encodeURIComponent(s.id)}`}>
                <span className={`peer-dot ${ACTIVE.has(s.state) ? (s.state === "running" ? "run" : "need") : ""}`} />
                <span className="trunc">{s.title || (s.firstMessage || "").slice(0, 60) || s.id}</span>
                <span className="muted xs">
                  {PEER_PLACE[s.entrypoint || ""] || ""} · {fmtAgo(s.lastActivityAt)}
                </span>
              </Link>
            ))}
          </div>
        );
      })}
    </div>
  );
}
