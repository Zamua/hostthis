// The Worker's config for celld: the deploy config's bindings and migrations,
// with celld's own settings over it (docs/CELLD.md).
import { fileURLToPath } from "node:url";

import { readWranglerConfig } from "../build/wrangler-config.mjs";

const SETTINGS = fileURLToPath(new URL("settings.jsonc", import.meta.url));

export function celldConfig(deployConfig) {
  return { ...readWranglerConfig(deployConfig), ...readWranglerConfig(SETTINGS) };
}
