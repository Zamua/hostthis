import assert from "node:assert/strict";
import test from "node:test";

import { Feed } from "../src/cells/feed.js";
import { Identity } from "../src/cells/identity.js";
import { Paste } from "../src/cells/paste.js";
import { Room } from "../src/cells/room.js";
import { Subnet } from "../src/cells/subnet.js";
import worker from "../src/index.js";
import { OPERATOR_ROUTES } from "../src/operator/routes.js";
import { FakeStorage, ROOM_ID, state } from "./harness.js";

const TOKEN = "operator-token";
const APP = "abcd2345";
const KEY = "key:SHA256:owner";
const CIDR = "192.0.2.0/24";
const b64 = (s) => Buffer.from(s).toString("base64");

// A namespace of real cells over fake storage, addressable by name or by id.
function namespace(Class) {
  const cells = new Map();
  const id = (name) => ({ name, toString: () => `id-${name}` });
  const cell = (name) => {
    if (!cells.has(name)) {
      const storage = new FakeStorage();
      cells.set(name, { storage, object: new Class(state(storage), {}) });
    }
    return cells.get(name);
  };
  return {
    cell,
    idFromName: id,
    idFromString: (hex) => {
      if (!hex.startsWith("id-")) throw new Error("invalid id");
      return id(hex.slice(3));
    },
    get: (target) => ({ fetch: (input, init) => cell(target.name).object.fetch(new Request(input, init)) }),
  };
}

async function world() {
  const env = {
    HOSTTHIS_WORKER_TOKEN: "full-token", HOSTTHIS_ADMIN_TOKEN: "admin-token", HOSTTHIS_READ_TOKEN: "read-token",
    HOSTTHIS_WATCHER_TOKEN: "watcher-token", HOSTTHIS_OPERATOR_TOKEN: TOKEN,
    PASTES: namespace(Paste), ROOMS: namespace(Room), IDENTITY: namespace(Identity),
    SUBNETS: namespace(Subnet), FEED: namespace(Feed),
  };
  await env.ROOMS.cell(`${APP}|${ROOM_ID}`).storage.put({
    state: { meta: { appSlug: APP, id: ROOM_ID }, kv: { "push:2026-09-06": b64("claim now"), other: b64("hello") }, bytes: 14, seq: 2 },
    push: {
      subscriptions: [{ endpoint: "https://push.example/secret-device", keys: { p256dh: "secret-key", auth: "secret-auth" } }],
      schedule: { tz: "UTC", items: [{ id: "morning", at: "08:00", days: [1], title: "Win a prize", bodyKey: "push:{date}", url: `/?room=${ROOM_ID}`, due: 5 }] },
      scheduledAt: 7,
    },
  });
  await env.PASTES.cell(APP).storage.put("row", { slug: APP, identity: KEY, kind: "site", status: "live", manifest: { Files: { "index.html": { ContentType: "text/html", Size: 9 } } } });
  await env.IDENTITY.cell(KEY).storage.put({ entries: { [APP]: { kind: "site" } }, subnets: { [CIDR]: 5 }, firstSeen: 1 });
  await env.SUBNETS.cell(CIDR).storage.put("rows", { [KEY]: 3, "key:SHA256:other": 4 });
  return env;
}

async function call(env, path, { body, token = TOKEN, method = body === undefined ? "GET" : "POST" } = {}) {
  const res = await worker.fetch(new Request(`http://worker.internal${path}`, {
    method,
    headers: { Authorization: `Bearer ${token}` },
    body: body === undefined ? undefined : JSON.stringify(body),
  }), env);
  const text = await res.text();
  return { status: res.status, body: text.startsWith("{") || text.startsWith("[") ? JSON.parse(text) : text };
}

const roomIds = { ids: [`id-${APP}|${ROOM_ID}`] };

test("only the operator token opens the operator routes", async () => {
  const env = await world();
  for (const path of Object.keys(OPERATOR_ROUTES)) {
    for (const token of ["full-token", "admin-token", "read-token", "watcher-token", ""]) {
      assert.equal((await call(env, path, { body: {}, token })).status, 401, `${path} ${token}`);
    }
  }
  assert.equal((await call(env, "/operator/changes", { token: TOKEN })).status, 200);
  const unset = { ...env, HOSTTHIS_OPERATOR_TOKEN: undefined, HOSTTHIS_WORKER_TOKEN: undefined };
  // Unset, the routes are closed even where the rest of the router is open.
  assert.equal((await call(unset, "/operator/changes")).status, 401);
});

test("the operator token opens nothing else", async () => {
  const env = await world();
  for (const path of ["/paste/get?slug=abcd2345", "/abuse/list", "/denylist/list", "/watcher/refused-bans", "/room/meta?room=x"]) {
    assert.equal((await call(env, path)).status, 401, path);
  }
});

test("the operator token cannot forward a request", async () => {
  const env = { ...(await world()), HOSTTHIS_APEX_DOMAIN: "example.test" };
  const res = await worker.fetch(new Request("http://worker.internal/", {
    headers: { Authorization: `Bearer ${TOKEN}`, "X-Hostthis-Forwarded-Host": `${APP}.example.test` },
  }), env);
  assert.equal(res.status, 401);
});

test("room reads never carry a device endpoint, its keys or a room id", async () => {
  const env = await world();
  for (const path of ["/operator/room-samples", "/operator/room-push"]) {
    const { status, body } = await call(env, path, { body: roomIds });
    assert.equal(status, 200, path);
    assert.doesNotMatch(JSON.stringify(body[0].push ?? body[0].values), new RegExp(`secret|push\\.example|${ROOM_ID}`), path);
  }
});

test("samples carry each schedule item and mark the values it names", async () => {
  const { body: [sample] } = await call(await world(), "/operator/room-samples", { body: roomIds });
  const item = JSON.parse(sample.values.find((v) => v.key === "push/schedule/morning").text);
  assert.equal(item.notification.title, "Win a prize");
  assert.equal(item.devices, 1);
  const index = Object.fromEntries(sample.values.map((v) => [v.key, v.index]));
  assert.equal(index["push:2026-09-06"], true);
  assert.equal(index.other, false);
});

test("a room report says its name is right and whether it is scheduled", async () => {
  const { body: [report] } = await call(await world(), "/operator/rooms", { body: roomIds });
  assert.deepEqual([report.app, report.namedCorrectly, report.keys, report.scheduledAt, report.pushItems], [APP, true, 2, 7, 1]);
});

test("paste and slug reports name no owner key", async () => {
  const env = await world();
  const { body } = await call(env, "/operator/pastes", { body: { ids: [`id-${APP}`] } });
  assert.equal(body.reports[0].slug, APP);
  assert.deepEqual(body.reports[0]._files, ["index.html"]);
  assert.ok(body.owners[body.reports[0].owner]);
  assert.doesNotMatch(JSON.stringify(body), /SHA256:owner/);
  const slugs = await call(env, "/operator/slugs", { body: { ids: [`id-${APP}`, "garbage"] } });
  assert.deepEqual([slugs.body.cells[0].slug, slugs.body.cells[0].nameOk], [APP, true]);
  assert.match(slugs.body.cells[1].error, /invalid id/);
});

test("an owner trace follows the key to its subnets", async () => {
  const { body } = await call(await world(), "/operator/owner-trace", { body: { slug: APP } });
  assert.equal(body.identity, KEY);
  assert.deepEqual(body.slugs.map((s) => s.slug), [APP]);
  assert.deepEqual(body.subnets, [{ cidr: CIDR, notedAt: 5, keyFirstSeen: 3, otherKeys: 1 }]);
});

test("a room index entry can be added, listed and dropped", async () => {
  const env = await world();
  const index = async () => (await call(env, `/operator/room-index?slug=${APP}`)).body.rooms.map((r) => r.room);
  assert.equal((await call(env, "/operator/room-index/add", { body: { slug: APP, rooms: [{ room: ROOM_ID, createdAt: 1 }] } })).status, 200);
  assert.deepEqual(await index(), [ROOM_ID]);
  assert.equal((await call(env, "/operator/room-index/drop", { body: { slug: APP, rooms: [ROOM_ID] } })).status, 200);
  assert.deepEqual(await index(), []);
});

test("a batch over its cap is refused, room samples at ten", async () => {
  const env = await world();
  const ids = (n) => ({ ids: Array.from({ length: n }, () => "garbage") });
  assert.equal((await call(env, "/operator/room-samples", { body: ids(10) })).status, 200);
  assert.equal((await call(env, "/operator/room-samples", { body: ids(11) })).status, 400);
  assert.equal((await call(env, "/operator/rooms", { body: ids(46) })).status, 400);
});

test("calls that write or read content are logged without naming anything", async (t) => {
  const env = await world();
  const log = t.mock.method(console, "log", () => {});
  await call(env, "/operator/rooms", { body: roomIds });
  await call(env, "/operator/room-samples", { body: roomIds });
  await call(env, "/operator/owner-trace", { body: { slug: APP } });
  const lines = log.mock.calls.map((c) => String(c.arguments[0])).filter((l) => l.includes('"operator"'));
  assert.deepEqual(lines.map((l) => [JSON.parse(l).route, JSON.parse(l).count]), [["/operator/room-samples", 1], ["/operator/owner-trace", 1]]);
  assert.doesNotMatch(lines.join(), new RegExp(`${APP}|${ROOM_ID}|SHA256`));
});
