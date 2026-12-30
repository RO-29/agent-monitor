// Modal for cross-agent handoff ("Continue in...") and checkpoint forking ("Fork from checkpoint").
import { useEffect, useId, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import { showToast } from "../../../app/toast";
import { ApiError } from "../../api/client";
import { req, mockWanted, continueIn, forkThread, gitApi, orchThread, useAgents, type ForkThreadBody } from "../../api/orch";
import { AgentIcon } from "../../components/AgentIcon";
import { useRecentFolders } from "./NewThread";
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

const TARGET_LABELS: Record<string, string> = {
  claude: "Claude",
  codex: "Codex",
  cursor: "Cursor",
  opencode: "OpenCode",
  pi: "Pi",
  hermes: "Hermes",
};

export function HandoffModal({
  open,
  mode,
  onClose,
  threadId,
  sessionId,
  cwd,
  cwdExists,
  cwdFallback,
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
  cwdExists?: boolean;
  cwdFallback?: string;
  currentAgent?: string;
  canContinueIn?: string[];
  checkpoint?: string;
  checkpointLabel?: string;
  inGitRepo?: boolean;
}) {
  const nav = useNavigate();
  const { list: agents } = useAgents();
  const recentFolders = useRecentFolders(12);
  const cwdListId = useId();

  const targets = canContinueIn
    ? canContinueIn.map((id) => ({ id, label: TARGET_LABELS[id] || agents.find((a) => a.id === id)?.name || id }))
    : TARGET_DEFAULTS;

  const thread = threadId ? orchThread(threadId) : undefined;
  const hasGitMeta = Boolean(checkpoint || thread?.repo || thread?.branch || thread?.worktree);
  const nativeSupported = !currentAgent || NATIVE_FORK_AGENTS.has(currentAgent);
  const currentAgentLabel =
    (currentAgent && TARGET_LABELS[currentAgent]) ||
    agents.find((a) => a.id === currentAgent)?.name ||
    currentAgent ||
    "this agent";

  const [targetAgent, setTargetAgent] = useState(targets[0]?.id || "claude");
  const [workDir, setWorkDir] = useState("");
  const [workDirTouched, setWorkDirTouched] = useState(false);
  const [model, setModel] = useState("");
  const [permMode, setPermMode] = useState("");
  const [followUp, setFollowUp] = useState("");
  const [strategy, setStrategy] = useState<ForkStrategy>((inGitRepo ?? hasGitMeta) || !nativeSupported ? "worktree" : "native");
  const [gitDetected, setGitDetected] = useState<boolean | null>(null);
  const [strategyTouched, setStrategyTouched] = useState(false);
  const [forkName, setForkName] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [preview, setPreview] = useState<{ key: string; prompt: string; nativeResume: boolean; agent: string } | null>(null);
  const payload = {
    sessionId: sessionId || threadId || undefined,
    threadId: threadId || undefined,
    cwd: workDirTouched || cwdExists === false ? workDir.trim() || undefined : undefined,
    targetAgent,
    model: model.trim() || undefined,
    mode: permMode || undefined,
    followUp: followUp.trim() || undefined,
    prompt: followUp.trim() || undefined,
  };
  const previewKey = JSON.stringify(payload);
  const current = preview?.key === previewKey ? preview : null;

  const folderOptions = useMemo(() => {
    const out: string[] = [];
    const seen = new Set<string>();
    const add = (p?: string) => {
      const v = (p || "").trim();
      if (!v || seen.has(v)) return;
      seen.add(v);
      out.push(v);
    };
    if (cwdExists !== false) add(cwd);
    add(cwdFallback);
    for (const f of recentFolders) add(f);
    return out;
  }, [cwd, cwdExists, cwdFallback, recentFolders]);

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
    setWorkDir(cwdExists === false ? cwdFallback || "" : cwd || cwdFallback || "");
    setWorkDirTouched(false);
    setModel("");
    setPermMode("");
    setFollowUp("");
    setPreview(null);
    setGitDetected(null);
    setStrategyTouched(false);
    const initialInGit = inGitRepo ?? hasGitMeta;
    setStrategy(initialInGit || !nativeSupported ? "worktree" : "native");
    setForkName("");
  }, [open, mode, currentAgent, threadId, inGitRepo, checkpoint, nativeSupported]);

  // Apply async capabilities cwd/fallback if the user has not edited the folder field yet.
  useEffect(() => {
    if (!open || mode !== "continue" || workDirTouched) return;
    if (cwdExists === false && cwdFallback) {
      setWorkDir(cwdFallback);
    } else if (cwdExists === true && cwd) {
      setWorkDir(cwd);
    } else if (!workDir && (cwd || cwdFallback)) {
      setWorkDir(cwd || cwdFallback || "");
    }
  }, [open, mode, workDirTouched, cwd, cwdExists, cwdFallback, workDir]);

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
        const trimmedCwd = workDir.trim();
        if (cwdExists === false && !trimmedCwd) {
          throw new Error("Choose an existing working directory");
        }
        if (!current) {
          const result = mockWanted()
            ? { prompt: payload.prompt || "", agent: targetAgent, nativeResume: false }
            : await req<{ prompt: string; nativeResume: boolean; agent: string }>("POST", "/api/orch/continue/preview", payload);
          if (typeof result.prompt !== "string") throw new Error("Cannot confirm handoff context.");
          setPreview({ ...result, key: previewKey });
          return;
        }
        const res = await continueIn({ ...payload, expectedPrompt: current.prompt });
        onClose();
        if (res) {
          showToast(`Continued in ${targetAgent}`);
          nav(`/w/${encodeURIComponent(res.id)}`);
        } else {
          showToast("Continued in terminal");
        }
      }
    } catch (e) {
      setPreview(null);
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
                    <span className="hg-modal-opt-lbl">{t.label}</span>
                  </button>
                ))}
              </div>
            </div>

            <label className="hg-modal-field">
              <span>Working directory</span>
              {cwdExists === false && (
                <div className="hg-modal-warn">
                  <span>Original folder no longer exists on disk:</span>
                  <span className="hg-modal-warn-path">{cwd || "(none recorded)"}</span>
                  <span>Choose an existing folder below to start a handoff thread there.</span>
                </div>
              )}
              <input
                className="hg-modal-cwd"
                list={folderOptions.length > 0 ? cwdListId : undefined}
                value={workDir}
                onChange={(e) => {
                  setWorkDirTouched(true);
                  setWorkDir(e.target.value);
                }}
                placeholder="/path/to/folder"
                spellCheck={false}
                autoComplete="off"
              />
              {folderOptions.length > 0 && (
                <datalist id={cwdListId}>
                  {folderOptions.map((f) => (
                    <option key={f} value={f} />
                  ))}
                </datalist>
              )}
            </label>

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
                  <span className="hg-modal-opt-lbl">Own worktree</span>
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
                  <span className="hg-modal-opt-lbl">New branch</span>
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
                  <span className="hg-modal-opt-lbl">Native session</span>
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

        {mode === "continue" && targets.length === 0 && <div role="status">No handoff target is available.</div>}
        {mode === "continue" && current && (
          <div className="hg-modal-field">
            <strong>{current.nativeResume ? "Resume session" : "Start new thread"} · {current.agent}</strong>
            <a href={`/w/${encodeURIComponent(threadId || sessionId || "")}`} target="_blank" rel="noreferrer">Open source thread</a>
            <span>{current.nativeResume ? "Uses the existing conversation." : "Review the exact prompt below. Approval grants are excluded."}</span>
            <pre className="tk-pre" style={{ maxHeight: "26vh", overflow: "auto" }}>{current.prompt || "No new prompt"}</pre>
            <button type="button" className="btn sm" disabled={busy} onClick={() => setPreview(null)}>Discard preview</button>
          </div>
        )}
        {err && <div className="werr hg-modal-err">{err}</div>}

        <div className="hg-modal-ft">
          <button type="button" className="btn ghost" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="button" className="btn pri" disabled={busy || forkBlocked || (mode === "continue" && !targets.some((x) => x.id === targetAgent))} onClick={() => void submit()}>
            {busy ? "Working..." : mode === "fork" ? "Fork thread" : !current ? "Preview handoff" : `Continue in ${targets.find((t) => t.id === targetAgent)?.label || targetAgent}`}
          </button>
        </div>
      </div>
    </div>
  );
}
