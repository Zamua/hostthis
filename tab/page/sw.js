// Serves the kernel's reads of the image from this browser's Cache Storage,
// where the page keeps the one current version (see app.js). A same-origin
// URL, unlike a blob: one, passes a connect-src 'self' policy. The page's own
// requests (cache: "no-store"), and any read with no cached image, go to the
// network.
const IMAGE_CACHE = "hostthis-tab-image";
const IMAGE = new URL("hostthis.erofs", self.registration.scope).href;

self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (e) => e.waitUntil(self.clients.claim()));

let held = null; // { key, blob, etag }: the cached image, read once

async function image() {
  const cache = await caches.open(IMAGE_CACHE);
  const [req] = await cache.keys();
  if (!req) return (held = null);
  if (held?.key === req.url) return held;
  const res = await cache.match(req);
  if (!res) return (held = null);
  held = { key: req.url, blob: await res.blob(), etag: res.headers.get("etag") ?? "" };
  return held;
}

async function read(request) {
  const range = request.headers.get("range");
  const m = range && /^bytes=(\d+)-(\d*)$/.exec(range);
  const img = (!range || m) && (await image());
  if (!img) return fetch(request);
  const size = img.blob.size;
  if (!m) {
    return new Response(img.blob, {
      headers: { "content-type": "application/octet-stream", "content-length": String(size), "accept-ranges": "bytes", etag: img.etag },
    });
  }
  const start = Number(m[1]);
  const end = Math.min(m[2] ? Number(m[2]) : size - 1, size - 1);
  if (start > end) {
    return new Response(null, { status: 416, headers: { "content-range": `bytes */${size}` } });
  }
  return new Response(img.blob.slice(start, end + 1), {
    status: 206,
    headers: {
      "content-type": "application/octet-stream",
      "content-length": String(end - start + 1),
      "content-range": `bytes ${start}-${end}/${size}`,
      "accept-ranges": "bytes",
      etag: img.etag,
    },
  });
}

self.addEventListener("fetch", (e) => {
  const url = e.request.url.split("?")[0];
  if (url === IMAGE && e.request.method === "GET" && e.request.cache !== "no-store") {
    e.respondWith(read(e.request));
  }
});
