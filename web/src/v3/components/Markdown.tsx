import { copyableCode, copyWithToast } from "./CopyBtn";
import { createContext, useContext, useEffect, useMemo, useRef, useState } from "react";
import { DiagramBlock, splitDiagramSegments } from "./DiagramBlock";
import { mdToHtml } from "./markdownParser";
import { openSubagentLink } from "../lib/subagentLink";

export { mdToHtml };

// Parse at most this much per render; the rest waits behind "Show more".
const PARSE_CAP = 200_000;
const THROTTLE_MS = 150;

/** The latest value, updated at most once per `ms` while it keeps changing (streaming text). */
function useThrottled(v: string, ms: number): string {
  const [out, setOut] = useState(v);
  const last = useRef(0);
  useEffect(() => {
    const wait = last.current + ms - Date.now();
    if (wait <= 0) {
      last.current = Date.now();
      setOut(v);
      return;
    }
    const t = window.setTimeout(() => {
      last.current = Date.now();
      setOut(v);
    }, wait);
    return () => window.clearTimeout(t);
  }, [v, ms]);
  return out;
}

/** The chat's input box: Insert passes the block's raw text and fence language (see lib/insert insertFor). */
export const FillCtx = createContext<((raw: string, lang: string) => void) | null>(null);

/** Opens a clicked [Subagent Name](<id>) markdown link inside Agent Monitor. */
export const SubagentOpenCtx = createContext<((targetId: string) => void | Promise<void>) | null>(null);

/** Handles clicks inside rendered markdown: subagent links, Insert button, and code Copy button. */
async function onMdClick(
  e: React.MouseEvent,
  fill: ((code: string, lang: string) => void) | null,
  openSubagent: ((targetId: string) => void | Promise<void>) | null,
) {
  const el = e.target instanceof Element ? e.target : (e.target as Node | null)?.parentElement;
  if (!el) return;
  const sub = el.closest("a.md-subagent[data-subagent-id]") as HTMLAnchorElement | null;
  if (sub) {
    e.preventDefault();
    e.stopPropagation();
    const id = sub.getAttribute("data-subagent-id") || "";
    if (!id) return;
    if (openSubagent) {
      await openSubagent(id);
    } else {
      await openSubagentLink(id, {});
    }
    return;
  }
  const w = el.closest("button.mdwrap");
  const wrapBox = w?.closest(".mdcode-w");
  if (w && wrapBox) {
    e.stopPropagation();
    const on = wrapBox.classList.toggle("is-wrap");
    w.classList.toggle("on", on);
    w.setAttribute("aria-pressed", on ? "true" : "false");
    return;
  }
  const f = el.closest("button.mdfill");
  const fpre = f?.closest(".mdcode-w")?.querySelector("pre.mdcode");
  if (f && fpre && fill) {
    e.stopPropagation();
    fill(fpre.textContent || "", fpre.getAttribute("data-lang") || "");
    return;
  }
  const b = el.closest("button.mdcpy");
  const pre = b?.closest(".mdcode-w")?.querySelector("pre.mdcode");
  if (!b || !pre) return;
  e.stopPropagation();
  if (!(await copyWithToast(copyableCode(pre.textContent || "", pre.getAttribute("data-lang") || "")))) return;
  b.textContent = "Copied";
  b.classList.add("on");
  window.setTimeout(() => {
    b.textContent = "Copy";
    b.classList.remove("on");
  }, 1400);
}

/** Renders agent prose. Replies over `collapseAt` lines show the start and a "Show all" button. */
export function Markdown({ text: live, collapseAt = 30, className = "" }: { text: string; collapseAt?: number; className?: string }) {
  const fill = useContext(FillCtx);
  const openSubagent = useContext(SubagentOpenCtx);
  const text = useThrottled(live || "", THROTTLE_MS);
  const [all, setAll] = useState(false);
  const [cap, setCap] = useState(PARSE_CAP);
  const lines = useMemo(() => text.split("\n"), [text]);
  const long = collapseAt > 0 && lines.length > collapseAt;
  const src = long && !all ? lines.slice(0, collapseAt).join("\n") : text;
  const cut = src.length > cap;
  const clipped = cut ? src.slice(0, cap) : src;
  const blocks = useMemo(
    () =>
      splitDiagramSegments(clipped).map((seg) =>
        seg.kind === "diagram" ? seg : { kind: "md" as const, html: mdToHtml(seg.text, { highlight: true }) },
      ),
    [clipped],
  );
  const singleHtml = blocks.length === 1 && blocks[0].kind === "md" ? blocks[0].html : null;
  return (
    <div className={`md ${fill ? "can-fill " : ""}${className}`}>
      {singleHtml !== null ? (
        <div dangerouslySetInnerHTML={{ __html: singleHtml }} onClick={(e) => void onMdClick(e, fill, openSubagent)} />
      ) : (
        <div onClick={(e) => void onMdClick(e, fill, openSubagent)}>
          {blocks.map((b, i) =>
            b.kind === "diagram" ? (
              <DiagramBlock key={i} spec={b.spec} raw={b.raw} lang={b.lang} />
            ) : (
              <div key={i} className="am-diag-seg" dangerouslySetInnerHTML={{ __html: b.html }} />
            ),
          )}
        </div>
      )}
      {cut && (
        <button className="btn sm ghost mdmore" onClick={() => setCap(cap + PARSE_CAP)}>
          Show more · {Math.ceil((src.length - cap) / 1024)} KB not shown
        </button>
      )}
      {long && !cut && (
        <button className="btn sm ghost mdmore" onClick={() => setAll(!all)}>
          {all ? "Show less" : `Show all · ${lines.length - collapseAt} more lines`}
        </button>
      )}
    </div>
  );
}
