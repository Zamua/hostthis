// The built Worker under workerd (Miniflare, from worker/localrt) with the
// bindings wrangler.jsonc names. `skip` says why when the runtime is not
// installed.
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";

const workerDir = fileURLToPath(new URL("..", import.meta.url));

let Miniflare = null;
try {
  ({ Miniflare } = createRequire(`${workerDir}localrt/package.json`)("miniflare"));
} catch {
  // not installed
}
export const skip = Miniflare ? false : "worker/localrt is not installed";

export function runtime(bindings) {
  const config = JSON.parse(readFileSync(`${workerDir}wrangler.jsonc`, "utf8")
    .split("\n").filter((line) => !line.trim().startsWith("//")).join("\n"));
  return new Miniflare({
    modules: true,
    scriptPath: `${workerDir}dist/index.js`,
    modulesRoot: workerDir,
    modulesRules: [{ type: "ESModule", include: ["**/*.js"] }, { type: "CompiledWasm", include: ["**/*.wasm"] }],
    compatibilityDate: config.compatibility_date,
    cf: false,
    bindings,
    r2Buckets: Object.fromEntries(config.r2_buckets.map((b) => [b.binding, b.bucket_name])),
    durableObjectsPersist: false,
    durableObjects: Object.fromEntries(config.durable_objects.bindings
      .map((b) => [b.name, { className: b.class_name, useSQLite: true }])),
  });
}
