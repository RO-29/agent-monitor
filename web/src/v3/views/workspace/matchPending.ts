import type { OItem } from "../../api/orch";

export type Pending = { id: string; text: string; at: number; queued: boolean; prior: Set<string>; after: number };
export const norm = (s: string) => s.replace(/\r\n/g, "\n").trim();

export function remaining(list: Pending[], items: OItem[], used: Set<string>) {
  const users = items.filter((i) => i.kind === "user" && i.id);
  return list.filter((p) => {
    const match = users.find((u) => {
      if (p.prior.has(u.id) || used.has(u.id)) return false;
      const at = typeof u.startedAt === "number" ? u.startedAt : Date.parse(u.startedAt);
      return at >= p.after && norm(u.text || "") === norm(p.text);
    });
    if (!match) return true;
    used.add(match.id);
    return false;
  });
}
