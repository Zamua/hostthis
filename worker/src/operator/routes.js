// The /operator/ paths (docs/spec/moderation.md "Operator routes"): what an operator's
// tools need from cells they can only name by object id, or from their stored
// form. Only the operator token reaches them (index.js).
import { logSubnet } from "../abuse-log.js";
import { FEED_CELL } from "../cells/feed.js";
import { cellCall } from "../cells/ops.js";
import { clientAddress } from "../rooms/policy.js";
import {
  cellJSON, ownerTotals, ownerTrace, pasteReport, roomPush, roomReport, roomSample, slugReport,
} from "./reports.js";

const SLUG = /^[a-z0-9]{4,32}$/;
const PAGE = 1000;

const bad = (error) => Response.json({ error }, { status: 400 });

// A batch of object ids, one report each; a cell that fails reports its error.
function batch(max, report, shape = (reports, _env) => reports) {
  return async (env, { ids }) => {
    if (!Array.isArray(ids) || ids.length > max || !ids.every((id) => typeof id === "string")) {
      return bad(`ids: up to ${max} strings`);
    }
    const reports = await Promise.all(ids.map((id) =>
      report(env, id).catch((error) => ({ id, error: String(error?.message ?? error) }))));
    return Response.json(await shape(reports, env));
  };
}

async function pastesAnswer(reports, env) {
  const owners = await ownerTotals(env, reports.map((r) => r._identity).filter(Boolean));
  for (const r of reports) delete r._identity;
  return { reports, owners };
}

async function idsByName(env, { pastes = [], rooms = [] }) {
  if (!Array.isArray(pastes) || !Array.isArray(rooms)) {
    return bad("pastes and rooms are lists");
  }
  return Response.json({
    pastes: pastes.map((slug) => env.PASTES.idFromName(slug).toString()),
    rooms: rooms.map(({ app, room }) => env.ROOMS.idFromName(`${app}|${room}`).toString()),
  });
}

// Every page of a cell's listing since a time.
async function allPages(stub, path, field) {
  const out = [];
  let start = null;
  do {
    const page = await cellJSON(stub, path + (start === null ? "" : `&start=${encodeURIComponent(start)}`));
    if (!page) {
      throw new Error(`${path.split("?")[0]} 404`);
    }
    out.push(...page[field]);
    start = page.next || null;
  } while (start !== null);
  return out;
}

const since = (url) => Number(url.searchParams.get("since")) || 0;

async function changes(env, _body, url) {
  const feed = env.FEED.get(env.FEED.idFromName(FEED_CELL));
  return Response.json({ entries: await allPages(feed, `/feed/since?at=${since(url)}&limit=${PAGE}`, "entries") });
}

async function roomIndex(env, _body, url) {
  const slug = url.searchParams.get("slug") ?? "";
  if (!SLUG.test(slug)) {
    return bad("slug");
  }
  const app = env.PASTES.get(env.PASTES.idFromName(slug));
  return Response.json({ rooms: await allPages(app, `/paste/roomindex?slug=${slug}&since=${since(url)}&limit=${PAGE}`, "rooms") });
}

async function versionManifest(env, _body, url) {
  const slug = url.searchParams.get("slug") ?? "";
  const ver = url.searchParams.get("ver") ?? "";
  if (!SLUG.test(slug) || !/^[1-9][0-9]*$/.test(ver) || !Number.isSafeInteger(Number(ver))) {
    return bad("slug and positive integer ver required");
  }
  const cell = env.PASTES.get(env.PASTES.idFromName(slug));
  const res = await cell.fetch(`https://cell/paste/operatormanifest?slug=${slug}&ver=${ver}`);
  const headers = new Headers(res.headers);
  headers.set("Cache-Control", "no-store");
  return new Response(res.body, { status: res.status, headers });
}

// Adds or drops entries of an app's room index; never touches a room.
const roomIndexWrite = (op) => (env, { slug, rooms }) =>
  SLUG.test(slug ?? "") ? cellCall(env.PASTES, slug, `/paste/${op}`, "slug", { rooms }) : bad("slug");

async function trace(env, { slug }) {
  return SLUG.test(slug ?? "") ? Response.json(await ownerTrace(env, slug)) : bad("slug");
}

// logged: the call changes something or reads what users wrote. The caps keep
// one request inside the runtime's subrequest limit; samples carry content, so
// theirs is smaller.
export const OPERATOR_ROUTES = {
  "/operator/version-manifest": { method: "GET", run: versionManifest, logged: true },
  "/operator/slugs": { method: "POST", run: batch(45, slugReport, (cells) => ({ cells })) },
  "/operator/pastes": { method: "POST", run: batch(16, pasteReport, pastesAnswer) },
  "/operator/rooms": { method: "POST", run: batch(45, roomReport) },
  "/operator/room-samples": { method: "POST", run: batch(10, roomSample), logged: true },
  "/operator/room-push": { method: "POST", run: batch(45, roomPush), logged: true },
  "/operator/ids": { method: "POST", run: idsByName },
  "/operator/changes": { method: "GET", run: changes },
  "/operator/room-index": { method: "GET", run: roomIndex },
  "/operator/room-index/add": { method: "POST", run: roomIndexWrite("roomindexadd"), logged: true },
  "/operator/room-index/drop": { method: "POST", run: roomIndexWrite("roomindexdrop"), logged: true },
  "/operator/owner-trace": { method: "POST", run: trace, logged: true },
};

// How many things a call named, for the log: never which.
const named = (body) => body?.ids?.length ?? body?.rooms?.length ?? 1;

export async function operatorRoute(request, env, url) {
  const route = Object.hasOwn(OPERATOR_ROUTES, url.pathname) ? OPERATOR_ROUTES[url.pathname] : undefined;
  if (!route) {
    return new Response("not found\n", { status: 404 });
  }
  if (request.method !== route.method) {
    return new Response("method not allowed\n", { status: 405 });
  }
  let body = {};
  if (route.method === "POST") {
    body = await request.json().catch(() => null);
    if (body === null || typeof body !== "object" || Array.isArray(body)) {
      return bad("invalid-body");
    }
  }
  if (route.logged) {
    console.log(JSON.stringify({
      event: "operator",
      route: url.pathname,
      count: named(body),
      subnet: logSubnet(clientAddress(request.headers, env.HOSTTHIS_CLIENT_IP_SOURCE, false)),
    }));
  }
  try {
    return await route.run(env, body, url);
  } catch (error) {
    return Response.json({ error: String(error?.message ?? error) }, { status: 502 });
  }
}
