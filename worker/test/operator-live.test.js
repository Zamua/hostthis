// The operator routes under workerd (Miniflare, from worker/localrt): object
// ids, cell images and the logs of real cells. Skipped until `npm ci --prefix
// worker/localrt` has installed the runtime; `make test` installs it.
import assert from "node:assert/strict";
import { after, before, test } from "node:test";

import { runtime, skip } from "./live.js";

const APEX = "example.test";
const APP = "abcdefgh";
const TOKEN = "live-token";
const OPERATOR = "operator-token";

let mf;

before(async () => {
  if (skip) return;
  mf = runtime({ HOSTTHIS_APEX_DOMAIN: APEX, HOSTTHIS_WORKER_TOKEN: TOKEN, HOSTTHIS_OPERATOR_TOKEN: OPERATOR });
  await mf.ready;
  const res = await mf.dispatchFetch(`http://worker.internal/paste/put?slug=${APP}`, {
    method: "POST",
    headers: { Authorization: `Bearer ${TOKEN}` },
    body: JSON.stringify({
      generation: "g1", fingerprint: "f1",
      row: { slug: APP, identity: "owner", status: "ready", kind: "markdown", size: 1, name: "", pinnedVersion: 0, createdAt: 1, updatedAt: 1 },
    }),
  });
  assert.equal(res.status, 204, await res.text());
});

after(async () => {
  await mf?.dispose();
});

async function operator(path, body) {
  const res = await mf.dispatchFetch(`http://worker.internal/operator/${path}`, {
    method: body === undefined ? "GET" : "POST",
    headers: { Authorization: `Bearer ${OPERATOR}` },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  assert.equal(res.status, 200, `${path}: ${await res.clone().text()}`);
  return res.json();
}

test("a paste and a room are read by the ids their names give", { skip }, async () => {
  const made = await mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms`, { method: "POST" });
  assert.equal(made.status, 201);
  const room = (await made.json()).id;
  const put = await mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms/${room}/greeting`, { method: "PUT", body: "hello" });
  assert.ok(put.ok, await put.text());

  const ids = await operator("ids", { pastes: [APP], rooms: [{ app: APP, room }] });
  const { cells } = await operator("slugs", { ids: ids.pastes });
  assert.deepEqual([cells[0].slug, cells[0].nameOk], [APP, true]);
  const { reports, owners } = await operator("pastes", { ids: ids.pastes });
  assert.ok(owners[reports[0].owner], JSON.stringify(reports));
  const [report] = await operator("rooms", { ids: ids.rooms });
  assert.deepEqual([report.app, report.namedCorrectly, report.keys], [APP, true, 1], JSON.stringify(report));
  const [sample] = await operator("room-samples", { ids: ids.rooms });
  assert.equal(sample.values[0].text, "hello");
  assert.deepEqual((await operator(`room-index?slug=${APP}&since=0`)).rooms.map((r) => r.room), [room]);
  assert.ok((await operator("changes?since=0")).entries.some((e) => e.slug === APP));
  assert.equal((await operator("owner-trace", { slug: APP })).identity, "owner");
  const [bad] = await operator("rooms", { ids: ["0".repeat(64)] });
  assert.ok(bad.error, "an id of no room namespace");
});
