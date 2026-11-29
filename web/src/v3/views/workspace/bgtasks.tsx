// Background tasks of a Claude session: the running list, and each task's live output on demand.
import { useEffect, useRef, useState } from "react";
import { fmtAgo } from "../../../lib/format";

export interface BgRun {
  id: string;
  label: string;
  tool: string;
  startedAt: number;
  task?: string;
}

/** The last lines a task wrote; polls every 2 s while shown. */
export function BgOutput({ sid, task }: { sid: string; task?: string }) {
  const [txt, setTxt] = useState<string | null>(null);
  const [err, setErr] = useState("");
  const pre = useRef<HTMLPreElement>(null);
  const [ask, setAsk] = useState(false);
  const [note, setNote] = useState("");
  const stopTask = async () => {
    setAsk(false);
    setNote("Stopping…");
    try {
      const r = await fetch("/api/bg/stop", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ session: sid, task }) });
      const d = await r.json().catch(() => null);
      setNote(r.ok ? "Stopped. The agent gets a notice that the command ended." : d?.error || `HTTP ${r.status}`);
    } catch (e) {
      setNote((e as Error).message);
    }
  };
  useEffect(() => {
    if (!task) return;
    let stop = false;
    const load = async () => {
      try {
        const r = await fetch(`/api/bg/output?session=${encodeURIComponent(sid)}&task=${encodeURIComponent(task)}`, { credentials: "same-origin", cache: "no-store" });
        const d = await r.json().catch(() => null);
        if (stop) return;
        if (!r.ok) setErr(d?.error || `HTTP ${r.status}`);
        else {
          setErr("");
          setTxt(d.text || "");
        }
      } catch (e) {
        if (!stop) setErr((e as Error).message);
      }
    };
    void load();
    const t = setInterval(() => !document.hidden && void load(), 2_000);
    return () => {
      stop = true;
      clearInterval(t);
    };
  }, [sid, task]);
  useEffect(() => {
    const el = pre.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [txt]);
  if (!task) return <div className="xs muted wbg-out">The agent has not reported this task's id yet, so its output is not available.</div>;
  if (err) return <div className="xs muted wbg-out">{err}</div>;
  if (txt === null) return <div className="xs muted wbg-out">Loading output…</div>;
  const canStop = task.startsWith("b");
  return (
    <>
      <pre ref={pre} className="mono xs wbg-out">
        {txt.trim() || "No output yet."}
      </pre>
      {canStop && (
        <div className="row xs" style={{ gap: 8, alignItems: "center" }}>
          {ask ? (
            <>
              <span>Stop this command?</span>
              <button className="btn sm deny" onClick={() => void stopTask()}>
                Stop it
              </button>
              <button className="btn sm ghost" onClick={() => setAsk(false)}>
                Keep it running
              </button>
            </>
          ) : (
            <button className="btn sm ghost" onClick={() => setAsk(true)} title="Ends the command; the agent sees that it ended">
              Stop
            </button>
          )}
          {note && <span className="muted">{note}</span>}
        </div>
      )}
    </>
  );
}

/** "2 tasks run in the background": each task opens its live output. */
export function BgLine({ sid, runs }: { sid: string; runs: BgRun[] }) {
  const [open, setOpen] = useState("");
  return (
    <div className="wactivity wbg" role="status" title="Commands and agents that run in the background; the agent continues when each one finishes">
      <span className="wic run wpulse">●</span> {runs.length === 1 ? "1 task runs" : `${runs.length} tasks run`} in the background:{" "}
      {runs.map((b, i) => (
        <span key={b.id}>
          {i > 0 && " · "}
          <button className="wbg-t" aria-expanded={open === b.id} onClick={() => setOpen(open === b.id ? "" : b.id)} title="Show its output">
            {b.label || b.tool} <span className="mute">{fmtAgo(b.startedAt, "")}</span> <span aria-hidden>{open === b.id ? "▾" : "▸"}</span>
          </button>
        </span>
      ))}
      {runs.filter((b) => b.id === open).map((b) => (
        <BgOutput key={b.id} sid={sid} task={b.task} />
      ))}
    </div>
  );
}
