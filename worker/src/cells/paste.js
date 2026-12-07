import { notePublish, noteRoomCreated } from "../activity.js";
import { b64url, generateKeyPair } from "../solid/jose.js";
import { ECDSA_P256, PUSH_APP_DAILY_CAP, VAPID_KEY, VAPID_TTL_MS, httpsOrigin, rawPoint, signVapid } from "../push.js";
import { decodeServedManifest, manifestObjects, resolveRead } from "../read.js";
import { noteChange } from "./feed.js";
import { cellRoute } from "./image.js";
import { USER_QUOTA_BYTES } from "../rooms/policy.js";
import { DECIDE, DROP, PROJECT, advance, decisionEvent, nextPending, samePending, startPending } from "./artifact-saga.js";
import { dumpPaste, migratePaste, restorePaste } from "./legacy.js";
import { cellCall, dispatch, mutation, opOf, read, requireShape } from "./ops.js";
import { ARTIFACT_PENDING, ARTIFACT_RECEIPT_PREFIX, LEGACY_VERSIONS, chargeOf, createAbortKey, deleteInBatches, fence, isTooBig, isUploadId, latestLive, loadManifest, loadVersions, manifestKey, prefixOf, retryDelay, servedManifestOf, servedOf, splitLegacyVersions, uploadPrefix, versionKey, wholeRow, withUploadId } from "./records.js";

// The PASTE cell: one row, addressed by slug. Separate from the identity cell
// because a reader arrives holding a slug and does not know the owner, while
// the index reader holds an identity and does not know the slugs. No single
// cell can serve both, which is exactly why the create spans two and needs an
// intent to survive a crash between them.
export const PASTE_OPS = {
  get: read((self) => self.get()),
  versions: read((self) => self.listVersions()),
  resolve: read((self, _body, url) => self.resolve(url)),
  exists: read((self) => self.exists()),
  operatorrow: read((self) => self.operatorRow()),
  quarantine: mutation((self, body) => self.quarantine(body)),
  release: mutation((self) => self.release()),
  put: mutation((self, body) => self.put(body)),
  abortcreate: mutation((self, body) => self.abortCreate(body)),
  status: mutation((self, body) => self.setStatus(body)),
  rename: mutation((self, body) => self.rename(body)),
  roomcreated: mutation((self, body) => self.roomCreated(body)),
  roomtouched: mutation((self, body) => self.roomTouched(body)),
  roomremoved: mutation((self, body) => self.roomRemoved(body)),
  roomindex: read((self, _body, url) => self.roomIndex(url)),
  roomindexadd: mutation((self, body) => self.roomIndexAdd(body)),
  roomindexdrop: mutation((self, body) => self.roomIndexDrop(body)),
  roompolicy: read((self) => self.roomPolicy()),
  roomcounts: mutation((self, _body, url) => self.roomCounts(url), { body: false }),
  roompreflight: mutation((self, body) => self.roomPreflight(body)),
  roomdecide: mutation((self, body) => self.roomDecide(body)),
  roomchargesync: mutation((self) => self.roomChargeSync()),
  legacy: read((self) => dumpPaste(self.state.storage).then((r) => Response.json(r))),
  migrate: mutation((self) => migratePaste(self.state.storage).then((r) => Response.json(r)), { body: false }),
  restore: mutation((self) => restorePaste(self.state.storage).then((r) => Response.json(r)), { body: false }),
  remove: mutation((self, body) => self.remove(body)),
  append: mutation((self, body) => self.append(body)),
  delversion: mutation((self, body) => self.deleteVersion(body)),
  head: read((self) => self.head()),
  pin: mutation((self, body) => self.pin(body)),
  pushkey: mutation((self) => self.pushKey(), { body: false }),
  pushsign: mutation((self, body) => self.pushSign(body)),
  pushgrant: mutation((self, body) => self.pushGrant(body)),
};

// Every room of the app: roomIndex:<room UUID> -> { createdAt, touchedAt }
// (docs/SPEC.md "Change feed and room index").
const ROOM_INDEX = "roomIndex:";
const ROOM_INDEX_PAGE = 1000;
// The feed hears of an app's room activity at most this often.
const FEED_ROOMS_EVERY_MS = 10 * 60 * 1000;

// What a reader of the row or its quarantine could see change.
function rowStamp(row, quarantine) {
  if (!row) {
    return quarantine ? "q" : "";
  }
  return JSON.stringify([row.generation, row.updatedAt, row.status, row.size, row.uploadId, row.name, row.kind,
    row.pinned ?? null, quarantine?.at ?? null]);
}

export class Paste {
  constructor(state, env) {
    this.state = state;
    this.env = env;
    this.now = () => Date.now();
  }

  async fetch(request) {
    const cell = await cellRoute(this.state, request);
    if (cell) {
      this.served = null;
      return cell;
    }
    const slug = new URL(request.url).searchParams.get("slug");
    // Every caller names the cell's slug in the query; the room index needs it
    // for feed entries, which a room op's body does not carry.
    if (slug) {
      this.slug = slug;
    }
    const work = async () => (await dispatch(this, PASTE_OPS, request))
      ?? new Response("unknown op\n", { status: 404 });
    // A read changes nothing a reader could see, so it skips the two row
    // reads that noticing a change costs: a read stays one read of the row.
    if (opOf(PASTE_OPS, request)?.mutating === false) {
      return work();
    }
    // Anything that may write drops the decoded manifest, before and after:
    // a read only ever uses one decoded from the row as it now stands.
    this.served = null;
    try {
      return await this.noticed(slug, work);
    } finally {
      this.served = null;
    }
  }

  // The row's manifest, decoded once and kept for the reads that follow: the
  // decoding costs time in proportion to the site's file count, and a site's
  // every file request passes through here. The stamp is a second guard: a
  // row that differs in any of its fields is decoded afresh.
  async servedManifest(row) {
    const stamp = JSON.stringify([row.generation, row.uploadId, row.updatedAt, row.pinnedVersion, row.servedVer]);
    if (this.served?.stamp !== stamp) {
      const manifest = decodeServedManifest(await servedManifestOf(this.state.storage, row));
      this.served = { stamp, manifest };
    }
    return this.served.manifest;
  }

  // Runs work and, when it changed the row or its quarantine, tells the feed.
  // The feed is best-effort: a stamp that cannot be read skips the note and
  // never fails the work.
  async noticed(slug, work) {
    const before = await this.stamp();
    const out = await work();
    const after = before && await this.stamp();
    if (after && after.stamp !== before.stamp) {
      this.tellFeed(before.slug ?? after.slug ?? slug, "paste");
    }
    return out;
  }

  async stamp() {
    try {
      const [row, quarantine] = await Promise.all(["row", "quarantine"].map((k) => this.state.storage.get(k)));
      return { stamp: rowStamp(row, quarantine), slug: row?.slug };
    } catch {
      return null;
    }
  }

  // Index entries touched at or after `since`, in key order, a page at a time.
  async roomIndex(url) {
    const since = Number(url.searchParams.get("since") ?? 0);
    const limit = Math.min(Number(url.searchParams.get("limit") ?? ROOM_INDEX_PAGE), ROOM_INDEX_PAGE);
    if (!Number.isSafeInteger(since) || since < 0 || !Number.isSafeInteger(limit) || limit < 1) {
      return Response.json({ error: "invalid-page" }, { status: 400 });
    }
    const start = url.searchParams.get("start") ?? ROOM_INDEX;
    const rows = await this.state.storage.list({ prefix: ROOM_INDEX, start, limit: limit + 1 });
    const rooms = [];
    let next = null;
    let seen = 0;
    for (const [key, entry] of rows) {
      if (seen === limit) {
        next = key;
        break;
      }
      seen++;
      if ((entry.touchedAt ?? 0) >= since) {
        rooms.push({ room: key.slice(ROOM_INDEX.length), ...entry });
      }
    }
    return Response.json({ rooms, next });
  }

  // Backfill: adds rooms the index lacks and leaves present ones alone, so a
  // repeat or an interrupted run is harmless.
  async roomIndexAdd(body) {
    if (!Array.isArray(body?.rooms) || body.rooms.length > ROOM_INDEX_PAGE ||
        !body.rooms.every((r) => typeof r?.room === "string" && r.room !== "")) {
      return Response.json({ error: "invalid-rooms" }, { status: 400 });
    }
    const keys = body.rooms.map((r) => ROOM_INDEX + r.room);
    const present = await this.state.storage.get(keys);
    const adds = {};
    body.rooms.forEach((r, i) => {
      if (!present.has(keys[i])) {
        adds[keys[i]] = { createdAt: r.createdAt ?? null, touchedAt: r.touchedAt ?? r.createdAt ?? null };
      }
    });
    if (Object.keys(adds).length > 0) {
      await this.state.storage.put(adds);
    }
    return Response.json({ added: Object.keys(adds).length, present: present.size });
  }

  // Removes index entries only: the rooms, their documents and their bytes are
  // untouched.
  async roomIndexDrop(body) {
    if (!Array.isArray(body?.rooms) || body.rooms.length > ROOM_INDEX_PAGE ||
        !body.rooms.every((r) => typeof r === "string" && r !== "")) {
      return Response.json({ error: "invalid-rooms" }, { status: 400 });
    }
    const keys = body.rooms.map((r) => ROOM_INDEX + r);
    const present = await this.state.storage.get(keys);
    if (present.size > 0) {
      await this.state.storage.delete([...present.keys()]);
    }
    return Response.json({ dropped: present.size });
  }

  // Stamps a room as touched now and, at most every FEED_ROOMS_EVERY_MS, tells
  // the feed the app's rooms moved.
  async touchRoom(room, createdAt) {
    const storage = this.state.storage;
    const now = this.now();
    const key = ROOM_INDEX + room;
    const [entry, told] = await Promise.all([storage.get(key), storage.get("feedRoomsAt")]);
    /** @type {Record<string, unknown>} */
    const writes = { [key]: { createdAt: entry?.createdAt ?? createdAt ?? now, touchedAt: now } };
    const tell = !told || now - told >= FEED_ROOMS_EVERY_MS;
    if (tell) {
      writes.feedRoomsAt = now;
    }
    await storage.put(writes);
    if (tell) {
      this.tellFeed(this.slug, "rooms");
    }
  }

  // A change to a room that moves no bytes but must reach the operator's scan.
  async roomTouched(body) {
    await this.touchRoom(body.room, body.createdAt);
    return Response.json({});
  }

  // The feed is one cell for the deployment, so no write waits on it: the
  // note goes out after the answer, and noteChange never throws.
  tellFeed(slug, kind) {
    const note = noteChange(this.env, slug, kind);
    this.state.waitUntil?.(note);
  }

  async put(body) {
    if (!requireShape(body, { generation: "string" })) {
      return Response.json({ error: "missing-generation" }, { status: 400 });
    }
    if (!requireShape(body, { fingerprint: "string" }) || !body.row) {
      return Response.json({ error: "missing-create-fingerprint" }, { status: 400 });
    }
    if (!isUploadId(body.row.uploadId)) {
      return Response.json({ error: "invalid-upload-id" }, { status: 400 });
    }
    try {
      return await this.putRow(body);
    } catch (error) {
      // A manifest past what one stored value holds: nothing was written, and
      // the caller hears a refusal it can name, as an append would.
      if (!isTooBig(error)) {
        throw error;
      }
      return Response.json({ error: "version-too-large" }, { status: 413 });
    }
  }

  putRow(body) {
    return this.state.storage.transaction(async (tx) => {
      // The slug namespace is global, and this cell IS the slug, so uniqueness is
      // enforced here or nowhere: an unconditional write would let a second
      // upload silently clobber the first owner's paste.
      const existing = await tx.get("row");
      if (existing) {
        if (existing.generation === body.generation) {
          const fingerprint = await tx.get("createFingerprint");
          if (fingerprint === body.fingerprint) {
            return new Response(null, { status: 204 });
          }
          return Response.json({ error: "create-mismatch" }, { status: 409 });
        }
        return Response.json({ error: "slug-taken" }, { status: 409 });
      }
      if (await tx.get(createAbortKey(body.generation))) {
        return Response.json({ error: "create-aborted" }, { status: 409 });
      }
      if (await tx.get("artifactTombstone")) {
        return Response.json({ error: "slug-taken" }, { status: 409 });
      }
      // Not part of the row; a caller may still send it.
      delete body.row.contentSha;
      body.row.generation = body.generation;
      body.row.accountingVersion = 0;
      body.row.servedVer = 1;
      // The manifest is stored under its version, not in the row.
      const { manifest, ...row } = body.row;
      // v1 is SEEDED as a version rather than living only on the row, so no
      // reader special-cases it. An earlier incarnation's history is cleared.
      const stale = [LEGACY_VERSIONS];
      const staleMaxVer = (await tx.get("maxVer")) ?? 0;
      for (let ver = 1; ver <= staleMaxVer; ver++) {
        stale.push(versionKey(ver), manifestKey(ver));
      }
      await deleteInBatches(tx, stale);
      const updates = new Map([
        ["row", row],
        ["createFingerprint", body.fingerprint],
        [versionKey(1), withUploadId({
          ver: 1, kind: body.row.kind, size: body.row.size,
          createdAt: body.row.createdAt, deleted: false,
        }, body.row.uploadId)],
        ["maxVer", 1],
      ]);
      if (manifest) {
        updates.set(manifestKey(1), manifest);
      }
      await tx.put(Object.fromEntries(updates));
      if (body.row.status === "ready") {
        notePublish(this.env, this.state, body.row.identity, body.row.kind);
      }
      return new Response(null, { status: 204 });
    });
  }

  async abortCreate(body) {
    if (!requireShape(body, { generation: "string" })) {
      return Response.json({ error: "missing-generation" }, { status: 400 });
    }
    return this.state.storage.transaction(async (tx) => {
      const row = await tx.get("row");
      if (row?.generation === body.generation) {
        return Response.json({
          present: true,
          row: await wholeRow(tx, row),
          fingerprint: (await tx.get("createFingerprint")) ?? "",
        });
      }
      await tx.put(createAbortKey(body.generation), true);
      return Response.json({ present: false });
    });
  }

  // --- app-scoped room accounting -------------------------------------------
  //
  // Rooms belong to an app, and the app slug IS this cell, so the creation
  // ledger and the per-app byte total live here rather than in any room. A room
  // cannot answer "how many rooms did this subnet just create" without seeing
  // its siblings, and cells cannot see each other.
  //
  // This works on a cell with NO row: an app's rooms are not gated on the app
  // having been deployed yet.

  async roomCreated(body) {
    await this.touchRoom(body.id, body.at);
    const ledger = (await this.state.storage.get("roomLedger")) ?? [];
    if (!ledger.some((entry) => entry.id === body.id)) {
      const entry = { id: body.id, subnet: body.subnet, at: body.at };
      // The creating client's address, when the caller sent one.
      if (typeof body.addr === "string" && body.addr !== "" && body.addr.length <= 64) {
        entry.addr = body.addr;
      }
      ledger.push(entry);
      const writes = { roomLedger: ledger };
      // Only a room being created for the first time adds to the lifetime
      // count; a create replayed onto an existing room does not.
      if (body.fresh) {
        writes.roomTotal = (await this.roomTotal()) + 1;
      }
      await this.state.storage.put(writes);
      if (body.fresh) {
        noteRoomCreated(this.env, this.state);
      }
    }
    return new Response(null, { status: 204 });
  }

  // Whether the app's owner is protected, so its rooms skip the default room
  // rules. Listed as in HOSTTHIS_PROTECTED_OWNERS: full fingerprints or
  // 16-hex owner hashes. An app with no live row is not protected.
  async roomPolicy() {
    const row = await this.state.storage.get("row");
    // A quarantined app's rooms are hidden with it (docs/SPEC.md "Quarantine").
    const quarantined = (await this.state.storage.get("quarantine")) !== undefined;
    const items = String(this.env?.HOSTTHIS_PROTECTED_OWNERS ?? "").split(",").map((s) => s.trim()).filter(Boolean);
    if (!row?.identity || items.length === 0) {
      return Response.json({ protected: false, quarantined });
    }
    const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(row.identity));
    const hash = [...new Uint8Array(digest)].slice(0, 8).map((b) => b.toString(16).padStart(2, "0")).join("");
    const fp = row.identity.replace(/^key:/, "");
    return Response.json({ protected: items.some((i) => i === hash || i.replace(/^key:/, "") === fp), quarantined });
  }

  // A room the operator removed stops counting toward the app's limit. Its
  // bytes were released before this call; the marker makes a repeat a no-op.
  async roomRemoved(body) {
    if (typeof body?.room !== "string" || body.room === "") {
      return Response.json({ error: "invalid-room" }, { status: 400 });
    }
    const marker = `roomGone:${body.room}`;
    if (await this.state.storage.get(marker)) {
      return Response.json({ counted: false });
    }
    const allocation = `roomAllocation:${body.room}`;
    const held = await this.state.storage.get(allocation);
    if (held && (held.allocated > 0 || held.target > 0)) {
      return Response.json({ error: "room-still-charged" }, { status: 409 });
    }
    const total = await this.roomTotal();
    await this.state.storage.transaction(async (tx) => {
      await tx.put({ roomTotal: Math.max(0, total - 1), [marker]: true });
      await tx.delete([allocation, ROOM_INDEX + body.room]);
    });
    return Response.json({ counted: true });
  }

  // Rooms this app has ever created, less those the operator removed. An app older
  // than the counter starts from its rooms that hold bytes, which leaves out
  // only rooms that never stored a value.
  async roomTotal() {
    const total = await this.state.storage.get("roomTotal");
    if (total !== undefined) {
      return total;
    }
    return (await this.state.storage.list({ prefix: "roomAllocation:" })).size;
  }

  // Counts and PRUNES in one pass: rows past the window are dropped as they are
  // walked, so the ledger stays bounded by recent activity with no background
  // sweep. Nothing reads a dropped row - it is outside every window a caller
  // can ask about.
  async roomCounts(url) {
    const now = Number(url.searchParams.get("now"));
    const windowMs = Number(url.searchParams.get("window"));
    const subnet = url.searchParams.get("subnet");
    const ledger = (await this.state.storage.get("roomLedger")) ?? [];
    const live = ledger.filter((e) => now - e.at < windowMs);
    if (live.length !== ledger.length) {
      await this.state.storage.put("roomLedger", live);
    }
    return Response.json({
      perSubnet: live.filter((e) => e.subnet === subnet).length,
      perApp: live.length,
    });
  }

  async vapidKeys() {
    let keys = await this.state.storage.get(VAPID_KEY);
    if (!keys) {
      const pair = await generateKeyPair(ECDSA_P256, ["sign", "verify"]);
      keys = {
        privateJwk: await crypto.subtle.exportKey("jwk", pair.privateKey),
        publicKey: b64url(await rawPoint(pair.publicKey)),
      };
      await this.state.storage.put(VAPID_KEY, keys);
    }
    return keys;
  }

  async pushKey() {
    return Response.json({ key: (await this.vapidKeys()).publicKey });
  }

  // Grants up to body.n sends of the app's allowance for this UTC day.
  async pushGrant(body) {
    const day = new Date(this.now()).toISOString().slice(0, 10);
    const held = await this.state.storage.get("pushDay");
    const record = held?.day === day ? held : { day, sent: 0, told: false };
    const granted = Math.max(0, Math.min(body.n, PUSH_APP_DAILY_CAP - record.sent));
    if (granted < body.n && !record.told) {
      console.warn(`warn: push ceiling reached: ${this.slug}`);
    }
    await this.state.storage.put("pushDay", {
      day, sent: record.sent + granted, told: record.told || granted < body.n,
    });
    return Response.json({ granted });
  }

  // Signs for one push-service origin; the private key never leaves the cell.
  async pushSign(body) {
    const aud = httpsOrigin(body?.aud);
    if (!aud) {
      return Response.json({ error: "invalid-aud" }, { status: 400 });
    }
    if (body.sub !== undefined && typeof body.sub !== "string") {
      return Response.json({ error: "invalid-sub" }, { status: 400 });
    }
    const keys = await this.vapidKeys();
    const privateKey = await crypto.subtle.importKey("jwk", keys.privateJwk, ECDSA_P256, false, ["sign"]);
    const now = body.now ?? Date.now();
    const claims = { aud, exp: Math.floor((now + VAPID_TTL_MS) / 1000) };
    if (body.sub) {
      claims.sub = body.sub;
    }
    return Response.json({ token: await signVapid(privateKey, claims), key: keys.publicKey });
  }

  async roomPreflight(body) {
    const total = (await this.state.storage.get("roomAllocated")) ?? 0;
    if (body.appCap > 0 && total >= body.appCap) {
      return Response.json({ error: "app-full", total }, { status: 507 });
    }
    if (body.roomLimit > 0 && (await this.roomTotal()) >= body.roomLimit) {
      return Response.json({ error: "app-full", total }, { status: 507 });
    }
    return Response.json({ total });
  }

  // A room's byte decision against the app's ceiling and, when it raises the
  // app's total, its owner's quota (docs/SPEC.md "Room storage"). One decision
  // at a time: the owner charge is a round trip that must not interleave.
  async roomDecide(body) {
    if (!requireShape(body, { version: "posint", targetBytes: "uint" })) {
      return Response.json({ error: "invalid-budget-decision" }, { status: 400 });
    }
    return this.state.blockConcurrencyWhile(async () => {
      const storage = this.state.storage;
      const key = `roomAllocation:${body.room}`;
      const current = (await storage.get(key)) ?? { version: 0, allocated: 0, target: 0 };
      const total = (await storage.get("roomAllocated")) ?? 0;
      const decision = fence(current, total, body.version, body.targetBytes, body.appCap);
      if (!decision.record) {
        return Response.json(decision.body, { status: decision.status });
      }
      // Growth is charged only while room ceilings are enforced (appCap 0 is
      // none); a shrink, which rooms send without a ceiling, releases whatever
      // charge the owner holds.
      const changed = decision.body.granted && decision.nextTotal !== total;
      const moves = changed && (decision.nextTotal > total
        ? body.appCap > 0
        : (await storage.get("roomOwnerCharge")) !== undefined);
      const owner = moves ? await this.settleRoomOwner(body.app) : { identity: null };
      if (owner.unavailable) {
        return Response.json({ error: "owner-charge-unavailable" }, { status: 502 });
      }
      const refuse = async (error) => {
        await storage.put(key, { version: body.version, allocated: current.allocated, target: body.targetBytes });
        return Response.json({ granted: false, version: body.version, allocated: current.allocated, total, error }, { status: 507 });
      };
      const grows = moves && decision.nextTotal > total;
      if (grows && owner.identity) {
        const charged = await this.chargeRoomOwner(owner, decision.nextTotal);
        if (charged === "unavailable") {
          return Response.json({ error: "owner-charge-unavailable" }, { status: 502 });
        }
        if (charged === "refused") {
          return refuse("owner-over-quota");
        }
      }
      const updates = new Map([[key, decision.record]]);
      if (decision.body.granted && decision.nextTotal !== total) {
        updates.set("roomAllocated", decision.nextTotal);
      }
      await storage.put(Object.fromEntries(updates));
      if (decision.body.granted) {
        await this.touchRoom(body.room);
      }
      if (decision.body.granted && decision.nextTotal < total && owner.identity) {
        // A failed release leaves the owner over-charged until the next decision
        // settles it, which the accounting allows.
        await this.chargeRoomOwner(owner, decision.nextTotal);
      }
      return Response.json(decision.body, { status: decision.status });
    });
  }

  // Seeds or refreshes the owner charge with no cap: bytes that predate the
  // owner quota, and an operator's repair.
  async roomChargeSync() {
    return this.state.blockConcurrencyWhile(async () => {
      const owner = await this.settleRoomOwner();
      if (owner.unavailable) {
        return Response.json({ error: "owner-charge-unavailable" }, { status: 502 });
      }
      return Response.json({
        owner: owner.identity !== null, roomAllocated: (await this.state.storage.get("roomAllocated")) ?? 0,
        charge: (await this.state.storage.get("roomOwnerCharge")) ?? null,
      });
    });
  }

  // Brings `roomOwnerCharge` in line with the row's owner and the committed
  // app total: replays an unsettled charge, seeds a first one, moves it on a
  // re-mint, and lowers an over-charge. Answers { identity, slug, charge } or
  // { unavailable } when the owner's cell could not be reached.
  async settleRoomOwner(appSlug) {
    const storage = this.state.storage;
    const row = await storage.get("row");
    const slug = row?.slug ?? appSlug ?? this.state.id?.name;
    let charge = (await storage.get("roomOwnerCharge")) ?? null;
    // A deleted app's rooms stay charged to its last owner; a slug that never
    // had one is bounded by the app ceiling alone.
    const identity = row?.identity ?? charge?.owner ?? null;
    const total = (await storage.get("roomAllocated")) ?? 0;
    if (!identity || !slug) {
      return { identity: null, slug, charge };
    }
    try {
      if (charge && charge.owner !== identity) {
        if (!await this.seedRoomOwner(charge.owner, slug, 0)) {
          return { unavailable: true };
        }
        charge = null;
      }
      if (charge && !charge.settled) {
        const res = await this.identityCall(identity, "roomcharge", {
          slug, version: charge.version, target: charge.target, userCap: USER_QUOTA_BYTES,
        });
        const answer = await res.json();
        if (res.status === 200 || res.status === 507) {
          charge = { ...charge, target: answer.allocated, settled: true };
          await storage.put("roomOwnerCharge", charge);
        } else if (res.status === 409) {
          charge = null;
        } else {
          return { unavailable: true };
        }
      }
      if (!charge) {
        const version = await this.seedRoomOwner(identity, slug, total);
        if (!version) {
          return { unavailable: true };
        }
        charge = { owner: identity, version, target: total, settled: true };
        await storage.put("roomOwnerCharge", charge);
      }
    } catch {
      return { unavailable: true };
    }
    const settled = { identity, slug, charge };
    if (charge.target > total && await this.chargeRoomOwner(settled, total) === "unavailable") {
      return { unavailable: true };
    }
    return settled;
  }

  // The new version of a seeded charge, or 0 when the owner's cell failed.
  async seedRoomOwner(identity, slug, target) {
    const res = await this.identityCall(identity, "roomcharge", { slug, seed: true, target });
    if (res.status !== 200) {
      await res.body?.cancel();
      return 0;
    }
    return (await res.json()).version;
  }

  // Moves the owner charge to target at the next version, recording it
  // unsettled first so a lost answer is replayed: "granted", "refused" or
  // "unavailable".
  async chargeRoomOwner(owner, target) {
    const storage = this.state.storage;
    const next = { owner: owner.identity, version: owner.charge.version + 1, target, settled: false };
    await storage.put("roomOwnerCharge", next);
    owner.charge = next;
    let res;
    let answer;
    try {
      res = await this.identityCall(owner.identity, "roomcharge", {
        slug: owner.slug, version: next.version, target, userCap: USER_QUOTA_BYTES,
      });
      answer = await res.json();
    } catch {
      return "unavailable";
    }
    if (res.status !== 200 && res.status !== 507) {
      return "unavailable";
    }
    owner.charge = { ...next, target: answer.allocated, settled: true };
    await storage.put("roomOwnerCharge", owner.charge);
    return answer.granted ? "granted" : "refused";
  }

  async get() {
    const row = await this.state.storage.get("row");
    if (!row) {
      return new Response("not found\n", { status: 404 });
    }
    // Not 404: a caller taking the slug for absent would heal its owner's
    // listing entry away while the row still exists.
    if (await this.state.storage.get("quarantine")) {
      return Response.json({ error: "quarantined", identity: row.identity }, { status: 451 });
    }
    return Response.json(await wholeRow(this.state.storage, row));
  }

  // The row and any quarantine record, for operator tools: the takedown of a
  // quarantined slug needs the row its get withholds.
  async operatorRow() {
    const [row, quarantine] = await Promise.all(["row", "quarantine"].map((k) => this.state.storage.get(k)));
    if (!row) {
      return new Response("not found\n", { status: 404 });
    }
    return Response.json({ row: await wholeRow(this.state.storage, row), quarantine: quarantine ?? null });
  }

  // A quarantined slug keeps its row, versions and bytes; only reads stop.
  // The first record stands, so a later quarantine cannot rewrite its reason.
  async quarantine(body) {
    const row = await this.state.storage.get("row");
    if (!row) {
      return Response.json({ error: "no-such-paste" }, { status: 404 });
    }
    const prior = await this.state.storage.get("quarantine");
    if (!prior) {
      await this.state.storage.put("quarantine", { reason: body.reason, actor: body.actor, at: body.at });
    }
    return Response.json({ identity: row.identity, already: Boolean(prior) });
  }

  async release() {
    const released = (await this.state.storage.get("quarantine")) !== undefined;
    if (released) {
      await this.state.storage.delete("quarantine");
    }
    return Response.json({ released });
  }

  // The rules run here, so neither a large manifest nor any other row field
  // leaves the cell: only the answer does (read.js).
  async resolve(url) {
    const path = url.searchParams.get("path");
    if (!path?.startsWith("/")) {
      return Response.json({ error: "invalid-path" }, { status: 400 });
    }
    const [row, quarantine] = await Promise.all(["row", "quarantine"].map((k) => this.state.storage.get(k)));
    const served = quarantine ? undefined : row;
    return Response.json(resolveRead(served, {
      path,
      manifest: served && await this.servedManifest(served),
      raw: url.searchParams.get("raw") === "1",
      files: url.searchParams.get("files") === "1",
    }));
  }

  // Presence, for routes that need no manifest.
  async exists() {
    const [row, quarantine] = await Promise.all(["row", "quarantine"].map((k) => this.state.storage.get(k)));
    return Response.json({ exists: row !== undefined && !quarantine });
  }

  requireGeneration(row, body) {
    if (row.generation !== body.generation) {
      return Response.json({ error: "generation-mismatch" }, { status: 409 });
    }
    return null;
  }

  // Guarded by owner and creation time, so a rename cannot land on a slug that
  // was deleted and re-minted by someone else in between.
  async rename(body) {
    const row = await this.state.storage.get("row");
    if (!row) {
      return Response.json({ changed: false, reason: "absent" });
    }
    if (row.identity !== body.identity || row.createdAt !== body.createdAt) {
      return Response.json({ changed: false, reason: "not-owner" });
    }
    row.name = body.name;
    if (!await this.queueProjection(row, ["name"])) {
      return Response.json({ changed: false, reason: "projection-unavailable" }, { status: 502 });
    }
    return Response.json({ changed: true });
  }

  identityCall(owner, op, body) {
    return cellCall(this.env.IDENTITY, owner, `/identity/${op}`, "scope", body);
  }

  receiptKey(generation, opId) {
    return `${ARTIFACT_RECEIPT_PREFIX}${generation}:${opId}`;
  }

  receiptResponse(receipt) {
    return Response.json(receipt.body, { status: receipt.status });
  }

  // A version written before reuse has no charge and shares nothing, so its
  // size is what it occupies.
  liveCharge(versions) {
    return versions.reduce((sum, version) => version.deleted ? sum : sum + chargeOf(version), 0);
  }

  // Backoff bounds the commits a stuck operation costs.
  async retryArtifactPending(result = { outcome: "unavailable" }) {
    await this.state.storage.transaction(async (tx) => {
      const pending = await tx.get(ARTIFACT_PENDING);
      if (!pending) {
        return;
      }
      const attempts = (pending.attempts ?? 0) + 1;
      await tx.put(ARTIFACT_PENDING, { ...pending, attempts });
      await tx.setAlarm(Date.now() + retryDelay(attempts));
    });
    return result;
  }

  artifactProjection(row, pending) {
    return {
      slug: pending.slug,
      generation: pending.generation,
      version: pending.version,
      servedSize: row.size ?? 0,
      status: row.status,
      kind: row.kind,
      name: row.name ?? "",
      latestVersion: pending.latestVersion,
      pinnedVersion: row.pinnedVersion ?? 0,
      updatedAt: row.updatedAt ?? row.createdAt ?? 0,
    };
  }

  async clearArtifactPending() {
    await this.state.storage.transaction(async (tx) => {
      await tx.delete(ARTIFACT_PENDING);
      await tx.deleteAlarm();
    });
  }

  // Runs the pending operation to its end or its next retry: asks the cell its
  // stage calls, turns the answer into an event, and performs the effect
  // nextPending names (artifact-saga.js).
  async resumeArtifactPending(rearm = false) {
    let pending = await this.state.storage.get(ARTIFACT_PENDING);
    if (!pending) {
      return { outcome: "complete" };
    }
    // Re-armed at the next backoff deadline, not now: a new deadline resets the
    // runtime's own retry state, so a handler killed mid-call would otherwise
    // fire again at once.
    if (rearm) {
      await this.state.storage.setAlarm(Date.now() + retryDelay((pending.attempts ?? 0) + 1));
    }
    for (;;) {
      const event = await this.artifactStageEvent(pending);
      const step = nextPending(pending, event);
      switch (step.effect) {
        case "retry":
          return this.retryArtifactPending({ outcome: step.outcome });
        case "settleAbsent":
          return (await this.settleAbsentArtifact(pending)) ? { outcome: "complete" } : this.retryArtifactPending();
        case "refuse":
          return this.refuseArtifact(pending);
        case "publish":
          try {
            await this.publishAppend(pending);
          } catch (error) {
            if (!isTooBig(error)) {
              throw error;
            }
            await this.abandonAppend(pending);
            return this.resumeArtifactPending();
          }
          break;
        case "advance":
          await this.state.storage.transaction(async (tx) => {
            const row = await tx.get("row");
            if (row) {
              row.accountingVersion = pending.version;
              await tx.put("row", row);
            }
            await tx.put(ARTIFACT_PENDING, advance(pending));
          });
          break;
        case "clear":
          await this.clearArtifactPending();
          return { outcome: step.outcome };
        case "finishDrop":
          await this.finishArtifactDrop(pending);
          return (await this.state.storage.get(ARTIFACT_PENDING))
            ? this.retryArtifactPending()
            : { outcome: step.outcome };
        default:
          throw new Error(`unknown artifact effect ${step.effect}`);
      }
      pending = await this.state.storage.get(ARTIFACT_PENDING);
      if (!pending) {
        return { outcome: "complete" };
      }
    }
  }

  // The event the pending operation's stage call produces.
  async artifactStageEvent(pending) {
    try {
      switch (pending.stage) {
        case DECIDE: {
          const response = await this.identityCall(pending.owner, "artifactdecide", {
            slug: pending.slug,
            generation: pending.generation,
            version: pending.version,
            target: pending.target,
            userCap: pending.userCap,
          });
          return decisionEvent(pending, response.status, await response.json());
        }
        case PROJECT: {
          const row = await this.state.storage.get("row");
          if (!row) {
            return "noRow";
          }
          const response = await this.identityCall(pending.owner, "artifactproject",
            this.artifactProjection(row, pending));
          return response.ok ? "projected" : "conflict";
        }
        case DROP: {
          const response = await this.identityCall(pending.owner, "artifactdrop", {
            slug: pending.slug,
            generation: pending.generation,
            version: pending.version,
          });
          return response.ok ? "dropped" : "conflict";
        }
        default:
          return "invalid";
      }
    } catch {
      return "unreachable";
    }
  }

  // Identity no longer lists the artifact, so a remove or fail finishes
  // without a drop. False when the cell moved on meanwhile.
  async settleAbsentArtifact(pending) {
    return this.state.storage.transaction(async (tx) => {
      if (!samePending(await tx.get(ARTIFACT_PENDING), pending, DECIDE)) {
        return false;
      }
      if (pending.kind === "remove") {
        const tombstone = await tx.get("artifactTombstone");
        if (!tombstone || tombstone.generation !== pending.generation) {
          return false;
        }
        await tx.delete("artifactTombstone");
        await this.clearIncarnation(tx, pending);
      } else {
        const row = await tx.get("row");
        if (row?.generation === pending.generation) {
          row.accountingVersion = pending.version;
          await tx.put("row", row);
        }
      }
      await tx.delete(ARTIFACT_PENDING);
      await tx.deleteAlarm();
      return true;
    });
  }

  async refuseArtifact(pending) {
    const receipt = { status: 507, body: { error: "over-quota" } };
    await this.state.storage.transaction(async (tx) => {
      const row = await tx.get("row");
      if (row) {
        row.accountingVersion = pending.version;
        await tx.put("row", row);
      }
      await tx.put(this.receiptKey(pending.generation, pending.opId), receipt);
      await tx.delete(ARTIFACT_PENDING);
      await tx.deleteAlarm();
    });
    return { outcome: "refused", receipt };
  }

  // A finished removal leaves no history: its versions, manifests (every file
  // path it served), create fingerprint and its generation's receipts go, all
  // but the removal's own, so a retried remove still reads its answer.
  async clearIncarnation(tx, pending) {
    const keep = this.receiptKey(pending.generation, pending.opId);
    const keys = [LEGACY_VERSIONS, "maxVer", "createFingerprint"];
    const maxVer = (await tx.get("maxVer")) ?? 0;
    for (let ver = 1; ver <= maxVer; ver++) {
      keys.push(versionKey(ver), manifestKey(ver));
    }
    const receipts = await tx.list({ prefix: `${ARTIFACT_RECEIPT_PREFIX}${pending.generation}:` });
    keys.push(...[...receipts.keys()].filter((key) => key !== keep));
    await deleteInBatches(tx, keys);
  }

  async finishArtifactDrop(pending) {
    await this.state.storage.transaction(async (tx) => {
      if (!samePending(await tx.get(ARTIFACT_PENDING), pending, DROP)) {
        return;
      }
      if (pending.kind === "remove") {
        const tombstone = await tx.get("artifactTombstone");
        if (!tombstone || tombstone.generation !== pending.generation) {
          return;
        }
        await tx.delete("artifactTombstone");
        await this.clearIncarnation(tx, pending);
      }
      await tx.delete(ARTIFACT_PENDING);
      await tx.deleteAlarm();
    });
  }

  async publishAppend(pending) {
    let published = false;
    await this.state.storage.transaction(async (tx) => {
      const current = await tx.get(ARTIFACT_PENDING);
      if (!samePending(current, pending, DECIDE)) {
        return;
      }
      published = true;
      await splitLegacyVersions(tx);
      const row = await tx.get("row");
      const { manifest, ...version } = pending.mutation;
      const versions = await loadVersions(tx);
      versions.push(version);
      row.updatedAt = version.createdAt ?? row.updatedAt;
      row.accountingVersion = pending.version;
      this.rollServed(row, versions);
      const receipt = {
        status: 200,
        body: {
          appended: true,
          ver: version.ver,
          wasPinned: pending.wasPinned,
          totalSize: pending.target,
        },
      };
      const updates = new Map([
        ["row", row],
        [versionKey(version.ver), version],
        ["maxVer", version.ver],
        [ARTIFACT_PENDING, advance(current)],
        [this.receiptKey(pending.generation, pending.opId), receipt],
      ]);
      if (manifest) {
        updates.set(manifestKey(version.ver), manifest);
      } else {
        await tx.delete(manifestKey(version.ver));
      }
      await tx.put(Object.fromEntries(updates));
    });
    if (published) {
      notePublish(this.env, this.state, pending.owner, pending.mutation.kind);
    }
  }

  // The grant already stands at pending.version, so the release is the next
  // version at the charge without this append.
  async abandonAppend(pending) {
    const latestVersion = (await this.state.storage.get("maxVer")) ?? 1;
    await this.state.storage.transaction(async (tx) => {
      const current = await tx.get(ARTIFACT_PENDING);
      if (!samePending(current, pending, DECIDE)) {
        return;
      }
      const { mutation, ...rest } = current;
      await tx.put(Object.fromEntries([
        [ARTIFACT_PENDING, {
          ...rest,
          kind: "abandon",
          version: current.version + 1,
          target: current.target - chargeOf(mutation),
          latestVersion,
          attempts: 0,
        }],
        [this.receiptKey(current.generation, current.opId),
          { status: 413, body: { error: "version-too-large" } }],
      ]));
      await tx.setAlarm(Date.now());
    });
  }

  async queueProjection(row, fields) {
    const desired = Object.fromEntries(fields.map((field) => [field, row[field]]));
    const prior = await this.state.storage.get(ARTIFACT_PENDING);
    if (prior) {
      await this.resumeArtifactPending();
      if (await this.state.storage.get(ARTIFACT_PENDING)) {
        return false;
      }
      const recovered = await this.state.storage.get("row");
      if (!recovered || recovered.generation !== row.generation) {
        return false;
      }
      Object.assign(recovered, desired);
      row = recovered;
    }
    if (!row.generation) {
      return false;
    }
    const pending = startPending("projection", {
      opId: "",
      slug: row.slug,
      owner: row.identity,
      generation: row.generation,
      version: row.accountingVersion ?? 0,
      latestVersion: (await this.state.storage.get("maxVer")) ?? 1,
    });
    await this.state.storage.transaction(async (tx) => {
      await tx.put(Object.fromEntries([["row", row], [ARTIFACT_PENDING, pending]]));
      await tx.setAlarm(Date.now());
    });
    await this.resumeArtifactPending();
    return true;
  }

  async mutationReceipt(generation, opId) {
    if (typeof generation !== "string") {
      return Response.json({ error: "missing-generation" }, { status: 400 });
    }
    if (typeof opId !== "string" || !opId) {
      return Response.json({ error: "missing-operation-id" }, { status: 400 });
    }
    // No row lacks a generation, so an empty one names nothing.
    if (!generation) {
      return Response.json({ error: "generation-mismatch" }, { status: 409 });
    }
    const receipt = await this.state.storage.get(this.receiptKey(generation, opId));
    if (receipt) {
      return this.receiptResponse(receipt);
    }
    const pending = await this.state.storage.get(ARTIFACT_PENDING);
    if (pending) {
      // Another operation holds the cell: this request persisted nothing and
      // never will, which 423 tells apart from its own unresolved work (502).
      if (pending.generation !== generation || pending.opId !== opId) {
        return Response.json({ error: "artifact-operation-pending" }, { status: 423 });
      }
      await this.resumeArtifactPending();
      const recovered = await this.state.storage.get(this.receiptKey(generation, opId));
      if (recovered) {
        return this.receiptResponse(recovered);
      }
      return Response.json({ error: "artifact-operation-pending" }, { status: 502 });
    }
    return null;
  }

  // Growth reserves owner capacity before publishing a retained version.
  async append(body) {
    const prior = await this.mutationReceipt(body.generation, body.opId);
    if (prior) {
      return prior;
    }
    if (!requireShape(body, { size: "uint" })) {
      return Response.json({ error: "invalid-size" }, { status: 400 });
    }
    if (!isUploadId(body.uploadId)) {
      return Response.json({ error: "invalid-upload-id" }, { status: 400 });
    }
    const row = await this.state.storage.get("row");
    if (!row) {
      return Response.json({ appended: false, reason: "absent" });
    }
    const refused = this.requireGeneration(row, body);
    if (refused) {
      return refused;
    }
    const versions = await loadVersions(this.state.storage);
    const nextVer = ((await this.state.storage.get("maxVer")) ?? 1) + 1;
    let charge = body.size;
    if (body.base !== undefined) {
      const reuse = await this.reuseCharge(versions, body);
      if (reuse.error) {
        return Response.json({ error: reuse.error }, { status: 409 });
      }
      charge = reuse.charge;
    }
    const target = this.liveCharge(versions) + charge;
    const pending = startPending("append", {
      opId: body.opId,
      slug: row.slug,
      owner: row.identity,
      generation: row.generation,
      version: (row.accountingVersion ?? 0) + 1,
      target,
      userCap: body.userCap ?? 0,
      latestVersion: nextVer,
      wasPinned: (row.pinnedVersion ?? 0) !== 0,
      mutation: withUploadId({
        ver: nextVer,
        kind: body.kind,
        size: body.size,
        ...(body.base !== undefined ? { charge } : {}),
        createdAt: body.now,
        deleted: false,
        manifest: body.manifest ?? null,
      }, body.uploadId),
    });
    try {
      await this.state.storage.transaction(async (tx) => {
        await tx.put(ARTIFACT_PENDING, pending);
        await tx.setAlarm(Date.now());
      });
    } catch (error) {
      if (!isTooBig(error)) {
        throw error;
      }
      return Response.json({ error: "version-too-large" }, { status: 413 });
    }
    const result = await this.resumeArtifactPending();
    const receipt = await this.state.storage.get(this.receiptKey(body.generation, body.opId));
    if (receipt) {
      return this.receiptResponse(receipt);
    }
    if (result.outcome === "conflict") {
      return Response.json({ error: "artifact-accounting-conflict" }, { status: 409 });
    }
    return Response.json({ error: "artifact-accounting-unavailable" }, { status: 502 });
  }

  // An append computed against base may point at base's standalone objects
  // and charges only the objects base does not hold (docs/SPEC.md "Redeploy
  // reuse"). The pending operation this append writes blocks every other
  // mutation until it settles, so base is still the head when it publishes.
  async reuseCharge(versions, body) {
    const head = latestLive(versions);
    if (!Number.isSafeInteger(body.base) || !head || head.ver !== body.base) {
      return { error: "base-moved" };
    }
    const base = manifestObjects(await loadManifest(this.state.storage, head.ver));
    const own = `uploads/${body.uploadId}/`;
    let charge = 0;
    for (const [key, object] of manifestObjects(body.manifest)) {
      if (key.startsWith(own)) {
        charge += object.size;
        continue;
      }
      const shared = base.get(key);
      if (!shared || shared.packed || object.packed) {
        return { error: "bad-reuse" };
      }
    }
    return { charge };
  }

  // The latest live version: the head a redeploy is computed against.
  async head() {
    const head = latestLive(await loadVersions(this.state.storage));
    if (!head) {
      return Response.json({ found: false });
    }
    return Response.json({
      found: true, ver: head.ver, manifest: (await loadManifest(this.state.storage, head.ver)) ?? null,
    });
  }

  // NEWEST FIRST, which is the order every reader wants and none should have to
  // impose: a listing sorted by insertion leaks the storage order into the UI.
  // Metadata only: a manifest per version would make the answer, and the cell's
  // memory while building it, grow with history times site size.
  async listVersions() {
    const versions = await loadVersions(this.state.storage);
    return Response.json(versions
      .map((version) => ({ ...version, uploadId: version.uploadId ?? "" }))
      .sort((a, b) => b.ver - a.ver));
  }

  // Shrink publishes the tombstone before releasing owner capacity.
  async deleteVersion(body) {
    const prior = await this.mutationReceipt(body.generation, body.opId);
    if (prior) {
      return prior;
    }
    const row = await this.state.storage.get("row");
    if (!row) {
      return Response.json({ deleted: false, reason: "absent" });
    }
    const refused = this.requireGeneration(row, body);
    if (refused) {
      return refused;
    }
    const versions = await loadVersions(this.state.storage);
    const version = versions.find((candidate) => candidate.ver === body.ver);
    if (!version) {
      return Response.json({ deleted: false, reason: "absent" });
    }
    // Its bytes were named by the delete that tombstoned it; naming them again
    // could delete objects a later version has since come to share.
    if (version.deleted) {
      return Response.json({
        deleted: true, totalSize: this.liveCharge(versions), upload: "", prefixes: [], keys: [], freed: 0,
      });
    }
    const live = versions.filter((candidate) => !candidate.deleted);
    const served = row.pinnedVersion ||
      live.reduce((latest, candidate) => Math.max(latest, candidate.ver), 0);
    if (body.ver === served) {
      return Response.json({ error: "version-served" }, { status: 409 });
    }

    const before = this.liveCharge(versions);
    const freeing = await this.freedBy(versions, version);
    version.deleted = true;
    if (row.pinnedVersion === body.ver) {
      row.pinnedVersion = 0;
    }
    this.rollServed(row, versions);
    const target = this.liveCharge(versions);
    const receipt = {
      status: 200,
      body: {
        deleted: true,
        totalSize: target,
        // A whole-prefix delete of this version's upload, for a caller that
        // reads only this field.
        upload: freeing.prefixes.includes(uploadPrefix(version.uploadId)) ? version.uploadId : "",
        prefixes: freeing.prefixes,
        keys: freeing.keys,
        freed: before - target,
      },
    };
    const pending = startPending("deleteVersion", {
      opId: body.opId,
      slug: row.slug,
      owner: row.identity,
      generation: row.generation,
      version: (row.accountingVersion ?? 0) + 1,
      target,
      userCap: 0,
      latestVersion: (await this.state.storage.get("maxVer")) ?? 1,
    });
    await this.state.storage.transaction(async (tx) => {
      await splitLegacyVersions(tx);
      await tx.put(Object.fromEntries([
        [versionKey(version.ver), version],
        ...(freeing.next ? [[versionKey(freeing.next.ver), freeing.next]] : []),
        ["row", row],
        [ARTIFACT_PENDING, pending],
        [this.receiptKey(body.generation, body.opId), receipt],
      ]));
      await tx.setAlarm(Date.now());
    });
    await this.resumeArtifactPending();
    return this.receiptResponse(receipt);
  }

  // What deleting version frees, from its live neighbours alone: the live
  // versions sharing an object are one unbroken run (docs/SPEC.md "Redeploy
  // reuse"). The next live version's charge is recomputed against its new
  // predecessor, in versions, and returned to be stored.
  async freedBy(versions, version) {
    const live = versions.filter((v) => !v.deleted).sort((a, b) => a.ver - b.ver);
    const prev = live.filter((v) => v.ver < version.ver).at(-1);
    const next = live.find((v) => v.ver > version.ver);
    const objects = async (v) => v ? manifestObjects(await loadManifest(this.state.storage, v.ver)) : new Map();
    const [mine, before, after] = [await objects(version), await objects(prev), await objects(next)];
    const deleted = new Set(versions.filter((v) => v.deleted || v.ver === version.ver)
      .map((v) => v.uploadId).filter(Boolean));
    const held = (prefix) => [...before.keys(), ...after.keys()].some((key) => key.startsWith(prefix));
    const freedKeys = [...mine].filter(([key]) => !before.has(key) && !after.has(key));
    const candidates = new Set(freedKeys.map(([key]) => prefixOf(key)).filter(Boolean));
    if (version.uploadId) {
      candidates.add(uploadPrefix(version.uploadId));
    }
    const prefixes = [...candidates]
      .filter((prefix) => deleted.has(prefix.slice("uploads/".length, -1)) && !held(prefix))
      .sort();
    const keys = freedKeys.map(([key]) => key)
      .filter((key) => !prefixes.includes(prefixOf(key)))
      .sort();
    /** @type {any} */
    let changed = null;
    if (next && (next.charge !== undefined || freedKeys.length < mine.size)) {
      let charge = 0;
      for (const [key, object] of after) {
        if (!before.has(key)) {
          charge += object.size;
        }
      }
      next.charge = charge;
      changed = next;
    }
    return { prefixes, keys, next: changed };
  }

  // Roll the row onto the version the public URL serves: the pin when set,
  // otherwise the newest live one. The row's kind, upload id, served version and
  // size are a VIEW of that version, so every mutation that can change which version
  // is served has to pass through here or the view goes stale.
  //
  // row.size is the SERVED version's size, NOT the sum of live versions. The
  // quota total is a different number, kept in the identity cell, and conflating
  // them makes a multi-version paste report its whole history as its size.
  rollServed(row, versions) {
    const live = versions.filter((v) => !v.deleted);
    // A stored contentSha would describe a version that may no longer be served.
    delete row.contentSha;
    // A copy an older write left would describe another version.
    delete row.manifest;
    if (!live.length) {
      row.uploadId = "";
      row.servedVer = 0;
      row.size = 0;
      row.pinnedVersion = 0;
      return;
    }
    const v = servedOf(row, live);
    if (row.pinnedVersion && v.ver !== row.pinnedVersion) {
      row.pinnedVersion = 0;
    }
    row.servedVer = v.ver;
    row.uploadId = v.uploadId ?? "";
    row.kind = v.kind;
    row.size = v.size;
  }

  // Pinning keeps the charge unchanged but advances its fence before projection.
  async pin(body) {
    const prior = await this.mutationReceipt(body.generation, body.opId);
    if (prior) {
      return prior;
    }
    const row = await this.state.storage.get("row");
    if (!row) {
      return Response.json({ pinned: false, reason: "absent" });
    }
    const refused = this.requireGeneration(row, body);
    if (refused) {
      return refused;
    }
    const versions = await loadVersions(this.state.storage);
    const wanted = body.ver ?? 0;
    if (wanted !== 0 && !versions.some((version) => version.ver === wanted && !version.deleted)) {
      return Response.json({ pinned: false, reason: "absent" });
    }
    row.pinnedVersion = wanted;
    this.rollServed(row, versions);
    const target = this.liveCharge(versions);
    const receipt = { status: 200, body: { pinned: true, ver: wanted } };
    const pending = startPending("pin", {
      opId: body.opId,
      slug: row.slug,
      owner: row.identity,
      generation: row.generation,
      version: (row.accountingVersion ?? 0) + 1,
      target,
      userCap: 0,
      latestVersion: (await this.state.storage.get("maxVer")) ?? 1,
    });
    await this.state.storage.transaction(async (tx) => {
      await tx.put(Object.fromEntries([
        ["row", row],
        [ARTIFACT_PENDING, pending],
        [this.receiptKey(body.generation, body.opId), receipt],
      ]));
      await tx.setAlarm(Date.now());
    });
    await this.resumeArtifactPending();
    return this.receiptResponse(receipt);
  }

  // Deletion tombstones the incarnation before its allocation is released.
  async remove(body) {
    const prior = await this.mutationReceipt(body.generation, body.opId);
    if (prior) {
      return prior;
    }
    const row = await this.state.storage.get("row");
    if (!row) {
      return Response.json({ removed: false, reason: "absent" });
    }
    if (row.identity !== body.identity || row.createdAt !== body.createdAt) {
      return Response.json({ removed: false, reason: "not-owner" });
    }
    const refused = this.requireGeneration(row, body);
    if (refused) {
      return refused;
    }
    const version = (row.accountingVersion ?? 0) + 1;
    const pending = startPending("remove", {
      opId: body.opId,
      slug: row.slug,
      owner: row.identity,
      generation: row.generation,
      version,
      target: 0,
      userCap: 0,
      latestVersion: (await this.state.storage.get("maxVer")) ?? 1,
    });
    // The ids are taken inside the removal: once the row is gone the slug can be
    // re-created, and a later read would name the new incarnation's uploads.
    const receipt = await this.state.storage.transaction(async (tx) => {
      const uploads = (await loadVersions(tx))
        .sort((a, b) => a.ver - b.ver)
        .map((v) => v.uploadId)
        .filter(Boolean);
      const removed = { status: 200, body: { removed: true, uploads } };
      // A re-minted slug must not inherit the old incarnation's quarantine.
      await tx.delete(["row", "quarantine"]);
      await tx.put(Object.fromEntries([
        ["artifactTombstone", {
          slug: row.slug,
          identity: row.identity,
          createdAt: row.createdAt,
          generation: row.generation,
          accountingVersion: version,
        }],
        [ARTIFACT_PENDING, pending],
        [this.receiptKey(body.generation, body.opId), removed],
      ]));
      await tx.setAlarm(Date.now());
      return removed;
    });
    await this.resumeArtifactPending();
    return this.receiptResponse(receipt);
  }

  async fail(body) {
    const prior = await this.mutationReceipt(body.generation, body.opId);
    if (prior) {
      return prior;
    }
    const row = await this.state.storage.get("row");
    if (!row) {
      return Response.json({ changed: false, reason: "absent" });
    }
    const refused = this.requireGeneration(row, body);
    if (refused) {
      return refused;
    }
    if (!["pending", "failed"].includes(row.status)) {
      return Response.json({ changed: false, reason: "not-pending", status: row.status });
    }
    row.status = "failed";
    const receipt = { status: 200, body: { changed: true, status: "failed" } };
    const pending = startPending("fail", {
      opId: body.opId,
      slug: row.slug,
      owner: row.identity,
      generation: row.generation,
      version: (row.accountingVersion ?? 0) + 1,
      target: 0,
      userCap: 0,
      latestVersion: (await this.state.storage.get("maxVer")) ?? 1,
    });
    await this.state.storage.transaction(async (tx) => {
      await tx.put(Object.fromEntries([
        ["row", row],
        [ARTIFACT_PENDING, pending],
        [this.receiptKey(body.generation, body.opId), receipt],
      ]));
      await tx.setAlarm(Date.now());
    });
    await this.resumeArtifactPending();
    return this.receiptResponse(receipt);
  }

  // A thrown alarm would fall to the runtime's own retry, which neither backs
  // off far enough nor keeps the operation's state.
  async alarm() {
    this.served = null;
    try {
      await this.noticed(null, () => this.state.blockConcurrencyWhile(async () => {
        try {
          await this.resumeArtifactPending(true);
        } catch (error) {
          console.error(`paste alarm: ${error}`);
          await this.retryArtifactPending();
        }
      }));
    } finally {
      this.served = null;
    }
  }

  // Only a still-PENDING row transitions, so a late finalizer cannot resurrect
  // a paste the reconciler already failed, and a repeat is harmless.
  async setStatus(body) {
    if (!requireShape(body, { generation: "string" })) {
      return Response.json({ error: "missing-generation" }, { status: 400 });
    }
    if (body.status === "failed") {
      return this.fail(body);
    }
    // A pending row moves only to ready or failed (docs/SPEC.md "Paste lifecycle status").
    if (body.status !== "ready") {
      return Response.json({ error: "invalid-status" }, { status: 400 });
    }
    const row = await this.state.storage.get("row");
    if (!row) {
      return Response.json({ changed: false, reason: "absent" });
    }
    if (row.generation !== body.generation) {
      return Response.json({ error: "generation-mismatch" }, { status: 409 });
    }
    if (row.status !== "pending") {
      return Response.json({ changed: false, reason: "not-pending", status: row.status });
    }
    row.status = body.status;
    if (!await this.queueProjection(row, ["status"])) {
      return Response.json({ changed: false, reason: "projection-unavailable" }, { status: 502 });
    }
    notePublish(this.env, this.state, row.identity, row.kind);
    return Response.json({ changed: true, status: row.status });
  }
}
