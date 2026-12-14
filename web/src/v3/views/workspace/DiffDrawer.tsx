// Right-side slide-over diff review drawer with Unified/Split view, inline comments, revert, and commit/push/PR bar.
import { Fragment, useContext, useEffect, useMemo, useRef, useState } from "react";
import { showToast } from "../../../app/toast";
import { ApiError } from "../../api/client";
import { gitApi, revertFile, sendMessage, spendBlockOf, type ODetail, type ODiff, type ODiffFile } from "../../api/orch";
import { FillCtx } from "../../components/Markdown";
import { parsePatch, rawHunks, statusInfo, trapTab } from "./Diff";
import { commentKey, composeComments, useDiffComments, type DiffComment } from "./diffComments";
import { commitSubject, gitErrorToast, prBody, pushBlocked, refreshGit, shortSha, type DiffNav, type GitEntry } from "./git";

interface SplitPair {
  left?: { line?: number; text: string; kind: "ctx" | "del" };
  right?: { line?: number; text: string; kind: "ctx" | "add" };
}

type ParsedRow = ReturnType<typeof parsePatch>[number];
type LineItem = { o?: number; n?: number; text: string };
type SplitRow =
  | Extract<ParsedRow, { t: "hunk" }>
  | Extract<ParsedRow, { t: "note" }>
  | Extract<ParsedRow, { t: "fold" }>
  | { t: "pair"; pair: SplitPair };

function buildSplitRows(rows: ParsedRow[]): SplitRow[] {
  const out: SplitRow[] = [];
  let i = 0;
  while (i < rows.length) {
    const r = rows[i];
    if (r.t === "hunk" || r.t === "note" || r.t === "fold") {
      out.push(r);
      i++;
      continue;
    }
    if (r.t === "ctx") {
      out.push({ t: "pair", pair: { left: { line: r.o, text: r.text, kind: "ctx" }, right: { line: r.n, text: r.text, kind: "ctx" } } });
      i++;
      continue;
    }
    const dels: LineItem[] = [];
    const adds: LineItem[] = [];
    while (i < rows.length) {
      const cur = rows[i];
      if (cur.t !== "del") break;
      dels.push({ o: cur.o, n: cur.n, text: cur.text });
      i++;
    }
    while (i < rows.length) {
      const cur = rows[i];
      if (cur.t !== "add") break;
      adds.push({ o: cur.o, n: cur.n, text: cur.text });
      i++;
    }
    const n = Math.max(dels.length, adds.length);
    for (let k = 0; k < n; k++) {
      const d = dels[k];
      const a = adds[k];
      out.push({
        t: "pair",
        pair: {
          left: d ? { line: d.o, text: d.text, kind: "del" } : undefined,
          right: a ? { line: a.n, text: a.text, kind: "add" } : undefined,
        },
      });
    }
  }
  return out;
}

function splitName(p: string): { name: string; dir: string } {
  const i = p.lastIndexOf("/");
  return i < 0 ? { name: p, dir: "" } : { name: p.slice(i + 1), dir: p.slice(0, i) };
}

function rangeLabel(nav: DiffNav, d?: ODiff | null): string {
  if (nav.label) return nav.label;
  if (nav.run != null) return `Turn ${nav.run}`;
  const from = nav.from || d?.from || "HEAD";
  const to = nav.to || d?.to || "worktree";
  if (from === "head" && to === "worktree") return "Working tree changes";
  if (to === "worktree") return `${shortSha(from)} -> working tree`;
  return `${shortSha(from)} -> ${shortSha(to)}`;
}

export function DiffDrawer({
  threadId,
  nav,
  onClose,
  onFile,
  detail,
  git,
  onGitChange,
}: {
  threadId: string;
  nav: DiffNav;
  onClose: () => void;
  onFile: (f: string) => void;
  detail?: ODetail;
  git?: GitEntry;
  onGitChange?: () => void;
}) {
  const [diff, setDiff] = useState<ODiff | null>(null);
  const [err, setErr] = useState("");
  const [loading, setLoading] = useState(true);
  const [reloadSeq, setReloadSeq] = useState(0);
  const [viewMode, setViewMode] = useState<"unified" | "split">("unified");
  const [wrap, setWrap] = useState(true);
  const [full, setFull] = useState(false);
  const [openFolds, setOpenFolds] = useState<Set<number>>(() => new Set());
  const [editing, setEditing] = useState<{ line: number; old?: boolean; quote: string; text: string } | null>(null);
  const [confirmHunk, setConfirmHunk] = useState<number | null>(null);
  const [revertingHunk, setRevertingHunk] = useState<number | null>(null);
  const [confirmFile, setConfirmFile] = useState(false);
  const [revertingFile, setRevertingFile] = useState(false);
  const [sendingComments, setSendingComments] = useState(false);

  // Sticky footer git forms (driven threads only).
  const [footerForm, setFooterForm] = useState<null | "commit" | "pr">(null);
  const [commitMsg, setCommitMsg] = useState("");
  const [prTitle, setPrTitle] = useState("");
  const [prDraft, setPrDraft] = useState(false);
  const [gitBusy, setGitBusy] = useState("");

  const boxRef = useRef<HTMLDivElement>(null);
  const paneRef = useRef<HTMLDivElement>(null);
  const fill = useContext(FillCtx);
  const watched = threadId.startsWith("cwd:");
  const drafts = useDiffComments(threadId);

  useEffect(() => {
    let alive = true;
    setLoading(true);
    setErr("");
    const q = { from: nav.from || undefined, to: nav.to || undefined, run: nav.run };
    const call = watched ? gitApi().cwdDiff(threadId.slice(4), q) : gitApi().diff(threadId, q);
    call
      .then((d) => {
        if (!alive) return;
        setDiff(d);
        setLoading(false);
      })
      .catch((e) => {
        if (!alive) return;
        setErr((e as Error).message || "Could not load diff");
        setLoading(false);
      });
    return () => {
      alive = false;
    };
  }, [threadId, nav.from, nav.to, nav.run, watched, reloadSeq]);

  const files = useMemo(() => {
    const raw = diff?.files || [];
    if (!nav.paths?.length) return raw;
    const allow = new Set(nav.paths);
    const filtered = raw.filter((f) => allow.has(f.path));
    return filtered.length ? filtered : raw;
  }, [diff, nav.paths]);
  const cur: ODiffFile | undefined = useMemo(
    () => (nav.file ? files.find((f) => f.path === nav.file) : undefined) || files[0],
    [files, nav.file],
  );
  const curIdx = cur ? files.indexOf(cur) : -1;

  useEffect(() => {
    setOpenFolds(new Set());
    setEditing(null);
    setConfirmHunk(null);
    setConfirmFile(false);
    if (paneRef.current) paneRef.current.scrollTop = 0;
  }, [cur?.path]);

  useEffect(() => {
    const prev = document.activeElement as HTMLElement | null;
    boxRef.current?.focus();
    return () => prev?.focus?.();
  }, []);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Tab" && boxRef.current) {
        trapTab(e, boxRef.current);
        return;
      }
      if (e.key === "Escape") {
        e.preventDefault();
        if (editing) setEditing(null);
        else if (footerForm) setFooterForm(null);
        else onClose();
        return;
      }
      const tag = (e.target as HTMLElement)?.tagName;
      if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;
      if (e.key === "w") {
        e.preventDefault();
        setWrap((v) => !v);
      } else if (e.key === "s") {
        e.preventDefault();
        setViewMode((m) => (m === "unified" ? "split" : "unified"));
      } else if (e.key === "f") {
        e.preventDefault();
        setFull((v) => !v);
      } else if ((e.key === "j" || e.key === "ArrowDown") && files.length && curIdx < files.length - 1) {
        e.preventDefault();
        onFile(files[curIdx + 1].path);
      } else if ((e.key === "k" || e.key === "ArrowUp") && files.length && curIdx > 0) {
        e.preventDefault();
        onFile(files[curIdx - 1].path);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [editing, footerForm, onClose, files, curIdx, onFile]);

  const parsedRows = useMemo(() => (cur && !cur.binary && cur.patch ? parsePatch(cur.patch) : []), [cur]);
  const splitRows = useMemo(() => (viewMode === "split" ? buildSplitRows(parsedRows) : []), [viewMode, parsedRows]);
  const hunks = useMemo(() => (cur?.patch ? rawHunks(cur.patch) : []), [cur?.patch]);

  const commentMap = useMemo(() => {
    const m = new Map<string, DiffComment>();
    if (!cur) return m;
    for (const c of drafts.list) if (c.path === cur.path) m.set(commentKey(c.path, c.line, c.old), c);
    return m;
  }, [drafts.list, cur]);

  const commentCountByFile = useMemo(() => {
    const m = new Map<string, number>();
    for (const c of drafts.list) m.set(c.path, (m.get(c.path) || 0) + 1);
    return m;
  }, [drafts.list]);

  const totalAdd = files.reduce((s, f) => s + (f.add || 0), 0);
  const totalDel = files.reduce((s, f) => s + (f.del || 0), 0);
  const isWorktree = diff?.to === "worktree";
  const canRevertHunk = isWorktree && cur?.status === "modified" && !!cur?.hash && !cur?.truncated;
  const canRevertFile = isWorktree && !!cur;
  const hasFileFingerprint = !!cur?.fingerprint;

  const openCommentEditor = (line: number | undefined, old: boolean, quote: string) => {
    if (!cur || !line) return;
    const existing = commentMap.get(commentKey(cur.path, line, old));
    setEditing({ line, old, quote, text: existing?.text || "" });
  };

  const saveComment = () => {
    if (!cur || !editing) return;
    const text = editing.text.trim();
    if (!text) drafts.remove(cur.path, editing.line, editing.old);
    else drafts.put({ path: cur.path, line: editing.line, old: editing.old, quote: editing.quote, text });
    setEditing(null);
  };

  const sendComments = async () => {
    if (!drafts.list.length) return;
    const body = composeComments(drafts.list);
    if (watched) {
      fill?.(body, "");
      drafts.clear();
      showToast("Comments added to prompt");
      onClose();
      return;
    }
    setSendingComments(true);
    try {
      await sendMessage(threadId, body);
      drafts.clear();
      showToast("Sent review comments");
      onClose();
    } catch (e) {
      const sb = spendBlockOf(e);
      showToast(sb ? sb.error : `Could not send comments: ${(e as Error).message}`, undefined, { kind: "alert" });
    } finally {
      setSendingComments(false);
    }
  };

  const doRevertHunk = async (hunkIdx: number) => {
    if (!cur || !cur.hash || !hunks[hunkIdx]) return;
    setRevertingHunk(hunkIdx);
    try {
      const payload = watched
        ? { cwd: threadId.slice(4), path: cur.path, hunk: hunks[hunkIdx], hash: cur.hash }
        : { thread: threadId, path: cur.path, hunk: hunks[hunkIdx], hash: cur.hash };
      await gitApi().revertHunk(payload);
      showToast("Reverted hunk");
      setConfirmHunk(null);
      setReloadSeq((n) => n + 1);
      refreshGit(threadId);
      onGitChange?.();
    } catch (e) {
      gitErrorToast("Could not revert hunk", e);
    } finally {
      setRevertingHunk(null);
    }
  };

  const doRevertFile = async () => {
    if (!cur) return;
    if (!cur.fingerprint) {
      setConfirmFile(false);
      showToast("Could not revert file", "File fingerprint is missing. Reloading the diff.", { kind: "alert" });
      setReloadSeq((n) => n + 1);
      return;
    }
    setRevertingFile(true);
    try {
      const payload = watched
        ? { cwd: threadId.slice(4), path: cur.path, fingerprint: cur.fingerprint }
        : { threadId, path: cur.path, fingerprint: cur.fingerprint };
      await revertFile(payload);
      showToast(`Reverted ${cur.path}`);
      setConfirmFile(false);
      setReloadSeq((n) => n + 1);
      refreshGit(threadId);
      onGitChange?.();
    } catch (e) {
      setConfirmFile(false);
      if (e instanceof ApiError && e.status === 409) {
        const msg = (e.body as { error?: string } | undefined)?.error || e.message || "File changed since the diff loaded or the thread is running.";
        showToast("File changed since diff loaded", msg, { kind: "alert" });
      } else {
        gitErrorToast("Could not revert file", e);
      }
      setReloadSeq((n) => n + 1);
      refreshGit(threadId);
      onGitChange?.();
    } finally {
      setRevertingFile(false);
    }
  };

  const g = git?.data;
  const doCommit = async () => {
    const msg = commitMsg.trim();
    if (!msg) return;
    setGitBusy("commit");
    try {
      const r = await gitApi().commit(threadId, msg);
      showToast(`Committed ${shortSha(r.sha)}`);
      setFooterForm(null);
      setCommitMsg("");
      setReloadSeq((n) => n + 1);
      refreshGit(threadId);
      onGitChange?.();
    } catch (e) {
      gitErrorToast("Commit failed", e);
    } finally {
      setGitBusy("");
    }
  };

  const doPush = async () => {
    setGitBusy("push");
    try {
      await gitApi().push(threadId);
      showToast("Pushed branch");
      refreshGit(threadId);
      onGitChange?.();
    } catch (e) {
      gitErrorToast("Push failed", e);
    } finally {
      setGitBusy("");
    }
  };

  const doPr = async () => {
    const title = prTitle.trim();
    if (!title) return;
    setGitBusy("pr");
    try {
      const body = detail ? prBody(detail) : "";
      const r = await gitApi().pr(threadId, { title, body, draft: prDraft, base: g?.defaultBranch });
      showToast("Pull request created", r.url || undefined);
      setFooterForm(null);
      refreshGit(threadId);
      onGitChange?.();
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) showToast("Push the branch first before opening a PR", undefined, { kind: "alert" });
      else gitErrorToast("Could not open PR", e);
    } finally {
      setGitBusy("");
    }
  };

  const renderCommentBlock = (line: number | undefined, old: boolean) => {
    if (!cur || !line) return null;
    const isEd = editing && editing.line === line && !!editing.old === old;
    const c = commentMap.get(commentKey(cur.path, line, old));
    return (
      <>
        {c && !isEd && (
          <div className="hg-dr-cm">
            <span className="hg-dr-cm-t">{c.text}</span>
            <button type="button" className="btn sm" onClick={() => setEditing({ line, old, quote: c.quote, text: c.text })}>
              Edit
            </button>
            <button type="button" className="btn sm ghost" onClick={() => drafts.remove(cur.path, line, old)}>
              Delete
            </button>
          </div>
        )}
        {isEd && (
          <form
            className="hg-dr-cform"
            onSubmit={(e) => {
              e.preventDefault();
              saveComment();
            }}
          >
            <input
              autoFocus
              value={editing.text}
              onChange={(e) => setEditing({ ...editing, text: e.target.value })}
              placeholder={`Comment on line ${line}...`}
            />
            <button type="submit" className="btn sm pri">
              Save
            </button>
            <button type="button" className="btn sm ghost" onClick={() => setEditing(null)}>
              Cancel
            </button>
          </form>
        )}
      </>
    );
  };

  return (
    <div
      className="hg-scrim"
      role="dialog"
      aria-modal="true"
      aria-label="Diff review drawer"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div className={`hg-drawer${full ? " full" : ""}`} ref={boxRef} tabIndex={-1}>
        <div className="hg-dr-hd">
          <button type="button" className="btn sm ghost" onClick={onClose} title="Close (Esc)">
            ✕
          </button>
          <span className="hg-dr-title">{rangeLabel(nav, diff)}</span>
          {files.length > 0 && (
            <span className="xs mono muted">
              {files.length} {files.length === 1 ? "file" : "files"}{" "}
              <span className="hg-bar-add">+{totalAdd}</span>{" "}
              <span className="hg-bar-del">-{totalDel}</span>
            </span>
          )}
          <span className="sp" />
          {drafts.list.length > 0 && (
            <>
              <button type="button" className="btn sm pri" disabled={sendingComments} onClick={() => void sendComments()}>
                {sendingComments ? "Sending..." : `${watched ? "Insert" : "Send"} ${drafts.list.length} ${drafts.list.length === 1 ? "comment" : "comments"}`}
              </button>
              <button type="button" className="btn sm ghost" onClick={drafts.clear}>
                Clear
              </button>
            </>
          )}
          <div className="hg-dr-seg" role="group" aria-label="Diff layout">
            <button type="button" aria-pressed={viewMode === "unified"} onClick={() => setViewMode("unified")}>
              Unified
            </button>
            <button type="button" aria-pressed={viewMode === "split"} onClick={() => setViewMode("split")}>
              Split
            </button>
          </div>
          <button type="button" className="btn sm ghost" onClick={() => setWrap((v) => !v)} title="Toggle line wrap (w)">
            {wrap ? "Wrap" : "No wrap"}
          </button>
          <button type="button" className="btn sm ghost" onClick={() => setFull((v) => !v)} title="Toggle fullscreen (f)">
            {full ? "Exit full" : "Full"}
          </button>
        </div>

        {files.length > 1 && (
          <div className="hg-dr-mob">
            <select aria-label="Select file" value={cur?.path || ""} onChange={(e) => onFile(e.target.value)}>
              {files.map((f) => (
                <option key={f.path} value={f.path}>
                  [{statusInfo(f.status).l}] {f.path} (+{f.add} -{f.del})
                </option>
              ))}
            </select>
          </div>
        )}

        <div className="hg-dr-body">
          <aside className="hg-dr-tree" aria-label="Changed files">
            {loading && !files.length && <div className="xs muted" style={{ padding: 8 }}>Loading diff...</div>}
            {!loading && !err && !files.length && <div className="xs muted" style={{ padding: 8 }}>No changed files.</div>}
            {files.map((f) => {
              const st = statusInfo(f.status);
              const { name, dir } = splitName(f.path);
              const cmCount = commentCountByFile.get(f.path) || 0;
              const badgeCls = st.l === "A" ? "add" : st.l === "D" ? "del" : "mod";
              return (
                <button
                  key={f.path}
                  type="button"
                  className={`hg-dr-f${cur?.path === f.path ? " on" : ""}`}
                  onClick={() => onFile(f.path)}
                  title={f.path}
                >
                  <span className={`hg-edit-st ${badgeCls}`}>{st.l}</span>
                  <span className="hg-dr-fn">
                    <b>{name}</b>
                    {dir && <small>{dir}</small>}
                  </span>
                  <span className="hg-edit-stat">
                    {cmCount > 0 && <span className="xs muted">💬{cmCount}</span>}
                    {f.add > 0 && <span className="hg-bar-add">+{f.add}</span>}
                    {f.del > 0 && <span className="hg-bar-del">-{f.del}</span>}
                  </span>
                </button>
              );
            })}
          </aside>

          <div className="hg-dr-pane" ref={paneRef}>
            {err && <div className="werr" style={{ margin: 14 }}>{err}</div>}
            {!err && !loading && !cur && <div className="xs muted" style={{ padding: 20 }}>Working tree is clean.</div>}
            {cur && (
              <>
                <div className="hg-dr-fhd">
                  <span className="hg-dr-fpath" title={cur.path}>
                    {cur.oldPath ? `${cur.oldPath} -> ${cur.path}` : cur.path}
                  </span>
                  <span className="hg-edit-stat">
                    <span className="hg-bar-add">+{cur.add}</span>
                    <span className="hg-bar-del">-{cur.del}</span>
                  </span>
                  {canRevertFile && !confirmFile && (
                    <button
                      type="button"
                      className="btn sm ghost"
                      disabled={!hasFileFingerprint}
                      title={!hasFileFingerprint ? "File fingerprint unavailable; reload the diff to revert" : undefined}
                      onClick={() => setConfirmFile(true)}
                    >
                      Revert file
                    </button>
                  )}
                  {canRevertFile && confirmFile && (
                    <>
                      <button type="button" className="btn sm deny" disabled={revertingFile || !hasFileFingerprint} onClick={() => void doRevertFile()}>
                        {revertingFile ? "Reverting..." : "Confirm revert"}
                      </button>
                      <button type="button" className="btn sm ghost" onClick={() => setConfirmFile(false)}>
                        Cancel
                      </button>
                    </>
                  )}
                </div>

                {cur.binary ? (
                  <div className="xs muted" style={{ padding: 20 }}>Binary file changed.</div>
                ) : !cur.patch ? (
                  <div className="xs muted" style={{ padding: 20 }}>No textual diff available.</div>
                ) : (
                  <div className={`hg-dr-code${wrap ? " wrap" : ""}`}>
                    {viewMode === "unified"
                      ? parsedRows.map((row, idx) => {
                          if (row.t === "hunk") {
                            return (
                              <div key={idx} className="hg-dr-hk">
                                <span className="hg-dr-hk-t">{row.text}</span>
                                {canRevertHunk && confirmHunk !== row.h && (
                                  <button type="button" className="btn sm ghost" onClick={() => setConfirmHunk(row.h)}>
                                    Revert hunk
                                  </button>
                                )}
                                {canRevertHunk && confirmHunk === row.h && (
                                  <>
                                    <button type="button" className="btn sm deny" disabled={revertingHunk === row.h} onClick={() => void doRevertHunk(row.h)}>
                                      {revertingHunk === row.h ? "Reverting..." : "Confirm"}
                                    </button>
                                    <button type="button" className="btn sm ghost" onClick={() => setConfirmHunk(null)}>
                                      Cancel
                                    </button>
                                  </>
                                )}
                              </div>
                            );
                          }
                          if (row.t === "note") {
                            return <div key={idx} className="hg-dr-hk">{row.text}</div>;
                          }
                          if (row.t === "fold") {
                            const expanded = openFolds.has(row.id);
                            if (!expanded) {
                              return (
                                <div key={idx} className="hg-dr-hk">
                                  <button
                                    type="button"
                                    className="btn xs ghost"
                                    onClick={() => setOpenFolds((s) => new Set(s).add(row.id))}
                                  >
                                    Show {row.rows.length} unchanged lines
                                  </button>
                                </div>
                              );
                            }
                            return (
                              <Fragment key={idx}>
                                {row.rows.map((fr, fi) =>
                                  fr.t === "ctx" ? (
                                    <div key={fi} className="hg-dr-ul" onClick={() => openCommentEditor(fr.n, false, fr.text)}>
                                      <span className="hg-dr-ln">{fr.o ?? ""}</span>
                                      <span className="hg-dr-ln">{fr.n ?? ""}</span>
                                      <span className="hg-dr-sg"> </span>
                                      <pre>{fr.text}</pre>
                                    </div>
                                  ) : null,
                                )}
                              </Fragment>
                            );
                          }
                          const isOld = row.t === "del";
                          const lineNum = isOld ? row.o : row.n;
                          const sign = row.t === "add" ? "+" : row.t === "del" ? "-" : " ";
                          return (
                            <Fragment key={idx}>
                              <div
                                className={`hg-dr-ul${row.t === "add" ? " add" : row.t === "del" ? " del" : ""}`}
                                onClick={() => openCommentEditor(lineNum, isOld, row.text)}
                                title="Click to add inline comment"
                              >
                                <span className="hg-dr-ln">{row.o ?? ""}</span>
                                <span className="hg-dr-ln">{row.n ?? ""}</span>
                                <span className={`hg-dr-sg${row.t === "add" ? " add" : row.t === "del" ? " del" : ""}`}>{sign}</span>
                                <pre>{row.text}</pre>
                              </div>
                              {renderCommentBlock(lineNum, isOld)}
                            </Fragment>
                          );
                        })
                      : splitRows.map((row, idx) => {
                          if (row.t === "hunk") {
                            return (
                              <div key={idx} className="hg-dr-hk">
                                <span className="hg-dr-hk-t">{row.text}</span>
                                {canRevertHunk && confirmHunk !== row.h && (
                                  <button type="button" className="btn sm ghost" onClick={() => setConfirmHunk(row.h)}>
                                    Revert hunk
                                  </button>
                                )}
                                {canRevertHunk && confirmHunk === row.h && (
                                  <>
                                    <button type="button" className="btn sm deny" disabled={revertingHunk === row.h} onClick={() => void doRevertHunk(row.h)}>
                                      {revertingHunk === row.h ? "Reverting..." : "Confirm"}
                                    </button>
                                    <button type="button" className="btn sm ghost" onClick={() => setConfirmHunk(null)}>
                                      Cancel
                                    </button>
                                  </>
                                )}
                              </div>
                            );
                          }
                          if (row.t === "note") {
                            return <div key={idx} className="hg-dr-hk">{row.text}</div>;
                          }
                          if (row.t === "fold") {
                            const expanded = openFolds.has(row.id);
                            if (!expanded) {
                              return (
                                <div key={idx} className="hg-dr-hk">
                                  <button type="button" className="btn xs ghost" onClick={() => setOpenFolds((s) => new Set(s).add(row.id))}>
                                    Show {row.rows.length} unchanged lines
                                  </button>
                                </div>
                              );
                            }
                            return (
                              <Fragment key={idx}>
                                {row.rows.map((fr, fi) =>
                                  fr.t === "ctx" ? (
                                    <div key={fi} className="hg-dr-sp">
                                      <div className="hg-dr-spc" onClick={() => openCommentEditor(fr.o, true, fr.text)}>
                                        <span className="hg-dr-ln">{fr.o ?? ""}</span>
                                        <span className="hg-dr-sg"> </span>
                                        <pre>{fr.text}</pre>
                                      </div>
                                      <div className="hg-dr-spc" onClick={() => openCommentEditor(fr.n, false, fr.text)}>
                                        <span className="hg-dr-ln">{fr.n ?? ""}</span>
                                        <span className="hg-dr-sg"> </span>
                                        <pre>{fr.text}</pre>
                                      </div>
                                    </div>
                                  ) : null,
                                )}
                              </Fragment>
                            );
                          }
                          const { left, right } = row.pair;
                          return (
                            <Fragment key={idx}>
                              <div className="hg-dr-sp">
                                <div
                                  className={`hg-dr-spc${!left ? " pad" : left.kind === "del" ? " del" : ""}`}
                                  onClick={() => left && openCommentEditor(left.line, left.kind === "del", left.text)}
                                >
                                  <span className="hg-dr-ln">{left?.line ?? ""}</span>
                                  <span className={`hg-dr-sg${left?.kind === "del" ? " del" : ""}`}>{left?.kind === "del" ? "-" : " "}</span>
                                  <pre>{left?.text ?? ""}</pre>
                                </div>
                                <div
                                  className={`hg-dr-spc${!right ? " pad" : right.kind === "add" ? " add" : ""}`}
                                  onClick={() => right && openCommentEditor(right.line, false, right.text)}
                                >
                                  <span className="hg-dr-ln">{right?.line ?? ""}</span>
                                  <span className={`hg-dr-sg${right?.kind === "add" ? " add" : ""}`}>{right?.kind === "add" ? "+" : " "}</span>
                                  <pre>{right?.text ?? ""}</pre>
                                </div>
                              </div>
                              {left && left.kind === "del" && renderCommentBlock(left.line, true)}
                              {right && renderCommentBlock(right.line, false)}
                            </Fragment>
                          );
                        })}
                  </div>
                )}
              </>
            )}
          </div>
        </div>

        {!watched && g && (
          <div className="hg-dr-ft">
            {footerForm === "commit" && (
              <form
                className="hg-dr-ft-row"
                onSubmit={(e) => {
                  e.preventDefault();
                  void doCommit();
                }}
              >
                <input
                  className="hg-dr-ft-in"
                  autoFocus
                  value={commitMsg}
                  onChange={(e) => setCommitMsg(e.target.value)}
                  placeholder="Commit message..."
                />
                <button type="submit" className="btn sm pri" disabled={!commitMsg.trim() || !!gitBusy}>
                  {gitBusy === "commit" ? "Committing..." : "Confirm commit"}
                </button>
                <button type="button" className="btn sm ghost" onClick={() => setFooterForm(null)}>
                  Cancel
                </button>
              </form>
            )}
            {footerForm === "pr" && (
              <form
                className="hg-dr-ft-row"
                onSubmit={(e) => {
                  e.preventDefault();
                  void doPr();
                }}
              >
                <input
                  className="hg-dr-ft-in"
                  autoFocus
                  value={prTitle}
                  onChange={(e) => setPrTitle(e.target.value)}
                  placeholder="Pull request title..."
                />
                <label className="xs muted" style={{ display: "inline-flex", alignItems: "center", gap: 4 }}>
                  <input type="checkbox" checked={prDraft} onChange={(e) => setPrDraft(e.target.checked)} /> Draft
                </label>
                <button type="submit" className="btn sm pri" disabled={!prTitle.trim() || !!gitBusy}>
                  {gitBusy === "pr" ? "Opening..." : "Create PR"}
                </button>
                <button type="button" className="btn sm ghost" onClick={() => setFooterForm(null)}>
                  Cancel
                </button>
              </form>
            )}
            <div className="hg-dr-ft-row">
              <span className="xs mono muted">
                {g.branch}
                {g.dirty > 0 ? ` · ${g.dirty} uncommitted` : ""}
                {g.ahead > 0 ? ` · ${g.ahead} ahead` : ""}
              </span>
              <span className="sp" />
              <button
                type="button"
                className="btn sm"
                disabled={g.dirty === 0 || !!gitBusy}
                onClick={() => {
                  setCommitMsg(detail ? commitSubject(detail) : "");
                  setFooterForm(footerForm === "commit" ? null : "commit");
                }}
              >
                Commit
              </button>
              <button
                type="button"
                className="btn sm"
                disabled={pushBlocked(g) || !!gitBusy}
                title={pushBlocked(g) ? `Push to ${g.branch} is blocked` : `Push ${g.branch}`}
                onClick={() => void doPush()}
              >
                {gitBusy === "push" ? "Pushing..." : "Push"}
              </button>
              <button
                type="button"
                className="btn sm pri"
                disabled={pushBlocked(g) || !!gitBusy}
                onClick={() => {
                  setPrTitle(detail ? commitSubject(detail) : g.branch);
                  setFooterForm(footerForm === "pr" ? null : "pr");
                }}
              >
                Open PR
              </button>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}
