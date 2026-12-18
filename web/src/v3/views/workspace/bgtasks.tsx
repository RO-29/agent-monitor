// Background tasks of a Claude session: the running list, and each task's live output on demand.
import { useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { everyVisible } from "../../../lib/poll";
import { fmtAgo } from "../../../lib/format";

export interface BgRun {
  id: string;
  label: string;
  tool: string;
  startedAt: number;
  task?: string;
}

/** The last lines a task wrote; polls every 2 s while shown, and stops when the task ends. */
export function BgOutput({ sid, task, base = "", ended = false }: { sid: string; task?: string; base?: string; ended?: boolean }) {
  const [txt, setTxt] = useState<string | null>(null);
  const [err, setErr] = useState("");
  const [source, setSource] = useState("");
  const [redirectedTo, setRedirectedTo] = useState<string[]>([]);
  const pre = useRef<HTMLPreElement>(null);
  const activeKey = useRef("");
  const [ask, setAsk] = useState(false);
  const [note, setNote] = useState("");
  const [end, setEnd] = useState<{ status: string; summary?: string } | null>(null);
  const key = `${base}|${sid}|${task || ""}`;
  activeKey.current = key;
  const stopTask = async () => {
    const reqKey = key;
    setAsk(false);
    setNote("Stopping…");
    try {
      const r = await fetch(`${base}/api/bg/stop`, { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ session: sid, task }) });
      const d = await r.json().catch(() => null);
      if (activeKey.current !== reqKey) return;
      setNote(r.ok ? "Stopped. The agent gets a notice that the command ended." : d?.error || `HTTP ${r.status}`);
    } catch (e) {
      if (activeKey.current === reqKey) setNote((e as Error).message);
    }
  };
  useEffect(() => {
    setTxt(null);
    setErr("");
    setSource("");
    setRedirectedTo([]);
    setEnd(null);
    setAsk(false);
    setNote("");
    if (!task) return;
    let stop = false;
    let inFlight = false;
    let reqGen = 0;
    let ctrl: AbortController | null = null;
    let stopPoll: (() => void) | null = null;
    const stopLoop = () => {
      stop = true;
      ctrl?.abort();
      ctrl = null;
      stopPoll?.();
      stopPoll = null;
    };
    const load = async () => {
      if (stop || inFlight) return;
      inFlight = true;
      const gen = ++reqGen;
      const c = new AbortController();
      ctrl = c;
      try {
        const r = await fetch(`${base}/api/bg/output?session=${encodeURIComponent(sid)}&task=${encodeURIComponent(task)}`, { credentials: "same-origin", cache: "no-store", signal: c.signal });
        const d = await r.json().catch(() => null);
        if (stop || gen !== reqGen) return;
        const redirs = Array.isArray(d?.redirectedTo) ? d.redirectedTo.filter((x: unknown): x is string => typeof x === "string") : [];
        setRedirectedTo(redirs);
        if (!r.ok) {
          setErr(d?.error || `HTTP ${r.status}`);
          if (d?.done) {
            setEnd({ status: d.status || "completed", summary: d.summary });
            stopLoop();
          }
        } else {
          setErr("");
          setTxt(d?.text || "");
          setSource(typeof d?.source === "string" ? d.source : "");
          if (d?.done) {
            setEnd({ status: d.status || "completed", summary: d.summary });
            stopLoop();
          }
        }
      } catch (e) {
        if (!stop && gen === reqGen && (e as Error).name !== "AbortError") setErr((e as Error).message);
      } finally {
        if (ctrl === c) ctrl = null;
        inFlight = false;
      }
    };
    void load();
    stopPoll = everyVisible(() => void load(), 2_000);
    return () => {
      stopLoop();
    };
  }, [sid, task, base]);
  useEffect(() => {
    const el = pre.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [txt]);
  if (!task) return <div className="wbg-body"><div className="wbg-out wbg-empty">The agent has not reported this task's id yet, so its output is not available.</div></div>;
  if (err) {
    return (
      <div className="wbg-body">
        <div className="wbg-out wbg-empty">
          {err}
          {redirectedTo.length > 0 ? ` Redirected to ${redirectedTo.join(", ")}.` : ""}
        </div>
        {end && (
          <div className={end.status === "completed" ? "wbg-end" : "wbg-end wbg-err"} role="status">
            Ended: {end.status}
            {end.summary ? ` · ${end.summary}` : ""}
          </div>
        )}
      </div>
    );
  }
  if (txt === null) return <div className="wbg-body"><div className="wbg-out wbg-empty">Loading output…</div></div>;
  const canStop = !ended && !end && task.startsWith("b");
  const trimmed = txt.trim();
  const emptyText = redirectedTo.length
    ? `No output yet. Redirected to ${redirectedTo.join(", ")}.`
    : "No output yet.";
  return (
    <div className="wbg-body">
      {source && trimmed && <div className="wbg-src">Output from {source}</div>}
      <pre ref={pre} className="wbg-out">
        {trimmed || emptyText}
      </pre>
      {end && (
        <div className={end.status === "completed" ? "wbg-end" : "wbg-end wbg-err"} role="status">
          Ended: {end.status}
          {end.summary ? ` · ${end.summary}` : ""}
        </div>
      )}
      {canStop && (
        <div className="wbg-acts">
          {ask ? (
            <>
              <span className="wbg-ask">Stop this command?</span>
              <button type="button" className="wbg-btn wbg-danger" onClick={() => void stopTask()}>
                Stop it
              </button>
              <button type="button" className="wbg-btn" onClick={() => setAsk(false)}>
                Keep it running
              </button>
            </>
          ) : (
            <button type="button" className="wbg-btn wbg-stop" onClick={() => setAsk(true)} title="Ends the command; the agent sees that it ended">
              Stop
            </button>
          )}
          {note && <span className="wbg-note">{note}</span>}
        </div>
      )}
    </div>
  );
}

/** "2 tasks run in the background": each task opens its live output. */
export function BgLine({ sid, runs }: { sid: string; runs: BgRun[] }) {
  const [open, setOpen] = useState("");
  return (
    <div className="wactivity wbg" role="status" title="Commands and agents that run in the background; the agent continues when each one finishes">
      <div className="wbg-hd">
        <span className="wic run wpulse" aria-hidden="true">●</span>
        <span className="wbg-hd-tx">
          {runs.length === 1 ? "1 task runs" : `${runs.length} tasks run`} in the background:{" "}
          {runs.map((b, i) => (
            <span key={b.id}>
              {i > 0 && " · "}
              <button type="button" className="wbg-t" aria-expanded={open === b.id} onClick={() => setOpen(open === b.id ? "" : b.id)} title="Show its output">
                {b.label || b.tool} <span className="mute">{fmtAgo(b.startedAt, "")}</span> <span aria-hidden="true">{open === b.id ? "▾" : "▸"}</span>
              </button>
            </span>
          ))}
        </span>
      </div>
      {runs.filter((b) => b.id === open).map((b) => (
        <BgOutput key={b.id} sid={sid} task={b.task} />
      ))}
    </div>
  );
}

/** Every background task on this Mac, above the thread list; a row opens its output, the name opens its thread. */
export function BgAll({ rows }: { rows: { id: string; title: string; machine?: string; watched?: { session?: { id: string; state?: string; bgRunning?: BgRun[] } } }[] }) {
  const [open, setOpen] = useState("");
  const [hide, setHide] = useFoldState();
  const peers = usePeerBg();
  const local = rows.flatMap((r) => {
    const s = r.watched?.session;
    if (r.machine || !s || s.state === "completed" || s.state === "abandoned") return [];
    return (s.bgRunning || []).map((b) => ({ b, sid: s.id, thread: r.id as string | undefined, title: r.title, machine: "", key: b.id }));
  });
  const all = [...local, ...peers.flatMap((p) => p.items.flatMap((it) => it.runs.map((b) => ({ b, sid: it.session, thread: undefined, title: it.title || it.cwd.split("/").pop() || it.session, machine: p.name, key: p.name + b.id }))))];
  if (!all.length) return null;
  return (
    <div className="wbg-all">
      <button className="wbg-all-h" aria-expanded={!hide} onClick={() => setHide(!hide)}>
        <span className="wbg-all-dot wpulse" aria-hidden="true" />
        <span>Background</span>
        <span className="wbg-all-n">{all.length}</span>
        <span aria-hidden="true">{hide ? "▸" : "▾"}</span>
      </button>
      {!hide &&
        all.map(({ b, sid, thread, title, machine, key }) => (
          <div key={key} className="wbg-all-r">
            <div className="wbg-all-line">
              <button className="wbg-t" aria-expanded={open === key} onClick={() => setOpen(open === key ? "" : key)} title="Show its output">
                {b.label || b.tool} <span className="mute">{fmtAgo(b.startedAt, "")}</span>
              </button>
              {thread ? (
                <Link className="wbg-all-th" to={`/w/${encodeURIComponent(thread)}`} title={title}>
                  {title}
                </Link>
              ) : (
                <span className="wbg-all-th" title={`${title} · ${machine}`}>
                  {title} · {machine}
                </span>
              )}
            </div>
            {open === key && <BgOutput sid={sid} task={b.task} base={machine ? `/api/m/${encodeURIComponent(machine)}` : ""} />}
          </div>
        ))}
    </div>
  );
}

// Collapsed by default so background jobs do not push active threads down the sidebar.
function useFoldState(): [boolean, (v: boolean) => void] {
  const [v, setV] = useState(() => {
    try {
      return localStorage.getItem("am.bgAll.open") !== "1";
    } catch {
      return true;
    }
  });
  return [
    v,
    (n: boolean) => {
      setV(n);
      try {
        localStorage.setItem("am.bgAll.open", n ? "0" : "1");
      } catch {
        /* the fold just does not persist */
      }
    },
  ];
}

interface PeerBg {
  name: string;
  items: { session: string; title: string; cwd: string; runs: BgRun[] }[];
}

/** Running background tasks on the other machines, read through the peer link every 15 s while the tab shows. */
function usePeerBg(): PeerBg[] {
  const [list, setList] = useState<PeerBg[]>([]);
  useEffect(() => {
    let live = true;
    const load = async () => {
      try {
        const r = await fetch("/api/peers", { cache: "no-store", credentials: "same-origin" });
        if (!r.ok) return;
        const names = (((await r.json()).peers || []) as { name: string; status?: string }[]).filter((p) => p.status === "online").map((p) => p.name);
        const got = await Promise.all(
          names.map(async (name) => {
            const x = await fetch(`/api/m/${encodeURIComponent(name)}/api/bg/running`, { cache: "no-store", credentials: "same-origin" }).catch(() => null);
            const d = x && x.ok ? await x.json().catch(() => null) : null;
            return { name, items: (d?.running || []) as PeerBg["items"] };
          }),
        );
        if (live) setList(got.filter((g) => g.items.length));
      } catch {
        /* the next round tries again */
      }
    };
    void load();
    const stop = everyVisible(() => void load(), 15_000);
    return () => {
      live = false;
      stop();
    };
  }, []);
  return list;
}
