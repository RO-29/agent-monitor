import { Fragment, useCallback, useEffect, useMemo, useRef, useState, Suspense } from "react";
import { NavIcon } from "./components/NavIcon";
import { Link, Outlet, useLocation, useNavigate } from "react-router-dom";
import type { Session } from "../api/types";
import { Boundary } from "./components/Boundary";
import { useNotifications } from "../app/notify";
import { KEYS, setProseFont, setReaderMode, useBoolPref, useProseFont, useReaderMode, useTheme, type ReaderMode } from "../app/prefs";
import { registerDeskBridge } from "./bridge";
import { dismissToast, showToast, useToasts } from "../app/toast";
import { setNeedCount } from "../lib/title";
import PaneBridge from "../components/bridge/PaneBridge";
import { titleFor } from "../lib/format";
import { useLive } from "../lib/ws";
import { Palette } from "./components/Palette";
import { Kbd } from "./components/ui";
import { Ctx, typing } from "./ctx";
import { chord, isClaimed, overlayOpen, setApproveKeys, useApproveKeys } from "./keys";
import { backOf, chordRoute, inGroup, inSettings, ROUTES, routeFor, routeOn, titleOf } from "./routes";
import { Switch } from "./views/settings/Tabs";
import { PageFallback } from "./components/PageFallback";
import { OfflineBanner } from "./components/OfflineBanner";
import { setDrivenThreads, startV3Live, useV3 } from "./live";
import { SHORT, SPLIT_SHORT } from "./layout";
import { useOrch } from "./api/orch";
import { setNotifyNav, useNotify } from "./api/notify";
import { drivenRows, drivenSig } from "./driven";
import { buildRows, counts } from "./model";
import { isLiveSession } from "./views/workspace/threadStatus";
import "./styles/v3.css";
import "./styles/p6.css";
import "./styles/settings.css";
import "./styles/cursor-native.css";
import { onTitlebarDoubleClick, onTitlebarMouseDown } from "./macDrag";
import { sessionKey, useNeedsYou } from "./api/needsYou";
import { useReviewCount } from "./api/board";
import { LoginCards } from "./views/LoginCards";
import { SecretCards } from "./views/SecretCards";
import { DEFAULT_RESUME, settingsApi } from "./api/settings";
import { SubagentOpenCtx } from "./components/Markdown";
import { openSubagentLink } from "./lib/subagentLink";

type Menu = "more" | "phone" | null;

function AutoResumeToggle() {
  const [on, setOn] = useState(DEFAULT_RESUME.autoResumeOnReboot);
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    settingsApi()
      .get()
      .then((r) => setOn(r.resume.autoResumeOnReboot))
      .catch(() => {});
  }, []);
  const toggle = async (v: boolean) => {
    const prev = on;
    setOn(v);
    setBusy(true);
    try {
      const r = await settingsApi().saveResume({ autoResumeOnReboot: v });
      setOn(r.resume.autoResumeOnReboot);
    } catch (e) {
      setOn(prev);
      showToast("Could not update setting", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy(false);
    }
  };
  return (
    <Switch
      className="mi"
      flash
      disabled={busy}
      on={on}
      label="Auto-resume on restart"
      hint="Restore open terminal CLI sessions after a Mac reboot"
      onChange={(v) => void toggle(v)}
    />
  );
}

function MenuBody({ path, onTheme, theme, notifyOn, onNotify }: { path: string; onTheme: () => void; theme: string; notifyOn: boolean; onNotify: () => void }) {
  return (
    <>
      <div className="mh">Session restore</div>
      <Link to="/now?resumeAll=1">
        Resume all sessions
        <small>Restore stopped terminal CLI sessions</small>
      </Link>
      <AutoResumeToggle />
      <div className="mh">Settings</div>
      {inGroup("settings").filter((r) => !r.advanced).map((r) => (
        <Link key={r.path} to={r.path} className={routeOn(r, path) ? "on" : ""}>
          {r.title}
          <small>{r.note}</small>
        </Link>
      ))}
      <div className="mh">Advanced</div>
      {inGroup("tool").map((r) => (
        <Link key={r.path} to={r.path} className={routeOn(r, path) ? "on" : ""}>
          {r.title}
          <small>{r.key ? `g ${r.key}` : r.note}</small>
        </Link>
      ))}
      {inGroup("settings").filter((r) => r.advanced).map((r) => (
        <Link key={r.path} to={r.path} className={routeOn(r, path) ? "on" : ""}>
          {r.title}
          <small>{r.note}</small>
        </Link>
      ))}
      <div className="mh">Reading</div>
      <ReadingMenuPrefs />
      <div className="mh">This browser</div>
      <Switch className="mi" flash on={theme === "dark"} label="Dark theme" onChange={() => onTheme()} />
      <Switch className="mi" flash on={notifyOn} label="Browser alerts" hint="New approvals while this tab is hidden" onChange={() => onNotify()} />
      <ApproveKeysToggle />
    </>
  );
}

const READER_MODES: { id: ReaderMode; label: string }[] = [
  { id: "calm", label: "Calm" },
  { id: "technical", label: "Technical" },
  { id: "focus", label: "Focus" },
];

function ReadingMenuPrefs() {
  const mode = useReaderMode();
  const font = useProseFont();
  return (
    <>
      <div className="wread-row">
        <span>Reading mode</span>
        <span className="wread-seg" role="group" aria-label="Reading mode">
          {READER_MODES.map((m) => (
            <button key={m.id} type="button" className={mode === m.id ? "on" : ""} onClick={() => setReaderMode(m.id)}>
              {m.label}
            </button>
          ))}
        </span>
      </div>
      <div className="wread-row">
        <span>Prose font</span>
        <span className="wread-seg" role="group" aria-label="Prose font">
          <button type="button" className={font === "serif" ? "on" : ""} onClick={() => setProseFont("serif")}>
            Serif
          </button>
          <button type="button" className={font === "sans" ? "on" : ""} onClick={() => setProseFont("sans")}>
            Sans
          </button>
        </span>
      </div>
    </>
  );
}

function ApproveKeysToggle() {
  const on = useApproveKeys();
  return <Switch className="mi" flash on={on} label="Approval keys" hint="Approve and deny with the a and d keys" onChange={(v) => setApproveKeys(v)} />;
}

function UrlHoverToast() {
  const loc = useLocation();
  const [url, setUrl] = useState("");
  useEffect(() => {
    setUrl("");
  }, [loc.pathname, loc.search]);
  useEffect(() => {
    const read = (el: EventTarget | null) => {
      const hit = (el as HTMLElement | null)?.closest?.("a[data-url], a[href^='http'], .mdref[data-url]") as HTMLElement | null;
      return hit ? hit.getAttribute("data-url") || hit.getAttribute("href") || "" : "";
    };
    const over = (e: MouseEvent) => setUrl(read(e.target));
    const focus = (e: FocusEvent) => setUrl(read(e.target));
    const clear = () => setUrl("");
    const out = (e: MouseEvent) => {
      if (!e.relatedTarget) setUrl("");
    };
    document.addEventListener("mouseover", over, true);
    document.addEventListener("focusin", focus, true);
    document.addEventListener("focusout", clear, true);
    document.addEventListener("scroll", clear, true);
    document.addEventListener("pointerdown", clear, true);
    document.documentElement.addEventListener("mouseleave", clear);
    window.addEventListener("mouseout", out);
    window.addEventListener("blur", clear);
    return () => {
      document.removeEventListener("mouseover", over, true);
      document.removeEventListener("focusin", focus, true);
      document.removeEventListener("focusout", clear, true);
      document.removeEventListener("scroll", clear, true);
      document.removeEventListener("pointerdown", clear, true);
      document.documentElement.removeEventListener("mouseleave", clear);
      window.removeEventListener("mouseout", out);
      window.removeEventListener("blur", clear);
    };
  }, []);
  if (!url) return null;
  return (
    <div className="cn-url-toast" aria-hidden="true">
      {url}
    </div>
  );
}

function ThemeGlyph({ dark }: { dark: boolean }) {
  return dark ? (
    <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" aria-hidden="true">
      <circle cx="8" cy="8" r="3.2" />
      <path d="M8 1.8v1.4M8 12.8v1.4M1.8 8h1.4M12.8 8h1.4M3.6 3.6l1 1M11.4 11.4l1 1M12.4 3.6l-1 1M4.6 11.4l-1 1" strokeLinecap="round" />
    </svg>
  ) : (
    <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" aria-hidden="true">
      <path d="M12.6 10.1A5.2 5.2 0 0 1 5.9 3.4a5.4 5.4 0 1 0 6.7 6.7Z" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

export default function V3Shell() {
  useEffect(startV3Live, []);
  useEffect(() => registerDeskBridge({ layout: true, pause: false }), []);
  const live = useLive();
  const st = useV3();
  const loc = useLocation();
  const nav = useNavigate();
  const [theme, toggleTheme] = useTheme();
  const reader = useReaderMode();
  const proseFont = useProseFont();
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
  const review = useReviewCount();
  const rows = useMemo(() => buildRows(st, live, ny), [st.version, live.version, ny.version]); // eslint-disable-line react-hooks/exhaustive-deps
  const c = useMemo(() => counts(rows), [rows]);
  const liveCount = useMemo(() => {
    let n = 0;
    for (const s of live.sessions.values()) if (isLiveSession(s)) n++;
    return n;
  }, [live.sessions]);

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

  const palRef = useRef(pal);
  palRef.current = pal;
  const navRef = useRef(nav);
  navRef.current = nav;
  const subLookupRef = useRef({ live, st, orch });
  subLookupRef.current = { live, st, orch };
  const openSubagent = useCallback((targetId: string) => {
    const cur = subLookupRef.current;
    return openSubagentLink(targetId, {
      sessions: cur.live.sessions,
      threads: cur.st.threads,
      threadOf: cur.st.threadOf,
      orchThreads: cur.orch.threads,
      navigate: (p) => navRef.current(p),
    });
  }, []);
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
      if (palRef.current) return;
      if (!g && isClaimed(e.key)) return;
      if (e.key === "/") {
        e.preventDefault();
        setPal(findRef.current ? { ...findRef.current } : { scope: scopeRef.current });
      } else if (e.key === "?") setHelp((h) => !h);
      else if (e.key === "c" && !g && !e.shiftKey && !overlayOpen()) {
        e.preventDefault();
        navRef.current("/w/new");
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
        const r = chordRoute(e.key);
        if (r) navRef.current(r.path);
      } else if (e.key === "g") {
        g = true;
        chord.pending = true;
        window.clearTimeout(gt);
        gt = window.setTimeout(() => (g = chord.pending = false), 900);
      }
    };
    // Capture phase: the chord must see its second key before any view's listener does.
    window.addEventListener("keydown", onKey, true);
    return () => {
      window.removeEventListener("keydown", onKey, true);
      window.clearTimeout(gt);
      chord.pending = false;
    };
  }, []);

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
  const back = backOf(path);
  const cur = routeFor(path);
  const placeOn = (p: "now" | "work" | "needs" | "settings") =>
    p === "now" ? cur?.path === "/now" : p === "needs" ? cur?.path === "/needs" || cur?.path === "/rules" : p === "work" ? cur?.path === "/w" || cur?.path === "/t" || path === "/" : inSettings(path);
  const toggleNotify = notifyToggle(notifyOn, setNotify);
  const menuBody = <MenuBody path={path} theme={theme} onTheme={toggleTheme} notifyOn={notifyOn} onNotify={toggleNotify} />;

  const onWorkspace = path === "/" || path === "/w" || (path.startsWith("/w/") && !path.startsWith("/w/compare/"));

  return (
    <Ctx.Provider value={ctx}>
      <SubagentOpenCtx.Provider value={openSubagent}>
      <div className="v3" data-reader={reader} data-prose-font={proseFont}>
        <div className="shell desk">
          <div className="main">
            {!onWorkspace && (
              <header className="cn-pagebar" onMouseDown={onTitlebarMouseDown} onDoubleClick={onTitlebarDoubleClick}>
                <nav className="cn-pnav" aria-label="Places">
                  <Link to="/w" className={`cn-pnav-link${placeOn("work") ? " is-active" : ""}`} title="Threads (g h)">
                    Threads
                  </Link>
                  <Link to="/now" className={`cn-pnav-link${placeOn("now") ? " is-active" : ""}`} title="Now (g o)">
                    Now
                  </Link>
                  <Link to="/needs" className={`cn-pnav-link${placeOn("needs") ? " is-active" : ""}`} title={`Needs you (g a)${need ? ` · ${need} waiting` : ""}`}>
                    Needs you
                    {need > 0 && <span className="cn-nav-badge">{need > 99 ? "99+" : need}</span>}
                  </Link>
                  <Link to="/tasks" className={`cn-pnav-link${path.startsWith("/tasks") ? " is-active" : ""}`} title={`Tasks (g k)${review ? ` · ${review} to review` : ""}`}>
                    Tasks
                    {review > 0 && <span className="cn-nav-badge">{review > 99 ? "99+" : review}</span>}
                  </Link>
                  <Link to="/w/search" className={`cn-pnav-link${path === "/w/search" ? " is-active" : ""}`} title="Search transcripts (⌘K)">
                    Search
                  </Link>
                  <Link to="/settings" className={`cn-pnav-link${placeOn("settings") ? " is-active" : ""}`} title="Settings">
                    Settings
                  </Link>
                </nav>
                <span className="sp" />
                <button type="button" className="cn-icon-btn" onClick={() => openPalette()} title="Quick search (⌘K)" aria-label="Quick search">
                  <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" aria-hidden="true">
                    <circle cx="7.2" cy="7.2" r="4.6" />
                    <path d="M10.7 10.7 14 14" strokeLinecap="round" />
                  </svg>
                </button>
                <button type="button" className="cn-icon-btn" onClick={toggleTheme} title={theme === "dark" ? "Switch to Light theme" : "Switch to Dark theme"} aria-label={theme === "dark" ? "Switch to Light theme" : "Switch to Dark theme"}>
                  <ThemeGlyph dark={theme === "dark"} />
                </button>
                <span className={`cn-live-dot ${live.connected ? "ok" : "warn"}`} title={`${liveCount} live sessions · daemon ${live.connected ? "connected" : "offline"}`} />
              </header>
            )}
            {/* An open chat has its own bar with Back and a menu; two bars cost the phone a tenth of its height. */}
            <header className={`ptop ${/^\/w\/(?!new$|search$|compare\/)[^/]+/.test(path) ? "pchat" : ""}`} onMouseDown={onTitlebarMouseDown} onDoubleClick={onTitlebarDoubleClick}>
              <Link to="/w" className="logo" aria-label="Threads" />
              {back && (
                <Link to={back.to} className="pback" aria-label={`Back to ${back.label}`}>
                  ‹ {back.label}
                </Link>
              )}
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
            <OfflineBanner connected={live.connected} />
            <Boundary resetKey={path} what="This page">
              <Suspense fallback={<PageFallback />}>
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
          <Link to="/now" className={placeOn("now") ? "on" : ""}>
            <span className="ti"><NavIcon name="now" /></span>Now
          </Link>
          <Link to="/w" className={placeOn("work") ? "on" : ""}>
            <span className="ti"><NavIcon name="threads" /></span>Threads
          </Link>
          <Link to="/needs" className={placeOn("needs") ? "on" : ""} aria-label={`Needs you${need ? `, ${need} waiting` : ""}`}>
            <span className="ti"><NavIcon name="needs" /></span>Needs you{need > 0 ? <span className="bd un">{need > 99 ? "99+" : need}</span> : nt.unread > 0 && <i className="nd" aria-label={`${nt.unread} unread`} />}
          </Link>
          <Link to="/tasks" className={path.startsWith("/tasks") ? "on" : ""} aria-label={`Tasks${review ? `, ${review} to review` : ""}`}>
            <span className="ti"><NavIcon name="tasks" /></span>Tasks{review > 0 && <span className="bd un">{review > 99 ? "99+" : review}</span>}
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
                <dt><Kbd>e</Kbd> <Kbd>p</Kbd> <Kbd>z</Kbd></dt><dd>Settle, pin, snooze the open driven thread</dd>
                {ROUTES.filter((r) => r.key).map((r) => (
                  <Fragment key={r.path}>
                    <dt><Kbd>g</Kbd> then <Kbd>{r.key}</Kbd></dt><dd>{r.title}</dd>
                  </Fragment>
                ))}
                <dt><Kbd>⇧⌫</Kbd></dt><dd>Clear search scope</dd>
                <dt><Kbd>{SHORT.left}</Kbd></dt><dd>Hide or show the thread list</dd>
                <dt><Kbd>{SHORT.right}</Kbd></dt><dd>Hide or show the details panel</dd>
                <dt><Kbd>{SHORT.top}</Kbd></dt><dd>Hide or show the thread top bar (focus mode)</dd>
                <dt><Kbd>{SPLIT_SHORT}</Kbd></dt><dd>Open or close split view</dd>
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
        <UrlHoverToast />
      </div>
      </SubagentOpenCtx.Provider>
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
