// One manifest for the menu, page titles, settings tabs and the keyboard help.
export type RouteGroup = "place" | "tool" | "settings" | "page";
export interface RouteDef {
  path: string;
  title: string;
  group: RouteGroup;
  icon?: string;
  /** Second key of the "g" chord. */
  key?: string;
  note?: string;
  /** Match the path exactly, not as a prefix. */
  exact?: boolean;
  /** Other paths that belong to this page. */
  also?: string[];
  /** Shown as a tab on every settings page. */
  tab?: boolean;
  /** Listed under the Advanced header of the menu. */
  advanced?: boolean;
}

export const ROUTES: RouteDef[] = [
  { path: "/", title: "Threads", group: "page", exact: true },
  { path: "/now", title: "Now", group: "place", icon: "now", key: "o" },
  { path: "/w", title: "Threads", group: "place", icon: "threads", key: "h" },
  { path: "/w/search", title: "Search", group: "place", icon: "search" },
  { path: "/needs", title: "Needs you", group: "place", icon: "needs", key: "a", also: ["/notifications", "/rules"] },
  { path: "/tasks", title: "Tasks", group: "place", icon: "tasks", key: "k" },
  { path: "/replay", title: "Replay", group: "page" },
  { path: "/t", title: "Trace", group: "page" },
  { path: "/traces", title: "Trace", group: "page" },
  { path: "/insights", title: "Insights", group: "tool", note: "errors, spans, tracing", also: ["/errors", "/explore", "/tracing"] },
  { path: "/explore", title: "Insights · Spans", group: "page", key: "x" },
  { path: "/errors", title: "Insights · Errors", group: "page", key: "e" },
  { path: "/tracing", title: "Insights · Tracing", group: "page", key: "r" },
  { path: "/monitors", title: "Monitors", group: "tool", icon: "◉", key: "m", note: "alert conditions" },
  { path: "/intel", title: "Intelligence", group: "tool", icon: "✦", key: "n", note: "how the work goes" },
  { path: "/commands", title: "History", group: "tool", note: "prompts, ! commands" },
  { path: "/settings", title: "Settings", group: "page", key: "s", exact: true, also: ["/more"] },
  { path: "/rules", title: "Needs you · Rules", group: "page", key: "u" },
  { path: "/settings/devices", title: "Devices", group: "settings", tab: true, note: "phones, tokens" },
  { path: "/settings/machines", title: "Machines", group: "settings", tab: true, note: "other Macs", also: ["/m"] },
  { path: "/m", title: "Machine", group: "page" },
  { path: "/settings/notifications", title: "Alerts", group: "settings", tab: true, note: "rules, push" },
  { path: "/settings/limits", title: "Limits", group: "settings", tab: true, note: "spend" },
  { path: "/settings/voice", title: "Voice", group: "settings", tab: true, advanced: true, note: "speech" },
  { path: "/settings/storage", title: "Storage", group: "settings", tab: true, advanced: true, note: "disk use" },
  { path: "/settings/agents", title: "Agents", group: "settings", tab: true, advanced: true, note: "hooks, wiring" },
  { path: "/settings/mcp", title: "MCP servers", group: "settings", tab: true, advanced: true, note: "sign-in" },
  { path: "/settings/automations", title: "Automations", group: "settings", tab: true, note: "templates, schedules", also: ["/settings/templates", "/settings/schedules"] },
];

const hit = (p: string, path: string, exact?: boolean) => path === p || (!exact && p !== "/" && path.startsWith(p + "/"));
const paths = (r: RouteDef) => [r.path, ...(r.also || [])];

/** True when `path` belongs to this route. */
export const routeOn = (r: RouteDef, path: string) => paths(r).some((p) => hit(p, path, r.exact));

/** The route with the longest matching path. */
export function routeFor(path: string): RouteDef | undefined {
  let best: RouteDef | undefined;
  let len = -1;
  for (const r of ROUTES)
    for (const p of paths(r)) {
      const n = p === r.path ? p.length : p.length - 0.5;
      if (hit(p, path, r.exact) && n > len) (best = r), (len = n);
    }
  return best;
}

/** True for the Settings pages and the Advanced pages the Settings menu lists. */
export function inSettings(path: string): boolean {
  const r = routeFor(path);
  if (!r) return false;
  return r.group === "settings" || r.path === "/settings" || r.path === "/m" || ROUTES.some((t) => t.group === "tool" && routeOn(t, path));
}

/** Where the phone back link goes, or null on the Settings index and outside Settings. */
export function backOf(path: string): { to: string; label: string } | null {
  if (!inSettings(path) || path === "/settings" || path === "/more") return null;
  return routeFor(path)?.path === "/m" ? { to: "/settings/machines", label: "Machines" } : { to: "/settings", label: "Settings" };
}

export const titleOf = (path: string) => routeFor(path)?.title || "agent-monitor";
export const inGroup = (g: RouteGroup) => ROUTES.filter((r) => r.group === g);
export const chordRoute = (key: string) => ROUTES.find((r) => r.key === key);
