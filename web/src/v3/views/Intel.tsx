import { useState } from "react";
import { Link } from "react-router-dom";
import { fmtDuration as fmtDur0, fmtUsd } from "../../lib/format";
import { useApi, v3 } from "../api/client";
import type { IntelResponse } from "../api/types";
import { Empty, Load } from "../components/ui";
import "../styles/views.css";

const fmtDuration = (ms: number) => (ms > 0 && ms < 1000 ? "<1s" : fmtDur0(ms));
const plural = (n: number, w: string) => `${n} ${w}${n === 1 ? "" : "s"}`;
const FAM: Record<string, string> = { Bash: "var(--ok)", Read: "var(--read)", Grep: "var(--read)", Edit: "var(--need)", Write: "var(--need)", model: "var(--line-2)", Task: "var(--sub)", Agent: "var(--sub)" };

export default function Intel() {
  const [range, setRange] = useState<"today" | "7d">("today");
  const res = useApi(() => v3.intel(range), [range], { poll: 120_000, keep: true });
  return (
    <div className="view pad">
      <div className="viewhead">
        <div>
          <h2>Intelligence</h2>
          <p>What the transcripts say about how the work goes. Every number comes from parsed spans.</p>
        </div>
        <Link className="btn sm" to="/rules">
          Approval rules
        </Link>
        <span className="seg">
          <button className={range === "today" ? "on" : ""} onClick={() => setRange("today")}>
            Today
          </button>
          <button className={range === "7d" ? "on" : ""} onClick={() => setRange("7d")}>
            This week
          </button>
        </span>
      </div>
      <Load st={res} endpoint="/api/v3/intel" rows={8}>
        {(d) => <Body d={d} range={range} />}
      </Load>
    </div>
  );
}

const FAM_LABEL: Record<string, string> = { bash: "Bash", read: "Read / Grep", edit: "Edit / Write", agent: "Agent calls", subagent: "Subagents", mcp: "MCP", web: "Web", other: "Other", model: "Model (thinking)" };

/** Accepts both the spec's list shape and the map shape ops.go serves. */
function normalize(d: IntelResponse): IntelResponse {
  const out: IntelResponse = { ...d };
  if (!out.tools && d.timeByFamily) out.tools = Object.entries(d.timeByFamily).map(([k, ms]) => ({ name: FAM_LABEL[k] || k, ms }));
  if (!out.spendByProject && d.spendByRepo) out.spendByProject = Object.entries(d.spendByRepo).map(([k, usd]) => ({ project: k, usd, estimated: d.spendEstimated }));
  if (out.workMs === undefined && d.workByAgent) out.workMs = Object.values(d.workByAgent).reduce((a, b) => a + b, 0);
  if (!out.outputs && d.shipped) out.outputs = d.shipped.map((o) => ({ kind: o.kind || o.Kind || "output", label: o.label || o.Label || "", ref: o.ref || o.Ref, ts: o.ts || o.Ts, threadId: o.threadId || o.Thread }));
  if (out.waitMs !== undefined && d.waitKnown === false) out.waitMs = undefined;
  return out;
}

function Body({ d: raw, range }: { d: IntelResponse; range: string }) {
  const d = normalize(raw);
  const tools = (d.tools || []).map((t) => ({ name: t.tool || t.name || "?", ms: t.ms })).sort((a, b) => b.ms - a.ms);
  const tmax = Math.max(...tools.map((t) => t.ms), 1);
  const spend = (d.spendByProject || []).map((s) => ({ name: s.project || s.repo || "?", usd: s.usd, est: s.estimated })).filter((s) => s.usd > 0).sort((a, b) => b.usd - a.usd);
  const smax = Math.max(...spend.map((s) => s.usd), 0.01);
  const rf = d.repeatFailures || [];
  const label = range === "today" ? "today" : "this week";
  return (
    <>
      <div className="grid3">
        <div className="ibox">
          <h3>
            <span className="dot" />
            Waiting on you
          </h3>
          {d.waitMs !== undefined ? (
            d.waitMs > 0 ? <div className="bignum">{fmtDuration(d.waitMs)}</div> : <div className="muted">Nothing waiting</div>
          ) : (
            <div className="muted">not reported</div>
          )}
          {d.medianApprovalMs !== undefined && <div className="sm fg2 sp-mt6">Median approval took {fmtDuration(d.medianApprovalMs)}.</div>}
        </div>
        <div className="ibox">
          <h3>
            <span className="dot" />
            Agent work time
          </h3>
          {d.workMs !== undefined ? <div className="bignum">{fmtDuration(d.workMs)}</div> : <div className="muted">not reported</div>}
          {d.peakParallel !== undefined && <div className="sm fg2 sp-mt6">Peak {plural(d.peakParallel, "agent")} in parallel.</div>}
          {d.workByAgent && (
            <div className="sm fg2 sp-mt6">
              {Object.entries(d.workByAgent)
                .map(([k, v]) => `${k} ${fmtDuration(v)}`)
                .join(" · ")}
              {d.threads ? ` · ${plural(d.threads, "thread")}` : ""}
            </div>
          )}
        </div>
        <div className="ibox">
          <h3>
            <span className={`dot${rf.length ? " d-err" : ""}`} />
            Repeat failures
          </h3>
          {rf.length ? (
            <>
              <div className="bignum">
                {rf[0].count}×<small>same failure</small>
              </div>
              <div className="sm fg2 sp-mt6">
                <code>{rf[0].cmd || rf[0].cmdKey || rf[0].sig}</code>
                {rf[0].repo ? ` in ${rf[0].repo}` : ""}
                {rf[0].threads ? `, ${plural(rf[0].threads, "thread")}` : ""}.
              </div>
            </>
          ) : (
            <div className="muted">None {label}.</div>
          )}
        </div>
      </div>
      <div className="grid2 sp-mt16">
        <div className="ibox">
          <h3>Where agent time went · {label}</h3>
          {tools.length === 0 && <Empty title="No tool time yet." body={`No tool call finished ${label}. Time appears as agents run tools.`} />}
          {tools.slice(0, 8).map((t) => (
            <div key={t.name} className="hbar">
              <span className="trunc">{t.name}</span>
              <div className="tr">
                <i style={{ width: `${(t.ms / tmax) * 100}%`, background: FAM[t.name] || (t.name.startsWith("mcp") ? "var(--run)" : t.name.includes("codex") ? "var(--codex)" : "var(--accent)") }} />
              </div>
              <span className="v">{fmtDuration(t.ms)}</span>
            </div>
          ))}
        </div>
        <div className="ibox">
          <h3>Spend by project · {label}</h3>
          {spend.length === 0 && <Empty title="$0.00, no spend yet." body={`No priced usage was recorded ${label}. Spend appears as sessions report token use.`} />}
          {spend.slice(0, 8).map((s) => (
            <div key={s.name} className="hbar">
              <span className="trunc">{s.name}</span>
              <div className="tr">
                <i style={{ width: `${(s.usd / smax) * 100}%`, background: "var(--accent)" }} />
              </div>
              <span className="v">{fmtUsd(s.usd, s.est)}</span>
            </div>
          ))}
          {spend.some((s) => s.est) && <div className="xs muted sp-mt6">≈ marks a list-price estimate.</div>}
        </div>
      </div>
      {(d.outputs?.length || 0) > 0 && (
        <div className="ibox sp-mt16">
          <h3>
            Shipped · {label}
            <span className="muted xs">{d.outputs!.filter((o) => o.kind === "commit").length} commits</span>
          </h3>
          <div className="row sp-wrap6">
            {d.outputs!.filter((o) => o.kind !== "commit").slice(0, 30).map((o, i) =>
              o.ref && /^https?:/.test(o.ref) ? (
                <a key={i} className="pill p-ok" href={o.ref} target="_blank" rel="noreferrer">
                  {o.kind} · {o.label}
                </a>
              ) : (
                <span key={i} className="pill p-mute" title={o.ref}>
                  {o.kind} · {o.label}
                </span>
              ),
            )}
          </div>
        </div>
      )}
    </>
  );
}
