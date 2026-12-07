// node wrangler-tab.mjs worker/wrangler.jsonc: the Worker's celld config for
// the tab image, on stdout. It adds the static assets binding: the renderer
// assets, and the apex pages hostthisd renders for this instance's name (see
// hostthis-run). The Durable Objects and migrations are the Worker's own.
import { celldConfig } from "../../worker/celld/config.mjs";

const config = celldConfig(process.argv[2]);
config.assets = { directory: "dist/assets", binding: "ASSETS" };
process.stdout.write(JSON.stringify(config, null, 2) + "\n");
