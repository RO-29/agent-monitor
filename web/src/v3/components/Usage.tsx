// Plan usage meters: a compact footer for the thread list and a full panel for Settings, Limits.
import { useEffect, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import type { ReactNode } from "react";
import { fmtAgo, fmtTok, fmtUsd, modelShort } from "../../lib/format";
import { fmtResetIn, usageLevel, useUsageGroups, type AgentUsage, type UsageGroup, type ModelUsage, type UsageCredits, type UsageLocal, type UsageWindow } from "../api/usage";
import { AgentIcon } from "./AgentIcon";
import { FoldHead, useFold } from "./fold";
import "../styles/usage.css";

const AGENT: Record<string, string> = { claude: "Claude Code", codex: "Codex", opencode: "opencode", cursor: "Cursor", pi: "pi" };
const SHORT_NAME: Record<string, string> = { claude: "Claude", codex: "Codex" };
const ORDER = ["claude", "codex", "opencode", "cursor", "pi"];
const MAIN = new Set(["claude", "codex"]);
const nameOf = (a: AgentUsage) => AGENT[a.agent] || a.agent;
const shortOf = (a: AgentUsage) => SHORT_NAME[a.agent] || nameOf(a);
const rank = (a: AgentUsage) => (ORDER.indexOf(a.agent) + 1 || 99);
const byOrder = (x: AgentUsage, y: AgentUsage) => rank(x) - rank(y) || x.agent.localeCompare(y.agent);
const isInstalled = (a: AgentUsage) => a.installed !== false;
const SHORT: Record<string, string> = { "5h": "5 h", weekly: "Week" };

function useNow(ms: number) {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const t = window.setInterval(() => setNow(Date.now()), ms);
    return () => window.clearInterval(t);
  }, [ms]);
  return now;
}

const pctText = (p: number) => `${Math.round(p)}%`;
const STALE_MS = 30 * 60_000;

function ageText(at: number, now: number): string {
  const m = Math.max(0, Math.round((now - at) / 60_000));
  if (m < 60) return `${m} min ago`;
  if (m < 48 * 60) return `${Math.round(m / 60)} h ago`;
  return `${Math.round(m / 1440)} d ago`;
}

export function UsageMeter({ w, now, compact, at }: { w: UsageWindow; now: number; compact?: boolean; at?: number }) {
  const p = w.usedPercent;
  const lvl = usageLevel(p);
  const label = compact ? SHORT[w.key] || w.label : w.label;
  const right =
    p != null ? pctText(p) : w.expired && w.lastPercent != null ? `reset, was ${pctText(w.lastPercent)}` : "no reading";
  const age = p != null && at && now - at > STALE_MS ? `read ${ageText(at, now)}` : "";
  const resetIn = p != null ? fmtResetIn(w.resetsAt, now) : "";
  const reset = age ? (compact || !resetIn ? age : `${resetIn}, ${age}`) : resetIn;
  return (
    <div className={`umt ${lvl} ${compact ? "c" : ""} ${age ? "stale" : ""}`} title={reset ? `${w.label}: ${right}, ${reset}` : `${w.label}: ${right}`}>
      <div className="umt-h">
        <span>{label}</span>
        <span className={p != null ? "mono" : "muted"}>{right}</span>
      </div>
      <div className="umt-t" role="progressbar" aria-label={`${w.label} usage`} aria-valuemin={0} aria-valuemax={100} aria-valuenow={p != null ? Math.round(p) : undefined}>
        {p != null && <i style={{ width: `${p}%` }} />}
      </div>
      {reset && <div className="umt-r">{reset}</div>}
    </div>
  );
}

// Notes that name API fields or file paths go under Details.
const JARGON = /rate_limits|statusLine|\.json|\.jsonl|~\/|\/Users\/|\/api\//;
const hasReading = (a: AgentUsage) => a.windows.some((w) => w.usedPercent != null || w.expired);
// Fresh input, cache writes and output; cache reads are left out, as they dwarf the rest.
const tokOf = (l?: UsageLocal) => (l ? l.tokens.input + l.tokens.cacheCreate + l.tokens.output : 0);
const localOf = (a: AgentUsage, k: "5h" | "weekly") => a.local.find((l) => l.key === k);

/** One line for an agent with no plan percent: the local token total for 5 h; the week is in the tooltip. */
function LocalOnly({ a }: { a: AgentUsage }) {
  const h5 = tokOf(localOf(a, "5h"));
  const wk = tokOf(localOf(a, "weekly"));
  const name = shortOf(a);
  return (
    <div className="umini-a umini-lo" title={`${a.note || "No plan reading."} ${fmtTok(wk)} tokens this week. Tokens counted from this Mac's transcripts (input, cache writes and output; cache reads excluded).`}>
      {name}: <b className="mono">{fmtTok(h5)}</b> tokens in 5 h <span className="muted">(local count)</span>
    </div>
  );
}

function miniSummary(agents: AgentUsage[]): string {
  return agents
    .map((a) => {
      const name = shortOf(a);
      if (!hasReading(a)) return `${name} ${fmtTok(tokOf(localOf(a, "5h")))} 5 h`;
      return `${name} ${a.windows.map((w) => (w.usedPercent != null ? pctText(w.usedPercent) : "-")).join(" / ")}`;
    })
    .join(" · ");
}

/** Who a card belongs to: the account and, with several machines, where it is used. */
export function whoText(g: UsageGroup, many: boolean): string {
  const acct = [g.a.profile, g.a.account?.label, g.a.account?.org].filter(Boolean).join(" · ");
  const where = many && g.machines.length ? `on ${g.machines.join(", ")}` : "";
  return [acct, where].filter(Boolean).join(" · ");
}

/** Thread list footer: plan meters per subscription, or local token totals when there is no plan reading. Folds.
 *  With a thread open, only its agent's meters show; the other agents fold into one line. */
export function UsageMini({ focus }: { focus?: string }) {
  const st = useUsageGroups(60_000);
  const now = useNow(30_000);
  const [closed, toggle] = useFold("usage-mini");
  const many = (st.data?.machines || 1) > 1;
  const all = [...(st.data?.groups || [])].sort((x, y) => byOrder(x.a, y.a));
  const groups = all.filter((g) => MAIN.has(g.agent) && isInstalled(g.a) && (hasReading(g.a) || tokOf(localOf(g.a, "weekly")) > 0));
  const more = all.filter((g) => !MAIN.has(g.agent) && isInstalled(g.a));
  // Two cards for one agent (two accounts) always say whose each one is.
  const split = new Set(groups.map((g) => g.agent).filter((a, i, arr) => arr.indexOf(a) !== i));
  if (!groups.length && !more.length) return null;
  const agents = groups.map((g) => g.a);
  const focused = focus && groups.some((g) => g.agent === focus) ? groups.filter((g) => g.agent === focus) : groups;
  const rest = groups.filter((g) => !focused.includes(g));
  return (
    <div className={`umini ${closed ? "fold-c" : ""}`}>
      <div className="umini-top">
        <FoldHead closed={closed} onToggle={toggle} className="umini-hd">
          Usage
        </FoldHead>
        {closed && <span className="umini-sum trunc" title={miniSummary(agents)}>{miniSummary(agents)}</span>}
        {more.length > 0 && (
          <Link to="/settings/limits" className="umini-lk umini-more" title={`Also: ${more.map((g) => nameOf(g.a)).join(", ")}`} aria-label={`${more.length} more agents in Settings, Limits`}>
            {more.length} more
          </Link>
        )}
        <Link to="/settings/limits" className={`umini-lk ${more.length ? "umini-lk2" : ""}`} aria-label="Plan usage, open Settings, Limits">
          Limits
        </Link>
      </div>
      {!closed &&
        focused.map((g) => {
          const who = many || split.has(g.agent) ? whoText(g, many) : "";
          return hasReading(g.a) ? (
            <div key={g.key} className="umini-a">
              <span className={`umini-n ${g.agent}`}>{nameOf(g.a)}</span>
              {who && <span className="umini-who trunc" title={who}>{who}</span>}
              <div className="umini-m">
                {g.a.windows.map((w) => (
                  <UsageMeter key={w.key} w={w} now={now} at={g.a.measuredAt} compact />
                ))}
              </div>
            </div>
          ) : (
            <LocalOnly key={g.key} a={g.a} />
          );
        })}
      {!closed && rest.length > 0 && (
        <Link to="/settings/limits" className="umini-rest trunc" title="All plans in Settings, Limits">
          {miniSummary(rest.map((g) => g.a))}
        </Link>
      )}
    </div>
  );
}

function History({ w }: { w: UsageWindow }) {
  const pts = w.history || [];
  const W = 220;
  const H = 40;
  const t0 = pts[0].at;
  const span = Math.max(1, pts[pts.length - 1].at - t0);
  const xy = pts.map((p) => `${(((p.at - t0) / span) * W).toFixed(1)},${(H - 2 - (p.pct / 100) * (H - 4)).toFixed(1)}`).join(" ");
  return (
    <div className="uv-hist">
      <div className="uv-hist-h">
        <span>{w.label}</span>
        <span className="muted">{`${pts.length} readings since ${fmtAgo(t0)}`}</span>
      </div>
      <svg viewBox={`0 0 ${W} ${H}`} width="100%" height={H} preserveAspectRatio="none" role="img" aria-label={`${w.label} usage history, ${pts.length} readings`}>
        <line x1="0" x2={W} y1={H - 2 - 0.9 * (H - 4)} y2={H - 2 - 0.9 * (H - 4)} className="uhist-g" />
        <polyline points={xy} fill="none" className="uhist-l" strokeWidth="1.5" vectorEffect="non-scaling-stroke" />
      </svg>
    </div>
  );
}

const FAMILY = ["opus", "fable", "sonnet", "haiku"];
const familyOf = (m: string) => FAMILY.findIndex((f) => m.toLowerCase().includes(f));
const famRank = (m: string) => {
  const i = familyOf(m);
  return i < 0 ? FAMILY.length : i;
};
const famLabel = (m: string) => {
  const i = familyOf(m);
  return i < 0 ? "" : FAMILY[i][0].toUpperCase() + FAMILY[i].slice(1);
};

const cost = (n: number) => (n >= 1000 ? `$${Math.round(n).toLocaleString("en-US")}` : `$${n.toFixed(2)}`);
const COLS = ["Input", "Output", "Cache read", "Cache write", "Cost (est.)", "Replies"];
const UNITS = ["input", "output", "cache read", "cache write", "cost est.", "replies"];

/** One row of the shared usage table: a label cell and six value cells, each with a unit for phone width. */
function Row({ label, vals, cls = "" }: { label: ReactNode; vals: string[]; cls?: string }) {
  return (
    <div className={`uv-tr ${cls}`} role="row">
      <span role="cell" className="uv-lbl">{label}</span>
      {vals.map((v, i) => (
        <span key={i} role="cell" data-u={UNITS[i]} className="uv-n">{v}</span>
      ))}
    </div>
  );
}

function Head({ first }: { first: string }) {
  return (
    <div className="uv-tr uv-th" role="row">
      {[first, ...COLS].map((c, i) => (
        <span key={c} role="columnheader" className={i ? "uv-n" : ""}>{c}</span>
      ))}
    </div>
  );
}

/** Tokens and cost per model in the 5-hour or weekly window, Opus, Fable, Sonnet, Haiku first. */
function ModelTable({ models, agent }: { models: ModelUsage[]; agent: string }) {
  const has5 = models.some((m) => m.window === "5h" && m.model !== "<synthetic>");
  const [win, setWin] = useState<"5h" | "weekly">(has5 ? "5h" : "weekly");
  const rows = models.filter((m) => m.window === win && m.model !== "<synthetic>").sort((a, b) => famRank(a.model) - famRank(b.model) || b.costUsd - a.costUsd || a.model.localeCompare(b.model));
  const sum = rows.reduce((t, m) => ({ i: t.i + m.inTokens, o: t.o + m.outTokens, r: t.r + m.cacheRead, w: t.w + m.cacheWrite, c: t.c + m.costUsd, n: t.n + m.messages }), { i: 0, o: 0, r: 0, w: 0, c: 0, n: 0 });
  return (
    <section className="uv-sec">
      <div className="uv-sec-h">
        <h4>By model</h4>
        <div className="seg" role="radiogroup" aria-label="Window">
          {(["5h", "weekly"] as const).map((w) => (
            <button key={w} role="radio" aria-checked={win === w} className={win === w ? "on" : ""} onClick={() => setWin(w)}>
              {w === "5h" ? "5 hours" : "Week"}
            </button>
          ))}
        </div>
      </div>
      <div className="uv-tb" role="table" aria-label={`${agent} usage by model`}>
        <Head first="Model" />
        {rows.map((m) => (
          <Row
            key={m.model}
            label={
              <>
                {famLabel(m.model) && <b>{famLabel(m.model)}</b>}
                <span className="mono muted trunc" title={m.model}>{modelShort(m.model)}</span>
              </>
            }
            vals={[fmtTok(m.inTokens), fmtTok(m.outTokens), fmtTok(m.cacheRead), fmtTok(m.cacheWrite), cost(m.costUsd), m.messages.toLocaleString()]}
          />
        ))}
        {rows.length > 1 && <Row cls="uv-tot" label="Total" vals={[fmtTok(sum.i), fmtTok(sum.o), fmtTok(sum.r), fmtTok(sum.w), cost(sum.c), sum.n.toLocaleString()]} />}
        {!rows.length && <div className="muted uv-none">No replies in this window.</div>}
      </div>
    </section>
  );
}

function LocalTable({ a }: { a: AgentUsage }) {
  const where = a.localMachine || a.machine;
  return (
    <section className="uv-sec">
      <div className="uv-sec-h">
        <h4>
          Measured locally{where ? ` on ${where}` : ""}
          <span className="uv-info" tabIndex={0} role="img" aria-label="About local counts" data-tip="Other devices do not count here. The cost uses public list prices, so it can differ from your bill.">i</span>
        </h4>
      </div>
      <p className="uv-sub">Tokens counted from this machine's transcripts, not the plan limit.</p>
      <div className="uv-tb" role="table" aria-label={`${nameOf(a)} local usage`}>
        <Head first="Window" />
        {a.local.map((l) => (
          <Row
            key={l.key}
            label={
              <>
                {l.aligned ? `This ${l.key === "5h" ? "5-hour" : "weekly"} window` : `Last ${l.label}`}
                <span className="muted uv-since">{`since ${new Date(l.from).toLocaleString(undefined, { weekday: "short", hour: "2-digit", minute: "2-digit" })}`}</span>
              </>
            }
            vals={[fmtTok(l.tokens.input), fmtTok(l.tokens.output), fmtTok(l.tokens.cacheRead), fmtTok(l.tokens.cacheCreate), cost(l.costUsd), l.messages.toLocaleString()]}
          />
        ))}
      </div>
    </section>
  );
}

const isSpend = (c: UsageCredits): c is Exclude<UsageCredits, number> & { spent: number; limit: number } => typeof c !== "number" && c.spent != null && c.limit != null;

function money(n: number, cur?: string): string {
  if (!cur) return n.toLocaleString(undefined, { maximumFractionDigits: 2 });
  try {
    return n.toLocaleString(undefined, { style: "currency", currency: cur });
  } catch {
    return `${n.toLocaleString()} ${cur}`;
  }
}

function creditsText(c: UsageCredits): string {
  if (typeof c === "number") return `${c.toLocaleString()} credits`;
  if (isSpend(c)) return "";
  if (c.unlimited) return "Credits: unlimited";
  if (c.balance != null && c.balance !== "") return `Credits: ${typeof c.balance === "number" ? c.balance.toLocaleString() : c.balance}`;
  if (c.spendUsd != null) return `${fmtUsd(c.spendUsd)} spent`;
  if (c.hasCredits) return "Has credits";
  return "";
}

/** One line for the thread status area: "Credits $12.40 of $50.00 (25%)", empty when no reading. */
export function creditsLine(a?: AgentUsage): string {
  if (!a?.credits) return "";
  const c = a.credits;
  if (isSpend(c)) {
    const p = c.percent ?? (c.limit > 0 ? (c.spent / c.limit) * 100 : 0);
    return `Credits ${money(c.spent, c.currency)} of ${money(c.limit, c.currency)} (${pctText(p)})${c.capReached ? ", cap reached" : ""}`;
  }
  return creditsText(c);
}

const spendOf = (a: AgentUsage) => (a.credits != null && isSpend(a.credits) ? a.credits : null);
const spendPct = (c: { spent: number; limit: number; percent?: number }) => c.percent ?? (c.limit > 0 ? (c.spent / c.limit) * 100 : 0);
const liveWins = (a: AgentUsage) => a.windows.filter((w) => w.usedPercent != null || w.expired);
const ageWords = (at: number, now: number) => {
  const m = Math.max(0, Math.round((now - at) / 60_000));
  return m < 60 ? `${m} min` : m < 48 * 60 ? `${Math.round(m / 60)} h` : `${Math.round(m / 1440)} d`;
};
const isOld = (a: AgentUsage, now: number) => !!a.measuredAt && (a.stale || now - a.measuredAt > STALE_MS);
const hasHist = (w: UsageWindow) => (w.history?.length || 0) >= 4;

/** How close an account is to a limit: the highest window or credit percent, 100 for a reached cap. */
function closeness(a: AgentUsage): number {
  const sp = spendOf(a);
  const ps = liveWins(a).map((w) => w.usedPercent ?? 0);
  if (sp) ps.push(sp.capReached ? 100 : spendPct(sp));
  return a.alert ? Math.max(100, ...ps) : Math.max(0, ...ps);
}
const tier = (g: UsageGroup) => (!isInstalled(g.a) ? 2 : closeness(g.a) >= 70 ? 0 : 1);
export const sortGroups = (gs: UsageGroup[]) =>
  [...gs].sort((x, y) => tier(x) - tier(y) || (tier(x) === 0 ? closeness(y.a) - closeness(x.a) : 0) || byOrder(x.a, y.a) || x.key.localeCompare(y.key));

function SumMeter({ w, old, now }: { w: UsageWindow; old: boolean; now: number }) {
  const p = w.usedPercent;
  const right = p != null ? pctText(p) : w.expired && w.lastPercent != null ? `was ${pctText(w.lastPercent)}` : "no reading";
  const sub = p != null ? fmtResetIn(w.resetsAt, now) : w.expired ? "reset" : "";
  return (
    <div className={`uv-m ${usageLevel(p)} ${old ? "old" : ""}`}>
      <div className="uv-m-h">
        <span>{w.label}</span>
        <span className={p != null ? "uv-n" : "muted"}>{right}</span>
      </div>
      <div className="uv-bar" role="progressbar" aria-label={`${w.label} usage`} aria-valuemin={0} aria-valuemax={100} aria-valuenow={p != null ? Math.round(p) : undefined}>
        {p != null && <i style={{ width: `${Math.min(100, p)}%` }} />}
      </div>
      <div className="uv-m-s">{sub}</div>
    </div>
  );
}

function CreditMeter({ c, old }: { c: { spent: number; limit: number; currency?: string; percent?: number; capReached?: boolean }; old: boolean }) {
  const p = spendPct(c);
  return (
    <div className={`uv-m ${c.capReached ? "over" : usageLevel(p)} ${old ? "old" : ""}`}>
      <div className="uv-m-h">
        <span>Credits</span>
        <span className="uv-n">{pctText(p)}</span>
      </div>
      <div className="uv-bar" role="progressbar" aria-label="Credits spent" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(p)}>
        <i style={{ width: `${Math.min(100, p)}%` }} />
      </div>
      <div className="uv-m-s">{`${money(c.spent, c.currency)} of ${money(c.limit, c.currency)}${c.capReached ? ", cap reached" : ""}`}</div>
    </div>
  );
}

const staleTip = (a: AgentUsage) =>
  a.agent === "claude"
    ? `Claude Code rewrites this plan reading itself, and not on every session. Which action triggers the rewrite is unknown.${a.sourcePath ? ` File: ${a.sourcePath}` : ""}`
    : "The agent has not written a new plan reading since then. It updates when the agent reports its usage.";

function Meters({ a, now }: { a: AgentUsage; now: number }) {
  const live = liveWins(a);
  const sp = spendOf(a);
  const old = isOld(a, now);
  const plain = a.credits != null && !sp ? creditsText(a.credits).replace(/^Credits: /, "") : "";
  if (!isInstalled(a)) return <div className="uv-state">{a.note || "Not installed."}</div>;
  if (!live.length && !sp) {
    const h5 = tokOf(localOf(a, "5h"));
    const txt = h5 ? `No plan reading. ${fmtTok(h5)} tokens in the last 5 hours, counted on this machine.` : a.note && !JARGON.test(a.note) ? a.note : "No usage recorded yet.";
    return (
      <div className="uv-state">
        {txt}
        {plain && <span className="uv-plain">{`Credits ${plain}`}</span>}
      </div>
    );
  }
  return (
    <>
      {live.map((w) => (
        <SumMeter key={w.key} w={w} old={old} now={now} />
      ))}
      {sp && <CreditMeter c={sp} old={old} />}
      {plain && (
        <div className="uv-m">
          <div className="uv-m-h">
            <span>Credits</span>
            <span className="uv-n">{plain}</span>
          </div>
        </div>
      )}
    </>
  );
}

function Detail({ g, many }: { g: UsageGroup; many: boolean }) {
  const a = g.a;
  const live = liveWins(a);
  const charts = live.filter(hasHist);
  const hasDetails = !!(a.source || a.sourcePath || a.localSource || (a.note && JARGON.test(a.note)));
  const perMachine = g.all.length > 1 && g.all.every((r) => r.machine);
  return (
    <div className="uv-detail" id={`uv-d-${g.key}`}>
      <p className="uv-sub">
        {a.measuredAt ? `Plan reading ${fmtAgo(a.measuredAt)}${many && a.machine ? ` on ${a.machine}` : ""}.` : "No plan reading yet."}
        {perMachine && ` Seen on ${g.all.map((r) => `${r.machine} (${r.measuredAt ? fmtAgo(r.measuredAt) : "no reading"})`).join(", ")}.`}
        {live.length < a.windows.length && live.length > 0 && ` No reading for ${a.windows.filter((w) => !live.includes(w)).map((w) => w.label).join(", ")}.`}
        {a.note && !JARGON.test(a.note) && ` ${a.note}`}
      </p>
      {live.length > 0 && (
        <section className="uv-sec">
          <div className="uv-sec-h">
            <h4>History</h4>
          </div>
          {charts.length ? (
            <div className="uv-hists">
              {charts.map((w) => (
                <History key={w.key} w={w} />
              ))}
            </div>
          ) : (
            <p className="uv-sub">A chart appears after 4 readings.</p>
          )}
        </section>
      )}
      {a.models && a.models.length > 0 && <ModelTable models={a.models} agent={nameOf(a)} />}
      {a.local.length > 0 && <LocalTable a={a} />}
      {hasDetails && (
        <details className="uv-src">
          <summary>Source details</summary>
          {a.note && JARGON.test(a.note) && <p>{a.note}</p>}
          {a.source && (
            <p>
              Plan percent: {a.source}
              {a.sourcePath && <span className="mono"> ({a.sourcePath})</span>}
            </p>
          )}
          {a.localSource && <p>{a.localSource}</p>}
        </details>
      )}
    </div>
  );
}

const hasMore = (a: AgentUsage) => isInstalled(a) && !!(liveWins(a).length || a.local.length || a.models?.length || a.source || a.localSource || a.note);

function Item({ g, many, multi, open, onToggle, now }: { g: UsageGroup; many: boolean; multi: boolean; open: boolean; onToggle: () => void; now: number }) {
  const a = g.a;
  const old = isOld(a, now) && isInstalled(a);
  const can = hasMore(a);
  const login = multi ? a.profile || a.account?.label || "default login" : "";
  const sub = [multi ? (a.profile ? a.account?.label : "") : [a.profile, a.account?.label].filter(Boolean).join(" · "), a.account?.org, many && g.machines.length ? `on ${g.machines.join(", ")}` : ""].filter(Boolean).join(" · ");
  const body = (
    <>
      <span className="uv-id">
        <span className="uv-id-t">
          <AgentIcon agent={a.agent} size={16} />
          <b>{nameOf(a)}</b>
          {a.plan && <span className="chip t">{a.plan}</span>}
          {!isInstalled(a) && <span className="uv-tag">Not installed</span>}
          {old && (
            <span className="uv-tag warn" title={staleTip(a)}>
              {`Reading ${ageWords(a.measuredAt!, now)} old`}
            </span>
          )}
        </span>
        {(login || sub) && (
          <span className="uv-id-s" title={[login, sub].filter(Boolean).join(" · ")}>
            {login && <span className="uv-login">{login}</span>}
            <span className="trunc">{sub}</span>
          </span>
        )}
      </span>
      <span className="uv-ms">
        <Meters a={a} now={now} />
      </span>
      <span className={`uv-chev ${open ? "open" : ""}`} aria-hidden>
        {can ? "›" : ""}
      </span>
    </>
  );
  return (
    <div className={`uv-item ${open ? "open" : ""} ${isInstalled(a) ? "" : "off"}`}>
      {can ? (
        <button type="button" className="uv-hd" aria-expanded={open} aria-controls={`uv-d-${g.key}`} onClick={onToggle}>
          {body}
        </button>
      ) : (
        <div className="uv-hd static">{body}</div>
      )}
      {a.alert && (
        <p className="uv-alert" role="alert">
          {a.alert}
        </p>
      )}
      {open && can && <Detail g={g} many={many} />}
    </div>
  );
}

function updatedText(at: number, now: number, failed: boolean) {
  const s = Math.max(0, Math.floor((now - at) / 1000));
  const t = s < 60 ? `${s} s` : s < 3600 ? `${Math.floor(s / 60)} min` : `${Math.floor(s / 3600)} h`;
  return `${failed ? "Last updated" : "Updated"} ${t} ago`;
}

/** Plan usage for Settings, Limits: one row per subscription across all machines, opened for its detail. */
export function UsagePanel() {
  const st = useUsageGroups(30_000);
  const now = useNow(5_000);
  const [sp, setSp] = useSearchParams();
  const [at, setAt] = useState(0);
  useEffect(() => {
    if (st.data) setAt(Date.now());
  }, [st.data]);
  const openKey = sp.get("usage") || "";
  const toggle = (k: string) =>
    setSp(
      (p) => {
        const n = new URLSearchParams(p);
        if (n.get("usage") === k) n.delete("usage");
        else n.set("usage", k);
        return n;
      },
      { replace: true },
    );
  if (st.missing) return <div className="sx-warn">This daemon has no /api/usage/limits endpoint yet. Update agent-monitor to see plan usage.</div>;
  if (st.error && !st.data) return <div className="sx-warn">Plan usage failed to load: {st.error}</div>;
  if (!st.data) return <div className="ibox muted sm">Reading usage…</div>;
  const many = st.data.machines > 1;
  const count = new Map<string, number>();
  st.data.groups.forEach((g) => isInstalled(g.a) && count.set(g.agent, (count.get(g.agent) || 0) + 1));
  return (
    <div className="uv">
      <div className="uv-top">
        <h3 className="uv-title">Plan usage</h3>
        <span className="uv-upd muted" aria-live="polite">{at ? updatedText(at, now, !!st.error) : ""}</span>
        <button type="button" className="uv-rf" onClick={st.reload} disabled={st.loading} aria-label="Refresh plan usage">
          {st.loading ? "Refreshing…" : "Refresh"}
        </button>
      </div>
      {st.error && <div className="sx-warn">These readings are old. The last refresh failed: {st.error}</div>}
      <div className="uv-list">
        {sortGroups(st.data.groups).map((g) => (
          <Item key={g.key} g={g} many={many} multi={(count.get(g.agent) || 0) > 1} open={openKey === g.key} onToggle={() => toggle(g.key)} now={now} />
        ))}
      </div>
    </div>
  );
}
