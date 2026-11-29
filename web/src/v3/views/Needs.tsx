// /needs: requests that wait for you on top (only when there are any), then the recent alerts.
import { lazy, Suspense } from "react";
import { RunStarter } from "./LoginCards";

const Waiting = lazy(() => import("./Approvals"));
const Recent = lazy(() => import("./Notifications"));

export default function NeedsPage() {
  return (
    <div className="needs-page">
      <Suspense fallback={null}>
        <Waiting embedded />
        <RunStarter />
        <Recent />
      </Suspense>
    </div>
  );
}
