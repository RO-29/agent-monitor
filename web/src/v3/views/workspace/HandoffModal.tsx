// Modal for cross-agent handoff ("Continue in...") and checkpoint forking ("Fork from checkpoint").
import { useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import { showToast } from "../../../app/toast";
import { continueIn, forkThread, useAgents } from "../../api/orch";
import { AgentIcon } from "../../components/AgentIcon";
import { PERM_MODES } from "./rows";

const TARGET_DEFAULTS = [
  { id: "claude", label: "Claude" },
  { id: "codex", label: "Codex" },
  { id: "cursor", label: "Cursor" },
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
}) {
  const nav = useNavigate();
  const { list: agents } = useAgents();

  const targets = canContinueIn?.length
    ? canContinueIn.map((id) => ({ id, label: TARGET_DEFAULTS.find((t) => t.id === id)?.label || agents.find((a) => a.id === id)?.name || id }))
    : TARGET_DEFAULTS;

  const [targetAgent, setTargetAgent] = useState(targets[0]?.id || "claude");
  const [model, setModel] = useState("");
  const [permMode, setPermMode] = useState("");
  const [followUp, setFollowUp] = useState("");
  const [strategy, setStrategy] = useState<"worktree" | "branch">("worktree");
  const [forkName, setForkName] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");

  useEffect(() => {
    if (!open) return;
    setErr("");
    setBusy(false);
    const other = targets.find((t) => t.id !== currentAgent)?.id || targets[0]?.id || "claude";
    setTargetAgent(other);
    setModel("");
    setPermMode("");
    setFollowUp("");
    setStrategy("worktree");
    setForkName("");
  }, [open, mode, currentAgent]);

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
    targetAgent === "codex"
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
        const res = await forkThread(threadId, {
          checkpoint: checkpoint || undefined,
          strategy,
          name: forkName.trim() || undefined,
        });
        showToast(`Forked onto ${res.branch}`);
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
          <h3>{mode === "fork" ? "Fork from checkpoint" : "Continue in..."}</h3>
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
                  onClick={() => setStrategy("worktree")}
                >
                  Own worktree
                </button>
                <button
                  type="button"
                  className={`hg-modal-opt${strategy === "branch" ? " on" : ""}`}
                  onClick={() => setStrategy("branch")}
                >
                  New branch
                </button>
              </div>
            </div>
            <label className="hg-modal-field">
              <span>Branch or thread name (optional)</span>
              <input
                value={forkName}
                onChange={(e) => setForkName(e.target.value)}
                placeholder="e.g. experiment-alt-fix"
              />
            </label>
          </>
        )}

        {err && <div className="werr">{err}</div>}

        <div className="hg-modal-ft">
          <button type="button" className="btn ghost" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="button" className="btn pri" disabled={busy} onClick={() => void submit()}>
            {busy ? "Working..." : mode === "fork" ? "Fork thread" : `Continue in ${targets.find((t) => t.id === targetAgent)?.label || targetAgent}`}
          </button>
        </div>
      </div>
    </div>
  );
}
