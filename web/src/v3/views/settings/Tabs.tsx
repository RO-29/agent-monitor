import { NavLink } from "react-router-dom";
import { inGroup } from "../../routes";

const TABS = inGroup("settings").filter((r) => r.tab);

export function SettingsTabs() {
  return (
    <nav className="sx-tabs" aria-label="Settings">
      {TABS.map((t) => (
        <NavLink key={t.path} to={t.path} className={({ isActive }) => (isActive ? "on" : "")}>
          {t.title}
        </NavLink>
      ))}
    </nav>
  );
}

/** The on/off switch used across Settings pages. */
export function Switch({ on, label, onChange, disabled, hint }: { on: boolean; label: string; onChange: (v: boolean) => void; disabled?: boolean; hint?: string }) {
  return (
    <label className={`sx-switch ${disabled ? "dis" : ""}`}>
      <input type="checkbox" role="switch" checked={on} aria-checked={on} disabled={disabled} onChange={(e) => onChange(e.target.checked)} />
      <span className="sx-track" aria-hidden />
      <span className="sx-sw-t">
        {label}
        {hint && <small>{hint}</small>}
      </span>
    </label>
  );
}
