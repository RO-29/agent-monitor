import { useState } from "react";
import { Link } from "react-router-dom";
import { useApi } from "../api/client";
import { ConfirmInline } from "../components/Confirm";
import { Empty, Load } from "../components/ui";
import { useV3 } from "../live";
import "../styles/monitors.css";

type Kind = "spend" | "stuck" | "errors" | "idle-agent";
interface Result {
  at: number;
  state: "ok" | "firing";
  message: string;
}
interface Row {
  id: string;
  name: string;
  builtin?: boolean;
  kind?: Kind;
  enabled: boolean;
  mutedUntil?: number;
  state: string;
  condition?: string;
  detail?: string;
  link?: string;
  last?: Result;
  history: Result[];
}

const KINDS: Record<Kind, { label: string; fields: [string, string][] }> = {
  spend: { label: "Spend over a limit", fields: [["usd", "Spend above (USD)"], ["windowMin", "Window (minutes)"]] },
  stuck: { label: "Session waiting on you", fields: [["minutes", "Waiting longer than (minutes)"]] },
  errors: { label: "Error spans", fields: [["count", "More than (errors)"], ["windowMin", "Window (minutes)"]] },
  "idle-agent": { label: "Idle driven thread", fields: [["minutes", "No event for (minutes)"]] },
};
const STATE_LABEL: Record<string, string> = { ok: "OK", warn: "Warn", alert: "Alert", firing: "Firing", muted: "Muted", disabled: "Disabled" };
const dot = (s: string) => (s === "warn" ? "d-need" : s === "ok" || s === "muted" || s === "disabled" ? "" : "d-err");
const cls = (s: string) => (s === "firing" ? "alert" : s);

async function call(method: string, url: string, body?: unknown): Promise<string | null> {
  try {
    const r = await fetch(url, { method, cache: "no-store", headers: body ? { "Content-Type": "application/json" } : undefined, body: body ? JSON.stringify(body) : undefined });
    if (r.ok) return null;
    return ((await r.json().catch(() => null)) as { error?: string } | null)?.error || `HTTP ${r.status}`;
  } catch (e) {
    return (e as Error).message;
  }
}

function NewForm({ done }: { done: () => void }) {
  const [kind, setKind] = useState<Kind>("spend");
  const [name, setName] = useState("");
  const [vals, setVals] = useState<Record<string, string>>({});
  const [err, setErr] = useState("");
  const save = async () => {
    const params: Record<string, number> = {};
    for (const [k] of KINDS[kind].fields) params[k] = Number(vals[k]);
    const e = await call("POST", "/api/monitors/user", { name: name.trim(), kind, params, enabled: true });
    if (e) setErr(e);
    else done();
  };
  return (
    <div className="mu-form">
      <label>
        Name
        <input className="inp" value={name} onChange={(e) => setName(e.target.value)} aria-label="Monitor name" />
      </label>
      <label>
        Kind
        <select className="inp" value={kind} onChange={(e) => (setKind(e.target.value as Kind), setVals({}))} aria-label="Monitor kind">
          {(Object.keys(KINDS) as Kind[]).map((k) => (
            <option key={k} value={k}>
              {KINDS[k].label}
            </option>
          ))}
        </select>
      </label>
      {KINDS[kind].fields.map(([k, label]) => (
        <label key={k}>
          {label}
          <input className="inp" type="number" min="0" step="any" value={vals[k] ?? ""} onChange={(e) => setVals({ ...vals, [k]: e.target.value })} aria-label={label} />
        </label>
      ))}
      <button className="btn sm" onClick={save} disabled={!name.trim()}>
        Create
      </button>
      <button className="btn sm ghost" onClick={done}>
        Cancel
      </button>
      {err && <span className="mu-err">{err}</span>}
    </div>
  );
}

export default function Monitors() {
  const st = useV3();
  const res = useApi(() => fetch("/api/monitors/user", { cache: "no-store" }).then((r) => (r.ok ? (r.json() as Promise<{ monitors: Row[] }>) : Promise.reject(new Error(`HTTP ${r.status}`)))), [], { poll: 30_000 });
  const [adding, setAdding] = useState(false);
  const [msg, setMsg] = useState<Record<string, string>>({});
  const act = async (id: string, method: string, path: string, body?: unknown) => {
    const e = await call(method, `/api/monitors/user/${encodeURIComponent(id)}${path}`, body);
    if (e) setMsg((m) => ({ ...m, [id]: e }));
    res.reload();
  };
  const test = async (id: string) => {
    try {
      const r = await fetch(`/api/monitors/user/${encodeURIComponent(id)}/test`, { method: "POST" });
      const j = (await r.json()) as Result & { error?: string };
      setMsg((m) => ({ ...m, [id]: j.error || `${j.state}: ${j.message}` }));
    } catch (e) {
      setMsg((m) => ({ ...m, [id]: (e as Error).message }));
    }
    res.reload();
  };
  const toggle = async (m: Row) => {
    const e = await call("POST", "/api/monitors/user", { id: m.id, name: m.name, kind: m.kind, params: (m as unknown as { params: Record<string, number> }).params, enabled: !m.enabled, mutedUntil: m.mutedUntil });
    if (e) setMsg((x) => ({ ...x, [m.id]: e }));
    res.reload();
  };
  return (
    <div className="view pad">
      <div className="viewhead">
        <div>
          <h2>Monitors</h2>
          <p>Conditions the daemon checks every 30 seconds. A change of state arrives live.</p>
        </div>
        <button className="btn sm" onClick={() => setAdding(true)}>
          New monitor
        </button>
      </div>
      {adding && (
        <NewForm
          done={() => {
            setAdding(false);
            res.reload();
          }}
        />
      )}
      <div className="tblwrap mu-wrap">
        <Load st={res} endpoint="/api/monitors/user" rows={6} isEmpty={(d) => !d.monitors?.length} empty={<Empty title="No monitors yet." body="A monitor checks one condition every 30 seconds. Create one to watch spend, a waiting session, error spans or an idle thread." action={{ label: "New monitor", onClick: () => setAdding(true) }} />}>
          {(d) => (
            <table className="tbl mu-tbl">
              <thead>
                <tr>
                  <th>Monitor</th>
                  <th>Condition</th>
                  <th>State</th>
                  <th>Last result</th>
                  <th>History</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {d.monitors.map((row) => {
                  const live = row.builtin ? st.monitors.get(row.id) : undefined;
                  const m: Row = live ? { ...row, state: live.state, detail: live.detail, link: live.link } : row;
                  const text = msg[m.id] || m.last?.message || m.detail || "";
                  const cond = m.builtin ? m.condition : KINDS[m.kind as Kind]?.label;
                  return (
                    <tr key={m.id}>
                      <td className="mu-name" style={{ fontWeight: 600 }}>
                        {m.name}
                        {m.builtin && <span className="mu-tag">built in</span>}
                      </td>
                      <td className="fg2 mu-cond">{cond}</td>
                      <td className={`mu-state mon-${cls(m.state)}${m.state === "ok" || m.state === "muted" || m.state === "disabled" ? " mu-quiet" : ""}`}>
                        <span className={`dot ${dot(m.state)}`} style={{ marginRight: 6 }} />
                        <b>{STATE_LABEL[m.state] || m.state}</b>
                      </td>
                      <td className="mu-last">
                        {m.link ? (
                          m.link.startsWith("/") ? (
                            <Link to={m.link}>{text || "open"}</Link>
                          ) : (
                            <a href={m.link} target="_blank" rel="noreferrer">
                              {text || "open"}
                            </a>
                          )
                        ) : (
                          <span className="fg2">{text || "No result yet"}</span>
                        )}
                      </td>
                      <td className="mu-hist">
                        {m.history.length === 0 && <span className="fg2">Never fired</span>}
                        <span className="mu-strip" aria-label="Recent results">
                          {m.history.slice(-30).map((h, i) => (
                            <i key={i} className={h.state === "firing" ? "f" : ""} title={`${new Date(h.at).toLocaleTimeString()} ${h.message}`} />
                          ))}
                        </span>
                      </td>
                      <td className="mu-actcell">
                        {!m.builtin && (
                          <span className="mu-acts">
                            <button className="btn sm ghost" onClick={() => test(m.id)}>
                              Test
                            </button>
                            <button className="btn sm ghost" onClick={() => act(m.id, "POST", "/mute", { minutes: 60 })}>
                              Mute 1 h
                            </button>
                            <button className="btn sm ghost" onClick={() => toggle(m)}>
                              {m.enabled ? "Disable" : "Enable"}
                            </button>
                            <ConfirmInline label={`Delete ${m.name}`} onConfirm={() => act(m.id, "DELETE", "")}>
                              Delete
                            </ConfirmInline>
                          </span>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </Load>
      </div>
    </div>
  );
}
