// What an operator's tools read out of one cell at a time (docs/spec/moderation.md
// "Operator routes"): metadata, sizes and counts. Owner keys and room ids are
// shortened to hashes wherever a report is meant to be kept; room values leave
// only through roomSample, and push endpoints and their keys never do.

const FILES_MAX = 2000;
const PROBE_MAX = 20;
const SIZE_BUCKETS = [[1024, "<1K"], [16 * 1024, "<16K"], [64 * 1024, "<64K"], [256 * 1024, "<256K"]];
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const SAMPLE_TEXT_MAX = 8 * 1024;
const SAMPLE_IMAGE_MAX = 96 * 1024;
const SAMPLE_BINARY_HEAD = 64;
const INDEX_KEY = /^_?(meta|index|manifest)$/i;
const ITEM_FIELDS = ["id", "title", "body", "bodyKey", "url", "tag", "at", "days", "when"];
// A room id is the room's access key, and a click URL usually carries it.
const ROOM_ID = /[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/gi;
// How many of an owner's subnets one trace follows.
const TRACE_SUBNETS_MAX = 40;

export async function shortHash(text) {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return [...new Uint8Array(digest)].slice(0, 8).map((b) => b.toString(16).padStart(2, "0")).join("");
}

// GET path on a cell: its JSON body, or null on 404.
export async function cellJSON(stub, path) {
  const res = await stub.fetch(`https://cell${path}`);
  const text = await res.text();
  if (res.status === 404) {
    return null;
  }
  if (!res.ok) {
    throw new Error(`${path.split("?")[0]} ${res.status}`);
  }
  return JSON.parse(text);
}

async function image(stub, query = "") {
  const body = await cellJSON(stub, `/__cell/image${query}`);
  if (!body) {
    throw new Error("/__cell/image 404");
  }
  return body;
}

async function wholeImage(stub) {
  const kv = [];
  let start = null;
  do {
    const page = await image(stub, `?limit=200${start === null ? "" : `&start=${encodeURIComponent(start)}`}`);
    kv.push(...page.kv);
    start = page.next ?? null;
  } while (start !== null);
  return new Map(kv);
}

const byId = (ns, hex) => ns.get(ns.idFromString(hex));
const byName = (ns, name) => ns.get(ns.idFromName(name));
const bump = (map, key) => {
  map[key] = (map[key] ?? 0) + 1;
};

// The slug, status and kind of a Paste cell named by object id.
export async function slugReport(env, hex) {
  const row = await cellJSON(byId(env.PASTES, hex), "/paste/get");
  if (!row) {
    return { id: hex, slug: null, status: "absent", kind: null, nameOk: null };
  }
  const slug = typeof row.slug === "string" ? row.slug : null;
  return {
    id: hex,
    slug,
    status: typeof row.status === "string" ? row.status : null,
    kind: typeof row.kind === "string" ? row.kind : null,
    // A row whose slug names another cell is not what a read of that slug finds.
    nameOk: slug !== null && env.PASTES.idFromName(slug).toString() === hex,
  };
}

function extensionOf(name) {
  const base = name.slice(name.lastIndexOf("/") + 1);
  const dot = base.lastIndexOf(".");
  return dot > 0 ? base.slice(dot + 1).toLowerCase().slice(0, 12) : "";
}

// A paste's row summarized. `_identity` is for the caller's owner totals and
// must not leave the Worker.
export async function pasteReport(env, hex) {
  const cell = byId(env.PASTES, hex);
  const roomPage = await image(cell, "?start=roomAllocated&limit=1");
  const allocated = roomPage.kv.find(([k]) => k === "roomAllocated")?.[1] ?? 0;
  // operatorrow, not get: get withholds a quarantined paste's row.
  const got = await cellJSON(cell, "/paste/operatorrow");
  if (!got) {
    return { id: hex, row: false, roomAllocatedBytes: allocated };
  }
  const row = got.row;
  const files = Object.entries(row.manifest?.Files ?? {});
  if (files.length === 0 && row.manifest?.Root) {
    files.push(["", row.manifest.Root]);
  }
  const extensions = {};
  const contentTypes = {};
  const probe = [];
  const served = [];
  let fileBytes = 0;
  for (const [name, entry] of files) {
    const type = String(entry.ContentType ?? "");
    if (/html|javascript/.test(type) && probe.length < PROBE_MAX) probe.push(name);
    if (name && served.length < FILES_MAX) served.push(name);
    if (name) bump(extensions, extensionOf(name) || "(none)");
    bump(contentTypes, type.split(";")[0] || "(none)");
    fileBytes += entry.DecodedSize ?? entry.Size ?? 0;
  }
  return {
    id: hex, row: true, slug: row.slug, kind: row.kind, status: row.status, quarantined: Boolean(got.quarantine),
    owner: row.identity ? await shortHash(row.identity) : null,
    _identity: row.identity ?? null,
    createdAt: row.createdAt ?? null, updatedAt: row.updatedAt ?? null,
    size: row.size ?? null, fileCount: files.length, fileBytes,
    extensions, contentTypes, roomAllocatedBytes: allocated, _probe: probe,
    // The served version, hashed: a pin or a rollback changes it, not updatedAt.
    served: row.uploadId ? await shortHash(row.uploadId) : null,
    _files: served,
  };
}

// Each owner's quota use, keyed by the owner's hash.
export async function ownerTotals(env, identities) {
  const owners = {};
  for (const identity of new Set(identities)) {
    const res = await byName(env.IDENTITY, identity).fetch(`https://cell/identity/bytes?scope=${encodeURIComponent(identity)}`);
    const body = res.ok ? await res.json() : null;
    owners[await shortHash(identity)] = body ? { bytes: body.bytes, roomBytes: body.roomBytes ?? 0 } : { error: res.status };
  }
  return owners;
}

// A Room cell's image and its document, in the single-document layout or the
// legacy keys it is assembled from. doc is null for a cell holding no room.
async function readRoom(env, hex) {
  const page = await image(byId(env.ROOMS, hex));
  const map = new Map(page.kv);
  const meta = map.get("meta");
  const doc = map.get("state") ?? (meta ? { meta, kv: map.get("kv") ?? {}, bytes: map.get("bytes") ?? 0, seq: map.get("seq") ?? 0 } : null);
  return { entries: page.kv.length, alarm: page.alarm, push: map.get("push"), doc: doc?.meta?.appSlug ? doc : null };
}

function fromBase64(value) {
  if (typeof value !== "string") {
    return new Uint8Array();
  }
  try {
    const bin = atob(value);
    return Uint8Array.from(bin, (c) => c.charCodeAt(0));
  } catch {
    return new Uint8Array();
  }
}

const toHex = (bytes) => [...bytes].map((b) => b.toString(16).padStart(2, "0")).join("");
const startsWith = (bytes, ...signature) => signature.every((v, i) => bytes[i] === v);

// A coarse class from a value's first bytes.
function magicClass(b) {
  if (b.length === 0) return "empty";
  if (startsWith(b, 0x25, 0x50, 0x44, 0x46)) return "pdf";
  if (startsWith(b, 0x89, 0x50, 0x4e, 0x47) || startsWith(b, 0xff, 0xd8, 0xff) || startsWith(b, 0x47, 0x49, 0x46, 0x38)
    || (startsWith(b, 0x52, 0x49, 0x46, 0x46) && startsWith(b.subarray(8), 0x57, 0x45, 0x42, 0x50))) return "image";
  if (startsWith(b, 0x50, 0x4b, 0x03, 0x04) || startsWith(b, 0x1f, 0x8b) || startsWith(b, 0x37, 0x7a, 0xbc, 0xaf)
    || startsWith(b, 0x52, 0x61, 0x72, 0x21) || startsWith(b, 0x28, 0xb5, 0x2f, 0xfd)) return "archive";
  if (startsWith(b, 0x4d, 0x5a) || startsWith(b, 0x7f, 0x45, 0x4c, 0x46) || startsWith(b, 0xcf, 0xfa, 0xed, 0xfe)
    || startsWith(b, 0xfe, 0xed, 0xfa) || startsWith(b, 0x23, 0x21)) return "executable";
  if (startsWith(b, 0x49, 0x44, 0x33) || startsWith(b, 0x66, 0x4c, 0x61, 0x43) || startsWith(b, 0x4f, 0x67, 0x67, 0x53)
    || startsWith(b, 0x1a, 0x45, 0xdf, 0xa3) || startsWith(b.subarray(4), 0x66, 0x74, 0x79, 0x70)) return "media";
  const head = b.subarray(0, 64);
  if (head.every((c) => c === 9 || c === 10 || c === 13 || (c >= 32 && c !== 127))) {
    return head[0] === 0x7b || head[0] === 0x5b ? "json" : "text";
  }
  try {
    new TextDecoder("utf-8", { fatal: true, ignoreBOM: false }).decode(head.subarray(0, Math.max(0, head.length - 3)));
    return "text";
  } catch {
    return "other-binary";
  }
}

const sizeBucket = (n) => SIZE_BUCKETS.find(([limit]) => n < limit)?.[1] ?? ">=256K";

function keyShape(key) {
  if (key.startsWith("_")) return "meta";
  if (UUID.test(key)) return "uuid";
  if (/^[a-z_-]{0,8}\d+$/i.test(key)) return "numbered";
  return "named";
}

const redact = (v) => (typeof v === "string" ? v.replace(ROOM_ID, "<room>") : v);

// A room's push state: what it would send and to how many devices. Endpoints
// and their keys identify devices and are not read out.
function pushOf(push) {
  if (!push) return null;
  const items = (push.schedule?.items ?? []).map((item) =>
    Object.fromEntries(ITEM_FIELDS.filter((f) => item[f] !== undefined).map((f) => [f, redact(item[f])])));
  return { subscriptions: push.subscriptions?.length ?? 0, scheduledAt: push.scheduledAt ?? null, tz: push.schedule?.tz ?? null, items };
}

// A room's sizes and shapes, no values. `_roomId` is the room's access key,
// for the tool's room index check.
export async function roomReport(env, hex) {
  const { entries, alarm, push, doc } = await readRoom(env, hex);
  if (!doc) {
    return { id: hex, room: false, entries };
  }
  const { appSlug, id } = doc.meta;
  const valueSizes = {};
  const magic = {};
  const keyShapes = {};
  let largestValue = 0;
  let valuesOver64K = 0;
  for (const [key, value] of Object.entries(doc.kv ?? {})) {
    const n = typeof value === "string" ? Math.floor((value.replace(/=+$/, "").length * 3) / 4) : 0;
    bump(valueSizes, sizeBucket(n));
    bump(magic, typeof value === "string" ? magicClass(fromBase64(value.slice(0, 96))) : "other-binary");
    bump(keyShapes, keyShape(key));
    largestValue = Math.max(largestValue, n);
    if (n > 64 * 1024) valuesOver64K++;
  }
  const schedule = pushOf(push);
  return {
    id: hex, room: true, app: appSlug, roomHash: await shortHash(id),
    namedCorrectly: env.ROOMS.idFromName(`${appSlug}|${id}`).toString() === hex,
    _roomId: id,
    createdAt: doc.meta.createdAt ?? null, updatedAt: doc.meta.updatedAt ?? null,
    keys: Object.keys(doc.kv ?? {}).length, bytes: doc.bytes ?? 0, seq: doc.seq ?? 0,
    scheduledAt: schedule?.scheduledAt ?? null, pushItems: schedule?.items.length ?? 0,
    alarm: alarm !== null, valueSizes, largestValue, valuesOver64K, magic, keyShapes,
  };
}

export async function roomPush(env, hex) {
  const { push, doc } = await readRoom(env, hex);
  if (!doc) {
    return { id: hex, room: false };
  }
  return { id: hex, room: true, app: doc.meta.appSlug, roomHash: await shortHash(doc.meta.id), push: pushOf(push) };
}

// One value for review: text whole up to a cap, an image whole up to a cap,
// any other bytes by their head.
function sampleValue(key, b64) {
  const bytes = fromBase64(b64);
  const cls = magicClass(bytes.subarray(0, 64));
  const out = { key, size: bytes.length, class: cls, index: INDEX_KEY.test(key) };
  if (cls === "text" || cls === "json") {
    out.text = new TextDecoder("utf-8", { fatal: false, ignoreBOM: false }).decode(bytes.subarray(0, SAMPLE_TEXT_MAX));
    out.truncated = bytes.length > SAMPLE_TEXT_MAX;
  } else if (cls === "image" && bytes.length <= SAMPLE_IMAGE_MAX) {
    out.base64 = b64;
  } else {
    out.head = toHex(bytes.subarray(0, SAMPLE_BINARY_HEAD));
  }
  return out;
}

// Whether a room key can be the body a bodyKey names on some date.
function namedBy(key, bodyKey) {
  const parts = bodyKey.split("{date}").map((p) => p.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
  return new RegExp(`^${parts.join("\\d{4}-\\d{2}-\\d{2}")}$`).test(key);
}

export async function roomSample(env, hex) {
  const { push, doc } = await readRoom(env, hex);
  if (!doc) {
    return { id: hex, room: false };
  }
  // One value per schedule item, so a consumer's caps drop whole items. A KV
  // key cannot start with `push/`, so none can collide.
  const schedule = pushOf(push);
  const items = (schedule?.items ?? []).map((item) => {
    const text = JSON.stringify({ notification: item, tz: schedule?.tz, devices: schedule?.subscriptions });
    return { key: `push/schedule/${item.id}`, size: text.length, class: "json", index: true, text, truncated: false };
  });
  // Matched against the keys as stored, so unredacted.
  const bodies = (push?.schedule?.items ?? []).flatMap((item) => (item.bodyKey ? [item.bodyKey] : []));
  const values = Object.entries(doc.kv ?? {}).map(([key, b64]) => {
    const value = sampleValue(key, b64);
    return bodies.some((b) => namedBy(key, b)) ? { ...value, index: true } : value;
  });
  return {
    id: hex, room: true, app: doc.meta.appSlug, roomHash: await shortHash(doc.meta.id),
    updatedAt: doc.meta.updatedAt ?? null, values: [...items, ...values],
  };
}

// A slug's owner: its other slugs, and the subnets its key was admitted from
// with what each subnet cell still holds for it. The answer names the key.
export async function ownerTrace(env, slug) {
  // operatorrow, not get: get withholds a quarantined paste's row.
  const paste = await cellJSON(byName(env.PASTES, slug), "/paste/operatorrow");
  if (!paste) {
    return { slug, error: "paste 404" };
  }
  const identity = paste.row.identity;
  if (!identity) {
    return { slug, error: "anonymous row" };
  }
  const owner = await wholeImage(byName(env.IDENTITY, identity));
  const known = Object.entries(owner.get("subnets") ?? {});
  const subnets = [];
  for (const [cidr, notedAt] of known.slice(0, TRACE_SUBNETS_MAX)) {
    const rows = (await wholeImage(byName(env.SUBNETS, cidr))).get("rows") ?? {};
    subnets.push({ cidr, notedAt, keyFirstSeen: rows[identity] ?? null, otherKeys: Object.keys(rows).length - (identity in rows ? 1 : 0) });
  }
  return {
    slug, identity, quarantined: Boolean(paste.quarantine), createdAt: paste.row.createdAt ?? null,
    firstSeen: owner.get("firstSeen") ?? null,
    slugs: Object.entries(owner.get("entries") ?? {}).map(([s, e]) => ({ slug: s, kind: e.kind ?? null, at: e.at ?? null, size: e.size ?? null })),
    subnetCount: known.length, subnets,
  };
}
