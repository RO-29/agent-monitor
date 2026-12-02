// Pure step builder for the session replay view.
import type { DetailMsg, DetailTool, SessionDetail } from "../../api/types";

export type Step =
  | { kind: "msg"; ts: number; i: number; msg: DetailMsg }
  | { kind: "tool"; ts: number; i: number; tool: DetailTool };

export interface ReplayStats {
  steps: number;
  durationMs: number;
  toolCounts: [string, number][];
  files: string[];
}

const ms = (t: number) => (t > 0 && t < 1e11 ? t * 1000 : t);

export function buildSteps(d: Pick<SessionDetail, "messages" | "toolCalls"> | null | undefined): Step[] {
  if (!d) return [];
  const all: ({ kind: "msg"; ts: number; msg: DetailMsg } | { kind: "tool"; ts: number; tool: DetailTool })[] = [
    ...(d.messages || []).map((msg) => ({ kind: "msg" as const, ts: ms(msg.ts), msg })),
    ...(d.toolCalls || []).map((tool) => ({ kind: "tool" as const, ts: ms(tool.ts), tool })),
  ];
  // Steps with no text and no tool are dropped. Stable sort keeps messages ahead of tools that share a timestamp.
  // A message that only names its tool calls ("→ Bash") repeats the tool steps that follow it.
  const toolOnly = (t: string) => t.split("\n").every((l) => !l.trim() || /^\s*→ /.test(l));
  const keep = all.filter((s) => (s.kind === "tool" ? !!s.tool.name : !!s.msg.text?.trim() && !toolOnly(s.msg.text)));
  return keep.map((s, n) => ({ s, n })).sort((a, b) => a.s.ts - b.s.ts || a.n - b.n).map(({ s }, i) => ({ ...s, i }) as Step);
}

export function replayStats(steps: Step[], files: string[] = []): ReplayStats {
  const counts = new Map<string, number>();
  for (const s of steps) if (s.kind === "tool") counts.set(s.tool.name, (counts.get(s.tool.name) || 0) + 1);
  const tss = steps.map((s) => s.ts).filter((t) => t > 0);
  return {
    steps: steps.length,
    durationMs: tss.length ? Math.max(...tss) - Math.min(...tss) : 0,
    toolCounts: [...counts].sort((a, b) => b[1] - a[1]),
    files,
  };
}

export const plural = (n: number, one: string, many = one + "s") => `${n} ${n === 1 ? one : many}`;

const MAIN_KEYS = ["command", "file_path", "filePath", "path", "pattern", "url"];

/** Main argument of a tool call, decoded from the args JSON. */
export function toolMain(args: string): string {
  const raw = (args || "").trim();
  try {
    const o = JSON.parse(raw);
    if (o && typeof o === "object") {
      const k = MAIN_KEYS.find((x) => typeof (o as Record<string, unknown>)[x] === "string" && (o as Record<string, string>)[x]);
      if (k) return (o as Record<string, string>)[k];
    }
    if (typeof o === "string") return o;
  } catch {
    /* not JSON */
  }
  return raw;
}

export const stepLabel = (s: Step): string => (s.kind === "tool" ? s.tool.name : s.msg.role);

export const stepPreview = (s: Step): string => {
  const t = s.kind === "tool" ? toolMain(s.tool.args) : s.msg.text;
  return (t || "").replace(/\s+/g, " ").trim().slice(0, 90);
};

/** One-line title: "Bash: <command>" for a tool, the role for a message. */
export const stepTitle = (s: Step): string => (s.kind === "tool" ? `${s.tool.name}: ${stepPreview(s)}`.replace(/: $/, "") : s.msg.role);
