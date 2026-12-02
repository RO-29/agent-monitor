// Draft line comments on a diff, kept per thread in localStorage until they are sent to the agent.
import { useCallback, useEffect, useState } from "react";

export interface DiffComment {
  path: string;
  line: number;
  old?: boolean;
  quote: string;
  text: string;
}

export const commentKey = (path: string, line: number, old?: boolean) => `${path}\n${old ? "o" : "n"}${line}`;
const storeKey = (threadId: string) => `am-diff-comments:${threadId}`;

export function loadComments(threadId: string): DiffComment[] {
  try {
    const v = JSON.parse(localStorage.getItem(storeKey(threadId)) || "[]");
    return Array.isArray(v) ? v.filter((c) => c && typeof c.path === "string" && typeof c.line === "number" && typeof c.text === "string") : [];
  } catch {
    return [];
  }
}

export function saveComments(threadId: string, list: DiffComment[]) {
  try {
    if (list.length) localStorage.setItem(storeKey(threadId), JSON.stringify(list));
    else localStorage.removeItem(storeKey(threadId));
  } catch {
    /* storage off */
  }
}

/** One message for the agent: comments grouped by file, each as path:line, the quoted line, then the comment. */
export function composeComments(list: DiffComment[]): string {
  const byFile = new Map<string, DiffComment[]>();
  for (const c of list) byFile.set(c.path, [...(byFile.get(c.path) || []), c]);
  const parts = [`I reviewed your changes and have ${list.length} ${list.length === 1 ? "comment" : "comments"}. Please address each one.`];
  for (const [path, cs] of byFile) {
    parts.push(`## ${path}`);
    for (const c of [...cs].sort((a, b) => a.line - b.line)) {
      const quote = c.quote.split("\n").map((l) => `> ${l}`).join("\n");
      parts.push(`${path}:${c.line}${c.old ? " (removed line)" : ""}\n${quote}\n${c.text.trim()}`);
    }
  }
  return parts.join("\n\n");
}

export function useDiffComments(threadId: string) {
  const [list, setList] = useState<DiffComment[]>(() => loadComments(threadId));
  useEffect(() => setList(loadComments(threadId)), [threadId]);
  const update = useCallback(
    (fn: (cur: DiffComment[]) => DiffComment[]) =>
      setList((cur) => {
        const next = fn(cur);
        saveComments(threadId, next);
        return next;
      }),
    [threadId],
  );
  const put = (c: DiffComment) => update((cur) => [...cur.filter((x) => commentKey(x.path, x.line, x.old) !== commentKey(c.path, c.line, c.old)), c]);
  const remove = (path: string, line: number, old?: boolean) => update((cur) => cur.filter((x) => commentKey(x.path, x.line, x.old) !== commentKey(path, line, old)));
  const clear = () => update(() => []);
  return { list, put, remove, clear };
}
