import assert from "node:assert/strict";
import { remaining } from "../src/v3/views/workspace/matchPending.ts";

const user = (id, text = "continue") => ({ id, kind: "user", text, startedAt: 101 });
const pending = (id) => ({ id, text: "continue", after: 100, prior: new Set(["old"]) });
const used = new Set();
const pair = [pending("first"), pending("second")];
const previous = [{ ...user("loaded-late"), startedAt: 99 }, user("old"), user("prefix", "continue testing")];
assert.deepEqual(remaining(pair, previous, used), pair);
const next = [...previous, user("new")];
const left = remaining(pair, next, used);
assert.deepEqual(left, [pair[1]]);
assert.deepEqual(remaining(left, next.map((u) => ({ ...u })), used), left);
assert.deepEqual(remaining(left, [...next, user("another")], used), []);
