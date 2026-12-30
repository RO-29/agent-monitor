// Cursor Glass modal for reviewing and resuming terminal CLI sessions in a batch.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { showToast } from "../../app/toast";
import { fmtAgo } from "../../lib/format";
import {
  resumeApi,
  resumeJobProcessed,
  resumeReasonLabel,
  type ResumeCandidatesResponse,
  type ResumeItemStatus,
  type ResumeJob,
  type ResumeScope,
} from "../api/resume";
import { AgentIcon } from "./AgentIcon";

const HOURS_OPTIONS = [
  { value: 6, label: "Last 6h" },
  { value: 24, label: "Last 24h" },
  { value: 72, label: "Last 3d" },
  { value: 168, label: "Last 7d" },
];

function itemStatusLabel(st: ResumeItemStatus): string {
  switch (st) {
    case "queued":
      return "Queued";
    case "starting":
      return "Starting...";
    case "started":
      return "Launched";
    case "skipped":
      return "Skipped";
    case "failed":
      return "Failed";
    case "cancelled":
      return "Cancelled";
  }
}

function itemStatusClass(st: ResumeItemStatus): string {
  switch (st) {
    case "started":
      return " ok";
    case "starting":
      return " run";
    case "failed":
      return " err";
    case "skipped":
    case "cancelled":
      return " warn";
    default:
      return "";
  }
}

export function ResumeAllModal({
  open,
  initialScope,
  activeJob,
  onJobUpdate,
  onClose,
}: {
  open: boolean;
  initialScope?: ResumeScope;
  activeJob: ResumeJob | null;
  onJobUpdate: (job: ResumeJob) => void;
  onClose: () => void;
}) {
  const [scope, setScope] = useState<ResumeScope | undefined>(initialScope);
  const [hours, setHours] = useState(24);
  const [data, setData] = useState<ResumeCandidatesResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState("");
  const [selected, setSelected] = useState<Set<string>>(() => new Set());
  const [submitting, setSubmitting] = useState(false);
  const [cancelling, setCancelling] = useState(false);
  const [viewJobId, setViewJobId] = useState("");
  const reqSeqRef = useRef(0);

  const loadCandidates = useCallback(
    async (nextScope?: ResumeScope, nextHours?: number) => {
      const seq = ++reqSeqRef.current;
      setLoading(true);
      setErr("");
      setSelected(new Set());
      try {
        const res = await resumeApi.candidates({ scope: nextScope, hours: nextHours ?? hours });
        if (seq !== reqSeqRef.current) return;
        setData(res);
        setScope(res.scope);
        const cap = res.settings?.maxSessions || 15;
        const picked = new Set<string>();
        for (const c of res.candidates) {
          if (c.eligible && picked.size < cap) picked.add(c.agentId);
        }
        setSelected(picked);
        if (res.activeJob) {
          onJobUpdate(res.activeJob);
          if (res.activeJob.status === "running") setViewJobId(res.activeJob.id);
        }
      } catch (e) {
        if (seq !== reqSeqRef.current) return;
        setErr((e as Error).message);
      } finally {
        if (seq === reqSeqRef.current) setLoading(false);
      }
    },
    [hours, onJobUpdate],
  );

  useEffect(() => {
    if (!open) return;
    setViewJobId(activeJob?.status === "running" ? activeJob.id : "");
    void loadCandidates(initialScope, hours);
  }, [open, initialScope]); // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !submitting) {
        e.preventDefault();
        e.stopPropagation();
        onClose();
      }
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [open, submitting, onClose]);

  const candidates = data?.candidates || [];
  const eligible = useMemo(() => candidates.filter((c) => c.eligible), [candidates]);
  const allEligibleSelected = eligible.length > 0 && eligible.every((c) => selected.has(c.agentId));
  const maxSessions = data?.settings?.maxSessions || 15;
  const scopeSynced = Boolean(data && (!scope || data.scope === scope));

  const shownJob = activeJob && (activeJob.status === "running" || (viewJobId && activeJob.id === viewJobId)) ? activeJob : null;

  if (!open) return null;

  const switchScope = (next: ResumeScope) => {
    setScope(next);
    setSelected(new Set());
    void loadCandidates(next, hours);
  };

  const switchHours = (next: number) => {
    setHours(next);
    setSelected(new Set());
    void loadCandidates(scope || "recent", next);
  };

  const toggleOne = (id: string) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  const toggleAll = () => {
    if (allEligibleSelected) {
      setSelected(new Set());
      return;
    }
    const next = new Set<string>();
    for (const c of eligible) next.add(c.agentId);
    setSelected(next);
  };

  const startBatch = async () => {
    if (submitting || loading || !data || !scopeSynced || selected.size === 0) return;
    setSubmitting(true);
    setErr("");
    try {
      const ids = data.candidates.filter((c) => c.eligible && selected.has(c.agentId)).map((c) => c.agentId);
      const job = await resumeApi.start({
        scope: data.scope,
        sessionIds: ids,
        hours: data.hours,
        maxSessions: Math.min(50, Math.max(maxSessions, ids.length)),
      });
      onJobUpdate(job);
      setViewJobId(job.id);
      if (job.total === 0) showToast("No eligible sessions to resume");
    } catch (e) {
      const msg = (e as Error).message;
      setErr(msg);
      showToast("Resume failed", msg, { kind: "alert" });
    } finally {
      setSubmitting(false);
    }
  };

  const cancelBatch = async () => {
    if (cancelling) return;
    setCancelling(true);
    try {
      const res = await resumeApi.cancel();
      if ("id" in res && res.id) onJobUpdate(res);
      showToast("Cancelled remaining sessions");
    } catch (e) {
      showToast("Cancel failed", (e as Error).message, { kind: "alert" });
    } finally {
      setCancelling(false);
    }
  };

  const jobDone = resumeJobProcessed(shownJob);
  const jobPct = shownJob && shownJob.total > 0 ? Math.min(100, Math.round((jobDone / shownJob.total) * 100)) : 100;
  const activeScope = scope || data?.defaultScope || "recent";

  return (
    <div className="hg-modal-scrim" onMouseDown={() => !submitting && onClose()}>
      <div className="hg-res-modal" role="dialog" aria-modal="true" aria-label="Resume all sessions" onMouseDown={(e) => e.stopPropagation()}>
        <div className="hg-modal-hd">
          <h3>{shownJob ? (shownJob.status === "running" ? "Resuming sessions..." : "Session restore results") : "Resume terminal sessions"}</h3>
          <button type="button" className="btn sm ghost" disabled={submitting} onClick={onClose}>
            Close
          </button>
        </div>

        {shownJob ? (
          <>
            <div className="hg-res-strip-bar">
              <div className="hg-card-meta">
                <span>
                  {jobDone} of {shownJob.total} processed
                </span>
                <span className="sp" />
                <span>
                  {shownJob.started} launched · {shownJob.skipped} skipped · {shownJob.failed} failed
                  {shownJob.cancelled > 0 ? ` · ${shownJob.cancelled} cancelled` : ""}
                </span>
              </div>
              <div className="hg-bar-bg">
                <div className={`hg-bar-fg${shownJob.failed > 0 ? " warn" : ""}`} style={{ width: `${jobPct}%` }} />
              </div>
            </div>

            <div className="hg-res-list">
              {shownJob.items.map((it) => (
                <div key={it.agentId} className="hg-res-row dis">
                  <AgentIcon agent={it.tool || "claude"} size={15} />
                  <div className="hg-res-main">
                    <div className="hg-res-ti" title={it.title || it.agentId}>
                      {it.title || it.sessionId || it.agentId}
                    </div>
                    <div className="hg-res-meta">
                      <span className="hg-res-cwd" title={it.cwd}>
                        {it.cwd || "no directory"}
                      </span>
                      {it.reason && <span>· {resumeReasonLabel(it.reason)}</span>}
                    </div>
                    {it.error && (
                      <div className="hg-res-err" title={it.error}>
                        {it.error}
                      </div>
                    )}
                  </div>
                  <span className={`hg-res-pill${it.status === "started" && it.readiness !== "ready" ? " warn" : itemStatusClass(it.status)}`}>{it.status === "started" && it.readiness ? { ready: "Ready", connected: "Connected", launched: "Launched", unverified: "Unverified" }[it.readiness] : itemStatusLabel(it.status)}</span>
                </div>
              ))}
            </div>

            <div className="hg-res-ft">
              <Link to="/settings/agents" className="btn sm ghost" onClick={onClose}>
                Auto-resume settings
              </Link>
              <span className="sp" />
              {shownJob.status === "running" ? (
                <button type="button" className="btn sm deny" disabled={cancelling} onClick={() => void cancelBatch()}>
                  {cancelling ? "Cancelling..." : "Cancel remaining"}
                </button>
              ) : (
                <>
                  <button
                    type="button"
                    className="btn sm"
                    onClick={() => {
                      setViewJobId("");
                      void loadCandidates(scope, hours);
                    }}
                  >
                    Back to list
                  </button>
                  <button type="button" className="btn sm pri" onClick={onClose}>
                    Done
                  </button>
                </>
              )}
            </div>
          </>
        ) : (
          <>
            <div className="hg-res-ctl">
              <div className="hg-res-tabs" role="tablist" aria-label="Session scope">
                <button
                  type="button"
                  role="tab"
                  aria-selected={activeScope === "last-boot"}
                  className={`hg-res-tab${activeScope === "last-boot" ? " on" : ""}`}
                  onClick={() => switchScope("last-boot")}
                >
                  Before restart
                  <span className="xs muted">{data?.counts.lastBootEligible ?? 0}</span>
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={activeScope === "recent"}
                  className={`hg-res-tab${activeScope === "recent" ? " on" : ""}`}
                  onClick={() => switchScope("recent")}
                >
                  Recent stopped
                  <span className="xs muted">{data?.counts.recentEligible ?? 0}</span>
                </button>
              </div>
              {activeScope === "recent" && (
                <select className="hg-res-sel" aria-label="Time window" value={hours} onChange={(e) => switchHours(Number(e.target.value))}>
                  {HOURS_OPTIONS.map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
              )}
              <span className="sp" />
              <button type="button" className="btn sm ghost" disabled={loading} onClick={() => void loadCandidates(scope, hours)}>
                Refresh
              </button>
            </div>

            <div className="hg-res-bar">
              <label className="row" style={{ gap: 6, cursor: eligible.length && !loading ? "pointer" : "default" }}>
                <input type="checkbox" checked={allEligibleSelected} disabled={loading || eligible.length === 0} onChange={toggleAll} />
                <span>Select all eligible ({eligible.length})</span>
              </label>
              <span className="sp" />
              <span className="xs muted">
                Terminal CLI only · {selected.size} selected
              </span>
            </div>

            {err && (
              <div className="err-t xs" role="alert">
                {err}
              </div>
            )}

            <div className="hg-res-list">
              {loading && <div className="xs muted">Loading sessions...</div>}
              {!loading && candidates.length === 0 && (
                <div className="xs muted">
                  {activeScope === "last-boot"
                    ? "No open terminal CLI sessions were saved before the last Mac restart."
                    : "No stopped terminal CLI sessions found in this time window."}
                </div>
              )}
              {!loading &&
                candidates.map((c) => {
                  const checked = selected.has(c.agentId);
                  return (
                    <label key={c.agentId} className={`hg-res-row${c.eligible ? "" : " dis"}`}>
                      <input type="checkbox" checked={checked} disabled={!c.eligible} onChange={() => toggleOne(c.agentId)} />
                      <AgentIcon agent={c.tool || "claude"} size={15} />
                      <div className="hg-res-main">
                        <div className="hg-res-ti" title={c.title}>
                          {c.title || c.sessionId}
                        </div>
                        <div className="hg-res-meta">
                          <span>{c.repo || "workspace"}</span>
                          {c.branch && <span>· {c.branch}</span>}
                          <span className="hg-res-cwd" title={c.cwd}>
                            · {c.cwd}
                          </span>
                        </div>
                      </div>
                      {c.eligible ? (
                        <span className="xs muted">{fmtAgo(c.lastActivityAt)}</span>
                      ) : (
                        <span className="hg-res-pill warn">{resumeReasonLabel(c.reason)}</span>
                      )}
                    </label>
                  );
                })}
            </div>

            <div className="hg-res-ft">
              <Link to="/settings/agents" className="btn sm ghost" onClick={onClose}>
                Auto-resume: {data?.settings.autoResumeOnReboot ? "On" : "Off"}
              </Link>
              <span className="sp" />
              <button type="button" className="btn sm" disabled={submitting} onClick={onClose}>
                Cancel
              </button>
              <button type="button" className="btn sm pri" disabled={submitting || loading || !scopeSynced || selected.size === 0} onClick={() => void startBatch()}>
                {submitting ? "Starting..." : `Resume ${selected.size} ${selected.size === 1 ? "session" : "sessions"}`}
              </button>
            </div>
          </>
        )}
      </div>
    </div>
  );
}
