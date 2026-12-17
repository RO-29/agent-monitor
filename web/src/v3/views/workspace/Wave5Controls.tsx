// Contextual Wave 5 native transport badges, ACP model_config pickers, and provider controls.
import { useCallback, useEffect, useRef, useState } from "react";
import { showToast } from "../../../app/toast";
import { ApiError } from "../../api/client";
import type { AcpConfigOption, ThreadCapabilities } from "../../api/capabilities";
import { orchApi, setThreadConfig } from "../../api/orch";
import {
  buildClaudeDeepLink,
  formatOpenCodeStatus,
  parseAcpConfigChoices,
  resolveActiveTransport,
  transportMeta,
  wave5Api,
  type ClaudeCoworkResponse,
  type ClaudeDaemonRosterResponse,
  type CodexBridgeStatusResponse,
  type CodexHooksStatusResponse,
  type CursorDaemonQueueTurn,
  type CursorDaemonRestoreResult,
  type CursorDaemonStatusResponse,
  type OpenCodeChild,
  type OpenCodeDiff,
  type OpenCodeTodo,
  type PiSessionAction,
} from "../../api/wave5";
import { FoldBox } from "../../components/fold";
import "../../styles/wave5.css";

// Hook for brief delivery confirmation chip when a send response returns `transport`.
export function useSentTransport() {
  const [sent, setSent] = useState<string>("");
  useEffect(() => {
    if (!sent) return;
    const t = window.setTimeout(() => setSent(""), 4500);
    return () => window.clearTimeout(t);
  }, [sent]);
  const note = useCallback((transport?: string) => {
    if (transport) setSent(transport);
  }, []);
  return { sent, note };
}

export function TransportPill({
  agent,
  caps,
  driven,
  claudeUdsReady,
  paneOk,
  sentTransport,
  onOpenControls,
}: {
  agent: string;
  caps?: ThreadCapabilities | null;
  driven?: boolean;
  claudeUdsReady?: boolean;
  paneOk?: boolean;
  sentTransport?: string;
  onOpenControls?: () => void;
}) {
  const sentInfo = transportMeta(sentTransport);
  const active = resolveActiveTransport({ agent, caps, driven, claudeUdsReady, paneOk });
  if (!sentInfo && !active) return null;
  return (
    <>
      {active &&
        (onOpenControls ? (
          <button
            type="button"
            className={`w5-pill-btn${active.native ? " is-native" : ""}`}
            onClick={onOpenControls}
            title={`${active.title} (open native controls)`}
          >
            <span className={`w5-dot ${active.native ? "is-ok" : "is-accent"}`} aria-hidden="true" />
            <span>{active.label}</span>
          </button>
        ) : (
          <span className={`w5-pill${active.native ? " is-native" : ""}`} title={active.title}>
            <span className={`w5-dot ${active.native ? "is-ok" : "is-accent"}`} aria-hidden="true" />
            <span>{active.label}</span>
          </span>
        ))}
      {sentInfo && (
        <span className="w5-pill is-sent" role="status" title={`Last message delivered via ${sentInfo.code}`}>
          <span>Sent via {sentInfo.label}</span>
        </span>
      )}
    </>
  );
}

// ACP model_config option pickers (context, fast, maxMode, etc.) for driven Cursor/ACP threads.
export function AcpConfigPills({
  threadId,
  options,
  disabled,
  onUpdated,
}: {
  threadId: string;
  options?: AcpConfigOption[];
  disabled?: boolean;
  onUpdated?: () => void;
}) {
  const [busyId, setBusyId] = useState("");
  const [localVal, setLocalVal] = useState<Record<string, string>>({});
  useEffect(() => {
    setLocalVal({});
  }, [threadId, options]);

  const list = (options || []).filter((o) => {
    const id = (o.id || "").toLowerCase();
    // Skip model/mode/effort if already shown as primary ComposerPills.
    if (id === "model" || id === "mode" || id === "effort" || id === "reasoning_effort") return false;
    return parseAcpConfigChoices(o).length > 0;
  });
  if (!list.length) return null;

  const clearLocal = (id: string) => {
    setLocalVal((prev) => {
      if (!(id in prev)) return prev;
      const next = { ...prev };
      delete next[id];
      return next;
    });
  };

  const pick = async (opt: AcpConfigOption, val: string) => {
    if (!val || busyId) return;
    setBusyId(opt.id);
    setLocalVal((prev) => ({ ...prev, [opt.id]: val }));
    try {
      await setThreadConfig(threadId, opt.id, val);
      if (onUpdated) onUpdated();
      else clearLocal(opt.id);
    } catch (e) {
      clearLocal(opt.id);
      showToast("Config update failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyId("");
    }
  };

  return (
    <>
      {list.map((opt) => {
        const choices = parseAcpConfigChoices(opt);
        const pending = localVal[opt.id];
        const validPending = pending && choices.some((c) => c.value === pending) ? pending : undefined;
        const cur = validPending ?? opt.currentValue ?? opt.value ?? choices[0]?.value ?? "";
        const label = opt.name || opt.id;
        return (
          <label key={opt.id} className="hg-pill" title={`${label}: ${cur}`}>
            <select
              aria-label={label}
              value={cur}
              disabled={disabled || busyId === opt.id}
              onChange={(e) => void pick(opt, e.target.value)}
            >
              {choices.map((c) => (
                <option key={c.value} value={c.value}>
                  {label}: {c.label}
                </option>
              ))}
            </select>
          </label>
        );
      })}
    </>
  );
}

// Inline subtle bar shown above composer only for Codex Desktop followup/wake state.
export function CodexInlineBar({
  codexSessionId,
  codexDesk,
  wakeEligible,
  composerText,
  onClearComposer,
  onOpenControls,
}: {
  codexSessionId: string;
  codexDesk: boolean;
  wakeEligible: boolean;
  composerText?: string;
  onClearComposer?: () => void;
  onOpenControls?: () => void;
}) {
  const [hooksState, setHooksState] = useState<CodexHooksStatusResponse | null>(null);
  const [busy, setBusy] = useState("");
  const seqRef = useRef(0);

  const load = useCallback(async () => {
    if (!codexDesk && !wakeEligible) return;
    const seq = ++seqRef.current;
    try {
      const r = await wave5Api.codexHooksStatus();
      if (seqRef.current === seq) setHooksState(r);
    } catch {
      /* daemon may not expose Wave 5 */
    }
  }, [codexDesk, wakeEligible]);

  useEffect(() => {
    void load();
    return () => {
      seqRef.current++;
    };
  }, [load, codexSessionId]);

  if (!codexDesk && !wakeEligible) return null;

  const bareId = codexSessionId.includes(":") ? codexSessionId.slice(codexSessionId.indexOf(":") + 1) : codexSessionId;
  const sess = hooksState?.sessions?.find((s) => s.sessionId === bareId || s.sessionId === codexSessionId);
  const deliveredFollowups = sess?.consecutiveFollowups || 0;
  const installed = hooksState?.hooks?.installed;

  // Keep calm: only show inline bar if hooks are missing on Desktop, wake is eligible, or auto-followups ran.
  if (!deliveredFollowups && installed !== false && !wakeEligible) return null;

  const clearFollowup = async () => {
    if (!bareId || busy) return;
    setBusy("clear");
    try {
      await wave5Api.codexHooksClearFollowup(bareId);
      showToast("Cleared queued Codex followup");
      await load();
    } catch (e) {
      showToast("Could not clear followup", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const wakeDesktop = async () => {
    if (!bareId || busy) return;
    const msg = (composerText || "").trim() || "Continue from where you left off.";
    setBusy("wake");
    try {
      await wave5Api.codexDesktopWake({ threadId: bareId, message: msg });
      if ((composerText || "").trim()) onClearComposer?.();
      showToast("Woke Codex Desktop thread");
    } catch (e) {
      showToast("Wake failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  return (
    <div className="w5-inline-bar" role="status">
      {installed === false && (
        <span className="w5-pill is-warn" title="Run bash bin/install-codex-hooks.sh to enable Codex lifecycle hooks">
          <span className="w5-dot is-warn" aria-hidden="true" />
          <span>Codex Hooks not installed</span>
        </span>
      )}
      {deliveredFollowups > 0 && (
        <span className="w5-pill is-native" title="Stop hook followups already delivered in this session">
          <span>Auto-followups sent ({deliveredFollowups})</span>
        </span>
      )}
      {installed !== false && bareId && (
        <button type="button" className="btn sm ghost" disabled={!!busy} onClick={() => void clearFollowup()}>
          {busy === "clear" ? "Clearing..." : "Clear Followup"}
        </button>
      )}
      <span className="w5-inline-spacer" />
      {wakeEligible && bareId && (
        <button
          type="button"
          className="btn sm pri"
          disabled={!!busy}
          onClick={() => void wakeDesktop()}
          title="Wake idle Codex Desktop thread via POST /api/codex-desktop/wake"
        >
          {busy === "wake" ? "Waking..." : (composerText || "").trim() ? "Wake with draft" : "Wake Desktop"}
        </button>
      )}
      {onOpenControls && (
        <button type="button" className="btn sm ghost" onClick={onOpenControls}>
          Codex Native
        </button>
      )}
    </div>
  );
}

// One-click Claude Desktop deep link launcher.
export async function launchClaudeDesktopDeeplink(opts: {
  sessionId?: string;
  folder?: string;
  needsInput?: boolean;
}) {
  const r = await wave5Api.claudeDeeplink(buildClaudeDeepLink({ ...opts, open: true }));
  showToast(r.opened ? "Opened in Claude Desktop" : "Claude deep link ready", r.url);
}

// ── Contextual Wave 5 Drawer (opened from Header pill or BarMenu) ──

export interface Wave5DrawerProps {
  open: boolean;
  onClose: () => void;
  agent: string;
  threadId: string;
  sessionId: string;
  cwd?: string;
  driven?: boolean;
  needsInput?: boolean;
  caps?: ThreadCapabilities | null;
  onReloadCaps?: () => void;
  onRenamed?: (title: string) => void;
}

export function Wave5Drawer(props: Wave5DrawerProps) {
  const { open, onClose, agent } = props;
  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open, onClose]);

  if (!open) return null;
  const key = (agent || "").toLowerCase().split(":")[0];
  const title =
    key === "claude"
      ? "Claude Native"
      : key === "codex"
        ? "Codex Native"
        : key === "cursor" || key === "cursor-agent"
          ? "Cursor Daemon & ACP"
          : key === "opencode"
            ? "OpenCode Native"
            : key === "pi"
              ? "Pi Native"
              : "Native Controls";

  return (
    <div className="w5-backdrop" onClick={onClose} role="dialog" aria-modal="true" aria-label={title}>
      <div className="w5-modal" onClick={(e) => e.stopPropagation()}>
        <div className="w5-modal-h">
          <span className="w5-modal-title">{title}</span>
          <span className="w5-inline-spacer" />
          <button type="button" className="btn sm ghost" onClick={onClose} aria-label="Close native controls">
            Close
          </button>
        </div>
        <div className="w5-modal-body">
          {key === "claude" && <ClaudeSection key={`${props.threadId}:${props.sessionId}`} {...props} />}
          {key === "codex" && <CodexSection key={`${props.threadId}:${props.sessionId}`} {...props} />}
          {(key === "cursor" || key === "cursor-agent") && <CursorSection key={`${props.threadId}:${props.sessionId}`} {...props} />}
          {key === "opencode" && <OpenCodeSection key={`${props.threadId}:${props.sessionId}:${props.driven ? 1 : 0}`} {...props} />}
          {key === "pi" && <PiSection key={`${props.threadId}:${props.sessionId}:${props.driven ? 1 : 0}`} {...props} />}
        </div>
      </div>
    </div>
  );
}

function bareSessionId(sid: string): string {
  return sid.includes(":") ? sid.slice(sid.indexOf(":") + 1) : sid;
}

function ClaudeSection({ sessionId, cwd, needsInput, caps }: Wave5DrawerProps) {
  const [roster, setRoster] = useState<ClaudeDaemonRosterResponse | null>(null);
  const [cowork, setCowork] = useState<ClaudeCoworkResponse | null>(null);
  const [busy, setBusy] = useState("");
  const [err, setErr] = useState("");
  const seqRef = useRef(0);

  const load = useCallback(async () => {
    const seq = ++seqRef.current;
    setErr("");
    try {
      const [r, c] = await Promise.all([
        wave5Api.claudeDaemonRoster().catch(() => null),
        wave5Api.claudeCowork().catch(() => null),
      ]);
      if (seqRef.current !== seq) return;
      setRoster(r);
      setCowork(c);
    } catch (e) {
      if (seqRef.current === seq) setErr((e as Error).message);
    }
  }, []);

  useEffect(() => {
    void load();
    return () => {
      seqRef.current++;
    };
  }, [load]);

  const openDesktop = async (forceNeedsInput = false) => {
    setBusy("deeplink");
    try {
      await launchClaudeDesktopDeeplink({ sessionId, folder: cwd, needsInput: forceNeedsInput || needsInput });
    } catch (e) {
      showToast("Deep link failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const w5 = caps?.wave5;
  const extras = cowork?.codeTabExtras;
  const waitingCount = Array.isArray(extras?.waitingInput) ? extras.waitingInput.length : Object.keys(extras?.waitingInput || {}).length;
  const limitCount = Array.isArray(extras?.limitHeld) ? extras.limitHeld.length : Object.keys(extras?.limitHeld || {}).length;
  const coworkSessions = cowork?.sessions || [];
  const rosterWorkers = roster?.workers || [];

  return (
    <>
      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Desktop Handoff & UDS</span>
          <span className={`w5-pill${w5?.claudeUdsReady ? " is-native" : ""}`}>
            <span className={`w5-dot ${w5?.claudeUdsReady ? "is-ok" : ""}`} aria-hidden="true" />
            <span>{w5?.claudeUdsReady ? "UDS Live & Peer Ready" : "Standard"}</span>
          </span>
        </div>
        {w5?.claudeLiveStatus && (
          <div className="w5-row">
            <span className="muted">Live status</span>
            <span className="mono">{w5.claudeLiveStatus}</span>
          </div>
        )}
        <div className="w5-actions">
          <button type="button" className="btn sm pri" disabled={!!busy} onClick={() => void openDesktop(false)}>
            {busy === "deeplink" ? "Opening..." : "Open in Claude Desktop"}
          </button>
          <button type="button" className="btn sm ghost" disabled={!!busy} onClick={() => void openDesktop(true)}>
            Open Needs Input
          </button>
          <button type="button" className="btn sm ghost" onClick={() => void load()}>
            Refresh
          </button>
        </div>
      </div>

      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Cowork Sessions</span>
          <span className="muted">{cowork ? cowork.count : "..."}</span>
        </div>
        {(waitingCount > 0 || limitCount > 0) && (
          <div className="w5-actions">
            {waitingCount > 0 && <span className="w5-pill is-warn">{waitingCount} waiting input</span>}
            {limitCount > 0 && <span className="w5-pill is-warn">{limitCount} limit held</span>}
          </div>
        )}
        {!cowork ? (
          <div className="w5-sub">Loading Cowork state...</div>
        ) : coworkSessions.length === 0 ? (
          <div className="w5-sub">No live Cowork sessions detected.</div>
        ) : (
          <div className="w5-list">
            {coworkSessions.slice(0, 8).map((s) => (
              <div key={s.sessionId} className="w5-item">
                <div className="w5-row-col">
                  <span className="trunc">{s.title || s.initialMessage || s.sessionId}</span>
                  <span className="w5-sub">
                    {[s.status || s.lifecycleState, s.model, s.lastToolName].filter(Boolean).join(" · ")}
                  </span>
                </div>
                <span className="w5-pill">{s.status || "idle"}</span>
              </div>
            ))}
          </div>
        )}
      </div>

      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Daemon Roster (claude --bg)</span>
          <span className="muted">{roster ? roster.count : "..."}</span>
        </div>
        {!roster ? (
          <div className="w5-sub">Loading daemon roster...</div>
        ) : rosterWorkers.length === 0 ? (
          <div className="w5-sub">No background Claude daemon workers running.</div>
        ) : (
          <div className="w5-list">
            {rosterWorkers.slice(0, 8).map((w) => (
              <div key={w.id} className="w5-item">
                <div className="w5-row-col">
                  <span className="trunc">{w.name || w.sessionId || w.id}</span>
                  <span className="w5-sub">
                    {[w.status, w.pid ? `pid ${w.pid}` : "", w.ptySockExists ? "PTY" : "", w.messagingSockExists ? "UDS" : ""].filter(Boolean).join(" · ")}
                  </span>
                </div>
                <span className={`w5-pill${w.alive ? " is-native" : ""}`}>{w.alive ? "alive" : "stopped"}</span>
              </div>
            ))}
          </div>
        )}
      </div>
      {err && <div className="w5-err">{err}</div>}
    </>
  );
}

function CodexSection({ sessionId, caps }: Wave5DrawerProps) {
  const bare = bareSessionId(sessionId);
  const [hooks, setHooks] = useState<CodexHooksStatusResponse | null>(null);
  const [bridges, setBridges] = useState<CodexBridgeStatusResponse | null>(null);
  const [followup, setFollowup] = useState("");
  const [lastQueued, setLastQueued] = useState<number | null>(null);
  const [wakeMsg, setWakeMsg] = useState("");
  const [steerMsg, setSteerMsg] = useState("");
  const [busy, setBusy] = useState("");
  const [err, setErr] = useState("");
  const seqRef = useRef(0);

  const load = useCallback(async () => {
    const seq = ++seqRef.current;
    setErr("");
    try {
      const [h, b] = await Promise.all([
        wave5Api.codexHooksStatus().catch(() => null),
        wave5Api.codexBridgeStatus().catch(() => null),
      ]);
      if (seqRef.current !== seq) return;
      setHooks(h);
      setBridges(b);
    } catch (e) {
      if (seqRef.current === seq) setErr((e as Error).message);
    }
  }, []);

  useEffect(() => {
    void load();
    return () => {
      seqRef.current++;
    };
  }, [load]);

  const mySess = hooks?.sessions?.find((s) => s.sessionId === bare || s.sessionId === sessionId);
  // Require exact live threadId match (fall back to meta.threadId only when live status omits it).
  const attachedBridge = bare
    ? bridges?.bridges?.find((b) => {
        if (!b.status) return false;
        const liveTid = (b.status.threadId || "").trim();
        if (liveTid) return liveTid === bare;
        return (b.meta.threadId || "").trim() === bare;
      })
    : undefined;

  const queueFollowup = async () => {
    const prompt = followup.trim();
    if (!bare || !prompt || busy) return;
    setBusy("followup");
    try {
      const r = await wave5Api.codexHooksQueueFollowup({ sessionId: bare, prompt });
      setFollowup("");
      setLastQueued(r.queued);
      showToast("Queued Codex Stop followup", `${r.queued} queued`);
      await load();
    } catch (e) {
      showToast("Followup failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const clearFollowup = async () => {
    if (!bare || busy) return;
    setBusy("clear");
    try {
      await wave5Api.codexHooksClearFollowup(bare);
      setLastQueued(0);
      showToast("Cleared queued Codex followup");
      await load();
    } catch (e) {
      showToast("Clear failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const wake = async () => {
    const message = wakeMsg.trim() || "Continue from where you left off.";
    if (!bare || busy) return;
    setBusy("wake");
    try {
      await wave5Api.codexDesktopWake({ threadId: bare, message });
      setWakeMsg("");
      showToast("Woke Codex Desktop thread");
    } catch (e) {
      showToast("Wake failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const bridgeSteer = async () => {
    const text = steerMsg.trim();
    if (!attachedBridge || !text || busy) return;
    setBusy("steer");
    try {
      await wave5Api.codexBridgeAction({
        socketPath: attachedBridge.meta.socketPath,
        action: "steer",
        threadId: attachedBridge.status?.threadId || bare || undefined,
        turnId: attachedBridge.status?.activeTurnId || undefined,
        text,
      });
      setSteerMsg("");
      showToast("Steered via Codex Bridge");
      await load();
    } catch (e) {
      showToast("Steer failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const bridgeInterrupt = async () => {
    if (!attachedBridge || busy) return;
    setBusy("interrupt");
    try {
      await wave5Api.codexBridgeAction({
        socketPath: attachedBridge.meta.socketPath,
        action: "interrupt",
        threadId: attachedBridge.status?.threadId || bare || undefined,
        turnId: attachedBridge.status?.activeTurnId || undefined,
      });
      showToast("Interrupted via Codex Bridge");
      await load();
    } catch (e) {
      showToast("Interrupt failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const copyInstallCmd = () => {
    void navigator.clipboard?.writeText("bash bin/install-codex-hooks.sh");
    showToast("Copied setup command");
  };

  return (
    <>
      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Codex Lifecycle Hooks</span>
          <span className={`w5-pill ${hooks?.hooks?.installed ? "is-native" : "is-warn"}`}>
            <span className={`w5-dot ${hooks?.hooks?.installed ? "is-ok" : "is-warn"}`} aria-hidden="true" />
            <span>{hooks ? (hooks.hooks?.installed ? "Installed" : "Not installed") : "..."}</span>
          </span>
        </div>
        {hooks && !hooks.hooks?.installed && (
          <div className="w5-code-hint">
            <span>bash bin/install-codex-hooks.sh</span>
            <button type="button" className="btn sm ghost" onClick={copyInstallCmd}>
              Copy
            </button>
          </div>
        )}
        {mySess && (
          <div className="w5-row">
            <span className="muted">Hook state</span>
            <span className="mono">
              {[
                mySess.state,
                mySess.lastEvent,
                mySess.consecutiveFollowups ? `${mySess.consecutiveFollowups} sent` : "",
              ]
                .filter(Boolean)
                .join(" · ")}
            </span>
          </div>
        )}
        {lastQueued !== null && (
          <div className="w5-row">
            <span className="muted">Pending followups</span>
            <span className="mono">{lastQueued}</span>
          </div>
        )}
        <div className="w5-input-row">
          <input
            className="w5-input"
            value={followup}
            placeholder="Queue Stop hook followup prompt..."
            onChange={(e) => setFollowup(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") void queueFollowup();
            }}
          />
          <button type="button" className="btn sm pri" disabled={!!busy || !followup.trim() || !bare} onClick={() => void queueFollowup()}>
            {busy === "followup" ? "..." : "Queue"}
          </button>
          <button type="button" className="btn sm ghost" disabled={!!busy || !bare} onClick={() => void clearFollowup()}>
            Clear
          </button>
        </div>
      </div>

      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Codex Desktop Wake</span>
          {caps?.wave5?.codexWakeEligible && <span className="w5-pill is-native">Eligible</span>}
        </div>
        <div className="w5-input-row">
          <input
            className="w5-input"
            value={wakeMsg}
            placeholder="Message to wake idle Desktop thread..."
            onChange={(e) => setWakeMsg(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") void wake();
            }}
          />
          <button type="button" className="btn sm pri" disabled={!!busy || !bare} onClick={() => void wake()}>
            {busy === "wake" ? "Waking..." : "Wake"}
          </button>
        </div>
      </div>

      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Codex Bridge</span>
          <span className={`w5-pill${attachedBridge ? " is-native" : ""}`}>
            {attachedBridge ? `PID ${attachedBridge.meta.pid}` : "No bridge attached"}
          </span>
        </div>
        {attachedBridge ? (
          <>
            <div className="w5-sub">
              {[
                attachedBridge.status?.threadId ? `thread ${attachedBridge.status.threadId.slice(0, 8)}` : "",
                attachedBridge.status?.activeTurnId ? `turn ${attachedBridge.status.activeTurnId.slice(0, 8)}` : "idle",
              ]
                .filter(Boolean)
                .join(" · ")}
            </div>
            <div className="w5-input-row">
              <input
                className="w5-input"
                value={steerMsg}
                placeholder="Steer live bridge turn..."
                onChange={(e) => setSteerMsg(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") void bridgeSteer();
                }}
              />
              <button type="button" className="btn sm pri" disabled={!!busy || !steerMsg.trim()} onClick={() => void bridgeSteer()}>
                Steer
              </button>
              <button type="button" className="btn sm deny" disabled={!!busy} onClick={() => void bridgeInterrupt()}>
                Interrupt
              </button>
            </div>
          </>
        ) : (
          <div className="w5-sub">Start Codex through codex-bridge to enable live steer and interrupt.</div>
        )}
      </div>
      {err && <div className="w5-err">{err}</div>}
    </>
  );
}

function CursorSection({ threadId, sessionId, driven, caps, onReloadCaps }: Wave5DrawerProps) {
  const bare = bareSessionId(sessionId);
  const [status, setStatus] = useState<CursorDaemonStatusResponse | null>(null);
  const [queue, setQueue] = useState<CursorDaemonQueueTurn[]>([]);
  const [queueUnsupported, setQueueUnsupported] = useState(false);
  const [editId, setEditId] = useState("");
  const [editText, setEditText] = useState("");
  const [baseTurnCount, setBaseTurnCount] = useState("1");
  const [restorePreview, setRestorePreview] = useState<CursorDaemonRestoreResult | null>(null);
  const [previewFor, setPreviewFor] = useState<{ sessionId: string; count: number } | null>(null);
  const [confirmRestore, setConfirmRestore] = useState(false);
  const [confirmStopDaemon, setConfirmStopDaemon] = useState(false);
  const [busy, setBusy] = useState("");
  const [err, setErr] = useState("");
  const seqRef = useRef(0);

  const parsedTurnCount = /^\d+$/.test(baseTurnCount.trim()) ? Number.parseInt(baseTurnCount.trim(), 10) : null;
  const previewMatches =
    parsedTurnCount !== null &&
    restorePreview !== null &&
    previewFor !== null &&
    previewFor.sessionId === bare &&
    previewFor.count === parsedTurnCount;

  useEffect(() => {
    setRestorePreview(null);
    setPreviewFor(null);
    setConfirmRestore(false);
  }, [bare, baseTurnCount]);

  const load = useCallback(async () => {
    const seq = ++seqRef.current;
    setErr("");
    try {
      const st = await wave5Api.cursorDaemonStatus(true);
      if (seqRef.current !== seq) return;
      setStatus(st);
      const qCaps = st.capabilities || st.runtime?.capabilities;
      if (st.running && bare) {
        if (qCaps && qCaps.hasQueueControls === false) {
          setQueueUnsupported(true);
          setQueue([]);
        } else {
          try {
            const qr = await wave5Api.cursorDaemonQueue(bare);
            if (seqRef.current !== seq) return;
            setQueue(qr.turns || []);
            setQueueUnsupported(false);
          } catch (qe) {
            if (seqRef.current !== seq) return;
            if (qe instanceof ApiError && qe.status === 501) {
              setQueueUnsupported(true);
              setQueue([]);
            }
          }
        }
      } else {
        setQueue([]);
      }
    } catch (e) {
      if (seqRef.current === seq) setErr((e as Error).message);
    }
  }, [bare]);

  useEffect(() => {
    void load();
    return () => {
      seqRef.current++;
    };
  }, [load]);

  const startDaemon = async () => {
    setBusy("start");
    try {
      await wave5Api.cursorDaemonStart();
      showToast("Cursor daemon started");
      await load();
      onReloadCaps?.();
    } catch (e) {
      showToast("Could not start daemon", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const stopDaemon = async () => {
    setBusy("stop");
    setConfirmStopDaemon(false);
    try {
      await wave5Api.cursorDaemonStop();
      showToast("Cursor daemon stopped");
      await load();
      onReloadCaps?.();
    } catch (e) {
      showToast("Could not stop daemon", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const queueAct = async (action: "hold" | "cancel" | "reorder" | "edit", opts?: { turnId?: string; hold?: boolean; turnIds?: string[]; text?: string }) => {
    if (!bare || busy) return;
    setBusy(`q:${action}`);
    try {
      await wave5Api.cursorDaemonQueueAction({
        action,
        sessionId: bare,
        ...opts,
      });
      setEditId("");
      setEditText("");
      showToast(`Queue ${action} applied`);
      await load();
    } catch (e) {
      if (e instanceof ApiError && e.status === 501) {
        setQueueUnsupported(true);
        showToast("Queue controls not supported on this build", "Requires 75-method Grok Build daemon.");
      } else {
        showToast("Queue action failed", (e as Error).message, { kind: "alert" });
      }
    } finally {
      setBusy("");
    }
  };

  const restoreCheckpoints = async (dryRun: boolean) => {
    if (!bare || busy || parsedTurnCount === null) return;
    if (!dryRun && !previewMatches) {
      showToast("Preview required", "Run Preview for this turn count before restoring.", { kind: "alert" });
      return;
    }
    setBusy(dryRun ? "dry" : "restore");
    if (!dryRun) setConfirmRestore(false);
    try {
      const r = await wave5Api.cursorDaemonRestoreCheckpoints({
        sessionId: bare,
        baseTurnCount: parsedTurnCount,
        dryRun,
      });
      setRestorePreview(r.result || null);
      setPreviewFor({ sessionId: bare, count: parsedTurnCount });
      showToast(dryRun ? "Checkpoint preview loaded" : "Checkpoints restored");
    } catch (e) {
      showToast("Checkpoint restore failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const dCaps = status?.capabilities || status?.runtime?.capabilities;
  const methods = dCaps?.methodCount;
  const appLabel = status?.runtime?.appName || (methods && methods >= 70 ? "Grok Build" : "Cursor");
  const canQueueOps = !!status?.running && !queueUnsupported && dCaps?.hasQueueControls !== false;

  return (
    <>
      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>agent-host-daemon</span>
          <span className={`w5-pill${status?.running ? " is-native" : ""}`}>
            <span className={`w5-dot ${status?.running ? "is-ok" : ""}`} aria-hidden="true" />
            <span>{status ? (status.running ? "Running" : "Stopped") : "..."}</span>
          </span>
        </div>
        <div className="w5-sub">
          {[appLabel, methods ? `${methods} methods` : "", dCaps?.hasQueueControls ? "Queue RPC" : "Basic RPC"].filter(Boolean).join(" · ")}
        </div>
        <div className="w5-actions">
          {!status?.running ? (
            <button type="button" className="btn sm pri" disabled={!!busy} onClick={() => void startDaemon()}>
              {busy === "start" ? "Starting..." : "Start Daemon"}
            </button>
          ) : (
            <button type="button" className="btn sm deny" disabled={!!busy} onClick={() => setConfirmStopDaemon(true)}>
              {busy === "stop" ? "Stopping..." : "Stop Global Daemon"}
            </button>
          )}
          <button type="button" className="btn sm ghost" onClick={() => void load()}>
            Refresh
          </button>
        </div>
        {confirmStopDaemon && (
          <div className="w5-confirm" role="alert">
            <span>
              Stop the shared agent-host-daemon? This disconnects all active Cursor daemon sessions
              {status?.pendingInteractionsCount ? ` and clears ${status.pendingInteractionsCount} pending interaction(s)` : ""}.
            </span>
            <div className="w5-actions">
              <button type="button" className="btn sm deny" disabled={!!busy} onClick={() => void stopDaemon()}>
                Confirm Stop Daemon
              </button>
              <button type="button" className="btn sm ghost" disabled={!!busy} onClick={() => setConfirmStopDaemon(false)}>
                Cancel
              </button>
            </div>
          </div>
        )}
      </div>

      {driven && (caps?.wave5?.modelConfig?.length || 0) > 0 && (
        <div className="w5-sec">
          <div className="w5-sec-h">
            <span>ACP Model Config</span>
          </div>
          <div className="w5-actions">
            <AcpConfigPills threadId={threadId} options={caps?.wave5?.modelConfig} onUpdated={onReloadCaps} />
          </div>
        </div>
      )}

      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Daemon Queue</span>
          <span className="muted">{queueUnsupported ? "64-method (read-only)" : `${queue.length}`}</span>
        </div>
        {queueUnsupported ? (
          <div className="w5-sub">Queue hold, cancel, reorder, and edit require the 75-method Grok Build daemon (HTTP 501 on 64-method Cursor).</div>
        ) : !status?.running ? (
          <div className="w5-sub">Start agent-host-daemon to inspect queued turns.</div>
        ) : queue.length === 0 ? (
          <div className="w5-sub">No queued daemon turns for this session.</div>
        ) : (
          <div className="w5-list">
            {queue.map((qt, i) => {
              const tid = qt.turnId || String(i);
              const label = typeof qt.action === "string" ? qt.action : JSON.stringify(qt.action || {}).slice(0, 80);
              return (
                <div key={tid} className="w5-item">
                  <div className="w5-row-col">
                    <span className="trunc mono">{tid}</span>
                    <span className="w5-sub">{label}</span>
                    {editId === tid && (
                      <div className="w5-input-row">
                        <input className="w5-input" value={editText} onChange={(e) => setEditText(e.target.value)} placeholder="Updated turn text..." />
                        <button type="button" className="btn sm pri" disabled={!canQueueOps || !editText.trim()} onClick={() => void queueAct("edit", { turnId: tid, text: editText.trim() })}>
                          Save
                        </button>
                      </div>
                    )}
                  </div>
                  <div className="w5-actions">
                    <button type="button" className="btn sm ghost" disabled={!canQueueOps || !!busy} onClick={() => void queueAct("hold", { turnId: tid, hold: true })}>
                      Hold
                    </button>
                    {i > 0 && (
                      <button
                        type="button"
                        className="btn sm ghost"
                        disabled={!canQueueOps || !!busy}
                        onClick={() => {
                          const ids = queue.map((x) => x.turnId || "").filter(Boolean);
                          if (ids.length === queue.length) {
                            const next = [...ids];
                            [next[i - 1], next[i]] = [next[i], next[i - 1]];
                            void queueAct("reorder", { turnIds: next });
                          }
                        }}
                      >
                        Up
                      </button>
                    )}
                    <button type="button" className="btn sm ghost" disabled={!canQueueOps || !!busy} onClick={() => setEditId(editId === tid ? "" : tid)}>
                      Edit
                    </button>
                    <button type="button" className="btn sm deny" disabled={!canQueueOps || !!busy} onClick={() => void queueAct("cancel", { turnId: tid })}>
                      Cancel
                    </button>
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </div>

      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Restore Checkpoints</span>
        </div>
        <div className="w5-input-row">
          <input
            className="w5-input"
            type="number"
            min={0}
            step={1}
            value={baseTurnCount}
            onChange={(e) => setBaseTurnCount(e.target.value)}
            placeholder="Base turn count (0 or greater)"
            aria-label="Base turn count"
          />
          <button
            type="button"
            className="btn sm ghost"
            disabled={!status?.running || !bare || parsedTurnCount === null || !!busy}
            onClick={() => void restoreCheckpoints(true)}
          >
            {busy === "dry" ? "..." : "Preview"}
          </button>
          <button
            type="button"
            className="btn sm deny"
            disabled={!status?.running || !bare || !previewMatches || !!busy}
            onClick={() => setConfirmRestore(true)}
            title={previewMatches ? "Confirm restoring workspace files to this turn count" : "Run Preview for this turn count first"}
          >
            {busy === "restore" ? "..." : "Restore"}
          </button>
        </div>
        {parsedTurnCount === null && <div className="w5-err">Enter a valid non-negative integer turn count.</div>}
        {previewMatches && restorePreview && (
          <div className="w5-sub">
            {restorePreview.paths?.length
              ? `Preview for turn ${parsedTurnCount}: ${restorePreview.paths.length} path(s): ${restorePreview.paths.slice(0, 4).join(", ")}${restorePreview.paths.length > 4 ? " ..." : ""}`
              : `Preview for turn ${parsedTurnCount}: no workspace paths will change.`}
            {restorePreview.turnInProgress ? " A turn is currently running." : ""}
          </div>
        )}
        {confirmRestore && previewMatches && restorePreview && (
          <div className="w5-confirm" role="alert">
            <span>
              Restore workspace to base turn {parsedTurnCount}? This overwrites{" "}
              {restorePreview.paths?.length ? `${restorePreview.paths.length} file(s)` : "workspace state"} on disk.
            </span>
            <div className="w5-actions">
              <button type="button" className="btn sm deny" disabled={!!busy} onClick={() => void restoreCheckpoints(false)}>
                Confirm Restore
              </button>
              <button type="button" className="btn sm ghost" disabled={!!busy} onClick={() => setConfirmRestore(false)}>
                Cancel
              </button>
            </div>
          </div>
        )}
      </div>
      {err && <div className="w5-err">{err}</div>}
    </>
  );
}

function OpenCodeSection({ sessionId, threadId, driven, onRenamed }: Wave5DrawerProps) {
  const targetId = driven ? threadId : sessionId || threadId;
  const [vcsBranch, setVcsBranch] = useState("");
  const [todos, setTodos] = useState<OpenCodeTodo[]>([]);
  const [diffs, setDiffs] = useState<OpenCodeDiff[]>([]);
  const [children, setChildren] = useState<OpenCodeChild[]>([]);
  const [title, setTitle] = useState("");
  const [cmd, setCmd] = useState("");
  const [busy, setBusy] = useState("");
  const [err, setErr] = useState("");
  const seqRef = useRef(0);

  const load = useCallback(async () => {
    if (!targetId) return;
    const seq = ++seqRef.current;
    setErr("");
    const [v, td, df, ch] = await Promise.allSettled([
      wave5Api.opencodeVcs(targetId),
      wave5Api.opencodeTodo(targetId),
      wave5Api.opencodeDiff(targetId),
      wave5Api.opencodeChildren(targetId),
    ]);
    if (seqRef.current !== seq) return;
    const vcsObj = v.status === "fulfilled" ? (v.value.vcs as { branch?: string } | string | undefined) : undefined;
    setVcsBranch(typeof vcsObj === "string" ? vcsObj : vcsObj?.branch || "");
    setTodos(td.status === "fulfilled" ? td.value.todos || [] : []);
    setDiffs(df.status === "fulfilled" ? df.value.diffs || [] : []);
    setChildren(ch.status === "fulfilled" ? ch.value.children || [] : []);
    const failed = [v, td, df, ch].filter((r): r is PromiseRejectedResult => r.status === "rejected");
    if (failed.length === 4) {
      setErr((failed[0].reason as Error)?.message || "Could not load OpenCode session state.");
    }
  }, [targetId]);

  useEffect(() => {
    void load();
    return () => {
      seqRef.current++;
    };
  }, [load]);

  const rename = async () => {
    const t = title.trim();
    if (!t || busy) return;
    setBusy("rename");
    try {
      await wave5Api.opencodeRename(targetId, t);
      onRenamed?.(t);
      setTitle("");
      showToast("OpenCode session renamed");
    } catch (e) {
      showToast("Rename failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const runCmd = async () => {
    const raw = cmd.trim().replace(/^\//, "");
    if (!raw || busy) return;
    const [command, ...rest] = raw.split(/\s+/);
    setBusy("cmd");
    try {
      await wave5Api.opencodeCommand(targetId, { command, arguments: rest.join(" ") || undefined });
      setCmd("");
      showToast(`Sent /${command}`);
    } catch (e) {
      showToast("Command failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  return (
    <>
      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>VCS & Session</span>
          {vcsBranch && <span className="w5-pill is-native mono">{vcsBranch}</span>}
        </div>
        <div className="w5-input-row">
          <input className="w5-input" value={title} onChange={(e) => setTitle(e.target.value)} placeholder="Rename OpenCode session..." />
          <button type="button" className="btn sm pri" disabled={!!busy || !title.trim()} onClick={() => void rename()}>
            Rename
          </button>
        </div>
        <div className="w5-input-row">
          <input className="w5-input" value={cmd} onChange={(e) => setCmd(e.target.value)} placeholder="Run /command [args]..." />
          <button type="button" className="btn sm ghost" disabled={!!busy || !cmd.trim()} onClick={() => void runCmd()}>
            Run
          </button>
        </div>
      </div>

      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Todos</span>
          <span className="muted">{todos.length}</span>
        </div>
        {todos.length === 0 ? (
          <div className="w5-sub">No OpenCode todos.</div>
        ) : (
          <div className="w5-list">
            {todos.slice(0, 12).map((t, i) => (
              <div key={t.id || i} className="w5-item">
                <span className="trunc">{t.content}</span>
                {t.status && <span className="w5-pill">{t.status}</span>}
              </div>
            ))}
          </div>
        )}
      </div>

      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Diff</span>
          <span className="muted">{diffs.length} files</span>
        </div>
        {diffs.length === 0 ? (
          <div className="w5-sub">No session file diffs reported.</div>
        ) : (
          <div className="w5-list">
            {diffs.slice(0, 10).map((d) => (
              <div key={d.file} className="w5-item">
                <span className="trunc mono">{d.file}</span>
                <span className="mono">
                  {d.additions ? `+${d.additions} ` : ""}
                  {d.deletions ? `-${d.deletions}` : ""}
                </span>
              </div>
            ))}
          </div>
        )}
      </div>

      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Sub-sessions</span>
          <span className="muted">{children.length}</span>
        </div>
        {children.length === 0 ? (
          <div className="w5-sub">No sub-sessions.</div>
        ) : (
          <div className="w5-list">
            {children.slice(0, 8).map((c) => {
              const st = formatOpenCodeStatus(c.status);
              return (
                <div key={c.id} className="w5-item">
                  <span className="trunc">{c.title || c.id}</span>
                  {st && <span className="w5-pill">{st}</span>}
                </div>
              );
            })}
          </div>
        )}
      </div>
      {err && <div className="w5-err">{err}</div>}
    </>
  );
}

function PiSection({ sessionId, threadId, driven, onRenamed }: Wave5DrawerProps) {
  const targetId = driven ? threadId : sessionId || threadId;
  const [name, setName] = useState("");
  const [steerMode, setSteerMode] = useState("one-at-a-time");
  const [followMode, setFollowMode] = useState("one-at-a-time");
  const [autoCompact, setAutoCompact] = useState(true);
  const [autoRetry, setAutoRetry] = useState(true);
  const [confirmOp, setConfirmOp] = useState<"abort" | "new-session" | null>(null);
  const [busy, setBusy] = useState("");

  const act = async (action: PiSessionAction, body?: Record<string, unknown>, doneMsg?: string): Promise<boolean> => {
    if (!targetId || busy) return false;
    setBusy(action);
    try {
      await wave5Api.piAction(targetId, action, body);
      showToast(doneMsg || `Pi ${action} sent`);
      return true;
    } catch (e) {
      showToast(`Pi ${action} failed`, (e as Error).message, { kind: "alert" });
      return false;
    } finally {
      setBusy("");
    }
  };

  const compactPi = async () => {
    if (!targetId || busy) return;
    if (!driven) {
      await act("compact", {}, "Compact requested");
      return;
    }
    setBusy("compact");
    try {
      await orchApi.compact(targetId);
      showToast("Compact requested");
    } catch (e) {
      showToast("Pi compact failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };

  const abortPi = async () => {
    setConfirmOp(null);
    if (driven) await act("command", { kind: "abort" }, "Abort sent");
    else await act("abort", {}, "Abort sent");
  };

  const startNewSession = async () => {
    setConfirmOp(null);
    await act("new-session", {}, "Started new Pi session");
  };

  return (
    <>
      <div className="w5-sec">
        <div className="w5-sec-h">
          <span>Session Actions</span>
          <span className="w5-pill">{driven ? "Driven" : "Watched"}</span>
        </div>
        <div className="w5-actions">
          {driven && (
            <>
              <button type="button" className="btn sm ghost" disabled={!!busy} onClick={() => void act("clone", {}, "Cloned Pi session")}>
                Clone
              </button>
              <button type="button" className="btn sm ghost" disabled={!!busy} onClick={() => setConfirmOp("new-session")}>
                New Session
              </button>
            </>
          )}
          <button type="button" className="btn sm ghost" disabled={!!busy} onClick={() => void compactPi()}>
            Compact
          </button>
          <button type="button" className="btn sm deny" disabled={!!busy} onClick={() => setConfirmOp("abort")}>
            Abort
          </button>
        </div>
        {confirmOp && (
          <div className="w5-confirm" role="alert">
            <span>
              {confirmOp === "new-session"
                ? "Start a fresh Pi session? This resets the active Pi session context."
                : "Abort the active Pi turn?"}
            </span>
            <div className="w5-actions">
              <button
                type="button"
                className="btn sm deny"
                disabled={!!busy}
                onClick={() => void (confirmOp === "new-session" ? startNewSession() : abortPi())}
              >
                {confirmOp === "new-session" ? "Confirm New Session" : "Confirm Abort"}
              </button>
              <button type="button" className="btn sm ghost" disabled={!!busy} onClick={() => setConfirmOp(null)}>
                Cancel
              </button>
            </div>
          </div>
        )}
        <div className="w5-input-row">
          <input className="w5-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Rename Pi session..." />
          <button
            type="button"
            className="btn sm pri"
            disabled={!!busy || !name.trim()}
            onClick={() => {
              const t = name.trim();
              void act("name", { name: t }, "Renamed Pi session").then((ok) => {
                if (!ok) return;
                onRenamed?.(t);
                setName("");
              });
            }}
          >
            Rename
          </button>
        </div>
      </div>

      {driven && (
        <>
          <div className="w5-sec">
            <div className="w5-sec-h">
              <span>Delivery Modes</span>
            </div>
            <div className="w5-row">
              <span>Steering mode</span>
              <select
                className="w5-select"
                value={steerMode}
                disabled={!!busy}
                onChange={(e) => {
                  const prev = steerMode;
                  const mode = e.target.value;
                  setSteerMode(mode);
                  void act("steering-mode", { mode }, `Steering mode: ${mode}`).then((ok) => {
                    if (!ok) setSteerMode(prev);
                  });
                }}
              >
                <option value="one-at-a-time">one-at-a-time</option>
                <option value="all">all</option>
              </select>
            </div>
            <div className="w5-row">
              <span>Follow-up mode</span>
              <select
                className="w5-select"
                value={followMode}
                disabled={!!busy}
                onChange={(e) => {
                  const prev = followMode;
                  const mode = e.target.value;
                  setFollowMode(mode);
                  void act("follow-up-mode", { mode }, `Follow-up mode: ${mode}`).then((ok) => {
                    if (!ok) setFollowMode(prev);
                  });
                }}
              >
                <option value="one-at-a-time">one-at-a-time</option>
                <option value="all">all</option>
              </select>
            </div>
          </div>

          <div className="w5-sec">
            <div className="w5-sec-h">
              <span>Automation</span>
            </div>
            <div className="w5-row">
              <span>Auto-compaction</span>
              <button
                type="button"
                className="btn sm ghost"
                disabled={!!busy}
                onClick={() => {
                  const prev = autoCompact;
                  const enabled = !autoCompact;
                  setAutoCompact(enabled);
                  void act("auto-compaction", { enabled }, `Auto-compaction ${enabled ? "enabled" : "disabled"}`).then((ok) => {
                    if (!ok) setAutoCompact(prev);
                  });
                }}
              >
                {autoCompact ? "On" : "Off"}
              </button>
            </div>
            <div className="w5-row">
              <span>Auto-retry</span>
              <button
                type="button"
                className="btn sm ghost"
                disabled={!!busy}
                onClick={() => {
                  const prev = autoRetry;
                  const enabled = !autoRetry;
                  setAutoRetry(enabled);
                  void act("auto-retry", { enabled }, `Auto-retry ${enabled ? "enabled" : "disabled"}`).then((ok) => {
                    if (!ok) setAutoRetry(prev);
                  });
                }}
              >
                {autoRetry ? "On" : "Off"}
              </button>
            </div>
          </div>
        </>
      )}
    </>
  );
}

// Compact side-panel summary shown inside Details when Wave 5 metadata is present.
export function Wave5SideBox({
  agent,
  caps,
  claudeUdsReady,
  liveStatus,
}: {
  agent: string;
  caps?: ThreadCapabilities | null;
  claudeUdsReady?: boolean;
  liveStatus?: string;
}) {
  const w5 = caps?.wave5;
  const active = resolveActiveTransport({ agent, caps, claudeUdsReady });
  if (!w5 && !active && !liveStatus) return null;
  return (
    <FoldBox id="wave5-native" title="Native transport" summary={active?.label || "standard"}>
      {active && (
        <div className="w5-side-kv">
          <span className="muted">Delivery</span>
          <span className="mono">{active.label}</span>
        </div>
      )}
      {(w5?.claudeUdsReady || claudeUdsReady) && (
        <div className="w5-side-kv">
          <span className="muted">UDS socket</span>
          <span className="mono">Live & peer ready</span>
        </div>
      )}
      {(w5?.claudeLiveStatus || liveStatus) && (
        <div className="w5-side-kv">
          <span className="muted">Live status</span>
          <span className="mono">{w5?.claudeLiveStatus || liveStatus}</span>
        </div>
      )}
      {w5?.opencodeVcsBranch && (
        <div className="w5-side-kv">
          <span className="muted">VCS branch</span>
          <span className="mono">{w5.opencodeVcsBranch}</span>
        </div>
      )}
      {typeof w5?.opencodeTodoCount === "number" && w5.opencodeTodoCount > 0 && (
        <div className="w5-side-kv">
          <span className="muted">OpenCode todos</span>
          <span className="mono">{w5.opencodeTodoCount}</span>
        </div>
      )}
      {w5?.cursorPersist && w5.cursorPersist.length > 0 && (
        <div className="w5-side-kv">
          <span className="muted">Persist sessions</span>
          <span className="mono">{w5.cursorPersist.length}</span>
        </div>
      )}
    </FoldBox>
  );
}
