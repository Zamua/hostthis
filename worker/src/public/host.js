// Host names as the router compares them. Pure functions, no I/O.

// Names the public host when the internal router forwards a public request.
export const FORWARDED_HOST = "X-Hostthis-Forwarded-Host";
// The client address of a forwarded request.
export const FORWARDED_CLIENT_IP = "X-Hostthis-Client-IP";

// Lowercase, without a port or one trailing dot. A bracketed IPv6 literal
// keeps its brackets: its colons sit inside them, so only a trailing ":<port>"
// can match.
export function normalizeHost(value) {
  const host = String(value).trim().toLowerCase().replace(/:\d*$/, "");
  return host.endsWith(".") ? host.slice(0, -1) : host;
}

// Both arguments normalized.
export function withinApex(host, apex) {
  return host === apex || host.endsWith(`.${apex}`);
}

// Dot-separated labels of letters, digits and hyphens.
export function isHostname(host) {
  return /^[a-z0-9-]+(\.[a-z0-9-]+)*$/.test(host);
}

// domain.ParseSlug.
export function parseSlug(text) {
  return /^[abcdefghijkmnpqrstuvwxyz23456789]{8}$/.test(text) ? text : null;
}

// What follows the slug in an app's host: ".<apex>", or the flat suffix
// HOSTTHIS_SLUG_HOST_SUFFIX names ("-staging.example.com" serves
// "<slug>-staging.example.com"). Empty without either.
export function slugHostSuffix(env) {
  const flat = normalizeHost(env?.HOSTTHIS_SLUG_HOST_SUFFIX ?? "");
  if (flat) {
    return flat;
  }
  const apex = normalizeHost(env?.HOSTTHIS_APEX_DOMAIN ?? "");
  return apex ? `.${apex}` : "";
}

// The slug of "<slug><suffix>" whose prefix parses as a slug, else null.
// host normalized.
export function slugOfHost(host, suffix) {
  if (!suffix || !host.endsWith(suffix)) {
    return null;
  }
  return parseSlug(host.slice(0, -suffix.length));
}

// HOSTTHIS_SITE_NAMES, "<name>=<slug>,...": a name serves that slug's app at
// "<name><suffix>", as "<slug><suffix>" does. A name is one DNS label that
// never parses as a slug (so no generated or claimed slug can take it); an
// entry that breaks a rule is skipped with a warning. Parsed once per value.
/** @type {{raw: string | null, names: Map<string, string>}} */
let namesFor = { raw: null, names: new Map() };
export function siteNames(env) {
  const raw = String(env?.HOSTTHIS_SITE_NAMES ?? "");
  if (namesFor.raw === raw) {
    return namesFor.names;
  }
  const names = new Map();
  for (const entry of raw.split(",").map((e) => e.trim()).filter(Boolean)) {
    const eq = entry.indexOf("=");
    const name = normalizeHost(entry.slice(0, eq));
    const slug = parseSlug(entry.slice(eq + 1).trim());
    if (eq < 0 || !/^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(name) || parseSlug(name) || !slug || names.has(name)) {
      console.warn(`warn: HOSTTHIS_SITE_NAMES entry ${JSON.stringify(entry)} skipped: want <name>=<slug>, `
        + "a unique DNS label that is not itself a slug");
      continue;
    }
    names.set(name, slug);
  }
  namesFor = { raw, names };
  return names;
}

// The slug an app host addresses: "<slug><suffix>", or a site name's
// "<name><suffix>". Null for any other host. host normalized.
export function appSlugOfHost(host, suffix, env) {
  const slug = slugOfHost(host, suffix);
  if (slug || !suffix || !host.endsWith(suffix)) {
    return slug;
  }
  return siteNames(env).get(host.slice(0, -suffix.length)) ?? null;
}

// The host as the routers see it: a name HOSTTHIS_APEX_ALIASES lists (comma
// separated) is answered exactly as the apex, so one deployment can be reached
// by a short name and a full one. Only the name itself: what lies under an
// alias is not the apex's. host normalized.
export function apexAliasOf(host, env) {
  const apex = normalizeHost(env?.HOSTTHIS_APEX_DOMAIN ?? "");
  if (!apex) {
    return host;
  }
  const aliases = String(env?.HOSTTHIS_APEX_ALIASES ?? "").split(",").map(normalizeHost).filter(Boolean);
  return aliases.includes(host) ? apex : host;
}

// A host the public router serves: the apex, a name under it, or an app's host.
// The hosts HOSTTHIS_INTERNAL_HOSTS names, the only ones the internal router
// answers on; empty when it answers on any host that is not public.
export function internalHosts(env) {
  return String(env.HOSTTHIS_INTERNAL_HOSTS ?? "").split(",").map((name) => normalizeHost(name)).filter(Boolean);
}

export function publicHost(host, apex, suffix, env) {
  return withinApex(host, apex) || appSlugOfHost(host, suffix, env) !== null;
}
