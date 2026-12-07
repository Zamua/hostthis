import { PURGE_HOSTS_MAX, enqueuePurge } from "./purge.js";
import { deleteUploadPrefix } from "../blobs.js";

// Owner bans (docs/spec/moderation.md "Owner ban"): the Abuse cell's records and the
// alarm work that quarantines, sweeps, deletes or releases an owner's slugs.
// Work is done in small batches per alarm run so no invocation fans out past
// the platform's subrequest limits, however many slugs an owner has.

export const BAN = "b:";
const BAN_BY_OWNER = "bo:";
const DAY_MS = 86_400_000;
const FIRST_SWEEP_MS = 60_000;
const SWEEP_EVERY_MS = 3_600_000;
// A key ban deletes nothing, so after this it stops sweeping: the key has been
// refused at every replica for long before, and nothing new can appear.
const KEY_BAN_SWEEP_MS = DAY_MS;
// How long before purges that could not be queued are offered again.
const REQUEUE_MS = 15_000;
const QUARANTINE_BATCH = 10;
const DELETE_BATCH = 5;
const RELEASE_BATCH = 10;
export const RETENTION_DAYS = { default: 7, min: 1, max: 90 };

const CONTINUE_MS = 1000;

// Slug states within a ban: `pending` awaits quarantine, `banned` was
// quarantined by this ban, `own` was already quarantined on its own, `gone`
// had no row, `deleted` and `failed` record the deletion pass, `released` the
// unban.
const DELETABLE = new Set(["pending", "banned", "own", "failed"]);

function paste(env, slug) {
  return env.PASTES.get(env.PASTES.idFromName(slug));
}

async function pasteCall(env, slug, op, body) {
  const q = `slug=${encodeURIComponent(slug)}`;
  const init = body === undefined ? {} : { method: "POST", body: JSON.stringify(body) };
  return paste(env, slug).fetch(new Request(`https://cell/paste/${op}?${q}`, init));
}

export async function ownerSlugs(env, identity) {
  const res = await env.IDENTITY.get(env.IDENTITY.idFromName(identity)).fetch(new Request(
    `https://cell/identity/list?scope=${encodeURIComponent(identity)}`));
  if (!res.ok) {
    throw new Error(`identity list answered ${res.status}`);
  }
  return (await res.json()).map((e) => e.slug);
}

// The /24s and /48s the key was seen in over the index's retention period, and
// the addresses it was first admitted from on them.
export async function ownerNetworks(env, identity, now) {
  const res = await env.IDENTITY.get(env.IDENTITY.idFromName(identity)).fetch(new Request(
    `https://cell/identity/subnetlist?scope=${encodeURIComponent(identity)}&now=${now}`));
  if (!res.ok) {
    throw new Error(`identity subnetlist answered ${res.status}`);
  }
  const body = await res.json();
  return { subnets: body.subnets, addrs: body.addrs ?? [] };
}

export async function openBanId(storage, ownerHash) {
  return storage.get(BAN_BY_OWNER + ownerHash);
}

export async function clearOpenBan(storage, ownerHash) {
  await storage.delete(BAN_BY_OWNER + ownerHash);
}

// retentionDays null is a key ban: the owner's slugs are taken down with the
// key and never deleted (deleteAfter null).
export async function createBan(storage, { banId, ownerHash, identity, reason, now, retentionDays, slugs }) {
  const record = {
    banId, owner: ownerHash, identity, reason, at: now,
    deleteAfter: retentionDays === null ? null : now + retentionDays * DAY_MS,
    state: "active",
    slugs: Object.fromEntries(slugs.map((s) => [s, "pending"])),
    nextSweep: now + FIRST_SWEEP_MS,
    repurge: [],
  };
  await storage.put({ [BAN + banId]: record, [BAN_BY_OWNER + ownerHash]: banId });
  return record;
}

export function summary(record) {
  const counts = {};
  for (const state of Object.values(record.slugs)) {
    counts[state] = (counts[state] ?? 0) + 1;
  }
  return {
    banId: record.banId, owner: record.owner, reason: record.reason, at: record.at,
    deleteAfter: record.deleteAfter, state: record.state,
    slugs: Object.keys(record.slugs).length,
    quarantined: (counts.banned ?? 0) + (counts.own ?? 0),
    taken: takenSlugs(record),
    deleted: counts.deleted ?? 0,
    failed: Object.entries(record.slugs).filter(([, s]) => s === "failed").map(([slug]) => slug),
  };
}

// The slugs this ban itself took down (not those already quarantined on their
// own), which an unban releases.
export function takenSlugs(record) {
  return Object.keys(record.slugs).filter((s) => record.slugs[s] === "banned").sort();
}

// Quarantines up to a batch of pending slugs; returns the slugs to purge.
async function quarantinePending(cell, record, now) {
  const purge = [];
  const pending = Object.keys(record.slugs).filter((s) => record.slugs[s] === "pending").slice(0, QUARANTINE_BATCH);
  for (const slug of pending) {
    const row = await pasteCall(cell.env, slug, "operatorrow");
    if (row.status === 404) {
      record.slugs[slug] = "gone";
      continue;
    }
    if (!row.ok) {
      continue; // retried next pass
    }
    const { quarantine } = await row.json();
    if (quarantine) {
      record.slugs[slug] = "own";
      continue;
    }
    const reason = `owner banned: ${record.reason}`.slice(0, 200);
    const res = await pasteCall(cell.env, slug, "quarantine", { reason, actor: `ban:${record.banId}`, at: now });
    if (!res.ok) {
      continue;
    }
    record.slugs[slug] = "banned";
    await cell.indexQuarantine(slug, { owner: record.identity, reason, actor: `ban:${record.banId}`, at: now });
    await cell.recordBanStep(record, "quarantine", slug, now, reason);
    purge.push(slug);
  }
  return purge;
}

async function sweep(cell, record, now) {
  for (const slug of await ownerSlugs(cell.env, record.identity)) {
    if (!(slug in record.slugs)) {
      record.slugs[slug] = "pending";
    }
  }
  record.nextSweep = now + SWEEP_EVERY_MS;
}

// Deletes as the owner's own delete would: the row, every version's upload
// prefix, then the cached host. The upload ids are kept on the record from the
// moment the row is gone until every prefix is deleted, since a retry can no
// longer read them from the row: a failed prefix delete is retried, not lost.
async function deleteSlug(env, slug, record) {
  let uploads = record.uploads?.[slug];
  if (!uploads) {
    const got = await pasteCall(env, slug, "operatorrow");
    if (got.status === 404) {
      return "deleted";
    }
    if (!got.ok) {
      return "failed";
    }
    const { row } = await got.json();
    const res = await pasteCall(env, slug, "remove", {
      createdAt: row.createdAt, generation: row.generation, identity: row.identity, opId: `ban:${record.banId}:${slug}`,
    });
    const answer = await res.json().catch(() => ({}));
    if (!res.ok || !answer.removed) {
      return "failed";
    }
    uploads = [...(answer.uploads ?? [])];
    record.uploads = { ...record.uploads, [slug]: uploads };
  }
  while (uploads.length > 0) {
    await deleteUploadPrefix(env, `uploads/${uploads[0]}/`);
    uploads.shift();
  }
  delete record.uploads[slug];
  return "deleted";
}

async function deleteBatch(cell, record) {
  const purge = [];
  const due = Object.keys(record.slugs).filter((s) => DELETABLE.has(record.slugs[s])).slice(0, DELETE_BATCH);
  for (const slug of due) {
    let outcome;
    try {
      outcome = await deleteSlug(cell.env, slug, record);
    } catch (error) {
      console.warn(`warn: ban ${record.banId} delete ${slug}: ${error?.message ?? error}`);
      outcome = "failed";
    }
    record.slugs[slug] = outcome;
    if (outcome === "deleted") {
      await cell.unindexQuarantine(slug);
      purge.push(slug);
    }
  }
  return { purge, more: Object.values(record.slugs).some((s) => DELETABLE.has(s)) };
}

async function releaseBatch(cell, record) {
  const purge = [];
  const due = Object.keys(record.slugs).filter((s) => record.slugs[s] === "banned" || record.slugs[s] === "pending")
    .slice(0, RELEASE_BATCH);
  for (const slug of due) {
    if (record.slugs[slug] === "banned") {
      const res = await pasteCall(cell.env, slug, "release", {});
      if (!res.ok) {
        continue;
      }
      await cell.unindexQuarantine(slug);
      await cell.recordBanStep(record, "release", slug, cell.now());
      purge.push(slug);
    }
    record.slugs[slug] = "released";
  }
  return { purge, more: Object.values(record.slugs).some((s) => s === "banned" || s === "pending") };
}

// Advances one ban; returns when it next needs the alarm (null: never).
export async function advance(cell, record, now) {
  const purge = [...record.repurge];
  record.repurge = [];
  let fresh = [];
  /** @type {number | null} */
  let next = null;
  const deleting = record.deleteAfter !== null;
  if (record.state === "active" && deleting && now >= record.deleteAfter) {
    record.state = "deleting";
  }
  if (record.state === "active") {
    const sweeping = deleting || record.nextSweep <= record.at + KEY_BAN_SWEEP_MS;
    if (sweeping && now >= record.nextSweep) {
      await sweep(cell, record, now);
    }
    fresh = await quarantinePending(cell, record, now);
    const pendingLeft = Object.values(record.slugs).includes("pending");
    const sweepAgain = deleting || record.nextSweep <= record.at + KEY_BAN_SWEEP_MS ? record.nextSweep : null;
    const wake = pendingLeft ? now + CONTINUE_MS : sweepAgain;
    next = deleting ? Math.min(wake, record.deleteAfter) : wake;
  } else if (record.state === "deleting") {
    const { purge: gone, more } = await deleteBatch(cell, record);
    purge.push(...gone);
    if (more) {
      next = now + CONTINUE_MS;
    } else {
      record.state = "deleted";
      delete record.identity;
      await clearOpenBan(cell.state.storage, record.owner);
    }
  } else if (record.state === "lifting") {
    const { purge: released, more } = await releaseBatch(cell, record);
    fresh = released;
    if (more) {
      next = now + CONTINUE_MS;
    } else {
      record.state = "lifted";
    }
  }
  purge.push(...fresh);
  // Every changed host goes to the purge queue, ahead of ordinary purges. The
  // queue keeps a purge until it is sent, so only a failure to reach the
  // queue is retried from here, at the next alarm.
  const owed = [...new Set(purge)];
  try {
    for (let i = 0; i < owed.length; i += PURGE_HOSTS_MAX) {
      await enqueuePurge(cell.env, owed.slice(i, i + PURGE_HOSTS_MAX), { urgent: true });
    }
    record.repurge = [];
  } catch (error) {
    console.error(`error: ban ${record.banId}: purges not queued: ${error?.message ?? error}`);
    record.repurge = owed;
    next = Math.min(next ?? Infinity, now + REQUEUE_MS);
  }
  return next;
}
