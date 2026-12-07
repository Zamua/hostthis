// node worker/celld/project.mjs <dir>: writes a celld project there, the built
// bundle and its modules beside celld's config. Run `make bundle` first. Files
// already in <dir> stay, so celld's local state survives a rewrite.
import { cpSync, mkdirSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

import { celldConfig } from "./config.mjs";

const out = process.argv[2];
if (!out) {
  process.stderr.write("usage: project.mjs <dir>\n");
  process.exit(2);
}
const worker = fileURLToPath(new URL("..", import.meta.url));
mkdirSync(out, { recursive: true });
cpSync(join(worker, "dist"), join(out, "dist"), { recursive: true });
writeFileSync(join(out, "wrangler.json"), JSON.stringify(celldConfig(join(worker, "wrangler.jsonc")), null, 2) + "\n");
