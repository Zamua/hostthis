// web/vendored.json names every third-party file the product ships, so one
// cannot change, or arrive, without its version and licence.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("../..", import.meta.url));
const read = (path) => readFileSync(join(root, path));
const { libraries, own } = JSON.parse(read("web/vendored.json"));

test("every shell file is our own or a listed library's", () => {
  const present = readdirSync(join(root, "web/shells"), { recursive: true, withFileTypes: true })
    .filter((e) => e.isFile() && !e.name.startsWith("."))
    .map((e) => relative(root, join(e.parentPath, e.name)));
  const listed = [...own, ...libraries.flatMap((l) => Object.keys(l.files))].filter((f) => f.startsWith("web/shells/"));
  assert.deepEqual(listed.sort(), present.sort());
});

test("a library's files are the bytes recorded, and its licence texts are here", () => {
  for (const { name, version, license, source, licenseFiles, files } of libraries) {
    assert.ok(version && license && source, name);
    assert.ok(licenseFiles.length > 0, `${name} has no licence text`);
    for (const path of licenseFiles) assert.ok(read(path).length > 0, path);
    for (const [path, sha256] of Object.entries(files)) {
      assert.equal(createHash("sha256").update(read(path)).digest("hex"), sha256, `${path} is not the ${name} ${version} recorded`);
    }
  }
});
