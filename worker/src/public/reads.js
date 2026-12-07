// The read path: one slug's answer from its Paste cell, mapped to the response
// hostthisd gives for the same case (docs/spec/metadata.md "The public surface").
import { StorageOfflineError, reportingErrors } from "./blobs.js";
import { entryValidator } from "../read.js";
import { notModified } from "./conditional.js";
import { goStringList } from "./gojson.js";
import { formatHTTPDate } from "./httpdate.js";
import { exactLength } from "./length.js";
import { FAILED_PAGE } from "./pages.js";
import { parseRange, sliceStream } from "./range.js";
import { goError, methodNotAllowed, notFound, sized } from "./responses.js";
import { rawContentType, renderShell } from "./shells.js";

// Every content response's: stored by any cache, revalidated before each reuse.
export const CONTENT_CACHE_CONTROL = "public, no-cache";
// A file under a prefix its owner declared immutable (SPEC "Immutable paths").
export const IMMUTABLE_CACHE_CONTROL = "public, max-age=31536000, immutable";

// The 404s the edge may keep (caches.js), by why the read answered one: a path
// a directory does not hold, any path off a document's root, or a quarantined
// slug. An unknown slug's 404 is none of them.
export const MISSING_PATH = "missing-path";
export const ROOT_ONLY = "root-only";
export const QUARANTINED = "quarantined";
const kept404s = new WeakMap();
const kept = (why, res) => {
  kept404s.set(res, why);
  return res;
};
export const why404 = (res) => kept404s.get(res);

// A shell, and everything else hostthis writes itself, never captures.
const PERMISSIONS_POLICY = "camera=(), microphone=(), geolocation=(), usb=(), payment=()";
// Stored bytes may capture on their own origin, for WebRTC (SPEC "WebRTC").
const STORED_PERMISSIONS_POLICY = "camera=(self), microphone=(self), display-capture=(self), geolocation=(), usb=(), payment=()";
const HTML = "text/html; charset=utf-8";

// Page code may load and connect over https/wss only (no localhost, LAN or
// metadata addresses), and forms stay on their own origin.
const SANDBOX_POLICY = "default-src 'self' https: data: blob: 'unsafe-inline' 'unsafe-eval'; connect-src 'self' https: wss:; form-action 'self'";

const ROBOTS_TAG = "noindex, nofollow";

// A stored file is never content-sniffed: its type comes from its extension.
const NOSNIFF = "nosniff";

// FNV-1a over the policy, the robots rule and the sniffing rule: a stored
// file's ETag carries it, so a header change gives every cached copy a new
// validator (a cache does not refresh a stored copy's headers from a 304).
const SANDBOX_TAG = (() => {
  let h = 0x811c9dc5;
  for (const b of new TextEncoder().encode(`${SANDBOX_POLICY}\n${ROBOTS_TAG}\n${NOSNIFF}`)) {
    h = Math.imul(h ^ b, 0x01000193) >>> 0;
  }
  return h.toString(16).padStart(8, "0");
})();

// A stored file's ETag: its validator tagged with the header set.
export function storedETag(validator) {
  return `"${validator}-p${SANDBOX_TAG}"`;
}

// A shell's ETag: its template version, plus a digest of the title it
// carries, so a rename or a version with another title revalidates to the new
// page. An untitled shell keeps the bare version it always had.
export async function shellETag(version, title) {
  if (!title) {
    return `"${version}"`;
  }
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(title)));
  const hex = [...digest.subarray(0, 8)].map((b) => b.toString(16).padStart(2, "0")).join("");
  return `"${version}-t${hex}"`;
}

function sandbox() {
  return {
    "X-Frame-Options": "DENY",
    "Referrer-Policy": "no-referrer",
    "X-Robots-Tag": ROBOTS_TAG,
    "X-Content-Type-Options": NOSNIFF,
  };
}

// A failed read names the slug and the client's address, so the operator can
// attribute it.
function warn(target, cause) {
  console.warn(`warn: read 500: slug=${target.slug} addr=${target.addr ?? "unknown"} ${cause}`);
}

// A read-path 5xx is bare, as hostthisd's: its text, and nothing a cache may
// keep.
function failure(message = "internal error") {
  return goError(500, message, { "Cache-Control": "no-store" });
}

// The owner's pod holds the bytes and is not answering (docs/spec/blobs.md "Pod storage").
function storageOffline() {
  return goError(503, "this paste's storage is offline right now", { "Cache-Control": "no-store", "Retry-After": "300" });
}

// The answer for target, from a request built of parsed values alone.
async function resolveAnswer(env, { slug, path, flags }) {
  const query = new URLSearchParams({ slug, path });
  if (flags.raw) query.set("raw", "1");
  if (flags.files) query.set("files", "1");
  const cell = env.PASTES.get(env.PASTES.idFromName(slug));
  const res = await cell.fetch(new Request(`https://cell/paste/resolve?${query}`));
  if (!res.ok) {
    throw new Error(`resolve answered ${res.status}`);
  }
  return res.json();
}

// A slug with nothing to serve (never made, deleted or quarantined) also tells
// the browser to drop what an earlier upload left on its origin: a service
// worker it registered would otherwise keep answering for a taken-down page.
// Only on the slug's own origin; in path mode every slug shares the apex.
function gone(target) {
  const res = notFound();
  if (target.mount === "") {
    res.headers.set("Clear-Site-Data", '"cache", "storage"');
  }
  return res;
}

function statusPage(status, page, extra) {
  const headers = { ...sandbox(), "Content-Type": HTML, "Cache-Control": "no-store", ...extra };
  return sized(page, { status, headers });
}

// openBlob(env, entry, ctx) returns the entry's decoded bytes as a stream, or
// throws.
export function readPath(openBlob) {
  return async function read(request, env, ctx, target) {
    const { method } = request;
    if (method !== "GET" && method !== "HEAD") {
      return methodNotAllowed();
    }
    let answer;
    try {
      answer = await resolveAnswer(env, target);
    } catch (error) {
      warn(target, `metadata resolve: ${error.message}`);
      return failure();
    }
    if (answer.found === false) {
      return answer.quarantined ? kept(QUARANTINED, gone(target)) : gone(target);
    }
    if (answer.status === "failed") {
      return statusPage(410, FAILED_PAGE, {});
    }

    const { kind, updatedAt, entry } = answer;
    // The validators and the cache posture, on a 200 and a 304 alike.
    const content = (etag, permissions = PERMISSIONS_POLICY) => ({
      ...sandbox(),
      "Permissions-Policy": permissions,
      "Cache-Control": CONTENT_CACHE_CONTROL,
      "ETag": etag,
      "Last-Modified": formatHTTPDate(updatedAt),
    });
    const unchanged = (headers) => notModified(request.headers, headers.ETag, updatedAt);

    const stored = async (contentType, what) => {
      const headers = content(storedETag(entryValidator(entry)), STORED_PERMISSIONS_POLICY);
      if (entry.immutable) {
        headers["Cache-Control"] = IMMUTABLE_CACHE_CONTROL;
      }
      if (unchanged(headers)) {
        return new Response(null, { status: 304, headers });
      }
      // Never on a 304: a cache applies a 304's headers to the response it
      // stored, and a shell's stricter policy must not be replaced.
      headers["Content-Security-Policy"] = SANDBOX_POLICY;
      const size = entry.decodedSize;
      const sized = Number.isSafeInteger(size) && size > 0;
      let range = { verdict: "ignored" };
      if (sized) {
        headers["Accept-Ranges"] = "bytes";
        const ifRange = request.headers.get("If-Range");
        if (ifRange === null || ifRange === headers.ETag) {
          range = parseRange(request.headers.get("Range"), size);
        }
        if (range.verdict === "unsatisfiable") {
          headers["Content-Range"] = `bytes */${size}`;
          return new Response(null, { status: 416, headers });
        }
      }
      const partial = range.verdict === "satisfiable";
      const status = partial ? 206 : 200;
      if (partial) {
        headers["Content-Range"] = `bytes ${range.start}-${range.start + range.length - 1}/${size}`;
      }
      headers["Content-Type"] = contentType;
      if (method === "HEAD") {
        // The length the GET would state, with no payload read.
        if (sized) {
          headers["Content-Length"] = String(partial ? range.length : size);
        }
        return new Response(null, { status, headers });
      }
      let body;
      try {
        body = await openBlob(env, entry, ctx);
      } catch (error) {
        warn(target, `${what} blob read: ${error.message}`);
        return error instanceof StorageOfflineError ? storageOffline() : failure();
      }
      // Held to its recorded decoded length, damage found after the headers
      // leaves a body short of its Content-Length. An entry without one
      // states none: a runtime may end its errored body as if whole. A range
      // short of the end cannot see the frame checksum.
      if (partial && range.start + range.length < size) {
        headers["Content-Length"] = String(range.length);
        body = sliceStream(body, range.start, range.length);
      } else if (partial) {
        headers["Content-Length"] = String(range.length);
        body = sliceStream(exactLength(body, size), range.start, range.length);
      } else if (sized) {
        headers["Content-Length"] = String(size);
        body = exactLength(body, size);
      }
      const reported = reportingErrors(body, (error) => warn(target, `${what} blob read: ${error.message}`));
      return new Response(reported, { status, headers });
    };

    // A site's own 404.html answering a miss (read.js): its bytes under the
    // stored-bytes policy, as HTML, with a 404 no cache keeps. It carries no
    // validators and ignores Range, so no 304 or 206 ever stands for a miss.
    const notFoundPage = async () => {
      const headers = {
        ...sandbox(),
        "Permissions-Policy": STORED_PERMISSIONS_POLICY,
        "Content-Security-Policy": SANDBOX_POLICY,
        "Cache-Control": "no-store",
        "Content-Type": HTML,
      };
      const size = entry.decodedSize;
      const sized = Number.isSafeInteger(size) && size > 0;
      if (sized) {
        headers["Content-Length"] = String(size);
      }
      if (method === "HEAD") {
        return kept(MISSING_PATH, new Response(null, { status: 404, headers }));
      }
      let body;
      try {
        body = await openBlob(env, entry, ctx);
      } catch (error) {
        warn(target, `404 page blob read: ${error.message}`);
        return error instanceof StorageOfflineError ? storageOffline() : failure();
      }
      if (sized) {
        body = exactLength(body, size);
      }
      const reported = reportingErrors(body, (error) => warn(target, `404 page blob read: ${error.message}`));
      return kept(MISSING_PATH, new Response(reported, { status: 404, headers }));
    };

    const shellPage = async (shellKind, title) => {
      const shell = renderShell(shellKind, title);
      if (!shell) {
        warn(target, `unsupported stored kind ${JSON.stringify(kind)}`);
        return failure("unsupported kind");
      }
      const headers = content(await shellETag(shell.version, title));
      if (unchanged(headers)) {
        return new Response(null, { status: 304, headers });
      }
      headers["Content-Security-Policy"] = shell.csp;
      headers["Content-Type"] = HTML;
      return sized(shell.body, { headers });
    };

    switch (answer.action) {
      case "notfound":
        return kept(answer.rootOnly ? ROOT_ONLY : MISSING_PATH, notFound());
      case "notfoundpage":
        return notFoundPage();
      case "html":
        return stored(HTML, "html");
      case "raw":
        return stored(rawContentType(kind) ?? "text/plain; charset=utf-8", `raw ${kind}`);
      case "file":
        return stored(entry.contentType || "application/octet-stream", "file");
      case "kbraw":
        return stored(rawContentType("knowledgebase"), "document");
      case "shell":
      case "kbshell":
        return shellPage(answer.shell, answer.title ?? "");
      case "files": {
        const headers = content(`"files-${answer.uploadId}"`);
        if (unchanged(headers)) {
          return new Response(null, { status: 304, headers });
        }
        headers["Content-Type"] = "application/json; charset=utf-8";
        return sized(goStringList(answer.files), { headers });
      }
      default:
        warn(target, `unknown resolve action ${JSON.stringify(answer.action)}`);
        return failure();
    }
  };
}
