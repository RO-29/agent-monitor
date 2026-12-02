// /needs: requests that wait for you on top (only when there are any), then the recent alerts, then the command box.
import { lazy, Suspense } from "react";
import { RunStarter } from "./LoginCards";

const Waiting = lazy(() => import("./Approvals"));
const Recent = lazy(() => import("./Notifications"));

export default function NeedsPage() {
  return (
    <div className="needs-page">
      <div className="needs-col">
        <Suspense fallback={null}>
          <Waiting embedded />
          <Recent />
          <div className="needs-run">
            <RunStarter />
          </div>
        </Suspense>
      </div>
    </div>
  );
}
