import { useEffect, useMemo, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { fmtAgo, projectName } from "../../lib/format";
import { useDocTitle } from "../../lib/title";
import { showToast } from "../../app/toast";
import { ConfirmInline } from "../components/Confirm";
import { ProjectIcon } from "../components/ProjectIcon";
import { useRecentFolders } from "./workspace/NewThread";
import { useOrch, type OThreadStatus } from "../api/orch";
import { boardApi, ghIssueUrl, reloadTasks, useTaskEvents, useTasks, type BTask } from "../api/board";
import { useClaimKeys } from "../keys";
import "../styles/workspace.css";
import { IconBtn } from "../components/ui";

type ColKey = "wait" | "ready" | "work" | "review" | "recover" | "done";
const COLS: { key: ColKey; label: string; dot: string; has: (t: BTask) => boolean; drop?: string }[] = [
  { key: "wait", label: "Waiting", dot: "", has: (t) => t.status === "open" && t.blocked },
  { key: "ready", label: "Ready", dot: "need", has: (t) => t.status === "open" && !t.blocked, drop: "reopen" },
  { key: "work", label: "Working", dot: "run", has: (t) => t.status === "claimed" },
  { key: "review", label: "Review", dot: "need", has: (t) => t.status === "review" },
  { key: "recover", label: "Recover", dot: "err", has: (t) => t.status === "failed" || t.status === "cancelled" },
  { key: "done", label: "Done", dot: "ok", has: (t) => t.status === "done", drop: "complete" },
];

const AGENT_STATE: Partial<Record<OThreadStatus, { text: string; cls: string }>> = {
  starting: { text: "Agent starting", cls: "run" },
  running: { text: "Agent working", cls: "run" },
  waiting: { text: "Agent needs you", cls: "need" },
  error: { text: "Agent error", cls: "err" },
  idle: { text: "Agent stopped", cls: "" },
  closed: { text: "Agent closed", cls: "" },
};

const firstLine = (s?: string) => (s || "").trim().split("\n").find((l) => l.trim()) || "";
const typing = (e: KeyboardEvent) => {
  const t = e.target as HTMLElement | null;
  return !!t && (t.isContentEditable || ["INPUT", "TEXTAREA", "SELECT"].includes(t.tagName));
};

function useMedia(q: string) {
  const [n, setN] = useState(() => window.matchMedia(q).matches);
  useEffect(() => {
    const m = window.matchMedia(q);
    const on = () => setN(m.matches);
    m.addEventListener("change", on);
    return () => m.removeEventListener("change", on);
  }, [q]);
  return n;
}

const useNarrow = () => useMedia("(max-width: 760px)");
const useTouch = () => useMedia("(hover: none)");

async function run(p: Promise<unknown>) {
  try {
    await p;
    await reloadTasks();
    return true;
  } catch (e) {
    showToast("Task action failed", (e as Error).message, { kind: "alert" });
    return false;
  }
}

export default function Tasks() {
  useDocTitle("Tasks");
  const { tasks, err, paused } = useTasks();
  const [changing, setChanging] = useState(false);
  const [sp, setSp] = useSearchParams();
  const [open, setOpen] = useState<string | null>(() => sp.get("open"));
  const [adding, setAdding] = useState(() => sp.get("new") === "1");
  const [label, setLabel] = useState("");
  const [importing, setImporting] = useState(false);
  const [tab, setTab] = useState<ColKey>(() => (sp.get("open") ? "review" : "ready"));
  // A task alert links to /tasks?open=<id>.
  const openParam = sp.get("open");
  useEffect(() => {
    if (openParam) setOpen(openParam);
  }, [openParam]);
  const narrow = useNarrow();
  const touch = useTouch();
  const labels = useMemo(() => [...new Set((tasks || []).flatMap((t) => t.labels))].sort(), [tasks]);
  const shown = (tasks || []).filter((t) => !label || t.labels.includes(label));
  const byId = useMemo(() => new Map((tasks || []).map((t) => [t.id, t])), [tasks]);
  const cols = COLS.map((c) => ({ ...c, list: shown.filter(c.has).sort((a, b) => (c.key === "done" ? b.updatedAt - a.updatedAt : a.createdAt - b.createdAt)).slice(0, c.key === "done" ? 30 : 200) }));
  const sel = open ? byId.get(open) : undefined;

  // n adds a task, Esc closes, arrow keys move between cards.
  useClaimKeys(["n"]);
  const colsRef = useRef(cols);
  colsRef.current = cols;
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (typing(e) || e.metaKey || e.ctrlKey || e.altKey) return;
      if (e.key === "n") {
        e.preventDefault();
        setAdding(true);
      } else if (e.key === "Escape") {
        setOpen(null);
        setAdding(false);
      } else if (["ArrowUp", "ArrowDown", "ArrowLeft", "ArrowRight"].includes(e.key)) {
        const cs = colsRef.current.filter((c) => c.list.length);
        if (!cs.length) return;
        e.preventDefault();
        let ci = cs.findIndex((c) => c.list.some((t) => t.id === open));
        let ri = ci >= 0 ? cs[ci].list.findIndex((t) => t.id === open) : -1;
        if (ci < 0) {
          ci = 0;
          ri = 0;
        } else if (e.key === "ArrowDown") ri = Math.min(ri + 1, cs[ci].list.length - 1);
        else if (e.key === "ArrowUp") ri = Math.max(ri - 1, 0);
        else {
          ci = Math.max(0, Math.min(cs.length - 1, ci + (e.key === "ArrowRight" ? 1 : -1)));
          ri = Math.min(ri, cs[ci].list.length - 1);
        }
        const id = cs[ci].list[ri].id;
        setOpen(id);
        document.querySelector<HTMLElement>(`[data-task="${id}"]`)?.focus();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open]);

  const closeForm = () => {
    setAdding(false);
    if (sp.get("new")) setSp({}, { replace: true });
  };
  const empty = !!tasks && tasks.length === 0;
  return (
    <div className="view tk-view">
      <div className="bbar tk-actions">
        <b className="hidephone" style={{ fontSize: 14 }}>Tasks</b>
        {paused !== undefined && (
          <button className="btn sm" disabled={changing || !!err} aria-pressed={paused} onClick={async () => {
            setChanging(true);
            await run(boardApi.pause(!paused));
            setChanging(false);
          }}>{paused ? "Resume new work" : "Pause new work"}</button>
        )}
        {labels.length > 0 && (
          <select className="tk-sel" value={label} onChange={(e) => setLabel(e.target.value)} aria-label="Only this label">
            <option value="">All labels</option>
            {labels.map((l) => (
              <option key={l}>{l}</option>
            ))}
          </select>
        )}
        {(!empty || adding || importing) && (
          <>
        <button className="btn sm ml-auto" onClick={() => setImporting(!importing)} aria-expanded={importing}>
          Import from GitHub
        </button>
        <button className="btn sm pri" onClick={() => (adding ? closeForm() : setAdding(true))} aria-expanded={adding} title={touch ? "New task" : "New task (n)"}>
          {adding ? "Close" : "New task"}
        </button>
          </>
        )}
      </div>
      {paused && <div className="tk-err" role="status">New starts paused. Active attempts continue.</div>}
      {importing && <GhImport onDone={() => setImporting(false)} />}
      {adding && <TaskForm tasks={tasks || []} init={{ title: sp.get("title") || "", body: sp.get("body") || "", cwd: sp.get("cwd") || "" }} onDone={closeForm} />}
      {err && <div className="tk-err">The task board does not answer: {err}</div>}
      {empty && !adding && (
        <div className="tk-empty">
          <b>No tasks yet</b>
          <p>A task is a piece of work for an agent, for example "Fix the failing login test".</p>
          <ol>
            <li>Add a task and pick a project folder. agent-monitor starts Claude on it{touch ? "" : " (or press n)"}.</li>
            <li>Or leave the agent empty. Any running agent can take it.</li>
          </ol>
          <div className="tk-empty-acts">
            <button className="btn pri" onClick={() => setAdding(true)}>New task</button>
            <button className="btn" onClick={() => setImporting(true)}>Import from GitHub</button>
          </div>
        </div>
      )}
      {!empty && narrow && (
        <div className="tk-tabs seg" role="tablist" aria-label="Task columns">
          {cols.map((c) => (
            <button key={c.key} role="tab" aria-selected={tab === c.key} className={tab === c.key ? "on" : ""} onClick={() => setTab(c.key)}>
              {c.label} <span className="c">{c.list.length}</span>
            </button>
          ))}
        </div>
      )}
      {!empty && (
      <div className="tk-body">
        <div className={`cols tk-cols ${narrow ? "one" : ""}`}>
          {cols
            .filter((c) => !narrow || c.key === tab)
            .map((c) => (
              <Column key={c.key} c={c} list={c.list} open={open} byId={byId} setOpen={setOpen} narrow={narrow} />
            ))}
        </div>
        {sel && <TaskDetail key={sel.id} t={sel} paused={!!paused || changing || !!err} tasks={tasks || []} byId={byId} onClose={() => setOpen(null)} />}
      </div>
      )}
    </div>
  );
}

function Column({ c, list, open, byId, setOpen, narrow }: { narrow: boolean; c: (typeof COLS)[number]; list: BTask[]; open: string | null; byId: Map<string, BTask>; setOpen: (id: string | null) => void }) {
  const [over, setOver] = useState(false);
  return (
    <div
      className={`col tk-col ${over ? "over" : ""}`}
      onDragOver={(e) => {
        if (!c.drop) return;
        e.preventDefault();
        setOver(true);
      }}
      onDragLeave={() => setOver(false)}
      onDrop={(e) => {
        setOver(false);
        const id = e.dataTransfer.getData("text/x-task");
        const t = byId.get(id);
        if (!c.drop || !t || c.has(t) || !canMove(t, c.drop)) return;
        e.preventDefault();
        void run(boardApi.act(id, c.drop));
      }}
    >
      <div className="colh">
        {c.dot && <span className={`tk-dot ${c.dot}`} />}
        <span>{c.label}</span> <span className="c">{list.length}</span>
      </div>
      {list.length === 0 && <div className="xs muted" style={{ paddingLeft: 4 }}>{c.drop ? "empty (drop a card here)" : "empty"}</div>}
      {list.map((t) => (
        <div key={t.id} className="tk-cw">
          <TaskCard t={t} sel={t.id === open} byId={byId} onOpen={() => setOpen(t.id === open ? null : t.id)} />
          {narrow && <MoveMenu t={t} />}
        </div>
      ))}
    </div>
  );
}

function manualClaim(t: BTask) {
  return t.status === "claimed" && !t.threadId && t.claimer !== "starting" && !t.stopping;
}

function canMove(t: BTask, action: string) {
  if (t.stopping || t.requireReview) return false;
  if (action === "complete") return !t.blocked && (t.status === "open" || manualClaim(t) || t.status === "review");
  return action === "reopen" && t.status !== "claimed" && t.status !== "open";
}

function MoveMenu({ t }: { t: BTask }) {
  const to = COLS.filter((c) => c.drop && !c.has(t) && canMove(t, c.drop));
  if (!to.length) return null;
  return (
    <select className="tk-move" value="" aria-label={`Move ${t.title}`} onChange={(e) => e.target.value && void run(boardApi.act(t.id, e.target.value))}>
      <option value="">Move to</option>
      {to.map((c) => (
        <option key={c.key} value={c.drop}>{c.label}</option>
      ))}
    </select>
  );
}

function AgentState({ t }: { t: BTask }) {
  const orch = useOrch();
  const st = t.threadId ? orch.threads.get(t.threadId)?.status : undefined;
  const s = st && AGENT_STATE[st];
  if (!s) return t.claimer && t.status === "claimed" ? <span className="tk-who">{t.claimer}</span> : null;
  return (
    <span className={`tk-ag ${s.cls}`}>
      <span className={`tk-dot ${s.cls}`} />
      {s.text}
    </span>
  );
}

function TaskCard({ t, sel, byId, onOpen }: { t: BTask; sel: boolean; byId: Map<string, BTask>; onOpen: () => void }) {
  const waits = t.after.map((a) => byId.get(a)).filter((x): x is BTask => !!x && x.status !== "done");
  const res = (t.status === "review" || t.status === "done" || t.status === "failed") && firstLine(t.result);
  return (
    <button
      className={`tc tk-card ${sel ? "on" : ""}`}
      data-task={t.id}
      draggable={COLS.some(c => c.drop && canMove(t, c.drop))}
      onDragStart={(e) => {
        e.dataTransfer.setData("text/x-task", t.id);
        e.dataTransfer.effectAllowed = "move";
      }}
      onClick={onOpen}
      aria-pressed={sel}
    >
      <div className="tk-row">
        {t.cwd && <ProjectIcon name={projectName(t.cwd)} cwd={t.cwd} size={14} />}
        <span className="tk-title">{t.title}</span>
      </div>
      {res && <div className="tk-res">{res}</div>}
      <div className="tk-meta">
        {t.stopping && <span className="pill">Stopping</span>}
        {t.requireReview && <span className="pill">Manual review</span>}
        {t.status === "failed" && <span className="pill p-err">failed</span>}
        {t.status === "cancelled" && <span className="pill">cancelled</span>}
        {t.agent && t.status === "open" && <span className="pill p-run">starts {t.agent}</span>}
        {t.status === "claimed" && <AgentState t={t} />}
        {t.labels.map((l) => (
          <span key={l} className="tk-label">{l}</span>
        ))}
        {t.ext?.startsWith("gh:") && <span className="tk-label">{t.ext.slice(3)}</span>}
        <span className="xs muted ml-auto">{fmtAgo(t.updatedAt, "")}</span>
      </div>
      {waits.length > 0 && <div className="xs muted tk-wait">Waits for: {waits.map((w) => w.title + " (" + w.status + ")").join(", ")}</div>}
    </button>
  );
}

function TaskDetail({ t, paused, tasks, byId, onClose }: { t: BTask; paused: boolean; tasks: BTask[]; byId: Map<string, BTask>; onClose: () => void }) {
  const events = useTaskEvents(t.id, t.updatedAt);
  const [note, setNote] = useState("");
  const [result, setResult] = useState("");
  const [busy, setBusy] = useState(false);
  const [editing, setEditing] = useState(false);
  const act = async (action: string, text = "") => {
    setBusy(true);
    if ((await run(boardApi.act(t.id, action, text))) && action === "post") setNote("");
    setBusy(false);
  };
  const ready = t.status === "open" && !t.blocked;
  const descendants = new Set([t.id]);
  for (let n = 0; n !== descendants.size;) {
    n = descendants.size;
    for (const child of tasks) if (child.after.some((id) => descendants.has(id))) descendants.add(child.id);
  }
  const children = tasks.filter((x) => x.id !== t.id && descendants.has(x.id) && x.status !== "done");
  if (editing)
    return (
      <aside className="tk-detail" aria-label={`Edit task ${t.title}`}>
        <TaskForm tasks={tasks} edit={t} onDone={() => setEditing(false)} />
      </aside>
    );
  return (
    <aside className="tk-detail" aria-label={`Task ${t.title}`}>
      <div className="tk-dh">
        <b>{t.title}</b>
        <button className="btn sm ml-auto" onClick={() => setEditing(true)}>
          Edit
        </button>
        <IconBtn icon="close" className="btn sm" label="Close the task (Esc)" onClick={onClose} />
      </div>
      <div className="xs muted">
        {t.status}
        {t.blocked ? " · waits for another task" : ""}
        {t.cwd ? ` · ${t.cwd}` : ""}
      </div>
      {t.status === "claimed" && <AgentState t={t} />}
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
      {ghIssueUrl(t.ext) && (
        <a className="xs" href={ghIssueUrl(t.ext)!} target="_blank" rel="noreferrer">
          Open issue {t.ext!.slice(3)}
        </a>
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
      {!!t.attempts?.length && (
        <details open={t.status === "review"}>
          <summary>Compare attempts ({t.attempts.length})</summary>
          {t.attempts.map((a, i) => (
            <div key={a.id}>
              <b>#{i + 1} · {a.status}</b> · {fmtAgo(a.startedAt, "")}{" "}
              {a.threadId && <Link to={`/w/${encodeURIComponent(a.threadId)}`}>Inspect run</Link>}
              {a.result && <pre className="tk-pre">{a.result}</pre>}
            </div>
          ))}
        </details>
      )}
      {children.length > 0 && <div className="xs">Dependent work
        {children.map((x) => <div key={x.id}><Link to={`/tasks?open=${encodeURIComponent(x.id)}`}>{x.title}</Link> · {x.stopping ? "stopping" : x.blocked ? "blocked" : x.status}</div>)}
      </div>}
      {t.stopping && <div role="status">Waiting for the agent to stop.</div>}
      {t.status === "review" && <div className="xs">Edit the task instructions before requesting changes.{t.agent && " The agent restarts when ready."}</div>}
      <div className="tk-acts">
        {ready && t.cwd && (
          <button className="btn sm" disabled={busy || paused} onClick={() => act("start")}>
            Start {t.agent || "claude"} on it
          </button>
        )}
        {!t.blocked && (t.status === "review" || (!t.requireReview && (ready || manualClaim(t)))) && (
          <button className="btn sm" disabled={busy} onClick={() => act("complete")}>
            {t.status === "review" ? "Accept" : "Mark done"}
          </button>
        )}
        {manualClaim(t) && t.requireReview && !t.blocked && (
          <>
            <textarea aria-label="Result for review" placeholder="Result for review" value={result} onChange={(e) => setResult(e.target.value)} />
            <button className="btn sm" disabled={busy || !result.trim()} onClick={() => act("complete", result.trim())}>Submit for review</button>
          </>
        )}
        {(t.status === "review" || t.status === "failed" || t.status === "cancelled" || t.status === "done") && (
          <button className="btn sm" disabled={busy} onClick={() => act("reopen")}>
            {t.status === "review" ? "Request changes" : "Reopen"}
          </button>
        )}
        {t.status !== "cancelled" && t.status !== "done" && (
          <ConfirmInline label="Cancel this task" prompt="Stop? Changes will remain." className="btn sm" disabled={busy || t.stopping} onConfirm={() => act("cancel")}>
            {t.status === "claimed" ? "Stop attempt" : "Cancel"}
          </ConfirmInline>
        )}
        {t.threadId && t.status === "claimed" && (
          <ConfirmInline label="Stop task tree" prompt="Stop this attempt and its child threads? Changes will remain." className="btn sm" disabled={busy || t.stopping} onConfirm={() => act("cancel-tree")}>
            Stop task tree
          </ConfirmInline>
        )}
      </div>
      {t.status === "done" && ghIssueUrl(t.ext) && <GhComment t={t} />}
      <div className="tk-sub">Activity</div>
      <ol className="tk-events">
        {events.map((e) => (
          <li key={e.seq}>
            <span className="xs muted">
              {fmtAgo(e.at, "")} · {e.who}
            </span>{" "}
            <b className="xs">{e.kind}</b>
            {e.text && <div className="tk-etext">{e.text}</div>}
          </li>
        ))}
      </ol>
      <form
        className="tk-post"
        onSubmit={(e) => {
          e.preventDefault();
          if (note.trim()) void act("post", note.trim());
        }}
      >
        <input value={note} onChange={(e) => setNote(e.target.value)} placeholder="Add a note" aria-label="Add a note" />
        <button className="btn sm" disabled={busy || !note.trim()}>
          Post
        </button>
      </form>
    </aside>
  );
}

function GhImport({ onDone }: { onDone: () => void }) {
  const [repo, setRepo] = useState("");
  const [label, setLabel] = useState("");
  const [busy, setBusy] = useState(false);
  const go = async () => {
    if (!repo.trim() || busy) return;
    setBusy(true);
    try {
      const r = await boardApi.importGitHub(repo.trim(), label.trim() || undefined);
      showToast("GitHub import", `${r.created} created, ${r.skipped} skipped, ${r.errors.length} errors`, { kind: r.errors.length ? "alert" : "info" });
      await reloadTasks();
      onDone();
    } catch (e) {
      showToast("GitHub import failed", (e as Error).message, { kind: "alert" });
    }
    setBusy(false);
  };
  return (
    <form
      className="tk-new"
      onSubmit={(e) => {
        e.preventDefault();
        void go();
      }}
    >
      <div className="tk-newrow">
        <input required autoFocus value={repo} onChange={(e) => setRepo(e.target.value)} placeholder="owner/name" aria-label="Repository" />
        <input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="Only this label (optional)" aria-label="Issue label" />
        <button className="btn sm" disabled={busy || !repo.trim()}>
          {busy ? "Importing" : "Import open issues"}
        </button>
        <button type="button" className="btn sm" onClick={onDone}>
          Cancel
        </button>
      </div>
      <span className="xs muted">Imports up to 50 open issues with the gh tool. Issues you imported before are skipped.</span>
    </form>
  );
}

function GhComment({ t }: { t: BTask }) {
  const [text, setText] = useState(t.result || "");
  const [busy, setBusy] = useState(false);
  return (
    <div className="tk-ghc">
      <textarea value={text} onChange={(e) => setText(e.target.value)} rows={3} aria-label="Comment for the issue" />
      <ConfirmInline
        label="Comment on the issue"
        prompt="Post to GitHub?"
        className="btn sm"
        disabled={busy || !text.trim()}
        onConfirm={async () => {
          setBusy(true);
          try {
            await boardApi.commentGitHub(t.id, text);
            showToast("Comment posted", t.ext!.slice(3));
          } catch (e) {
            showToast("Comment failed", (e as Error).message, { kind: "alert" });
          }
          setBusy(false);
        }}
      >
        Comment on issue
      </ConfirmInline>
    </div>
  );
}

/** New task, or edit of one: title, text, labels, folder, agent and the tasks it waits for. */
function TaskForm({ tasks, edit, init, onDone }: { tasks: BTask[]; edit?: BTask; init?: { title: string; body: string; cwd: string }; onDone: () => void }) {
  const touch = useTouch();
  const folders = useRecentFolders(20);
  const [title, setTitle] = useState(edit?.title || init?.title || "");
  const [body, setBody] = useState(edit?.body || init?.body || "");
  const [labels, setLabels] = useState((edit?.labels || []).join(", "));
  const [cwd, setCwd] = useState(edit?.cwd || init?.cwd || "");
  const [agent, setAgent] = useState(init?.cwd ? "claude" : "");
  const [requireReview, setRequireReview] = useState(false);
  const [after, setAfter] = useState<string[]>(edit?.after || []);
  const [busy, setBusy] = useState(false);
  const pending = tasks.filter((t) => t.id !== edit?.id && t.status !== "done" && t.status !== "cancelled");
  const folderList = cwd && !folders.includes(cwd) ? [cwd, ...folders] : folders;
  const save = async () => {
    if (!title.trim() || busy) return;
    setBusy(true);
    const ls = labels
      .split(",")
      .map((l) => l.trim())
      .filter(Boolean);
    const ok = await run(edit ? boardApi.edit(edit.id, { title, body, labels: ls, after }) : boardApi.create({ title, body, labels: ls, cwd, agent, after, requireReview }));
    setBusy(false);
    if (ok) onDone();
  };
  return (
    <form
      className="tk-new"
      onSubmit={(e) => {
        e.preventDefault();
        void save();
      }}
      onKeyDown={(e) => {
        if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
          e.preventDefault();
          void save();
        }
      }}
    >
      <input required autoFocus value={title} onChange={(e) => setTitle(e.target.value)} placeholder="Title" aria-label="Title" />
      <textarea value={body} onChange={(e) => setBody(e.target.value)} placeholder="What to do (the agent sees this)" aria-label="Task text" rows={4} />
      <div className="tk-newrow">
        <input value={labels} onChange={(e) => setLabels(e.target.value)} placeholder="Labels, comma separated" aria-label="Labels" />
        {!edit && (
          <select
            value={cwd}
            onChange={(e) => {
              const v = e.target.value;
              if (v && !cwd && !agent) setAgent("claude");
              if (!v) setAgent("");
              setCwd(v);
            }}
            aria-label="Project folder"
          >
            <option value="">No project folder</option>
            {folderList.map((f) => (
              <option key={f} value={f}>
                {projectName(f)} · {f}
              </option>
            ))}
          </select>
        )}
        {!edit && (
          <select value={agent} onChange={(e) => setAgent(e.target.value)} aria-label="Agent" disabled={!cwd}>
            <option value="">Any agent can take it</option>
            <option value="claude">Start Claude when ready</option>
            <option value="codex">Start Codex when ready</option>
          </select>
        )}
      </div>
      {!edit && <label className="xs"><input type="checkbox" checked={requireReview} onChange={(e) => setRequireReview(e.target.checked)} /> Require my acceptance before dependent work starts</label>}
      {pending.length > 0 && (
        <fieldset className="tk-after">
          <legend className="xs muted">Waits for</legend>
          {pending.map((t) => (
            <label key={t.id}>
              <input type="checkbox" checked={after.includes(t.id)} onChange={(e) => setAfter(e.target.checked ? [...after, t.id] : after.filter((x) => x !== t.id))} />
              {t.title}
            </label>
          ))}
        </fieldset>
      )}
      <div className="tk-newrow">
        <button className="btn sm" disabled={busy || !title.trim()}>
          {edit ? "Save" : "Add task"}
          {!touch && <span className="kbd">⌘↵</span>}
        </button>
        <button type="button" className="btn sm" onClick={onDone}>
          Cancel
        </button>
        {!edit && agent && <span className="xs muted">agent-monitor starts {agent} in {projectName(cwd)} when the task is ready (at most 3 at a time).</span>}
      </div>
    </form>
  );
}
