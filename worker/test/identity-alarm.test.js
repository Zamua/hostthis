import assert from "node:assert/strict";
import test from "node:test";

import { Identity } from "../src/cells/identity.js";
import { FakeStorage, state } from "./harness.js";

const create = (slug) => ({
  slug, size: 10, generation: `g-${slug}`,
  intent: { kind: "create_paste", id: `i-${slug}`, subject: slug, fingerprint: "f" },
});
const settle = (slug) => ({ slug, generation: `g-${slug}`, intentId: `i-${slug}` });

for (const op of ["confirm", "release"]) {
  test(`${op} of the last create intent disarms the recovery alarm`, async () => {
    const storage = new FakeStorage();
    const cell = new Identity(state(storage), {});
    await cell.reserve(create("a"));
    await cell.reserve(create("b"));

    await cell[op](settle("a"));
    assert.notEqual(storage.alarm, null, "b is still outstanding");

    await cell[op](settle("b"));
    assert.equal(storage.alarm, null);
  });
}
