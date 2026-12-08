// Settings → Templates: saved thread setups (agent, workspace, prompt, subagents, review), edit, copy, run in a folder.
import { useEffect, useState, type ReactNode } from "react";
import { useNavigate } from "react-router-dom";
import { showToast } from "../../../app/toast";
import { projectName, shortCwd } from "../../../lib/format";
import { isMissing } from "../../api/client";
import { agentCls, agentLabel, useAgents, type OPermissionMode, type OSandbox } from "../../api/orch";
import { tplVars, tplWhere, p7, type OTemplate, type OTemplateWorkspace } from "../../api/p7";
import { TERM_AGENTS, TermStarting, useTermStart } from "../workspace/TermStart";
import { ErrorState, Loading } from "../../components/ui";
import { ACP_MODES, agentSub, FanRowEdit, kindOf, ModelPick, newFan, toSpec, useRecentFolders, type FanRow } from "../workspace/NewThread";
import { PERM_MODES, permModeLabel } from "../workspace/rows";
import { Switch } from "./Tabs";
import "../../styles/settings.css";
import "../../styles/p6.css";
import "../../styles/workspace.css";
import "../../styles/p7.css";
import "../../styles/newthread.css";
import "../../styles/settingsform.css";

export const WS_LABEL: Record<string, string> = { here: "This checkout", worktree: "New worktree", "read-only": "Read only", shared: "This checkout" };

export function tplMeta(t: OTemplate): string {
  const mode = kindOf(t.agent, []) === "codex" ? (t.sandbox === "workspace-write" ? "can edit" : "read only") : permModeLabel(t.permissionMode || "manual").toLowerCase();
  const term = tplWhere(t) === "terminal";
  return [term ? "in a terminal" : "headless", t.model, term ? "" : WS_LABEL[t.workspace] || t.workspace, mode, t.children?.length ? `${t.children.length} ${t.children.length === 1 ? "subagent" : "subagents"}` : "", t.review ? "review at the end" : ""].filter(Boolean).join(" · ");
}

/** Folder input with recent folders as quiet chips. */
export function FolderPick({ value, onChange, id }: { value: string; onChange: (v: string) => void; id: string }) {
  const recent = useRecentFolders();
  return (
    <div className="p7-folder">
      <input className="inp wfull" list={`${id}-dl`} value={value} placeholder={recent[0] ? shortCwd(recent[0]) : "/path/to/repo"} aria-label="Folder" onChange={(e) => onChange(e.target.value)} />
      <datalist id={`${id}-dl`}>
        {recent.map((c) => (
          <option key={c} value={c} />
        ))}
      </datalist>
      {recent.length > 0 && (
        <div className="wrecent">
          {recent.slice(0, 6).map((c) => (
            <button key={c} type="button" className={`chip t ${value === c ? "on" : ""}`} onClick={() => onChange(c)} title={c}>
              {projectName(c)}
            </button>
          ))}
        </div>
      )}
    </div>
  );
}

function RunPanel({ t, onClose }: { t: OTemplate; onClose: () => void }) {
  const recent = useRecentFolders();
  const nav = useNavigate();
  const [cwd, setCwd] = useState("");
  const [vars, setVars] = useState<Record<string, string>>({});
  const [busy, setBusy] = useState(false);
  const term = useTermStart();
  const names = tplVars(t);
  const dir = cwd.trim() || recent[0] || "";
  const can = !!dir && names.every((k) => vars[k]?.trim()) && !busy;
  const go = async () => {
    setBusy(true);
    try {
      const r = await p7.runTemplate(t.id, dir, names.length ? Object.fromEntries(names.map((k) => [k, vars[k].trim()])) : undefined);
      if (r.terminal) {
        term.follow(t.agent, r.terminal);
        setBusy(false);
      } else if (r.thread) nav(`/w/${encodeURIComponent(r.thread.id)}`);
    } catch (e) {
      showToast("Could not run the template", (e as Error).message, { kind: "alert" });
      setBusy(false);
    }
  };
  if (term.st)
    return (
      <div className="p7-run">
        <TermStarting st={term.st} compact onClose={() => (term.reset(), onClose())} />
      </div>
    );
  return (
    <div className="p7-run">
      <label className="p7-l">Folder</label>
      <FolderPick id={`run-${t.id}`} value={cwd} onChange={setCwd} />
      {names.map((k) => (
        <label key={k} className="p7-var">
          <span className="mono">{`{{${k}}}`}</span>
          <input className="inp" value={vars[k] || ""} placeholder={`Value for ${k}`} onChange={(e) => setVars({ ...vars, [k]: e.target.value })} />
        </label>
      ))}
      <div className="sx-row end">
        <button className="btn ghost sm" onClick={onClose}>
          Cancel
        </button>
        <button className="btn pri sm" disabled={!can} onClick={go}>
          {busy ? "Starting…" : `Run in ${projectName(dir) || "folder"}`}
        </button>
      </div>
    </div>
  );
}

let fk = 0;
const WS_HINT: Record<string, string> = { here: "The folder as it is.", worktree: "A new am/ branch in its own worktree.", "read-only": "Reads only, edits nothing." };
const WHERE_HINT = { terminal: "A new tmux session. Attach any time, answer here or there.", headless: "agent-monitor drives the agent. No terminal." };

function Row({ id, label, hint, children }: { id?: string; label: string; hint?: string; children: ReactNode }) {
  return (
    <div className="sf-row tp-r">
      <div className="sf-lbl">
        {id ? <label htmlFor={id}>{label}</label> : <b>{label}</b>}
        {hint && <span className="sf-hint">{hint}</span>}
      </div>
      <div className="sf-ctl">{children}</div>
    </div>
  );
}

function TemplateForm({ init, onSave, onCancel, onDuplicate, onDelete }: { init: OTemplate; onSave: (t: OTemplate) => Promise<void>; onCancel: () => void; onDuplicate: () => void; onDelete: () => Promise<void> }) {
  const reg = useAgents();
  const agents = reg.list;
  const [t, setT] = useState<OTemplate>(init);
  const [fan, setFan] = useState<FanRow[]>(() => (init.children || []).map((c) => ({ ...newFan(c.agent), key: ++fk, title: c.title, prompt: c.prompt, workspace: c.workspace, model: c.model || "" })));
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [tried, setTried] = useState(false);
  const [ask, setAsk] = useState(false);
  const set = (p: Partial<OTemplate>) => setT({ ...t, ...p });
  const kind = kindOf(t.agent, agents);
  const modes = kind === "acp" ? ACP_MODES : PERM_MODES;
  const fanHalf = fan.some((r) => r.title.trim() && !r.prompt.trim());
  const termOff = !TERM_AGENTS.has(kind) ? `${agentLabel(t.agent)} runs headless only.` : fan.length ? "A template with subagents runs headless." : "";
  const inTerm = !termOff && t.where === "terminal";
  const nameErr = tried && !t.name.trim() ? "Give the template a name." : "";
  const promptErr = tried && !t.prompt.trim() ? "Write what the agent should do." : "";
  const save = async () => {
    setTried(true);
    if (!t.name.trim() || !t.prompt.trim() || fanHalf) return;
    setBusy(true);
    setErr("");
    try {
      const children = fan.filter((r) => r.prompt.trim()).map(toSpec);
      const base: OTemplate = { ...t, where: inTerm ? "terminal" : "headless", name: t.name.trim(), description: t.description?.trim() || undefined, prompt: t.prompt.trim(), children: children.length ? children : undefined };
      await onSave(kind === "codex" ? { ...base, permissionMode: undefined } : { ...base, sandbox: undefined });
    } catch (e) {
      setErr((e as Error).message);
    }
    setBusy(false);
  };
  const remove = async () => {
    setBusy(true);
    try {
      await onDelete();
    } catch (e) {
      setErr((e as Error).message);
      setAsk(false);
    }
    setBusy(false);
  };
  return (
    <>
      <Row id="tp-name" label="Name" hint="Shown in this list and in New thread.">
        <input id="tp-name" className={`sf-inp${nameErr ? " bad" : ""}`} value={t.name} autoFocus={!init.id} placeholder="Fix and review" aria-invalid={!!nameErr || undefined} onChange={(e) => set({ name: e.target.value })} />
        {nameErr && <p className="sf-err" role="alert">{nameErr}</p>}
      </Row>
      <Row id="tp-desc" label="Description" hint="Optional. One line for the list.">
        <input id="tp-desc" className="sf-inp" value={t.description || ""} placeholder="What this template is for" onChange={(e) => set({ description: e.target.value })} />
      </Row>
      <Row id="tp-prompt" label="Prompt" hint="What the agent does each time you run the template.">
        <textarea id="tp-prompt" className={`sf-inp${promptErr ? " bad" : ""}`} rows={5} value={t.prompt} placeholder="Fix {{issue}} in {{cwd}}. Run the tests before you stop." aria-invalid={!!promptErr || undefined} onChange={(e) => set({ prompt: e.target.value })} />
        {promptErr && <p className="sf-err" role="alert">{promptErr}</p>}
        <span className="sf-hint tp-vars">
          Built in: <code>{"{{cwd}}"}</code> <code>{"{{branch}}"}</code> <code>{"{{date}}"}</code>. Any other <code>{"{{name}}"}</code> is asked for when the template runs.
        </span>
      </Row>
      <Row id="tp-agent" label="Agent">
        <select id="tp-agent" className="inp nt-sel sf-narrow" value={t.agent} onChange={(e) => set({ agent: e.target.value as OTemplate["agent"], model: "" })}>
          {agents.map((a) => (
            <option key={a.id} value={a.id} disabled={!a.installed}>
              {a.name}
              {a.installed ? "" : " (not installed)"}
            </option>
          ))}
        </select>
      </Row>
      <Row label="Model" hint="Empty uses the agent default.">
        <div className="tp-model">
          <ModelPick agent={t.agent} agents={agents} value={t.model || ""} onChange={(model) => set({ model })} full />
        </div>
      </Row>
      <Row label="Where it runs" hint={termOff || WHERE_HINT[inTerm ? "terminal" : "headless"]}>
        <div className="tp-seg" role="radiogroup" aria-label="Where it runs">
          <button type="button" role="radio" aria-checked={inTerm} disabled={!!termOff} title={termOff || undefined} onClick={() => set({ where: "terminal" })}>
            In a terminal
          </button>
          <button type="button" role="radio" aria-checked={!inTerm} onClick={() => set({ where: "headless" })}>
            Headless
          </button>
        </div>
      </Row>
      {!inTerm && (
        <Row label="Workspace" hint={WS_HINT[t.workspace] || ""}>
          <div className="tp-seg" role="radiogroup" aria-label="Workspace">
            {(["here", "worktree", "read-only"] as OTemplateWorkspace[]).map((w) => (
              <button key={w} type="button" role="radio" aria-checked={t.workspace === w} onClick={() => set({ workspace: w, sandbox: kind === "codex" ? (w === "read-only" ? "read-only" : t.sandbox || "workspace-write") : t.sandbox })}>
                {WS_LABEL[w]}
              </button>
            ))}
          </div>
        </Row>
      )}
      {kind === "codex" ? (
        <Row id="tp-sandbox" label="File access" hint="Whether the agent may change files.">
          <select id="tp-sandbox" className="inp nt-sel sf-narrow" value={t.sandbox || "read-only"} disabled={!inTerm && t.workspace === "read-only"} onChange={(e) => set({ sandbox: e.target.value as OSandbox })}>
            <option value="read-only">Read only</option>
            <option value="workspace-write">Can edit files</option>
          </select>
        </Row>
      ) : (
        <Row id="tp-perm" label="Permissions" hint="How the agent asks before it acts.">
          <select id="tp-perm" className="inp nt-sel sf-narrow" value={t.permissionMode || "manual"} onChange={(e) => set({ permissionMode: e.target.value as OPermissionMode })}>
            {modes.map((m) => (
              <option key={m.key} value={m.key}>
                {m.label}
              </option>
            ))}
          </select>
        </Row>
      )}
      <Row label="Subagents" hint="Optional. Each one runs its own prompt next to the main thread, up to 8.">
        {fan.length > 0 && (
          <div className="wfan">
            {fan.map((r, i) => (
              <FanRowEdit key={r.key} r={r} i={i} agents={agents} onChange={(n) => setFan((f) => f.map((x) => (x.key === r.key ? n : x)))} onRemove={() => setFan((f) => f.filter((x) => x.key !== r.key))} />
            ))}
          </div>
        )}
        <div className="sf-line">
          <button className="btn sm" disabled={fan.length >= 8} onClick={() => setFan((f) => [...f, { ...newFan(f.length % 2 ? "codex" : "claude"), key: ++fk }])}>
            Add subagent
          </button>
          {tried && fanHalf && <span className="sf-err" role="alert">Each subagent with a title also needs a prompt.</span>}
        </div>
      </Row>
      <Row label="Review" hint="Codex reads the diff in a read-only thread and lists findings.">
        <div className="tp-switch">
          <Switch on={!!t.review} label="Review when the run ends" onChange={(review) => set({ review })} />
        </div>
      </Row>
      <div className="sf-foot tp-foot">
        {ask ? (
          <span className="tp-confirm">
            <span>Delete {init.name}? Schedules that use it stop running.</span>
            <button className="btn sm deny" disabled={busy} onClick={remove}>
              Delete
            </button>
            <button className="btn sm ghost" onClick={() => setAsk(false)}>
              Keep
            </button>
          </span>
        ) : (
          <>
            {init.id && (
              <button className="btn ghost deny tp-del" onClick={() => setAsk(true)}>
                Delete
              </button>
            )}
            {err && <span className="sf-err sf-lead" role="alert">{err}</span>}
            <button className="btn ghost" onClick={onCancel}>
              Cancel
            </button>
            {init.id && (
              <button className="btn" onClick={onDuplicate}>
                Duplicate
              </button>
            )}
            <button className="btn pri" disabled={busy} onClick={save}>
              {busy ? "Saving…" : "Save template"}
            </button>
          </>
        )}
      </div>
    </>
  );
}

const BLANK: OTemplate = { id: "", name: "", agent: "claude", permissionMode: "manual", workspace: "here", prompt: "", where: "terminal" };

export default function Templates() {
  const [list, setList] = useState<OTemplate[] | null>(null);
  const [err, setErr] = useState("");
  const [missing, setMissing] = useState(false);
  const [edit, setEdit] = useState<OTemplate | null>(null);
  const [ek, setEk] = useState(0);
  const [run, setRun] = useState(false);
  const load = () =>
    p7.templates().then(
      (l) => {
        setList(l);
        setErr("");
      },
      (e) => (isMissing(e) ? (setMissing(true), setList([])) : setErr((e as Error).message)),
    );
  useEffect(() => {
    void load();
  }, []);
  const open = (t: OTemplate | null) => {
    setRun(false);
    setEk((n) => n + 1);
    setEdit(t);
  };
  const dup = (t: OTemplate) => open({ ...structuredClone(t), id: "", builtin: false, name: `${t.name} copy` });
  const save = async (t: OTemplate) => {
    await p7.saveTemplate(t);
    open(null);
    showToast(t.id ? "Template saved" : "Template added", t.name);
    void load();
  };
  const remove = async (t: OTemplate) => {
    await p7.deleteTemplate(t.id);
    open(null);
    showToast("Template deleted", t.name);
    void load();
  };
  const builtin = (list || []).filter((t) => t.builtin);
  const own = (list || []).filter((t) => !t.builtin);
  const item = (t: OTemplate) => (
    <li key={t.id}>
      <button className={`tp-item ${edit?.id === t.id ? "on" : ""}`} aria-current={edit?.id === t.id || undefined} onClick={() => open(structuredClone(t))}>
        <span className="tp-item-t">
          <span className={`wag ${agentCls(t.agent)}`} aria-hidden />
          <b>{t.name}</b>
          <em>{agentLabel(t.agent)}</em>
        </span>
        <span className="tp-item-s">{t.description || tplMeta(t)}</span>
      </button>
    </li>
  );
  const ro = !!edit?.builtin;
  return (
    <div>
      <div className="viewhead auto-vh">
        <div>
          <h2>Templates</h2>
          <p>Saved setups for new threads: agent, workspace, prompt and subagents. Run one in any folder, start one from New thread, or put one on a schedule.</p>
        </div>
        <button className="btn pri" onClick={() => open({ ...BLANK })} disabled={missing}>
          New template
        </button>
      </div>
      {err && !list ? (
        <ErrorState error={err} onRetry={load} />
      ) : !list ? (
        <Loading rows={3} />
      ) : (
        <>
          {missing && <div className="sf-warn">This daemon has no template routes yet. Update agent-monitor to save and run templates.</div>}
          {!missing && !list.length ? (
            <div className="sf tp-none">
              <div className="sf-card sf-empty">
                <p>
                  <b>No templates yet</b>
                  A template saves an agent, a prompt and run settings, so you can start the same kind of thread again in any folder. Create the first one.
                </p>
                <button className="btn pri" onClick={() => open({ ...BLANK })}>
                  New template
                </button>
              </div>
            </div>
          ) : (
            <div className={`tp ${edit ? "open" : ""}`}>
              <div className={`tp-side ${edit ? "tp-hide" : ""}`}>
                <section className="tp-grp" aria-label="Your templates">
                  <h3 className="tp-grp-h">Yours</h3>
                  {own.length > 0 ? (
                    <ul className="tp-list">{own.map(item)}</ul>
                  ) : (
                    <div className="sf-card sf-empty">
                      <p>You have no templates of your own yet. Create one, or duplicate a built-in template to start from it.</p>
                    </div>
                  )}
                </section>
                {builtin.length > 0 && (
                  <section className="tp-grp" aria-label="Built-in templates">
                    <h3 className="tp-grp-h">Built in</h3>
                    <ul className="tp-list">{builtin.map(item)}</ul>
                  </section>
                )}
              </div>
              <div className={`tp-main ${edit ? "" : "tp-hide"}`}>
                {edit ? (
                  <div className="sf-card">
                    <div className="tp-ed-h">
                      <button className="btn ghost tp-back" onClick={() => open(null)} aria-label="Back to all templates">
                        ‹ Templates
                      </button>
                      <h3>{edit.id ? (ro ? edit.name : `Edit ${edit.name}`) : edit.name ? edit.name : "New template"}</h3>
                      {edit.id && (
                        <button className="btn" aria-expanded={run} onClick={() => setRun(!run)}>
                          Run
                        </button>
                      )}
                    </div>
                    {run && edit.id && (
                      <div className="tp-run">
                        <RunPanel t={edit} onClose={() => setRun(false)} />
                      </div>
                    )}
                    {ro ? (
                      <>
                        {edit.description && (
                          <Row label="Description">
                            <span>{edit.description}</span>
                          </Row>
                        )}
                        <Row label="Prompt" hint="Built-in templates cannot change.">
                          <pre className="tp-ro">{edit.prompt}</pre>
                        </Row>
                        <Row label="Settings">
                          <span>{tplMeta(edit)}</span>
                        </Row>
                        <div className="sf-foot">
                          <button className="btn pri" onClick={() => dup(edit)}>
                            Duplicate to edit
                          </button>
                        </div>
                      </>
                    ) : (
                      <TemplateForm key={ek} init={edit} onSave={save} onCancel={() => open(null)} onDuplicate={() => dup(edit)} onDelete={() => remove(edit)} />
                    )}
                  </div>
                ) : (
                  <div className="sf-card sf-empty">
                    <p>
                      <b>Pick a template to edit</b>
                      Choose one from the list, or select New template. A template saves an agent, a prompt and run settings so you can start the same kind of thread again.
                    </p>
                  </div>
                )}
              </div>
            </div>
          )}
        </>
      )}
    </div>
  );
}
