// Settings → Agents: which agent config files agent-monitor edits, and session restore settings.
import { useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import { fmtAgo } from "../../../lib/format";
import { req } from "../../api/orch";
import { useResumeJob } from "../../api/resume";
import { DEFAULT_RESUME, settingsApi, type ResumeSettings } from "../../api/settings";
import { SettingsTabs, Switch } from "./Tabs";
import "../../styles/settings.css";
import "../../styles/p6.css";

interface WireResult {
  agent: string;
  kind: string;
  file: string;
  action: string;
  entries?: string[];
  detail?: string;
  restartNeeded?: boolean;
  unverified?: boolean;
}
interface WireState {
  results: WireResult[];
  pending: { kind: string; items: WireResult[] }[];
  autoWire: Record<string, string>;
  active: boolean;
  why: string;
  installDir: string;
  legacyBackups: string[];
}

const KIND: Record<string, string> = { mcp: "MCP server entries", hook: "Hook entries", extension: "Extension files", statusline: "Status line collector" };
const NOUN: Record<string, [string, string]> = { mcp: ["MCP entry", "MCP entries"], hook: ["hook", "hooks"], extension: ["extension file", "extension files"], statusline: ["status line", "status lines"] };
const countOf = (items: WireResult[]) => items.reduce((n, it) => n + (it.entries?.length || 1), 0);

function PendingCard({ p, busy, onAnswer }: { p: { kind: string; items: WireResult[] }; busy: boolean; onAnswer: (kind: string, value: string) => void }) {
  const [open, setOpen] = useState(false);
  const n = countOf(p.items);
  const [one, many] = NOUN[p.kind] || [p.kind, p.kind];
  return (
    <div className="ibox">
      <h3>Approve: {KIND[p.kind] ?? p.kind}</h3>
      <p className="sx-p">
        agent-monitor will edit these files. It saves a backup first, and <code>agent-monitor unwire</code> removes only what it added.
      </p>
      <p className="sx-p">
        <b>
          {n} {n === 1 ? one : many} to add
        </b>{" "}
        in {p.items.length} {p.items.length === 1 ? "file" : "files"}.{" "}
        <button className="btn sm ghost" aria-expanded={open} onClick={() => setOpen(!open)}>
          {open ? "Hide details" : "Show details"}
        </button>
      </p>
      {open && (
        <ul>
          {p.items.map((it) => (
            <li key={it.agent + it.file}>
              <b>{it.agent}</b> <code>{it.file}</code>
              {it.entries?.length ? `: ${it.entries.join(", ")}` : ""}
              {it.unverified ? " (format taken from the agent's docs, not tested)" : ""}
            </li>
          ))}
        </ul>
      )}
      <div className="sx-row">
        <button className="btn pri" disabled={busy} onClick={() => onAnswer(p.kind, "on")}>
          Allow
        </button>
        <button className="btn" disabled={busy} onClick={() => onAnswer(p.kind, "off")} title="agent-monitor will not edit this kind of file">
          Don't ask again
        </button>
      </div>
    </div>
  );
}

function SessionRestoreCard() {
  const nav = useNavigate();
  const { lastBootRun } = useResumeJob();
  const [cfg, setCfg] = useState<ResumeSettings>(DEFAULT_RESUME);
  const [maxStr, setMaxStr] = useState(String(DEFAULT_RESUME.maxSessions));
  const [delayStr, setDelayStr] = useState(String(DEFAULT_RESUME.delaySec));
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const [err, setErr] = useState("");

  useEffect(() => {
    settingsApi()
      .get()
      .then((r) => {
        setCfg(r.resume);
        setMaxStr(String(r.resume.maxSessions));
        setDelayStr(String(r.resume.delaySec));
      })
      .catch(() => {});
  }, []);

  const persist = async (patch: Partial<ResumeSettings>) => {
    const prev = cfg;
    const next = { ...cfg, ...patch };
    setCfg(next);
    setSaving(true);
    setSaved(false);
    setErr("");
    try {
      const r = await settingsApi().saveResume(patch);
      setCfg(r.resume);
      setMaxStr(String(r.resume.maxSessions));
      setDelayStr(String(r.resume.delaySec));
      setSaved(true);
      window.setTimeout(() => setSaved(false), 1600);
    } catch (e) {
      setCfg(prev);
      setErr((e as Error).message);
    } finally {
      setSaving(false);
    }
  };

  const saveLimits = () => {
    const maxN = Math.round(Number(maxStr));
    const delayN = Math.round(Number(delayStr));
    if (!Number.isFinite(maxN) || maxN < 1 || maxN > 50) {
      setErr("Max sessions must be between 1 and 50.");
      return;
    }
    if (!Number.isFinite(delayN) || delayN < 0 || delayN > 120) {
      setErr("Startup delay must be between 0 and 120 seconds.");
      return;
    }
    void persist({ maxSessions: maxN, delaySec: delayN });
  };

  return (
    <div className="ibox">
      <h3>
        Session restore
        {saved && <span className="sx-saved">Saved</span>}
      </h3>
      <p className="sx-p">
        Save open terminal CLI sessions (Claude Code, Codex CLI, Cursor CLI, OpenCode, Pi) and restore them in tmux panes after a Mac restart. Desktop apps are excluded.
      </p>
      <Switch
        on={cfg.autoResumeOnReboot}
        disabled={saving}
        label="Auto-resume open sessions on Mac restart"
        hint="Runs once per Mac boot. Normal daemon restarts do not trigger it."
        onChange={(v) => void persist({ autoResumeOnReboot: v })}
      />
      <div className="hg-res-set">
        <label className="sx-fl">
          <span>Max sessions per batch</span>
          <input
            className="hg-res-num"
            type="number"
            min={1}
            max={50}
            value={maxStr}
            onChange={(e) => setMaxStr(e.target.value)}
            onBlur={saveLimits}
          />
        </label>
        <label className="sx-fl">
          <span>Startup delay (seconds)</span>
          <input
            className="hg-res-num"
            type="number"
            min={0}
            max={120}
            value={delayStr}
            onChange={(e) => setDelayStr(e.target.value)}
            onBlur={saveLimits}
          />
        </label>
      </div>
      {lastBootRun && (
        <p className="sx-note">
          Last boot restore ({fmtAgo(lastBootRun.finishedAt || lastBootRun.startedAt)}): {lastBootRun.started} started, {lastBootRun.skipped} skipped, {lastBootRun.failed} failed.
        </p>
      )}
      {err && (
        <p className="sx-note err-t" role="alert">
          {err}
        </p>
      )}
      <div className="sx-row" style={{ marginTop: 10 }}>
        <button type="button" className="btn pri" disabled={saving} onClick={saveLimits}>
          Save limits
        </button>
        <button type="button" className="btn" onClick={() => nav("/now?resumeAll=1")}>
          Resume all now
        </button>
      </div>
    </div>
  );
}

export default function Wiring() {
  const [st, setSt] = useState<WireState | null>(null);
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState("");
  const load = () =>
    req<WireState>("GET", "/api/agents/wiring")
      .then((s) => (setSt(s), setErr("")))
      .catch((e) => setErr(e instanceof Error ? e.message : String(e)));
  useEffect(() => {
    load();
    const t = window.setInterval(() => document.hidden || load(), 15000);
    const vis = () => document.hidden || load();
    document.addEventListener("visibilitychange", vis);
    return () => (window.clearInterval(t), document.removeEventListener("visibilitychange", vis));
  }, []);

  const answer = async (kind: string, value: string) => {
    setBusy(kind);
    try {
      await req("POST", "/api/agents/wiring/confirm", { kind, value });
      window.setTimeout(load, 1500);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy("");
    }
  };

  const pendingN = (st?.pending || []).reduce((n, p) => n + countOf(p.items), 0);
  return (
    <div className="view pad sx">
      <SettingsTabs />
      <div className="viewhead">
        <div>
          <h2>Agents</h2>
          <p>agent-monitor adds its MCP server and hook entries to your agent config files. It asks once for each kind of edit. It never changes permission settings.</p>
        </div>
      </div>
      <div className="sx-col">
        <SessionRestoreCard />
        {err && <p className="err-t">{err}</p>}
        {st && !st.active && <p className="sx-p">Wiring is paused: {st.why}.</p>}
        {pendingN > 0 && <div className="sx-banner" role="status">{pendingN} {pendingN === 1 ? "change needs" : "changes need"} your OK</div>}
        {(st?.pending || []).map((p) => (
          <PendingCard key={p.kind} p={p} busy={busy === p.kind} onAnswer={answer} />
        ))}
        <div className="ibox">
          <h3>Wiring status</h3>
          {st && (st.results || []).length === 0 && <p className="sx-p">No run yet.</p>}
          <table className="tbl">
            <thead>
              <tr>
                <th>Agent</th>
                <th>Kind</th>
                <th>File</th>
                <th>Result</th>
              </tr>
            </thead>
            <tbody>
              {(st?.results || []).map((r) => (
                <tr key={r.agent + r.kind + r.file}>
                  <td>{r.agent}</td>
                  <td>{r.kind}</td>
                  <td>
                    <code>{r.file}</code>
                  </td>
                  <td>
                    {r.action}
                    {r.restartNeeded ? " (restart the agent)" : ""}
                    {r.detail && r.action.startsWith("manual") ? <pre className="sx-p">{r.detail}</pre> : null}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        {st && (st.legacyBackups || []).length > 0 && (
          <div className="ibox">
            <h3>Old backup files</h3>
            <p className="sx-p">Older installers left these. agent-monitor does not delete them.</p>
            <ul>
              {st.legacyBackups.map((f) => (
                <li key={f}>
                  <code>{f}</code>
                </li>
              ))}
            </ul>
          </div>
        )}
      </div>
    </div>
  );
}
