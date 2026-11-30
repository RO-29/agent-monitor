import { useCallback, useEffect, useMemo, useRef, useState, Suspense } from "react";
import { NavIcon } from "./components/NavIcon";
import { Link, Outlet, useLocation, useNavigate } from "react-router-dom";
import type { Session } from "../api/types";
import { Boundary } from "./components/Boundary";
import { useNotifications } from "../app/notify";
import { KEYS, useBoolPref, useTheme } from "../app/prefs";
import { dismissToast, showToast, useToasts } from "../app/toast";
import { setNeedCount } from "../lib/title";
import PaneBridge from "../components/bridge/PaneBridge";
import { titleFor } from "../lib/format";
import { useLive } from "../lib/ws";
import { Palette } from "./components/Palette";
import { Kbd } from "./components/ui";
import { Ctx, typing } from "./ctx";
import { chord, overlayOpen, setApproveKeys, useApproveKeys } from "./keys";
import { setDrivenThreads, startV3Live, useV3 } from "./live";
import { SHORT } from "./layout";
import { useOrch } from "./api/orch";
import { setNotifyNav, useNotify } from "./api/notify";
import { drivenRows, drivenSig } from "./driven";
import { buildRows, counts } from "./model";
import "./styles/v3.css";
import "./styles/p6.css";
import { sessionKey, useNeedsYou } from "./api/needsYou";
import { LoginCards } from "./views/LoginCards";
import { SecretCards } from "./views/SecretCards";

export const VIEWS: { to: string; label: string; ic: string; key?: string }[] = [
  { to: "/board", label: "Board", ic: "▦", key: "b" },
  { to: "/tasks", label: "Tasks", ic: "☑", key: "k" },
  { to: "/explore", label: "Explore spans", ic: "⌕", key: "x" },
  { to: "/errors", label: "Errors", ic: "!", key: "e" },
  { to: "/tracing", label: "Tracing", ic: "⌁", key: "r" },
  { to: "/monitors", label: "Monitors", ic: "◉", key: "m" },
  { to: "/intel", label: "Intelligence", ic: "✦", key: "n" },
];
export const LOOKS: { to: string; label: string; note: string }[] = [
  { to: "/desk", label: "Desk", note: "overview" },
  { to: "/control", label: "Control room", note: "dark, dense" },
  { to: "/messages", label: "Messages", note: "chat" },
  { to: "/timeline", label: "Timeline", note: "g t" },
];

function titleOf(path: string): string {
  if (path === "/desk") return "Desk";
  if (path.startsWith("/threads") || path.startsWith("/inbox")) return "Threads";
  if (path.startsWith("/t/")) return "Trace";
  if (path === "/w/search") return "Search";
  if (path === "/" || path === "/w" || path.startsWith("/w/")) return "Threads";
  if (path.startsWith("/timeline")) return "Timeline";
  if (path.startsWith("/traces/")) return "Trace";
  if (path === "/more") return "More";
  if (path.startsWith("/commands")) return "History";
  if (path.startsWith("/settings/devices")) return "Devices";
  if (path.startsWith("/needs") || path.startsWith("/notifications")) return "Needs you";
  if (path.startsWith("/settings/notifications")) return "Notifications";
  if (path === "/more" || path === "/settings") return "Settings";
  if (path.startsWith("/rules")) return "Approval rules";
  if (path.startsWith("/settings/limits")) return "Limits";
  if (path.startsWith("/settings/templates")) return "Templates";
  if (path.startsWith("/settings/schedules")) return "Schedules";
  return [...VIEWS, ...LOOKS].find((v) => v.to !== "/" && path.startsWith(v.to))?.label || "agent-monitor";
}

type Menu = "more" | "phone" | null;

function MenuBody({ path, onTheme, theme, notifyOn, onNotify, part = "all" }: { path: string; onTheme: () => void; theme: string; notifyOn: boolean; onNotify: () => void; part?: "views" | "more" | "all" }) {
  const lookOn = (to: string) => path.startsWith(to);
  const views = part !== "more";
  const more = part !== "views";
  return (
    <>
      {more && <SettingsLinks path={path} />}
      {views && <div className="mh">Other views</div>}
      {views && LOOKS.map((l) => (
        <Link key={l.to} to={l.to} className={lookOn(l.to) ? "on" : ""}>
          {l.label}
          <small>{l.note}</small>
        </Link>
      ))}
      {more && <div className="mh">Advanced tools</div>}
      {more && VIEWS.map((v) => (
        <Link key={v.to} to={v.to} className={path.startsWith(v.to) ? "on" : ""}>
          {v.label}
          {v.key && <small>g {v.key}</small>}
        </Link>
      ))}
      {more && (
        <>
          <Link to="/commands" className={path.startsWith("/commands") ? "on" : ""}>
            History
            <small>prompts, ! commands</small>
          </Link>
          <div className="mh">This browser</div>
          <button onClick={onTheme}>{theme === "dark" ? "Light theme" : "Dark theme"}</button>
          <button onClick={onNotify} title="Browser notifications for new approvals while this tab is hidden">
            {notifyOn ? "Alerts on" : "Alerts off"}
            <small>approvals</small>
          </button>
          <ApproveKeysToggle />
        </>
      )}
    </>
  );
}

const SETTINGS: { to: string; label: string; note: string }[] = [
  { to: "/rules", label: "Approval rules", note: "allow, deny, hold" },
  { to: "/settings/devices", label: "Devices", note: "phones, tokens" },
  { to: "/settings/notifications", label: "Notifications", note: "rules, push" },
  { to: "/settings/limits", label: "Limits", note: "spend" },
  { to: "/settings/templates", label: "Templates", note: "saved setups" },
  { to: "/settings/schedules", label: "Schedules", note: "cron" },
];

function SettingsLinks({ path }: { path: string }) {
  return (
    <>
      <div className="mh">Settings</div>
      {SETTINGS.map((l) => (
        <Link key={l.to} to={l.to} className={path.startsWith(l.to) ? "on" : ""}>
          {l.label}
          <small>{l.note}</small>
        </Link>
      ))}
    </>
  );
}

function ApproveKeysToggle() {
  const on = useApproveKeys();
  return (
    <button onClick={() => setApproveKeys(!on)} role="menuitemcheckbox" aria-checked={on} title="Approve and deny with the a and d keys">
      {on ? "Approval keys on" : "Approval keys off"}
      <small>a, d</small>
    </button>
  );
}

export default function V3Shell() {
  useEffect(startV3Live, []);
  const live = useLive();
  const st = useV3();
  const loc = useLocation();
  const nav = useNavigate();
  const [theme, toggleTheme] = useTheme();
  const [notifyOn, setNotify] = useBoolPref(KEYS.notify, true);
  const toasts = useToasts();
  // Escape closes the newest toast first.
  useEffect(() => {
    if (!toasts.length) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape" || e.defaultPrevented) return;
      const t = e.target as HTMLElement | null;
      if (t?.closest("input,textarea,select,[contenteditable],.xterm")) return;
      if (document.querySelector('[role="dialog"],[role="menu"],[role="listbox"],[popover]:popover-open')) return;
      const newest = [...toasts].reverse().find((x) => x.kind !== "alert");
      if (!newest) return;
      e.preventDefault();
      e.stopPropagation();
      dismissToast(newest.id);
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [toasts]);
  const [pal, setPal] = useState<{ q?: string; scope?: string; thread?: string; label?: string } | null>(null);
  const [pane, setPane] = useState<Session | null>(null);
  const [help, setHelp] = useState(false);
  const approveKeys = useApproveKeys();
  const [menu, setMenu] = useState<Menu>(null);
  const scopeRef = useRef<string | undefined>(undefined);
  const findRef = useRef<{ thread: string; label?: string } | undefined>(undefined);

  const ny = useNeedsYou();
  const rows = useMemo(() => buildRows(st, live, ny), [st.version, live.version, ny.version]); // eslint-disable-line react-hooks/exhaustive-deps
  const c = useMemo(() => counts(rows), [rows]);
  const liveCount = [...live.sessions.values()].filter((s) => s.state === "running" || s.state.startsWith("awaiting")).length;

  const goSession = useCallback(
    (path: string) => {
      const m = /^\/session\/([^?]+)/.exec(path);
      if (!m) return nav(path);
      const sid = decodeURIComponent(m[1]);
      nav(`/w/${encodeURIComponent(st.threadOf[sid] || sid)}`);
    },
    [nav, st.threadOf],
  );
  useNotifications(goSession);

  // Driven threads join the v3 rows; the signature keeps streaming text from re-deriving every list.
  const orch = useOrch();
  const dsig = useMemo(() => drivenSig(orch), [orch.version]); // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => setDrivenThreads(drivenRows(orch)), [dsig]); // eslint-disable-line react-hooks/exhaustive-deps
  const nt = useNotify();
  useEffect(() => {
    setNotifyNav(nav);
  }, [nav]);

  // n: the oldest request that needs you, then the next one on each press.
  const nextNeed = useRef<() => void>(() => {});
  nextNeed.current = () => {
    const hrefs: string[] = [];
    for (const i of [...ny.items].sort((a, b) => a.at - b.at)) {
      const d = i.approval?.drivenId || i.threadId;
      const sid = sessionKey(i);
      const h = d ? `/w/${encodeURIComponent(d)}` : sid ? `/w/${encodeURIComponent(st.threadOf[sid] || sid)}` : "";
      if (h && !hrefs.includes(h)) hrefs.push(h);
    }
    if (!hrefs.length) return void showToast("Nothing needs you", "No request is waiting.");
    nav(hrefs[(hrefs.indexOf(loc.pathname) + 1) % hrefs.length]);
  };

  const openPalette = useCallback((o?: { q?: string; scope?: string; thread?: string; label?: string }) => setPal({ scope: scopeRef.current, ...(o || {}) }), []);
  const ctx = useMemo(() => ({ openPalette, openPane: (s: Session) => setPane(s), setScope: (r: string | undefined) => (scopeRef.current = r), setFind: (f: { thread: string; label?: string } | undefined) => (findRef.current = f) }), [openPalette]);

  useEffect(() => {
    let g = false;
    let gt: number | undefined;
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setPal((p) => (p ? null : { scope: scopeRef.current }));
        return;
      }
      if (typing(e) || e.metaKey || e.ctrlKey || e.altKey) return;
      if (e.key === "Escape") {
        setHelp(false);
        setPane(null);
        setMenu(null);
      }
      if (pal) return;
      if (e.key === "/") {
        e.preventDefault();
        setPal(findRef.current ? { ...findRef.current } : { scope: scopeRef.current });
      } else if (e.key === "?") setHelp((h) => !h);
      else if (e.key === "c" && !g && !e.shiftKey && !overlayOpen()) {
        e.preventDefault();
        nav("/w/new");
      } else if (e.key === "n" && !g && !e.shiftKey && !overlayOpen()) {
        e.preventDefault();
        nextNeed.current();
      } else if (g) {
        g = false;
        chord.pending = false;
        window.clearTimeout(gt);
        // The second key belongs to the chord: a/d/e must not also reach the approval or list keys.
        e.preventDefault();
        e.stopImmediatePropagation();
        const v = VIEWS.find((x) => x.key === e.key);
        if (e.key === "i" || e.key === "h") nav("/w");
        else if (e.key === "d") nav("/desk");
        else if (e.key === "l") nav("/threads");
        else if (e.key === "t") nav("/timeline");
        else if (e.key === "w") nav("/w");
        else if (e.key === "a") nav("/needs");
        else if (e.key === "u") nav("/rules");
        else if (e.key === "s") nav("/settings");
        else if (v) nav(v.to);
      } else if (e.key === "g") {
        g = true;
        chord.pending = true;
        window.clearTimeout(gt);
        gt = window.setTimeout(() => (g = chord.pending = false), 900);
      }
    };
    // Capture phase: the chord must see its second key before any view's listener does.
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [nav, pal]);

  const path = loc.pathname;
  useEffect(() => setMenu(null), [path]);
  useEffect(() => {
    if (!menu) return;
    const off = (e: MouseEvent) => {
      if (!(e.target as HTMLElement).closest(".dmenu, [data-menu]")) setMenu(null);
    };
    window.addEventListener("mousedown", off);
    return () => window.removeEventListener("mousedown", off);
  }, [menu]);
  const need = ny.status === "loading" ? c["needs-you"] : ny.count;
  useEffect(() => setNeedCount(need || 0), [need]);
  const placeOn = (p: "work" | "needs" | "settings") =>
    p === "needs"
      ? path.startsWith("/needs") || path.startsWith("/notifications")
      : p === "work"
        ? path === "/" || path === "/w" || (path.startsWith("/w/") && path !== "/w/search") || path.startsWith("/threads") || path.startsWith("/t/")
        : path.startsWith("/settings") || path === "/more" || path.startsWith("/commands") || [...LOOKS, ...VIEWS].some((v) => path.startsWith(v.to));
  const toggleNotify = notifyToggle(notifyOn, setNotify);
  const menuBody = <MenuBody path={path} theme={theme} onTheme={toggleTheme} notifyOn={notifyOn} onNotify={toggleNotify} />;

  return (
    <Ctx.Provider value={ctx}>
      <div className="v3">
        <div className="shell desk">
          <nav className="drail" aria-label="Places">
            <Link to="/w" className="logo" aria-label="agent-monitor home" title="agent-monitor" />
            <Link to="/w" className={`rb ${placeOn("work") ? "on" : ""}`} title={`Threads (g h)${need ? ` · ${need} need you` : ""}`}>
              <NavIcon name="threads" />
              Threads
            </Link>
            <Link to="/needs" className={`rb ${placeOn("needs") ? "on" : ""}`} title={`Needs you (g a)${need ? ` · ${need} waiting` : ""}${nt.unread ? ` · ${nt.unread} unread` : ""}`}>
              <NavIcon name="needs" />
              Needs you{need > 0 ? <em className="un">{need > 99 ? "99+" : need}</em> : nt.unread > 0 && <i className="nd" aria-label={`${nt.unread} unread`} />}
            </Link>
            <Link to="/w/search" className={`rb ${path === "/w/search" ? "on" : ""}`} title="Search every transcript (⌘K for the quick search)">
              <NavIcon name="search" />
              Search
            </Link>
            <Link to="/settings" className={`rb ${placeOn("settings") ? "on" : ""}`} title="Settings, rules and the other views">
              <NavIcon name="settings" />
              Settings
            </Link>
            <span className="sp" />
            <span className="lv" title={`${liveCount} live sessions · daemon ${live.connected ? "connected" : "offline"}`}>
              <span className={`dot ${live.connected ? "d-ok" : "d-err"}`} />
              {live.connected ? "live" : "offline"}
            </span>
          </nav>
          <div className="main">
            {/* An open chat has its own bar with Back and a menu; two bars cost the phone a tenth of its height. */}
            <header className={`ptop ${/^\/w\/(?!new$|search$)[^/]+/.test(path) ? "pchat" : ""}`}>
              <Link to="/w" className="logo" aria-label="Threads" />
              <b>{titleOf(path)}</b>
              <span className="ml-auto" />
              <span className={`dot ${live.connected ? "d-ok" : "d-err"}`} title={live.connected ? "live" : "reconnecting"} />
              <button className="btn sm ghost" data-menu onClick={() => setMenu(menu === "phone" ? null : "phone")} aria-label="Menu" aria-expanded={menu === "phone"}>
                ⋯
              </button>
              {menu === "phone" && (
                <div className="dmenu" role="menu">
                  {menuBody}
                </div>
              )}
            </header>
            <Boundary resetKey={path} what="This page">
              <Suspense fallback={<div className="state muted">Loading…</div>}>
                <Outlet />
              </Suspense>
            </Boundary>
            <div className="card-dock">
              <Boundary what="Secret requests">
                <SecretCards dock />
              </Boundary>
              <Boundary what="Sign-in requests">
                <LoginCards dock />
              </Boundary>
            </div>
          </div>
        </div>
        <nav className="tabbar" aria-label="Places">
          <Link to="/w" className={placeOn("work") ? "on" : ""}>
            <span className="ti"><NavIcon name="threads" /></span>Threads
          </Link>
          <Link to="/needs" className={placeOn("needs") ? "on" : ""} aria-label={`Needs you${need ? `, ${need} waiting` : ""}`}>
            <span className="ti"><NavIcon name="needs" /></span>Needs you{need > 0 ? <span className="bd un">{need > 99 ? "99+" : need}</span> : nt.unread > 0 && <i className="nd" aria-label={`${nt.unread} unread`} />}
          </Link>
          <Link to="/w/search" className={path === "/w/search" ? "on" : ""}>
            <span className="ti"><NavIcon name="search" /></span>Search
          </Link>
          <Link to="/settings" className={placeOn("settings") ? "on" : ""}>
            <span className="ti"><NavIcon name="settings" /></span>Settings
          </Link>
        </nav>
        {pal && <Palette initial={pal} onClose={() => setPal(null)} />}
        {pane && (
          <div className="drawer" role="dialog" aria-label="Terminal pane">
            <div className="dh">
              <b className="trunc">Pane · {titleFor(pane)}</b>
              <button className="btn sm ml-auto" onClick={() => setPane(null)}>
                Close <Kbd>esc</Kbd>
              </button>
            </div>
            <div className="db">
              <PaneBridge session={pane} />
            </div>
          </div>
        )}
        {help && (
          <div className="scrim" onClick={() => setHelp(false)}>
            <div className="help" onClick={(e) => e.stopPropagation()}>
              <h3>Keyboard</h3>
              <dl>
                <dt><Kbd>⌘K</Kbd></dt><dd>Search everything</dd>
                <dt><Kbd>/</Kbd></dt><dd>Search this thread (everything when no thread is open)</dd>
                <dt><Kbd>j</Kbd> <Kbd>k</Kbd></dt><dd>Move between requests and threads</dd>
                <dt><Kbd>a</Kbd> <Kbd>A</Kbd></dt><dd>Allow, always allow the selected or highlighted request. High risk and plans need a second press.</dd>
                <dt><Kbd>d</Kbd></dt><dd>Deny the selected or highlighted request</dd>
                <dt><Kbd>c</Kbd></dt><dd>New thread</dd>
                <dt><Kbd>n</Kbd></dt><dd>Next request that needs you</dd>
                <dt><Kbd>enter</Kbd></dt><dd>Open the thread</dd>
                <dt><Kbd>e</Kbd></dt><dd>Next error in Transcript</dd>
                <dt><Kbd>g</Kbd> then <Kbd>h</Kbd></dt><dd>Threads</dd>
                <dt><Kbd>g</Kbd> then <Kbd>d</Kbd> <Kbd>l</Kbd> <Kbd>t</Kbd></dt><dd>Desk, thread table, timeline</dd>
                <dt><Kbd>e</Kbd> <Kbd>p</Kbd> <Kbd>z</Kbd></dt><dd>Settle, pin, snooze the open driven thread</dd>
                <dt><Kbd>g</Kbd> then <Kbd>a</Kbd></dt><dd>Notifications</dd>
                <dt><Kbd>g</Kbd> then <Kbd>b</Kbd></dt><dd>Board</dd>
                <dt><Kbd>g</Kbd> then <Kbd>k</Kbd></dt><dd>Tasks</dd>
                <dt><Kbd>g</Kbd> then <Kbd>r</Kbd> <Kbd>x</Kbd> <Kbd>e</Kbd></dt><dd>Tracing, explore, errors</dd>
                <dt><Kbd>g</Kbd> then <Kbd>m</Kbd> <Kbd>n</Kbd> <Kbd>u</Kbd></dt><dd>Monitors, intelligence, rules</dd>
                <dt><Kbd>⇧⌫</Kbd></dt><dd>Clear search scope</dd>
                <dt><Kbd>{SHORT.left}</Kbd></dt><dd>Hide or show the thread list</dd>
                <dt><Kbd>{SHORT.right}</Kbd></dt><dd>Hide or show the details panel</dd>
                <dt><Kbd>{SHORT.top}</Kbd></dt><dd>Hide or show the thread top bar (focus mode)</dd>
              </dl>
              <label className="row" style={{ marginTop: 12, fontSize: 12.5 }}>
                <input type="checkbox" checked={approveKeys} onChange={(e) => setApproveKeys(e.target.checked)} />
                Approve and deny with single keys (a, A, d)
              </label>
            </div>
          </div>
        )}
        {toasts.length > 0 && (
          <div className="toasts">
            {toasts.map((t) => (
              <div key={t.id} className={`toast ${t.kind === "alert" ? "alert" : ""} ${t.output ? "has-out" : ""}`} onClick={() => (t.onClick ? (t.onClick(), dismissToast(t.id)) : dismissToast(t.id))} role="status">
                <button className="toast-x" aria-label="Close" title="Close (Esc)" onClick={(e) => (e.stopPropagation(), dismissToast(t.id))}>
                  ×
                </button>
                <b>{t.title}</b>
                {t.body && <div className="fg2 xs">{t.body}</div>}
                {t.action && t.onClick && (
                  <button className="btn sm ghost toast-do" onClick={(e) => (e.stopPropagation(), t.onClick?.(), dismissToast(t.id))}>
                    {t.action}
                  </button>
                )}
                {t.output && (
                  <pre className="toast-out" onClick={(e) => e.stopPropagation()}>
                    {t.output}
                  </pre>
                )}
              </div>
            ))}
          </div>
        )}
      </div>
    </Ctx.Provider>
  );
}

// "Alerts on" must mean alerts come: turn it on only with the permission granted.
const notifyToggle = (on: boolean, set: (v: boolean) => void) => async () => {
  if (!on && typeof Notification !== "undefined") {
    const p = Notification.permission === "default" ? await Notification.requestPermission() : Notification.permission;
    if (p !== "granted") {
      showToast("Desktop alerts are blocked", "Allow notifications for this site in the browser settings.", { kind: "alert" });
      return;
    }
  }
  set(!on);
};

export function MorePage() {
  const loc = useLocation();
  const [theme, toggleTheme] = useTheme();
  const [notifyOn, setNotify] = useBoolPref(KEYS.notify, true);
  return (
    <div className="desk-page">
      <div className="desk-col" style={{ maxWidth: 520 }}>
        <div className="dmenu" style={{ position: "static", boxShadow: "none" }}>
          <MenuBody path={loc.pathname} theme={theme} onTheme={toggleTheme} notifyOn={notifyOn} onNotify={notifyToggle(notifyOn, setNotify)} />
        </div>
      </div>
    </div>
  );
}
