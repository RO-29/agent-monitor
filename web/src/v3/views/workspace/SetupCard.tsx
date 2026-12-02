import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { v3, type SetupResponse } from "../../api/client";

const KEY = "setup:dismissed";
const readDismissed = () => {
  try {
    return localStorage.getItem(KEY) === "1";
  } catch {
    return false;
  }
};

/** First-run card: shows while no session exists or a required check fails; the user can dismiss it. */
export function SetupCard({ sessions }: { sessions: number }) {
  const [s, setS] = useState<SetupResponse | null>(null);
  const [gone, setGone] = useState(readDismissed);
  useEffect(() => {
    let live = true;
    v3.setup().then((r) => live && setS(r)).catch(() => {});
    return () => {
      live = false;
    };
  }, []);
  if (gone || !s) return null;
  const failed = s.checks.some((c) => c.required && !c.ok);
  if (!failed && sessions > 0) return null;
  const dismiss = () => {
    setGone(true);
    try {
      localStorage.setItem(KEY, "1");
    } catch {
      /* private mode */
    }
  };
  return (
    <div className="setupcard">
      <div className="setupcard-head">
        <b>Get started</b>
        <button className="btn" onClick={dismiss} aria-label="Dismiss">
          Dismiss
        </button>
      </div>
      <ul className="setupcard-list">
        {s.checks.map((c) => (
          <li key={c.name} className={c.ok ? "ok" : c.required ? "bad" : "warn"}>
            <span className="setupcard-mark">{c.ok ? "OK" : c.required ? "Fix" : "Todo"}</span> {c.name}
            {!c.ok && c.fix && <div className="setupcard-fix">{c.fix}</div>}
          </li>
        ))}
      </ul>
      <div className="setupcard-acts">
        <Link className="btn" to="/pair">
          Pair your phone
        </Link>
        <Link className="btn" to="/w/new">
          Start a session
        </Link>
      </div>
    </div>
  );
}
