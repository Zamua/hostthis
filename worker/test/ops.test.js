import assert from "node:assert/strict";
import test from "node:test";

import { Identity } from "../src/cells/identity.js";
import { FakeStorage, state } from "./harness.js";

function post(op, body) {
  return new Request(`https://cell/identity/${op}?identity=owner`, { method: "POST", body });
}

test("an op named after an Object member is unknown, not a crash", async () => {
  const cell = new Identity(state(new FakeStorage()), {});
  for (const op of ["constructor", "toString", "hasOwnProperty", "__proto__"]) {
    const res = await cell.fetch(post(op, "{}"));
    assert.equal(res.status, 404, op);
  }
  const res = await cell.fetch(new Request("https://cell/?op=valueOf", { method: "POST", body: "{}" }));
  assert.equal(res.status, 404);
});

test("a mutation without a JSON object body is a 400", async () => {
  const cell = new Identity(state(new FakeStorage()), {});
  for (const body of [undefined, "", "not json", "null", "[]", "7"]) {
    const res = await cell.fetch(post("reserve", body));
    assert.equal(res.status, 400, String(body));
    assert.deepEqual(await res.json(), { error: "invalid-body" });
  }
});

test("reserve takes only an unsigned integer size", async () => {
  const cell = new Identity(state(new FakeStorage()), {});
  for (const size of [-1, 1.5, "3", null, 2 ** 53]) {
    const res = await cell.reserve({ slug: "newslug2", generation: "g", size });
    assert.equal(res.status, 400, String(size));
    assert.deepEqual(await res.json(), { error: "invalid-size" });
  }
  // NaN and Infinity cannot travel in JSON; a direct call still refuses them.
  for (const size of [NaN, Infinity]) {
    assert.equal((await cell.reserve({ slug: "newslug2", generation: "g", size })).status, 400);
  }
});
