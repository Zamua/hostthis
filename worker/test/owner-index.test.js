import assert from "node:assert/strict";
import test from "node:test";
import { ENTRY_PREFIX, LEGACY_ENTRIES, OwnerIndex } from "../src/cells/owner-index.js";
import { FakeStorage } from "./harness.js";

const legacyCell = () => new FakeStorage(new Map([[LEGACY_ENTRIES, { old1: { size: 1 }, old2: { size: 2 } }]]));

test("Owner index reads the single value and keyed entries, a keyed entry winning", async () => {
  const storage = legacyCell();
  storage.data.set(ENTRY_PREFIX + "old2", { size: 20 });
  storage.data.set(ENTRY_PREFIX + "new1", { size: 3 });
  const index = new OwnerIndex(storage);
  assert.deepEqual(await index.all(), { old1: { size: 1 }, old2: { size: 20 }, new1: { size: 3 } });
  assert.deepEqual(await index.get("old2"), { size: 20 });
  assert.deepEqual(await index.get("old1"), { size: 1 });
  assert.equal(await index.get("none"), undefined);
});

test("With keyed writes off a new entry joins the single value and a keyed one stays keyed", async () => {
  const storage = legacyCell();
  storage.data.set(ENTRY_PREFIX + "new1", { size: 3 });
  const index = new OwnerIndex(storage, { keyed: false });
  await index.put("fresh", { size: 4 });
  await index.put("new1", { size: 5 });
  assert.deepEqual(storage.data.get(LEGACY_ENTRIES), { old1: { size: 1 }, old2: { size: 2 }, fresh: { size: 4 } });
  assert.deepEqual(storage.data.get(ENTRY_PREFIX + "new1"), { size: 5 });
});

test("With keyed writes on a write moves its entry out of the single value, which goes when empty", async () => {
  const storage = legacyCell();
  const index = new OwnerIndex(storage, { keyed: true });
  await index.put("old1", { size: 10 });
  assert.deepEqual(storage.data.get(LEGACY_ENTRIES), { old2: { size: 2 } });
  assert.deepEqual(storage.data.get(ENTRY_PREFIX + "old1"), { size: 10 });
  await index.put("old2", { size: 11 });
  assert.equal(storage.data.has(LEGACY_ENTRIES), false);
  assert.deepEqual(await index.all(), { old1: { size: 10 }, old2: { size: 11 } });
});

test("Turning keyed writes off after they ran loses no entry", async () => {
  const storage = legacyCell();
  await new OwnerIndex(storage, { keyed: true }).put("k1", { size: 7 });
  const off = new OwnerIndex(storage, { keyed: false });
  await off.put("k1", { size: 8 });
  await off.put("l1", { size: 9 });
  assert.deepEqual(await off.all(), { old1: { size: 1 }, old2: { size: 2 }, k1: { size: 8 }, l1: { size: 9 } });
});

test("Owner index delete removes an entry from either place", async () => {
  const storage = legacyCell();
  storage.data.set(ENTRY_PREFIX + "new1", { size: 3 });
  const index = new OwnerIndex(storage);
  await index.delete("new1");
  await index.delete("old1");
  await index.delete("absent");
  assert.deepEqual(await index.all(), { old2: { size: 2 } });
});
