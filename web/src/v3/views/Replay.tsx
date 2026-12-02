// Session replay: messages and tool calls in time order with a scrubber.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link, useParams } from "react-router-dom";
import { api } from "../../api/client";
import type { SessionDetail } from "../../api/types";
import { fmtDur } from "../../lib/format";
import { useDocTitle } from "../../lib/title";
import { Markdown } from "../components/Markdown";
import { buildSteps, replayStats, stepLabel, stepPreview } from "./replayModel";
import "../styles/replay.css";

const clock = (ts: number) => (ts ? new Date(ts).toLocaleTimeString() : "");

function Block({ label, text }: { label: string; text: string }) {
  if (!text) return null;
  return (
    <details className="rpblock" open>
      <summary>{label}</summary>
      <pre>{text}</pre>
    </details>
  );
}

export default function Replay() {
  const { id = "" } = useParams();
  const sid = decodeURIComponent(id);
  useDocTitle("Replay");
  const [data, setData] = useState<SessionDetail | null>(null);
  const [err, setErr] = useState("");
  const [cur, setCur] = useState(0);
  const [playing, setPlaying] = useState(false);
  const listRef = useRef<HTMLOListElement>(null);

  useEffect(() => {
    let live = true;
    api.sessionDetail(sid).then((d) => live && setData(d)).catch((e) => live && setErr(String(e?.message || e)));
    return () => {
      live = false;
    };
  }, [sid]);

  const steps = useMemo(() => buildSteps(data), [data]);
  const stats = useMemo(() => replayStats(steps, data?.files), [steps, data]);
  const last = Math.max(0, steps.length - 1);
  const go = useCallback((n: number) => setCur(Math.min(last, Math.max(0, n))), [last]);

  useEffect(() => {
    if (!playing) return;
    if (cur >= last) return setPlaying(false);
    const t = setTimeout(() => setCur((c) => Math.min(last, c + 1)), 1000);
    return () => clearTimeout(t);
  }, [playing, cur, last]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const t = e.target as HTMLElement;
      if (/INPUT|TEXTAREA|SELECT/.test(t.tagName) && (t as HTMLInputElement).type !== "range") return;
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      if (e.key === "ArrowRight") go(cur + 1);
      else if (e.key === "ArrowLeft") go(cur - 1);
      else if (e.key === "Home") go(0);
      else if (e.key === "End") go(last);
      else if (e.key === " " && t.tagName !== "BUTTON" && t.tagName !== "SUMMARY") setPlaying((p) => !p);
      else return;
      e.preventDefault();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [cur, last, go]);

  useEffect(() => {
    listRef.current?.querySelector(".on")?.scrollIntoView({ block: "nearest" });
  }, [cur]);

  const step = steps[cur];
  if (err) return <div className="rplay"><div className="rphead">Could not load session. {err}</div></div>;
  if (!data) return <div className="rplay"><div className="rphead">Loading</div></div>;

  return (
    <div className="rplay">
      <div className="rphead">
        <Link className="btn sm ghost" to={`/session/${encodeURIComponent(sid)}`}>Back</Link>
        <b>{data.session?.title || sid}</b>
        <span>{stats.steps} steps</span>
        <span>{fmtDur(stats.durationMs)}</span>
        <span>{stats.toolCounts.reduce((n, [, c]) => n + c, 0)} tool calls</span>
        {stats.toolCounts.slice(0, 5).map(([n, c]) => (
          <span key={n} className="rpchip">{n} {c}</span>
        ))}
        {stats.files.length > 0 && <span>{stats.files.length} files</span>}
      </div>
      {!steps.length ? (
        <div className="rphead">Nothing to replay yet.</div>
      ) : (
        <>
          <div className="rpbar">
            <button className="btn sm" onClick={() => go(0)} aria-label="First">Start</button>
            <button className="btn sm" onClick={() => go(cur - 1)} disabled={cur === 0}>Prev</button>
            <button className="btn sm" onClick={() => (cur >= last ? (go(0), setPlaying(true)) : setPlaying(!playing))}>{playing ? "Pause" : "Play"}</button>
            <button className="btn sm" onClick={() => go(cur + 1)} disabled={cur >= last}>Next</button>
            <input type="range" min={0} max={last} value={cur} onChange={(e) => go(Number(e.target.value))} aria-label="Step" />
            <span className="rpcount">{cur + 1} / {steps.length}</span>
          </div>
          <div className="rpbody">
            <ol className="rplist" ref={listRef}>
              {steps.map((s) => (
                <li key={s.i} className={`${s.i === cur ? "on" : ""} ${s.kind}`}>
                  <button onClick={() => go(s.i)}>
                    <b>{stepLabel(s)}</b>
                    <span>{stepPreview(s)}</span>
                  </button>
                </li>
              ))}
            </ol>
            <div className="rpstep">
              <div className="rpmeta">
                {stepLabel(step)} · {clock(step.ts)}
                {step.kind === "msg" && step.msg.model ? ` · ${step.msg.model}` : ""}
              </div>
              {step.kind === "msg" ? (
                <Markdown text={step.msg.text} collapseAt={400} />
              ) : (
                <>
                  <Block label={`${step.tool.name} args`} text={step.tool.args} />
                  <Block label="result" text={step.tool.result} />
                </>
              )}
            </div>
          </div>
        </>
      )}
    </div>
  );
}
