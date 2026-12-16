// New thread: folder, agent, where it runs (a tmux terminal or headless), the fields that apply, prompt.
import { clearSent, useDraft } from "../../../lib/draft";
import { useDocTitle } from "../../../lib/title";
import { useEffect, useId, useMemo, useRef, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { ApiError } from "../../api/client";
import { showToast } from "../../../app/toast";
import { projectName } from "../../../lib/format";
import { agentCls, agentLabel, createThread, modelsOf, toMs, useAgents, useOrch, type OAgent, type OAgentInfo, type OApprovalPolicy, type OChildSpec, type OPermissionMode, type ORootWorkspace, type OSandbox, type OWhere, type OWorkspace, useClaudeProfiles, probeModel, type ClaudeModel, type OModel } from "../../api/orch";
import { useV3 } from "../../live";
import { PERM_MODES, permModeLabel } from "./rows";
import { tplVars as varsOf, tplWhere, p7, type OTemplate } from "../../api/p7";
import { TERM_AGENTS, TermStarting, useTermStart } from "./TermStart";
import { Composer, useAttachments } from "./Composer";
import { IconBtn } from "../../components/ui";
import { startCompare } from "../../api/compare";
import { ListShowBtn } from "./barToggles";
import { onTitlebarDoubleClick, onTitlebarMouseDown } from "../../macDrag";
import "../../styles/newthread.css";

/** Folders of recent watched and driven threads, newest first. */
export function useRecentFolders(n = 12): string[] {
  const orch = useOrch();
  const v = useV3();
  return useMemo(() => {
    const seen = new Map<string, number>();
    for (const t of v.threads) if (t.cwd) seen.set(t.cwd, Math.max(seen.get(t.cwd) || 0, t.lastAt));
    for (const t of orch.threads.values()) if (t.cwd) seen.set(t.cwd, Math.max(seen.get(t.cwd) || 0, toMs(t.updatedAt)));
    return [...seen.entries()].sort((a, b) => b[1] - a[1]).map(([c]) => c).slice(0, n);
  }, [v.threads, orch.threads, n]);
}

/** Fills {{cwd}}, {{date}} and free variables; {{branch}} stays for the agent to read. */
export function fillVars(prompt: string, vars: Record<string, string>): string {
  return prompt.replace(/\{\{\s*([\w-]+)\s*\}\}/g, (m, k: string) => vars[k] || (k === "branch" ? "the current branch" : m));
}

export interface FanRow {
  key: number;
  title: string;
  prompt: string;
  agent: OAgent;
  workspace: OWorkspace;
  model: string;
}
let fanKey = 0;
export const newFan = (agent: OAgent = "claude"): FanRow => ({ key: ++fanKey, title: "", prompt: "", agent, workspace: "shared", model: "" });
const MAX_FAN = 8;
const MAX_PAR = 4;
interface ParRow {
  agent: OAgent;
  model: string;
}
// ACP agents get the two modes that make sense without Claude's plan and auto modes.
export const ACP_MODES = PERM_MODES.filter((m) => m.key === "manual" || m.key === "acceptEdits");
export const OPENCODE_MODES: { key: "build" | "plan"; label: string; hint: string }[] = [
  { key: "build", label: "Build", hint: "OpenCode runs with full build and edit tools." },
  { key: "plan", label: "Plan", hint: "OpenCode reads and plans without editing files." },
];
type NewThreadPerm = OPermissionMode | "build";
export const kindOf = (id: string, agents: OAgentInfo[]) => agents.find((a) => a.id === id)?.kind || (id === "claude" || id === "codex" ? id : "acp");
export const agentSub = (a: OAgentInfo) => (!a.installed ? (a.hint ? `Not installed. Run: ${a.hint}` : "Not installed on this Mac") : a.kind === "codex" || a.kind === "claude" ? "Terminal or headless" : "Headless only");
export const agentVersion = (a: OAgentInfo) => (a.installed && a.version ? `v${a.version.replace(/^v/, "")}` : "");

interface FormSig {
  agent: string;
  kind: string;
  prompt: string;
  model: string;
  sandbox: OSandbox;
  perm: NewThreadPerm;
  wspace: ORootWorkspace;
  fan: FanRow[];
  where: OWhere;
}
/** Every field that changes what runs; fields that do not apply to the agent kind are left out. */
function sigOf(f: FormSig): string {
  const mode =
    f.kind === "codex"
      ? f.sandbox
      : f.agent === "opencode"
        ? f.perm === "plan"
          ? "plan"
          : "build"
        : f.kind === "acp"
          ? f.perm === "acceptEdits"
            ? "acceptEdits"
            : "manual"
          : f.perm === "build"
            ? "manual"
            : f.perm;
  return JSON.stringify([
    f.agent,
    f.prompt,
    f.model.trim(),
    mode,
    f.where,
    f.where === "terminal" ? "" : f.wspace,
    f.fan.map((r) => [r.agent, r.title, r.prompt, r.workspace, r.model.trim()]),
  ]);
}

export function toSpec(r: FanRow): OChildSpec {
  const prompt = r.prompt.trim();
  const title = r.title.trim() || prompt.split("\n")[0].slice(0, 80);
  const base = { title, prompt, agent: r.agent, workspace: r.workspace, model: r.model.trim() || undefined };
  return r.agent === "codex" ? { ...base, sandbox: r.workspace === "read-only" ? "read-only" : "workspace-write" } : base;
}

/** Check results per login and model, with the running progress line; halt ends the loop after the current probe. */
export function useModelChecks(login?: string) {
  const [checked, setChecked] = useState<Record<string, string>>({});
  const [prog, setProg] = useState("");
  const stop = useRef(false);
  const check = async (ids: string[]) => {
    stop.current = false;
    for (const [i, id] of ids.entries()) {
      if (stop.current) break;
      setProg(`Checking ${i + 1} of ${ids.length}: ${id}`);
      try {
        const r = await probeModel(login || "", id);
        setChecked((c) => ({ ...c, [`${login || ""}|${id}`]: r.status }));
        if (r.status === "limited") {
          setProg("Usage limit reached. Stopped.");
          return;
        }
      } catch (e) {
        setProg(e instanceof Error ? e.message : "Check failed");
        return;
      }
    }
    setProg("");
  };
  return { checked, prog, check, halt: () => void (stop.current = true) };
}
type ModelChecks = ReturnType<typeof useModelChecks>;

/** The Claude model list of one login: its own models, else the served list, else Opus and Sonnet. */
export function claudeModelList(served: OModel[], claudeModels?: ClaudeModel[]): OModel[] {
  return claudeModels?.length ? claudeModels.map((m) => ({ id: m.id, name: m.label })) : served.length ? served : [{ id: "opus", name: "Opus" }, { id: "sonnet", name: "Sonnet" }];
}

export function ModelPick({ agent, agents, value, onChange, full, claudeModels, login }: { agent: string; agents: OAgentInfo[]; value: string; onChange: (v: string) => void; full?: boolean; claudeModels?: ClaudeModel[]; login?: string }) {
  const [custom, setCustom] = useState(false);
  const mc = useModelChecks(login);
  const { checked, prog } = mc;
  const kind = kindOf(agent, agents);
  const cls = `inp${full ? " wfull" : ""}`;
  const listId = useId();
  const served = modelsOf(agents.find((a) => a.id === agent));
  if (kind !== "claude")
    return (
      <>
        <input className={cls} value={value} list={listId} placeholder={`${agentLabel(agent)} default`} aria-label="Model" onChange={(e) => onChange(e.target.value)} />
        <datalist id={listId}>
          {served.map((m) => (
            <option key={m.id} value={m.id}>
              {m.name || m.id}
            </option>
          ))}
        </datalist>
      </>
    );
  const models = claudeModelList(served, claudeModels);
  const typed = custom || (value !== "" && !models.some((m) => m.id === value));
  const stOf = (id: string) => checked[`${login || ""}|${id}`] || claudeModels?.find((m) => m.id === id)?.status;
  const shown = (m: OModel) => (m.name && m.name !== m.id && models.filter((x) => x.name === m.name).length > 1 ? `${m.name} (${m.id})` : m.name || m.id) + (stOf(m.id) === "denied" ? " (not available)" : stOf(m.id) === "verified" ? " ✓" : "");
  return (
    <>
      <select
        className={`${cls} nt-sel`}
        value={typed ? "\u0001custom" : value}
        aria-label="Model"
        onChange={(e) => {
          const c = e.target.value === "\u0001custom";
          setCustom(c);
          onChange(c ? "" : e.target.value);
        }}
      >
        <option value="">{agentLabel(agent)} default</option>
        {models.map((m) => (
          <option key={m.id} value={m.id}>
            {shown(m)}
          </option>
        ))}
        <option value={"\u0001custom"}>Custom…</option>
      </select>
      {typed && <input className={cls} value={value} placeholder="Model id" aria-label="Custom model id" onChange={(e) => onChange(e.target.value)} />}
      {claudeModels?.length ? (
        <span className="muted sm">
          <button className="btn sm" disabled={!!prog || !value} onClick={() => mc.check([value])}>Check</button>{" "}
          {prog ? <button className="btn sm" onClick={mc.halt}>Stop</button> : <button className="btn sm" onClick={() => mc.check(models.map((m) => m.id))}>Check all</button>}{" "}
          {prog || (value && stOf(value) ? `Status: ${stOf(value)}` : "")}
        </span>
      ) : null}
    </>
  );
}

export function FanRowEdit({ r, i, agents, onChange, onRemove }: { r: FanRow; i: number; agents: OAgentInfo[]; onChange: (r: FanRow) => void; onRemove: () => void }) {
  const set = (p: Partial<FanRow>) => onChange({ ...r, ...p });
  return (
    <div className="wfan-r" role="group" aria-label={`Subagent ${i + 1}`}>
      <div className="wfan-top">
        <span className="ix">{i + 1}</span>
        <input className="inp" value={r.title} placeholder="Title, for example Tests for the token flow" aria-label="Title" onChange={(e) => set({ title: e.target.value })} />
        <IconBtn icon="close" className="btn sm ghost wfan-x" label={`Remove subagent ${i + 1}`} title="Remove" onClick={onRemove} />
      </div>
      <textarea className="inp wfan-p" rows={2} value={r.prompt} placeholder="What this subagent does" aria-label="Prompt" onChange={(e) => set({ prompt: e.target.value })} />
      <div className="wfan-opts">
        <select className="inp nt-sel" value={r.agent} aria-label="Agent" onChange={(e) => set({ agent: e.target.value as OAgent, model: "" })}>
          {agents.map((a) => (
            <option key={a.id} value={a.id} disabled={!a.installed}>
              {a.name}
              {a.installed ? "" : " (not installed)"}
            </option>
          ))}
        </select>
        <select className="inp nt-sel" value={r.workspace} aria-label="Workspace" onChange={(e) => set({ workspace: e.target.value as OWorkspace })}>
          <option value="shared">Shared folder</option>
          <option value="worktree">Own worktree</option>
          <option value="read-only">Read only</option>
        </select>
        <ModelPick agent={r.agent} agents={agents} value={r.model} onChange={(model) => set({ model })} />
      </div>
    </div>
  );
}

const FolderIcon = () => (
  <svg className="nt-fi" viewBox="0 0 16 16" width="14" height="14" aria-hidden>
    <path d="M1.5 4.5a1 1 0 0 1 1-1h3.2l1.4 1.6h6.4a1 1 0 0 1 1 1v6.4a1 1 0 0 1-1 1h-11a1 1 0 0 1-1-1z" fill="none" stroke="currentColor" strokeWidth="1.3" strokeLinejoin="round" />
  </svg>
);
const Chevron = () => (
  <svg className="nt-chev" viewBox="0 0 10 10" width="10" height="10" aria-hidden>
    <path d="m2 3.5 3 3 3-3" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
  </svg>
);
const Tick = () => (
  <svg className="nt-tick" viewBox="0 0 12 12" width="12" height="12" aria-hidden>
    <path d="m2.5 6.4 2.3 2.3 4.7-5" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" />
  </svg>
);

/** A settings chip that opens one menu: a popover on desktop, a bottom sheet on a phone. */
function Pop({ id, open, setOpen, label, chip, title, disabled, end, children }: { id: string; open: string | null; setOpen: (v: string | null) => void; label: string; chip: React.ReactNode; title?: string; disabled?: boolean; end?: boolean; children: (close: () => void) => React.ReactNode }) {
  const on = open === id;
  const box = useRef<HTMLDivElement>(null);
  const close = () => setOpen(null);
  useEffect(() => {
    if (!on) return;
    const k = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      e.stopPropagation();
      setOpen(null);
    };
    document.addEventListener("keydown", k, true);
    const el = box.current;
    const coarse = window.matchMedia("(pointer:coarse)").matches;
    const f = el?.querySelector<HTMLElement>(coarse ? '[aria-checked="true"]' : '[data-af], [aria-checked="true"]') || el?.querySelector<HTMLElement>(".nt-opt:not(:disabled)");
    f?.focus({ preventScroll: true });
    return () => document.removeEventListener("keydown", k, true);
  }, [on, setOpen]);
  const arrows = (e: React.KeyboardEvent) => {
    if (e.key !== "ArrowDown" && e.key !== "ArrowUp") return;
    const opts = [...(box.current?.querySelectorAll<HTMLElement>(".nt-opt:not(:disabled)") || [])];
    const i = opts.indexOf(document.activeElement as HTMLElement);
    if (i < 0 && e.key === "ArrowUp") return;
    e.preventDefault();
    opts[(i + (e.key === "ArrowDown" ? 1 : opts.length - 1)) % opts.length]?.focus();
  };
  return (
    <span className="nt-pop">
      <button type="button" className={`nt-chip ${on ? "on" : ""}`} aria-haspopup="dialog" aria-expanded={on} aria-label={label} title={title || label} disabled={disabled} onClick={() => setOpen(on ? null : id)}>
        {chip}
        <Chevron />
      </button>
      {on && (
        <>
          <div className="nt-scrim" onClick={close} />
          <div ref={box} className={`nt-menu ${end ? "end" : ""}`} role="dialog" aria-label={label} onKeyDown={arrows}>
            <div className="nt-menu-h">
              <span>{label}</span>
              <button type="button" className="nt-menu-x" onClick={close} aria-label={`Close ${label}`}>
                Done
              </button>
            </div>
            <div className="nt-menu-b">{children(close)}</div>
          </div>
        </>
      )}
    </span>
  );
}

/** One choice in a menu: title, one quiet line, an optional note on the right, a tick when chosen. */
function Opt({ on, onPick, title, sub, note, disabled, tip, lead, af }: { on: boolean; onPick: () => void; title: React.ReactNode; sub?: React.ReactNode; note?: React.ReactNode; disabled?: boolean; tip?: string; lead?: React.ReactNode; af?: boolean }) {
  return (
    <button type="button" role="radio" aria-checked={on} className={`nt-opt ${on ? "on" : ""}`} disabled={disabled} title={tip} data-af={af ? "" : undefined} onClick={onPick}>
      {lead}
      <span className="nt-opt-t">
        <span className="nt-opt-n">{title}</span>
        {sub && <span className="nt-opt-s">{sub}</span>}
      </span>
      {note && <span className="nt-opt-note">{note}</span>}
      {on && <Tick />}
    </button>
  );
}

const home = (p: string) => p.replace(/^\/Users\/[^/]+/, "~");

function ModelBody({ agent, agents, value, onChange, claudeModels, login, mc, close }: { agent: string; agents: OAgentInfo[]; value: string; onChange: (v: string) => void; claudeModels?: ClaudeModel[]; login?: string; mc: ModelChecks; close: () => void }) {
  const [custom, setCustom] = useState(false);
  const kind = kindOf(agent, agents);
  const served = modelsOf(agents.find((a) => a.id === agent));
  const pick = (v: string) => {
    onChange(v);
    close();
  };
  if (kind !== "claude")
    return (
      <>
        <Opt on={value === ""} onPick={() => pick("")} title={`${agentLabel(agent)} default`} sub="Let the agent choose" />
        {served.map((m) => (
          <Opt key={m.id} on={value === m.id} onPick={() => pick(m.id)} title={m.name || m.id} sub={m.name && m.name !== m.id ? m.id : undefined} />
        ))}
        <label className="nt-fld">
          <span>{served.length ? "Another model" : "Model id"}</span>
          <input className="nt-inp" data-af value={served.some((m) => m.id === value) ? "" : value} placeholder={`${agentLabel(agent)} default`} aria-label="Model" onChange={(e) => onChange(e.target.value)} onKeyDown={(e) => e.key === "Enter" && close()} />
        </label>
      </>
    );
  const models = claudeModelList(served, claudeModels);
  const typed = custom || (value !== "" && !models.some((m) => m.id === value));
  const stOf = (id: string) => mc.checked[`${login || ""}|${id}`] || claudeModels?.find((m) => m.id === id)?.status;
  const st = value ? stOf(value) : undefined;
  return (
    <>
      <Opt on={value === "" && !typed} onPick={() => (setCustom(false), pick(""))} title={`${agentLabel(agent)} default`} sub="Let the agent choose" />
      {models.map((m) => {
        const s = stOf(m.id);
        return (
          <Opt
            key={m.id}
            on={value === m.id}
            onPick={() => (setCustom(false), pick(m.id))}
            title={m.name || m.id}
            sub={m.name && m.name !== m.id ? m.id : undefined}
            note={s === "verified" ? <span className="nt-mk ok">Verified</span> : s === "denied" ? <span className="nt-mk err">Not available</span> : undefined}
          />
        );
      })}
      <Opt on={typed} onPick={() => setCustom(true)} title="Custom…" sub="Type a model id" />
      {typed && (
        <label className="nt-fld">
          <span>Model id</span>
          <input className="nt-inp" data-af value={value} placeholder="Model id" aria-label="Custom model id" onChange={(e) => onChange(e.target.value)} onKeyDown={(e) => e.key === "Enter" && close()} />
        </label>
      )}
      {claudeModels?.length ? (
        <div className="nt-menu-f">
          <button type="button" className="btn sm nt-fbtn" disabled={!!mc.prog || !value} onClick={() => mc.check([value])}>
            Check
          </button>
          {mc.prog ? (
            <button type="button" className="btn sm nt-fbtn" onClick={mc.halt}>
              Stop
            </button>
          ) : (
            <button type="button" className="btn sm nt-fbtn" onClick={() => mc.check(models.map((m) => m.id))}>
              Check all
            </button>
          )}
          <span className="nt-sub">{mc.prog || (value && st ? `Status: ${st}` : "")}</span>
        </div>
      ) : null}
    </>
  );
}

const SANDBOXES: { key: OSandbox; label: string; hint: string }[] = [
  { key: "read-only", label: "Read only", hint: "The agent reads files and cannot change them." },
  { key: "workspace-write", label: "Can edit the workspace", hint: "The agent edits files in the folder." },
];
const POLICIES: { key: OApprovalPolicy; label: string; hint: string }[] = [
  { key: "untrusted", label: "Ask before most commands", hint: "Only known safe commands run without a question." },
  { key: "on-request", label: "Ask when the agent needs to", hint: "The agent decides when to ask you." },
  { key: "never", label: "Never ask", hint: "Every command runs without a question." },
];

function Group({ title, hint, children }: { title: string; hint?: string; children: React.ReactNode }) {
  return (
    <section className="nt-grp">
      <h3>{title}</h3>
      {hint && <p>{hint}</p>}
      {children}
    </section>
  );
}

export function NewThread({ onBack }: { onBack?: () => void }) {
  const orch = useOrch();
  const reg = useAgents();
  const agents = reg.list;
  const nav = useNavigate();
  const recent = useRecentFolders();
  const [cwd, setCwd] = useState(takeSeedCwd);
  const [agent, setAgent] = useState<OAgent>("codex");
  const [sandbox, setSandbox] = useState<OSandbox>("read-only");
  const [model, setModel] = useState("");
  const [claudeModel, setClaudeModel] = useState("");
  const [acpModel, setAcpModel] = useState("");
  const [perm, setPerm] = useState<NewThreadPerm>("manual");
  const logins = useClaudeProfiles();
  const [login, setLogin] = useState("");
  const loginOf = logins.find((p) => p.name === login && !p.default);
  const [prompt, setPrompt] = useDraft("new");
  useDocTitle("New thread");
  const att = useAttachments("new");
  const [busy, setBusy] = useState(false);
  const [fan, setFan] = useState<FanRow[]>([]);
  const [wspace, setWspace] = useState<ORootWorkspace>("here");
  const [whereSel, setWhere] = useState<OWhere>("terminal");
  const [policy, setPolicy] = useState<OApprovalPolicy>("on-request");
  const term = useTermStart();
  const [fail, setFail] = useState<{ kind: "fanout" | "spend"; msg: string } | null>(null);
  const [opts, setOpts] = useState(false);
  const [menu, setMenu] = useState<string | null>(null);
  const mc = useModelChecks(loginOf?.name);
  const [par, setPar] = useState<ParRow[]>([]);
  const cwdRef = useRef<HTMLInputElement>(null);
  const [tpls, setTpls] = useState<OTemplate[] | null>(null);
  const [tpl, setTpl] = useState<OTemplate | null>(null);
  const [vars, setVars] = useState<Record<string, string>>({});
  useEffect(() => {
    p7.templates().then(setTpls, () => setTpls([]));
  }, []);
  const tplVars = tpl ? varsOf(tpl) : [];
  // The form as the template filled it; a run goes through the template route only while the form still matches.
  const tplSig = useRef("");
  const useTpl = (x: OTemplate) => {
    setTpl(x);
    setVars({});
    setPrompt(x.prompt);
    setAgent(x.agent);
    const k = kindOf(x.agent, agents);
    const tplPerm: NewThreadPerm = x.agent === "opencode" ? (x.permissionMode === "plan" ? "plan" : "build") : x.permissionMode || "manual";
    const f: FormSig = { agent: x.agent, kind: k, prompt: x.prompt, model: x.model || "", sandbox: "read-only", perm: tplPerm, wspace: x.workspace === "worktree" ? "worktree" : "here", fan: [], where: tplWhere(x) };
    setWhere(f.where);
    if (k === "codex") {
      f.sandbox = x.sandbox || (x.workspace === "read-only" ? "read-only" : "workspace-write");
      setSandbox(f.sandbox);
      setModel(f.model);
    } else if (k === "claude") {
      setClaudeModel(f.model);
      setPerm(f.perm);
    } else {
      setAcpModel(f.model);
      setPerm(f.perm);
    }
    setWspace(f.wspace);
    f.fan = (x.children || []).map((c) => ({ ...newFan(c.agent), title: c.title, prompt: c.prompt, workspace: c.workspace, model: c.model || "" }));
    setFan(f.fan);
    if (f.fan.length) setOpts(true);
    tplSig.current = sigOf(f);
  };
  const kind = kindOf(agent, agents);
  // Fan-out rows run headless, so a lead with rows runs headless too.
  const parOn = par.length >= 2;
  const termOff = !TERM_AGENTS.has(kind) && !TERM_AGENTS.has(agent) ? `${agentLabel(agent)} runs headless only.` : parOn ? "Parallel runs are headless, each in its own worktree." : fan.length ? "Subagents run headless, so the lead does too." : "";
  const where: OWhere = termOff ? "headless" : whereSel;
  const inTerm = where === "terminal";
  const usable = agents.find((a) => a.id === agent)?.installed !== false;
  const fanFilled = fan.filter((r) => r.prompt.trim());
  const fanHalf = fan.some((r) => r.title.trim() && !r.prompt.trim());
  const missing = orch.status === "missing";
  // The default folder is copied into the field once, so a busy session elsewhere cannot move it before Start.
  const seeded = useRef(false);
  useEffect(() => {
    if (seeded.current || !recent[0]) return;
    seeded.current = true;
    setCwd((c) => c || recent[0]);
  }, [recent]);
  const dir = cwd;
  const tplSame = !!tpl && sigOf({ agent, kind, prompt, model: kind === "codex" ? model : kind === "claude" ? claudeModel : acpModel, sandbox, perm, wspace, fan, where }) === tplSig.current;
  const varsMissing = tplVars.some((k) => !vars[k]?.trim());
  const can = !!dir.trim() && !!prompt.trim() && !busy && !missing && !fanHalf && (parOn ? par.every((r) => agents.find((a) => a.id === r.agent)?.installed !== false) : usable) && !varsMissing && !att.uploading;
  const files = att.ids.length ? att.ids : undefined;

  const start = async () => {
    if (!can) return;
    setBusy(true);
    setFail(null);
    const from = window.location.pathname;
    const go = (path: string) => window.location.pathname === from && nav(path); // not when the user went elsewhere meanwhile
    try {
      // An unchanged template runs through its own route, so review and server-side variables apply.
      if (tpl && tplSame && !files && !parOn) {
        const r = await p7.runTemplate(tpl.id, dir.trim(), tplVars.length ? Object.fromEntries(tplVars.map((k) => [k, vars[k].trim()])) : undefined);
        if (r.terminal) term.follow(tpl.agent, r.terminal);
        else if (r.thread) go(`/w/${encodeURIComponent(r.thread.id)}`);
        else showToast("The template started nothing", "The daemon returned no thread and no terminal.", { kind: "alert" });
        setPrompt(clearSent(prompt));
        att.clear();
        setBusy(false);
        return;
      }
      const vv = { ...vars, cwd: dir.trim(), date: new Date().toISOString().slice(0, 10) };
      const claudePerm: OPermissionMode = perm === "build" ? "manual" : perm;
      const ocPerm = (perm === "plan" ? "plan" : "build") as OPermissionMode;
      if (parOn) {
        const body = (r: ParRow) => {
          const k = kindOf(r.agent, agents);
          const model = r.model.trim() || undefined;
          if (k === "codex") return { agent: r.agent, model, sandbox: sandbox === "read-only" ? "workspace-write" : sandbox };
          if (r.agent === "pi") return { agent: r.agent, model };
          const permissionMode = r.agent === "opencode" ? (perm === "plan" ? "plan" : "build") : k === "acp" ? (perm === "acceptEdits" ? "acceptEdits" : "manual") : claudePerm;
          return { agent: r.agent, model, permissionMode };
        };
        const g = await startCompare({ cwd: dir.trim(), prompt: fillVars(prompt.trim(), vv), attachments: files, runs: par.map(body) });
        setPrompt(clearSent(prompt));
        att.clear();
        go(`/w/compare/${encodeURIComponent(g.group)}`);
        setBusy(false);
        return;
      }
      if (inTerm) {
        const tb = { agent: kind as "claude" | "codex", cwd: dir.trim(), prompt: fillVars(prompt.trim(), vv), attachments: files };
        if (agent === "cursor") await term.start({ ...tb, agent: "cursor", model: acpModel || undefined, permissionMode: perm === "plan" ? "plan" : undefined });
        else await term.start(kind === "codex" ? { ...tb, sandbox, approvalPolicy: policy, model: model.trim() || undefined } : { ...tb, permissionMode: claudePerm, model: claudeModel || undefined, profile: loginOf?.name });
        setPrompt(clearSent(prompt));
        att.clear();
        setBusy(false);
        return;
      }
      const base = { agent, cwd: dir.trim(), attachments: files, prompt: fillVars(prompt.trim(), vv), children: fanFilled.length ? fanFilled.map((r) => toSpec({ ...r, prompt: fillVars(r.prompt, vv) })) : undefined, workspace: wspace === "worktree" ? wspace : undefined };
      const t = await createThread(
        kind === "codex"
          ? { ...base, sandbox, model: model.trim() || undefined }
          : kind === "claude"
            ? { ...base, permissionMode: claudePerm, model: claudeModel || undefined, profile: loginOf?.name }
            : agent === "pi"
              ? { ...base, model: acpModel || undefined }
              : agent === "opencode"
                ? { ...base, permissionMode: ocPerm, model: acpModel || undefined }
                : { ...base, permissionMode: perm === "acceptEdits" ? perm : "manual", model: acpModel || undefined },
      );
      setPrompt(clearSent(prompt));
      att.clear();
      go(`/w/${encodeURIComponent(t.id)}`);
      setBusy(false);
    } catch (e) {
      const st = e instanceof ApiError ? e.status : 0;
      if (st === 422 && fanFilled.length) setFail({ kind: "fanout", msg: (e as Error).message });
      else if (st === 402) setFail({ kind: "spend", msg: (e as Error).message });
      else showToast("Could not start the thread", (e as Error).message, { kind: "alert" });
      setBusy(false);
    }
  };

  const agentRow = agents.find((a) => a.id === agent);
  const agentName = agentRow?.name || agentLabel(agent);
  const isOpencode = agent === "opencode";
  const permNow: NewThreadPerm = isOpencode
    ? perm === "plan"
      ? "plan"
      : "build"
    : kind === "acp"
      ? perm === "acceptEdits"
        ? "acceptEdits"
        : "manual"
      : perm === "build"
        ? "manual"
        : perm;
  const modes: { key: NewThreadPerm; label: string; hint: string }[] = isOpencode ? OPENCODE_MODES : kind === "acp" ? ACP_MODES : PERM_MODES;
  const modelVal = kind === "codex" ? model : kind === "claude" ? claudeModel : acpModel;
  const setModelVal = kind === "codex" ? setModel : kind === "claude" ? setClaudeModel : setAcpModel;
  const claudeList = kind === "claude" ? (loginOf ?? logins.find((p) => p.default))?.models : undefined;
  const modelName = (() => {
    if (!modelVal) return "Default";
    if (kind !== "claude") return modelsOf(agentRow).find((m) => m.id === modelVal)?.name || modelVal;
    return claudeModelList(modelsOf(agentRow), claudeList).find((m) => m.id === modelVal)?.name || modelVal;
  })();
  const modeName = kind === "codex" ? (sandbox === "read-only" ? "Read only" : "Can edit") : isOpencode ? OPENCODE_MODES.find((m) => m.key === permNow)?.label || "Build" : permModeLabel(permNow);
  const advCount = (tpl ? 1 : 0) + (parOn ? 1 : 0) + (fan.length ? 1 : 0);
  const advSum = [tpl ? `template ${tpl.name}` : "", parOn ? `${par.length} parallel runs` : "", fan.length ? `${fan.length} ${fan.length === 1 ? "subagent" : "subagents"}` : ""].filter(Boolean).join(", ");
  const why = busy
    ? ""
    : missing
      ? "The orchestrator API is not available."
      : !usable
        ? `${agentName} is not installed.`
        : !dir.trim()
          ? "Choose a folder to start."
          : !prompt.trim()
            ? "Write a prompt to start."
            : fanHalf
              ? "Each subagent with a title also needs a prompt."
              : varsMissing
                ? "Fill in the template values to start."
                : att.uploading
                  ? "Wait for the files to upload."
                  : "";
  const startLabel = busy ? "Starting…" : parOn ? `Run ${par.length} in parallel` : fanFilled.length ? `Start with ${fanFilled.length} ${fanFilled.length === 1 ? "subagent" : "subagents"}` : inTerm ? "Start in terminal" : "Start headless";
  const hintOf = (k: NewThreadPerm) => modes.find((m) => m.key === k)?.hint.replace("Claude", agentLabel(agent)) || "";

  const settings = (
    <div className="nt-set" role="group" aria-label="Run settings">
      <Pop
        id="folder"
        open={menu}
        setOpen={setMenu}
        label="Folder"
        title={dir ? `Folder: ${dir}` : "Choose a folder"}
        chip={
          <>
            <FolderIcon />
            <span className={`nt-val ${dir ? "" : "none"}`}>{projectName(dir) || "Choose a folder"}</span>
          </>
        }
      >
        {(close) => (
          <>
            <label className="nt-fld top">
              <span>Working folder</span>
              <input ref={cwdRef} className="nt-inp" data-af value={cwd} placeholder="/path/to/repo" aria-label="Working folder" onChange={(e) => setCwd(e.target.value)} onFocus={(e) => e.currentTarget.select()} onKeyDown={(e) => e.key === "Enter" && close()} />
            </label>
            {recent.length > 0 && <div className="nt-cap">Recent folders</div>}
            {recent.map((c) => (
              <Opt key={c} on={dir === c} onPick={() => (setCwd(c), close())} title={projectName(c)} sub={<span className="nt-path">{home(c)}</span>} tip={c} />
            ))}
          </>
        )}
      </Pop>
      <Pop
        id="agent"
        open={menu}
        setOpen={setMenu}
        label="Agent"
        chip={
          <>
            <span className={`wag ${agentCls(agent)}`} />
            <span className="nt-val">{agentName}</span>
          </>
        }
      >
        {(close) => (
          <>
            {agents.map((a) => (
              <Opt
                key={a.id}
                on={agent === a.id}
                disabled={!a.installed}
                tip={a.installed ? a.path || a.name : `${a.name} is not installed on this Mac`}
                lead={<span className={`wag ${agentCls(a.id)}`} />}
                title={a.name}
                sub={agentSub(a)}
                note={agentVersion(a)}
                onPick={() => {
                  setAgent(a.id);
                  setAcpModel("");
                  setPerm((p) => (a.id === "opencode" ? (p === "plan" ? "plan" : "build") : p === "build" ? "manual" : p));
                  close();
                }}
              />
            ))}
            {reg.error && <p className="nt-note">The agent list did not load ({reg.error}). Showing Codex and Claude Code.</p>}
          </>
        )}
      </Pop>
      {kind === "claude" && logins.length > 1 && (
        <Pop id="login" open={menu} setOpen={setMenu} label="Login" title="The Claude login this thread runs under" chip={<><span className="nt-k">Login</span><span className="nt-val">{loginOf?.name || "default"}</span></>}>
          {(close) =>
            logins.map((p) => (
              <Opt key={p.dir} on={(loginOf?.name || "") === (p.default ? "" : p.name)} onPick={() => (setLogin(p.default ? "" : p.name), close())} title={p.default ? "default" : p.name} sub={p.account} />
            ))
          }
        </Pop>
      )}
      <Pop id="model" open={menu} setOpen={setMenu} label="Model" chip={<><span className="nt-k">Model</span><span className="nt-val">{modelName}</span></>}>
        {(close) => <ModelBody agent={agent} agents={agents} value={modelVal} onChange={setModelVal} claudeModels={claudeList} login={loginOf?.name} mc={mc} close={close} />}
      </Pop>
      {agent !== "pi" && (
        <Pop id="mode" open={menu} setOpen={setMenu} label="Mode" end chip={<><span className="nt-k">Mode</span><span className="nt-val">{modeName}</span></>}>
          {(close) =>
            kind === "codex" ? (
              <>
                <Group title="Sandbox">
                  {SANDBOXES.map((o) => (
                    <Opt key={o.key} on={sandbox === o.key} onPick={() => setSandbox(o.key)} title={o.label} sub={o.hint} />
                  ))}
                </Group>
                {inTerm && (
                  <Group title="Approvals">
                    {POLICIES.map((o) => (
                      <Opt key={o.key} on={policy === o.key} onPick={() => setPolicy(o.key)} title={o.label} sub={o.hint} />
                    ))}
                  </Group>
                )}
                <button type="button" className="btn sm nt-done" onClick={close}>
                  Done
                </button>
              </>
            ) : (
              modes.map((m) => <Opt key={m.key} on={permNow === m.key} onPick={() => (setPerm(m.key), close())} title={m.label} sub={hintOf(m.key)} />)
            )
          }
        </Pop>
      )}
      <Pop id="where" open={menu} setOpen={setMenu} label="Where it runs" end title={termOff || "Where it runs"} chip={<span className="nt-val">{inTerm ? "Terminal" : wspace === "worktree" ? "Headless, new worktree" : "Headless"}</span>}>
        {(close) => (
          <>
            <Opt on={where === "terminal"} disabled={!!termOff} onPick={() => (setWhere("terminal"), close())} title="In a terminal" sub={termOff || "Opens a tmux session on this Mac. Attach any time, or answer here."} />
            <Opt on={where === "headless"} onPick={() => setWhere("headless")} title="Headless" sub="agent-monitor runs the agent in the background. No terminal." />
            {!inTerm && (
              <Group title="Workspace">
                <Opt on={wspace === "here"} onPick={() => (setWspace("here"), close())} title="This checkout" sub="Works in the folder as it is, on its current branch." />
                <Opt on={wspace === "worktree"} onPick={() => (setWspace("worktree"), close())} title="New worktree" sub="A separate git worktree on a new am/ branch. Needs a git repo." />
              </Group>
            )}
          </>
        )}
      </Pop>
    </div>
  );

  return (
    <section className="wchat wnewpage" aria-label="New thread">
      {onBack && (
        <div className="wbar wbar-dup" onMouseDown={onTitlebarMouseDown} onDoubleClick={onTitlebarDoubleClick}>
          <button className="btn sm ghost wback" onClick={onBack} aria-label="Back to threads">
            ‹
          </button>
          <ListShowBtn />
          <b>New thread</b>
        </div>
      )}
      <div className="wfeed">
        {term.st && term.st.phase !== "error" ? (
          <div className="wnt">
            <h2>{term.st.phase === "slow" ? "Still starting" : "Starting in a terminal"}</h2>
            <p className="sub">The session opens here when the agent links it. You can also attach to it now.</p>
            <TermStarting st={term.st} onClose={term.reset} />
          </div>
        ) : (
          <div className="nt">
            <header className="nt-head">
              <h1>{parOn ? "Compare agents" : "New thread"}</h1>
              <p>{parOn ? "Run the same prompt across 2 to 4 agents in parallel worktrees, then review diffs side by side." : "Describe the task, choose a folder and an agent, then start."}</p>
              <div className="hg-mode-bar" role="tablist" aria-label="Start mode">
                <button
                  type="button"
                  role="tab"
                  aria-selected={!parOn}
                  className={`hg-mode-btn${!parOn ? " on" : ""}`}
                  onClick={() => setPar([])}
                >
                  Single thread
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={parOn}
                  className={`hg-mode-btn${parOn ? " on" : ""}`}
                  onClick={() => {
                    if (par.length >= 2) return;
                    const installed = agents.filter((a) => a.installed).map((a) => a.id as OAgent);
                    const a0 = installed[0] || "claude";
                    const a1 = installed[1] || (a0 === "codex" ? "claude" : "codex");
                    setPar([{ agent: a0, model: "" }, { agent: a1, model: "" }]);
                  }}
                >
                  Compare agents
                </button>
              </div>
            </header>
            {parOn && (
              <div className="hg-cmp-box" aria-label="Agents to compare">
                {par.map((r, i) => (
                  <div className="hg-cmp-row" key={i} role="group" aria-label={`Agent ${i + 1}`}>
                    <span className="xs mono muted">#{i + 1}</span>
                    <select
                      value={r.agent}
                      aria-label={`Run ${i + 1} agent`}
                      onChange={(e) => setPar((p) => p.map((x, j) => (j === i ? { agent: e.target.value as OAgent, model: "" } : x)))}
                    >
                      {agents.map((a) => (
                        <option key={a.id} value={a.id} disabled={!a.installed}>
                          {a.name}
                          {a.installed ? "" : " (not installed)"}
                        </option>
                      ))}
                    </select>
                    <ModelPick agent={r.agent} agents={agents} value={r.model} onChange={(m) => setPar((p) => p.map((x, j) => (j === i ? { ...x, model: m } : x)))} />
                    {par.length > 2 && (
                      <button type="button" className="btn sm ghost" onClick={() => setPar((p) => p.filter((_, j) => j !== i))} aria-label={`Remove run ${i + 1}`}>
                        Remove
                      </button>
                    )}
                  </div>
                ))}
                <div className="hg-cmp-row">
                  {par.length < 4 && (
                    <button
                      type="button"
                      className="btn sm ghost"
                      onClick={() => setPar((p) => [...p, { agent: p.length % 2 ? "codex" : "claude", model: "" }])}
                    >
                      + Add agent
                    </button>
                  )}
                  <span className="xs muted">Each agent runs in its own git worktree.</span>
                </div>
              </div>
            )}
            {missing && (
              <div className="wmissing nt-missing">
                <b>Orchestrator API not available on this daemon</b>
                <span>This build does not serve /api/orch yet, so it cannot start threads.</span>
              </div>
            )}
            <Composer className="nt-comp" top={settings} value={prompt} onChange={setPrompt} onSubmit={() => void start()} rows={5} autoFocus placeholder="Describe the task. Attach or drop files." attach={att} cwd={dir.trim() || undefined} files>
              <span className="nt-end">
                <span className={`nt-why ${can ? "ok" : ""}`} role="status">
                  {can ? <><span className="kbd">⌘↵</span> to start</> : why}
                </span>
                <button className="btn pri nt-go" disabled={!can} onClick={start} title={can ? "Start (⌘↵)" : why || undefined}>
                  {startLabel}
                </button>
              </span>
            </Composer>
            {term.st?.phase === "error" && <TermStarting st={term.st} onClose={term.reset} />}
            {fail && (
              <div className="wnewerr" role="alert">
                <b>{fail.kind === "fanout" ? "agent-monitor rolled back the fan-out" : "Today's spend limit is reached"}</b>
                <span>{fail.msg}</span>
                <span className="muted">
                  {fail.kind === "fanout" ? (
                    "One subagent did not start. agent-monitor stopped and closed the subagents that started and the lead thread, so nothing runs now. Fix the subagent and start again."
                  ) : (
                    <>
                      Raise the limit in <Link to="/settings/limits">Settings, Limits</Link>, or wait until tomorrow.
                    </>
                  )}
                </span>
              </div>
            )}

            <div className={`nt-adv ${opts ? "open" : ""}`}>
              <button type="button" className="nt-adv-h" aria-expanded={opts} aria-controls="nt-adv-b" onClick={() => setOpts(!opts)}>
                <Chevron />
                <span>Advanced</span>
                {advCount > 0 && <span className="nt-badge" aria-label={`${advCount} set`}>{advCount}</span>}
                {!opts && advSum && <span className="nt-adv-sum">{advSum}</span>}
              </button>
              {opts && (
                <div className="nt-adv-b" id="nt-adv-b">
                  {tpls && tpls.length > 0 && (
                    <section className="nt-row">
                      <div className="nt-row-t">
                        <h3>Template</h3>
                        <p>Fill the prompt and settings from a saved template.</p>
                      </div>
                      <div className="nt-row-c nt-tpls">
                        {tpl ? (
                          <>
                            <b>{tpl.name}</b>
                            <button
                              className="wlink"
                              onClick={() => {
                                if (prompt === tpl.prompt) setPrompt("");
                                setFan([]);
                                setTpl(null);
                              }}
                            >
                              Clear
                            </button>
                          </>
                        ) : (
                          tpls.slice(0, 4).map((x) => (
                            <button key={x.id} type="button" className="nt-tplb" title={x.description || x.prompt} onClick={() => useTpl(x)}>
                              {x.name}
                            </button>
                          ))
                        )}
                        <Link className="wlink muted" to="/settings/automations">
                          {tpl ? "Edit templates" : "All templates"}
                        </Link>
                      </div>
                      {tpl && !tplSame && <p className="nt-row-w">You changed the template's settings. Start runs a normal thread with the values in this form.</p>}
                      {tplVars.length > 0 && (
                        <div className="nt-vars">
                          {tplVars.map((k) => (
                            <label key={k}>
                              <span className="mono">{`{{${k}}}`}</span>
                              <input className="nt-inp" value={vars[k] || ""} placeholder={`Value for ${k}`} onChange={(e) => setVars({ ...vars, [k]: e.target.value })} />
                            </label>
                          ))}
                        </div>
                      )}
                    </section>
                  )}

                  <section className="nt-row">
                    <div className="nt-row-t">
                      <h3>Run in parallel</h3>
                      <p>{parOn ? `The same task runs with ${par.length} agents, each in its own worktree. Compare them and pick one.` : "Run the same task with 2 to 4 agents, then compare the results."}</p>
                    </div>
                    <div className="nt-row-c">
                      <div className="nt-seg" role="radiogroup" aria-label="Number of parallel runs">
                        {[0, 2, 3, 4].map((n) => (
                          <button key={n} type="button" role="radio" aria-checked={(parOn ? par.length : 0) === n} className={(parOn ? par.length : 0) === n ? "on" : ""} onClick={() => setPar((p) => Array.from({ length: n }, (_, i) => p[i] || { agent: i % 2 ? "codex" : "claude", model: "" }))}>
                            {n === 0 ? "Off" : `${n} runs`}
                          </button>
                        ))}
                      </div>
                    </div>
                    {parOn && (
                      <div className="nt-sub-rows">
                        {par.map((r, i) => (
                          <div className="nt-sub-r" key={i} role="group" aria-label={`Run ${i + 1}`}>
                            <span className="ix">{i + 1}</span>
                            <select className="inp nt-sel" value={r.agent} aria-label="Agent" onChange={(e) => setPar((p) => p.map((x, j) => (j === i ? { agent: e.target.value as OAgent, model: "" } : x)))}>
                              {agents.map((a) => (
                                <option key={a.id} value={a.id} disabled={!a.installed}>
                                  {a.name}
                                  {a.installed ? "" : " (not installed)"}
                                </option>
                              ))}
                            </select>
                            <ModelPick agent={r.agent} agents={agents} value={r.model} onChange={(model) => setPar((p) => p.map((x, j) => (j === i ? { ...x, model } : x)))} />
                          </div>
                        ))}
                      </div>
                    )}
                  </section>

                  <section className="nt-row">
                    <div className="nt-row-t">
                      <h3>Subagents</h3>
                      <p>
                        {fan.length >= MAX_FAN
                          ? `At most ${MAX_FAN} subagents.`
                          : fanHalf
                            ? "Each subagent with a title also needs a prompt."
                            : fan.length
                              ? "They start with the lead agent, which hears from them when they finish. All of them run headless."
                              : "Start helper agents with the lead agent. The lead can also start its own with delegate_task."}
                      </p>
                    </div>
                    {fan.length > 0 && (
                      <div className="wfan nt-fan">
                        {fan.map((r, i) => (
                          <FanRowEdit key={r.key} r={r} i={i} agents={agents} onChange={(n) => setFan((f) => f.map((x) => (x.key === r.key ? n : x)))} onRemove={() => setFan((f) => f.filter((x) => x.key !== r.key))} />
                        ))}
                      </div>
                    )}
                    <div className="nt-row-c">
                      <button type="button" className="btn nt-addb" disabled={fan.length >= MAX_FAN} onClick={() => setFan((f) => (f.length >= MAX_FAN ? f : [...f, newFan(f.length % 2 ? "codex" : "claude")]))}>
                        ＋ Add subagent
                      </button>
                    </div>
                  </section>
                </div>
              )}
            </div>
          </div>
        )}
      </div>
    </section>
  );
}

const SEED = "am-new-cwd";
/** Another view sets the folder and the prompt for the next new thread page. */
export function seedNewThread(cwd: string, prompt: string) {
  try {
    if (cwd) sessionStorage.setItem(SEED, cwd);
    if (prompt) localStorage.setItem("am-draft:new", prompt);
  } catch {
    /* storage blocked */
  }
}
function takeSeedCwd(): string {
  try {
    const v = sessionStorage.getItem(SEED) || "";
    // Removed a moment later, so a double render in development still reads it.
    if (v) window.setTimeout(() => sessionStorage.removeItem(SEED), 500);
    return v;
  } catch {
    return "";
  }
}

/** The header "+" that opens a new thread from any thread; c does the same from the keyboard. */
export function NewThreadBtn() {
  return (
    <Link className="btn sm ghost wnewb" to="/w/new" title="New thread (c)" aria-label="New thread">
      <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden>
        <path d="M8 3v10M3 8h10" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" />
      </svg>
    </Link>
  );
}
