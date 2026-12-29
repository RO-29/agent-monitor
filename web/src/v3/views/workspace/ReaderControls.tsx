import type { RefObject } from "react";
import { setProseFont, setReaderMode, useProseFont, useReaderMode, type ReaderMode } from "../../../app/prefs";

const LABELS: Record<ReaderMode, string> = { calm: "Calm", technical: "Technical", focus: "Focus" };
const NEXT: Record<ReaderMode, ReaderMode> = { calm: "technical", technical: "focus", focus: "calm" };

function jumpAnswer(feed: HTMLElement | null, dir: -1 | 1) {
  if (!feed) return;
  const nodes = Array.from(feed.querySelectorAll<HTMLElement>('[data-turn-role="assistant"]'));
  if (!nodes.length) return;
  const top = feed.getBoundingClientRect().top + 28;
  let cur = -1;
  for (let i = 0; i < nodes.length; i++) {
    if (nodes[i].getBoundingClientRect().top <= top + 8) cur = i;
  }
  const target = dir > 0 ? Math.min(nodes.length - 1, cur + 1) : Math.max(0, cur <= 0 ? 0 : cur - 1);
  nodes[target]?.scrollIntoView({ behavior: "smooth", block: "start" });
}

/** Quick reading mode controls for the workspace header bar. */
export function ReaderBarControls({ feedRef }: { feedRef?: RefObject<HTMLDivElement | null> }) {
  const mode = useReaderMode();
  if (mode === "focus") {
    return (
      <span className="wfocus-nav">
        {feedRef && (
          <>
            <button type="button" className="wread-pick" onClick={() => jumpAnswer(feedRef.current, -1)} title="Previous answer">
              ↑ Prev
            </button>
            <button type="button" className="wread-pick" onClick={() => jumpAnswer(feedRef.current, 1)} title="Next answer">
              ↓ Next
            </button>
          </>
        )}
        <button type="button" className="wread-pick on" onClick={() => setReaderMode("calm")} title="Exit Focus Reader">
          Exit Focus
        </button>
      </span>
    );
  }
  return (
    <button
      type="button"
      className="wread-pick"
      onClick={() => setReaderMode(NEXT[mode])}
      title={`Reading mode: ${LABELS[mode]}. Click to switch to ${LABELS[NEXT[mode]]}.`}
    >
      {LABELS[mode]}
    </button>
  );
}

/** Reading mode and prose font items for the workspace "..." menu. */
export function ReaderMenuItems() {
  const mode = useReaderMode();
  const font = useProseFont();
  return (
    <>
      <div className="wread-row">
        <span>Reading</span>
        <span className="wread-seg" role="group" aria-label="Reading mode">
          {(["calm", "technical", "focus"] as const).map((m) => (
            <button key={m} type="button" className={mode === m ? "on" : ""} onClick={() => setReaderMode(m)}>
              {LABELS[m]}
            </button>
          ))}
        </span>
      </div>
      <div className="wread-row">
        <span>Prose</span>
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
