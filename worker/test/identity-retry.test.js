import assert from "node:assert/strict";
import test from "node:test";

import { Identity } from "../src/cells/identity.js";
import { INTENT_PREFIX } from "../src/cells/records.js";
import { FakeStorage, state } from "./harness.js";

test("an intent the alarm cannot resolve is retried with a growing delay, reset once none is left", async () => {
  const storage = new FakeStorage();
  const cell = new Identity(state(storage), {});
  // A kind this cell does not resolve stays in place, so every pass retries.
  await storage.put(INTENT_PREFIX + "x1", { kind: "other" });
  const delays = [];
  for (let i = 0; i < 4; i++) {
    const before = Date.now();
    await cell.alarm();
    delays.push(storage.alarm - before);
  }
  assert.ok(delays[0] >= 1000 && delays[0] < 1500, `first ${delays[0]}`);
  for (let i = 1; i < delays.length; i++) {
    assert.ok(delays[i] >= 2 * delays[i - 1] - 50, `delays ${delays}`);
  }
  await storage.delete(INTENT_PREFIX + "x1");
  await cell.alarm();
  assert.equal(storage.alarm, null);
  assert.equal(await storage.get("intent-retry-attempts"), undefined);
});
