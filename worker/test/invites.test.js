import assert from "node:assert/strict";
import test from "node:test";
import { admission } from "../src/rooms/invites.js";
import { FakeStorage } from "./harness.js";

const minute = 60000;

function app() {
  const db = new FakeStorage(new Map([
    ["row", { generation: "first" }], ["roomIndex:a", {}], ["roomIndex:b", {}],
  ]));
  const call = (action, now, args = {}, code = "MINT") => admission(db,
    { action, subnet: "local", roomId: "a", access: "player", code, ...args }, now, () => code);
  return { db, call };
}

test("one reservation per app, delayed reuse and independent ticket lifetime", async () => {
  const { db, call } = app();
  await call("create", 0);
  assert.equal((await call("create", 1, { roomId: "b" })).status, 503);
  assert.equal((await app().call("create", 0)).status, 200);
  const { ticket } = await (await call("join", 0)).json();
  assert.equal((await app().call("player", 1, { ticket })).status, 404);
  assert.equal((await call("join", 15 * minute)).status, 404);
  assert.equal((await call("create", 29 * minute)).status, 503);
  assert.equal((await call("create", 30 * minute, { roomId: "b" })).status, 200);
  assert.equal((await (await call("player", 119 * minute, { ticket })).json()).roomId, "a");
  assert.equal((await call("player", 120 * minute, { ticket })).status, 404);
  await call("create", 121 * minute);
  await call("join", 121 * minute);
  assert.equal([...db.data.keys()].filter(k => k.startsWith("players:")).length, 1);
});

test("close prevents stale redemption and a replacement app inherits no access", async () => {
  const { db, call } = app();
  await call("create", 0);
  const { ticket } = await (await call("join", 1)).json();
  await call("close", 2);
  assert.equal((await call("create", 3)).status, 503);
  await call("create", 4, {}, "FROG");
  assert.equal((await call("join", 5)).status, 404);
  await db.put("quarantine", { at: 6 });
  assert.equal((await call("player", 7, { ticket })).status, 404);
  await db.delete("quarantine");
  await db.put("row", { generation: "second" });
  assert.equal((await call("player", 8, { ticket })).status, 404);
  assert.equal((await call("join", 9, {}, "FROG")).status, 404);
});

test("shared networks can join together, guesses and aggregate joins are bounded", async () => {
  const { call } = app();
  await call("create", 0);
  for (let i = 0; i < 11; i++) assert.equal((await call("join", i)).status, 200);
  for (let i = 0; i < 10; i++) assert.equal((await call("join", 12, {}, "MISS")).status, 404);
  assert.equal((await call("join", 13)).status, 429);
  assert.equal((await call("join", 14, { subnet: "another" })).status, 200);
  for (let i = 0; i < 120; i++) assert.equal((await call("join", minute, { subnet: String(i) })).status, 200);
  assert.equal((await call("join", minute, { subnet: "another" })).status, 429);
  assert.equal((await call("join", 2 * minute)).status, 200);
});
