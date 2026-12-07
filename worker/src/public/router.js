// The router for public hostnames (docs/spec/metadata.md "Public and internal hosts",
// "The public surface"). It never passes a client request to a cell or the
// payload bucket: any call it makes is built from values it parsed.

import { noteRoomResponse } from "../abuse-log.js";
import { addressText, clientAddress } from "../rooms/policy.js";
import { serveRooms } from "../rooms/routes.js";
import { serveSolid } from "../solid/link.js";
import { byteStringBytes, goText } from "../rooms/wire.js";
import { isAssetPath, serveAsset } from "./assets.js";
import { serveHealth } from "./health.js";
import { appSlugOfHost, FORWARDED_HOST, normalizeHost, parseSlug, slugHostSuffix } from "./host.js";
import { cleanRedirect, decodePath, subtreeRedirect } from "./path.js";
import { queryFlags } from "./request.js";
import { notFound } from "./responses.js";

export { notFound };

// The answer Go's server gives a request line it cannot parse.
function badRequest() {
  return new Response("400 Bad Request", {
    status: 400,
    headers: { "Content-Type": "text/plain; charset=utf-8" },
  });
}

// The app a request addresses, { slug, path, mount, host } with path decoded,
// mount the URL path it is served under ("" on its own host) and host the
// app's own host: a site name reads as its slug's, so the edge cache and the
// slug's purges cover both names. Null for no app.
function appOf(host, apex, suffix, urlMode, path, env) {
  const slug = appSlugOfHost(host, suffix, env);
  if (slug) {
    return { slug, path, mount: "", host: `${slug}${suffix}` };
  }
  if (urlMode !== "path" || host !== apex || !path.startsWith("/p/")) {
    return null;
  }
  const after = path.slice(3);
  const slash = after.indexOf("/");
  const pathSlug = parseSlug(slash < 0 ? after : after.slice(0, slash));
  return pathSlug && { slug: pathSlug, path: `/${slash < 0 ? "" : after.slice(slash + 1)}`, mount: `/p/${pathSlug}`, host };
}

const CLIENT_IP_SOURCES = ["cf-connecting-ip", "xff-rightmost"];
let clientIPSourceWarned = false;

// A direct request's client address comes from HOSTTHIS_CLIENT_IP_SOURCE;
// without it the room creation limit puts every client in one bucket. Logged
// once per isolate, never refused.
function warnClientIPSource(env) {
  if (clientIPSourceWarned || CLIENT_IP_SOURCES.includes(env.HOSTTHIS_CLIENT_IP_SOURCE)) {
    return;
  }
  clientIPSourceWarned = true;
  console.warn(`warn: HOSTTHIS_CLIENT_IP_SOURCE is ${JSON.stringify(env.HOSTTHIS_CLIENT_IP_SOURCE ?? null)}, `
    + `not one of ${CLIENT_IP_SOURCES.join(", ")}: every direct client shares one room creation bucket`);
}

// host is the normalized public host: the request's own, or the forwarded one.
// surface.reads serves an app's read path (src/public/surface.js), and
// surface.ctx is the request's execution context.
export async function publicRouter(request, env, host, forwarded = false, surface = {}) {
  if (!forwarded) {
    warnClientIPSource(env);
  }
  const res = await route(request, env, host, forwarded, surface);
  // As Go's server does, a HEAD gets the GET's status and headers, no body.
  if (request.method !== "HEAD" || res.body === null || res.status < 200 || res.webSocket) {
    return res;
  }
  await res.body.cancel();
  return new Response(null, { status: res.status, statusText: res.statusText, headers: res.headers });
}

async function route(request, env, host, forwarded, surface) {
  const apex = normalizeHost(env.HOSTTHIS_APEX_DOMAIN ?? "");
  const pathMode = env.HOSTTHIS_URL_MODE === "path";
  const url = new URL(request.url);
  const path = decodePath(url.pathname);
  if (path === null) {
    return badRequest();
  }
  const redirect = subtreeRedirect(request.method, url.pathname, url.search)
    ?? cleanRedirect(request.method, url.pathname, url.search);
  if (redirect) {
    return redirect;
  }
  // As in hostthisd, the assets and health answer on every host.
  if (isAssetPath(url.pathname)) {
    return serveAsset(request, env, path);
  }
  const health = serveHealth(path);
  if (health) {
    return health;
  }
  if (host === apex) {
    const solid = await serveSolid(request, env, path, url);
    if (solid) {
      return solid;
    }
  }
  const suffix = slugHostSuffix(env);
  const app = appOf(host, apex, suffix, pathMode ? "path" : "subdomain", path, env);
  if (!app) {
    return notFound();
  }
  const rawHost = forwarded ? request.headers.get(FORWARDED_HOST).trim() : url.host;
  const rooms = await serveRooms(request, env, app.slug, app.path, { forwarded, host: rawHost });
  if (rooms) {
    noteRoomResponse(request, env, forwarded, app.path, rooms.status);
    return rooms;
  }
  if (!surface.reads) {
    return notFound();
  }
  return surface.reads(request, env, surface.ctx, {
    slug: app.slug,
    path: goText(byteStringBytes(app.path)),
    host: app.host,
    mount: app.mount,
    flags: queryFlags(url.search.slice(1)),
    // For the read path's error log only.
    addr: addressText(clientAddress(request.headers, env.HOSTTHIS_CLIENT_IP_SOURCE, forwarded)),
  });
}
