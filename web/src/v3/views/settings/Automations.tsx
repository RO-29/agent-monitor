import { NavLink, Outlet } from "react-router-dom";
import { SettingsTabs } from "./Tabs";
import "../../styles/settings.css";
import "../../styles/p6.css";
import "../../styles/p7.css";
import "../../styles/workspace.css";

const TABS = [
  { to: "/settings/automations", label: "Templates", end: true },
  { to: "/settings/automations/schedules", label: "Schedules", end: false },
];

// Templates and Schedules are one page in one settings column: a schedule runs a template.
export default function Automations() {
  return (
    <div className="view pad sx">
      <SettingsTabs />
      <nav className="seg sx-seg" aria-label="Automations">
        {TABS.map((t) => (
          <NavLink key={t.to} to={t.to} end={t.end} className={({ isActive }) => (isActive ? "on" : "")}>
            {t.label}
          </NavLink>
        ))}
      </nav>
      <div className="ws wsform sx-auto">
        <Outlet />
      </div>
    </div>
  );
}
