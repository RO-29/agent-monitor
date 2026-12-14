import { Boundary } from "./components/Boundary";
import { lazy, Suspense, useEffect } from "react";
import { Navigate, Route, Routes, useLocation, useParams } from "react-router-dom";
import { useOrch } from "./api/orch";
import { useV3 } from "./live";
import { PageFallback } from "./components/PageFallback";
import V3Shell, { MorePage } from "./Shell";
import Workspace from "./views/workspace/Workspace";
import "./styles/hybrid-glass.css";

const Now = lazy(() => import("./views/Now"));
const ThreadPage = lazy(() => import("./views/thread/ThreadView"));
const ReplayPage = lazy(() => import("./views/Replay"));
const Compare = lazy(() => import("./views/workspace/Compare"));
const Tasks = lazy(() => import("./views/Tasks"));
const TracePage = lazy(() => import("./views/TracePage"));
const Explore = lazy(() => import("./views/Explore"));
const Errors = lazy(() => import("./views/Errors"));
const Tracing = lazy(() => import("./views/Tracing"));
const Insights = lazy(() => import("./views/Insights"));
const Monitors = lazy(() => import("./views/Monitors"));
const Intel = lazy(() => import("./views/Intel"));
const Rules = lazy(() => import("./views/Rules"));
const Menubar = lazy(() => import("./views/Menubar"));
const TVPage = lazy(() => import("./TvRoute"));
const FloatPage = lazy(() => import("./views/Float"));
const ApprovalsPage = lazy(() => import("./views/Approvals"));
const PairPage = lazy(() => import("./views/Pair"));
const MachinesPage = lazy(() => import("./views/settings/Machines"));
const PeerPage = lazy(() => import("./views/PeerPage"));
const DevicesPage = lazy(() => import("./views/settings/Devices"));
const NotifySettingsPage = lazy(() => import("./views/settings/NotifySettings"));
const LimitsPage = lazy(() => import("./views/settings/Limits"));
const VoicePage = lazy(() => import("./views/settings/Voice"));
const StoragePage = lazy(() => import("./views/settings/Storage"));
const WiringPage = lazy(() => import("./views/settings/Wiring"));
const McpServersPage = lazy(() => import("./views/settings/McpServers"));
const CommandsPage = lazy(() => import("./views/Commands"));
const TemplatesPage = lazy(() => import("./views/settings/Templates"));
const SchedulesPage = lazy(() => import("./views/settings/Schedules"));
const NeedsLayout = lazy(() => import("./views/NeedsLayout"));
const AutomationsPage = lazy(() => import("./views/settings/Automations"));
const NeedsPage = lazy(() => import("./views/Needs"));

/** Redirect for an old URL. Counts hits per path so unused ones can go. */
function Legacy({ to }: { to: string }) {
  const loc = useLocation();
  try {
    const h = JSON.parse(localStorage.getItem("am.legacyHits") || "{}");
    h[loc.pathname] = (h[loc.pathname] || 0) + 1;
    localStorage.setItem("am.legacyHits", JSON.stringify(h));
  } catch {
    /* storage unavailable */
  }
  return <Navigate to={to} replace />;
}

/** /t/{id} of a driven thread opens it in the Workspace, so every old link lands in the right place. */
function ThreadOrWork() {
  const { threadId = "" } = useParams();
  const v = useV3();
  const orch = useOrch();
  const id = decodeURIComponent(threadId);
  const row = v.threads.find((t) => t.id === id);
  const d = row?.kind === "driven" ? row.drivenId || row.id : orch.threads.has(id) ? id : undefined;
  if (d) return <Legacy to={`/w/${encodeURIComponent(d)}`} />;
  return <ThreadPage />;
}

/** Old deep links (/session/:id, /thread/:id, /learnings, /#s=) open the thread in the workspace. */
function ToWorkspace() {
  const loc = useLocation();
  const st = useV3();
  const m = /^\/(?:session|thread)\/([^/?#]+)/.exec(loc.pathname) || /(?:^|[#&])s=([^&]+)/.exec(loc.hash || "");
  const id = m ? decodeURIComponent(m[1]) : "";
  return <Legacy to={id ? `/w/${encodeURIComponent(st.threadOf[id] || id)}` : "/w"} />;
}

export default function V3App() {
  const loc = useLocation();
  if (loc.pathname === "/" && /(?:^|[#&])s=/.test(loc.hash || "")) return <ToWorkspace />;
  return (
    <Routes>
      <Route
        path="/tv"
        element={
          <Suspense fallback={<PageFallback root />}>
            <TVPage />
          </Suspense>
        }
      />
      <Route
        path="/menubar"
        element={
          <Suspense fallback={<PageFallback root />}>
            <Menubar />
          </Suspense>
        }
      />
      <Route
        path="/float"
        element={
          <Boundary what="This window">
            <Suspense fallback={<PageFallback root />}>
              <FloatPage />
            </Suspense>
          </Boundary>
        }
      />
      <Route
        path="/approvals"
        element={
          <Boundary what="This window">
            <Suspense fallback={<PageFallback root />}>
              <ApprovalsPage />
            </Suspense>
          </Boundary>
        }
      />
      <Route
        path="/pair"
        element={
          <Suspense fallback={<PageFallback root />}>
            <PairPage />
          </Suspense>
        }
      />
      <Route path="/session/*" element={<ToWorkspace />} />
      <Route path="/thread/*" element={<ToWorkspace />} />
      <Route path="/learnings" element={<ToWorkspace />} />
      <Route element={<V3Shell />}>
        <Route path="/" element={<Navigate to="/w" replace />} />
        <Route path="/now" element={<Suspense fallback={<PageFallback />}><Now /></Suspense>} />
        {/* Removed layouts: old links open Threads. */}
        {["/desk", "/threads", "/control", "/messages", "/messages/:threadId", "/inbox/:list", "/board", "/timeline"].map((p) => (
          <Route key={p} path={p} element={<Legacy to="/w" />} />
        ))}
        <Route path="/w" element={<Workspace />} />
        <Route path="/w/new" element={<Workspace />} />
        <Route path="/w/search" element={<Workspace />} />
        <Route path="/w/compare/:group" element={<Compare />} />
        <Route path="/w/:threadId" element={<Workspace />} />
        <Route path="/w/:threadId/linked" element={<Workspace />} />
        <Route path="/inbox" element={<Legacy to="/w" />} />
        <Route path="/t/:threadId" element={<Suspense fallback={<PageFallback />}><ThreadOrWork /></Suspense>} />
        <Route element={<Suspense fallback={<PageFallback />}><NeedsLayout /></Suspense>}>
          <Route path="/needs" element={<Suspense fallback={<PageFallback />}><NeedsPage /></Suspense>} />
          <Route path="/needs/recent" element={<Suspense fallback={<PageFallback />}><NeedsPage /></Suspense>} />
          <Route path="/rules" element={<Rules />} />
        </Route>
        <Route path="/notifications" element={<Legacy to="/needs/recent" />} />
        <Route path="/replay/:id" element={<Suspense fallback={<PageFallback />}><ReplayPage /></Suspense>} />
        <Route path="/tasks" element={<Tasks />} />
        <Route path="/traces/:sessionId/:turn" element={<TracePage />} />
        <Route element={<Insights />}>
          <Route path="/explore" element={<Explore />} />
          <Route path="/errors" element={<Errors />} />
          <Route path="/tracing" element={<Tracing />} />
        </Route>
        <Route path="/insights" element={<Legacy to="/errors" />} />
        <Route path="/monitors" element={<Monitors />} />
        <Route path="/intel" element={<Intel />} />
        <Route path="/more" element={<MorePage />} />
        <Route path="/settings" element={<MorePage />} />
        <Route
          path="/settings/devices"
          element={
            <Suspense fallback={<PageFallback />}>
              <DevicesPage />
            </Suspense>
          }
        />
        <Route path="/settings/machines" element={<Suspense fallback={<PageFallback />}><MachinesPage /></Suspense>} />
        <Route path="/m/:peer" element={<Suspense fallback={<PageFallback />}><PeerPage /></Suspense>} />
        <Route path="/settings/notifications" element={<Suspense fallback={<PageFallback />}><NotifySettingsPage /></Suspense>} />
        <Route path="/settings/limits" element={<Suspense fallback={<PageFallback />}><LimitsPage /></Suspense>} />
        <Route path="/settings/voice" element={<Suspense fallback={<PageFallback />}><VoicePage /></Suspense>} />
        <Route path="/settings/storage" element={<Suspense fallback={<PageFallback />}><StoragePage /></Suspense>} />
        <Route path="/settings/agents" element={<Suspense fallback={<PageFallback />}><WiringPage /></Suspense>} />
        <Route path="/settings/mcp" element={<Suspense fallback={<PageFallback />}><McpServersPage /></Suspense>} />
        <Route path="/commands" element={<Suspense fallback={<PageFallback />}><CommandsPage /></Suspense>} />
        <Route path="/settings/automations" element={<Suspense fallback={<PageFallback />}><AutomationsPage /></Suspense>}>
          <Route index element={<Suspense fallback={<PageFallback />}><TemplatesPage /></Suspense>} />
          <Route path="schedules" element={<Suspense fallback={<PageFallback />}><SchedulesPage /></Suspense>} />
        </Route>
        <Route path="/settings/templates" element={<Legacy to="/settings/automations" />} />
        <Route path="/settings/schedules" element={<Legacy to="/settings/automations/schedules" />} />
        <Route path="/templates" element={<Legacy to="/settings/automations" />} />
        <Route path="/schedules" element={<Legacy to="/settings/automations/schedules" />} />
        <Route path="*" element={<Navigate to="/w" replace />} />
      </Route>
    </Routes>
  );
}
