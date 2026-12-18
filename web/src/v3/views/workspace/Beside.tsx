// The second chat of the side-by-side view (/w/<id>?beside=<id2>), on screens wider than 1200 px.
import { useEffect, useMemo, useState } from "react";
import { useLive } from "../../../lib/ws";
import { useOrch, useOrchThread } from "../../api/orch";
import { p7, type ResolvedSession } from "../../api/p7";
import { PaneCtx } from "../../components/EditTitle";
import type { Row } from "../../model";
import { DrivenChat, NotFoundChat } from "./DrivenChat";
import { rowFromSession } from "./handover";
import type { WRow } from "./rows";
import { latestSession, usePane, WatchedChat, watchedLiveness } from "./WatchedChat";
import { useWatchedFeed } from "./watched";
import { useSessionChildren } from "./children";

export function BesideChat({ id, rows, watchedRows, onClose, onSwap }: { id: string; rows: WRow[]; watchedRows: Row[]; onClose: () => void; onSwap: () => void }) {
  const orch = useOrch();
  const live = useLive();
  const row = rows.find((r) => r.id === id);
  const bare = !row && !orch.threads.has(id) ? live.sessions.get(id) : undefined;
  const directWatched = row?.mode === "watched" ? row.watched : !orch.threads.has(id) ? watchedRows.find((r) => r.id === id) || (bare ? rowFromSession(bare) : undefined) : undefined;
  const [resolved, setResolved] = useState<{ id: string; data: ResolvedSession | null } | null>(null);
  const needResolve = !!id && !id.startsWith("@") && !directWatched && !orch.threads.has(id);
  useEffect(() => {
    if (!needResolve) return;
    let alive = true;
    void p7.resolveSession(id).then(
      (r) => {
        if (alive) setResolved({ id, data: r.resolved && r.id ? r : null });
      },
      () => {
        if (alive) setResolved({ id, data: null });
      },
    );
    return () => {
      alive = false;
    };
  }, [needResolve, id]);
  const resolvedRow = useMemo<Row | undefined>(() => {
    if (!needResolve || resolved?.id !== id || !resolved.data?.resolved) return undefined;
    const d = resolved.data;
    return {
      id: d.id,
      title: d.title || d.id,
      agent: d.agent,
      cwd: d.cwd || "",
      resolvedSessionId: d.id,
      approvals: [],
      perms: [],
      needs: false,
      bucket: "older",
      lastAt: 0,
      sinceAt: 0,
    };
  }, [needResolve, id, resolved]);
  const resolving = needResolve && resolved?.id !== id;
  const watched = directWatched || resolvedRow;
  const { detail, status } = useOrchThread(watched || id.startsWith("@") ? undefined : id);
  const wl = watched ? watchedLiveness(watched, live.connected) : null;
  const sid = watched ? latestSession(watched) : "";
  const pane = usePane(sid, !!watched && !!sid);
  const feed = useWatchedFeed(sid, watched?.id || "", !!wl?.running, !!(wl?.owned || wl?.running || pane.ok));
  const kids = useSessionChildren(watched ? sid : "", !!(wl?.running || pane.ok));

  let chat: React.ReactNode;
  if (watched) chat = <WatchedChat key={watched.id} row={watched} feed={feed} tab={sid} kids={kids.data} />;
  else if (detail) chat = <DrivenChat key={detail.thread.id} detail={detail} />;
  else chat = <NotFoundChat status={id.startsWith("@") ? "missing" : resolving ? "loading" : status} onBack={onClose} />;
  return (
    <div className="wbeside" aria-label="Second thread">
      <div className="wbeside-h">
        <span className="muted small">Beside</span>
        <span className="grow1" />
        <button className="btn sm ghost" onClick={onSwap} title="Make this the main thread">
          Swap
        </button>
        <button className="btn sm ghost" onClick={onClose} title="Close the second thread" aria-label="Close the second thread">
          Close
        </button>
      </div>
      <PaneCtx.Provider value="beside">{chat}</PaneCtx.Provider>
    </div>
  );
}
