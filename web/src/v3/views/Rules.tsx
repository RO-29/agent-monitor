import { useEffect, useState } from "react";
import { api } from "../../api/client";
import type { Settings } from "../../api/types";
import { showToast } from "../../app/toast";
import { fmtAgo, fmtUsd, projectName } from "../../lib/format";
import { useApi, v3 } from "../api/client";
import type { Approval, ApprovalSettings, Rule, RuleSuggestion } from "../api/types";
import { ConfirmInline } from "../components/Confirm";
import { Glyph } from "../components/NavIcon";
import { AgentBadge, CopyBtn, ErrorState, Load, Loading, Missing } from "../components/ui";
import "../styles/views.css";
import "../styles/rules.css";

const ACTION_PILL: Record<string, string> = { allow: "p-ok", deny: "p-err", hold: "p-need" };
const asList = <T,>(d: unknown, key: string): T[] => (Array.isArray(d) ? (d as T[]) : ((d as Record<string, T[]>)?.[key] || []));

export default function Rules() {
  return (
    <div className="view pad sx">
      <div className="viewhead">
        <div>
          <h1 className="rl-h1">Approval rules</h1>
          <p>How the daemon answers approval requests: rules first, then the waiting settings. Answers land in the audit log with the surface that gave them.</p>
        </div>
        <button className="btn sm rl-jump" onClick={() => document.getElementById("rl-settings")?.scrollIntoView({ behavior: "smooth", block: "start" })}>
          Waiting settings ↓
        </button>
      </div>
      <div className="rl-stack">
        <RulesBox />
        <SettingsBox />
      </div>
      <div className="sp-mt16">
        <HooksBox />
      </div>
      <div className="sp-mt16">
        <AuditBox />
      </div>
    </div>
  );
}

// Calls the user allowed by hand 3 or more times in 30 days, with no deny of the same shape.
function Suggestions({ onAdded }: { onAdded: () => void }) {
  const res = useApi(() => v3.ruleSuggestions(), []);
  const [busy, setBusy] = useState("");
  const list = asList<RuleSuggestion>(res.data, "suggestions");
  if (!list.length) return null;
  const act = async (s: RuleSuggestion, add: boolean) => {
    setBusy(s.key);
    try {
      if (add) {
        await v3.saveRule({ action: "allow", agent: s.agent, tool: s.tool, pattern: s.pattern, cwdPrefix: s.cwdPrefix, note: `suggested: you allowed it ${s.count} times` });
        showToast("Rule added", `${s.tool} matching ${s.pattern} is now allowed.`);
        onAdded();
      } else await v3.dismissSuggestion(s.key);
      res.reload();
    } catch (e) {
      showToast(add ? "Rule not saved" : "Not dismissed", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy("");
    }
  };
  return (
    <div className="sugbox" role="region" aria-label="Suggested rules">
      <div className="xs muted">Suggested: you allowed these by hand, and never denied them</div>
      {list.map((s) => (
        <div key={s.key} className="row sugrow">
          <span className="pill p-ok">allow</span>
          <span className="grow1 trunc" title={s.example}>
            {s.agent && <AgentBadge tool={s.agent} small />} <code>{s.tool}</code> matching <code>{s.pattern}</code>
            {s.cwdPrefix && <span className="muted"> in {projectName(s.cwdPrefix)}</span>}
            <span className="muted">
              {" "}
              · {s.count}× · last {fmtAgo(s.lastAt)}
            </span>
          </span>
          <button className="btn sm" disabled={!!busy} onClick={() => act(s, true)}>
            Add
          </button>
          <button className="btn sm ghost" disabled={!!busy} onClick={() => act(s, false)} aria-label={`Dismiss ${s.pattern}`}>
            Dismiss
          </button>
        </div>
      ))}
    </div>
  );
}

const TOOLS = ["Bash", "Edit", "Write", "Read", "Grep", "Glob", "WebFetch", "Task"];
const EMPTY_DRAFT: Partial<Rule> = { action: "allow" };

function RulesBox() {
  const res = useApi(() => v3.rules(), []);
  const [draft, setDraft] = useState<Partial<Rule>>(EMPTY_DRAFT);
  const [busy, setBusy] = useState(false);
  const rules = asList<Rule>(res.data, "rules");
  const removeRule = async (r: Rule) => {
    try {
      await v3.deleteRule(r.id);
      res.reload();
      const { id: _id, createdAt: _c, hits: _h, ...fields } = r;
      showToast("Rule deleted", undefined, {
        action: "Undo",
        onClick: () =>
          v3
            .saveRule(fields)
            .then(res.reload)
            .catch((e) => showToast("Undo failed", (e as Error).message, { kind: "alert" })),
      });
    } catch (e) {
      showToast("Delete failed", (e as Error).message, { kind: "alert" });
    }
  };
  const save = async () => {
    setBusy(true);
    try {
      await v3.saveRule({ ...draft, agent: draft.agent || undefined });
      setDraft(EMPTY_DRAFT);
      res.reload();
    } catch (e) {
      showToast("Rule not saved", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="ibox">
      <h3>Rules</h3>
      {res.missing ? (
        <Missing endpoint="/api/approvals/rules" />
      ) : res.error && !res.data ? (
        <ErrorState error={res.error} onRetry={res.reload} />
      ) : !res.data ? (
        <Loading />
      ) : (
        <>
          <Suggestions onAdded={res.reload} />
          <div className="sm rl-list">
            {rules.length === 0 && <div className="muted">No rules. Every request waits for a person.</div>}
            {rules.map((r) => (
              <div key={r.id} className="rl-rule">
                <span className={`pill ${ACTION_PILL[r.action]}`}>{r.action}</span>
                <span className="rl-txt">
                  {r.agent && <AgentBadge tool={r.agent} small />} <code>{r.tool || "any tool"}</code>
                  {r.pattern && (
                    <>
                      {" "}
                      matching <code>{r.pattern}</code>
                    </>
                  )}
                  {r.cwdPrefix && <span className="muted"> in {r.cwdPrefix}</span>}
                  {r.note && <span className="muted"> · {r.note}</span>}
                </span>
                <span className="xs muted tab-num rl-hits">{r.hits} hits</span>
                <ConfirmInline label="Delete rule" onConfirm={() => removeRule(r)}>
                  <Glyph name="trash" />
                </ConfirmInline>
              </div>
            ))}
          </div>
          <h4 className="rl-sub">Add a rule</h4>
          <div className="rl-form">
            <label>
              Action
              <select className="inp" value={draft.action} onChange={(e) => setDraft({ ...draft, action: e.target.value as Rule["action"] })}>
                <option value="allow">Allow</option>
                <option value="deny">Deny</option>
                <option value="hold">Hold for me</option>
              </select>
            </label>
            <label>
              Agent
              <select className="inp" value={draft.agent || ""} onChange={(e) => setDraft({ ...draft, agent: (e.target.value || undefined) as Rule["agent"] })}>
                <option value="">Any agent</option>
                <option value="claude">Claude</option>
                <option value="codex">Codex</option>
              </select>
            </label>
            <label>
              Tool
              <input className="inp" list="rl-tools" value={draft.tool || ""} onChange={(e) => setDraft({ ...draft, tool: e.target.value })} placeholder="Any tool, or Bash, Edit, mcp__x__y" />
              <datalist id="rl-tools">
                {TOOLS.map((n) => (
                  <option key={n} value={n} />
                ))}
              </datalist>
            </label>
            <label>
              Command or path pattern
              <input className="inp" value={draft.pattern || ""} onChange={(e) => setDraft({ ...draft, pattern: e.target.value })} placeholder="git diff*" />
            </label>
            <label>
              Only in this folder
              <input className="inp" value={draft.cwdPrefix || ""} onChange={(e) => setDraft({ ...draft, cwdPrefix: e.target.value })} placeholder="/Users/me/repo" />
            </label>
            <label>
              Note
              <input className="inp" value={draft.note || ""} onChange={(e) => setDraft({ ...draft, note: e.target.value })} placeholder="Why this rule exists" />
            </label>
            <div className="rl-formfoot">
              <button className="btn pri" disabled={busy || !(draft.tool || draft.pattern)} onClick={save}>
                Add rule
              </button>
              <span className="xs muted">Enter a tool or a pattern. Deny rules match first, then allow, then hold.</span>
            </div>
          </div>
        </>
      )}
    </div>
  );
}

const norm = (s: ApprovalSettings) => JSON.stringify([s.holdSeconds, s.questionHoldSeconds, s.approvalsMode ?? "hold", s.bioMinRisk ?? "medium", s.bioTrustMin ?? 10, s.cursorHoldMin ?? 30, !!s.skipWhenFocused]);

function SettingsBox() {
  const res = useApi(() => v3.approvalSettings(), []);
  const enrich = useApi<Settings>(() => api.settings(), []);
  const [s, setS] = useState<ApprovalSettings | null>(null);
  const [saved, setSaved] = useState(false);
  useEffect(() => {
    if (res.data) setS(res.data);
  }, [res.data]);
  const edit = (patch: Partial<ApprovalSettings>) => {
    setSaved(false);
    setS((cur) => (cur ? { ...cur, ...patch } : cur));
  };
  const dirty = !!s && !!res.data && norm(s) !== norm(res.data);
  const save = () =>
    s &&
    v3
      .saveApprovalSettings(s)
      .then((r) => {
        res.setData(r && typeof r.holdSeconds === "number" ? r : s);
        setSaved(true);
      })
      .catch((e) => showToast("Not saved", (e as Error).message, { kind: "alert" }));
  const num = (v: string) => Math.max(0, Number(v) || 0);
  return (
    <>
      <div className="ibox" id="rl-settings">
        <h3>Waiting settings</h3>
        {res.missing ? (
          <Missing endpoint="/api/approvals/settings" />
        ) : res.error && !s ? (
          <ErrorState error={res.error} onRetry={res.reload} />
        ) : !s ? (
          <Loading rows={3} />
        ) : (
          <div className="rl-set">
            <label className="rl-field">
              Wait for you before the agent asks in its own terminal (seconds)
              <input className="inp" type="number" min={0} value={s.holdSeconds} onChange={(e) => edit({ holdSeconds: num(e.target.value) })} />
              <span className="xs muted">A permission request waits this long for your answer here. After that the agent shows its own prompt.</span>
            </label>
            <label className="rl-field">
              Wait for your answer to a question or plan (seconds)
              <input className="inp" type="number" min={0} value={s.questionHoldSeconds} onChange={(e) => edit({ questionHoldSeconds: num(e.target.value) })} />
              <span className="xs muted">The same wait, for questions and plans the agent shows you.</span>
            </label>
            <label className="rl-field">
              Approvals for sessions that have a terminal
              <select className="inp" value={s.approvalsMode ?? "hold"} onChange={(e) => edit({ approvalsMode: e.target.value as "both" | "hold" })}>
                <option value="hold">Answer here first. The terminal prompt shows when I look at the terminal.</option>
                <option value="both">Show in the terminal and here at once. An answer here is typed into the terminal.</option>
              </select>
              <span className="xs muted">Answer here first lets agent-monitor reply to the agent directly. The other option always shows the agent's own prompt.</span>
            </label>
            <label className="rl-field">
              Ask for Face ID or a passkey on
              <select className="inp" value={s.bioMinRisk ?? "medium"} onChange={(e) => edit({ bioMinRisk: e.target.value as "low" | "medium" | "high" })}>
                <option value="low">Every approval</option>
                <option value="medium">Medium and high risk approvals</option>
                <option value="high">High risk approvals only</option>
              </select>
              <span className="xs muted">Applies to devices with Face ID or a passkey. A deny never needs a check.</span>
            </label>
            <div className="rl-field">
              <span className="rl-sentence">
                After one Face ID check, trust that session for
                <input className="inp rl-num" aria-label="Minutes to trust a session after one check" type="number" min={0} max={120} value={s.bioTrustMin ?? 10} onChange={(e) => edit({ bioTrustMin: Math.min(120, num(e.target.value)) })} />
                minutes
              </span>
              <span className="xs muted">Set 0 to check every time. A high risk approval always needs a new check.</span>
            </div>
            <div className="rl-field">
              <span className="rl-sentence">
                Cursor: after a turn, wait
                <input className="inp rl-num" aria-label="Minutes Cursor waits for a message" type="number" min={0} max={55} value={s.cursorHoldMin ?? 30} onChange={(e) => edit({ cursorHoldMin: Math.min(55, num(e.target.value)) })} />
                minutes for a message while you are away from the Mac
              </span>
              <span className="xs muted">Set 0 to turn this off.</span>
            </div>
            <label className="rl-check">
              <input type="checkbox" checked={s.skipWhenFocused} onChange={(e) => edit({ skipWhenFocused: e.target.checked })} />
              <span>
                Do not wait when I am at the agent's terminal
                <span className="xs muted rl-blk">When the agent's tmux pane has focus, the agent shows its own prompt at once.</span>
              </span>
            </label>
            <div className="rl-formfoot">
              <button className="btn pri" disabled={!dirty} onClick={save}>
                Save settings
              </button>
              <span className="xs muted" role="status">
                {saved && !dirty ? "Saved" : dirty ? "Unsaved changes" : ""}
              </span>
            </div>
          </div>
        )}
      </div>
      <div className="ibox">
        <h3>Ask in search</h3>
        <Load st={enrich} endpoint="/api/settings" rows={2}>
          {(e) => (
            <div className="sm fg2">
              Model calls are {e.enrichEnabled ? <b className="ok-t">on</b> : <b>off</b>} ({e.enrichModel}). Spent today {fmtUsd(e.spentTodayUsd)} of the {fmtUsd(e.dailyCapUsd)} daily cap.
              <div className="sp-mt8">
                <button
                  className="btn sm"
                  onClick={() =>
                    api
                      .saveSettings({ enrichEnabled: !e.enrichEnabled })
                      .then((n) => enrich.setData(n))
                      .catch((x) => showToast("Not saved", (x as Error).message, { kind: "alert" }))
                  }
                >
                  {e.enrichEnabled ? "Turn model calls off" : "Turn model calls on"}
                </button>
              </div>
            </div>
          )}
        </Load>
      </div>
    </>
  );
}

function HooksBox() {
  const snip = useApi(() => v3.hooksSnippet(), []);
  const health = useApi(() => v3.health(), [], { poll: 30_000 });
  const state = (on: boolean | undefined) =>
    health.data ? (on ? <span className="pill p-ok">detected in your config</span> : <span className="pill p-need">not detected</span>) : <span className="pill p-mute">install state unknown</span>;
  const claude = snip.data ? JSON.stringify({ hooks: snip.data.claude }, null, 2) : "";
  const codex = snip.data ? (typeof snip.data.codex === "string" ? snip.data.codex : JSON.stringify(snip.data.codex, null, 2)) : "";
  return (
    <div className="ibox">
      <h3>Agent hooks</h3>
      <p className="sm fg2 sp-m0b10">
        Hooks make each agent ask this daemon before it shows its own prompt. The daemon writes no config file. Copy each snippet into place yourself.
        {health.missing && " The hook check (/api/v3/health) is not available on this daemon, so this page cannot tell whether the hooks are installed."}
      </p>
      {snip.missing ? (
        <Missing endpoint="/api/approvals/hooks-snippet" />
      ) : snip.error && !snip.data ? (
        <ErrorState error={snip.error} onRetry={snip.reload} />
      ) : !snip.data ? (
        <Loading rows={4} />
      ) : (
        <div className="grid2">
          <div>
            <div className="row sp-mb6">
              <AgentBadge tool="claude" />
              <b>Claude Code</b>
              {state(health.data?.hooks.claudeHttp)}
            </div>
            <ol className="sm fg2 sp-ol">
              <li>
                Open <code>~/.claude/settings.json</code>.
              </li>
              <li>
                Merge the <code>hooks</code> object below into it. Keep the hooks you already have.
              </li>
              <li>Start a new Claude Code session. Running sessions keep their old hooks.</li>
            </ol>
            <div className="snip-code">
              <pre>{claude}</pre>
              <CopyBtn text={claude} />
            </div>
          </div>
          <div>
            <div className="row sp-mb6">
              <AgentBadge tool="codex" />
              <b>Codex CLI</b>
              {state(health.data?.hooks.codex)}
            </div>
            <ol className="sm fg2 sp-ol">
              <li>
                Write the content below to <code>~/.codex/hooks.json</code> (merge it if the file exists).
              </li>
              <li>
                In Codex, run <code>/hooks</code> once and trust the hook.
              </li>
              <li>Codex accepts allow or deny only, so "Always" for Codex is a daemon rule.</li>
            </ol>
            <div className="snip-code">
              <pre>{codex}</pre>
              <CopyBtn text={codex} />
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

const proofLabel: Record<string, string> = { faceid: "Face ID", passkey: "Passkey", trusted: "Trusted" };

// ProofPill shows how a decision was signed; a click checks the stored signature again on the daemon.
function ProofPill({ id, kind }: { id: string; kind: string }) {
  const [res, setRes] = useState<{ ok: boolean; detail?: string } | null>(null);
  const check = async () => {
    try {
      setRes(await v3.proof(id));
    } catch (e) {
      setRes({ ok: false, detail: (e as Error).message });
    }
  };
  const cls = res ? (res.ok ? "p-ok" : "p-err") : "p-mute";
  return (
    <button className={`pill sp-pillbtn ${cls}`} onClick={check} title={res?.detail || "Check the signature again"}>
      {proofLabel[kind] || kind}
      {res ? (res.ok ? " ✓" : " ✗") : ""}
    </button>
  );
}

function AuditBox() {
  const res = useApi(() => v3.audit({ limit: 50 }), [], { poll: 60_000 });
  const rows = Array.isArray(res.data) ? res.data : asList<Approval>(res.data, "approvals").length ? asList<Approval>(res.data, "approvals") : asList<Approval>(res.data, "audit");
  return (
    <div className="tblwrap">
      <div className="sp-auditpad">
        <b className="sm">Audit log</b> <span className="xs muted">· last 50 decisions</span>
      </div>
      <Load st={res} endpoint="/api/approvals/audit" rows={4} isEmpty={() => rows.length === 0} empty={<div className="state"><b>No decisions recorded yet</b></div>}>
        {() => (
          <table className="tbl">
            <thead>
              <tr>
                <th>When</th>
                <th>Agent</th>
                <th>Request</th>
                <th>Result</th>
                <th>By</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((a) => (
                <tr key={a.id}>
                  <td className="n muted">{fmtAgo(a.decidedAt || a.createdAt)}</td>
                  <td>
                    <span className="row">
                      <AgentBadge tool={a.agent} small /> {projectName(a.cwd)}
                    </span>
                  </td>
                  <td className="sp-maxw480">
                    <code className="trunc sp-block">
                      {a.toolName} · {a.summary}
                    </code>
                    {a.message && <div className="xs muted trunc">“{a.message}”</div>}
                  </td>
                  <td>
                    <span className={`pill ${a.state.includes("allow") ? "p-ok" : a.state.includes("den") ? "p-err" : "p-mute"}`}>{a.state}</span>
                  </td>
                  <td className="muted">
                    {a.deviceName ? `${a.decidedBy || "web"} · ${a.deviceName}` : a.decidedBy || "·"}
                    {a.proof && <ProofPill id={a.id} kind={a.proof.kind} />}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Load>
    </div>
  );
}
