import assert from "node:assert/strict";
import test from "node:test";

import { appSlugOfHost, parseSlug, publicHost, siteNames } from "../src/public/host.js";
import { publicRouter } from "../src/public/router.js";
import { allowedPodUrl } from "../src/solid/net.js";
import { APEX, HI, hiRow, SLUG, world } from "./public-world.js";

const NAMES = { HOSTTHIS_SITE_NAMES: `unkernel=${SLUG}` };

test("a site name is a DNS label that never parses as a slug", () => {
  const warn = console.warn;
  const warned = [];
  console.warn = (m) => warned.push(m);
  try {
    const names = siteNames({
      HOSTTHIS_SITE_NAMES: ` Unkernel = ${SLUG} ,abcdefgh=${SLUG},bad_name=${SLUG},docs=notaslug,noequals,`
        + `-x=${SLUG},unkernel=${SLUG}`,
    });
    assert.deepEqual([...names], [["unkernel", SLUG]]);
    // A slug-shaped name could be taken by a generated or claimed slug.
    assert.ok(parseSlug("abcdefgh"));
    assert.equal(warned.length, 6);
  } finally {
    console.warn = warn;
  }
  assert.equal(siteNames({}).size, 0);
});

test("a site name addresses its slug under the slug suffix only", () => {
  const env = { HOSTTHIS_APEX_DOMAIN: APEX, ...NAMES };
  const suffix = `.${APEX}`;
  assert.equal(appSlugOfHost(`unkernel.${APEX}`, suffix, env), SLUG);
  assert.equal(appSlugOfHost(`${SLUG}.${APEX}`, suffix, env), SLUG);
  for (const host of [APEX, `docs.${APEX}`, `x.unkernel.${APEX}`, "unkernel.example", "unkernel"]) {
    assert.equal(appSlugOfHost(host, suffix, env), null, host);
  }
  const flat = { ...env, HOSTTHIS_SLUG_HOST_SUFFIX: "-staging.example.com" };
  assert.equal(appSlugOfHost("unkernel-staging.example.com", "-staging.example.com", flat), SLUG);
  assert.ok(publicHost("unkernel-staging.example.com", APEX, "-staging.example.com", flat));
  assert.ok(!publicHost("unkernel-staging.example.com", APEX, "-staging.example.com", { HOSTTHIS_APEX_DOMAIN: APEX }));
});

test("a site name serves its slug's app, as the slug's own host does", async () => {
  const w = world(NAMES);
  w.row(SLUG, hiRow());
  w.blob("uploads/a/0", HI);
  const bySlug = await w.fetch(`https://${SLUG}.${APEX}/`);
  const byName = await w.fetch(`https://unkernel.${APEX}/`);
  assert.equal(bySlug.status, 200);
  assert.equal(byName.status, bySlug.status);
  assert.equal(await byName.text(), await bySlug.text());
  assert.equal((await w.fetch(`https://other.${APEX}/`)).status, 404);
  assert.equal((await world().fetch(`https://unkernel.${APEX}/`)).status, 404, "no name without config");
});

test("a site name reads under its slug's host, so the slug's purges cover it", async () => {
  const env = { HOSTTHIS_APEX_DOMAIN: APEX, ...NAMES };
  const targets = [];
  const surface = { reads: async (_r, _e, _c, target) => (targets.push(target), new Response("ok")) };
  for (const host of [`unkernel.${APEX}`, `${SLUG}.${APEX}`]) {
    await publicRouter(new Request(`https://${host}/a`), env, host, false, surface);
  }
  assert.deepEqual(targets.map((t) => [t.slug, t.host, t.mount]), [
    [SLUG, `${SLUG}.${APEX}`, ""],
    [SLUG, `${SLUG}.${APEX}`, ""],
  ]);
});

test("a pod address may not be a site name's host", () => {
  const flat = { HOSTTHIS_APEX_DOMAIN: `staging.${APEX}`, HOSTTHIS_SLUG_HOST_SUFFIX: `-staging.${APEX}`, ...NAMES };
  assert.equal(allowedPodUrl(`https://unkernel-staging.${APEX}/profile`, flat), false);
  assert.equal(allowedPodUrl(`https://unkernel-staging.${APEX}/profile`, { ...flat, HOSTTHIS_SITE_NAMES: "" }), true);
});
