import assert from "node:assert/strict";
import test from "node:test";

import { Room } from "../src/index.js";
import {
  PING_FRAME, PONG_FRAME, ROOM_CLIENT_FRAME_LIMIT, ROOM_PING_STALE_MS, ROOM_RELAY_BYTE_BURST, ROOM_RELAY_BYTES_PER_SEC,
  ROOM_RELAY_FRAME_BURST, ROOM_RELAY_FRAMES_PER_SEC, ROOM_SOCKET_CAP, ROOM_STALE_CLOSE,
} from "../src/rooms/policy.js";
import { FakeStorage, roomDoc, state } from "./harness.js";

globalThis.WebSocketRequestResponsePair ??= class {
  constructor(request, response) {
    this.request = request;
    this.response = response;
  }
};

class FakeSocket {
  constructor(answered = null, joined = undefined) {
    this.answered = answered;
    this.attachment = joined === undefined ? null : { joinedAt: joined };
    this.readyState = 1;
    this.closed = null;
    this.sent = [];
  }

  close(code, reason) {
    this.closed = [code, reason];
    this.readyState = 2;
  }

  send(data) {
    this.sent.push(data);
  }

  deserializeAttachment() {
    return this.attachment;
  }
}

// The public surface is on: the Worker has an apex.
const ON = { HOSTTHIS_APEX_DOMAIN: "example.com" };

// A Room over hibernation state holding the given sockets.
function room(sockets, env = ON) {
  const pairs = [];
  const cell = new Room({
    ...state(new FakeStorage()),
    getWebSockets: () => sockets,
    getWebSocketAutoResponseTimestamp: (ws) => (ws.answered === null ? null : new Date(ws.answered)),
    setWebSocketAutoResponse: (pair) => pairs.push(pair),
    acceptWebSocket() {
      throw new Error("a refused join must not accept a socket");
    },
  }, env);
  return { cell, pairs };
}

const join = () => new Request("https://cell/room/join?room=abcdefgh%7Cx", { headers: { Upgrade: "websocket" } });
const NOW = Date.parse("2026-10-11T12:00:00Z");

test("the runtime answers the reserved ping frame for the cell", () => {
  const { pairs } = room([]);
  assert.equal(pairs.length, 1);
  assert.equal(pairs[0].request, '{"type":"ping"}');
  assert.equal(pairs[0].response, '{"type":"pong"}');
  assert.equal(PING_FRAME, '{"type":"ping"}');
  assert.equal(PONG_FRAME, '{"type":"pong"}');
});

test("the 65th socket is refused before any accept", async () => {
  assert.equal(ROOM_SOCKET_CAP, 64);
  const sockets = Array.from({ length: 64 }, () => new FakeSocket());
  const res = await room(sockets).cell.fetch(join());
  assert.equal(res.status, 429);
  assert.equal(await res.text(), "room connection limit reached\n");
  assert.ok(sockets.every((ws) => ws.closed === null), "a socket that never pinged is kept");
});

test("a closing socket does not hold a place", () => {
  const sockets = Array.from({ length: 64 }, () => new FakeSocket());
  sockets[0].readyState = 2;
  assert.equal(room(sockets).cell.admit(NOW), null);
});

test("a join at the cap evicts a stale pinger with 4001 and takes its place", () => {
  assert.equal(ROOM_PING_STALE_MS, 120_000);
  assert.equal(ROOM_STALE_CLOSE, 4001);
  const sockets = Array.from({ length: 64 }, () => new FakeSocket(NOW - 1000));
  const stale = new FakeSocket(NOW - 120_001);
  sockets[10] = stale;
  sockets[20] = new FakeSocket(NOW - 120_000);
  assert.equal(room(sockets).cell.admit(NOW), null);
  assert.deepEqual(stale.closed, [4001, "stale"]);
  assert.ok(sockets.filter((ws) => ws !== stale).every((ws) => ws.closed === null));
});

test("a join under the cap evicts nothing", () => {
  const stale = new FakeSocket(NOW - 10 * 60_000);
  const silent = new FakeSocket();
  const sockets = [stale, silent, ...Array.from({ length: 61 }, () => new FakeSocket(NOW - 1000))];
  assert.equal(room(sockets).cell.admit(NOW), null);
  assert.ok(sockets.every((ws) => ws.closed === null));
});

test("a join still at the cap after eviction is refused", () => {
  const stale = new FakeSocket(NOW - 10 * 60_000);
  const sockets = [stale, ...Array.from({ length: 64 }, () => new FakeSocket(NOW - 1000))];
  assert.equal(room(sockets).cell.admit(NOW).status, 429);
  assert.deepEqual(stale.closed, [4001, "stale"]);
});

test("the stale window is a test hook in env", () => {
  const sockets = Array.from({ length: 64 }, () => new FakeSocket(NOW - 1000));
  room(sockets, { ...ON, ROOM_PING_STALE_MS: "500" }).cell.admit(NOW);
  assert.ok(sockets.every((ws) => ws.closed?.[0] === 4001));
});

test("a client frame over 32 KiB closes its socket with 1009 and reaches no peer", async () => {
  assert.equal(ROOM_CLIENT_FRAME_LIMIT, 32 * 1024);
  const cases = [
    ["x".repeat(32 * 1024), true],
    ["x".repeat(32 * 1024 + 1), false],
    ["€".repeat(10922) + "xx", true],
    ["€".repeat(10923), false],
    ["\u{1f600}".repeat(8192), true],
    ["\u{1f600}".repeat(8192) + "x", false],
    [new ArrayBuffer(32 * 1024), true],
    [new ArrayBuffer(32 * 1024 + 1), false],
  ];
  for (const [frame, relayed] of cases) {
    const sender = new FakeSocket();
    const peer = new FakeSocket();
    await room([sender, peer]).cell.webSocketMessage(sender, frame);
    const what = `${typeof frame === "string" ? `string of ${frame.length}` : `buffer of ${frame.byteLength}`}`;
    assert.equal(peer.sent.length, relayed ? 1 : 0, what);
    assert.deepEqual(sender.closed, relayed ? null : [1009, "frame too large"], what);
  }
});

test("a reserved server frame still closes its sender with 1008", async () => {
  const sender = new FakeSocket();
  const peer = new FakeSocket();
  await room([sender, peer]).cell.webSocketMessage(sender, '{"type":"put","seq":1}');
  assert.deepEqual(sender.closed, [1008, "reserved control frame"]);
  assert.equal(peer.sent.length, 0);
});

const b64 = (text) => Buffer.from(text).toString("base64");

// A Room holding doc, with one connected peer.
function roomWith(doc, env = ON) {
  const peer = new FakeSocket();
  const cell = new Room({
    ...state(new FakeStorage(new Map([["state", doc]]))),
    getWebSockets: () => [peer],
    getWebSocketAutoResponseTimestamp: () => null,
    setWebSocketAutoResponse: () => {},
  }, env);
  return { cell, peer };
}

test("a put frame carries the value's stored text byte for byte, in both modes", async () => {
  for (const env of [ON, {}]) {
    for (const [key, text] of [
      ["k", "1e400"], ["k", "-0"], ["k", "12345678901234567890"], ["k", '{ "b" : 1, "1" : [ 2 ] }'],
      ["k", '"\\u003cx\\u003e"'], ['q"\u2028', " 1 \n"],
    ]) {
      // The prior value has the new one's size, so the put commits in place.
      const doc = roomDoc({ kv: { [key]: b64("x".repeat(Buffer.byteLength(text))) } });
      doc.bytes = Buffer.byteLength(text);
      const { cell, peer } = roomWith(doc, env);
      const res = await cell.put({
        key, value: b64(text), wire: text, roomCap: 256 * 1024, keyCap: 256, appCap: 0, now: 2,
      });
      assert.equal(res.status, 200, text);
      assert.deepEqual(peer.sent, [`{"type":"put","seq":1,"key":${JSON.stringify(key)},"value":${text}}`], text);
    }
  }
});

test("a snapshot carries each stored text, keys in Go's order, as the whole-room GET does", () => {
  const doc = roomDoc({ kv: {} });
  doc.seq = 9;
  for (const [key, text] of [["\u{1f600}", "1e400"], ["\ufffd", "[ -0 ]"], ["b", '"\\u003c"'], ["1", "{}"]]) {
    doc.kv[key] = b64(text);
    doc.wire[key] = text;
  }
  const { cell } = roomWith(doc);
  assert.equal(cell.snapshotFrame(doc),
    '{"type":"snapshot","seq":9,"state":{"1":{},"b":"\\u003c","\ufffd":[ -0 ],"\u{1f600}":1e400}}');
  assert.equal(cell.snapshotFrame(undefined), '{"type":"snapshot","seq":0,"state":{}}');
});

test("the scan answers each stored text, and encodes the bytes where none is stored or it is not JSON", async () => {
  const doc = roomDoc({ kv: { a: b64("1e400"), b: b64("<x>"), c: b64("[1]") } });
  doc.wire = { a: "1e400", c: "not json" };
  const { cell } = roomWith(doc);
  const res = await cell.fetch(new Request("https://cell/room/scan?room=x"));
  const body = await res.json();
  assert.deepEqual(body.wire, { a: "1e400", b: '"<x>"', c: "[1]" });
  assert.deepEqual(body.values, doc.kv);
  // A frame never carries text that is not JSON either.
  assert.equal(cell.snapshotFrame(doc), '{"type":"snapshot","seq":0,"state":{"a":1e400,"b":"<x>","c":[1]}}');
});

// Off mode is the relay hostthisd's proxy fronts: every frame reaches the
// peers, and admission is the proxy's.
test("off mode registers no ping answer", () => {
  for (const env of [{}, { HOSTTHIS_APEX_DOMAIN: "" }, { HOSTTHIS_APEX_DOMAIN: " " }]) {
    assert.equal(room([], env).pairs.length, 0, JSON.stringify(env));
  }
});

test("off mode admits past the cap and evicts nothing", () => {
  const sockets = Array.from({ length: 64 }, () => new FakeSocket(NOW - 10 * 60_000));
  assert.equal(room(sockets, {}).cell.admit(NOW), null);
  assert.ok(sockets.every((ws) => ws.closed === null));
});

test("off mode relays a frame of any size and the ping frame", async () => {
  for (const frame of ["x".repeat(64 * 1024), new ArrayBuffer(64 * 1024), PING_FRAME]) {
    const sender = new FakeSocket();
    const peer = new FakeSocket();
    await room([sender, peer], {}).cell.webSocketMessage(sender, frame);
    const what = typeof frame === "string" ? `string of ${frame.length}` : `buffer of ${frame.byteLength}`;
    assert.ok(peer.sent.length === 1 && peer.sent[0] === frame, what);
    assert.equal(sender.closed, null, what);
  }
});

test("a sender over its frame rate is closed with 1008 and its extra frame reaches no peer", async () => {
  const sender = new FakeSocket();
  const peer = new FakeSocket();
  const { cell } = room([sender, peer]);
  for (let i = 0; i < ROOM_RELAY_FRAME_BURST; i++) {
    await cell.webSocketMessage(sender, "x", NOW);
  }
  assert.equal(sender.closed, null);
  await cell.webSocketMessage(sender, "x", NOW);
  assert.deepEqual(sender.closed, [1008, "too many frames"]);
  assert.equal(peer.sent.length, ROOM_RELAY_FRAME_BURST);
});

test("a sender within its rate keeps relaying, and a quiet second refills it", async () => {
  const sender = new FakeSocket();
  const peer = new FakeSocket();
  const { cell } = room([sender, peer]);
  for (let i = 0; i < ROOM_RELAY_FRAME_BURST; i++) {
    await cell.webSocketMessage(sender, "x", NOW);
  }
  for (let i = 0; i < ROOM_RELAY_FRAMES_PER_SEC; i++) {
    await cell.webSocketMessage(sender, "x", NOW + 1000);
  }
  assert.equal(sender.closed, null);
  assert.equal(peer.sent.length, ROOM_RELAY_FRAME_BURST + ROOM_RELAY_FRAMES_PER_SEC);
});

test("a sender over its byte rate is closed, and each socket has its own allowance", async () => {
  const flooder = new FakeSocket();
  const other = new FakeSocket();
  const peer = new FakeSocket();
  const { cell } = room([flooder, other, peer]);
  const frame = "x".repeat(ROOM_CLIENT_FRAME_LIMIT);
  const fits = Math.floor(ROOM_RELAY_BYTE_BURST / frame.length);
  for (let i = 0; i < fits; i++) {
    await cell.webSocketMessage(flooder, frame, NOW);
  }
  await cell.webSocketMessage(flooder, frame, NOW);
  assert.deepEqual(flooder.closed, [1008, "too many frames"]);
  await cell.webSocketMessage(other, frame, NOW);
  assert.equal(other.closed, null);
  assert.ok(ROOM_RELAY_BYTES_PER_SEC < ROOM_RELAY_BYTE_BURST);
});

test("a socket that never pinged ages from its join and is evicted at the cap", () => {
  const sockets = Array.from({ length: 64 }, () => new FakeSocket(NOW - 1000));
  const silentOld = new FakeSocket(null, NOW - 120_001);
  const silentNew = new FakeSocket(null, NOW - 1000);
  sockets[3] = silentOld;
  sockets[4] = silentNew;
  assert.equal(room(sockets).cell.admit(NOW), null);
  assert.deepEqual(silentOld.closed, [4001, "stale"]);
  assert.equal(silentNew.closed, null);
});

test("a ping answer, not the join time, decides once a socket has pinged", () => {
  const sockets = Array.from({ length: 64 }, () => new FakeSocket(NOW - 1000, NOW - 10 * 60_000));
  assert.equal(room(sockets).cell.admit(NOW).status, 429);
  assert.ok(sockets.every((ws) => ws.closed === null));
});
