import type { ThreadCapabilities } from "../../api/capabilities";
import type { QView } from "../../api/queue";

type Props = {
  cap: ThreadCapabilities | null;
  target: string;
  connected: boolean;
  q: QView;
  refresh: () => void;
};

export function Delivery({ cap, target, connected, q, refresh }: Props) {
  const receipts = q.receipts || [];
  const latest = receipts[0];
  const issue = receipts.find((r) => r.state === "unknown" || r.state === "pending" || r.state === "failed");
  const label = (s: string) => s === "sent" ? "submitted" : s;
  return (
    <div className="w-delivery xs">
      <div role="status">
        <strong>{target}</strong>
        {cap?.machine && <> · {cap.machine}</>}
        {cap?.controller && <> · Control by {cap.controller}</>}
        {!connected && <> · Live updates offline</>}
        {cap?.observedAt && <> · {connected ? "Checked" : "Last seen"} {new Date(cap.observedAt).toLocaleTimeString()}</>}
        {cap?.reasons?.send && !cap.canSend && <> · {cap.reasons.send}</>}
        {issue && <> · Delivery {issue.state} ({issue.id.slice(-8)})</>}
      </div>
      {latest && <details>
        <summary>Last command · {label(latest.state)} ({latest.id.slice(-8)})</summary>
        <div className="w-receipts">
          {receipts.map((r) => <div key={r.id}>{new Date(r.updatedAt).toLocaleString()} · {r.mode} · {label(r.state)} · <code>{r.id}</code></div>)}
          {issue && <p>Check the transcript before you send again.</p>}
        </div>
      </details>}
      {q.status !== "missing" && <button type="button" className="btn sm ghost" onClick={refresh}>Check delivery</button>}
      {q.status === "error" && <span role="alert">Cannot refresh delivery.</span>}
    </div>
  );
}
