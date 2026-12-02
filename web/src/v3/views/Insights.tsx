import { NavLink, Outlet } from "react-router-dom";

const TABS = [
  { to: "/errors", label: "Errors" },
  { to: "/explore", label: "Spans" },
  { to: "/tracing", label: "Tracing" },
];

// Errors, spans and tracing read one span store, so they share one page with tabs.
export default function Insights() {
  return (
    <>
      <nav className="sx-tabs insights-tabs" aria-label="Insights">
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
