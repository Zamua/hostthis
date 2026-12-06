// Shared test doubles for the cell classes: an in-memory storage that can
// crash after any durable commit, and the seed builders both suites use.

export class SimulatedCrash extends Error {}

const MAX_PUT_ENTRIES = 128;

export const PASTE_CELL_ID = "a".repeat(64);
export const ROOM_CELL_ID = "b".repeat(64);
export const ROOM_ID = "11111111-1111-4111-8111-111111111111";

export function fakeCellID(value) {
  return { toString() { return value; } };
}

export function clone(value) {
  return value === undefined ? undefined : structuredClone(value);
}

// Every put, delete, alarm change, and transaction is one durable commit.
// Setting crashAfter = n throws SimulatedCrash at the n-th commit so a test
// can inspect the state left behind. A staged instance is a transaction's
// scratch copy and never counts commits.
export class FakeStorage {
  constructor(seed = new Map(), staged = false, alarm = null) {
    this.data = new Map([...seed].map(([key, value]) => [key, clone(value)]));
    this.staged = staged;
    this.alarm = alarm;
    this.commits = 0;
    this.crashAfter = Infinity;
    // (key, value) => true refuses the put the way SQLite refuses an
    // oversized value.
    this.tooBig = null;
  }

  async get(keyOrKeys) {
    if (!Array.isArray(keyOrKeys)) {
      return clone(this.data.get(keyOrKeys));
    }
    if (keyOrKeys.length > MAX_PUT_ENTRIES) {
      throw new RangeError(`storage.get: ${keyOrKeys.length} keys, at most ${MAX_PUT_ENTRIES}`);
    }
    return new Map(keyOrKeys.filter((key) => this.data.has(key)).map((key) => [key, clone(this.data.get(key))]));
  }

  async put(keyOrEntries, value) {
    // workerd silently writes nothing for a Map, so one here is a bug.
    if (keyOrEntries instanceof Map) {
      throw new TypeError("storage.put: pass entries as a plain object, not a Map");
    }
    const entries = typeof keyOrEntries === "string"
      ? [[keyOrEntries, value]]
      : Object.entries(keyOrEntries);
    // Cloudflare refuses a put of more than 128 entries.
    if (entries.length > MAX_PUT_ENTRIES) {
      throw new RangeError(`storage.put: ${entries.length} entries, at most ${MAX_PUT_ENTRIES}`);
    }
    if (entries.some(([key, entry]) => this.tooBig?.(String(key), entry))) {
      throw new Error("storage.put: string or blob too big");
    }
    for (const [key, entry] of entries) {
      this.data.set(String(key), clone(entry));
    }
    this.afterCommit();
  }

  async delete(keyOrKeys) {
    const keys = Array.isArray(keyOrKeys) ? keyOrKeys : [keyOrKeys];
    // Cloudflare refuses a delete of more than 128 keys too.
    if (keys.length > MAX_PUT_ENTRIES) {
      throw new RangeError(`storage.delete: ${keys.length} keys, at most ${MAX_PUT_ENTRIES}`);
    }
    for (const key of keys) {
      this.data.delete(String(key));
    }
    this.afterCommit();
  }

  // Key order, as storage lists.
  async list({ prefix = "", start, end, limit = Infinity } = {}) {
    return new Map([...this.data]
      .filter(([key]) => key.startsWith(prefix) && (start === undefined || key >= start) && (end === undefined || key < end))
      .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
      .slice(0, limit)
      .map(([key, value]) => [key, clone(value)]));
  }

  async getAlarm() {
    return this.alarm;
  }

  async setAlarm(at) {
    this.alarm = at;
    this.afterCommit();
  }

  async deleteAlarm() {
    this.alarm = null;
    this.afterCommit();
  }

  // Transactions run one at a time, as a cell's storage runs them, so two that
  // overlap in time never both commit from the same snapshot.
  transaction(callback) {
    const run = async () => {
      const tx = new FakeStorage(this.data, true, this.alarm);
      tx.tooBig = this.tooBig;
      const result = await callback(tx);
      this.data = tx.data;
      this.alarm = tx.alarm;
      this.afterCommit();
      return result;
    };
    const done = (this.txTail ?? Promise.resolve()).then(run);
    this.txTail = done.catch(() => {});
    return done;
  }

  afterCommit() {
    if (this.staged) {
      return;
    }
    this.commits++;
    if (this.commits === this.crashAfter) {
      throw new SimulatedCrash("process stopped after a durable commit");
    }
  }
}

export function state(storage) {
  return {
    storage,
    acceptWebSocket() {},
    getWebSockets() { return []; },
    blockConcurrencyWhile(callback) { return callback(); },
    // Work a cell left running after its answer; settle with Promise.all.
    pending: [],
    waitUntil(promise) { this.pending.push(promise); },
  };
}

// One budgeted value of `bytes` under "key", or the given kv with nothing
// budgeted at all.
export function roomDoc({ bytes = 4, kv } = {}) {
  const meta = { appSlug: "appslug1", id: ROOM_ID, createdAt: 1, updatedAt: 1 };
  if (kv) {
    return { meta, kv, wire: {}, bytes: 0, seq: 0, budgetVersion: 0 };
  }
  const text = "a".repeat(bytes);
  return {
    meta,
    kv: { key: Buffer.from(text).toString("base64") },
    wire: { key: JSON.stringify(text) },
    bytes,
    seq: 7,
    budgetVersion: 0,
  };
}

export function putBody(text, appCap = 10) {
  return {
    key: "key",
    value: Buffer.from(text).toString("base64"),
    wire: JSON.stringify(text),
    roomCap: 100,
    keyCap: 10,
    appCap,
    now: 9,
  };
}

// The env a Denylist cell needs for its snapshot: a bucket holding text, and
// the namespace that names the cell.
export function denylistEnv() {
  const objects = new Map();
  return {
    DENYLIST: { idFromName: (name) => name },
    PAYLOADS: {
      objects,
      async get(key) {
        const text = objects.get(key);
        return text === undefined ? null : { body: new Response(text).body };
      },
      async put(key, text) { objects.set(key, text); },
      async delete(key) { objects.delete(key); },
    },
  };
}

// An Identity cell's paste index, whichever layout holds each entry
// (src/cells/owner-index.js): a keyed entry wins over the single value.
export function ownerEntries(storage) {
  const out = { ...(storage.data.get("entries") ?? {}) };
  for (const [key, entry] of storage.data) {
    if (key.startsWith("entry:")) {
      out[key.slice("entry:".length)] = entry;
    }
  }
  return out;
}
