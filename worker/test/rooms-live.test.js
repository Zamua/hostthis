// The public room WebSocket under workerd (Miniflare, from worker/localrt),
// where the hibernation API is real. Skipped until `npm ci --prefix
// worker/localrt` has installed the runtime; `make test` installs it.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { after, before, test } from "node:test";

import { bytesBase64, roomWireValue } from "../src/rooms/wire.js";
import { runtime, skip } from "./live.js";

const APEX = "example.test";
const APP = "abcdefgh";
const TOKEN = "live-token";
const STALE_MS = 1500;

let mf;
// The same bundle with no apex: off mode, where hostthisd's proxy fronts the room.
let mfOff;

before(async () => {
  if (skip) return;
  mf = runtime({ HOSTTHIS_APEX_DOMAIN: APEX, HOSTTHIS_WORKER_TOKEN: TOKEN, ROOM_PING_STALE_MS: String(STALE_MS) });
  mfOff = runtime({ HOSTTHIS_WORKER_TOKEN: TOKEN, ROOM_PING_STALE_MS: String(STALE_MS) });
  await Promise.all([mf.ready, mfOff.ready]);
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
  await mfOff?.dispose();
});

async function newRoom() {
  const res = await mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms`, { method: "POST" });
  assert.equal(res.status, 201);
  return (await res.json()).id;
}

const delay = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// An accepted client socket with its frames queued and its close recorded.
async function connect(id, headers = {}) {
  return accepted(await mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms/${id}/ws`, {
    headers: { Upgrade: "websocket", ...headers },
  }));
}

// hostthisd's join, on the off-mode runtime.
async function connectOff(id) {
  return accepted(await mfOff.dispatchFetch(`http://worker.internal/room/join?room=${encodeURIComponent(`${APP}|${id}`)}`, {
    headers: { Upgrade: "websocket", Authorization: `Bearer ${TOKEN}` },
  }));
}

async function accepted(res) {
  if (res.status !== 101) {
    return { res };
  }
  const ws = res.webSocket;
  const frames = [];
  let wake = null;
  const client = { res, ws, frames, closed: null };
  ws.addEventListener("message", (event) => {
    frames.push(event.data);
    wake?.();
  });
  ws.addEventListener("close", (event) => {
    client.closed = { code: event.code, reason: event.reason };
    wake?.();
  });
  ws.accept();
  client.next = async (ms = 2000) => {
    const deadline = Date.now() + ms;
    while (!frames.length && !client.closed && Date.now() < deadline) {
      await Promise.race([new Promise((resolve) => { wake = resolve; }), delay(deadline - Date.now())]);
    }
    return frames.shift();
  };
  client.closedWithin = async (ms = 2000) => {
    const deadline = Date.now() + ms;
    while (!client.closed && Date.now() < deadline) await delay(20);
    return client.closed;
  };
  client.snapshot = await client.next();
  assert.equal(JSON.parse(client.snapshot).type, "snapshot");
  return client;
}

// The shared room value vectors, but those nested 10000 deep, plus two keys
// whose UTF-8 order differs from their UTF-16 order.
const VALUES = [
  ...JSON.parse(readFileSync(new URL("../../testdata/room-wire-vectors.json", import.meta.url), "utf8")).vectors
    .filter((v) => !v.nest)
    .map((v) => [v.name, v.hex !== undefined ? new Uint8Array(Buffer.from(v.hex, "hex")) : new TextEncoder().encode(v.in)]),
  ["\u{1f600}", new TextEncoder().encode("1")],
  ["�", new TextEncoder().encode("2")],
];

// The keys as Go sorts a map's: by their UTF-8 bytes.
const goOrder = (entries) => [...entries].sort(([a], [b]) => Buffer.compare(Buffer.from(a), Buffer.from(b)));

const room = (wire) => `{${goOrder(Object.entries(wire)).map(([key, text]) => `${JSON.stringify(key)}:${text}`).join(",")}}`;

test("a join answers 101 from the cell, no-store, snapshot first", { skip }, async () => {
  const id = await newRoom();
  await mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms/${id}/k`, { method: "PUT", body: '{"a":1}' });
  const res = await mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms/${id}/ws`, {
    headers: { Upgrade: "websocket", Origin: `https://${APP}.${APEX}` },
  });
  assert.equal(res.status, 101);
  assert.equal(res.headers.get("Cache-Control"), "no-store");
  res.webSocket.accept();
  const first = await new Promise((resolve) => res.webSocket.addEventListener("message", (e) => resolve(e.data)));
  assert.deepEqual(JSON.parse(first), { type: "snapshot", seq: 1, state: { k: { a: 1 } } });
  res.webSocket.close(1000);
});

// The cell answers a client's close frame, so the handshake ends at once
// rather than at the client's own close timeout.
test("the cell answers a client's close frame", { skip }, async () => {
  const client = await connect(await newRoom());
  client.ws.close(1000, "done");
  assert.ok(await client.closedWithin(2000), "no close frame came back within 2 s");
});

async function putValue(id, key, body) {
  const res = await mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms/${id}/${key}`, { method: "PUT", body });
  assert.equal(res.status, 204, await res.text());
}

// Every connected client receives every durable mutation, in commit order and
// with a dense seq: the cell owning the room is the broadcast point.
test("every client receives every write in commit order with a dense seq", { skip }, async () => {
  const id = await newRoom();
  const clients = [await connect(id), await connect(id), await connect(id)];
  for (let n = 0; n < 5; n++) await putValue(id, `k${n}`, `{"n":${n}}`);
  for (const [i, client] of clients.entries()) {
    let last = 0;
    for (let n = 0; n < 5; n++) {
      const f = JSON.parse(await client.next());
      assert.equal(f.type, "put", `client ${i} frame ${n}`);
      assert.equal(f.key, `k${n}`, `client ${i} frame ${n}`);
      if (last !== 0) assert.equal(f.seq, last + 1, `client ${i} frame ${n}`);
      last = f.seq;
    }
  }
  for (const client of clients) client.ws.close(1000);
});

test("an ephemeral frame reaches its peers byte for byte and never its sender", { skip }, async () => {
  const id = await newRoom();
  const sender = await connect(id);
  const peer = await connect(id);
  const want = new Uint8Array([0x00, 0x01, 0xfe, 0xff]);
  sender.ws.send(want);
  const got = await peer.next();
  assert.ok(got instanceof ArrayBuffer, `peer frame is ${typeof got}`);
  assert.deepEqual(new Uint8Array(got), want);
  assert.equal(await sender.next(200), undefined, "the sender received its own frame");
  sender.ws.close(1000);
  peer.ws.close(1000);
});

// A late joiner's live frames start right after its snapshot's seq: no write
// is lost in the gap and none is replayed.
test("a late joiner's frames follow its snapshot's seq with no gap and no duplicate", { skip }, async () => {
  const id = await newRoom();
  await putValue(id, "before1", "1");
  await putValue(id, "before2", "2");
  const client = await connect(id);
  const snap = JSON.parse(client.snapshot);
  assert.equal(snap.seq, 2);
  assert.deepEqual(Object.keys(snap.state).sort(), ["before1", "before2"]);
  await putValue(id, "after", "3");
  const f = JSON.parse(await client.next());
  assert.deepEqual([f.type, f.key, f.seq], ["put", "after", snap.seq + 1]);
  client.ws.close(1000);
});

test("a client never sees another room's frames", { skip }, async () => {
  const a = await newRoom();
  const b = await newRoom();
  const client = await connect(a);
  await putValue(b, "noise", '"b-only"');
  await putValue(a, "signal", '"a-only"');
  assert.equal(JSON.parse(await client.next()).key, "signal");
  client.ws.close(1000);
});

test("a durable delete arrives as a delete frame with the next seq", { skip }, async () => {
  const id = await newRoom();
  const client = await connect(id);
  await putValue(id, "gone", '"soon"');
  const res = await mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms/${id}/gone`, { method: "DELETE" });
  await res.arrayBuffer();
  const put = JSON.parse(await client.next());
  assert.deepEqual([put.type, put.key], ["put", "gone"]);
  const del = JSON.parse(await client.next());
  assert.deepEqual([del.type, del.key, del.seq], ["delete", "gone", 2]);
  client.ws.close(1000);
});

test("a foreign origin is refused before the upgrade", { skip }, async () => {
  const id = await newRoom();
  const { res } = await connect(id, { Origin: "https://evil.test" });
  assert.equal(res.status, 403);
  assert.equal(res.headers.get("Cache-Control"), "no-store");
});

test("the ping frame is answered by the runtime and never relayed", { skip }, async () => {
  const id = await newRoom();
  const a = await connect(id);
  const b = await connect(id);
  a.ws.send('{"type":"ping"}');
  assert.equal(await a.next(), '{"type":"pong"}');
  a.ws.send("after");
  assert.equal(await b.next(), "after", "the ping reached no peer");
  // Another spelling is an ordinary frame.
  a.ws.send('{"type": "ping"}');
  assert.equal(await b.next(), '{"type": "ping"}');
  a.ws.close(1000);
  b.ws.close(1000);
});

test("a frame over 32 KiB closes its sender with 1009", { skip }, async () => {
  const id = await newRoom();
  const a = await connect(id);
  const b = await connect(id);
  const c = await connect(id);
  a.ws.send("x".repeat(32 * 1024));
  assert.equal((await b.next()).length, 32 * 1024);
  a.ws.send("y".repeat(32 * 1024 + 1));
  assert.equal((await a.closedWithin())?.code, 1009);
  c.ws.send("marker");
  assert.equal(await b.next(), "marker", "the oversized frame reached no peer");
  b.ws.close(1000);
  c.ws.close(1000);
});

test("a room holds 64 sockets and refuses the 65th with 429", { skip }, async () => {
  const id = await newRoom();
  const clients = [];
  for (let n = 0; n < 64; n++) {
    const client = await connect(id);
    assert.equal(client.res.status, 101, `socket ${n}`);
    clients.push(client);
  }
  const { res } = await connect(id);
  assert.equal(res.status, 429);
  assert.equal(res.headers.get("Cache-Control"), "no-store");
  assert.deepEqual(await res.json(), { error: "room connection limit reached" });
  clients.pop().ws.close(1000);
  let again;
  for (let tries = 0; tries < 50; tries++) {
    again = await connect(id);
    if (again.res.status === 101) break;
    await delay(20);
  }
  assert.equal(again.res.status, 101, "a closed socket frees its place");
  for (const client of [...clients, again]) client.ws.close(1000);
});

test("only a join at the cap evicts stale sockets, with 4001: a pinger by its pong, a silent one by its join", { skip }, async () => {
  const id = await newRoom();
  const pinger = await connect(id);
  const silent = await connect(id);
  // A data frame is not a ping, so this socket has still never pinged. It is
  // sent because the local runtime delivers a server close only to a client
  // socket that has sent a frame.
  silent.ws.send("x");
  assert.equal(await pinger.next(), "x");
  pinger.ws.send('{"type":"ping"}');
  assert.equal(await pinger.next(), '{"type":"pong"}');
  await delay(STALE_MS + 500);
  const clients = [];
  for (let n = 2; n < 64; n++) {
    clients.push(await connect(id));
  }
  assert.equal(await pinger.closedWithin(300), null, "a join under the cap evicts nothing");
  assert.equal(await silent.closedWithin(300), null, "a join under the cap evicts nothing");
  const late = await connect(id);
  assert.equal(late.res.status, 101);
  assert.deepEqual(await pinger.closedWithin(), { code: 4001, reason: "stale" });
  assert.deepEqual(await silent.closedWithin(), { code: 4001, reason: "stale" });
  // A socket that joined inside the window and never pinged is kept.
  const fresh = clients[clients.length - 1];
  late.ws.send("hello");
  assert.equal(await fresh.next(), "hello");
  assert.equal(fresh.closed, null);
  for (const client of [late, ...clients]) client.ws.close(1000);
});

test("hostthisd's internal join still answers with a socket and a snapshot", { skip }, async () => {
  const id = await newRoom();
  const res = await mf.dispatchFetch(`http://worker.internal/room/join?room=${encodeURIComponent(`${APP}|${id}`)}`, {
    headers: { Upgrade: "websocket", Authorization: `Bearer ${TOKEN}` },
  });
  assert.equal(res.status, 101);
  res.webSocket.accept();
  const first = await new Promise((resolve) => res.webSocket.addEventListener("message", (e) => resolve(e.data)));
  assert.equal(JSON.parse(first).type, "snapshot");
  res.webSocket.close(1000);
});

test("off mode relays the ping frame and frames over 32 KiB, and admits a 65th socket", { skip }, async () => {
  const id = crypto.randomUUID();
  const a = await connectOff(id);
  const b = await connectOff(id);
  a.ws.send('{"type":"ping"}');
  assert.equal(await b.next(), '{"type":"ping"}');
  const big = "y".repeat(40 * 1024);
  a.ws.send(big);
  assert.ok((await b.next()) === big, "a frame over 32 KiB reached the peer");
  assert.equal(await a.next(250), undefined, "no pong came back");
  assert.equal(a.closed, null);
  const more = [];
  for (let n = 2; n < 65; n++) {
    const client = await connectOff(id);
    assert.equal(client.res.status, 101, `socket ${n}`);
    more.push(client);
  }
  for (const client of [a, b, ...more]) client.ws.close(1000);
});

test("the snapshot and put frames carry each value byte for byte as the whole-room GET serves it", { skip }, async () => {
  const id = await newRoom();
  const put = (key, bytes) => mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms/${id}/${encodeURIComponent(key)}`,
    { method: "PUT", body: bytes });
  for (const [key, bytes] of VALUES) {
    assert.equal((await put(key, bytes)).status, 204, key);
  }
  const body = await (await mf.dispatchFetch(`http://${APP}.${APEX}/api/rooms/${id}`)).text();
  const wire = Object.fromEntries(VALUES.map(([key, bytes]) => [key, roomWireValue(bytes)]));
  assert.equal(body, `${room(wire)}\n`);
  const client = await connect(id);
  assert.equal(client.snapshot, `{"type":"snapshot","seq":${VALUES.length},"state":${body.slice(0, -1)}}`);
  let seq = VALUES.length;
  for (const [key, bytes] of VALUES) {
    assert.equal((await put(key, bytes)).status, 204, key);
    seq++;
    assert.equal(await client.next(), `{"type":"put","seq":${seq},"key":${JSON.stringify(key)},"value":${wire[key]}}`, key);
  }
  client.ws.close(1000);
});

test("off mode: the frames carry each value's stored text byte for byte, as the scan answers it", { skip }, async () => {
  const id = crypto.randomUUID();
  const op = (name, init = {}) => mfOff.dispatchFetch(
    `http://worker.internal/room/${name}?room=${encodeURIComponent(`${APP}|${id}`)}`,
    { ...init, headers: { Authorization: `Bearer ${TOKEN}` } },
  );
  const created = await op("create", {
    method: "POST",
    body: JSON.stringify({ appSlug: APP, id, createdAt: 1, updatedAt: 1, subnet: "unknown", at: Date.now(), appCap: 0 }),
  });
  assert.equal(created.status, 200, await created.text());
  // hostthisd spells a string as Go's encoder does, escaping <, > and &:
  // whatever text a writer stored is the text every reader gets.
  const wire = Object.fromEntries(VALUES.map(([key, bytes]) => [key, roomWireValue(bytes).replace(/[<>&]/g,
    (c) => `\\u00${c.charCodeAt(0).toString(16)}`)]));
  const put = (key, bytes) => op("put", {
    method: "POST",
    body: JSON.stringify({
      key, value: bytesBase64(bytes), wire: wire[key], roomCap: 256 * 1024, keyCap: 256, appCap: 0, now: Date.now(),
    }),
  });
  for (const [key, bytes] of VALUES) {
    assert.equal((await put(key, bytes)).status, 200, key);
  }
  const scan = await (await op("scan")).json();
  assert.deepEqual(scan.wire, wire);
  const client = await connectOff(id);
  assert.equal(client.snapshot, `{"type":"snapshot","seq":${VALUES.length},"state":${room(wire)}}`);
  let seq = VALUES.length;
  for (const [key, bytes] of VALUES) {
    assert.equal((await put(key, bytes)).status, 200, key);
    seq++;
    assert.equal(await client.next(), `{"type":"put","seq":${seq},"key":${JSON.stringify(key)},"value":${wire[key]}}`, key);
  }
  client.ws.close(1000);
});

test("invited players share the relay without a host capability", { skip }, async (t) => {
  const roomId = await newRoom();
  const url = `http://${APP}.${APEX}/api/rooms`;
  const call = (path, body, method = "POST") => mf.dispatchFetch(url + path, {
    method, body: JSON.stringify(body), headers: { "Content-Type": "application/json" },
  });
  const issue = () => call("/invites", { roomId });
  const [a, b] = await Promise.all([issue(), issue()]);
  assert.equal(a.status, 200);
  const invite = await a.json();
  assert.deepEqual(await b.json(), invite);
  assert.match(invite.code, /^[A-Z]{4}$/);
  assert.ok(Math.abs(Date.parse(invite.expiresAt) - Date.now() - 900000) < 5000);
  const joined = await call("/join", { code: " " + invite.code.toLowerCase() + " " });
  assert.equal(joined.status, 200);
  assert.equal(joined.headers.get("cache-control"), "no-store");
  const player = await joined.json();
  assert.deepEqual(Object.keys(player).sort(), ["expiresAt", "ticket"]);
  assert.ok(!JSON.stringify(player).includes(roomId));
  const dial = (ticket) => mf.dispatchFetch(url + "/player/ws", {
    headers: { Upgrade: "websocket", "Sec-WebSocket-Protocol": "hostthis-player, " + ticket },
  });
  const host = await connect(roomId);
  t.after(() => host.ws.close());
  const guest = await accepted(await dial(player.ticket));
  assert.equal(guest.res.status, 101);
  assert.equal(guest.res.headers.get("sec-websocket-protocol"), "hostthis-player");
  for (let i = 0; i < 2; i++) assert.equal((await call("/invites", { roomId }, "DELETE")).status, 204);
  assert.equal((await call("/join", { code: invite.code })).status, 404);
  guest.ws.send("move");
  assert.equal(await host.next(), "move");
  await putValue(roomId, "score", "42");
  assert.equal(JSON.parse(await guest.next()).value, 42);
  guest.ws.close();
  const back = await accepted(await dial(player.ticket));
  t.after(() => back.ws.close());
  assert.deepEqual(JSON.parse(back.snapshot).state, { score: 42 });
  assert.equal((await dial(player.ticket + "x")).status, 404);
  assert.equal((await call("/" + player.ticket + "/score", 0, "PUT")).status, 400);
  assert.equal((await call("/invites", { roomId: player.ticket })).status, 400);
  assert.notEqual((await (await issue()).json()).code, invite.code);
});

test("only a UUID holder can opt into room handoff and must rotate codes", { skip }, async () => {
  const roomId = await newRoom();
  const url = `http://${APP}.${APEX}/api/rooms`;
  const send = (path, body, method = "POST") => mf.dispatchFetch(url + path, { method, body: JSON.stringify(body) });
  const initial = await (await send("/invites", { roomId })).json();
  assert.equal(initial.access, "player");
  const full = { roomId, access: "room" };
  assert.equal((await send("/invites", full)).status, 409);
  assert.equal((await send("/join", { code: initial.code, access: "room" })).status, 400);
  assert.equal((await send("/invites", { roomId }, "DELETE")).status, 204);
  const invite = await (await send("/invites", full)).json();
  assert.equal(invite.access, "room");
  assert.notEqual(invite.code, initial.code);
  assert.equal((await send("/invites", { roomId })).status, 409);
  assert.equal((await send("/join", { code: initial.code })).status, 404);
  const successor = await (await send("/join", { code: invite.code })).json();
  assert.deepEqual(successor, { roomId });
  const ice = await mf.dispatchFetch(url + "/" + successor.roomId + "/ice");
  assert.equal(ice.status, 200);
  assert.ok((await ice.json()).iceServers.length > 0);
  assert.equal((await send("/invites", successor, "DELETE")).status, 204);
  assert.equal((await send("/invites", successor)).status, 200);
  assert.equal((await send("/" + successor.roomId + "/turn", 1, "PUT")).status, 204);
});
