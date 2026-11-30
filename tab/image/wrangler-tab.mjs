// node wrangler-tab.mjs worker/wrangler.jsonc: the Worker's celld config for
// the tab image, on stdout. It adds the static assets binding (the renderer
// assets and the landing page); the Durable Objects and migrations are the
// Worker's own.
import fs from "node:fs";

const text = fs.readFileSync(process.argv[2], "utf8");
// Drop // comments outside strings, then parse.
const json = text.replace(/("(?:\\.|[^"\\])*")|\/\/[^\n]*/g, (m, str) => str ?? "");
const config = JSON.parse(json);
config.assets = { directory: "dist/assets", binding: "ASSETS" };
process.stdout.write(JSON.stringify(config, null, 2) + "\n");
