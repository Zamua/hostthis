// An owner's paste index in their Identity cell: one stored value per entry
// (`entry:<slug>`), so a write costs one entry, not the whole index. Cells
// written before this kept every entry in one value, `entries`; reads take
// both, a keyed entry winning, and a write moves its entry out of that value.
// docs/spec/metadata.md "Cell taxonomy".
export const ENTRY_PREFIX = "entry:";
export const LEGACY_ENTRIES = "entries";

// On: every write keys its entry and takes it out of the single value. Off,
// new entries would join the single value and keyed ones stay keyed; a release
// with it off reads what this one writes, so it is a safe rollback.
export const KEYED_WRITES = true;

const entryKey = (slug) => ENTRY_PREFIX + slug;

export class OwnerIndex {
  // `storage` is the cell storage or a transaction over it.
  constructor(storage, { keyed = KEYED_WRITES } = {}) {
    this.storage = storage;
    this.keyed = keyed;
  }

  // Every entry, by slug.
  async all() {
    const out = { ...((await this.storage.get(LEGACY_ENTRIES)) ?? {}) };
    for (const [key, entry] of await this.storage.list({ prefix: ENTRY_PREFIX })) {
      out[key.slice(ENTRY_PREFIX.length)] = entry;
    }
    return out;
  }

  async get(slug) {
    return (await this.storage.get(entryKey(slug)))
      ?? ((await this.storage.get(LEGACY_ENTRIES)) ?? {})[slug];
  }

  async put(slug, entry) {
    const keyed = await this.storage.get(entryKey(slug)) !== undefined;
    if (this.keyed || keyed) {
      await this.storage.put(entryKey(slug), entry);
      await this.dropLegacy(slug);
      return;
    }
    const legacy = (await this.storage.get(LEGACY_ENTRIES)) ?? {};
    legacy[slug] = entry;
    await this.storage.put(LEGACY_ENTRIES, legacy);
  }

  async delete(slug) {
    await this.storage.delete(entryKey(slug));
    await this.dropLegacy(slug);
  }

  async dropLegacy(slug) {
    const legacy = await this.storage.get(LEGACY_ENTRIES);
    if (!legacy || !(slug in legacy)) {
      return;
    }
    delete legacy[slug];
    if (Object.keys(legacy).length === 0) {
      await this.storage.delete(LEGACY_ENTRIES);
    } else {
      await this.storage.put(LEGACY_ENTRIES, legacy);
    }
  }
}
