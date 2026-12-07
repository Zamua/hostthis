// Sweep of the layouts older releases wrote. `migrate` rewrites a cell's
// legacy data into the current layout, moving each legacy value to a kept key
// (`legacy-kept:<key>`) rather than deleting it, and records what it created
// in a marker (`legacy-migrated:<layout>`) so `restore` can put the cell back
// exactly as it was. Both are idempotent and never create a cell: an empty
// one is reported and left untouched. docs/spec/metadata.md "Layout migration".
import { LEGACY_ENTRIES, ENTRY_PREFIX } from "./owner-index.js";
import { LEGACY_VERSIONS, deleteInBatches, loadVersions, manifestKey, putInBatches, versionKey } from "./records.js";

export const KEPT_PREFIX = "legacy-kept:";
export const MARKER_PREFIX = "legacy-migrated:";
export const ROOM_LEGACY_KEYS = ["meta", "kv", "wire", "bytes", "seq"];
const kept = (key) => KEPT_PREFIX + key;
const marker = (name) => MARKER_PREFIX + name;

async function isEmpty(storage) {
  return (await storage.list({ limit: 1 })).size === 0;
}

// Runs every layout's step in one transaction. A layout answers null when the
// cell holds none of it, or { conflict: true } when a kept value already
// stands in the way (nothing is written then).
async function sweep(storage, layouts, step, inspect) {
  if (await isEmpty(storage)) {
    return { empty: true, changed: {}, conflicts: [], unconvertible: {} };
  }
  return storage.transaction(async (tx) => {
    /** @type {{empty: boolean, changed: Record<string, unknown>, conflicts: string[], unconvertible: Record<string, unknown>}} */
    const report = { empty: false, changed: {}, conflicts: [], unconvertible: {} };
    for (const layout of layouts) {
      const done = await layout[step](tx);
      if (done?.conflict) {
        report.conflicts.push(layout.name);
      } else if (done) {
        report.changed[layout.name] = done;
      }
    }
    // What migrating cannot convert is counted, never written or dropped.
    Object.assign(report.unconvertible, await inspect(tx));
    return report;
  });
}

// What a migration would move, read and not written: each legacy key's value,
// for an operator's export before a sweep.
async function dump(storage, keys) {
  if (await isEmpty(storage)) {
    return { empty: true, values: {} };
  }
  const found = await storage.get(keys);
  return { empty: false, values: Object.fromEntries(found) };
}

export const dumpIdentity = (storage) => dump(storage, [LEGACY_ENTRIES]);
export const dumpPaste = (storage) => dump(storage, [LEGACY_VERSIONS]);
export const dumpRoom = (storage) => dump(storage, ROOM_LEGACY_KEYS);

// ---- Identity: the owner index's single `entries` value ----

const entriesLayout = {
  name: "entries",
  async migrate(tx) {
    const legacy = await tx.get(LEGACY_ENTRIES);
    if (legacy === undefined) {
      return null;
    }
    if (await tx.get(kept(LEGACY_ENTRIES)) !== undefined) {
      return { conflict: true };
    }
    // A keyed entry wins over the single value's, as it does on read.
    const created = [];
    const writes = [];
    for (const [slug, entry] of Object.entries(legacy)) {
      if (await tx.get(ENTRY_PREFIX + slug) === undefined) {
        created.push(slug);
        writes.push([ENTRY_PREFIX + slug, entry]);
      }
    }
    await putInBatches(tx, writes);
    await tx.put(Object.fromEntries([[kept(LEGACY_ENTRIES), legacy], [marker("entries"), { created }]]));
    await tx.delete(LEGACY_ENTRIES);
    return { entries: Object.keys(legacy).length, created: created.length };
  },
  async restore(tx) {
    const legacy = await tx.get(kept(LEGACY_ENTRIES));
    const done = await tx.get(marker("entries"));
    if (legacy === undefined || !done || await tx.get(LEGACY_ENTRIES) !== undefined) {
      return null;
    }
    await deleteInBatches(tx, done.created.map((slug) => ENTRY_PREFIX + slug));
    await tx.put(LEGACY_ENTRIES, legacy);
    await tx.delete([kept(LEGACY_ENTRIES), marker("entries")]);
    return { entries: Object.keys(legacy).length };
  },
};

// Index entries without a generation are not a layout: only the paste cell
// knows a generation, so they are counted here and left as they are.
async function identityInspect(tx) {
  const keyed = await tx.list({ prefix: ENTRY_PREFIX });
  const legacy = (await tx.get(LEGACY_ENTRIES)) ?? {};
  const entries = [...keyed.values(), ...Object.values(legacy)];
  return { entriesWithoutGeneration: entries.filter((e) => !e?.generation).length };
}

export const migrateIdentity = (storage) => sweep(storage, [entriesLayout], "migrate", identityInspect);
export const restoreIdentity = (storage) => sweep(storage, [entriesLayout], "restore", identityInspect);

// ---- Paste: the single `versions` blob ----

const versionsLayout = {
  name: "versions",
  async migrate(tx) {
    const legacy = await tx.get(LEGACY_VERSIONS);
    if (legacy === undefined) {
      return null;
    }
    if (await tx.get(kept(LEGACY_VERSIONS)) !== undefined) {
      return { conflict: true };
    }
    const updates = new Map();
    for (const { manifest, ...version } of legacy) {
      updates.set(versionKey(version.ver), version);
      if (manifest) {
        updates.set(manifestKey(version.ver), manifest);
      }
    }
    const priorMaxVer = (await tx.get("maxVer")) ?? null;
    updates.set("maxVer", Math.max(priorMaxVer ?? 0, ...legacy.map((v) => v.ver)));
    // A key the migration overwrites is kept, so restore gives it back.
    const created = [];
    const overwritten = {};
    for (const key of updates.keys()) {
      const had = await tx.get(key);
      if (had === undefined) {
        created.push(key);
      } else if (key !== "maxVer") {
        overwritten[key] = had;
      }
    }
    await putInBatches(tx, updates);
    await tx.put(Object.fromEntries([
      [kept(LEGACY_VERSIONS), legacy],
      [marker("versions"), { created, overwritten, priorMaxVer }],
    ]));
    await tx.delete(LEGACY_VERSIONS);
    return { versions: legacy.length };
  },
  async restore(tx) {
    const legacy = await tx.get(kept(LEGACY_VERSIONS));
    const done = await tx.get(marker("versions"));
    if (legacy === undefined || !done || await tx.get(LEGACY_VERSIONS) !== undefined) {
      return null;
    }
    await deleteInBatches(tx, done.created);
    await putInBatches(tx, Object.entries(done.overwritten));
    if (done.priorMaxVer === null) {
      await tx.delete("maxVer");
    } else {
      await tx.put("maxVer", done.priorMaxVer);
    }
    await tx.put(LEGACY_VERSIONS, legacy);
    await tx.delete([kept(LEGACY_VERSIONS), marker("versions")]);
    return { versions: legacy.length };
  },
};

// Versions without an upload id: their blobs sit under no uploads/<id>/
// prefix, so an id cannot be made up. Counted, never written.
async function pasteInspect(tx) {
  const versions = await loadVersions(tx);
  return { versionsWithoutUploadId: versions.filter((v) => !v.uploadId).length };
}

export const migratePaste = (storage) => sweep(storage, [versionsLayout], "migrate", pasteInspect);
export const restorePaste = (storage) => sweep(storage, [versionsLayout], "restore", pasteInspect);

// ---- Room: the five keys before the single `state` document ----

const roomLayout = {
  name: "room",
  async migrate(tx) {
    const present = [];
    for (const key of ROOM_LEGACY_KEYS) {
      if (await tx.get(key) !== undefined) {
        present.push(key);
      }
    }
    if (present.length === 0) {
      return null;
    }
    const state = await tx.get("state");
    // Without `state` the room is the legacy one only if it has its meta: a
    // cell holding other legacy keys alone is no room, and is left alone.
    if (state === undefined && !present.includes("meta")) {
      return null;
    }
    for (const key of present) {
      if (await tx.get(kept(key)) !== undefined) {
        return { conflict: true };
      }
    }
    const doc = state === undefined
      ? {
        meta: await tx.get("meta"),
        kv: (await tx.get("kv")) ?? {},
        wire: (await tx.get("wire")) ?? {},
        bytes: (await tx.get("bytes")) ?? 0,
        seq: (await tx.get("seq")) ?? 0,
        budgetVersion: 0,
      }
      : null;
    /** @type {[string, unknown][]} */
    const writes = present.map((key) => [kept(key), null]);
    for (const write of writes) {
      write[1] = await tx.get(write[0].slice(KEPT_PREFIX.length));
    }
    if (doc) {
      writes.push(["state", doc]);
    }
    writes.push([marker("room"), { keys: present, builtState: Boolean(doc) }]);
    await putInBatches(tx, writes);
    await tx.delete(present);
    return { keys: present.length, builtState: Boolean(doc) };
  },
  async restore(tx) {
    const done = await tx.get(marker("room"));
    if (!done) {
      return null;
    }
    for (const key of done.keys) {
      if (await tx.get(key) !== undefined) {
        return { conflict: true };
      }
    }
    const writes = [];
    for (const key of done.keys) {
      writes.push([key, await tx.get(kept(key))]);
    }
    await putInBatches(tx, writes);
    if (done.builtState) {
      await tx.delete("state");
    }
    await tx.delete([...done.keys.map(kept), marker("room")]);
    return { keys: done.keys.length };
  },
};

async function roomInspect(tx) {
  const orphan = await tx.get("state") === undefined && await tx.get("meta") === undefined;
  let stray = 0;
  for (const key of ROOM_LEGACY_KEYS) {
    stray += orphan && await tx.get(key) !== undefined ? 1 : 0;
  }
  return { roomKeysWithoutMeta: stray };
}

export const migrateRoom = (storage) => sweep(storage, [roomLayout], "migrate", roomInspect);
export const restoreRoom = (storage) => sweep(storage, [roomLayout], "restore", roomInspect);
