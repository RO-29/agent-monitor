import { useEffect, useRef, useState, type ReactNode } from "react";
import "../styles/confirm.css";

// The trigger button turns into "<prompt> Yes / No" in place. Escape or 4 s of no action cancels.
export function ConfirmInline({ children, prompt = "Delete?", label, className = "btn sm ghost", disabled, onConfirm }: { children: ReactNode; prompt?: string; label: string; className?: string; disabled?: boolean; onConfirm: () => void }) {
  const [ask, setAsk] = useState(false);
  const no = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!ask) return;
    no.current?.focus();
    const t = window.setTimeout(() => setAsk(false), 4000);
    const esc = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      e.stopPropagation();
      setAsk(false);
    };
    window.addEventListener("keydown", esc, true);
    return () => (window.clearTimeout(t), window.removeEventListener("keydown", esc, true));
  }, [ask]);
  if (!ask)
    return (
      <button className={className} aria-label={label} title={label} disabled={disabled} onClick={() => setAsk(true)}>
        {children}
      </button>
    );
  return (
    <span className="cfi" role="group" aria-label={label}>
      <span className="cfi-q">{prompt}</span>
      <button className="btn sm deny" onClick={() => (setAsk(false), onConfirm())}>
        Yes
      </button>
      <button ref={no} className="btn sm ghost" onClick={() => setAsk(false)}>
        No
      </button>
    </span>
  );
}
