// Settings → Limits: spend per driven thread and per day, and token rates for agents that report no cost (Codex).
import { useEffect, useState } from "react";
import { isMissing, useApi, v3, type Budget } from "../../api/client";
import type { OSpendStatus } from "../../api/orch";
import { DEFAULT_SPEND, settingsApi, type CodexRate, type SpendSettings } from "../../api/settings";
import { usd } from "../../components/Spend";
import { UsagePanel } from "../../components/Usage";
import { NearLimitWarning, SpendTodayBox } from "../../components/SpendBits";
import { ConfirmInline } from "../../components/Confirm";
import { ErrorState, Loading } from "../../components/ui";
import { Glyph } from "../../components/NavIcon";
import { SettingsTabs } from "./Tabs";
import "../../styles/settings.css";
import "../../styles/p6.css";
import "../../styles/newthread.css";
import "../../styles/settingsform.css";

const num = (v: string) => Math.max(0, Number(v.replace(/[^0-9.]/g, "")) || 0);
const notNumber = (v: string) => v.trim() !== "" && !/^\d*\.?\d*$/.test(v.trim());

function UsdInput({ id, value, onChange, bad, label }: { id: string; value: string; onChange: (v: string) => void; bad?: boolean; label?: string }) {
  return (
    <span className="sf-usd">
      <span aria-hidden>$</span>
      <input id={id} className={`sf-inp sf-l mono${bad ? " bad" : ""}`} inputMode="decimal" value={value} placeholder="0" aria-label={label} aria-invalid={bad || undefined} onChange={(e) => onChange(e.target.value)} />
    </span>
  );
}

function Meter({ label, spent, limit, warnAt = 0.8, note }: { label: string; spent: number; limit: number; warnAt?: number; note?: string }) {
  const f = limit > 0 ? spent / limit : 0;
  const lvl = limit <= 0 ? "" : f >= 1 ? "over" : f >= warnAt ? "warn" : "";
  const state = limit <= 0 ? "No limit set" : f >= 1 ? "Over the limit" : f >= warnAt ? "Near the limit" : "On track";
  return (
    <div className={`uv-m ${lvl}`}>
      <div className="uv-m-h">
        <span>{state}</span>
        <span className="uv-n">{limit > 0 ? `${usd(spent)} of ${usd(limit)}` : usd(spent)}</span>
      </div>
      <div className="uv-bar" role="progressbar" aria-label={`${label} spend`} aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(Math.min(1, f) * 100)}>
        <i style={{ width: `${Math.min(1, f) * 100}%` }} />
      </div>
      <div className="uv-m-s">{note || (limit > 0 ? `${Math.round(f * 100)}% used` : "")}</div>
    </div>
  );
}

const BY_LABEL = { all: "All spend", project: "One project", agent: "One agent", machine: "One machine" } as const;
const BY_FIELD = { project: "Project path", agent: "Agent name", machine: "Machine name" } as const;
const BY_HOLD = { project: "/Users/me/repo", agent: "claude", machine: "host name" } as const;
const PERIOD = { day: "day", week: "week", month: "month" } as const;

function Budgets() {
  const api = useApi(() => v3.budgetStatus(), [], { poll: 30000, keep: true });
  const [open, setOpen] = useState(false);
  const [tried, setTried] = useState(false);
  const [scope, setScope] = useState<Budget["scope"]>("day");
  const [by, setBy] = useState<Budget["by"]>("all");
  const [match, setMatch] = useState("");
  const [limit, setLimit] = useState("");
  const [alertAt, setAlertAt] = useState("80");
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);
  const limitErr = notNumber(limit) ? "Use digits only, for example 25." : tried && !num(limit) ? "Enter a limit above $0." : "";
  const alertErr = notNumber(alertAt) || num(alertAt) > 100 ? "Use a number from 1 to 100." : "";
  const matchErr = by !== "all" && tried && !match.trim() ? `Enter the ${BY_FIELD[by].toLowerCase()}.` : "";
  const close = () => {
    setOpen(false);
    setTried(false);
    setErr("");
    setMatch("");
    setLimit("");
    setBy("all");
  };
  const add = async () => {
    setTried(true);
    setErr("");
    if (!num(limit) || notNumber(limit) || alertErr || (by !== "all" && !match.trim())) return;
    setBusy(true);
    try {
      await v3.saveBudget({ scope, by, match, limitUSD: num(limit), alertAt: (num(alertAt) || 80) / 100 });
      close();
      api.reload();
    } catch (e) {
      setErr((e as Error).message);
    }
    setBusy(false);
  };
  const del = (id: string) =>
    v3
      .deleteBudget(id)
      .then(api.reload)
      .catch((e) => setErr((e as Error).message));
  const rows = api.data?.budgets ?? [];
  const empty = rows.length === 0 && !api.loading && !api.missing;
  return (
    <section className="sf" id="lm-budgets" aria-labelledby="lm-budgets-h">
      <div className="sf-hd">
        <div className="sf-hd-t">
          <h3 className="sf-title" id="lm-budgets-h">Budgets</h3>
          <p className="sf-sub">A budget watches spend over a day, a week (from Monday) or a month. You get one alert at the level you pick and one at 100%, once per period.</p>
        </div>
        {!open && rows.length > 0 && (
          <button className="btn pri" onClick={() => setOpen(true)}>
            Add budget
          </button>
        )}
      </div>
      {api.missing && <div className="sf-warn">This daemon has no budgets yet. Update agent-monitor to use them.</div>}
      {open && (
        <div className="sf-card" role="group" aria-label="New budget">
          <div className="sf-row">
            <div className="sf-lbl">
              <label htmlFor="bdg-scope">Period</label>
              <span className="sf-hint">How long one count runs before it starts again.</span>
            </div>
            <div className="sf-ctl">
              <select id="bdg-scope" className="inp nt-sel sf-narrow" value={scope} onChange={(e) => setScope(e.target.value as Budget["scope"])}>
                {Object.entries(PERIOD).map(([k, l]) => (
                  <option key={k} value={k}>
                    Per {l}
                  </option>
                ))}
              </select>
            </div>
          </div>
          <div className="sf-row">
            <div className="sf-lbl">
              <label htmlFor="bdg-by">What to count</label>
              <span className="sf-hint">All driven spend, or only one project, agent or machine.</span>
            </div>
            <div className="sf-ctl">
              <select id="bdg-by" className="inp nt-sel sf-narrow" value={by} onChange={(e) => setBy(e.target.value as Budget["by"])}>
                {Object.entries(BY_LABEL).map(([k, l]) => (
                  <option key={k} value={k}>
                    {l}
                  </option>
                ))}
              </select>
              {by !== "all" && (
                <>
                  <input id="bdg-match" className={`sf-inp mono${matchErr ? " bad" : ""}`} value={match} placeholder={BY_HOLD[by]} aria-label={BY_FIELD[by]} aria-invalid={!!matchErr || undefined} onChange={(e) => setMatch(e.target.value)} />
                  {matchErr && <p className="sf-err" role="alert">{matchErr}</p>}
                </>
              )}
            </div>
          </div>
          <div className="sf-row">
            <div className="sf-lbl">
              <label htmlFor="bdg-limit">Limit</label>
              <span className="sf-hint">The spend that fills the bar.</span>
            </div>
            <div className="sf-ctl">
              <UsdInput id="bdg-limit" value={limit} onChange={setLimit} bad={!!limitErr} />
              {limitErr && <p className="sf-err" role="alert">{limitErr}</p>}
            </div>
          </div>
          <div className="sf-row">
            <div className="sf-lbl">
              <label htmlFor="bdg-alert">Alert at</label>
              <span className="sf-hint">Leave empty for 80%.</span>
            </div>
            <div className="sf-ctl">
              <span className="sf-pct">
                <input id="bdg-alert" className={`sf-inp sf-r mono${alertErr ? " bad" : ""}`} inputMode="numeric" value={alertAt} aria-invalid={!!alertErr || undefined} onChange={(e) => setAlertAt(e.target.value)} />
                <span aria-hidden>%</span>
              </span>
              {alertErr && <p className="sf-err" role="alert">{alertErr}</p>}
            </div>
          </div>
          <div className="sf-foot">
            {err && <span className="sf-err sf-lead" role="alert">{err}</span>}
            <button className="btn ghost" onClick={close}>
              Cancel
            </button>
            <button className="btn pri" disabled={busy} onClick={add}>
              {busy ? "Adding…" : "Add budget"}
            </button>
          </div>
        </div>
      )}
      {rows.length > 0 && (
        <div className="sf-card">
          {rows.map((b) => (
            <div key={b.id} className="lm-bl">
              <div className="lm-bl-id">
                <b title={b.by === "all" ? undefined : b.match}>{b.by === "all" ? "All spend" : b.match}</b>
                <span>{`Per ${b.scope}${b.by === "all" ? "" : `, ${BY_LABEL[b.by].replace("One ", "")}`} · alert at ${Math.round(b.alertAt * 100)}%`}</span>
              </div>
              <div className="lm-bl-m">
                <Meter label={b.by === "all" ? "All spend" : b.match || "Budget"} spent={b.spent} limit={b.limit} warnAt={b.alertAt} />
              </div>
              <ConfirmInline label={`Delete budget ${b.match || "all spend"}`} className="btn ghost sm lm-del" onConfirm={() => del(b.id)}>
                <Glyph name="trash" />
              </ConfirmInline>
            </div>
          ))}
        </div>
      )}
      {empty && !open && (
        <div className="sf-card">
          <div className="sf-empty">
            <p>
              <b>No budgets yet</b>
              A budget sets how much driven threads may spend in a day, a week or a month, for all spend or for one project, agent or machine. It alerts you before the money runs out.
            </p>
            <button className="btn pri" onClick={() => setOpen(true)}>
              Add budget
            </button>
          </div>
        </div>
      )}
      {!open && err && (
        <p className="sf-err" role="alert">
          {err}
        </p>
      )}
    </section>
  );
}

export default function Limits() {
  const [cfg, setCfg] = useState<SpendSettings | null>(null);
  const [known, setKnown] = useState(true);
  const [thread, setThread] = useState("");
  const [day, setDay] = useState("");
  const [rates, setRates] = useState<[string, CodexRate][]>([]);
  const [status, setStatus] = useState<OSpendStatus | null>(null);
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState(false);
  const fill = (sp: SpendSettings) => {
    setCfg(sp);
    setThread(sp.perThreadUsd ? String(sp.perThreadUsd) : "");
    setDay(sp.perDayUsd ? String(sp.perDayUsd) : "");
    setRates(Object.entries(sp.codexRates));
  };
  const load = () => {
    settingsApi()
      .get()
      .then((r) => {
        fill(r.spend);
        setKnown(r.known.spend);
        setErr("");
      })
      .catch((e) => (isMissing(e) ? (fill(DEFAULT_SPEND), setKnown(false)) : setErr((e as Error).message)));
    settingsApi()
      .spend()
      .then(setStatus)
      .catch(() => setStatus(null));
  };
  useEffect(load, []);
  const next: SpendSettings = { perThreadUsd: num(thread), perDayUsd: num(day), codexRates: Object.fromEntries(rates.filter(([m]) => m.trim()).map(([m, r]) => [m.trim(), r])) };
  const dirty = !!cfg && JSON.stringify(next) !== JSON.stringify(cfg);
  const save = async () => {
    setBusy(true);
    setErr("");
    try {
      const r = await settingsApi().saveSpend(next);
      fill(r.spend);
      setSaved(true);
      window.setTimeout(() => setSaved(false), 1800);
      settingsApi().spend().then(setStatus).catch(() => undefined);
    } catch (e) {
      setErr((e as Error).message);
    }
    setBusy(false);
  };
  const setRate = (i: number, patch: Partial<{ m: string; in: number; out: number }>) =>
    setRates(rates.map(([m, r], j) => (j === i ? [patch.m ?? m, { in: patch.in ?? r.in, out: patch.out ?? r.out }] : [m, r])));
  const dayNow = status?.day;
  const capBad = notNumber(thread) || notNumber(day);
  const order = num(thread) > 0 && num(day) > 0 && num(thread) > num(day);
  return (
    <div className="view pad sx">
      <SettingsTabs />
      <div className="viewhead">
        <div>
          <h2>Limits</h2>
          <p>Set spend caps and budgets for driven threads, then see plan usage for each agent below.</p>
        </div>
      </div>
      <div className="sx-col usx">
        <NearLimitWarning />
        <SpendTodayBox />
      </div>
      <section className="sf" id="lm-caps" aria-labelledby="lm-caps-h">
        <div className="sf-hd">
          <div className="sf-hd-t">
            <h3 className="sf-title" id="lm-caps-h">Spend caps</h3>
            <p className="sf-sub">At 80% you get a notification. At 100% agent-monitor stops the running turns in that scope and refuses new ones until you raise the cap or allow one more turn.</p>
          </div>
        </div>
        {err && !cfg ? (
          <ErrorState error={err} onRetry={load} />
        ) : !cfg ? (
          <Loading rows={4} />
        ) : (
          <>
            {!known && <div className="sf-warn">This daemon does not enforce spend limits yet. The values save, but nothing stops a thread until agent-monitor is updated.</div>}
            <div className="sf-card">
              {dayNow && (
                <div className="sf-row">
                  <div className="sf-lbl">
                    <b>Today</b>
                    <span className="sf-hint">All driven threads, since local midnight.</span>
                  </div>
                  <Meter label="All driven threads" spent={dayNow.spent} limit={num(day)} note={num(day) && dayNow.spent >= num(day) ? "New turns wait until tomorrow, a higher cap, or Allow once more on a thread." : undefined} />
                </div>
              )}
              <div className="sf-row">
                <div className="sf-lbl">
                  <label htmlFor="lim-thread">Per thread</label>
                  <span className="sf-hint">Counts every run of one driven thread.</span>
                </div>
                <div className="sf-ctl">
                  <UsdInput id="lim-thread" value={thread} onChange={setThread} bad={notNumber(thread)} />
                  {notNumber(thread) ? <p className="sf-err" role="alert">Use digits only, for example 5.</p> : <span className="sf-hint">Empty or 0 means no cap.</span>}
                </div>
              </div>
              <div className="sf-row">
                <div className="sf-lbl">
                  <label htmlFor="lim-day">Per day</label>
                  <span className="sf-hint">All driven threads together. Resets at local midnight.</span>
                </div>
                <div className="sf-ctl">
                  <UsdInput id="lim-day" value={day} onChange={setDay} bad={notNumber(day)} />
                  {notNumber(day) ? <p className="sf-err" role="alert">Use digits only, for example 25.</p> : <span className="sf-hint">Empty or 0 means no cap.</span>}
                  {order && <p className="sf-note">The per-thread cap is higher than the per-day cap, so the day cap always stops a thread first.</p>}
                </div>
              </div>
              <div className="sf-row" id="lm-rates">
                <div className="sf-lbl">
                  <b>Token rates</b>
                  <span className="sf-hint">Codex reports tokens but no cost. A rate per model (dollars per 1M tokens) lets its turns count against the caps. The model * is the fallback for models without a row.</span>
                </div>
                <div className="sf-ctl">
                  {rates.length === 0 ? (
                    <span className="sf-hint">No rates yet. Codex turns count as $0.</span>
                  ) : (
                    <div className="lm-rates" role="table" aria-label="Token rates">
                      <div className="lm-rt h" role="row">
                        <span role="columnheader">Model</span>
                        <span role="columnheader">Input, $/1M</span>
                        <span role="columnheader">Output, $/1M</span>
                        <span className="lm-del" />
                      </div>
                      {rates.map(([m, r], i) => (
                        <div key={i} className="lm-rt" role="row">
                          <input className="sf-inp mono" aria-label="Model" value={m} placeholder="gpt-5.5 or *" onChange={(e) => setRate(i, { m: e.target.value })} />
                          <input className="sf-inp mono" aria-label="Dollars per million input tokens" inputMode="decimal" value={r.in || ""} placeholder="Input $" onChange={(e) => setRate(i, { in: num(e.target.value) })} />
                          <input className="sf-inp mono" aria-label="Dollars per million output tokens" inputMode="decimal" value={r.out || ""} placeholder="Output $" onChange={(e) => setRate(i, { out: num(e.target.value) })} />
                          <ConfirmInline label={`Remove ${m || "rate"}`} prompt="Remove?" className="btn ghost sm lm-del" onConfirm={() => setRates(rates.filter((_, j) => j !== i))}>
                            <Glyph name="trash" />
                          </ConfirmInline>
                        </div>
                      ))}
                    </div>
                  )}
                  <div className="sf-line">
                    <button className="btn sm" onClick={() => setRates([...rates, ["", { in: 0, out: 0 }]])}>
                      Add a rate
                    </button>
                  </div>
                </div>
              </div>
              <div className="sf-foot">
                {err ? (
                  <span className="sf-err sf-lead" role="alert">
                    {err}
                  </span>
                ) : saved ? (
                  <span className="sf-ok sf-lead">Saved</span>
                ) : null}
                <button className="btn ghost" disabled={!dirty || busy} onClick={() => cfg && fill(cfg)}>
                  Reset
                </button>
                <button className="btn pri" disabled={!dirty || busy || capBad} onClick={save}>
                  {busy ? "Saving…" : "Save spend caps"}
                </button>
              </div>
            </div>
          </>
        )}
      </section>
      <Budgets />
      <div className="usx-gap usx">
        <UsagePanel />
      </div>
    </div>
  );
}
