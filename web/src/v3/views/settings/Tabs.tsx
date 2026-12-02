import { useEffect, useRef, useState } from "react";
import { NavLink } from "react-router-dom";
import { inGroup } from "../../routes";

// Same order as the Settings index: the main pages first, then the advanced ones.
const TABS = [...inGroup("settings").filter((r) => r.tab && !r.advanced), ...inGroup("settings").filter((r) => r.tab && r.advanced)];

export function SettingsTabs() {
  return (
    <nav className="sx-tabs sx-pages" aria-label="Settings">
      {TABS.map((t) => (
        <NavLink key={t.path} to={t.path} className={({ isActive }) => (isActive ? "on" : "")}>
          {t.title}
        </NavLink>
      ))}
    </nav>
  );
}

/** The on/off switch used across Settings pages. `flash` shows a brief "Saved" after a change. */
export function Switch({ on, label, onChange, disabled, hint, flash, className = "" }: { on: boolean; label: string; onChange: (v: boolean) => void; disabled?: boolean; hint?: string; flash?: boolean; className?: string }) {
  const [saved, setSaved] = useState(false);
  const t = useRef(0);
  useEffect(() => () => window.clearTimeout(t.current), []);
  return (
    <label className={`sx-switch ${disabled ? "dis" : ""} ${className}`}>
      <input
        type="checkbox"
        role="switch"
        checked={on}
        aria-checked={on}
        disabled={disabled}
        onChange={(e) => {
          onChange(e.target.checked);
          if (!flash) return;
          setSaved(true);
          window.clearTimeout(t.current);
          t.current = window.setTimeout(() => setSaved(false), 1500);
        }}
      />
      <span className="sx-track" aria-hidden />
      <span className="sx-sw-t">
        {label}
        {hint && <small>{hint}</small>}
      </span>
      {flash && <span className="sx-saved" role="status">{saved ? "Saved" : ""}</span>}
    </label>
  );
}
