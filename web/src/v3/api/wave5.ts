// Wave 5 native-driving API client and display helpers (matches cmd/agent-monitor/wave5_api.go).
import { req } from "./orch";
import { ApiError } from "./client";
import type { AcpConfigOption, CursorGlassHookCaps, CursorPersistSession, ThreadCapabilities } from "./capabilities";
import type { Approval, DecideBody } from "./types";

const enc = encodeURIComponent;

// ── Claude daemon roster, Cowork, and deep links ──

export interface ClaudeDaemonWorker {
  id: string;
  sessionId?: string;
  pid?: number;
  replPid?: number;
  supervisorPid?: number;
  cwd?: string;
  name?: string;
  status?: string;
  version?: string;
  startedAt?: number;
  updatedAt?: number;
  ptySockPath?: string;
  claimSockPath?: string;
  messagingSocketPath?: string;
  pendingRespawn?: boolean;
  daemonDir?: string;
  rosterPath?: string;
  rosterVersion?: number;
  alive?: boolean;
  supervisorAlive?: boolean;
  ptySockExists?: boolean;
  claimSockExists?: boolean;
  messagingSockExists?: boolean;
}

export interface ClaudeDaemonRosterResponse {
  workers: ClaudeDaemonWorker[];
  count: number;
}

export interface ClaudeCoworkSession {
  sessionId: string;
  cliSessionId?: string;
  accountId?: string;
  orgId?: string;
  recordPath?: string;
  title?: string;
  initialMessage?: string;
  model?: string;
  permissionMode?: string;
  sessionType?: string;
  cwd?: string;
  selectedFolders?: string[];
  lifecycleState?: string;
  isArchived?: boolean;
  isStarred?: boolean;
  createdAt?: number;
  lastActivityAt?: number;
  lastEventAt?: number;
  lastEventType?: string;
  lastToolName?: string;
  lastSnippet?: string;
  status?: string;
}

export interface ClaudeCodeTabExtras {
  waitingInput?: unknown[];
  limitHeld?: unknown[];
  worktrees?: unknown[];
  worktreeSchemaVersion?: number;
}

export interface ClaudeCoworkResponse {
  sessions: ClaudeCoworkSession[];
  count: number;
  codeTabExtras?: ClaudeCodeTabExtras;
}

export type ClaudeDeepLinkKind = "resume" | "code-needs-input" | "code-continue" | "code-new" | "cowork-new";

export interface ClaudeDeepLinkBody {
  kind: ClaudeDeepLinkKind;
  sessionId?: string;
  folder?: string;
  prompt?: string;
  open: boolean;
}

// ── Codex hooks, desktop wake, and bridge ──

export interface CodexHooksStatus {
  path?: string;
  exists?: boolean;
  validJson?: boolean;
  installed?: boolean;
  permissionRequest?: boolean;
  stop?: boolean;
  subagentStop?: boolean;
  lifecycleEvents?: Record<string, boolean>;
  events?: Record<string, boolean>;
  missingRequired?: string[];
  error?: string;
}

export interface CodexHookPendingPermission {
  id: string;
  sessionId?: string;
  cwd?: string;
  toolName?: string;
  summary?: string;
  toolInput?: unknown;
  createdAt?: number;
}

export interface CodexHookSessionState {
  sessionId: string;
  state?: string;
  lastEvent?: string;
  lastTool?: string;
  lastTurnId?: string;
  cwd?: string;
  model?: string;
  permissionMode?: string;
  compacting?: boolean;
  activeSubagents?: string[];
  pendingApprovals?: number;
  consecutiveFollowups?: number;
  startedAt?: number;
  updatedAt?: number;
}

export interface CodexBridgeMetadata {
  pid: number;
  childPid?: number;
  socketPath: string;
  realBin?: string;
  cwd?: string;
  startedAt?: number;
  threadId?: string;
}

export interface CodexBridgePendingApproval {
  key?: string;
  requestId: unknown;
  method?: string;
  threadId?: string;
  turnId?: string;
  params?: Record<string, unknown>;
  createdAt?: number;
}

export interface CodexBridgeStatus {
  pid: number;
  childPid?: number;
  socketPath: string;
  realBin?: string;
  startedAt?: number;
  threadId?: string;
  activeTurnId?: string;
  pendingApprovals?: CodexBridgePendingApproval[];
}

export interface CodexBridgeEntry {
  meta: CodexBridgeMetadata;
  status?: CodexBridgeStatus;
  error?: string;
}

export interface CodexHooksStatusResponse {
  hooks: CodexHooksStatus;
  pendingCount: number;
  pending: CodexHookPendingPermission[];
  sessions: CodexHookSessionState[];
  bridges: CodexBridgeMetadata[];
}

export interface CodexBridgeStatusResponse {
  bridgeDir: string;
  bridges: CodexBridgeEntry[];
  count: number;
}

// ── Cursor daemon ──

export interface CursorDaemonCapabilities {
  methodCount?: number;
  hasQueueControls?: boolean;
  hasBasicQueueControls?: boolean;
  hasWatchTurns?: boolean;
  hasWatchTurnLifecycle?: boolean;
  hasMemoryService?: boolean;
  hasStopOnStdinClose?: boolean;
  hasEnableProposal?: boolean;
  supportsGrokBuildApiKey?: boolean;
  supportsCursorApiKey?: boolean;
}

export interface CursorDaemonRuntime {
  appName?: string;
  appBundlePath?: string;
  version?: string;
  nodePath?: string;
  daemonScriptPath?: string;
  capabilities?: CursorDaemonCapabilities;
}

export interface CursorDaemonDiscoveredSocket {
  socketPath: string;
  metaPath?: string;
  pid?: number;
  source?: string;
  reachable?: boolean;
  capabilities?: CursorDaemonCapabilities;
}

export interface CursorDaemonStatusResponse {
  runtime?: CursorDaemonRuntime;
  discoveredSockets?: CursorDaemonDiscoveredSocket[];
  running: boolean;
  managedSocket?: string;
  daemonInfo?: Record<string, unknown>;
  capabilities?: CursorDaemonCapabilities;
  pendingInteractionsCount?: number;
  persistSessions?: CursorPersistSession[];
  glassHooks?: CursorGlassHookCaps;
}

export interface CursorDaemonSession {
  sessionId?: string;
  status?: string;
  title?: string;
  modelId?: string;
  createdAt?: string;
  updatedAt?: string;
  workspace?: { local?: { path?: string } };
}

export interface CursorDaemonQueueTurn {
  turnId?: string;
  action?: unknown;
}

export interface CursorDaemonQueueResponse {
  sessionId: string;
  turns: CursorDaemonQueueTurn[];
}

export interface CursorDaemonPendingInteraction {
  interactionId: string;
  turnId?: string;
  interactionQuery?: {
    id?: number;
    askQuestionInteractionQuery?: unknown;
    createPlanRequestQuery?: { args?: { planUri?: string }; toolCallId?: string };
    switchModeRequestQuery?: unknown;
    mcpAuthRequestQuery?: unknown;
    webSearchRequestQuery?: unknown;
    webFetchRequestQuery?: unknown;
  };
  execApproval?: { operation?: unknown; offeredAllowlistEntries?: string[] };
  mcpElicitation?: { serverName?: string; toolName?: string; elicitation?: unknown };
}

export interface CursorDaemonInteractionsResponse {
  bySession?: Record<string, CursorDaemonPendingInteraction[]>;
  pending?: { sessionId: string; kind: string; interaction: CursorDaemonPendingInteraction }[];
  count?: number;
}

export interface CursorDaemonAskAnswer {
  questionId: string;
  selectedOptionIds?: string[];
  freeformText?: string;
}

export interface CursorDaemonRespondBody {
  socketPath?: string;
  sessionId: string;
  interactionId: string;
  kind?: "ask_question" | "create_plan" | "switch_mode" | "mcp_auth" | "web_search" | "web_fetch" | "mcp_elicitation" | "exec_approval";
  queryId?: number;
  approved?: boolean;
  reason?: string;
  planUri?: string;
  answers?: CursorDaemonAskAnswer[];
  allowlist?: string[];
  response?: Record<string, unknown>;
  execApprovalResult?: { approved?: boolean; reason?: string; allowlistEntries?: string[] };
  mcpElicitationResponse?: { action: "ACTION_ACCEPT" | "ACTION_DECLINE" | "ACTION_CANCEL"; content?: unknown };
}

export interface CursorDaemonRespondResponse {
  ok: boolean;
  result?: { status?: string };
  status?: string;
}

export interface CursorDaemonRestoreResult {
  paths?: string[];
  turnInProgress?: boolean;
  importedTurnCount?: number;
  preDaemonCoveredPaths?: string[];
  importedHeadIntact?: boolean;
}

// ── OpenCode P1 ──

export interface OpenCodeDiff {
  file: string;
  before?: string;
  after?: string;
  additions?: number;
  deletions?: number;
}

export interface OpenCodeTodo {
  id?: string;
  content: string;
  status?: string;
  priority?: string;
}

export type OpenCodeStatusValue = string | { type?: string } | null | undefined;

export interface OpenCodeChild {
  id: string;
  slug?: string;
  projectID?: string;
  directory?: string;
  parentID?: string;
  title?: string;
  version?: string;
  status?: OpenCodeStatusValue;
  time?: { created?: number; updated?: number };
}

// ── Wave 5 aggregate capabilities ──

export interface Wave5CapabilitiesResponse {
  claude?: {
    udsLiveSessions?: number;
    udsReadyCount?: number;
    daemonWorkersCount?: number;
    coworkSessionCount?: number;
    deepLinksSupported?: boolean;
  };
  codex?: {
    hooks?: CodexHooksStatus;
    pendingHookPermissions?: number;
    liveHookSessions?: number;
    bridgesCount?: number;
    wakeSupported?: boolean;
  };
  cursor?: {
    daemonRunning?: boolean;
    runtime?: CursorDaemonRuntime;
    daemonCapabilities?: CursorDaemonCapabilities;
    pendingInteractionsCount?: number;
    persistSessions?: CursorPersistSession[];
    glassHooks?: CursorGlassHookCaps;
  };
  opencode?: { sseEvents?: string[]; endpoints?: string[] };
  pi?: { watchedCommands?: string[]; watchedEvents?: string[]; drivenRpcCommands?: string[] };
}

export type PiSessionAction =
  | "clone"
  | "new-session"
  | "name"
  | "bash"
  | "steering-mode"
  | "follow-up-mode"
  | "auto-compaction"
  | "auto-retry"
  | "command"
  | "steer"
  | "follow_up"
  | "abort"
  | "compact"
  | "set_model"
  | "set_thinking_level"
  | "set_session_name";

export const wave5Api = {
  capabilities: () => req<Wave5CapabilitiesResponse>("GET", "/api/wave5/capabilities"),

  // Claude
  claudeDaemonRoster: () => req<ClaudeDaemonRosterResponse>("GET", "/api/claude/daemon-roster"),
  claudeCowork: () => req<ClaudeCoworkResponse>("GET", "/api/claude/cowork"),
  claudeDeeplink: (body: ClaudeDeepLinkBody) =>
    req<{ ok: boolean; url: string; opened: boolean }>("POST", "/api/claude/deeplink", body),

  // Codex
  codexHooksStatus: () => req<CodexHooksStatusResponse>("GET", "/api/codex-hooks/status"),
  codexHooksResolve: (body: { id: string; allow: boolean; message?: string }) =>
    req<{ ok: boolean; id: string; allow: boolean }>("POST", "/api/codex-hooks/resolve", body),
  codexHooksQueueFollowup: (body: { sessionId: string; prompt: string }) =>
    req<{ ok: boolean; sessionId: string; queued: number }>("POST", "/api/codex-hooks/followup", body),
  codexHooksClearFollowup: (sessionId: string) =>
    req<{ ok: boolean; sessionId: string }>("DELETE", `/api/codex-hooks/followup?sessionId=${enc(sessionId)}`),
  codexDesktopWake: (body: { threadId: string; message: string }) =>
    req<{ ok: boolean; threadId: string; transport?: string }>("POST", "/api/codex-desktop/wake", body),
  codexBridgeStatus: () => req<CodexBridgeStatusResponse>("GET", "/api/codex-bridge/status"),
  codexBridgeAction: (body: {
    socketPath: string;
    action: "steer" | "interrupt" | "resolve_approval" | "rpc";
    threadId?: string;
    turnId?: string;
    expectedTurnId?: string;
    text?: string;
    requestId?: unknown;
    decision?: string;
    allow?: boolean;
    result?: unknown;
    method?: string;
    params?: unknown;
  }) => req<Record<string, unknown>>("POST", "/api/codex-bridge/action", body),

  // Cursor Daemon
  cursorDaemonStatus: (probe = true) =>
    req<CursorDaemonStatusResponse>("GET", `/api/cursor-daemon/status${probe ? "" : "?probe=0"}`),
  cursorDaemonStart: (body?: Record<string, unknown>) =>
    req<{ ok: boolean; running: boolean; socketPath?: string; capabilities?: CursorDaemonCapabilities }>(
      "POST",
      "/api/cursor-daemon/start",
      body || {},
    ),
  cursorDaemonStop: () => req<{ ok: boolean; running: boolean }>("POST", "/api/cursor-daemon/stop", {}),
  cursorDaemonSessions: () =>
    req<{ sessions: CursorDaemonSession[]; models?: unknown[] }>("GET", "/api/cursor-daemon/sessions"),
  cursorDaemonSessionAction: (body: {
    action: "create" | "fork" | "set_title" | "delete";
    socketPath?: string;
    sessionId?: string;
    sourceSessionId?: string;
    title?: string;
    workspacePath?: string;
    model?: string;
    mode?: string;
  }) => req<Record<string, unknown>>("POST", "/api/cursor-daemon/sessions", body),
  cursorDaemonSend: (body: {
    action?: "send" | "interrupt";
    socketPath?: string;
    sessionId: string;
    message?: string;
    turnId?: string;
    mode?: string;
    model?: string;
  }) => req<{ ok: boolean; action?: string; result?: unknown; transport?: string }>("POST", "/api/cursor-daemon/send", body),
  cursorDaemonQueue: (sessionId: string) =>
    req<CursorDaemonQueueResponse>("GET", `/api/cursor-daemon/queue?sessionId=${enc(sessionId)}`),
  cursorDaemonQueueAction: (body: {
    action: "hold" | "cancel" | "reorder" | "edit";
    socketPath?: string;
    sessionId: string;
    turnId?: string;
    hold?: boolean;
    turnIds?: string[];
    text?: string;
    command?: string;
  }) => req<Record<string, unknown>>("POST", "/api/cursor-daemon/queue", body),
  cursorDaemonInteractions: (sessionId?: string) =>
    req<CursorDaemonInteractionsResponse>(
      "GET",
      `/api/cursor-daemon/interactions${sessionId ? `?sessionId=${enc(sessionId)}` : ""}`,
    ),
  cursorDaemonRespond: (body: CursorDaemonRespondBody) =>
    req<CursorDaemonRespondResponse>("POST", "/api/cursor-daemon/respond", body),
  cursorDaemonRestoreCheckpoints: (body: { socketPath?: string; sessionId: string; baseTurnCount: number; dryRun?: boolean }) =>
    req<{ ok: boolean; result?: CursorDaemonRestoreResult }>("POST", "/api/cursor-daemon/checkpoints/restore", body),

  // OpenCode P1
  opencodeVcs: (id?: string) => req<{ ok: boolean; vcs?: unknown }>("GET", `/api/opencode/vcs${id ? `?id=${enc(id)}` : ""}`),
  opencodeDiff: (id: string, messageId?: string) =>
    req<{ diffs: OpenCodeDiff[] }>("GET", `/api/opencode/session/${enc(id)}/diff${messageId ? `?messageId=${enc(messageId)}` : ""}`),
  opencodeTodo: (id: string) => req<{ todos: OpenCodeTodo[] }>("GET", `/api/opencode/session/${enc(id)}/todo`),
  opencodeChildren: (id: string) => req<{ children: OpenCodeChild[] }>("GET", `/api/opencode/session/${enc(id)}/children`),
  opencodeCommand: (id: string, body: { command: string; arguments?: string; agent?: string; model?: string; variant?: string }) =>
    req<{ ok: boolean; result?: unknown }>("POST", `/api/opencode/session/${enc(id)}/command`, body),
  opencodeRename: (id: string, title: string) =>
    req<{ ok: boolean; session?: unknown }>("PATCH", `/api/opencode/session/${enc(id)}`, { title }),
  opencodeDelete: (id: string) => req<{ ok: boolean; deleted?: string }>("DELETE", `/api/opencode/session/${enc(id)}`),

  // Pi P1
  piAction: (id: string, action: PiSessionAction, body?: Record<string, unknown>) =>
    req<Record<string, unknown>>("POST", `/api/pi/session/${enc(id)}/${enc(action)}`, body || {}),
};

// ── Display helpers ──

export interface TransportBadgeInfo {
  code: string;
  label: string;
  title: string;
  native: boolean;
}

const TRANSPORT_LABELS: Record<string, Omit<TransportBadgeInfo, "code">> = {
  "claude-uds": { label: "UDS Peer", title: "Claude Code UDS live status, control, and peer-agent messaging", native: true },
  "codex-bridge": { label: "Codex Bridge", title: "Live Codex JSON-RPC bridge", native: true },
  "codex-hooks": { label: "Codex Hooks", title: "Codex lifecycle hooks active", native: true },
  "codex-hooks-followup": { label: "Codex Hooks", title: "Queued via Codex Stop hook followup", native: true },
  "codex-desktop-wake": { label: "Codex Wake", title: "Delivered via Codex Desktop wake", native: true },
  "codex-desktop": { label: "Codex Desktop", title: "Codex Desktop thread", native: true },
  "cursor-daemon": { label: "Daemon RPC", title: "Cursor agent-host-daemon RPC", native: true },
  acp: { label: "ACP", title: "Driven over Agent Client Protocol", native: true },
  "pi-ext": { label: "Pi Ext", title: "Pi extension socket", native: true },
  "opencode-http": { label: "OpenCode HTTP", title: "OpenCode HTTP server", native: true },
  tmux: { label: "Terminal", title: "Delivered via tmux pane", native: false },
};

export function transportMeta(code?: string | null): TransportBadgeInfo | null {
  if (!code) return null;
  const k = code.trim().toLowerCase();
  if (!k) return null;
  const hit = TRANSPORT_LABELS[k];
  if (hit) return { code: k, ...hit };
  return { code: k, label: code, title: `Transport: ${code}`, native: k !== "tmux" };
}

export function resolveActiveTransport(opts: {
  agent: string;
  caps?: ThreadCapabilities | null;
  driven?: boolean;
  claudeUdsReady?: boolean;
  paneOk?: boolean;
}): TransportBadgeInfo | null {
  const w5 = opts.caps?.wave5;
  const agent = (opts.agent || "").toLowerCase();
  if (w5?.codexBridgeActive) return transportMeta("codex-bridge");
  if (w5?.codexHooksActive) return transportMeta("codex-hooks");
  if (w5?.cursorDaemonLive) return transportMeta("cursor-daemon");
  if (w5?.transports?.length) {
    for (const t of w5.transports) {
      if (t !== "tmux" && t !== "claude-uds") {
        const m = transportMeta(t);
        if (m) return m;
      }
    }
  }
  if (opts.driven) {
    if (agent === "cursor" || agent === "cursor-agent" || opts.caps?.kind === "acp") return transportMeta("acp");
    if (agent === "opencode") return transportMeta("opencode-http");
    if (agent === "pi") return transportMeta("pi-ext");
  }
  if (agent === "opencode" && opts.caps?.canSend) return transportMeta("opencode-http");
  if (agent === "pi" && opts.caps?.canSend) return transportMeta("pi-ext");
  if (opts.paneOk || (!opts.driven && agent === "claude" && opts.caps?.canSend && w5?.transports?.[0] === "tmux")) return transportMeta("tmux");
  return null;
}

const DAEMON_KIND_LABELS: Record<string, string> = {
  askQuestionInteractionQuery: "AskQuestion",
  createPlanRequestQuery: "CreatePlan",
  switchModeRequestQuery: "SwitchMode",
  mcpAuthRequestQuery: "McpAuth",
  execApproval: "ExecApproval",
  mcpElicitation: "McpElicitation",
};

export function approvalProviderLabel(a?: Approval | null): string | null {
  if (!a?.id) return null;
  if (a.id.startsWith("codex-hook:")) return "Codex Permission";
  if (a.id.startsWith("codex-bridge:")) return "Codex Bridge";
  if (a.id.startsWith("cursor-daemon:")) {
    const rawKind = typeof a.input?.kind === "string" ? a.input.kind : "";
    const sub = DAEMON_KIND_LABELS[rawKind] || a.toolName || "Interaction";
    return `Cursor Daemon: ${sub}`;
  }
  return null;
}

export interface PlanPhaseTodo {
  content: string;
  status?: string;
}

export interface PlanPhase {
  name: string;
  todos: PlanPhaseTodo[];
}

export function extractPlanMeta(input?: Record<string, unknown> | null): {
  isProject: boolean;
  planUri: string;
  phases: PlanPhase[];
} {
  if (!input) return { isProject: false, planUri: "", phases: [] };
  const isProject = input.isProject === true || input.is_project === true;
  const planUri =
    typeof input.planUri === "string"
      ? input.planUri.trim()
      : typeof input.plan_uri === "string"
        ? input.plan_uri.trim()
        : "";
  const rawPhases = Array.isArray(input.phases) ? input.phases : [];
  const phases: PlanPhase[] = [];
  for (const ph of rawPhases) {
    if (!ph || typeof ph !== "object") continue;
    const obj = ph as Record<string, unknown>;
    const name = typeof obj.name === "string" ? obj.name.trim() : typeof obj.title === "string" ? obj.title.trim() : "";
    const rawTodos = Array.isArray(obj.todos) ? obj.todos : [];
    const todos: PlanPhaseTodo[] = [];
    for (const td of rawTodos) {
      if (typeof td === "string" && td.trim()) {
        todos.push({ content: td.trim() });
      } else if (td && typeof td === "object") {
        const to = td as Record<string, unknown>;
        const content = typeof to.content === "string" ? to.content.trim() : typeof to.text === "string" ? to.text.trim() : "";
        const status = typeof to.status === "string" ? to.status.trim() : undefined;
        if (content) todos.push({ content, status });
      }
    }
    if (name || todos.length) phases.push({ name: name || `Phase ${phases.length + 1}`, todos });
  }
  return { isProject, planUri, phases };
}

export function parseAcpConfigChoices(opt: AcpConfigOption): { value: string; label: string }[] {
  const out: { value: string; label: string }[] = [];
  const seen = new Set<string>();
  const push = (val: string, lbl?: string) => {
    const v = val.trim();
    if (!v || seen.has(v)) return;
    seen.add(v);
    out.push({ value: v, label: (lbl || v).trim() });
  };
  const raw = opt.options;
  if (Array.isArray(raw)) {
    for (const item of raw) {
      if (typeof item === "string") {
        push(item, item);
      } else if (item && typeof item === "object") {
        const o = item as Record<string, unknown>;
        if (Array.isArray(o.options)) {
          for (const sub of o.options) {
            if (typeof sub === "string") push(sub, sub);
            else if (sub && typeof sub === "object") {
              const so = sub as Record<string, unknown>;
              const v = String(so.value ?? so.id ?? "");
              const l = String(so.name ?? so.label ?? v);
              push(v, l);
            }
          }
        } else {
          const v = String(o.value ?? o.id ?? "");
          const l = String(o.name ?? o.label ?? v);
          push(v, l);
        }
      }
    }
  }
  const cur = (opt.currentValue || opt.value || "").trim();
  if (cur && !seen.has(cur)) out.unshift({ value: cur, label: cur });
  return out;
}

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const CLAUDE_LOCAL_ID_RE = /^local_[A-Za-z0-9_-]{1,64}$/;

// Matches BuildClaudeDeepLink validation in claude_cowork.go.
export function buildClaudeDeepLink(opts: {
  sessionId?: string;
  folder?: string;
  needsInput?: boolean;
  open: boolean;
}): ClaudeDeepLinkBody {
  const raw = (opts.sessionId || "").trim();
  const bare = raw.includes(":") ? raw.slice(raw.indexOf(":") + 1) : raw;
  const isUuid = UUID_RE.test(bare);
  const isLocal = CLAUDE_LOCAL_ID_RE.test(bare);
  const folder = (opts.folder || "").trim() || undefined;
  if (opts.needsInput) {
    return {
      kind: "code-needs-input",
      sessionId: isUuid || isLocal ? bare : undefined,
      folder,
      open: opts.open,
    };
  }
  if (isUuid) return { kind: "resume", sessionId: bare, folder, open: opts.open };
  if (isLocal) return { kind: "code-continue", sessionId: bare, folder, open: opts.open };
  return { kind: "code-continue", sessionId: "last", folder, open: opts.open };
}

export function formatOpenCodeStatus(status?: OpenCodeStatusValue): string {
  if (!status) return "";
  if (typeof status === "string") return status.trim();
  if (typeof status === "object" && typeof status.type === "string") return status.type.trim();
  return "";
}

export function isWave5ApprovalId(id: string): boolean {
  return id.startsWith("codex-hook:") || id.startsWith("codex-bridge:") || id.startsWith("cursor-daemon:");
}

export function parseCodexHookApprovalId(id: string): string | null {
  if (!id.startsWith("codex-hook:")) return null;
  const rest = id.slice("codex-hook:".length);
  return rest || null;
}

export function parseCodexBridgeApprovalId(id: string): { pid: number; reqKey: string } | null {
  if (!id.startsWith("codex-bridge:")) return null;
  const rest = id.slice("codex-bridge:".length);
  const idx = rest.indexOf(":");
  if (idx <= 0 || idx >= rest.length - 1) return null;
  const pid = Number.parseInt(rest.slice(0, idx), 10);
  if (!Number.isFinite(pid) || pid <= 0) return null;
  return { pid, reqKey: rest.slice(idx + 1) };
}

export function codexBridgeIdKey(raw: unknown): string {
  if (typeof raw === "string") return `s:${raw}`;
  if (typeof raw === "number") return `n:${raw}`;
  if (raw === undefined || raw === null) return "";
  return `r:${JSON.stringify(raw)}`;
}

export function parseCursorDaemonApprovalId(id: string): { sessionId: string; interactionId: string } | null {
  if (!id.startsWith("cursor-daemon:")) return null;
  const rest = id.slice("cursor-daemon:".length);
  const idx = rest.indexOf(":");
  if (idx <= 0 || idx >= rest.length - 1) return null;
  return { sessionId: rest.slice(0, idx), interactionId: rest.slice(idx + 1) };
}

export function classifyCursorDaemonStatus(status?: string | null): "accepted" | "elsewhere" | "rejected" {
  const s = (status || "").trim();
  if (s === "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ACCEPTED") return "accepted";
  if (s === "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ALREADY_RESOLVED" || s === "AGENT_HOST_INTERACTION_RESPONSE_STATUS_NOT_FOUND") {
    return "elsewhere";
  }
  return "rejected";
}

function pendingInteractionKind(it: CursorDaemonPendingInteraction, flatKind?: string): string {
  if (flatKind) return flatKind;
  if (it.execApproval) return "execApproval";
  if (it.mcpElicitation) return "mcpElicitation";
  const q = it.interactionQuery;
  if (!q) return "";
  if (q.askQuestionInteractionQuery) return "askQuestionInteractionQuery";
  if (q.createPlanRequestQuery) return "createPlanRequestQuery";
  if (q.switchModeRequestQuery) return "switchModeRequestQuery";
  if (q.mcpAuthRequestQuery) return "mcpAuthRequestQuery";
  if (q.webSearchRequestQuery) return "webSearchRequestQuery";
  if (q.webFetchRequestQuery) return "webFetchRequestQuery";
  return "";
}

// Routes Wave 5 approvals over JSON-body endpoints so slash-containing IDs and structured answers stay intact.
export async function resolveWave5Approval(
  id: string,
  body: DecideBody,
  opts?: { cursorAnswers?: CursorDaemonAskAnswer[]; planUri?: string },
): Promise<"ok" | "elsewhere"> {
  const allow = body.behavior === "allow";

  const hookId = parseCodexHookApprovalId(id);
  if (hookId) {
    try {
      await wave5Api.codexHooksResolve({ id: hookId, allow, message: body.message });
      return "ok";
    } catch (e) {
      if (e instanceof ApiError && e.status === 404 && /codex hook permission request not found/i.test(e.message)) {
        return "elsewhere";
      }
      throw e;
    }
  }

  const bridge = parseCodexBridgeApprovalId(id);
  if (bridge) {
    const st = await wave5Api.codexBridgeStatus();
    for (const entry of st.bridges || []) {
      if (entry.meta?.pid !== bridge.pid || !entry.status) continue;
      for (const ap of entry.status.pendingApprovals || []) {
        const key = ap.key || codexBridgeIdKey(ap.requestId);
        if (key !== bridge.reqKey) continue;
        await wave5Api.codexBridgeAction({
          socketPath: entry.meta.socketPath,
          action: "resolve_approval",
          requestId: ap.requestId,
          decision: allow ? "accept" : "decline",
        });
        return "ok";
      }
    }
    return "elsewhere";
  }

  const cursor = parseCursorDaemonApprovalId(id);
  if (cursor) {
    const list = await wave5Api.cursorDaemonInteractions(cursor.sessionId);
    const flatHit = (list.pending || []).find(
      (p) => p.sessionId === cursor.sessionId && p.interaction?.interactionId === cursor.interactionId,
    );
    const match =
      flatHit?.interaction ||
      (list.bySession?.[cursor.sessionId] || []).find((it) => it.interactionId === cursor.interactionId);
    if (!match) return "elsewhere";

    const rawKind = pendingInteractionKind(match, flatHit?.kind);
    const queryId = match.interactionQuery?.id;
    let payload: CursorDaemonRespondBody;

    if (rawKind === "askQuestionInteractionQuery") {
      if (allow) {
        const answers: CursorDaemonAskAnswer[] =
          opts?.cursorAnswers ||
          Object.entries(body.answers || {}).map(([questionId, freeformText]) => ({ questionId, freeformText }));
        payload = {
          sessionId: cursor.sessionId,
          interactionId: cursor.interactionId,
          kind: "ask_question",
          queryId,
          approved: true,
          answers,
        };
      } else {
        payload = {
          sessionId: cursor.sessionId,
          interactionId: cursor.interactionId,
          queryId,
          response: {
            id: queryId,
            askQuestionInteractionResponse: {
              result: { rejected: { reason: body.message || "The user declined to answer." } },
            },
          },
        };
      }
    } else if (rawKind === "createPlanRequestQuery") {
      const planUri =
        opts?.planUri ||
        (typeof body.updatedInput?.planUri === "string" ? body.updatedInput.planUri : "") ||
        match.interactionQuery?.createPlanRequestQuery?.args?.planUri ||
        undefined;
      payload = {
        sessionId: cursor.sessionId,
        interactionId: cursor.interactionId,
        kind: "create_plan",
        queryId,
        approved: allow,
        planUri: allow ? planUri : undefined,
        reason: allow ? undefined : body.message || "User rejected plan",
      };
    } else if (rawKind === "switchModeRequestQuery") {
      payload = {
        sessionId: cursor.sessionId,
        interactionId: cursor.interactionId,
        kind: "switch_mode",
        queryId,
        approved: allow,
        reason: allow ? undefined : body.message || "User rejected mode switch",
      };
    } else if (rawKind === "mcpAuthRequestQuery") {
      payload = {
        sessionId: cursor.sessionId,
        interactionId: cursor.interactionId,
        kind: "mcp_auth",
        queryId,
        approved: allow,
        reason: allow ? undefined : body.message || "User rejected MCP auth",
      };
    } else if (rawKind === "webSearchRequestQuery") {
      payload = {
        sessionId: cursor.sessionId,
        interactionId: cursor.interactionId,
        kind: "web_search",
        queryId,
        approved: allow,
        reason: allow ? undefined : body.message || "User rejected web search",
      };
    } else if (rawKind === "webFetchRequestQuery") {
      payload = {
        sessionId: cursor.sessionId,
        interactionId: cursor.interactionId,
        kind: "web_fetch",
        queryId,
        approved: allow,
        reason: allow ? undefined : body.message || "User rejected web fetch",
      };
    } else if (rawKind === "mcpElicitation") {
      payload = {
        sessionId: cursor.sessionId,
        interactionId: cursor.interactionId,
        mcpElicitationResponse: { action: allow ? "ACTION_ACCEPT" : "ACTION_DECLINE" },
      };
    } else {
      payload = {
        sessionId: cursor.sessionId,
        interactionId: cursor.interactionId,
        kind: "exec_approval",
        approved: allow,
        reason: body.message,
        allowlist: allow && body.always ? match.execApproval?.offeredAllowlistEntries : undefined,
      };
    }

    try {
      const res = await wave5Api.cursorDaemonRespond(payload);
      const status = res?.result?.status ?? res?.status;
      const verdict = classifyCursorDaemonStatus(status);
      if (verdict === "accepted") return "ok";
      if (verdict === "elsewhere") return "elsewhere";
      throw new Error(`Cursor daemon did not accept response (${status || "unspecified"})`);
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) return "elsewhere";
      throw e;
    }
  }

  throw new Error(`Unsupported Wave 5 approval id: ${id}`);
}
