// Tests subagentLink resolution and navigation across Web and Mac Desk WKWebView contexts.
import assert from "node:assert/strict";
import { build } from "esbuild";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";

const tmp = mkdtempSync(join(tmpdir(), "am-subagent-test-"));
try {
  const out = join(tmp, "subagentLink.mjs");
  const res = await build({
    entryPoints: [new URL("../src/v3/lib/subagentLink.ts", import.meta.url).pathname],
    bundle: true,
    format: "esm",
    platform: "node",
    outfile: out,
  });
  assert.equal(res.errors.length, 0);

  const assigned = [];
  const posted = [];
  globalThis.window = {
    location: { assign: (u) => assigned.push(u) },
    webkit: { messageHandlers: { open: { postMessage: (u) => posted.push(u) } } },
  };
  globalThis.document = {
    createElement: () => ({ style: {}, textContent: "", setAttribute() {} }),
    body: { appendChild() {}, removeChild() {} },
  };

  const mod = await import(pathToFileURL(out).href);
  const { cancelPendingSubagentNav, openSubagentLink, openWorkspacePath, resolveLocalSubagent } = mod;

  let passed = 0;
  async function run(name, fn) {
    assigned.length = 0;
    posted.length = 0;
    await fn();
    passed++;
  }

  await run("Mac Desk main window uses SPA navigate instead of WKWebView messageHandlers.open", async () => {
    const navCalls = [];
    openWorkspacePath("/w/cursor%3A167c0a61-6c7d-4f95-899b-f76882640070", (p) => navCalls.push(p));
    assert.deepEqual(navCalls, ["/w/cursor%3A167c0a61-6c7d-4f95-899b-f76882640070"]);
    assert.deepEqual(posted, []);
    assert.deepEqual(assigned, []);
  });

  await run("Mac Desk standalone popup without navigate falls back to messageHandlers.open", async () => {
    openWorkspacePath("/w/cursor%3A167c0a61-6c7d-4f95-899b-f76882640070");
    assert.deepEqual(posted, ["/w/cursor%3A167c0a61-6c7d-4f95-899b-f76882640070"]);
    assert.deepEqual(assigned, []);
  });

  await run("plain browser without webkit uses window.location.assign when navigate omitted", async () => {
    const savedWebkit = globalThis.window.webkit;
    globalThis.window.webkit = undefined;
    try {
      openWorkspacePath("/w/cursor%3Aabc");
      assert.deepEqual(assigned, ["/w/cursor%3Aabc"]);
    } finally {
      globalThis.window.webkit = savedWebkit;
    }
  });

  await run("local resolution prefers matching child, preferredAgent, and peer wrapping", async () => {
    const uuid = "167c0a61-6c7d-4f95-899b-f76882640070";
    const sessions = new Map([
      [`claude:${uuid}`, { id: `claude:${uuid}` }],
      [`cursor:${uuid}`, { id: `cursor:${uuid}` }],
    ]);
    assert.deepEqual(resolveLocalSubagent(uuid, { sessions, preferredAgent: "cursor" }), { path: `/w/${encodeURIComponent(`cursor:${uuid}`)}` });
    assert.deepEqual(resolveLocalSubagent(uuid, { sessions, preferredAgent: "claude" }), { path: `/w/${encodeURIComponent(`claude:${uuid}`)}` });
    assert.deepEqual(resolveLocalSubagent(`cursor:${uuid}`, { sessions, preferredAgent: "claude" }), { path: `/w/${encodeURIComponent(`cursor:${uuid}`)}` });

    const kids = [{ sessionId: `cursor:${uuid}`, agentId: "a1", agent: "cursor" }];
    assert.deepEqual(resolveLocalSubagent(uuid, { kids }), { path: `/w/${encodeURIComponent(`cursor:${uuid}`)}` });

    const peerThreads = [{ machine: "rohit-mac", id: `cursor:${uuid}`, sessions: [`cursor:${uuid}`], title: "Sub" }];
    assert.deepEqual(resolveLocalSubagent(uuid, { peer: "rohit-mac", peerThreads }), { path: `/w/${encodeURIComponent(`@rohit-mac:cursor:${uuid}`)}` });
  });

  await run("Claude child opens inline modal before workspace navigation", async () => {
    const opened = [];
    const navCalls = [];
    const child = { agentId: "afork001", agent: "claude", description: "Fork worker" };
    await openSubagentLink("agent-afork001", {
      kids: [child],
      navigate: (p) => navCalls.push(p),
      onClaudeChild: (c) => { opened.push(c.agentId); return true; },
    });
    assert.deepEqual(opened, ["afork001"]);
    assert.deepEqual(navCalls, []);
    assert.deepEqual(posted, []);
  });

  await run("backend /resolve fallback opens canonical tab and passes prefer + peer machine", async () => {
    const uuid = "3ee13698-a4c5-42bb-b4b1-4accd7bf5057";
    const navCalls = [];
    const resolveCalls = [];
    await openSubagentLink(uuid, {
      preferredAgent: "cursor",
      peer: "rohit-mac",
      navigate: (p) => navCalls.push(p),
      resolveSession: async (id, prefer, machine) => {
        resolveCalls.push({ id, prefer, machine });
        return { resolved: true, id: `cursor:${uuid}`, agent: "cursor" };
      },
    });
    assert.deepEqual(resolveCalls, [{ id: uuid, prefer: "cursor", machine: "rohit-mac" }]);
    assert.deepEqual(navCalls, [`/w/${encodeURIComponent(`@rohit-mac:cursor:${uuid}`)}`]);
    assert.deepEqual(posted, []);
  });

  await run("stale async resolve is ignored when a newer click completes first", async () => {
    const navCalls = [];
    let releaseFirst;
    const firstDone = new Promise((r) => { releaseFirst = r; });
    const p1 = openSubagentLink("11111111-1111-1111-1111-111111111111", {
      navigate: (p) => navCalls.push(p),
      resolveSession: async () => {
        await firstDone;
        return { resolved: true, id: "cursor:11111111-1111-1111-1111-111111111111", agent: "cursor" };
      },
    });
    const p2 = openSubagentLink("22222222-2222-2222-2222-222222222222", {
      navigate: (p) => navCalls.push(p),
      resolveSession: async () => ({ resolved: true, id: "cursor:22222222-2222-2222-2222-222222222222", agent: "cursor" }),
    });
    await p2;
    releaseFirst();
    await p1;
    assert.deepEqual(navCalls, ["/w/cursor%3A22222222-2222-2222-2222-222222222222"]);
  });

  await run("manual navigation cancels an in-flight async resolve", async () => {
    const navCalls = [];
    let release;
    const done = new Promise((r) => { release = r; });
    const p = openSubagentLink("33333333-3333-3333-3333-333333333333", {
      navigate: (p) => navCalls.push(p),
      resolveSession: async () => {
        await done;
        return { resolved: true, id: "cursor:33333333-3333-3333-3333-333333333333", agent: "cursor" };
      },
    });
    cancelPendingSubagentNav();
    release();
    await p;
    assert.deepEqual(navCalls, []);
  });

  await run("404 resolve triggers onNotFound without navigating", async () => {
    const navCalls = [];
    let notFound = 0;
    await openSubagentLink("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", {
      navigate: (p) => navCalls.push(p),
      resolveSession: async () => { throw new Error("404"); },
      onNotFound: () => { notFound++; },
    });
    assert.equal(notFound, 1);
    assert.deepEqual(navCalls, []);
    assert.deepEqual(posted, []);
  });

  console.log(`all ${passed} subagent link cases passed`);
} finally {
  rmSync(tmp, { recursive: true, force: true });
}
