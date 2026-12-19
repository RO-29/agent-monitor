import assert from "node:assert/strict";
import { layoutRun } from "../src/v3/views/workspace/runSegments.ts";

const mk = (id, kind, extra = {}) => ({
  id,
  threadId: "t1",
  runId: "r1",
  kind,
  status: "completed",
  startedAt: 1000,
  ...extra,
});

// Scheduled run with mid-turn user messages keeps live work after the latest user message.
{
  const items = [
    mk("s1", "user", { by: "schedule", text: "Scheduled task: Watch" }),
    mk("c1", "command", { text: "Check 1", command: "check1" }),
    mk("m1", "mcp", { command: "mcp__cs__sql" }),
    mk("u1", "user", { text: "apply main on staging" }),
    mk("u2", "user", { text: "yes deploy main" }),
    mk("m2", "mcp", { command: "mcp__cs__sql" }),
    mk("u3", "user", { text: "will PR 42 fix it" }),
    mk("c2", "command", { text: "Apply staging config", command: "apply", status: "started" }),
  ];
  const r = layoutRun(items, true);
  assert.deepEqual(r.users.map((x) => x.id), ["s1"]);
  assert.equal(r.final, undefined);
  assert.equal(r.hasLaterAfterLastWork, false);
  assert.deepEqual(
    r.beforeFinal.map((s) => (s.kind === "work" ? `work:${s.items.map((i) => i.id).join(",")}` : `${s.kind}:${s.item.id}`)),
    ["work:c1,m1", "user:u1", "user:u2", "work:m2", "user:u3", "work:c2"],
  );
}

// Mid-turn user message after the last completed step flags hasLaterAfterLastWork.
{
  const items = [
    mk("u0", "user", { text: "Start" }),
    mk("c1", "command", { command: "step1" }),
    mk("u1", "user", { text: "also do step 2" }),
  ];
  const r = layoutRun(items, true);
  assert.deepEqual(r.users.map((x) => x.id), ["u0"]);
  assert.equal(r.hasLaterAfterLastWork, true);
  assert.deepEqual(
    r.beforeFinal.map((s) => (s.kind === "work" ? `work:${s.items.map((i) => i.id).join(",")}` : `${s.kind}:${s.item.id}`)),
    ["work:c1", "user:u1"],
  );
}

// Settled turn splits cleanly around final answer and keeps script children under their parent.
{
  const items = [
    mk("u0", "user", { text: "Run script" }),
    mk("r1", "other", { command: "REPL" }),
    mk("u1", "user", { text: "check status" }),
    mk("k1", "command", { command: "echo hi", parentId: "r1" }),
    mk("a1", "agent", { text: "All done." }),
    mk("b1", "command", { by: "user", command: "ls" }),
  ];
  const r = layoutRun(items, false);
  assert.equal(r.final?.id, "a1");
  assert.deepEqual(
    r.beforeFinal.map((s) => (s.kind === "work" ? `work:${s.items.map((i) => i.id).join(",")}` : `${s.kind}:${s.item.id}`)),
    ["work:r1", "user:u1"],
  );
  assert.deepEqual(
    r.afterFinal.map((s) => `${s.kind}:${s.kind === "work" ? s.items.length : s.item.id}`),
    ["bang:b1"],
  );
}

console.log("run-block-test: ok");
