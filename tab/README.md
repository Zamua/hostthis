# hostthis-unkernel

hostthis in a browser tab: a static page that runs a private hostthis inside a browser tab. It boots a
small Linux machine in the page with [unkernel](https://unkernel.dev) (Linux
compiled to WebAssembly), and the machine runs the whole service: `hostthisd`
for SSH, and the Worker on [celld](https://celld.dev) for the web pages. The
machine joins the visitor's own [Tailscale](https://tailscale.com) network, so
their devices reach it by name:

```sh
cat notes.md | ssh hostthis      # prints http://hostthis/p/<slug>
```

It runs only while the tab is open, and keeps its data in the browser's
storage. Nothing is published on the internet: the machine has no network
beyond the tailnet.

## Build

Needs Go, Node 24+ and curl.

```sh
npm ci                      # from this directory: the unkernel SDK, a QR encoder
image/build.sh              # out/hostthis.erofs, the machine's root image
page/build.sh               # out/site, the page with the SDK and the image
```

Serve `out/site` from any static host that answers Range requests (the image
is read lazily). The browser needs JSPI: Chrome or Edge 137+, Firefox 153+,
Safari 27+. `?local` boots the machine without Tailscale, to try the page on
one computer.

## The image

`image/build.sh` derives the image from unkernel's stock Alpine image, with
the inputs pinned in `image/pins.sh`:

| path | holds |
| --- | --- |
| `/opt/hostthis/bin/hostthisd` | the service, built static for linux/arm64 |
| `/opt/hostthis/bin/celld` | the Workers runtime, a glibc build pointed at `/opt/glibc` |
| `/opt/glibc` | glibc from Debian's packages; Alpine is musl |
| `/opt/hostthis/worker` | the Worker bundle and its celld config, with static assets (the renderer assets). hostthis-run copies it to /run at each start, adding hostthis's own landing page and agent notes rendered for this instance's name |
| `/etc/inittab` | Alpine's, plus the two services, respawned by init |

The packing runs inside an unkernel VM (`image/pack.mjs` boots the stock
Debian image, whose `mkfs.erofs` writes zstd, and runs `image/pack.sh`), so it
needs no Linux tools on the build machine. Nothing installs at boot.

`hostthis-run` starts each service. celld runs `celld dev --no-watch`, its
local single-node runtime, on port 80; `hostthisd` serves SSH on port 22 and
reaches the Worker on the loopback with a token made on the first boot. Their
state lives on the data disk under `/data/hostthis`, so it survives a reload.
`hostthis-config apex NAME [ALIAS...]` sets the host name the service prints
in its URLs, and other names the Worker answers the same way (the page sets
the short name the machine got on the tailnet, and its full name) and restarts
both;
`hostthis-config status` says whether they answer.

The data shell's DuckDB module (about 35 MB) is left out of the image, so
data pastes do not render.

## The page

The page is laid out like a man page, in the style of hostthis.dev's own,
and reports the boot in a fixed, scrolling log box: one line per stage
(image, kernel, Linux, Tailscale, celld, hostthisd), with the elapsed time
and bytes.

`page/app.js` downloads the image whole in one streaming request, checks it
against the sha256 in `image.json` (written by `page/build.sh`, which also
records the tree the image was built from as `version`, and a sha256 of the
landing page, `llms.txt` and `manpage.css` it carries as `docs`, so a deploy
can tell a stale tab from a current one), and keeps
it in the browser's Cache Storage under that hash, so a later visit skips
the download. The kernel always reads the image's own URL, and a service
worker (`page/sw.js`) answers those reads from the cache. A `blob:` URL
would be simpler but fails under a `connect-src 'self'` content security
policy (WebKit enforces it in the kernel's worker). Without a service
worker the kernel reads the image from the server. The machine has a
persistent data disk in IndexedDB, and a network that refuses everything
except the Tailscale tunnel. "connect" starts unkernel's Tailscale client: it shows the login link (it never
opens it), keeps the node's identity in the page's storage so a reload
reconnects, and once the machine has its name, points hostthis at it and
shows the commands and a QR code for a phone.

There are two ways in, and the page explains both. Logging in makes the tab a
device of the visitor's own account, with the access their devices have. A
pre-auth key with a tag gives it only what the tailnet's access rules grant
that tag, which is nothing unless a rule names it; their devices still reach
it. "disconnect" logs the node out, so it leaves the tailnet at once instead
of lingering as an offline (ephemeral) node, and powers the machine off.
Closing the tab instead leaves the node to Tailscale's own cleanup.

Every paste is served from one origin (path mode), so an HTML paste can read
the others. The page says so before it starts.
