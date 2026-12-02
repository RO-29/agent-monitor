import { NavLink, Outlet } from "react-router-dom";

const TABS = [
  { to: "/needs", label: "Waiting" },
  { to: "/rules", label: "Rules" },
];

// Waiting requests and the rules that answer them share one page with tabs.
export default function NeedsLayout() {
  return (
    <>
      <nav className="sx-tabs needs-tabs" aria-label="Needs you">
        {TABS.map((t) => (
          <NavLink key={t.to} to={t.to} className={({ isActive }) => (isActive ? "on" : "")}>
            {t.label}
          </NavLink>
        ))}
      </nav>
      <Outlet />
    </>
  );
}
