// The rooms API, room push and the room WebSocket on an app's public origin
// (docs/spec/rooms.md "Rooms (app persistence)", "Real-time room relay", "Room
// push"). Every cell request is
// built here from parsed values: nothing from the client's URL, query,
// headers or body is passed on as it came.

import { addressListed, secretIs } from "../auth.js";
import { TURN_CELL } from "../cells/turn.js";
import { slugHostSuffix } from "../public/host.js";
import {
  APP_MAX_ROOM_BYTES,
  APP_MAX_ROOMS,
  PUSH_BODY_LIMIT,
  ROOM_CREATE_WINDOW_MS,
  ROOM_MAX_BYTES,
  ROOM_MAX_KEYS,
  ROOM_PUT_READ_LIMIT,
  ROOM_VALUE_NOT_TEXT,
  roomDenyMatch,
  ROOMS_PER_APP,
  ROOMS_PER_SUBNET,
  byteStringText,
  clientAddress,
  addressText, clientSubnet,
  decodeEndpoint,
  decodeSchedule,
  decodeSubscription,
  goTime,
  originRefusal,
  parseRoomID,
  pushEndpointProblem,
  pushItemWire,
  pushScheduleProblem,
  pushSubscriptionProblem,
  roomKeyProblem,
  roomsRoute,
  upgradeRefusal,
} from "./policy.js";
import {
  base64Bytes, bytesBase64, compareCodePoints, decodeFirstJSON, roomValueIsJSON, roomWireValue,
} from "./wire.js";

const NO_STORE = { "Cache-Control": "no-store" };
const ROOM_CREATE_TRIES = 5;

// Every error of the rooms surface: {"error": message} (docs/spec/rooms.md "Rooms
// (app persistence)").
function failure(status, message, headers = {}) {
  return goJSON(status, JSON.stringify({ error: message }), { "X-Content-Type-Options": "nosniff", ...headers });
}

const notFound = () => failure(404, "not found");
const internalError = () => failure(500, "internal error");
const malformedBody = () => failure(400, "malformed JSON body");

function methodNotAllowed(...allowed) {
  return failure(405, "method not allowed", { Allow: allowed.join(", ") });
}

// json.Encoder output: the document and a newline.
function goJSON(status, text, headers = {}) {
  return new Response(`${text}\n`, {
    status,
    headers: { ...NO_STORE, "Content-Type": "application/json; charset=utf-8", ...headers },
  });
}

const noContent = () => new Response(null, { status: 204, headers: NO_STORE });

// One cell request: { status, body } with body the parsed JSON answer or null.
/**
 * @param {DurableObjectStub} stub
 * @param {string} path
 * @param {{method?: string, query?: Record<string, string>, body?: unknown}} [options]
 */
async function ask(stub, path, { method = "GET", query, body } = {}) {
  const url = new URL(`https://cell${path}`);
  for (const [name, value] of Object.entries(query ?? {})) {
    url.searchParams.set(name, value);
  }
  const init = { method };
  if (body !== undefined) {
    init.body = JSON.stringify(body);
    init.headers = { "content-type": "application/json" };
  }
  const res = await stub.fetch(new Request(url, init));
  const text = await res.text();
  /** @type {any} */
  let parsed = null;
  try {
    parsed = JSON.parse(text);
  } catch {
    // a plain-text answer such as a cell's "not found"
  }
  return { status: res.status, body: parsed };
}

// The first `limit` bytes of the body; the rest is never read.
async function readCapped(request, limit) {
  if (!request.body) {
    return new Uint8Array(0);
  }
  const reader = request.body.getReader();
  const chunks = [];
  let total = 0;
  while (total < limit) {
    const { done, value } = await reader.read();
    if (done) {
      break;
    }
    const take = Math.min(value.length, limit - total);
    chunks.push(value.subarray(0, take));
    total += take;
  }
  if (total >= limit) {
    await reader.cancel().catch(() => {});
  }
  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.length;
  }
  return out;
}

class App {
  constructor(env, slug) {
    this.env = env;
    this.slug = slug;
    this.paste = env.PASTES.get(env.PASTES.idFromName(slug));
  }

  room(id) {
    return this.env.ROOMS.get(this.env.ROOMS.idFromName(`${this.slug}|${id}`));
  }

  // A read that fails counts as no app, as hostthisd's appExists does.
  async exists() {
    try {
      const res = await ask(this.paste, "/paste/exists");
      return res.status === 200 && res.body?.exists === true;
    } catch {
      return false;
    }
  }
}

// The response for a decoded app path, or null when the path is outside the
// rooms surface. client is { forwarded, host }: host is the Host the client
// addressed, port included.
export async function serveRooms(request, env, slug, path, client) {
  const route = roomsRoute(path);
  if (!route) {
    return null;
  }
  try {
    return await serveRoute(request, env, new App(env, slug), route, client);
  } catch {
    return internalError();
  }
}

// The header that carries a private instance's rooms token.
const ROOMS_TOKEN_HEADER = "X-Hostthis-Rooms-Token";

// A private instance's refusal (docs/spec/rooms.md "Private rooms"): with
// HOSTTHIS_ROOMS_ALLOW or HOSTTHIS_ROOMS_TOKEN set, a rooms request is served
// only from a listed client address or with the token. Null when it is served.
async function privateRefusal(request, env, client) {
  const allow = String(env.HOSTTHIS_ROOMS_ALLOW ?? "").trim();
  const token = env.HOSTTHIS_ROOMS_TOKEN;
  if (allow === "" && !token) {
    return null;
  }
  if (await secretIs(request.headers.get(ROOMS_TOKEN_HEADER), token)) {
    return null;
  }
  const address = clientAddress(request.headers, env.HOSTTHIS_CLIENT_IP_SOURCE, client.forwarded);
  if (addressListed(address, allow)) {
    return null;
  }
  return failure(403, "the rooms API is private on this instance");
}

async function serveRoute(request, env, app, route, client) {
  const { method } = request;
  if (route.kind === "pushkey") {
    return pushKey(method, app);
  }
  const refused = await privateRefusal(request, env, client);
  if (refused) {
    return refused;
  }
  switch (route.kind) {
    case "invites":
    case "join":
    case "player":
      return inviteRoute(request, env, app, route.kind, client);
    case "collection":
      return method === "POST" ? createRoom(request, env, app, client) : methodNotAllowed("POST");
    case "malformed":
      return failure(400, "malformed room id");
    case "scan":
      return method === "GET" ? scanRoom(app.room(route.id)) : methodNotAllowed("GET");
    case "ws":
      return joinRoom(request, env, app, route.id, client);
    case "push":
      return roomPush(request, env, app, route);
    case "ice":
      return roomICE(request, env, app, route.id, client);
    default:
      return roomValue(request, env, app.room(route.id), route.key);
  }
}

// GET /api/rooms/<uuid>/ice: the TURN cell's iceServers for one participant
// (docs/spec/rooms.md "TURN relay credentials"), its JSON passed on as it came.
async function roomICE(request, env, app, id, client) {
  const { method } = request;
  if (!(await app.exists())) {
    return notFound();
  }
  if (method !== "GET") {
    return methodNotAllowed("GET");
  }
  const meta = await ask(app.room(id), "/room/meta");
  if (meta.status === 404) {
    return notFound();
  }
  if (meta.status !== 200) {
    return internalError();
  }
  const subnet = clientSubnet(clientAddress(request.headers, env.HOSTTHIS_CLIENT_IP_SOURCE, client.forwarded));
  const res = await env.TURN.get(env.TURN.idFromName(TURN_CELL)).fetch(new Request("https://cell/turn/issue", {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({ app: app.slug, now: Date.now(), room: id, subnet }),
  }));
  if (res.status !== 200) {
    await res.body?.cancel();
    return internalError();
  }
  return goJSON(200, await res.text());
}

async function createRoom(request, env, app, client) {
  if (!(await app.exists())) {
    return notFound();
  }
  const address = clientAddress(request.headers, env.HOSTTHIS_CLIENT_IP_SOURCE, client.forwarded);
  const subnet = clientSubnet(address);
  const addr = addressText(address);
  const now = Date.now();
  const counts = await ask(app.paste, "/paste/roomcounts", {
    query: { subnet, now: String(now), window: String(ROOM_CREATE_WINDOW_MS) },
  });
  if (counts.status !== 200 || !counts.body) {
    return internalError();
  }
  if (counts.body.perSubnet >= ROOMS_PER_SUBNET || counts.body.perApp >= ROOMS_PER_APP) {
    return failure(429, "room creation rate limit reached", {
      "Retry-After": String(ROOM_CREATE_WINDOW_MS / 1000),
    });
  }
  // An id the cell already holds ({created:false}) is retried with a fresh
  // one, as hostthisd's Rooms.Create does: handing it out would share a room.
  for (let tries = 0; tries < ROOM_CREATE_TRIES; tries++) {
    const id = crypto.randomUUID();
    const created = await ask(app.room(id), "/room/create", {
      method: "POST",
      body: {
        appSlug: app.slug, id, createdAt: now, updatedAt: now, subnet, addr: addr === "unknown" ? undefined : addr,
        at: now, appCap: APP_MAX_ROOM_BYTES,
        roomLimit: APP_MAX_ROOMS,
      },
    });
    if (created.status === 507) {
      return failure(507, "app room storage is at capacity");
    }
    if (created.status >= 300) {
      return internalError();
    }
    if (created.body?.created !== false) {
      return goJSON(201, JSON.stringify({ id }));
    }
  }
  return internalError();
}

// Each value as the text the cell holds for it, which the frames carry too,
// keys sorted as Go sorts a map.
async function scanRoom(room) {
  const res = await ask(room, "/room/scan");
  if (res.status === 404) {
    return notFound();
  }
  if (res.status !== 200 || !res.body?.values) {
    return internalError();
  }
  const { values, wire } = res.body;
  const text = (key) => (typeof wire?.[key] === "string" && Object.hasOwn(wire, key)
    ? wire[key] : roomWireValue(base64Bytes(values[key])));
  const members = Object.keys(values).sort(compareCodePoints).map((key) => `${JSON.stringify(key)}:${text(key)}`);
  return goJSON(200, `{${members.join(",")}}`);
}

async function roomValue(request, env, room, key) {
  const { method } = request;
  if (method !== "GET" && method !== "PUT" && method !== "DELETE") {
    return methodNotAllowed("GET", "PUT", "DELETE");
  }
  if (roomKeyProblem(key)) {
    return failure(400, "invalid key");
  }
  const text = byteStringText(key);
  if (method === "GET") {
    const res = await ask(room, "/room/get", { query: { key: text } });
    if (res.status === 404) {
      return notFound();
    }
    if (res.status !== 200 || !res.body) {
      return internalError();
    }
    const bytes = base64Bytes(res.body.value ?? "");
    return new Response(bytes, {
      headers: {
        ...NO_STORE,
        "Content-Type": roomValueIsJSON(bytes) ? "application/json; charset=utf-8" : "application/octet-stream",
      },
    });
  }
  let res;
  if (method === "PUT") {
    let bytes;
    try {
      bytes = await readCapped(request, ROOM_PUT_READ_LIMIT);
    } catch {
      return failure(400, "read body");
    }
    const refused = roomDenyMatch(env.HOSTTHIS_ROOM_DENY, bytes);
    if (refused) {
      const why = refused.message || "it matched a content rule";
      return failure(403, `room value refused: ${why} (${refused.rule})`);
    }
    res = await ask(room, "/room/put", {
      method: "POST",
      body: {
        key: text, value: bytesBase64(bytes), wire: roomWireValue(bytes),
        roomCap: ROOM_MAX_BYTES, keyCap: ROOM_MAX_KEYS, appCap: APP_MAX_ROOM_BYTES, now: Date.now(),
      },
    });
    if (res.status === 413) {
      return failure(413, "room is at its data cap");
    }
    if (res.status === 415) {
      return failure(415, ROOM_VALUE_NOT_TEXT);
    }
    if (res.status === 507) {
      return failure(507, "app room storage is at capacity");
    }
  } else {
    res = await ask(room, "/room/del", { method: "POST", body: { key: text, now: Date.now() } });
  }
  if (res.status === 404) {
    return notFound();
  }
  return res.status >= 300 ? internalError() : noContent();
}

async function inviteRoute(request, env, app, kind, client) {
  const subnet = clientSubnet(clientAddress(request.headers, env.HOSTTHIS_CLIENT_IP_SOURCE, client.forwarded));
  const call = (body) => ask(app.paste, "/paste/admission", { method: "POST", body: { ...body, subnet } });
  let result;
  if (kind === "player") {
    const protocols = request.headers.get("Sec-WebSocket-Protocol")?.split(",").map((x) => x.trim());
    if (protocols?.length !== 2 || protocols[0] !== "hostthis-player" ||
        !/^[0-9a-f]{2}[A-Za-z0-9_-]{43}$/.test(protocols[1])) return notFound();
    result = await call({ action: "player", ticket: protocols[1] });
  } else {
    const close = kind === "invites" && request.method === "DELETE";
    if (!close && request.method !== "POST") {
      return kind === "join" ? methodNotAllowed("POST") : methodNotAllowed("POST", "DELETE");
    }
    const raw = await readCapped(request, 1025);
    if (raw.length > 1024) return failure(413, "invite body too large");
    let input;
    try {
      input = JSON.parse(new TextDecoder("utf-8", { fatal: true, ignoreBOM: false }).decode(raw));
    } catch {
      return malformedBody();
    }
    if (!input || typeof input !== "object" || Array.isArray(input)) return malformedBody();
    if (kind === "join") {
      const code = typeof input.code === "string" ? input.code.trim() : "";
      if (Object.keys(input).length !== 1 || !/^[a-zA-Z]{4}$/.test(code)) return failure(400, "invalid invite code");
      result = await call({ action: "join", code: code.toUpperCase() });
    } else {
      const roomId = typeof input.roomId === "string" && parseRoomID(input.roomId);
      if (!roomId) return failure(400, "malformed room id");
      const access = input.access === undefined ? "player" : input.access;
      if (access !== "player" && access !== "room") return failure(400, "invalid invite access");
      result = await call({ action: close ? "close" : "create", roomId, access });
      if (result.status === 200) {
        if (close) return noContent();
        if ((await ask(app.room(roomId), "/room/meta")).status !== 200) return notFound();
        return goJSON(200, JSON.stringify(result.body));
      }
    }
  }
  if (result.status === 429) return failure(429, "invite rate limit reached", { "Retry-After": "60" });
  if (result.status === 409) return failure(409, "close the active invite before changing access");
  if (result.status === 503) return failure(503, "invite codes busy");
  if (result.status === 404) return failure(404, "invalid or expired invite");
  if (result.status !== 200 || !result.body?.roomId) return internalError();
  const { roomId, access, ticket, expiresAt } = result.body;
  if (kind === "player") return joinRoom(request, env, app, roomId, client, true);
  if ((await ask(app.room(roomId), "/room/meta")).status !== 200) return notFound();
  return goJSON(200, JSON.stringify(access === "room" ? { roomId } : { ticket, expiresAt }));
}

// The checks hostthisd makes before its 101, then the cell's own answer to a
// join built from the slug and the UUID alone.
async function joinRoom(request, env, app, id, client, player = false) {
  if (!(await app.exists())) {
    return notFound();
  }
  const room = app.room(id);
  try {
    if ((await ask(room, "/room/meta")).status !== 200) {
      return notFound();
    }
  } catch {
    return notFound();
  }
  const refused = upgradeRefusal(request.method, request.headers);
  if (refused) {
    return failure(refused.status, refused.message, refused.headers);
  }
  const origin = originRefusal(request.headers.get("Origin"), client.host, env.HOSTTHIS_APEX_DOMAIN, slugHostSuffix(env));
  if (origin) {
    return failure(403, origin);
  }
  const join = new URL("https://cell/room/join");
  join.searchParams.set("room", `${app.slug}|${id}`);
  const res = await room.fetch(new Request(join, { headers: { Upgrade: "websocket" } }));
  if (res.status === 101 && res.webSocket) {
    return new Response(null, { status: 101, webSocket: res.webSocket,
      headers: player ? { ...NO_STORE, "Sec-WebSocket-Protocol": "hostthis-player" } : NO_STORE });
  }
  if (res.status === 429) {
    return failure(429, "room connection limit reached");
  }
  return internalError();
}

// Null for a body that cannot be read or decoded.
async function readPushBody(request, decode) {
  let bytes;
  try {
    bytes = await readCapped(request, PUSH_BODY_LIMIT);
  } catch {
    return null;
  }
  return decode(decodeFirstJSON(bytes));
}

function pushSubject(env) {
  return `${env.HOSTTHIS_PUBLIC_SCHEME || "https"}://${env.HOSTTHIS_APEX_DOMAIN}`;
}

async function pushKey(method, app) {
  if (!(await app.exists())) {
    return notFound();
  }
  if (method !== "GET") {
    return methodNotAllowed("GET");
  }
  const res = await ask(app.paste, "/paste/pushkey", { method: "POST" });
  if (res.status !== 200 || typeof res.body?.key !== "string") {
    return internalError();
  }
  return goJSON(200, JSON.stringify({ key: res.body.key }));
}

const PUSH_ROUTES = new Set(["/subscriptions", "/schedule", "/test"]);

async function roomPush(request, env, app, route) {
  if (!(await app.exists())) {
    return notFound();
  }
  if (!PUSH_ROUTES.has(route.sub)) {
    return failure(400, "reserved key");
  }
  const room = app.room(route.id);
  const { method } = request;
  if (route.sub === "/subscriptions") {
    if (method === "PUT") return putSubscription(request, env, room);
    if (method === "DELETE") return deleteSubscription(request, room);
    if (method === "GET") return listSubscriptions(room);
    return methodNotAllowed("GET", "PUT", "DELETE");
  }
  if (route.sub === "/schedule") {
    if (method === "PUT") return putSchedule(request, env, room);
    if (method === "GET") return getSchedule(room);
    return methodNotAllowed("GET", "PUT");
  }
  return method === "POST" ? testPush(room) : methodNotAllowed("POST");
}

// A push write's answer: 404, a refusal and the cap the caller can act on are
// statuses of their own, anything else past 2xx is a fault, as in
// internal/worker. The cell is the last judge of a write (it alone knows which
// zones exist), so its 400 is invalid input naming its rule.
function pushWritten(res, capCode) {
  if (res.status === 404) {
    return notFound();
  }
  if (res.status === 400) {
    const code = typeof res.body?.error === "string" && res.body.error ? `: ${res.body.error}` : "";
    return failure(400, `push: invalid${code}`);
  }
  if (res.status === 413 && res.body?.error === capCode) {
    return failure(413, "room is at its push subscription cap");
  }
  return res.status >= 300 ? internalError() : noContent();
}

async function putSubscription(request, env, room) {
  const sub = await readPushBody(request, decodeSubscription);
  if (!sub) {
    return malformedBody();
  }
  const problem = pushSubscriptionProblem(sub);
  if (problem) {
    return failure(400, problem);
  }
  return pushWritten(await ask(room, "/room/pushsubput", {
    method: "POST",
    body: {
      endpoint: sub.endpoint, keys: { p256dh: sub.keys.p256dh, auth: sub.keys.auth },
      now: Date.now(), subject: pushSubject(env),
    },
  }), "too-many-subscriptions");
}

async function deleteSubscription(request, room) {
  const body = await readPushBody(request, decodeEndpoint);
  if (!body) {
    return malformedBody();
  }
  const problem = pushEndpointProblem(body.endpoint);
  if (problem) {
    return failure(400, problem);
  }
  const res = await ask(room, "/room/pushsubdel", { method: "POST", body: { endpoint: body.endpoint } });
  if (res.status === 404) {
    return notFound();
  }
  return res.status >= 300 ? internalError() : noContent();
}

async function listSubscriptions(room) {
  const res = await ask(room, "/room/pushsublist", { method: "POST" });
  if (res.status === 404) {
    return notFound();
  }
  if (res.status !== 200 || !Array.isArray(res.body?.subscriptions)) {
    return internalError();
  }
  const subs = res.body.subscriptions.map((s) => ({ endpoint: s.endpoint, added: goTime(s.added) }));
  return goJSON(200, JSON.stringify(subs));
}

async function putSchedule(request, env, room) {
  const schedule = await readPushBody(request, decodeSchedule);
  if (!schedule) {
    return malformedBody();
  }
  const now = Date.now();
  const problem = pushScheduleProblem(schedule, now);
  if (problem) {
    return failure(400, problem);
  }
  return pushWritten(await ask(room, "/room/pushscheduleput", {
    method: "POST",
    body: {
      tz: schedule.tz, items: (schedule.items ?? []).map(pushItemWire), now, subject: pushSubject(env),
    },
  }), "too-many-items");
}

async function getSchedule(room) {
  const res = await ask(room, "/room/pushscheduleget", { method: "POST" });
  if (res.status === 404) {
    return notFound();
  }
  if (res.status !== 200 || !res.body) {
    return internalError();
  }
  return goJSON(200, JSON.stringify({
    tz: typeof res.body.tz === "string" ? res.body.tz : "",
    items: (res.body.items ?? []).map(pushItemWire),
  }));
}

async function testPush(room) {
  const res = await ask(room, "/room/pushtest", { method: "POST", body: { now: Date.now() } });
  if (res.status === 404) {
    return notFound();
  }
  if (res.status === 429) {
    const wait = Number(res.body?.retryAfter);
    return failure(429, "push test rate limit reached", {
      "Retry-After": String(wait > 0 ? Math.ceil(wait) : 60),
    });
  }
  if (res.status >= 300) {
    return internalError();
  }
  return goJSON(202, JSON.stringify({ sent: res.body?.sent ?? 0, pruned: res.body?.pruned ?? 0 }));
}
