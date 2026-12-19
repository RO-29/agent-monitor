import { useContext, useState, type ReactNode } from "react";
import { fmtDuration } from "../../../lib/format";
import { toMs, type OItem } from "../../api/orch";
import { HitCtx } from "./hit";

// Tool calls that fold into a trail; what the agent says stays outside it.
const TRAIL_KINDS = new Set(["command", "fileChange", "mcp", "web", "other", "review"]);
export const TRAIL_MIN = 4;

// A question to the user is conversation, so it stays out of the folded steps.
export const isAsk = (it: OItem) => it.kind === "other" && it.command === "AskUserQuestion";
export const inTrail = (it: OItem) => TRAIL_KINDS.has(it.kind) && it.by !== "user" && !isAsk(it);

const failedOf = (it: OItem) => it.status === "failed" || (it.exitCode !== undefined && it.exitCode !== 0);

function kindLabel(it: OItem, kids?: OItem[]): string {
  const name = it.command || "";
  if (kids?.length) return "Script";
  if (it.kind === "command") return "Bash";
  if (it.kind === "fileChange") return "Edit";
  if (it.kind === "mcp") return name.match(/^mcp__(.+?)__/)?.[1] || "MCP";
  if (it.kind === "web") return "Web";
  if (name === "Task" || name === "Agent") return "Subagent";
  if (/^(Read|Grep|Glob|LS)$/.test(name)) return name === "Read" ? "Read" : "Search";
  return name || "Step";
}

const durOf = (it: OItem, now: number) => {
  const s = toMs(it.startedAt);
  const e = it.endedAt ? toMs(it.endedAt) : it.status === "started" ? now : s;
  return s && e > s ? e - s : 0;
};

/** A run of tool calls collapsed into one calm inline summary row; click expands every call. */
export function StepTrail({ items, kids, now, live, row }: { items: OItem[]; kids: Map<string, OItem[]>; now: number; live: boolean; row: (it: OItem) => ReactNode }) {
  const hl = useContext(HitCtx);
  const [all, setAll] = useState<boolean | null>(null);
  const counts = new Map<string, number>();
  let failed = 0;
  let ms = 0;
  for (const it of items) {
    const k = kindLabel(it, kids.get(it.id));
    counts.set(k, (counts.get(k) || 0) + 1);
    if (failedOf(it) || kids.get(it.id)?.some(failedOf)) failed++;
    ms += durOf(it, now);
  }
  const top = [...counts.entries()].sort((a, b) => b[1] - a[1]);
  const calls = items.length + items.reduce((n, it) => n + (kids.get(it.id)?.length || 0), 0);
  const activeItems = live ? items.filter((i) => i.status === "started" || !!kids.get(i.id)?.some((k) => k.status === "started")) : [];
  const running = activeItems.length > 0;
  const hit = hl ? items.find((i) => i.id === hl || kids.get(i.id)?.some((k) => k.id === hl)) : undefined;
  const shownAll = all ?? !!hit;
  const actives = !shownAll && running ? activeItems : [];
  return (
    <div className="wtrail">
      <div className="wtrail-h">
        <button className="wtrail-sum" onClick={() => setAll(!shownAll)} aria-expanded={shownAll}>
          <span className="wtrail-dot-w" aria-hidden="true">
            <span className={`wtrail-dot ${running ? "run wpulse" : failed > 0 ? "bad" : ""}`} />
          </span>
          <span className="wtrail-tx">
            {calls} calls
            {top.slice(0, 3).map(([l, n]) => ` · ${l} ${n}`).join("")}
            {ms > 0 ? ` · ${fmtDuration(ms)}` : ""}
            {failed > 0 && <span className="wtrail-bad"> · {failed} failed</span>}
            <span className="wchev">{shownAll ? "▾" : "▸"}</span>
          </span>
        </button>
      </div>
      {actives.length > 0 && <div className="wtrail-one">{actives.map((it) => <div key={it.id}>{row(it)}</div>)}</div>}
      {shownAll && <div className="wcmdg-b">{items.map((it) => <div key={it.id}>{row(it)}</div>)}</div>}
    </div>
  );
}

/** Splits steps into trails (TRAIL_MIN or more tool calls in a row) and the items between them. */
export function trailSegments(items: OItem[]): (OItem | OItem[])[] {
  const out: (OItem | OItem[])[] = [];
  let run: OItem[] = [];
  const flush = () => {
    if (run.length >= TRAIL_MIN) out.push(run);
    else out.push(...run);
    run = [];
  };
  for (const it of items) {
    if (inTrail(it)) run.push(it);
    else {
      flush();
      out.push(it);
    }
  }
  flush();
  return out;
}

/** Quiet failure notice for a folded turn's summary row; keeps the row calm when all calls pass. */
export function TrailBar({ items }: { items: OItem[] }) {
  const failed = items.filter((it) => inTrail(it) && failedOf(it)).length;
  if (!failed) return null;
  return <span className="wtrail-mini-bad">· {failed} failed</span>;
}
