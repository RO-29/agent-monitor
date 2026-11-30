import { useCallback, useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { fmtAgo, projectName } from "../../lib/format";
import { onLiveEvent } from "../../lib/ws";
import { useDocTitle } from "../../lib/title";
import { showToast } from "../../app/toast";
import { ProjectIcon } from "../components/ProjectIcon";
import { useRecentFolders } from "./workspace/NewThread";
import "../styles/workspace.css";

export interface BTask {
  id: string;
  title: string;
  body?: string;
  labels: string[];
  after: string[];
  status: "open" | "claimed" | "review" | "done" | "failed" | "cancelled";
  claimer?: string;
  leaseUntil?: number;
  result?: string;
  cwd?: string;
  agent?: string;
  workspace?: string;
  threadId?: string;
  createdAt: number;
  updatedAt: number;
  blocked: boolean;
}
interface BEvent {
  seq: number;
  at: number;
  who: string;
  kind: string;
  text?: string;
}

async function call<T>(method: string, url: string, body?: unknown): Promise<T> {
  const r = await fetch(url, { method, headers: body ? { "Content-Type": "application/json" } : undefined, body: body ? JSON.stringify(body) : undefined });
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error((j as { error?: string }).error || `HTTP ${r.status}`);
  return j as T;
}
const act = (id: string, action: string, text = "") => call<{ task: BTask }>("POST", `/api/board/tasks/${encodeURIComponent(id)}/${action}`, { text });

const COLS: { key: string; label: string; dot: string; has: (t: BTask) => boolean }[] = [
  { key: "wait", label: "Waiting", dot: "", has: (t) => t.status === "open" && t.blocked },
  { key: "ready", label: "Ready", dot: "need", has: (t) => t.status === "open" && !t.blocked },
  { key: "work", label: "Working", dot: "run", has: (t) => t.status === "claimed" },
  { key: "review", label: "Review", dot: "need", has: (t) => t.status === "review" },
  { key: "done", label: "Done", dot: "ok", has: (t) => t.status === "done" || t.status === "failed" || t.status === "cancelled" },
];

function useTasks() {
  const [tasks, setTasks] = useState<BTask[] | null>(null);
  const [err, setErr] = useState("");
  const load = useCallback(() => {
    call<{ tasks: BTask[] }>("GET", "/api/board/tasks")
      .then((r) => {
        setTasks(r.tasks);
        setErr("");
      })
      .catch((e: Error) => setErr(e.message));
  }, []);
  useEffect(() => {
    load();
    const off = onLiveEvent((e) => (e as { kind: string }).kind === "board" && load());
    const t = setInterval(load, 60_000);
    return () => {
      off();
      clearInterval(t);
    };
  }, [load]);
  return { tasks, err, load };
}

export default function Tasks() {
  const { tasks, err, load } = useTasks();
  useDocTitle("Tasks");
  const [open, setOpen] = useState<string | null>(null);
  const [adding, setAdding] = useState(false);
  const [label, setLabel] = useState("");
  const labels = useMemo(() => [...new Set((tasks || []).flatMap((t) => t.labels))].sort(), [tasks]);
  const shown = (tasks || []).filter((t) => !label || t.labels.includes(label));
  const byId = useMemo(() => new Map((tasks || []).map((t) => [t.id, t])), [tasks]);
  const sel = open ? byId.get(open) : undefined;
  return (
    <div className="view tk-view">
      <div className="bbar">
        <b style={{ fontSize: 14 }}>Tasks</b>
        <span className="xs muted hidephone">A shared to-do list for your agents.</span>
        {labels.length > 0 && (
          <select className="tk-sel" value={label} onChange={(e) => setLabel(e.target.value)} aria-label="Only this label">
            <option value="">All labels</option>
            {labels.map((l) => (
              <option key={l}>{l}</option>
            ))}
          </select>
        )}
        <button className="btn sm ml-auto" onClick={() => setAdding(!adding)} aria-expanded={adding}>
          {adding ? "Close" : "New task"}
        </button>
      </div>
      {adding && <NewTask tasks={tasks || []} onDone={() => { setAdding(false); load(); }} />}
      {err && <div className="tk-err">The task board does not answer: {err}</div>}
      {tasks && tasks.length === 0 && !adding && (
        <div className="tk-empty">
          <b>No tasks yet</b>
          <p>A task is a piece of work for an agent, for example "Fix the failing login test in agent-monitor".</p>
          <ol>
            <li>Add a task with <b>New task</b>. Pick a project folder and "Start Claude when ready", and agent-monitor starts Claude on it.</li>
            <li>Or leave the agent empty. Any running agent can take it: tell the agent "take the next task from the board".</li>
            <li>The agent writes notes on the task and marks it done with a result. "Waits for" holds a task until another task is done.</li>
          </ol>
          <button className="btn sm tk-empty-go" onClick={() => setAdding(true)}>New task</button>
        </div>
      )}
      <div className="tk-body" hidden={!!tasks && tasks.length === 0}>
        <div className="cols tk-cols">
          {COLS.map((c) => {
            const list = shown.filter(c.has).sort((a, b) => (c.key === "done" ? b.updatedAt - a.updatedAt : a.createdAt - b.createdAt));
            return (
              <div className="col" key={c.key}>
                <div className="colh">
                  {c.dot && <span className={`tk-dot ${c.dot}`} />}
                  <span>{c.label}</span> <span className="c">{list.length}</span>
                </div>
                {list.length === 0 && <div className="xs muted" style={{ paddingLeft: 4 }}>empty</div>}
                {list.slice(0, c.key === "done" ? 30 : 200).map((t) => (
                  <TaskCard key={t.id} t={t} sel={t.id === open} byId={byId} onOpen={() => setOpen(t.id === open ? null : t.id)} />
                ))}
              </div>
            );
          })}
        </div>
        {sel && <TaskDetail t={sel} byId={byId} onClose={() => setOpen(null)} onChange={load} />}
      </div>
    </div>
  );
}

function TaskCard({ t, sel, byId, onOpen }: { t: BTask; sel: boolean; byId: Map<string, BTask>; onOpen: () => void }) {
  const waits = t.after.map((a) => byId.get(a)).filter((x): x is BTask => !!x && x.status !== "done");
  return (
    <button className={`tc tk-card ${sel ? "on" : ""}`} onClick={onOpen} aria-pressed={sel}>
      <div className="tk-row">
        {t.cwd && <ProjectIcon name={projectName(t.cwd)} cwd={t.cwd} size={14} />}
        <span className="tk-title">{t.title}</span>
      </div>
      <div className="tk-meta">
        {t.status === "failed" && <span className="pill p-err">failed</span>}
        {t.status === "cancelled" && <span className="pill">cancelled</span>}
        {t.agent && t.status === "open" && <span className="pill p-run">starts {t.agent}</span>}
        {t.claimer && t.status === "claimed" && <span className="tk-who">{t.claimer}</span>}
        {t.labels.map((l) => (
          <span key={l} className="tk-label">{l}</span>
        ))}
        <span className="xs muted ml-auto">{fmtAgo(t.updatedAt, "")}</span>
      </div>
      {waits.length > 0 && <div className="xs muted tk-wait">Waits for: {waits.map((w) => w.title).join(", ")}</div>}
    </button>
  );
}

function TaskDetail({ t, byId, onClose, onChange }: { t: BTask; byId: Map<string, BTask>; onClose: () => void; onChange: () => void }) {
  const [events, setEvents] = useState<BEvent[]>([]);
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    let live = true;
    call<{ events: BEvent[] }>("GET", `/api/board/tasks/${encodeURIComponent(t.id)}`)
      .then((r) => live && setEvents(r.events))
      .catch(() => {});
    return () => {
      live = false;
    };
  }, [t.id, t.updatedAt]);
  const run = async (action: string, text = "") => {
    setBusy(true);
    try {
      await act(t.id, action, text);
      onChange();
      if (action === "post") setNote("");
    } catch (e) {
      showToast((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  const ready = t.status === "open" && !t.blocked;
  return (
    <aside className="tk-detail" aria-label={`Task ${t.title}`}>
      <div className="tk-dh">
        <b>{t.title}</b>
        <button className="btn sm ml-auto" onClick={onClose} aria-label="Close the task">
          ✕
        </button>
      </div>
      <div className="xs muted">
        {t.id} · {t.status}
        {t.blocked ? " · waits for another task" : ""}
        {t.cwd ? ` · ${t.cwd}` : ""}
      </div>
      {t.body && <pre className="tk-pre">{t.body}</pre>}
      {t.after.length > 0 && (
        <div className="xs">
          Waits for:{" "}
          {t.after.map((a) => (
            <span key={a} className={`tk-label ${byId.get(a)?.status === "done" ? "ok" : ""}`}>
              {byId.get(a)?.title || a}
            </span>
          ))}
        </div>
      )}
      {t.threadId && (
        <Link className="xs" to={`/w/${encodeURIComponent(t.threadId)}`}>
          Open the agent thread
        </Link>
      )}
      {t.result && (
        <>
          <div className="tk-sub">Result</div>
          <pre className="tk-pre">{t.result}</pre>
        </>
      )}
      <div className="tk-acts">
        {ready && t.cwd && <button className="btn sm" disabled={busy} onClick={() => run("start")}>Start {t.agent || "claude"} on it</button>}
        {(t.status === "review" || t.status === "claimed" || ready) && <button className="btn sm" disabled={busy} onClick={() => run("complete")}>Mark done</button>}
        {(t.status === "claimed" || t.status === "review" || t.status === "failed" || t.status === "cancelled" || t.status === "done") && (
          <button className="btn sm" disabled={busy} onClick={() => run("reopen")}>Reopen</button>
        )}
        {t.status !== "cancelled" && t.status !== "done" && <button className="btn sm" disabled={busy} onClick={() => run("cancel")}>Cancel</button>}
      </div>
      <div className="tk-sub">Activity</div>
      <ol className="tk-events">
        {events.map((e) => (
          <li key={e.seq}>
            <span className="xs muted">{fmtAgo(e.at, "")} · {e.who}</span> <b className="xs">{e.kind}</b>
            {e.text && <div className="tk-etext">{e.text}</div>}
          </li>
        ))}
      </ol>
      <form
        className="tk-post"
        onSubmit={(e) => {
          e.preventDefault();
          if (note.trim()) void run("post", note.trim());
        }}
      >
        <input value={note} onChange={(e) => setNote(e.target.value)} placeholder="Add a note" aria-label="Add a note" />
        <button className="btn sm" disabled={busy || !note.trim()}>Post</button>
      </form>
    </aside>
  );
}

function NewTask({ tasks, onDone }: { tasks: BTask[]; onDone: () => void }) {
  const folders = useRecentFolders(20);
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [labels, setLabels] = useState("");
  const [cwd, setCwd] = useState("");
  const [agent, setAgent] = useState("");
  const [after, setAfter] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const pending = tasks.filter((t) => t.status !== "done" && t.status !== "cancelled");
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    try {
      await call("POST", "/api/board/tasks", { title, body, labels: labels.split(",").map((l) => l.trim()).filter(Boolean), cwd, agent, after });
      onDone();
    } catch (er) {
      showToast((er as Error).message);
    } finally {
      setBusy(false);
    }
  };
  return (
    <form className="tk-new" onSubmit={submit}>
      <input required value={title} onChange={(e) => setTitle(e.target.value)} placeholder="Title" aria-label="Title" />
      <textarea value={body} onChange={(e) => setBody(e.target.value)} placeholder="What to do (the agent sees this)" aria-label="Task text" rows={3} />
      <div className="tk-newrow">
        <input value={labels} onChange={(e) => setLabels(e.target.value)} placeholder="Labels, comma separated" aria-label="Labels" />
        <select value={cwd} onChange={(e) => setCwd(e.target.value)} aria-label="Project folder">
          <option value="">No project folder</option>
          {folders.map((f) => (
            <option key={f} value={f}>{projectName(f)} · {f}</option>
          ))}
        </select>
        <select value={agent} onChange={(e) => setAgent(e.target.value)} aria-label="Agent" disabled={!cwd}>
          <option value="">Any agent claims it</option>
          <option value="claude">Start Claude when ready</option>
          <option value="codex">Start Codex when ready</option>
        </select>
      </div>
      {pending.length > 0 && (
        <select multiple value={after} onChange={(e) => setAfter([...e.target.selectedOptions].map((o) => o.value))} aria-label="Waits for these tasks" className="tk-after">
          {pending.map((t) => (
            <option key={t.id} value={t.id}>Waits for: {t.title}</option>
          ))}
        </select>
      )}
      <div className="tk-newrow">
        <button className="btn sm" disabled={busy || !title.trim()}>Add task</button>
        {agent && <span className="xs muted">agent-monitor starts {agent} in {projectName(cwd)} as soon as the task is ready (at most 3 at a time).</span>}
      </div>
    </form>
  );
}
