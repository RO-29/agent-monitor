// Login cards: a terminal that waits for a sign-in, a password, or an answer to an agent's interactive run.
import { useEffect, useRef, useState } from "react";
import { fmtAgo, projectName } from "../../lib/format";
import { onLiveEvent } from "../../lib/ws";

export interface LoginFlow {
  id: string;
  kind: "device" | "callback" | "paste" | "password" | "run";
  cli?: string;
  url?: string;
  code?: string;
  port?: number;
  needEnter?: boolean;
  prompt?: string;
  screen?: string;
  runId?: string;
  command?: string;
  reason?: string;
  agent?: string;
  cwd?: string;
  title?: string;
  at: number;
}

async function post(id: string, action: string, body: object = {}) {
  const r = await fetch(`/api/logins/${encodeURIComponent(id)}/${action}`, { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
  const d = await r.json().catch(() => null);
  if (!r.ok) throw new Error(d?.error || `HTTP ${r.status}`);
  return d as { ok?: boolean; status?: number; text?: string };
}

export function LoginCards({ dock = false }: { dock?: boolean }) {
  const [list, setList] = useState<LoginFlow[]>([]);
  const runShown = useRef(false);
  runShown.current = list.some((f) => f.kind === "run");
  useEffect(() => {
    let stop = false;
    let busy = false;
    const load = async () => {
      if (busy || stop) return;
      busy = true;
      try {
        const r = await fetch("/api/logins", { credentials: "same-origin", cache: "no-store" });
        if (r.ok && !stop) setList(((await r.json()).logins || []) as LoginFlow[]);
      } catch {
        /* the next event or poll tries again */
      }
      busy = false;
    };
    void load();
    const off = onLiveEvent((e) => {
      if ((e as unknown as { kind?: string }).kind === "login") void load();
    });
    // A run's screen is not sent as an event, so poll fast while one shows.
    let n = 0;
    const t = setInterval(() => {
      n++;
      if (!document.hidden && (runShown.current || n % 30 === 0)) void load();
    }, 2_000);
    return () => {
      stop = true;
      off();
      clearInterval(t);
    };
  }, []);
  if (!list.length) return null;
  return (
    <div className={dock ? "dock-item" : undefined} style={{ display: "grid", gap: 10, marginBottom: dock ? 0 : 12 }} onKeyDown={(e) => e.stopPropagation()} aria-live="polite">
      {list.map((f) => (
        <LoginCard key={f.id} f={f} onDone={() => setList((l) => l.filter((x) => x.id !== f.id))} />
      ))}
    </div>
  );
}

const hostOf = (u?: string) => {
  try {
    return u ? new URL(u).host : "";
  } catch {
    return "";
  }
};

function heading(f: LoginFlow) {
  const who = f.cli || f.agent || projectName(f.cwd || "") || "A terminal";
  if (f.kind === "password") return `${who} asks for a password`;
  if (f.kind === "run") return `${who} runs a command that may wait for you`;
  return `${who} waits for you to sign in`;
}

function LoginCard({ f, onDone }: { f: LoginFlow; onDone: () => void }) {
  const ref = useRef<HTMLInputElement>(null);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState("");
  const [err, setErr] = useState("");
  const [hide, setHide] = useState(false);
  const act = async (fn: () => Promise<unknown>, done = false) => {
    setBusy(true);
    setErr("");
    try {
      await fn();
      if (ref.current) ref.current.value = "";
      if (done) onDone();
    } catch (e) {
      setErr((e as Error).message);
    }
    setBusy(false);
  };
  const value = () => {
    const v = ref.current?.value || "";
    if (!v.trim()) throw new Error("Type it first");
    return v;
  };
  const copy = (t: string) => navigator.clipboard?.writeText(t).then(() => setMsg("Copied"), () => setMsg("Select the code and copy it"));
  const host = hostOf(f.url);
  return (
    <form className="ibox" style={{ display: "grid", gap: 8 }} autoComplete="off" onSubmit={(e) => e.preventDefault()}>
      <div>
        <b>{heading(f)}</b> <span className="xs muted">{fmtAgo(f.at)}</span>
      </div>
      {f.reason && <div className="sm muted">{f.reason}</div>}
      {f.command && <code className="sm mono">{f.command}</code>}
      {f.url && host && (
        <a className="btn pri" style={{ justifySelf: "start" }} href={f.url} target="_blank" rel="noreferrer noopener">
          Open sign-in page ({host})
        </a>
      )}
      {f.kind === "device" && f.code && (
        <div className="row" style={{ gap: 8, alignItems: "center" }}>
          <span className="mono" style={{ fontSize: 22, letterSpacing: 2, userSelect: "all" }}>{f.code}</span>
          <button className="btn" type="button" onClick={() => void copy(f.code!)}>
            Copy code
          </button>
          {f.needEnter && (
            <button className="btn ghost" type="button" disabled={busy} onClick={() => void act(() => post(f.id, "key", { key: "Enter" }))}>
              Press Enter on the Mac
            </button>
          )}
        </div>
      )}
      {f.kind === "device" && <span className="xs muted">Open the page, sign in, and enter the code. The CLI on the Mac sees the sign-in by itself.</span>}
      {f.kind === "callback" && (
        <>
          <span className="xs muted">
            On the Mac this page finishes by itself. On another device the browser ends on a page that does not load (http://localhost:{f.port}). Copy that address and paste it here.
          </span>
          <input ref={ref} className="inp mono" placeholder={`http://localhost:${f.port}/…`} aria-label="Address after sign-in" spellCheck={false} />
          <div className="row" style={{ gap: 8 }}>
            <button
              className="btn pri"
              type="submit"
              disabled={busy}
              onClick={() =>
                void act(async () => {
                  const d = await post(f.id, "callback", { url: value() });
                  if (!d.ok) throw new Error(`The CLI answered ${d.status}: ${d.text || ""}`);
                  setMsg(d.text || "Signed in");
                }, true)
              }
            >
              Send to the Mac
            </button>
          </div>
        </>
      )}
      {f.kind === "paste" && (
        <>
          <input ref={ref} className="inp mono" placeholder="Code from the browser" aria-label="Code from the browser" spellCheck={false} />
          <button className="btn pri" type="submit" style={{ justifySelf: "start" }} disabled={busy} onClick={() => void act(() => post(f.id, "type", { text: value() }), true)}>
            Type it into the terminal
          </button>
        </>
      )}
      {f.kind === "password" && (
        <>
          <code className="sm mono">{f.prompt}</code>
          <input ref={ref} className="inp mono" type="password" name={`am-pw-${f.id}`} autoComplete="off" placeholder="Password" aria-label="Password" />
          <div className="row" style={{ gap: 8 }}>
            <button className="btn pri" type="submit" disabled={busy} onClick={() => void act(() => post(f.id, "type", { text: value(), secret: true }), true)}>
              Type it into the terminal
            </button>
            <span className="xs muted">It goes to the terminal through a tmux buffer. It never goes into the chat or a transcript.</span>
          </div>
        </>
      )}
      {f.kind === "run" && (
        <>
          {f.screen && (
            <pre className="mono xs" style={{ margin: 0, maxHeight: 220, overflow: "auto", whiteSpace: "pre-wrap", wordBreak: "break-all" }}>
              {f.screen}
            </pre>
          )}
          <input ref={ref} className="inp mono" type={hide ? "password" : "text"} placeholder="Answer" aria-label="Answer for the terminal" spellCheck={false} />
          <div className="row" style={{ gap: 8, flexWrap: "wrap" }}>
            <button className="btn pri" type="submit" disabled={busy} onClick={() => void act(() => post(f.id, "type", { text: value(), secret: hide }))}>
              Send
            </button>
            <button className="btn" type="button" disabled={busy} onClick={() => void act(() => post(f.id, "key", { key: "Enter" }))}>
              Enter
            </button>
            <button className="btn ghost" type="button" disabled={busy} onClick={() => void act(() => post(f.id, "key", { key: "C-c" }))}>
              Stop (Ctrl-C)
            </button>
            <label className="xs muted">
              <input type="checkbox" checked={hide} onChange={(e) => setHide(e.target.checked)} /> Hide what I type
            </label>
          </div>
        </>
      )}
      {f.kind !== "run" && (
        <button className="btn ghost xs" type="button" style={{ justifySelf: "start" }} disabled={busy} onClick={() => void act(() => post(f.id, "dismiss"), true)}>
          Dismiss
        </button>
      )}
      {msg && <span className="xs muted">{msg}</span>}
      {err && (
        <span className="xs err-t" role="alert">
          {err}
        </span>
      )}
    </form>
  );
}

/** Starts a command in a terminal on the Mac; its card then shows the output and takes answers. */
export function RunStarter() {
  const cmd = useRef<HTMLInputElement>(null);
  const cwd = useRef<HTMLInputElement>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const start = async () => {
    setBusy(true);
    setErr("");
    try {
      const command = cmd.current?.value.trim() || "";
      if (!command) throw new Error("Type a command first");
      const r = await fetch("/api/runs/start", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ command, cwd: cwd.current?.value.trim() || "" }) });
      if (!r.ok) throw new Error((await r.json().catch(() => null))?.error || `HTTP ${r.status}`);
      if (cmd.current) cmd.current.value = "";
    } catch (e) {
      setErr((e as Error).message);
    }
    setBusy(false);
  };
  return (
    <details className="ibox" style={{ marginTop: 12 }}>
      <summary className="sm">Run a command on the Mac</summary>
      <form style={{ display: "grid", gap: 8, marginTop: 8 }} onSubmit={(e) => (e.preventDefault(), void start())} autoComplete="off">
        <input ref={cmd} className="inp mono" placeholder="atlas auth login" aria-label="Command" spellCheck={false} />
        <input ref={cwd} className="inp mono" placeholder="Folder (default ~)" aria-label="Folder" spellCheck={false} />
        <div className="row" style={{ gap: 8 }}>
          <button className="btn pri" type="submit" disabled={busy}>
            {busy ? "Starting…" : "Run"}
          </button>
          <span className="xs muted">It runs in a terminal on the Mac. A card shows its output, sign-in links and password prompts. Stops after 1 hour.</span>
        </div>
        {err && (
          <span className="xs err-t" role="alert">
            {err}
          </span>
        )}
      </form>
    </details>
  );
}
