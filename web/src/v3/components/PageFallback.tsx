// Suspense fallback: a muted "Loading…" line over the shared skeleton bars.
export function PageFallback({ root }: { root?: boolean }) {
  const bars = (
    <div className="skel" role="status" aria-busy="true">
      <span className="muted xs">Loading…</span>
      <i />
      <i style={{ width: "70%" }} />
      <i style={{ width: "45%" }} />
    </div>
  );
  return root ? <div className="v3">{bars}</div> : bars;
}
