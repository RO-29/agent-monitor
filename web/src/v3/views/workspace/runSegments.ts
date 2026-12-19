// Chronological segmentation of a single run's body around mid-turn user messages and ! commands.
import type { OItem } from "../../api/orch";

export type RunSeg =
  | { kind: "work"; items: OItem[] }
  | { kind: "user"; item: OItem }
  | { kind: "bang"; item: OItem };

export interface RunLayout {
  lead: OItem[];
  users: OItem[];
  work: OItem[];
  final?: OItem;
  beforeFinal: RunSeg[];
  afterFinal: RunSeg[];
  hasLaterAfterLastWork: boolean;
}

/** Splits a run into opening prompts, chronological work/user/bang segments, and the final answer. */
export function layoutRun(items: OItem[], running: boolean): RunLayout {
  const allUsers = items.filter((i) => i.kind === "user" && (i.text || i.attachments?.length));
  const firstWork = items.findIndex((i) => i.kind !== "user" && i.by !== "user");
  const firstPrompt = allUsers.find((i) => i.by !== "schedule" && (firstWork < 0 || items.indexOf(i) < firstWork));
  const users = allUsers.filter((i) => i.by === "schedule" || i === firstPrompt);
  const userSet = new Set(users);

  let firstUser = items.findIndex((i) => i.kind === "user");
  if (firstUser < 0) firstUser = items.findIndex((i) => i.by !== "user");
  if (firstUser < 0) firstUser = items.length;
  const lead = items.filter((i, k) => i.by === "user" && k < firstUser);
  const leadSet = new Set(lead);

  const rest = items.filter((i) => i.kind !== "user" && i.by !== "user");
  const lastAgentIdx = running ? -1 : rest.map((i) => i.kind).lastIndexOf("agent");
  const work = lastAgentIdx >= 0 ? rest.filter((_, i) => i !== lastAgentIdx) : rest;
  const final = lastAgentIdx >= 0 ? rest[lastAgentIdx] : undefined;
  const finalAt = final ? items.indexOf(final) : -1;

  // Keep Code Mode script children attached to their parent instead of starting new work segments.
  const workIds = new Set(work.map((i) => i.id));
  const buildSegs = (slice: OItem[]): RunSeg[] => {
    const segs: RunSeg[] = [];
    for (const it of slice) {
      if (leadSet.has(it) || userSet.has(it) || it === final) continue;
      if (it.kind === "user") {
        if (it.text || it.attachments?.length) segs.push({ kind: "user", item: it });
        continue;
      }
      if (it.by === "user") {
        segs.push({ kind: "bang", item: it });
        continue;
      }
      if (it.parentId && workIds.has(it.parentId)) continue;
      const prev = segs[segs.length - 1];
      if (prev && prev.kind === "work") prev.items.push(it);
      else segs.push({ kind: "work", items: [it] });
    }
    return segs;
  };

  const beforeFinal = buildSegs(finalAt >= 0 ? items.slice(0, finalAt) : items);
  const afterFinal = finalAt >= 0 ? buildSegs(items.slice(finalAt + 1)) : [];

  const lastWorkIdx = beforeFinal.map((s) => s.kind).lastIndexOf("work");
  const hasLaterAfterLastWork =
    lastWorkIdx >= 0 && beforeFinal.slice(lastWorkIdx + 1).some((s) => s.kind === "user");

  return { lead, users, work, final, beforeFinal, afterFinal, hasLaterAfterLastWork };
}
