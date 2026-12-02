import { NavLink, Outlet } from "react-router-dom";
import { SettingsTabs } from "./Tabs";
import "../../styles/p6.css";

const TABS = [
  { to: "/settings/automations", label: "Templates", end: true },
  { to: "/settings/automations/schedules", label: "Schedules", end: false },
];

// Templates and Schedules are one page: a schedule runs a template.
export default function Automations() {
  return (
    <>
      <div className="view pad sx automations-head">
      <SettingsTabs />
      <nav className="sx-tabs automations-tabs" aria-label="Automations">
        {TABS.map((t) => (
          <NavLink key={t.to} to={t.to} end={t.end} className={({ isActive }) => (isActive ? "on" : "")}>
            {t.label}
          </NavLink>
        ))}
      </nav>
      </div>
      <Outlet />
    </>
  );
}
