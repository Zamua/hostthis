// The Worker's wrangler.jsonc as an object, for the tools that run it outside
// wrangler (worker/localrt, the tab image). JSONC: // comments outside
// strings are dropped before parsing.
import { readFileSync } from "node:fs";

export function readWranglerConfig(path) {
  const text = readFileSync(path, "utf8");
  return JSON.parse(text.replace(/("(?:\\.|[^"\\])*")|\/\/[^\n]*/g, (m, str) => str ?? ""));
}
