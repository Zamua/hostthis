import assert from "node:assert/strict";
import test from "node:test";
import { dumpIdentity, dumpPaste, dumpRoom, migrateIdentity, migratePaste, migrateRoom, restoreIdentity, restorePaste, restoreRoom } from "../src/cells/legacy.js";
import { migrateRoute } from "../src/cells/migrate-route.js";
import { OwnerIndex } from "../src/cells/owner-index.js";
import { loadManifest, loadVersions } from "../src/cells/records.js";
import { FakeStorage } from "./harness.js";

const snapshot = (storage) => JSON.stringify([...storage.data].sort(([a], [b]) => (a < b ? -1 : 1)));

const identityCell = () => new FakeStorage(new Map([
  ["entries", { old1: { size: 1, generation: "g1" }, old2: { size: 2 } }],
  ["entry:old2", { size: 20, generation: "g2" }],
  ["entry:new1", { size: 3, generation: "g3" }],
  ["firstSeen", 5],
]));

const pasteCell = () => new FakeStorage(new Map([
  ["row", { slug: "abc", generation: "g" }],
  ["versions", [
    { ver: 1, kind: "html", size: 4, manifest: { a: 1 } },
    { ver: 2, kind: "html", size: 5, uploadId: "u2", manifest: { b: 2 } },
  ]],
]));

const roomCell = (withState = false) => new FakeStorage(new Map([
  ["meta", { app: "x" }], ["kv", { k: "v" }], ["wire", { k: "t" }], ["bytes", 9], ["seq", 4],
  ...(withState ? [["state", { meta: { app: "x" }, kv: {}, wire: {}, bytes: 0, seq: 0, budgetVersion: 0 }]] : []),
]));

test("identity: migrate keys the entries, a keyed entry wins, nothing is deleted, restore round-trips", async () => {
  const storage = identityCell();
  const before = snapshot(storage);
  const report = await migrateIdentity(storage);
  assert.deepEqual(report.changed, { entries: { entries: 2, created: 1 } });
  assert.deepEqual(report.unconvertible, { entriesWithoutGeneration: 0 });
  assert.equal(storage.data.has("entries"), false);
  assert.deepEqual(storage.data.get("legacy-kept:entries").old2, { size: 2 });
  assert.deepEqual(await new OwnerIndex(storage).all(), {
    old1: { size: 1, generation: "g1" }, old2: { size: 20, generation: "g2" }, new1: { size: 3, generation: "g3" },
  });
  const again = snapshot(storage);
  assert.deepEqual((await migrateIdentity(storage)).changed, {});
  assert.equal(snapshot(storage), again);
  assert.deepEqual((await restoreIdentity(storage)).changed, { entries: { entries: 2 } });
  assert.equal(snapshot(storage), before);
});

test("identity: entries without a generation are counted and left as they are", async () => {
  const storage = new FakeStorage(new Map([["entries", { a: { size: 1 } }], ["entry:b", { size: 2 }]]));
  const report = await migrateIdentity(storage);
  assert.equal(report.unconvertible.entriesWithoutGeneration, 2);
  assert.deepEqual(await new OwnerIndex(storage).all(), { a: { size: 1 }, b: { size: 2 } });
});

test("paste: migrate splits the versions blob, keeps it, and restore round-trips", async () => {
  const storage = pasteCell();
  const before = snapshot(storage);
  const report = await migratePaste(storage);
  assert.deepEqual(report.changed, { versions: { versions: 2 } });
  assert.equal(report.unconvertible.versionsWithoutUploadId, 1);
  assert.equal(storage.data.has("versions"), false);
  assert.deepEqual((await loadVersions(storage)).map((v) => v.ver), [1, 2]);
  assert.deepEqual(await loadManifest(storage, 2), { b: 2 });
  assert.equal(storage.data.get("maxVer"), 2);
  const again = snapshot(storage);
  assert.deepEqual((await migratePaste(storage)).changed, {});
  assert.equal(snapshot(storage), again);
  await restorePaste(storage);
  assert.equal(snapshot(storage), before);
});

test("paste: a key the split overwrites is given back by restore", async () => {
  const storage = pasteCell();
  storage.data.set("ver:1", { ver: 1, kind: "stale" });
  storage.data.set("maxVer", 7);
  const before = snapshot(storage);
  await migratePaste(storage);
  assert.equal(storage.data.get("maxVer"), 7);
  await restorePaste(storage);
  assert.equal(snapshot(storage), before);
});

test("room: migrate builds the state document, keeps the five keys, restore round-trips", async () => {
  const storage = roomCell();
  const before = snapshot(storage);
  const report = await migrateRoom(storage);
  assert.deepEqual(report.changed, { room: { keys: 5, builtState: true } });
  assert.deepEqual(storage.data.get("state"), {
    meta: { app: "x" }, kv: { k: "v" }, wire: { k: "t" }, bytes: 9, seq: 4, budgetVersion: 0,
  });
  for (const key of ["meta", "kv", "wire", "bytes", "seq"]) {
    assert.equal(storage.data.has(key), false);
    assert.ok(storage.data.has(`legacy-kept:${key}`));
  }
  const again = snapshot(storage);
  assert.deepEqual((await migrateRoom(storage)).changed, {});
  assert.equal(snapshot(storage), again);
  await restoreRoom(storage);
  assert.equal(snapshot(storage), before);
});

test("room: stale legacy keys beside a state document are kept aside, the state untouched", async () => {
  const storage = roomCell(true);
  const state = JSON.stringify(storage.data.get("state"));
  const before = snapshot(storage);
  assert.deepEqual((await migrateRoom(storage)).changed, { room: { keys: 5, builtState: false } });
  assert.equal(JSON.stringify(storage.data.get("state")), state);
  await restoreRoom(storage);
  assert.equal(snapshot(storage), before);
});

test("room: legacy keys without meta or state are no room and stay untouched", async () => {
  const storage = new FakeStorage(new Map([["kv", { a: 1 }], ["seq", 2]]));
  const before = snapshot(storage);
  const report = await migrateRoom(storage);
  assert.deepEqual(report.changed, {});
  assert.equal(report.unconvertible.roomKeysWithoutMeta, 2);
  assert.equal(snapshot(storage), before);
});

test("an empty cell is reported and nothing is written", async () => {
  for (const run of [migrateIdentity, migratePaste, migrateRoom, restoreIdentity, restorePaste, restoreRoom]) {
    const storage = new FakeStorage();
    assert.equal((await run(storage)).empty, true);
    assert.equal(storage.data.size, 0);
    assert.equal(storage.commits, 0);
  }
});

test("a kept value already in the way is a conflict: nothing is written", async () => {
  const storage = identityCell();
  storage.data.set("legacy-kept:entries", { other: {} });
  const before = snapshot(storage);
  assert.deepEqual((await migrateIdentity(storage)).conflicts, ["entries"]);
  assert.equal(snapshot(storage), before);
});

test("the route runs the op on the cell named by id, and refuses what it cannot address", async () => {
  const calls = [];
  const ns = {
    idFromString(id) {
      if (id === "bad") throw new Error("bad id");
      return id;
    },
    get: (id) => ({ fetch: async (request) => { calls.push([id, new URL(request.url).pathname]); return Response.json({ ok: true }); } }),
  };
  const env = { IDENTITY: ns, PASTES: ns, ROOMS: ns };
  const call = (path, body, method = "POST") => migrateRoute(
    new Request(`https://x${path}`, { method, body: body === undefined ? undefined : JSON.stringify(body) }), env, new URL(`https://x${path}`));
  assert.equal((await call("/migrate/run", { class: "paste", id: "p1" })).status, 200);
  assert.equal((await call("/migrate/restore", { class: "room", id: "r1" })).status, 200);
  assert.deepEqual(calls, [["p1", "/paste/migrate"], ["r1", "/room/restore"]]);
  for (const body of [{ class: "constructor", id: "x" }, { class: "paste" }, { class: "paste", id: "" }, null]) {
    assert.equal((await call("/migrate/run", body)).status, 400, JSON.stringify(body));
  }
  assert.equal((await call("/migrate/run", { class: "paste", id: "bad" })).status, 400);
  assert.equal((await call("/migrate/other", {})).status, 404);
  assert.equal((await call("/migrate/run", undefined, "GET")).status, 404);
  assert.equal(calls.length, 2);
});

test("export reads each class's legacy values and writes nothing", async () => {
  const cells = [[dumpIdentity, identityCell(), ["entries"]], [dumpPaste, pasteCell(), ["versions"]],
    [dumpRoom, roomCell(), ["meta", "kv", "wire", "bytes", "seq"]]];
  for (const [dump, storage, keys] of cells) {
    const before = snapshot(storage);
    const out = await dump(storage);
    assert.deepEqual(Object.keys(out.values).sort(), [...keys].sort());
    assert.equal(out.empty, false);
    assert.equal(snapshot(storage), before);
    assert.equal(storage.commits, 0);
  }
  assert.deepEqual(await dumpPaste(new FakeStorage()), { empty: true, values: {} });
  assert.deepEqual((await dumpIdentity(new FakeStorage(new Map([["entry:a", {}]])))).values, {});
});
