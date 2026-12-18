// Collapsible sections whose open or closed state persists per section in localStorage.
import { useState, type ReactNode } from "react";

const PREFIX = "am-fold:";

function readFold(id: string): boolean | null {
  try {
    const v = localStorage.getItem(PREFIX + id);
    return v === null ? null : v === "1";
  } catch {
    return null;
  }
}

/** Returns [closed, toggle]. Until the user toggles, a changing defClosed applies live. */
export function useFold(id: string, defClosed = false): [boolean, () => void] {
  const [saved, setSaved] = useState(() => readFold(id));
  const closed = saved ?? defClosed;
  const toggle = () => {
    try {
      localStorage.setItem(PREFIX + id, closed ? "0" : "1");
    } catch {
      /* storage blocked */
    }
    setSaved(!closed);
  };
  return [closed, toggle];
}

/** The chevron button that heads a foldable section. */
export function FoldHead({ closed, onToggle, children, className = "" }: { closed: boolean; onToggle: () => void; children: ReactNode; className?: string }) {
  return (
    <button type="button" className={`fold-h ${className}`} aria-expanded={!closed} onClick={onToggle}>
      <span className={`fold-i ${closed ? "" : "open"}`} aria-hidden>
        <svg viewBox="0 0 16 16" width="11" height="11" fill="none" stroke="currentColor" strokeWidth="1.35" aria-hidden="true">
          <path d="M6 4.2 10 8l-4 3.8" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      </span>
      {children}
    </button>
  );
}

/** A side-panel box (.wbox) whose title toggles it; closed shows the summary, open shows `right`. */
export function FoldBox({ id, title, right, summary, className = "", children }: { id: string; title: ReactNode; right?: ReactNode; summary?: ReactNode; className?: string; children?: ReactNode }) {
  const [closed, toggle] = useFold(`side:${id}`);
  return (
    <div className={`wbox ${className} ${closed ? "fold-c" : ""}`}>
      <h4>
        <FoldHead closed={closed} onToggle={toggle}>
          {title}
        </FoldHead>
        {closed && summary != null && summary !== "" ? <span className="r muted sm fold-s">{summary}</span> : right}
      </h4>
      {!closed && children}
    </div>
  );
}
