import { useEffect, useRef, useState } from "react";
import "../styles/offline.css";

// A short drop is normal on wake and on network change, so the banner waits 3 s before it shows.
export function OfflineBanner({ connected }: { connected: boolean }) {
  const lastOk = useRef(Date.now());
  const [show, setShow] = useState(false);
  useEffect(() => {
    if (connected) {
      lastOk.current = Date.now();
      setShow(false);
      return;
    }
    const t = window.setTimeout(() => setShow(true), 3000);
    return () => window.clearTimeout(t);
  }, [connected]);
  if (!show) return null;
  const at = new Date(lastOk.current).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  return (
    <div className="offline-bar" role="status">
      <b>Offline.</b> The data on this page is from {at}. Reconnecting…
      <button className="btn xs ghost offline-reload" onClick={() => location.reload()}>
        Reload
      </button>
    </div>
  );
}
