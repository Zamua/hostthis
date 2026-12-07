import { cellRoute } from "./image.js";
import {
  BAN, RETENTION_DAYS, advance, clearOpenBan, createBan, openBanId, ownerNetworks, ownerSlugs, summary, takenSlugs,
} from "./bans.js";
import { dispatch, mutation, read } from "./ops.js";

// The ABUSE cell (docs/spec/moderation.md "Quarantine"): serializes quarantine, release
// and watcher key bans, keeps the quarantine index and the audit log, and
// applies the watcher's guards. The router decides the actor from the
// credential and stamps `now`; neither comes from the caller.

const WATCHER_BANS_PER_HOUR = 5;
// Higher than the ban cap, because a quarantine is reversible.
const WATCHER_QUARANTINES_PER_HOUR = 20;
const HOUR_MS = 3_600_000;
const AUDIT_MAX = 1000;
const WATCHER_BAN_TIMES = "watcher-ban-times";
const WATCHER_QUARANTINE_TIMES = "watcher-quarantine-times";
// Longest address text a record keeps (an IPv6 address is at most 45 characters).
const ADDR_MAX = 64;
const FRESH_MAX = 2000;
const FRESH_KEEP_MS = 24 * HOUR_MS;
const REASON_MAX = 200;
const INDEX = "q:";
const KEY = /^SHA256:[0-9a-f]{64}$/;
const SLUG = /^[a-z0-9]{1,64}$/;

const ACTIONS = {
  quarantine: "quarantine", release: "release", bankey: "ban-key", roomdelete: "room-delete",
  banowner: "ban-owner", unbanowner: "unban-owner",
};
const WATCHER_BAN_ACTIONS = new Set([ACTIONS.bankey, ACTIONS.banowner]);
const ROOM_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

async function ownerHash(identity) {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(identity));
  return [...new Uint8Array(digest)].slice(0, 8).map((b) => b.toString(16).padStart(2, "0")).join("");
}

function fail(status, error) {
  return Response.json({ error }, { status });
}

const ABUSE_OPS = {
  quarantine: mutation((self, body) => self.quarantine(body)),
  release: mutation((self, body) => self.release(body)),
  bankey: mutation((self, body) => self.banKey(body)),
  roomdelete: mutation((self, body) => self.roomDelete(body)),
  banowner: mutation((self, body) => self.banOwner(body)),
  unbanowner: mutation((self, body) => self.unbanOwner(body)),
  bans: read((self) => self.bans()),
  list: read((self) => self.list()),
  audit: read((self) => self.auditLog()),
  fresh: mutation((self, body) => self.fresh(body)),
  keysubnets: read((self, _body, url) => self.keySubnets(url.searchParams)),
  refused: read((self, _body, url) => self.refused(url.searchParams)),
};

export class Abuse {
  constructor(state, env) {
    this.state = state;
    this.env = env;
    this.now = () => Date.now();
  }

  async fetch(request) {
    return (await cellRoute(this.state, request))
      ?? (await dispatch(this, ABUSE_OPS, request))
      ?? new Response("unknown op\n", { status: 404 });
  }

  // Items are full fingerprints (with or without `key:`) or 16-hex owner
  // hashes, as the usage scan prints them.
  async isProtected(identity) {
    const items = String(this.env?.HOSTTHIS_PROTECTED_OWNERS ?? "").split(",").map((s) => s.trim()).filter(Boolean);
    if (items.length === 0) {
      return false;
    }
    const hash = await ownerHash(identity);
    const fp = identity.replace(/^key:/, "");
    return items.some((item) => item === hash || item.replace(/^key:/, "") === fp);
  }

  async record(body, target, outcome, extra = {}) {
    const action = ACTIONS[body.op];
    if (body.actor === "watcher" && outcome === "ok" && WATCHER_BAN_ACTIONS.has(action)) {
      const times = await this.watcherBanTimes(body.now);
      await this.state.storage.put(WATCHER_BAN_TIMES, [...times, body.now]);
    }
    const log = (await this.state.storage.get("audit")) ?? [];
    log.push({ at: body.now, actor: body.actor, action, target, reason: body.reason ?? "", outcome, ...extra });
    await this.state.storage.put("audit", log.slice(-AUDIT_MAX));
  }

  // One slug a ban took down or released, in the audit log under the ban's
  // own actor, so the trail shows each one.
  async recordBanStep(record, op, slug, now, reason = record.reason) {
    await this.record({ op, actor: `ban:${record.banId}`, now, reason }, slug, "ok", { owner: record.owner, banId: record.banId });
  }

  // When the watcher's accepted bans (key and owner) landed in the hour before
  // now. Kept apart from the audit log, which refused calls and ban steps can
  // fill, so nothing written to the log can reset the cap. A cell that predates
  // the list seeds it from the log once.
  async watcherBanTimes(now) {
    let times = await this.state.storage.get(WATCHER_BAN_TIMES);
    if (times === undefined) {
      const log = (await this.state.storage.get("audit")) ?? [];
      times = log.filter((e) => e.actor === "watcher" && WATCHER_BAN_ACTIONS.has(e.action) && e.outcome === "ok")
        .map((e) => e.at);
    }
    return times.filter((at) => now - at < HOUR_MS);
  }

  // Key bans and owner bans share the watcher's hourly cap.
  async watcherBans(now) {
    return (await this.watcherBanTimes(now)).length;
  }

  // When the watcher's quarantines landed in the hour before now, kept apart
  // from the audit log for the same reason as the ban times.
  async watcherQuarantineTimes(now) {
    const times = (await this.state.storage.get(WATCHER_QUARANTINE_TIMES)) ?? [];
    return times.filter((at) => now - at < HOUR_MS);
  }

  validReason(reason) {
    return typeof reason === "string" && new TextEncoder().encode(reason).length <= REASON_MAX;
  }

  paste(slug) {
    return this.env.PASTES.get(this.env.PASTES.idFromName(slug));
  }

  async quarantine(input) {
    const body = { ...input, op: "quarantine" };
    if (!SLUG.test(body.slug ?? "") || !this.validReason(body.reason)) {
      return fail(400, "invalid-request");
    }
    const q = `slug=${encodeURIComponent(body.slug)}`;
    const current = await this.paste(body.slug).fetch(new Request(`https://cell/paste/operatorrow?${q}`));
    if (current.status === 404) {
      await this.record(body, body.slug, "no-such-paste");
      return fail(404, "no-such-paste");
    }
    if (!current.ok) {
      throw new Error(`operatorrow answered ${current.status}`);
    }
    const { row, quarantine } = await current.json();
    // A slug already down takes nothing more down, so it passes the cap.
    const times = body.actor === "watcher" && !quarantine ? await this.watcherQuarantineTimes(body.now) : null;
    if (times && times.length >= WATCHER_QUARANTINES_PER_HOUR) {
      await this.record(body, body.slug, "rate-capped");
      return fail(429, "rate-capped");
    }
    if (body.actor === "watcher" && await this.isProtected(row.identity)) {
      await this.record(body, body.slug, "protected-owner");
      return fail(403, "protected-owner");
    }
    const res = await this.paste(body.slug).fetch(new Request(`https://cell/paste/quarantine?${q}`, {
      method: "POST", body: JSON.stringify({ reason: body.reason, actor: body.actor, at: body.now }),
    }));
    if (!res.ok) {
      throw new Error(`quarantine answered ${res.status}`);
    }
    const { already } = await res.json();
    if (!already) {
      if (times) {
        await this.state.storage.put(WATCHER_QUARANTINE_TIMES, [...times, body.now]);
      }
      await this.state.storage.put(INDEX + body.slug, {
        owner: row.identity, reason: body.reason, actor: body.actor, at: body.now,
      });
    }
    await this.record(body, body.slug, "ok", { owner: await ownerHash(row.identity), already });
    return Response.json({ slug: body.slug, quarantined: true, already });
  }

  async release(input) {
    const body = { ...input, op: "release" };
    if (!SLUG.test(body.slug ?? "")) {
      return fail(400, "invalid-request");
    }
    const res = await this.paste(body.slug).fetch(new Request(
      `https://cell/paste/release?slug=${encodeURIComponent(body.slug)}`, { method: "POST", body: "{}" }));
    if (!res.ok) {
      throw new Error(`release answered ${res.status}`);
    }
    const { released } = await res.json();
    await this.state.storage.delete(INDEX + body.slug);
    await this.record(body, body.slug, "ok", { released });
    return Response.json({ slug: body.slug, released });
  }

  // The key is named directly, or as the owner of a slug, which keeps full
  // fingerprints out of callers that only see owner hashes.
  async banKey(input) {
    const body = { ...input, op: "bankey" };
    if (!this.validReason(body.reason)) {
      return fail(400, "invalid-request");
    }
    const fp = await this.resolveKey(body);
    if (fp instanceof Response) {
      return fp;
    }
    if (body.actor === "watcher" && await this.watcherBans(body.now) >= WATCHER_BANS_PER_HOUR) {
      await this.record(body, fp, "rate-capped");
      return fail(429, "rate-capped");
    }
    if (body.actor === "watcher" && await this.isProtected(`key:${fp}`)) {
      await this.record(body, fp, "protected-owner");
      return fail(403, "protected-owner");
    }
    const refused = await this.denylist("add", { entry: fp, reason: body.reason }, body, fp);
    if (refused) {
      return refused;
    }
    // The owner's slugs go down with the key (a key ban: never deleted), unless
    // an open ban already holds them.
    const identity = `key:${fp}`;
    const hash = await ownerHash(identity);
    let banId = await openBanId(this.state.storage, hash);
    let slugs = [];
    if (!banId) {
      slugs = await ownerSlugs(this.env, identity);
      banId = `${hash}-${body.now.toString(36)}`;
      await createBan(this.state.storage, {
        banId, ownerHash: hash, identity, reason: body.reason, now: body.now, retentionDays: null, slugs,
      });
      await this.schedule(body.now);
    }
    await this.record(body, fp, "ok", { banId, slugs: slugs.length });
    return Response.json({ identity: fp, banned: true, banId, owner: hash, slugs: [...slugs].sort() });
  }

  // The key is named directly, or as the owner of a slug; a Response is a
  // refusal to return as is.
  async resolveKey(body) {
    let fp = typeof body.identity === "string" ? body.identity.replace(/^key:/, "") : "";
    if (!fp && SLUG.test(body.slug ?? "")) {
      const res = await this.paste(body.slug).fetch(new Request(
        `https://cell/paste/operatorrow?slug=${encodeURIComponent(body.slug)}`));
      if (res.status === 404) {
        await this.record(body, body.slug, "no-such-paste");
        return fail(404, "no-such-paste");
      }
      if (!res.ok) {
        throw new Error(`operatorrow answered ${res.status}`);
      }
      fp = String((await res.json()).row.identity ?? "").replace(/^key:/, "");
    }
    return KEY.test(fp) ? fp : fail(400, "invalid-request");
  }

  // A denylist write; a Response when it failed.
  async denylist(op, payload, body, target) {
    const ns = this.env.DENYLIST;
    const res = await ns.get(ns.idFromName("denylist")).fetch(new Request(`https://cell/denylist/${op}`, {
      method: "POST", body: JSON.stringify(payload),
    }));
    if (res.ok) {
      return null;
    }
    await this.record(body, target, `denylist-${res.status}`);
    return fail(res.status === 507 ? 507 : 502, res.status === 507 ? "denylist-full" : "denylist-failed");
  }

  async indexQuarantine(slug, entry) {
    await this.state.storage.put(INDEX + slug, entry);
  }

  async unindexQuarantine(slug) {
    await this.state.storage.delete(INDEX + slug);
  }

  // The watcher reaches this without retentionDays (its route has no such
  // field), under the same hourly cap as its key bans.
  async banOwner(input) {
    const body = { ...input, op: "banowner" };
    const days = body.retentionDays ?? RETENTION_DAYS.default;
    if (!this.validReason(body.reason) || !Number.isInteger(days)
      || days < RETENTION_DAYS.min || days > RETENTION_DAYS.max) {
      return fail(400, "invalid-request");
    }
    const fp = await this.resolveKey(body);
    if (fp instanceof Response) {
      return fp;
    }
    const identity = `key:${fp}`;
    const hash = await ownerHash(identity);
    if (body.actor === "watcher" && await this.watcherBans(body.now) >= WATCHER_BANS_PER_HOUR) {
      await this.record(body, hash, "rate-capped");
      return fail(429, "rate-capped");
    }
    if (await this.isProtected(identity)) {
      await this.record(body, hash, "protected-owner");
      return fail(403, "protected-owner");
    }
    const open = await openBanId(this.state.storage, hash);
    if (open) {
      return Response.json({ error: "already-banned", banId: open }, { status: 409 });
    }
    const refused = await this.denylist("add", { entry: fp, reason: body.reason }, body, hash);
    if (refused) {
      return refused;
    }
    const slugs = await ownerSlugs(this.env, identity);
    const banId = `${hash}-${body.now.toString(36)}`;
    const record = await createBan(this.state.storage, {
      banId, ownerHash: hash, identity, reason: body.reason, now: body.now, retentionDays: days, slugs,
    });
    await this.schedule(body.now);
    await this.record(body, hash, "ok", { banId, slugs: slugs.length });
    const { subnets, addrs } = await ownerNetworks(this.env, identity, body.now);
    return Response.json({ banId, owner: hash, slugs: slugs.length, deleteAfter: record.deleteAfter, subnets, addrs });
  }

  async unbanOwner(input) {
    const body = { ...input, op: "unbanowner" };
    const record = typeof body.banId === "string" ? await this.state.storage.get(BAN + body.banId) : undefined;
    if (!record) {
      return fail(404, "no-such-ban");
    }
    if (record.state === "deleting" || record.state === "deleted") {
      return fail(409, "already-deleted");
    }
    if (record.state === "active") {
      const fp = record.identity.replace(/^key:/, "");
      const refused = await this.denylist("remove", { entry: fp }, body, record.owner);
      if (refused) {
        return refused;
      }
      record.state = "lifting";
      await this.state.storage.put(BAN + record.banId, record);
      await clearOpenBan(this.state.storage, record.owner);
      await this.schedule(body.now);
    }
    const slugs = takenSlugs(record);
    await this.record(body, record.owner, "ok", { banId: record.banId, released: slugs.length });
    return Response.json({ banId: record.banId, released: slugs.length, slugs });
  }

  async bans() {
    const rows = await this.state.storage.list({ prefix: BAN });
    const bans = [...rows].map(([, record]) => summary(record)).sort((a, b) => a.at - b.at);
    return Response.json({ bans });
  }

  async schedule(at) {
    const current = await this.state.storage.getAlarm();
    if (current === null || current === undefined || at < current) {
      await this.state.storage.setAlarm(at);
    }
  }

  // The pass holds the gate: it works on the records it read at its start and
  // awaits other cells, so a ban or unban delivered in between would be
  // overwritten by the write that ends the pass.
  alarm() {
    return this.state.blockConcurrencyWhile(async () => {
      const now = this.now();
      let next = null;
      const rows = await this.state.storage.list({ prefix: BAN });
      for (const [key, record] of rows) {
        if (record.state === "deleted" || record.state === "lifted") {
          continue;
        }
        let due;
        try {
          due = await advance(this, record, now);
        } catch (error) {
          console.warn(`warn: ban ${record.banId}: ${error?.message ?? error}`);
          due = now + 60_000;
        }
        await this.state.storage.put(key, record);
        if (due !== null) {
          next = next === null ? due : Math.min(next, due);
        }
      }
      if (next !== null) {
        await this.state.storage.setAlarm(Math.max(next, now + 1));
      }
    });
  }

  // Operator only: the router never maps the watcher's credential here.
  async roomDelete(input) {
    const body = { ...input, op: "roomdelete" };
    if (!SLUG.test(body.app ?? "") || !ROOM_ID.test(body.room ?? "")) {
      return fail(400, "invalid-request");
    }
    const target = `${body.app}/${await ownerHash(body.room)}`;
    const ns = this.env.ROOMS;
    const res = await ns.get(ns.idFromName(`${body.app}|${body.room}`)).fetch(new Request(
      `https://cell/room/remove?room=${encodeURIComponent(`${body.app}|${body.room}`)}`,
      { method: "POST", body: JSON.stringify({ now: body.now }) },
    ));
    const answer = await res.json().catch(() => ({}));
    if (!res.ok) {
      await this.record(body, target, `room-${res.status}`);
      return fail(502, answer.error ?? "room-remove-failed");
    }
    await this.record(body, target, answer.removed ? "ok" : "absent");
    return Response.json({ app: body.app, removed: Boolean(answer.removed) });
  }

  async list() {
    const rows = await this.state.storage.list({ prefix: INDEX });
    const quarantined = [...rows].map(([key, row]) => ({ slug: key.slice(INDEX.length), ...row }));
    quarantined.sort((a, b) => a.at - b.at);
    return Response.json({ quarantined });
  }

  // A key first seen on a subnet, reported by the Subnet cell. The ring holds
  // the last day and at most FRESH_MAX events, so it never grows with history.
  async fresh(body) {
    if (typeof body.subnet !== "string" || typeof body.identity !== "string" || !Number.isSafeInteger(body.at)) {
      return fail(400, "invalid-request");
    }
    const ring = (await this.state.storage.get("fresh")) ?? [];
    const event = { subnet: body.subnet, fp: body.identity.replace(/^key:/, ""), at: body.at };
    // The address the key came from, when the caller sent one.
    if (typeof body.addr === "string" && body.addr !== "" && body.addr.length <= ADDR_MAX) {
      event.addr = body.addr;
    }
    ring.push(event);
    const kept = ring.filter((e) => body.at - e.at < FRESH_KEEP_MS).slice(-FRESH_MAX);
    await this.state.storage.put("fresh", kept);
    return Response.json({ ok: true });
  }

  // Subnets where at least min_keys distinct keys were first seen within
  // window_min minutes before now, largest group first. Short ids only.
  async keySubnets(params) {
    const now = Number(params.get("now"));
    const windowMs = Number(params.get("window_min")) * 60_000;
    const minKeys = Number(params.get("min_keys"));
    const limit = Number(params.get("limit"));
    const ring = (await this.state.storage.get("fresh")) ?? [];
    const bySubnet = new Map();
    for (const e of ring) {
      if (now - e.at >= windowMs) {
        continue;
      }
      const keys = bySubnet.get(e.subnet) ?? new Map();
      if (!keys.has(e.fp)) {
        keys.set(e.fp, { at: e.at, addr: e.addr ?? null });
      }
      bySubnet.set(e.subnet, keys);
    }
    const dl = this.env.DENYLIST;
    const banned = new Set();
    if (dl && [...bySubnet.values()].some((keys) => keys.size >= minKeys)) {
      const res = await dl.get(dl.idFromName("denylist")).fetch(new Request("https://cell/denylist/list"));
      if (res.ok) {
        for (const { entry } of (await res.json()).entries) {
          banned.add(entry);
        }
      }
    }
    const groups = [];
    for (const [subnet, keys] of bySubnet) {
      if (keys.size < minKeys) {
        continue;
      }
      const rows = [];
      for (const [fp, { at, addr }] of [...keys].sort((a, b) => a[1].at - b[1].at)) {
        rows.push({
          key: fp.replace(/^SHA256:/, "").slice(0, 10), owner: (await ownerHash(`key:${fp}`)).slice(0, 8), at, addr,
          banned: banned.has(fp),
        });
      }
      groups.push({ subnet, first: rows[0].at, last: rows[rows.length - 1].at, keys: rows });
    }
    groups.sort((a, b) => b.keys.length - a.keys.length || b.last - a.last);
    return Response.json({ groups: groups.slice(0, limit) });
  }

  // The fingerprints on the live denylist, whoever added them.
  async denylisted() {
    const dl = this.env.DENYLIST;
    if (!dl) {
      return new Set();
    }
    const res = await dl.get(dl.idFromName("denylist")).fetch(new Request("https://cell/denylist/list"));
    return new Set(res.ok ? (await res.json()).entries.map((e) => e.entry) : []);
  }

  // Watcher bans the hourly cap refused since a time, newest first, for the
  // watcher to escalate. Targets are short forms (no raw key); a later accepted
  // ban of the same key, or of its owner, marks the entry already banned.
  async refused(params) {
    const since = Number(params.get("since") ?? 0);
    const limit = Math.min(Math.max(Number(params.get("limit") ?? 50), 1), 200);
    const log = (await this.state.storage.get("audit")) ?? [];
    const banned = log.filter((e) => e.outcome === "ok" && (e.action === ACTIONS.bankey || e.action === ACTIONS.banowner));
    const listed = await this.denylisted();
    const entries = [];
    for (let i = log.length - 1; i >= 0 && entries.length < limit; i--) {
      const e = log[i];
      if (e.outcome !== "rate-capped" || !WATCHER_BAN_ACTIONS.has(e.action) || e.at < since) {
        continue;
      }
      const owner = e.action === ACTIONS.bankey ? await ownerHash(`key:${e.target}`) : e.target;
      const covered = listed.has(e.target) || banned.some((b) => b.at > e.at && (b.target === e.target || b.target === owner));
      entries.push({
        at: e.at, action: e.action, reason: e.reason ?? "", already_banned: covered,
        target: e.action === ACTIONS.bankey ? String(e.target).replace(/^SHA256:/, "").slice(0, 10) : e.target,
      });
    }
    return Response.json({ entries });
  }

  async auditLog() {
    return Response.json({ entries: (await this.state.storage.get("audit")) ?? [] });
  }
}
