// Inline file-edit card for fileChange items in chat, with expandable patch preview and DiffDrawer trigger.
import { createContext, useContext, useMemo, useState } from "react";
import type { OFile, OItem } from "../../api/orch";

// Provided by WatchedChat and DrivenChat so clicking any edit card opens DiffDrawer focused on that file.
export const DiffOpenCtx = createContext<((file?: string) => void) | null>(null);

function kindBadge(kind?: string): { letter: string; cls: string } {
  const k = (kind || "").toLowerCase();
  if (k === "add" || k === "added" || k === "create" || k === "new") return { letter: "A", cls: "add" };
  if (k === "del" || k === "delete" || k === "deleted" || k === "remove") return { letter: "D", cls: "del" };
  return { letter: "M", cls: "mod" };
}

function extractPatchLines(it: OItem): string[] {
  const raw = (it.output || it.text || "").trim();
  if (!raw) return [];
  const lines = raw.split("\n");
  const looksLikeDiff = lines.some((l) => l.startsWith("@@ ") || l.startsWith("diff --git") || l.startsWith("+++ ") || l.startsWith("--- ") || /^[+-][^+-]/.test(l));
  if (!looksLikeDiff) return [];
  return lines.slice(0, 80);
}

export function InlineEditCard({ it }: { it: OItem }) {
  const openDiff = useContext(DiffOpenCtx);
  const files: OFile[] = it.files || [];
  const patchLines = useMemo(() => extractPatchLines(it), [it.output, it.text]);
  const [open, setOpen] = useState(false);

  const totals = useMemo(() => {
    let add = 0;
    let del = 0;
    for (const f of files) {
      add += f.add || 0;
      del += f.del || 0;
    }
    if (!files.length && patchLines.length) {
      for (const l of patchLines) {
        if (l.startsWith("+") && !l.startsWith("+++")) add++;
        else if (l.startsWith("-") && !l.startsWith("---")) del++;
      }
    }
    return { add, del };
  }, [files, patchLines]);

  const single = files.length === 1 ? files[0] : null;
  const badge = kindBadge(single?.kind || (files.length > 1 ? "mod" : undefined));
  const title = single ? single.path : files.length > 1 ? `${files.length} files changed` : it.text || "File change";
  const canExpand = files.length > 1 || patchLines.length > 0;
  const focusPath = single?.path || files[0]?.path;

  return (
    <div className="hg-edit">
      <div className="hg-edit-hd">
        <button
          type="button"
          className="hg-edit-tog"
          aria-expanded={canExpand ? open : undefined}
          onClick={() => {
            if (canExpand) setOpen((v) => !v);
            else if (openDiff) openDiff(focusPath);
          }}
          title={title}
        >
          <span className={`hg-edit-st ${badge.cls}`}>{badge.letter}</span>
          <span className="hg-edit-path">{title}</span>
          {(totals.add > 0 || totals.del > 0) && (
            <span className="hg-edit-stat">
              {totals.add > 0 && <span className="hg-bar-add">+{totals.add}</span>}
              {totals.del > 0 && <span className="hg-bar-del">-{totals.del}</span>}
            </span>
          )}
          {canExpand && <span className="xs muted">{open ? "▾" : "▸"}</span>}
        </button>
        {openDiff && (
          <button
            type="button"
            className="hg-edit-open"
            onClick={() => openDiff(focusPath)}
            title="Open in diff review drawer"
          >
            Diff
          </button>
        )}
      </div>

      {open && files.length > 1 && (
        <div className="hg-edit-files">
          {files.map((f, idx) => {
            const b = kindBadge(f.kind);
            return (
              <button
                key={`${f.path}-${idx}`}
                type="button"
                className="hg-edit-frow"
                onClick={() => openDiff?.(f.path)}
                title={f.path}
              >
                <span className={`hg-edit-st ${b.cls}`}>{b.letter}</span>
                <span className="hg-edit-path">{f.path}</span>
                <span className="hg-edit-stat">
                  {!!f.add && <span className="hg-bar-add">+{f.add}</span>}
                  {!!f.del && <span className="hg-bar-del">-{f.del}</span>}
                </span>
              </button>
            );
          })}
        </div>
      )}

      {open && patchLines.length > 0 && (
        <div className="hg-edit-pre">
          {patchLines.map((line, i) => {
            const cls = line.startsWith("@@") ? " hk" : line.startsWith("+") && !line.startsWith("+++") ? " add" : line.startsWith("-") && !line.startsWith("---") ? " del" : "";
            return (
              <div key={i} className={`hg-dl${cls}`}>
                {line || " "}
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
