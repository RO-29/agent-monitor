// Settings → MCP servers: the MCP servers of each agent CLI, and a button that starts a sign-in on this Mac.
import { useEffect, useState } from "react";
import { req } from "../../api/orch";
import { ApiError } from "../../api/client";
import { fmtAgo } from "../../../lib/format";
import { SettingsTabs } from "./Tabs";
import "../../styles/settings.css";
import "../../styles/p6.css";

interface McpServer {
  name: string;
  transport?: string;
  host?: string;
  scope?: string;
  state: "ok" | "needs-auth" | "failed" | "unknown";
  raw?: string;
}
interface McpGroup {
  agent: string;
  profile?: string;
  servers: McpServer[];
  at: number;
  refreshing?: boolean;
  error?: string;
}

const AGENT: Record<string, string> = { claude: "Claude Code", codex: "Codex", cursor: "Cursor Agent", opencode: "OpenCode", pi: "Pi" };
const STATE: Record<string, [string, string]> = { ok: ["ok", "Connected"], "needs-auth": ["need", "Needs sign-in"], failed: ["er", "Failed"], unknown: ["t", "Unknown"] };

const msgOf = (e: unknown) =>
  e instanceof ApiError && e.status === 403 ? "This device can only view. Starting a sign-in needs a device with control access." : e instanceof Error ? e.message : String(e);

export default function McpServers() {
  const [groups, setGroups] = useState<McpGroup[] | null>(null);
  const [err, setErr] = useState("");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState("");
  const load = (refresh = false) =>
    req<{ groups: McpGroup[] }>("GET", "/api/mcp/servers" + (refresh ? "?refresh=1" : ""))
      .then((r) => (setGroups(r.groups || []), setErr("")))
      .catch((e) => setErr(e instanceof ApiError && e.status === 403 ? "This device may not see MCP servers." : msgOf(e)));
  const waiting = !!groups?.some((g) => g.refreshing);
  useEffect(() => {
    void load();
  }, []);
  useEffect(() => {
    if (!waiting) return;
    const t = window.setTimeout(() => void load(), 2000);
    return () => window.clearTimeout(t);
  }, [waiting, groups]);

  const signIn = async (g: McpGroup, s: McpServer) => {
    const key = g.agent + "|" + (g.profile || "") + "|" + s.name;
    setBusy(key);
    setNote("");
    try {
      await req("POST", "/api/mcp/servers/login", { agent: g.agent, profile: g.profile || "", server: s.name });
      setNote(`Sign-in started for ${s.name}. Its card opens at the bottom of the page: open the link there and finish the sign-in.`);
    } catch (e) {
      setErr(msgOf(e));
    } finally {
      setBusy("");
    }
  };

  return (
    <div className="view pad sx">
      <SettingsTabs />
      <div className="viewhead">
        <div>
          <h2>MCP servers</h2>
          <p>The MCP servers of each agent CLI on this Mac. A server that needs sign-in opens a card where you finish the sign-in, also from a phone.</p>
        </div>
        <button className="btn mcp-tap" disabled={waiting} onClick={() => void load(true)}>
          {waiting ? "Reading…" : "Refresh all"}
        </button>
      </div>
      <div className="sx-col">
        {err && <p className="err-t" role="alert">{err}</p>}
        {note && <div className="sx-banner" role="status">{note}</div>}
        {!groups && !err && <p className="sx-p">Loading…</p>}
        {groups && groups.length === 0 && <p className="sx-p">No agent CLI with MCP support is installed on this Mac.</p>}
        {groups?.map((g) => (
          <div className="ibox" key={g.agent + "|" + (g.profile || "")}>
            <div className="mcp-head sx-row">
              <h3 style={{ flex: 1 }}>
                {AGENT[g.agent] ?? g.agent}
                {g.profile ? ` · ${g.profile}` : ""}
              </h3>
              <span className="sx-p" style={{ margin: 0 }}>{g.refreshing ? "Reading…" : g.at ? `Read ${fmtAgo(g.at)}` : ""}</span>
            </div>
            {g.error && <p className="err-t">{g.error}</p>}
            {!g.refreshing && !g.error && g.servers.length === 0 && <p className="sx-p">No MCP servers configured.</p>}
            {g.servers.map((s) => {
              const [cls, label] = STATE[s.state] ?? STATE.unknown;
              const key = g.agent + "|" + (g.profile || "") + "|" + s.name;
              return (
                <div className="mcp-row" key={s.name}>
                  <div className="mcp-name">
                    <b>{s.name}</b>
                    <small>{[s.host || s.transport, s.scope, s.raw].filter(Boolean).join(" · ")}</small>
                  </div>
                  <span className={`chip ${cls}`}>{label}</span>
                  {s.transport !== "stdio" && (
                    <button className={`btn mcp-tap mcp-wide ${s.state === "needs-auth" ? "pri" : "ghost"}`} disabled={busy === key} onClick={() => void signIn(g, s)}>
                      {s.state === "needs-auth" ? "Sign in" : "Sign in again"}
                    </button>
                  )}
                </div>
              );
            })}
          </div>
        ))}
      </div>
    </div>
  );
}
