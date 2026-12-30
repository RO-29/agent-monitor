// A thread on another machine, in the same conversation view; the grant there decides what works.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import { showToast } from "../../../app/toast";
import { useDraft, clearSent } from "../../../lib/draft";
import { canAct, levelText, machineBase, peerKey, useFleet } from "../../api/fleet";
import { useViewing } from "../../../lib/viewing";
import { req } from "../../api/orch";
import { agentName } from "../../live";
import { Boundary } from "../../components/Boundary";
import { SubagentOpenCtx } from "../../components/Markdown";
import { openSubagentLink } from "../../lib/subagentLink";
import { blocksOf, RunBlock, useTick } from "./DrivenChat";
import { scrollFeedToBottom, syncFeedTopAttr, useKeepPlace, useStickBottom } from "./ScrollJump";
import { Composer } from "./Composer";
import { ListShowBtn, TopReveal } from "./barToggles";
import { ReaderBarControls } from "./ReaderControls";
import { TermQuestionCard, termQuestionShown, useTermQuestion } from "./TermQuestion";
import { useWatchedFeed } from "./watched";
import { PeerSessionNeeds } from "../peers";
import type { WRow } from "./rows";

const enc = encodeURIComponent;

export function PeerChat({ row, onBack }: { row: WRow; onBack?: () => void }) {
  const t = row.peer!;
  const machine = row.machine!;
  const nav = useNavigate();
  const fleet = useFleet();
  const act = canAct(row.level);
  const subCtxRef = useRef({ agent: row.agent, machine, peerThreads: fleet.threads, nav });
  subCtxRef.current = { agent: row.agent, machine, peerThreads: fleet.threads, nav };
  const openSubagent = useCallback((targetId: string) => {
    const cur = subCtxRef.current;
    return openSubagentLink(targetId, {
      preferredAgent: cur.agent,
      peer: cur.machine,
      peerThreads: cur.peerThreads,
      navigate: (p) => cur.nav(p),
    });
  }, []);
  const sid = t.sessions?.[t.sessions.length - 1] || t.id;
  const running = t.state === "running";
  const feed = useWatchedFeed(sid, t.id, running, true, machine);
  const tq = useTermQuestion(sid, true, machine);
  // The daemon relays this machine's change events for the threads reported here.
  useViewing([peerKey(machine, t.id), peerKey(machine, sid)]);
  const now = useTick(running);
  const f = feed.feed;
  const blocks = useMemo(() => (f ? blocksOf(f.items, f.runs) : []), [f]);
  const [text, setText] = useDraft("w:" + row.id);
  const [busy, setBusy] = useState(false);
  const [resuming, setResuming] = useState(false);
  const ended =
    row.threadStatus === "done" ||
    row.status.toLowerCase() === "done" ||
    t.state === "completed" ||
    t.state === "abandoned" ||
    t.phase === "done";
  const scroller = useRef<HTMLDivElement>(null);
  const keepPlace = useKeepPlace(scroller);
  const pinned = useRef(true);
  useEffect(() => {
    const el = scroller.current;
    if (!el) return;
    if (pinned.current) scrollFeedToBottom(el);
    else syncFeedTopAttr(el);
  }, [f?.items.length]);
  useStickBottom(scroller, pinned, row.id);

  const send = async () => {
    const body = text.trim();
    if (!body || busy || !act || ended) return;
    setBusy(true);
    try {
      const r = await req<{ queued?: boolean; transport?: string; panel?: string; menu?: boolean }>(
        "POST",
        `${machineBase(machine)}/api/session/${enc(sid)}/cli-queue/send`,
        { text: body },
      );
      setText(clearSent(text));
      if (r?.panel) {
        showToast(
          body.split(/\s/)[0] || `Sent to ${machine}`,
          r.menu ? `A menu is open in the terminal on ${machine}. Answer it there.` : undefined,
          { output: r.panel },
        );
      } else if (r?.menu) {
        showToast(`Menu open on ${machine}`, `A menu is open in the terminal on ${machine}. Answer it there.`);
      } else if (r?.queued) {
        showToast(`Queued on ${machine}`, r.transport ? `Queued via ${r.transport}. Sends on the next turn.` : "Sends on the next turn.");
      }
    } catch (e) {
      showToast(`Could not send to ${machine}`, (e as Error).message, { kind: "alert" });
    } finally {
      setBusy(false);
    }
  };

  const resume = async () => {
    if (resuming || !act) return;
    setResuming(true);
    try {
      const prompt = text.trim();
      const r = await req<{ ok?: boolean; terminal?: { session?: string; hostId?: string } }>(
        "POST",
        `${machineBase(machine)}/api/session/resume/${enc(sid)}`,
        { prompt, attachments: [] },
      );
      if (prompt) setText(clearSent(text));
      showToast(
        `Resumed on ${machine}`,
        r?.terminal?.session
          ? `tmux session ${r.terminal.session}${prompt ? ". Your message goes there." : "."}`
          : prompt
            ? "Your message goes there."
            : "The session is live again.",
      );
      feed.retry?.();
    } catch (e) {
      showToast(`Could not resume on ${machine}`, (e as Error).message, { kind: "alert" });
    } finally {
      setResuming(false);
    }
  };

  return (
    <SubagentOpenCtx.Provider value={openSubagent}>
    <section className="wchat" aria-label="Thread">
      <TopReveal />
      <div className="wbar">
        {onBack && (
          <button className="btn sm ghost wback" onClick={onBack} aria-label="Back to threads">
            ‹
          </button>
        )}
        <ListShowBtn />
        <div className="wcrumb">
          <b className="trunc" title={row.title}>
            {row.title}
          </b>
        </div>
        <span className="wstat">{row.status}</span>
        <span className="sp" />
        <ReaderBarControls feedRef={scroller} />
        <span className="wmach" title={`This thread runs on ${machine}. This machine has ${levelText(row.level)} access there.`}>
          {machine} · {levelText(row.level)}
        </span>
      </div>
      {f && feed.error && feed.error !== "waiting" && (
        <div
          className="werr"
          role="status"
          style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: 8, margin: "8px 12px 0" }}
        >
          <span>Transcript on {machine} may be outdated: {feed.error}</span>
          {feed.retry && (
            <button type="button" className="btn xs ghost" onClick={() => feed.retry?.()}>
              Retry
            </button>
          )}
        </div>
      )}
      <div
        className="wfeed"
        ref={scroller}
        data-scroll-at-top="true"
      >
        {!f && !feed.error && (
          <div className="skel">
            <i style={{ width: "60%" }} />
            <i style={{ width: "85%" }} />
          </div>
        )}
        {!f && feed.error && feed.error !== "waiting" && (
          <div className="werr" role="status" style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: 8 }}>
            <span>Could not read this session on {machine}: {feed.error}</span>
            {feed.retry && (
              <button type="button" className="btn xs ghost" onClick={() => feed.retry?.()}>
                Retry
              </button>
            )}
          </div>
        )}
        {f && blocks.length === 0 && <div className="state">No messages in this session yet.</div>}
        {feed.loadEarlier && (
          <button className="wearlier" disabled={feed.earlierBusy} onClick={() => (keepPlace(), feed.loadEarlier?.())}>
            {feed.earlierBusy ? "Loading earlier turns…" : "Show earlier turns"}
          </button>
        )}
        {blocks.map((b) => (
          <RunBlock key={b.key} run={b.run} items={b.items} now={now} />
        ))}
        <PeerSessionNeeds peer={machine} ids={[sid, t.id]} act={act} />
        {termQuestionShown(tq.q) &&
          (act ? (
            <Boundary what="This question">
              <TermQuestionCard sessionId={sid} st={tq} agent={agentName(row.agent)} machine={machine} />
            </Boundary>
          ) : (
            <div className="wwait">
              <span className="wsd need" aria-hidden />
              <span>Waiting for an answer on {machine}.</span>
            </div>
          ))}
      </div>
      {ended ? (
        act ? (
          <div className="wviewonly" style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: 12 }}>
            <span>Session completed on {machine}.</span>
            <button type="button" className="btn sm" disabled={resuming} onClick={() => void resume()}>
              {resuming ? `Resuming on ${machine}…` : `Resume on ${machine}`}
            </button>
          </div>
        ) : (
          <div className="wviewonly">Session completed on {machine}. View only on {machine}. Ask its owner for Full access to resume.</div>
        )
      ) : act ? (
        <Composer value={text} onChange={setText} onSubmit={() => void send()} agent={row.agent} placeholder={`Message the agent on ${machine}. ⌘↵ sends`} disabled={busy}>
          <span className="wchip">{agentName(row.agent)} on {machine}</span>
          <span className="sp" />
          <button className="wsend" onClick={() => void send()} disabled={busy || !text.trim()} aria-label="Send" title="Send (⌘↵)">
            Send
          </button>
        </Composer>
      ) : (
        <div className="wviewonly">View only on {machine}. Ask its owner for Full access to answer or send.</div>
      )}
    </section>
    </SubagentOpenCtx.Provider>
  );
}
