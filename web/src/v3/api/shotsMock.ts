// Dev-only sample data for screenshots (?mock=1): usage cards, MCP servers, Claude logins, watched threads in odd states.
import type { V3Thread } from "./types";
import type { AgentUsage } from "./usage";
import type { ClaudeModel } from "./orch";

const now = Date.now();
const min = (n: number) => now - n * 60_000;
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const hist = (...p: number[]) => p.map((pct, i) => ({ at: min((p.length - i) * 40), pct }));
const win = (key: string, label: string, pct: number, minutes: number, resetMin: number, h: number[] = []) => ({ key, label, windowMinutes: minutes, usedPercent: pct, resetsAt: now + resetMin * 60_000, history: hist(...h) });
const loc = (k: "5h" | "weekly", label: string, n: number) => ({ key: k, label, from: min(k === "5h" ? 200 : 4000), aligned: true, tokens: { input: 120_000 * n, output: 21_000 * n, cacheRead: 3_400_000 * n, cacheCreate: 210_000 * n }, costUsd: 3.4 * n, costEstimated: true, messages: 40 * n });

const USAGE = [
  { agent: "claude", installed: true, source: "statusline", measuredAt: min(4), plan: "Max 5x", account: { key: "k1", label: "d***@example.test", org: "Org Alpha" }, credits: { spent: 12.4, limit: 50, currency: "USD", percent: 24.8 },
    windows: [win("5h", "5-hour", 42, 300, 140, [10, 18, 25, 33, 42]), win("weekly", "Week", 71, 10080, 3100, [30, 40, 52, 60, 71]), win("weekly_scoped", "Week (Opus)", 91, 10080, 3100, [50, 70, 91])],
    local: [loc("5h", "5 h", 1), loc("weekly", "7 d", 6)], localSource: "Counted from local transcripts.",
    models: [{ model: "claude-opus-4-1", window: "5h", inTokens: 90_000, outTokens: 18_000, cacheRead: 2_000_000, cacheWrite: 150_000, costUsd: 2.4, messages: 22 }, { model: "claude-sonnet-4-5", window: "5h", inTokens: 30_000, outTokens: 3_000, cacheRead: 1_400_000, cacheWrite: 60_000, costUsd: 1, messages: 18 }] },
  { agent: "claude", installed: true, source: "statusline", sourcePath: "~/.claude-work/statusline.json", measuredAt: min(190), stale: true, profile: "work", plan: "Pro", account: { key: "k2", label: "w***@example.test", org: "Org Beta Holdings International Limited Partnership" }, credits: { spent: 48, limit: 50, currency: "USD", percent: 96, capReached: false },
    alert: "Weekly cap reached. New turns wait until the window resets.",
    windows: [win("5h", "5-hour", 93, 300, 40, [60, 80, 93]), win("weekly", "Week", 35, 10080, 5000, [10, 22, 35])], local: [loc("5h", "5 h", 2)], localSource: "Counted from local transcripts." },
  { agent: "codex", installed: true, source: "rollout", measuredAt: min(2), plan: "Plus", credits: { source: "api", hasCredits: true, balance: "120.50" },
    windows: [win("5h", "5-hour", 12, 300, 250, [4, 8, 12]), win("weekly", "Week", 55, 10080, 6000, [20, 35, 44, 55])], local: [loc("5h", "5 h", 1)], localSource: "Counted from local rollouts." },
  { agent: "cursor", installed: true, source: "api", measuredAt: min(9), plan: "Pro", account: { key: "k3", label: "c***@example.test" }, windows: [win("monthly", "Month", 61, 43200, 15000, [20, 40, 61])], local: [], localSource: "" },
  { agent: "pi", installed: true, source: "", windows: [], local: [], localSource: "" },
  { agent: "opencode", installed: false, source: "", note: "Install opencode to see its usage here.", windows: [], local: [], localSource: "" },
] as unknown as AgentUsage[];

const SRV = (name: string, state: string, o: Record<string, unknown> = {}) => ({ name, transport: "http", state, ...o });
const MCP = [
  { agent: "claude", at: min(3), servers: [SRV("github", "ok", { host: "api.github.example.test", scope: "user" }), SRV("warehouse-analytics-production-eu-west-readonly-extra-long-name", "needs-auth", { host: "mcp.very-long-subdomain.analytics.internal.example.test", scope: "project" }), SRV("billing", "failed", { host: "billing.example.test", raw: "connection refused" }), SRV("local-notes", "unknown", { transport: "stdio", scope: "user" })] },
  { agent: "claude", profile: "work", at: min(3), servers: [SRV("github", "ok", { host: "api.github.example.test" }), SRV("tickets", "needs-auth", { host: "tickets.example.test" })] },
  { agent: "codex", at: 0, refreshing: true, servers: [] },
  { agent: "cursor", at: min(1), error: "cursor-agent mcp list exited with code 1: not logged in", servers: [] },
  { agent: "opencode", at: min(2), servers: [SRV("docs", "ok", { host: "docs.example.test" }), SRV("sandbox", "unknown", { transport: "stdio" })] },
];
const M = (id: string, label: string, source: string, status?: string) => ({ id, label, source, status }) as ClaudeModel;
export const PROFILES = [
  { name: "default", dir: "/Users/dev/.claude", account: "d***@example.test", default: true, hooks: true, models: [M("opus", "Opus", "alias", "verified"), M("sonnet", "Sonnet 4.5", "configured"), M("claude-opus-4-1", "Opus 4.1", "used", "used"), M("haiku", "Haiku", "catalog", "denied")] },
  { name: "work", dir: "/Users/dev/.claude-work", account: "w***@example.test", hooks: false, models: [M("sonnet", "Sonnet 4.5", "configured", "verified"), M("opus", "Opus", "alias", "denied")] },
];

type ShotBudget = { id: string; scope: string; by: string; match?: string; limitUSD: number; alertAt: number; spent: number };
let budgets: ShotBudget[] = [
  { id: "b1", scope: "day", by: "all", limitUSD: 25, alertAt: 0.8, spent: 18.46 },
  { id: "b2", scope: "week", by: "project", match: "/Users/dev/agent-monitor", limitUSD: 80, alertAt: 0.8, spent: 71.2 },
  { id: "b3", scope: "month", by: "agent", match: "codex", limitUSD: 150, alertAt: 0.9, spent: 152.4 },
];
const budgetsFetch = (p: string, method: string, empty: boolean): Response | null => {
  if (p === "/api/budgets/status") return json(200, { budgets: (empty ? [] : budgets).map((b) => ({ ...b, limit: b.limitUSD, fraction: b.spent / b.limitUSD })) });
  if (p === "/api/budgets" && method === "POST") {
    budgets = [...budgets, { id: `b${budgets.length + 1}`, scope: "day", by: "all", limitUSD: 10, alertAt: 0.8, spent: 0 }];
    return json(200, budgets[budgets.length - 1]);
  }
  if (p.startsWith("/api/budgets/") && method === "DELETE") {
    budgets = budgets.filter((b) => !p.endsWith(`/${b.id}`));
    return json(200, {});
  }
  return null;
};

function shotsFetch(url: string, method: string): Response | null {
  const p = url.split("?")[0];
  const sp = new URLSearchParams(location.search);
  if (p.startsWith("/api/budgets")) return budgetsFetch(p, method, sp.get("bdg") === "empty");
  if (p === "/api/usage/limits") return json(200, { generatedAt: now, agents: USAGE });
  if (p === "/api/fleet/usage") return json(404, { error: "not found" });
  if (p === "/api/claude/profiles") return json(200, { profiles: PROFILES });
  if (p === "/api/mcp/servers") return sp.get("mcp") === "403" ? json(403, { error: "forbidden" }) : json(200, { groups: MCP });
  if (p === "/api/mcp/servers/login" && method === "POST") return sp.get("mcp") === "view" ? json(403, { error: "forbidden" }) : json(200, { ok: true });
  return null;
}

export function installShotsFetch() {
  const real = window.fetch.bind(window);
  window.fetch = (input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.pathname + input.search : input.url;
    const r = url.startsWith("/api/") ? shotsFetch(url, (init?.method || "GET").toUpperCase()) : null;
    return r ? Promise.resolve(r) : real(input, init);
  };
}

/** Watched Claude threads in odd states, cloned from a base sample thread. */
export function shotThreads(base: V3Thread): V3Thread[] {
  const mk = (id: string, title: string, o: Record<string, unknown>) => ({ ...(base as unknown as Record<string, unknown>), id: `claude:${id}`, sessions: [`claude:${id}`], title, ...o }) as unknown as V3Thread;
  return [
    mk("shot-gone-1a2b", "Rename the export helpers across the package", { state: "completed", noTranscript: true, profile: "work", account: "w***@example.test", lastAt: min(8), startedAt: min(70) }),
    mk("shot-gone-3c4d", "Remove the old retry wrapper", { state: "completed", noTranscript: true, lastAt: min(14), startedAt: min(90) }),
    mk("shot-login-5e6f", "Tune the cache sizing for the nightly job", { state: "running", profile: "work", account: "w***@example.test", lastAt: min(1), startedAt: min(30) }),
    mk("shot-err-7a8b", "Fix the flaky upload test", { state: "running", errorsOpen: 3, errors: 3, profile: "work", lastAt: min(0.5), startedAt: min(40) }),
  ];
}

/** Transcript overrides: an empty one for shot-gone, a failing refresh for shot-err. */
export function shotWatched(id: string, q?: { after?: number }): { id: string; agent: string; items: never[]; runs: never[]; cursor: number; more: boolean } | "fail" | null {
  if (id.includes("shot-gone")) return { id, agent: "claude", items: [], runs: [], cursor: 0, more: false };
  if (id.includes("shot-err") && q?.after != null) return "fail";
  return null;
}
