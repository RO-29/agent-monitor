// /now Mission Control: needs-you hero, active agent cards, 3-hour work/wait lanes, spend & quota strip.
import { useEffect, useMemo, useState } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { api } from "../../api/client";
import { showToast } from "../../app/toast";
import { fmtAgo, fmtUsd } from "../../lib/format";
import { useDocTitle } from "../../lib/title";
import { useLive } from "../../lib/ws";
import { claudeDeskApi } from "../api/claudeDesk";
import { fetchThreadCapabilities } from "../api/capabilities";
import { useTasks } from "../api/board";
import { useApi, v3 } from "../api/client";
import { cursorApi, isCursorAlreadyResolved } from "../api/cursor";
import { drivenNeedIds, dropNeedsYou, refreshNeedsYou, sessionKey, useNeedsYou, type NeedsYouItem } from "../api/needsYou";
import { interruptThread, useOrch } from "../api/orch";
import { resumeApi, resumeJobProcessed, useResumeJob, type ResumeScope } from "../api/resume";
import { isWave5ApprovalId, resolveWave5Approval } from "../api/wave5";
import { fmtResetIn, usageLevel, useUsageGroups } from "../api/usage";
import { AgentIcon } from "../components/AgentIcon";
import { ResumeAllModal } from "../components/ResumeAllModal";
import { agentName, useV3 } from "../live";
import { buildRows } from "../model";
import { buildWRows, type WRow } from "./workspace/rows";

function fmtClock(ms: number): string {
  if (!ms) return "";
  return new Date(ms).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
}

function itemHref(i: NeedsYouItem, threadOf: Record<string, string>): string {
  const d = i.approval?.drivenId || i.threadId;
  if (d) return `/w/${encodeURIComponent(d)}`;
  const sid = sessionKey(i);
  if (sid) return `/w/${encodeURIComponent(threadOf[sid] || sid)}`;
  return "/needs";
}

function itemSummary(i: NeedsYouItem): string {
  if (i.approval) return i.approval.summary || i.approval.toolName || "Approval waiting";
  if (i.mcp) return i.mcp.riskReason || i.mcp.toolName || "Tool permission waiting";
  if (i.question) return i.question.questions?.[0]?.question || i.question.why || i.question.tool || "Question waiting";
  return i.message || i.why || "Waiting for your input";
}

export default function Now() {
  useDocTitle("Now");
  const nav = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();
  const v = useV3();
  const live = useLive();
  const orch = useOrch();
  const ny = useNeedsYou({ fast: true });
  const nowApi = useApi(() => v3.now(), [], { poll: 15_000 });
  const setupApi = useApi(() => v3.setup(), [], { poll: 60_000 });
  const resumeCands = useApi(() => resumeApi.candidates(), [], { poll: 30_000, keep: true });
  const resumeJob = useResumeJob();
  const usageApi = useUsageGroups(60_000);
  const [busyId, setBusyId] = useState("");
  const [resumeOpen, setResumeOpen] = useState(false);
  const [resumeScope, setResumeScope] = useState<ResumeScope | undefined>(undefined);

  useEffect(() => {
    if (searchParams.get("resumeAll") === "1") {
      setResumeScope(undefined);
      setResumeOpen(true);
      const next = new URLSearchParams(searchParams);
      next.delete("resumeAll");
      setSearchParams(next, { replace: true });
    }
  }, [searchParams, setSearchParams]);

  useEffect(() => {
    if (resumeJob.job && resumeJob.job.status !== "running") {
      resumeCands.reload();
    }
  }, [resumeJob.job?.id, resumeJob.job?.status]); // eslint-disable-line react-hooks/exhaustive-deps

  const watchedRows = useMemo(() => buildRows(v, live, ny), [v.version, live.version, ny.version]); // eslint-disable-line react-hooks/exhaustive-deps
  const needIds = useMemo(() => drivenNeedIds(ny.items, v.approvals.values()), [ny.version, v.approvals]); // eslint-disable-line react-hooks/exhaustive-deps
  const allRows = useMemo(
    () => buildWRows(orch, watchedRows, needIds, Date.now(), 20, live.sessions),
    [orch, watchedRows, needIds, live.sessions],
  );

  // Active agents first: needs you, working, error, then recent ready threads.
  const activeCards = useMemo(() => {
    const rank = (r: WRow) => (r.group === "need" ? 0 : r.group === "working" ? 1 : r.driven?.status === "error" || r.threadStatus === "error" ? 2 : r.group === "ready" ? 3 : 4);
    return allRows
      .filter((r) => r.group !== "settled" || r.driven?.status === "error")
      .sort((a, b) => rank(a) - rank(b) || b.at - a.at)
      .slice(0, 12);
  }, [allRows]);

  const workingCount = allRows.filter((r) => r.group === "working").length;
  const needCount = ny.items.length;
  const { tasks } = useTasks();
  const decisions = [...ny.items].sort((a, b) => Number(a.kind === "error") - Number(b.kind === "error") || a.at - b.at);
  const stalled = (tasks || []).filter((t) => t.status === "failed" || (t.status === "open" && t.blocked));
  const review = (tasks || []).filter((t) => t.status === "review");

  const failedChecks = (setupApi.data?.checks || []).filter((c) => !c.ok);
  const healthDegraded = setupApi.data ? !setupApi.data.ready || failedChecks.length > 0 : false;

  const decideApproval = async (item: NeedsYouItem, behavior: "allow" | "deny") => {
    if (!item.approval || busyId) return;
    setBusyId(item.key);
    try {
      if (isWave5ApprovalId(item.approval.id)) {
        const res = await resolveWave5Approval(item.approval.id, { behavior });
        dropNeedsYou(item.key, item.promptKey);
        void refreshNeedsYou();
        showToast(res === "elsewhere" ? "Already answered" : behavior === "allow" ? "Approved" : "Denied");
      } else {
        await v3.decide(item.approval.id, { behavior });
        dropNeedsYou(item.key, item.promptKey);
        showToast(behavior === "allow" ? "Approved" : "Denied");
      }
    } catch (e) {
      showToast("Decision failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyId("");
    }
  };

  const stopRow = async (r: WRow) => {
    if (busyId) return;
    setBusyId(`stop:${r.id}`);
    try {
      if ((r.mode === "driven" && r.driven) || r.id.startsWith("ot_")) {
        await interruptThread(r.driven?.id || r.id, r.driven?.status === "waiting");
        showToast("Stop sent");
        return;
      }
      const sid = r.watched?.thread?.sessions[r.watched.thread.sessions.length - 1] || r.watched?.session?.id || r.id;
      if (sid.startsWith("ot_")) {
        await interruptThread(sid);
        showToast("Stop sent");
        return;
      }
      // Route stop by server capabilities so Cursor CLI and Claude Desktop do not misroute by prefix.
      const { data: cap } = await fetchThreadCapabilities(sid);
      switch (cap?.kind) {
        case "driven":
          await interruptThread(cap.threadId || sid);
          break;
        case "cursor-desktop":
          await cursorApi.stop(sid);
          break;
        case "claude-desktop":
          await claudeDeskApi.stop(sid);
          break;
        case "watched-cli":
        case "cursor-cli":
          await api.cancel(sid);
          break;
        default:
          if (sid.startsWith("claude:local_") || sid.startsWith("claude-desk:")) await claudeDeskApi.stop(sid);
          else await api.cancel(sid);
          break;
      }
      showToast("Stop sent");
    } catch (e) {
      showToast("Could not stop agent", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyId("");
    }
  };

  const resumeRow = async (r: WRow) => {
    if (busyId) return;
    const sid = r.watched?.thread?.sessions[r.watched.thread.sessions.length - 1] || r.watched?.session?.id || "";
    if (sid.startsWith("cursor:")) {
      const needItem = ny.items.find(
        (i) =>
          i.kind === "error" &&
          !!i.promptKey?.startsWith("cursor-resume:") &&
          (sessionKey(i) === sid || sessionKey(i) === r.id || i.threadId === r.id || i.threadId === r.openId),
      );
      setBusyId(`res:${r.id}`);
      try {
        const res = await cursorApi.resume(sid, needItem?.promptKey);
        if (needItem) dropNeedsYou(needItem.key, needItem.promptKey);
        showToast(res?.alreadyRunning ? "Cursor chat is already running" : "Resumed Cursor turn");
      } catch (e) {
        if (isCursorAlreadyResolved(e)) {
          if (needItem) dropNeedsYou(needItem.key, needItem.promptKey);
          showToast("Stop already resolved elsewhere");
        } else {
          showToast("Could not resume", (e as Error).message, { kind: "alert" });
        }
      } finally {
        setBusyId("");
        void refreshNeedsYou();
      }
      return;
    }
    nav(`/w/${encodeURIComponent(r.openId || r.id)}`);
  };

  const lanes = nowApi.data?.lanes || [];
  const laneFrom = nowApi.data?.from || Date.now() - 3 * 3600_000;
  const laneTo = nowApi.data?.to || Date.now();
  const laneSpan = Math.max(1, laneTo - laneFrom);
  const ticks = [0, 1, 2, 3].map((i) => fmtClock(laneFrom + (laneSpan * i) / 3));

  const quotaGroups = useMemo(
    () =>
      (usageApi.data?.groups || []).filter((g) => g.a.windows.some((w) => (w.key === "5h" || w.key === "weekly") && w.usedPercent != null)).slice(0, 3),
    [usageApi.data],
  );

  const bootInfo = resumeCands.data?.boot;
  const unresumedBootCount = bootInfo?.unresumedLastBoot ?? 0;
  const showRebootBanner = Boolean(bootInfo?.hasUnresumedLastBoot && !bootInfo.bannerDismissed && unresumedBootCount > 0);
  const activeResumeJob = resumeJob.job?.status === "running" ? resumeJob.job : null;
  const resumeJobDone = resumeJobProcessed(activeResumeJob);
  const resumeJobPct = activeResumeJob && activeResumeJob.total > 0 ? Math.min(100, Math.round((resumeJobDone / activeResumeJob.total) * 100)) : 0;

  const quickResumeLastBoot = async () => {
    if (busyId) return;
    setBusyId("resume-boot");
    try {
      const job = await resumeApi.start({ scope: "last-boot" });
      resumeJob.setJob(job);
      setResumeScope("last-boot");
      setResumeOpen(true);
    } catch (e) {
      showToast("Resume failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyId("");
    }
  };

  const dismissRebootBanner = async () => {
    if (busyId) return;
    setBusyId("resume-dismiss");
    try {
      await resumeApi.dismissBanner();
      resumeCands.reload();
    } catch (e) {
      showToast("Could not dismiss", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyId("");
    }
  };

  const cancelResumeJob = async () => {
    if (busyId) return;
    setBusyId("resume-cancel");
    try {
      const res = await resumeApi.cancel();
      if ("id" in res && res.id) resumeJob.setJob(res);
      showToast("Cancelled remaining sessions");
    } catch (e) {
      showToast("Cancel failed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusyId("");
    }
  };

  return (
    <div className="hg-now">
      <div className="hg-now-in">
        <header className="hg-now-hd">
          <div>
            <h1>Now</h1>
            <div className="hg-now-sub">
              {workingCount} working · {needCount} waiting on you · {nowApi.data?.doneToday ?? 0} done today
            </div>
          </div>
          <div className="hg-now-act">
            <Link
              to="/settings/agents"
              className={`hg-health${healthDegraded ? " warn" : ""}`}
              title={healthDegraded ? failedChecks.map((c) => `${c.name}: ${c.detail || "check failed"}`).join("\n") : "All required checks passed"}
            >
              <span className={`hg-health-dot${healthDegraded ? " warn" : ""}`} aria-hidden="true" />
              <span>{healthDegraded ? `${failedChecks.length} setup ${failedChecks.length === 1 ? "issue" : "issues"}` : "Healthy"}</span>
            </Link>
            <button
              type="button"
              className="btn"
              onClick={() => {
                setResumeScope(undefined);
                setResumeOpen(true);
              }}
            >
              Resume all
            </button>
            <button type="button" className="btn pri" onClick={() => nav("/w/new")}>
              New thread
            </button>
          </div>
        </header>

        {activeResumeJob && (
          <section className="hg-res-strip" aria-label="Session restore in progress">
            <div className="hg-res-strip-bar">
              <div className="hg-res-ban-ti">
                Resuming sessions ({resumeJobDone} of {activeResumeJob.total})
              </div>
              <div className="hg-bar-bg">
                <div className="hg-bar-fg" style={{ width: `${resumeJobPct}%` }} />
              </div>
            </div>
            <div className="hg-res-ban-act">
              <button type="button" className="btn sm" onClick={() => setResumeOpen(true)}>
                View
              </button>
              <button type="button" className="btn sm ghost" disabled={busyId === "resume-cancel"} onClick={() => void cancelResumeJob()}>
                Cancel
              </button>
            </div>
          </section>
        )}

        {showRebootBanner && !activeResumeJob && (
          <section className="hg-res-ban" aria-label="Restore sessions from before restart">
            <div className="hg-res-ban-body">
              <div className="hg-res-ban-ti">
                {unresumedBootCount} terminal {unresumedBootCount === 1 ? "session was" : "sessions were"} open before Mac restart
              </div>
              <div className="hg-res-ban-sub">Restore stopped CLI sessions in tmux panes without sending a prompt.</div>
            </div>
            <div className="hg-res-ban-act">
              <button type="button" className="btn sm pri" disabled={busyId === "resume-boot"} onClick={() => void quickResumeLastBoot()}>
                {busyId === "resume-boot" ? "Starting..." : `Resume all ${unresumedBootCount}`}
              </button>
              <button
                type="button"
                className="btn sm"
                onClick={() => {
                  setResumeScope("last-boot");
                  setResumeOpen(true);
                }}
              >
                Review
              </button>
              <button type="button" className="btn sm ghost" disabled={busyId === "resume-dismiss"} onClick={() => void dismissRebootBanner()}>
                Dismiss
              </button>
            </div>
          </section>
        )}

        <section className={`hg-hero${needCount === 0 ? " calm" : ""}`} aria-label="Needs you">
          <div className="hg-hero-hd">
            <h2>{needCount > 0 ? "Needs your attention" : "No pending decisions"}</h2>
            {needCount > 0 && <span className="hg-hero-cnt">{needCount}</span>}
            {needCount === 0 && <span className="xs muted">No agents are waiting on you right now.</span>}
            <span className="sp" />
            {needCount > 0 && (
              <Link to="/needs" className="btn sm ghost">
                View all {needCount}
              </Link>
            )}
          </div>
          {needCount > 0 && (
            <div className="hg-hero-list">
              {decisions.slice(0, 5).map((item) => {
                const href = itemHref(item, v.threadOf);
                const isApproval = item.kind === "approval" && item.approval && item.answerable && item.approval.kind === "permission" && item.approval.risk === "low" && !item.approval.options?.length;
                return (
                  <div key={item.key} className="hg-ny-row">
                    <AgentIcon agent={item.agent || item.approval?.agent || "claude"} size={16} />
                    <div className="hg-ny-body">
                      <div className="hg-ny-title">
                        <span>{item.title || agentName(item.agent || "") || "Agent"}</span>
                        <span className="xs muted">{fmtAgo(item.at)}</span>
                      </div>
                      <div className="hg-ny-why" title={itemSummary(item)}>
                        {itemSummary(item)}
                      </div>
                    </div>
                    <div className="hg-ny-btns">
                      {isApproval && (
                        <>
                          <button type="button" className="btn sm allow" disabled={busyId === item.key} onClick={() => void decideApproval(item, "allow")}>
                            Allow
                          </button>
                          <button type="button" className="btn sm deny" disabled={busyId === item.key} onClick={() => void decideApproval(item, "deny")}>
                            Deny
                          </button>
                        </>
                      )}
                      <Link to={href} className="btn sm">
                        Open
                      </Link>
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </section>

        {([["Stalled work", stalled], ["Ready for review", review]] as const).map(([label, list]) => list.length > 0 && (
          <section key={label} aria-label={label}>
            <div className="hg-sec-hd"><h2>{label} · {list.length}</h2><Link className="btn sm ghost" to="/tasks">All tasks</Link></div>
            {list.slice(0, 5).map((task) => (
              <div className="hg-ny-row" key={task.id}>
                <div className="hg-ny-body">
                  <div className="hg-ny-title">{task.title} · {task.claimer || task.agent || "Unassigned"} · {fmtAgo(task.updatedAt)}</div>
                  <div className="hg-ny-why">{task.blocked ? "Waiting for " + task.after.map((id) => tasks?.find((t) => t.id === id)).filter((t) => t && t.status !== "done").map((t) => t?.title).join(", ") : task.result || task.status}</div>
                </div>
                <Link className="btn sm" to={`/tasks?open=${encodeURIComponent(task.id)}`}>{task.status === "review" ? "Review" : "Inspect"}</Link>
              </div>
            ))}
          </section>
        ))}
        <section aria-label="Active agents">
          <div className="hg-sec-hd">
            <h2>Active agents</h2>
            <span className="hg-sec-meta">{activeCards.length} shown</span>
            <Link to="/w" className="btn sm ghost">
              All threads
            </Link>
          </div>
          {activeCards.length === 0 ? (
            <div className="hg-card">
              <div className="xs muted">No active agents right now. Start a new thread or launch an agent in your terminal.</div>
            </div>
          ) : (
            <div className="hg-grid">
              {activeCards.map((r) => {
                const isRun = r.group === "working";
                const isNeed = r.group === "need";
                const isErr = r.driven?.status === "error" || r.threadStatus === "error";
                const cardCls = isNeed ? " need" : isRun ? " run" : "";
                const stCls = isErr ? " err" : isNeed ? " need" : isRun ? " run" : " ok";
                const step = r.driven?.error || r.watched?.thread?.liveActivity || r.watched?.session?.permissionMessage || r.watched?.session?.lastMessage || r.watched?.thread?.outcomeLine || r.note || r.status;
                const href = `/w/${encodeURIComponent(r.openId || r.id)}`;
                return (
                  <article key={r.id} className={`hg-card${cardCls}`}>
                    <div className="hg-card-top">
                      <AgentIcon agent={r.agent} size={15} />
                      <Link to={href} className="hg-card-ti" title={r.title}>
                        {r.title}
                      </Link>
                      <span className={`hg-card-st${stCls}`}>{r.status}</span>
                    </div>
                    <div className="hg-card-meta">
                      <span className="hg-card-repo">{r.repo || "workspace"}</span>
                      {r.branch && <span>· {r.branch}</span>}
                      <span className="sp" />
                      <span>{fmtAgo(r.at)}</span>
                    </div>
                    <div className="hg-card-step" title={step}>
                      {step}
                    </div>
                    <div className="hg-card-ft">
                      <Link to={href} className="btn sm">
                        Open
                      </Link>
                      {isRun && (
                        <button type="button" className="btn sm ghost" disabled={busyId === `stop:${r.id}`} onClick={() => void stopRow(r)}>
                          {busyId === `stop:${r.id}` ? "Stopping..." : "Stop"}
                        </button>
                      )}
                      {!isRun && (isErr || r.agent === "cursor") && (
                        <button type="button" className="btn sm ghost" disabled={busyId === `res:${r.id}`} onClick={() => void resumeRow(r)}>
                          {busyId === `res:${r.id}` ? "Resuming..." : "Resume"}
                        </button>
                      )}
                    </div>
                  </article>
                );
              })}
            </div>
          )}
        </section>

        <section aria-label="3-hour timeline">
          <div className="hg-sec-hd">
            <h2>Last 3 hours</h2>
            <div className="hg-lane-leg">
              <span className="xs">Work</span>
              <span className="xs">Wait</span>
              <span className="xs">Error</span>
            </div>
          </div>
          <div className="hg-lanes">
            {lanes.length === 0 ? (
              <div className="xs muted">No agent activity in the last 3 hours.</div>
            ) : (
              <>
                <div className="hg-lane-axis">
                  <span>Thread</span>
                  <div className="hg-lane-ticks">
                    {ticks.map((tk, i) => (
                      <span key={i}>{tk}</span>
                    ))}
                  </div>
                </div>
                {lanes.slice(0, 10).map((lane) => (
                  <div key={lane.threadId} className="hg-lane-row">
                    <Link to={`/w/${encodeURIComponent(lane.threadId)}`} className="hg-lane-lbl" title={lane.display}>
                      <AgentIcon agent={lane.agent} size={13} />
                      <span className="hg-lane-name">{lane.display || lane.threadId}</span>
                    </Link>
                    <div className="hg-lane-trk" aria-label={`Activity bars for ${lane.display}`}>
                      {(lane.bars || []).map((b, bi) => {
                        const left = Math.max(0, Math.min(100, ((b.from - laneFrom) / laneSpan) * 100));
                        const right = Math.max(left, Math.min(100, ((b.to - laneFrom) / laneSpan) * 100));
                        const width = Math.max(0.8, right - left);
                        return <span key={bi} className={`hg-lane-seg ${b.kind}`} style={{ left: `${left}%`, width: `${width}%` }} />;
                      })}
                    </div>
                  </div>
                ))}
              </>
            )}
          </div>
        </section>

        <section aria-label="Spend and quota">
          <div className="hg-sec-hd">
            <h2>Today spend & quota</h2>
            <Link to="/settings/limits" className="btn sm ghost">
              Limits
            </Link>
          </div>
          <div className="hg-strip">
            <div className="hg-stat">
              <span className="hg-stat-k">Spend today</span>
              <span className="hg-stat-v">{fmtUsd(nowApi.data?.spendToday || 0)}</span>
              <span className="xs muted">
                {nowApi.data?.doneToday ?? 0} done · {nowApi.data?.errorsPerHour ?? 0} errors/hr
              </span>
            </div>
            {quotaGroups.map((g) => {
              const w5 = g.a.windows.find((w) => w.key === "5h");
              const w7 = g.a.windows.find((w) => w.key === "weekly");
              const p5 = w5?.usedPercent ?? null;
              const p7 = w7?.usedPercent ?? null;
              const lv5 = usageLevel(p5);
              const lv7 = usageLevel(p7);
              return (
                <div key={g.key} className="hg-stat">
                  <div className="hg-card-top">
                    <AgentIcon agent={g.agent} size={14} />
                    <span className="hg-stat-k">{agentName(g.agent)}{g.a.profile ? ` (${g.a.profile})` : ""}</span>
                  </div>
                  {p5 != null && (
                    <div>
                      <div className="hg-card-meta">
                        <span>5h window</span>
                        <span className="sp" />
                        <span>{Math.round(p5)}% {w5?.resetsAt ? `· ${fmtResetIn(w5.resetsAt)}` : ""}</span>
                      </div>
                      <div className="hg-bar-bg">
                        <div className={`hg-bar-fg${lv5 === "over" ? " err" : lv5 === "warn" ? " warn" : ""}`} style={{ width: `${Math.min(100, Math.max(0, p5))}%` }} />
                      </div>
                    </div>
                  )}
                  {p7 != null && (
                    <div>
                      <div className="hg-card-meta">
                        <span>7d window</span>
                        <span className="sp" />
                        <span>{Math.round(p7)}% {w7?.resetsAt ? `· ${fmtResetIn(w7.resetsAt)}` : ""}</span>
                      </div>
                      <div className="hg-bar-bg">
                        <div className={`hg-bar-fg${lv7 === "over" ? " err" : lv7 === "warn" ? " warn" : ""}`} style={{ width: `${Math.min(100, Math.max(0, p7))}%` }} />
                      </div>
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        </section>
      </div>
      <ResumeAllModal
        open={resumeOpen}
        initialScope={resumeScope}
        activeJob={resumeJob.job}
        onJobUpdate={resumeJob.setJob}
        onClose={() => {
          setResumeOpen(false);
          resumeCands.reload();
        }}
      />
    </div>
  );
}
