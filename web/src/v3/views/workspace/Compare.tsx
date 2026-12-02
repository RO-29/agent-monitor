// Compare: the runs of one parallel start side by side. Pick one, then close the others.
import { useState } from "react";
import { Link, useNavigate, useParams } from "react-router-dom";
import { ApiError, useApi } from "../../api/client";
import { agentCls, agentLabel, closeThread, gitApi, type OAgent, type OThread } from "../../api/orch";
import { p7 } from "../../api/p7";
import { showToast } from "../../../app/toast";
import { useDocTitle } from "../../../lib/title";
import { fmtDur } from "../../../lib/format";
import { ConfirmInline } from "../../components/Confirm";
import { DiffView } from "./Diff";
import { gitErrorToast, useDiffNav } from "./git";
import "../../styles/compare.css";

export interface CompareRun {
  threadId: string;
  agent: OAgent;
  model: string;
  state: string;
  cost: number;
  durationMs: number;
  stat: { files: number; add: number; del: number };
  diffStat: { path: string; status: string; add: number; del: number }[];
  tests: "pass" | "fail" | "";
  branch?: string;
  worktree: boolean;
  merged: boolean;
  diffError?: string;
}
export interface CompareRunIn {
  agent: OAgent;
  model?: string;
  sandbox?: string;
  permissionMode?: string;
}

async function jreq<T>(method: string, url: string, body?: unknown): Promise<T> {
  let r: Response;
  try {
    r = await fetch(url, { method, cache: "no-store", headers: body ? { "Content-Type": "application/json" } : undefined, body: body ? JSON.stringify(body) : undefined });
  } catch (e) {
    throw new ApiError(0, `daemon unreachable (${(e as Error).message})`);
  }
  const t = await r.text();
  let j: { error?: string } | undefined;
  try {
    j = t ? JSON.parse(t) : undefined;
  } catch {
    j = undefined;
  }
  if (!r.ok) throw new ApiError(r.status, j?.error || `${method} ${url}: ${r.status}`, j);
  return j as T;
}

export const startCompare = (b: { cwd: string; prompt: string; attachments?: string[]; runs: CompareRunIn[] }) => jreq<{ group: string; threads: OThread[] }>("POST", "/api/compare", b);
const loadCompare = (group: string) => jreq<{ group: string; runs: CompareRun[] }>("GET", `/api/compare/${encodeURIComponent(group)}`);

const ACTIVE = new Set(["starting", "running", "waiting"]);
const stateText = (s: string) => (ACTIVE.has(s) ? "Running" : s === "idle" ? "Finished" : s === "error" ? "Failed" : s === "closed" ? "Closed" : s);

function Column({ r, n, winner, busy, onPick, onPr, onView }: { r: CompareRun; n: number; winner: string; busy: boolean; onPick: () => void; onPr: () => void; onView: () => void }) {
  const active = ACTIVE.has(r.state);
  const lost = !!winner && winner !== r.threadId;
  return (
    <article className={`cmp-col ${winner === r.threadId ? "won" : ""} ${lost ? "out" : ""}`} aria-label={`Run ${n}`}>
      <div className="cmp-top">
        <span className={`wag ${agentCls(r.agent)}`} />
        <b>
          {n}. {agentLabel(r.agent)}
          {r.model ? ` (${r.model})` : ""}
        </b>
        <span className="muted sm">{stateText(r.state)}</span>
      </div>
      <dl className="cmp-facts">
        <dt>Cost</dt>
        <dd>{r.cost ? `$${r.cost.toFixed(2)}` : "none yet"}</dd>
        <dt>Time</dt>
        <dd>{r.durationMs ? fmtDur(r.durationMs) : "none yet"}</dd>
        <dt>Changes</dt>
        <dd>
          {r.stat.files} {r.stat.files === 1 ? "file" : "files"} <span className="cmp-add">+{r.stat.add}</span> <span className="cmp-del">-{r.stat.del}</span>
        </dd>
        <dt>Tests</dt>
        <dd>{r.tests === "pass" ? "Passed" : r.tests === "fail" ? "Failed" : "Not known"}</dd>
        {r.branch && (
          <>
            <dt>Branch</dt>
            <dd className="mono trunc">{r.branch}</dd>
          </>
        )}
      </dl>
      {r.diffError && <span className="muted sm">Diff not available: {r.diffError}</span>}
      {r.diffStat.length > 0 && (
        <ul className="cmp-files" aria-label="Changed files">
          {r.diffStat.map((f) => (
            <li key={f.path}>
              <span title={f.path}>{f.path}</span>
              <span>
                <span className="cmp-add">+{f.add}</span> <span className="cmp-del">-{f.del}</span>
              </span>
            </li>
          ))}
        </ul>
      )}
      <div className="cmp-acts">
        <button className="btn sm" disabled={!r.worktree} onClick={onView}>
          View diff
        </button>
        <Link className="btn sm ghost" to={`/w/${encodeURIComponent(r.threadId)}`}>
          Open thread
        </Link>
        <button className="btn sm pri" disabled={busy || active || !r.worktree || !!winner} title={active ? "Wait for the run to finish" : undefined} onClick={onPick}>
          Pick this one
        </button>
        <button className="btn sm" disabled={busy || active || !r.worktree} onClick={onPr}>
          Open PR
        </button>
      </div>
    </article>
  );
}

export default function Compare() {
  const { group = "" } = useParams();
  useDocTitle("Compare runs");
  const nav = useNavigate();
  const dn = useDiffNav();
  const [view, setView] = useState("");
  const [winner, setWinner] = useState("");
  const [busy, setBusy] = useState(false);
  const st = useApi(() => loadCompare(group), [group], { poll: 4000, keep: true });
  const runs = st.data?.runs || [];
  const won = winner || runs.find((r) => r.merged)?.threadId || "";
  const closed = !!won && runs.filter((r) => r.threadId !== won).every((r) => r.state === "closed");

  const pick = async (r: CompareRun) => {
    setBusy(true);
    try {
      // The merge refuses a dirty worktree, so the agent's edits are committed first.
      try {
        await gitApi().commit(r.threadId, `Compare pick: ${agentLabel(r.agent)}`);
      } catch (e) {
        if (!(e instanceof ApiError && e.status === 409)) throw e; // 409: nothing to commit
      }
      await p7.merge(r.threadId, { strategy: "squash" });
      setWinner(r.threadId);
      showToast("Merged", `Run ${runs.indexOf(r) + 1} is merged.`);
      st.reload();
    } catch (e) {
      gitErrorToast("Could not merge this run", e);
    }
    setBusy(false);
  };
  const pr = async (r: CompareRun) => {
    setBusy(true);
    try {
      const g = gitApi();
      await g.commit(r.threadId, `Compare run: ${agentLabel(r.agent)}`).catch((e) => {
        if (!(e instanceof ApiError && e.status === 409)) throw e;
      });
      await g.push(r.threadId);
      const out = await g.pr(r.threadId, { title: `${agentLabel(r.agent)} run`, draft: true });
      showToast("Pull request opened", out.url || "", { onClick: out.url ? () => window.open(out.url, "_blank", "noopener") : undefined });
    } catch (e) {
      gitErrorToast("Could not open a pull request", e);
    }
    setBusy(false);
  };
  const closeOthers = async () => {
    setBusy(true);
    for (const r of runs.filter((x) => x.threadId !== won)) {
      try {
        await closeThread(r.threadId);
        if (r.worktree) await gitApi().removeWorktree(r.threadId, true);
      } catch (e) {
        gitErrorToast(`Could not close run ${runs.indexOf(r) + 1}`, e);
      }
    }
    setBusy(false);
    st.reload();
  };

  return (
    <section className="cmp" aria-label="Compare runs">
      <div className="cmp-head">
        <button className="btn sm ghost" onClick={() => nav("/w")} aria-label="Back to threads">
          ‹
        </button>
        <h2>Compare runs</h2>
        {st.loading && !st.data && <span className="muted sm">Loading...</span>}
      </div>
      {st.error && !st.data && <p className="muted">Could not load this group: {st.error}</p>}
      {st.missing && <p className="muted">This group does not exist, or this daemon has no compare route.</p>}
      {won && !closed && (
        <div className="cmp-note" role="status">
          <span>The pick is merged. The other runs still hold their worktrees.</span>
          <ConfirmInline label="Close the other runs" prompt="Stop them and remove their worktrees?" className="btn sm" disabled={busy} onConfirm={() => void closeOthers()}>
            Close the others
          </ConfirmInline>
        </div>
      )}
      {won && closed && <div className="cmp-note">The other runs are closed. Their branches are kept.</div>}
      <div className="cmp-cols">
        {runs.map((r, i) => (
          <Column key={r.threadId} r={r} n={i + 1} winner={won} busy={busy} onPick={() => void pick(r)} onPr={() => void pr(r)} onView={() => (setView(r.threadId), dn.open({ from: "base", to: "worktree", label: `Run ${i + 1}` }))} />
        ))}
      </div>
      {dn.cur && view && <DiffView threadId={view} nav={dn.cur} onClose={dn.close} onFile={dn.setFile} />}
    </section>
  );
}
