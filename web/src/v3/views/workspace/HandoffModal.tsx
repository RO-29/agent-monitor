// Modal for cross-agent handoff ("Continue in...") and checkpoint forking ("Fork from checkpoint").
import { useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import { showToast } from "../../../app/toast";
import { ApiError } from "../../api/client";
import { continueIn, forkThread, gitApi, orchThread, useAgents, type ForkThreadBody } from "../../api/orch";
import { AgentIcon } from "../../components/AgentIcon";
import { PERM_MODES } from "./rows";

type ForkStrategy = "worktree" | "branch" | "native";
const NATIVE_FORK_AGENTS = new Set(["claude", "codex", "opencode", "pi"]);

const TARGET_DEFAULTS = [
  { id: "claude", label: "Claude" },
  { id: "codex", label: "Codex" },
  { id: "cursor", label: "Cursor" },
  { id: "opencode", label: "OpenCode" },
  { id: "pi", label: "Pi" },
];

export function HandoffModal({
  open,
  mode,
  onClose,
  threadId,
  sessionId,
  cwd,
  currentAgent,
  canContinueIn,
  checkpoint,
  checkpointLabel,
  inGitRepo,
}: {
  open: boolean;
  mode: "continue" | "fork";
  onClose: () => void;
  threadId?: string;
  sessionId?: string;
  cwd?: string;
  currentAgent?: string;
  canContinueIn?: string[];
  checkpoint?: string;
  checkpointLabel?: string;
  inGitRepo?: boolean;
}) {
  const nav = useNavigate();
  const { list: agents } = useAgents();

  const targets = canContinueIn?.length
    ? canContinueIn.map((id) => ({ id, label: TARGET_DEFAULTS.find((t) => t.id === id)?.label || agents.find((a) => a.id === id)?.name || id }))
    : TARGET_DEFAULTS;

  const thread = threadId ? orchThread(threadId) : undefined;
  const hasGitMeta = Boolean(checkpoint || thread?.repo || thread?.branch || thread?.worktree);
  const nativeSupported = !currentAgent || NATIVE_FORK_AGENTS.has(currentAgent);
  const currentAgentLabel =
    TARGET_DEFAULTS.find((t) => t.id === currentAgent)?.label ||
    agents.find((a) => a.id === currentAgent)?.name ||
    currentAgent ||
    "this agent";

  const [targetAgent, setTargetAgent] = useState(targets[0]?.id || "claude");
  const [model, setModel] = useState("");
  const [permMode, setPermMode] = useState("");
  const [followUp, setFollowUp] = useState("");
  const [strategy, setStrategy] = useState<ForkStrategy>((inGitRepo ?? hasGitMeta) || !nativeSupported ? "worktree" : "native");
  const [gitDetected, setGitDetected] = useState<boolean | null>(null);
  const [strategyTouched, setStrategyTouched] = useState(false);
  const [forkName, setForkName] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");

  const isGitRepo = inGitRepo ?? (gitDetected !== null ? gitDetected : hasGitMeta);
  const forkUnavailable = mode === "fork" && !isGitRepo && !nativeSupported;
  const forkBlocked =
    mode === "fork" && (forkUnavailable || (strategy === "native" && !nativeSupported) || (!isGitRepo && strategy !== "native"));

  useEffect(() => {
    if (!open) return;
    setErr("");
    setBusy(false);
    const other = targets.find((t) => t.id !== currentAgent)?.id || targets[0]?.id || "claude";
    setTargetAgent(other);
    setModel("");
    setPermMode("");
    setFollowUp("");
    setGitDetected(null);
    setStrategyTouched(false);
    const initialInGit = inGitRepo ?? hasGitMeta;
    setStrategy(initialInGit || !nativeSupported ? "worktree" : "native");
    setForkName("");
  }, [open, mode, currentAgent, threadId, inGitRepo, checkpoint, nativeSupported]);

  // Confirm Git status for forks opened without a checkpoint so non-Git threads default to native.
  useEffect(() => {
    if (!open || mode !== "fork" || !threadId || inGitRepo !== undefined || checkpoint) return;
    let active = true;
    gitApi()
      .git(threadId)
      .then(
        (g) => {
          if (!active) return;
          setGitDetected(g.isRepo !== false && Boolean(g.root || g.repo || g.branch));
        },
        (e) => {
          if (!active) return;
          if (e instanceof ApiError && e.status === 400) setGitDetected(false);
        },
      );
    return () => {
      active = false;
    };
  }, [open, mode, threadId, inGitRepo, checkpoint]);

  useEffect(() => {
    if (!open || mode !== "fork") return;
    if (!isGitRepo && nativeSupported && strategy !== "native") {
      setStrategy("native");
    } else if (isGitRepo && !nativeSupported && strategy === "native") {
      setStrategy("worktree");
    } else if (!strategyTouched && gitDetected !== null) {
      setStrategy(gitDetected || !nativeSupported ? "worktree" : "native");
    }
  }, [open, mode, isGitRepo, nativeSupported, strategy, strategyTouched, gitDetected]);

  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open, onClose]);

  if (!open) return null;

  const selectedInfo = agents.find((a) => a.id === targetAgent);
  const modelOptions = (selectedInfo?.models || []).map((m) => (typeof m === "string" ? { id: m, name: m } : { id: m.id, name: m.name || m.id }));

  const modeOptions =
    targetAgent === "pi"
      ? []
      : targetAgent === "opencode"
        ? [
            { value: "", label: "Default" },
            { value: "build", label: "Build" },
            { value: "plan", label: "Plan" },
          ]
        : targetAgent === "codex"
          ? [
              { value: "", label: "Default" },
              { value: "workspace-write", label: "Workspace write" },
              { value: "read-only", label: "Read only" },
            ]
          : targetAgent === "cursor" || targetAgent === "cursor-agent"
            ? [
                { value: "", label: "Default" },
                { value: "agent", label: "Agent" },
                { value: "plan", label: "Plan" },
                { value: "ask", label: "Ask" },
              ]
            : [{ value: "", label: "Default" }, ...PERM_MODES.map((m) => ({ value: m.key, label: m.label }))];

  const submit = async () => {
    setBusy(true);
    setErr("");
    try {
      if (mode === "fork") {
        if (!threadId) throw new Error("Thread id is missing");
        if (!isGitRepo && !nativeSupported) {
          throw new Error(`Forking ${currentAgentLabel} requires a Git repository`);
        }
        if (strategy === "native" && !nativeSupported) {
          throw new Error(`Native fork is not supported for ${currentAgentLabel}`);
        }
        const payload: Omit<ForkThreadBody, "strategy"> & { strategy?: ForkStrategy; native?: boolean } = {
          checkpoint: strategy === "native" ? undefined : checkpoint || undefined,
          strategy,
          native: strategy === "native" ? true : undefined,
          name: forkName.trim() || undefined,
        };
        const res = await forkThread(threadId, payload as ForkThreadBody);
        showToast(res.branch ? `Forked onto ${res.branch}` : `Forked ${res.thread.title || "session"}`);
        onClose();
        nav(`/w/${encodeURIComponent(res.thread.id)}`);
      } else {
        const res = await continueIn({
          sessionId: sessionId || threadId || undefined,
          threadId: threadId || undefined,
          cwd: cwd || undefined,
          targetAgent,
          model: model.trim() || undefined,
          mode: permMode || undefined,
          followUp: followUp.trim() || undefined,
        });
        onClose();
        if (res) {
          showToast(`Continued in ${targetAgent}`);
          nav(`/w/${encodeURIComponent(res.id)}`);
        } else {
          showToast("Continued in terminal");
        }
      }
    } catch (e) {
      setErr((e as Error).message || "Request failed");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div
      className="hg-modal-scrim"
      role="dialog"
      aria-modal="true"
      aria-label={mode === "fork" ? "Fork thread" : "Continue in another agent"}
      onMouseDown={(e) => {
        if (e.target === e.currentTarget && !busy) onClose();
      }}
    >
      <div className="hg-modal">
        <div className="hg-modal-hd">
          <h3>{mode === "fork" ? (checkpoint ? "Fork from checkpoint" : "Fork thread") : "Continue in..."}</h3>
          <button type="button" className="btn sm ghost" onClick={onClose} disabled={busy} aria-label="Close">
            ✕
          </button>
        </div>

        {mode === "continue" ? (
          <>
            <div className="hg-modal-field">
              <span>Target agent</span>
              <div className="hg-modal-seg">
                {targets.map((t) => (
                  <button
                    key={t.id}
                    type="button"
                    className={`hg-modal-opt${targetAgent === t.id ? " on" : ""}`}
                    onClick={() => {
                      setTargetAgent(t.id);
                      setModel("");
                      setPermMode("");
                    }}
                  >
                    <AgentIcon agent={t.id} size={14} />
                    <span>{t.label}</span>
                  </button>
                ))}
              </div>
            </div>

            {modelOptions.length > 0 && (
              <label className="hg-modal-field">
                <span>Model</span>
                <select value={model} onChange={(e) => setModel(e.target.value)}>
                  <option value="">Agent default</option>
                  {modelOptions.map((m) => (
                    <option key={m.id} value={m.id}>
                      {m.name}
                    </option>
                  ))}
                </select>
              </label>
            )}

            {modeOptions.length > 0 && (
              <label className="hg-modal-field">
                <span>Mode</span>
                <select value={permMode} onChange={(e) => setPermMode(e.target.value)}>
                  {modeOptions.map((m) => (
                    <option key={m.value} value={m.value}>
                      {m.label}
                    </option>
                  ))}
                </select>
              </label>
            )}

            <label className="hg-modal-field">
              <span>Follow-up prompt (optional)</span>
              <textarea
                rows={3}
                value={followUp}
                onChange={(e) => setFollowUp(e.target.value)}
                placeholder="Summarize what the next agent should focus on..."
              />
            </label>
          </>
        ) : (
          <>
            {checkpointLabel && <div className="xs muted">Starting from: {checkpointLabel}</div>}
            <div className="hg-modal-field">
              <span>Isolation strategy</span>
              <div className="hg-modal-seg">
                <button
                  type="button"
                  className={`hg-modal-opt${strategy === "worktree" ? " on" : ""}`}
                  disabled={!isGitRepo}
                  title={isGitRepo ? undefined : "Requires a Git repository"}
                  onClick={() => {
                    setStrategyTouched(true);
                    setStrategy("worktree");
                  }}
                >
                  Own worktree
                </button>
                <button
                  type="button"
                  className={`hg-modal-opt${strategy === "branch" ? " on" : ""}`}
                  disabled={!isGitRepo}
                  title={isGitRepo ? undefined : "Requires a Git repository"}
                  onClick={() => {
                    setStrategyTouched(true);
                    setStrategy("branch");
                  }}
                >
                  New branch
                </button>
                <button
                  type="button"
                  className={`hg-modal-opt${strategy === "native" ? " on" : ""}`}
                  disabled={!nativeSupported}
                  title={nativeSupported ? "Fork using the agent's native session" : `Native fork is not supported for ${currentAgent}`}
                  onClick={() => {
                    setStrategyTouched(true);
                    setStrategy("native");
                  }}
                >
                  Native session
                </button>
              </div>
              {!isGitRepo && (
                <div className="xs muted">
                  {nativeSupported
                    ? "Not a Git repository. Forks using the agent's native session."
                    : `Not a Git repository. Forking ${currentAgentLabel} requires a Git repository.`}
                </div>
              )}
            </div>
            <label className="hg-modal-field">
              <span>{strategy === "native" ? "Thread name (optional)" : "Branch or thread name (optional)"}</span>
              <input
                value={forkName}
                onChange={(e) => setForkName(e.target.value)}
                placeholder={strategy === "native" ? "e.g. explore-alt-fix" : "e.g. experiment-alt-fix"}
              />
            </label>
          </>
        )}

        {err && <div className="werr">{err}</div>}

        <div className="hg-modal-ft">
          <button type="button" className="btn ghost" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="button" className="btn pri" disabled={busy || forkBlocked} onClick={() => void submit()}>
            {busy ? "Working..." : mode === "fork" ? "Fork thread" : `Continue in ${targets.find((t) => t.id === targetAgent)?.label || targetAgent}`}
          </button>
        </div>
      </div>
    </div>
  );
}
