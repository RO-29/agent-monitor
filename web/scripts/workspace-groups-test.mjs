import assert from "node:assert/strict";
import { projectName } from "../src/lib/format.ts";
import { buildWorkspaceView, NO_REPO, sliceWorkspaceRows } from "../src/v3/views/workspace/workspaceGroups.ts";

const mk = (id, overrides = {}) => ({
  id,
  mode: "watched",
  group: "ready",
  threadStatus: "ready",
  title: `Thread ${id}`,
  agent: "claude",
  repo: "app",
  cwd: "/Users/dev/app",
  branch: "main",
  status: "Ready",
  at: 1000,
  ...overrides,
});

const treeFrom = (rows) => {
  const top = new Map([
    ["need", []],
    ["working", []],
    ["ready", []],
    ["settled", []],
  ]);
  for (const r of rows) top.get(r.group).push(r);
  return { top, kids: new Map() };
};

// projectName handles empty, root, home, and normal folders.
assert.equal(projectName(""), "");
assert.equal(projectName("/"), "");
assert.equal(projectName("/Users/dev"), "home");
assert.equal(projectName("~"), "home");
assert.equal(projectName("/Users/dev/work/app/"), "app");

// Pinned threads move into Pinned without duplicating inside Workspaces; empty/root cwd becomes No Repo.
{
  const rows = [
    mk("p1", { pinned: true, repo: "alpha", cwd: "/Users/dev/alpha", at: 2000 }),
    mk("a1", { repo: "alpha", cwd: "/Users/dev/alpha", at: 1500 }),
    mk("nr1", { repo: "", cwd: "/", at: 1200 }),
    mk("nr2", { repo: "", cwd: "", at: 1300 }),
    mk("nr3", { repo: "T", cwd: "/private/var/folders/jg/abc/T", at: 1100 }),
    mk("w1", { group: "working", threadStatus: "working", repo: "beta", cwd: "/Users/dev/beta", at: 1000 }),
    mk("n1", { group: "need", threadStatus: "needs_action", repo: "gamma", cwd: "/Users/dev/gamma", at: 500 }),
  ];
  const view = buildWorkspaceView(treeFrom(rows));
  assert.deepEqual(view.pinned.map((r) => r.id), ["p1"]);
  assert.deepEqual(view.workspaces.map((w) => w.name), ["gamma", "beta", "alpha", NO_REPO]);
  assert.equal(view.workspaces[0].dot, "need");
  assert.equal(view.workspaces[1].dot, "run");
  assert.deepEqual(view.workspaces[2].rows.map((r) => r.id), ["a1"]);
  assert.equal(view.workspaces[3].noRepo, true);
  assert.deepEqual(view.workspaces[3].rows.map((r) => r.id), ["nr2", "nr1", "nr3"]);
}

// Two distinct paths with the same folder name stay separate and show parent disambiguators.
{
  const rows = [
    mk("r1", { repo: "review", cwd: "/Users/dev/proj-a/review", at: 2000 }),
    mk("r2", { repo: "review", cwd: "/Users/dev/proj-b/review", at: 1000 }),
  ];
  const view = buildWorkspaceView(treeFrom(rows));
  assert.equal(view.workspaces.length, 2);
  assert.equal(view.workspaces[0].name, "review");
  assert.equal(view.workspaces[0].sub, "proj-a");
  assert.equal(view.workspaces[1].name, "review");
  assert.equal(view.workspaces[1].sub, "proj-b");
}

// Peer rows and driven worktree rows both attach to an unambiguous matching local workspace.
{
  const rows = [
    mk("l1", { repo: "agent-monitor", cwd: "/Users/dev/agent-monitor", at: 1000 }),
    mk("wt1", { mode: "driven", repo: "agent-monitor", cwd: "/Users/dev/agent-monitor-wt/fix", at: 2000 }),
    mk("rm1", { repo: "agent-monitor", cwd: undefined, peer: { id: "rm1", machine: "build-mac" }, machine: "build-mac", at: 3000 }),
  ];
  const view = buildWorkspaceView(treeFrom(rows));
  assert.equal(view.workspaces.length, 1);
  assert.equal(view.workspaces[0].name, "agent-monitor");
  assert.equal(view.workspaces[0].cwd, "/Users/dev/agent-monitor");
  assert.equal(view.workspaces[0].peer, false);
  assert.deepEqual(view.workspaces[0].rows.map((r) => r.id), ["rm1", "wt1", "l1"]);
}

// Per-folder slicing keeps all urgent rows plus the selected row visible behind More.
{
  const rows = Array.from({ length: 10 }, (_, i) => mk(`t${i}`, { at: 1000 - i }));
  const cut = sliceWorkspaceRows(rows, "t8", false, false, 6);
  assert.equal(cut.shown.length, 7);
  assert.equal(cut.hidden, 3);
  assert.equal(cut.shown.some((r) => r.id === "t8"), true);

  const expanded = sliceWorkspaceRows(rows, "t8", true, false, 6);
  assert.equal(expanded.shown.length, 10);
  assert.equal(expanded.hidden, 0);

  // Never hide urgent rows even when more than limit.
  const urgent = Array.from({ length: 9 }, (_, i) => mk(`u${i}`, { group: i < 7 ? "working" : "settled", threadStatus: i < 7 ? "working" : "done", at: 1000 - i }));
  const cutUrgent = sliceWorkspaceRows(urgent, undefined, false, false, 6);
  assert.equal(cutUrgent.shown.length, 7);
  assert.equal(cutUrgent.hidden, 2);
}

console.log("workspace-groups-test: ok");
