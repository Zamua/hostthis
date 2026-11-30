import assert from "node:assert/strict";
import test from "node:test";

import { apexAliasOf } from "../src/public/host.js";
import { APEX, HI, hiRow, SLUG, TOKEN, world } from "./public-world.js";

const ALIAS = "paste.tail-net.example";

test("an alias names the apex itself, nothing under it", () => {
  const env = { HOSTTHIS_APEX_DOMAIN: APEX, HOSTTHIS_APEX_ALIASES: ` ${ALIAS.toUpperCase()}. , other.example` };
  assert.equal(apexAliasOf(ALIAS, env), APEX);
  assert.equal(apexAliasOf("other.example", env), APEX);
  for (const host of [`x.${ALIAS}`, `${SLUG}.${ALIAS}`, "example", APEX, `${SLUG}.${APEX}`]) {
    assert.equal(apexAliasOf(host, env), host === APEX ? APEX : host, host);
  }
  assert.equal(apexAliasOf(ALIAS, { HOSTTHIS_APEX_ALIASES: ALIAS }), ALIAS, "no apex, no alias");
  assert.equal(apexAliasOf(ALIAS, { HOSTTHIS_APEX_DOMAIN: APEX }), ALIAS);
});

test("in path mode an alias serves the apex's pastes, and still not the internal routes", async () => {
  const w = world({ HOSTTHIS_URL_MODE: "path", HOSTTHIS_APEX_ALIASES: ALIAS });
  w.row(SLUG, hiRow());
  w.blob("uploads/a/0", HI);
  const apex = await w.fetch(`http://${APEX}/p/${SLUG}/`);
  const alias = await w.fetch(`http://${ALIAS}/p/${SLUG}/`);
  assert.equal(alias.status, apex.status);
  assert.equal(alias.status, 200);
  assert.equal(await alias.text(), await apex.text());
  // The alias is a public host, so a token does not open the internal routes.
  const blob = await w.fetch(`http://${ALIAS}/blob?key=uploads/a/0`, { headers: { Authorization: `Bearer ${TOKEN}` } });
  assert.equal(blob.status, 404);
  const unlisted = await w.fetch(`http://${SLUG}.${ALIAS}/p/${SLUG}/`);
  assert.notEqual(unlisted.status, 200);
});
