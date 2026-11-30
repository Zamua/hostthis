// hostthis-unkernel: boots the tab image (Alpine with hostthisd and the
// Worker on celld, started by its init) in an unkernel VM in this page, joins
// the visitor's own tailnet, and points hostthis at the name it got there.
// The page reads as a man page; STATUS is the boot, logged as it happens.
import { checkSupport, createKernel } from "./vendor/unkernel/web.mjs";
import qrcode from "./vendor/qrcode/qrcode.mjs";

const HOSTNAME = "hostthis";
const STATE_KEY = "hostthis-tab:tailscale";
const IMAGE_CACHE = "hostthis-tab-image";
const CONFIG = "/opt/hostthis/bin/hostthis-config";
// ?local: no tailnet, for trying the page (and testing it) on one machine.
const local = new URLSearchParams(location.search).has("local");

const $ = (id) => document.getElementById(id);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const mb = (n) => (n / 1e6).toFixed(1);

// The guest reaches nothing but the tailnet. Its other traffic would go to a
// Wisp proxy, and this one does not exist: the backend only dials it when the
// guest opens a connection, which then fails, and its DNS answers come from
// the backend itself, so the tab talks to no one else.
const OFFLINE = { kind: "wisp", servers: "wss://offline.invalid/" };

// ---- the log: one line per stage, stamped with the time since the boot began
// (connect, or the page opening when it boots by itself). A line that updates
// (a download) restamps, so its clock runs while it works.

let t0 = performance.now();

// The log box follows its newest line, unless the reader has scrolled up.
function follow(change) {
  const box = $("log");
  const atEnd = box.scrollTop + box.clientHeight >= box.scrollHeight - 8;
  change();
  if (atEnd) box.scrollTop = box.scrollHeight;
}

function line(stage, text, cls = "") {
  const el = document.createElement("div");
  const stamp = document.createElement("span");
  stamp.className = "t";
  const name = document.createElement("span");
  name.textContent = stage;
  const body = document.createElement("span");
  el.append(stamp, name, body);
  follow(() => $("log").append(el));
  const set = (t, c = "") => follow(() => {
    stamp.textContent = `[${((performance.now() - t0) / 1000).toFixed(1).padStart(5)}s]`;
    body.className = c;
    body.replaceChildren(...(Array.isArray(t) ? t : [t]));
  });
  set(text, cls);
  return { set };
}

// An error's message with its causes, and what a bare network error means.
function describe(e) {
  const parts = [];
  for (let x = e, i = 0; x && i < 4; x = x.cause, i++) {
    const m = String(x?.message ?? x);
    if (!parts.some((p) => p.includes(m))) parts.push(m);
  }
  const s = parts.join(": ");
  return /Load failed|Failed to fetch|NetworkError/i.test(s)
    ? `${s} (a request was refused: the network is down, or a content security policy blocks it)`
    : s;
}

function state(text, cls = "") {
  $("state").textContent = text;
  $("state").className = `center ${cls}`;
}

function fail(why) {
  if (stopping) return;
  line("error", why, "bad");
  state("stopped", "bad");
  $("ready").hidden = true;
  $("restart").textContent = "retry";
  $("again").hidden = false;
}

function savedState() {
  try {
    return JSON.parse(localStorage.getItem(STATE_KEY) ?? "null") ?? undefined;
  } catch {
    return undefined;
  }
}

let vm;
let booted;
const booting = new Promise((resolve) => (booted = resolve));
let applied = null;
let watching;
let stopping = false;

// ---- the image: the page downloads it, so the log can show its bytes, into
// Cache Storage under its sha256 (image.json, written by build.sh), and sw.js
// answers the kernel's reads from there, so a later visit boots without the
// download. The kernel always reads the image's own URL: a blob: URL would
// fail a connect-src 'self' policy. With no service worker it reads the server.

async function serviceWorker() {
  if (!("serviceWorker" in navigator)) return false;
  try {
    await navigator.serviceWorker.register("sw.js");
    if (navigator.serviceWorker.controller) return true;
    // A first visit: the worker claims this page once it activates.
    const claimed = new Promise((r) => navigator.serviceWorker.addEventListener("controllerchange", r, { once: true }));
    await Promise.race([claimed, sleep(5000)]);
    return Boolean(navigator.serviceWorker.controller);
  } catch {
    return false;
  }
}

const hex = (buf) => [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, "0")).join("");

async function loadImage() {
  const url = new URL("hostthis.erofs", location.href).href;
  const l = line("image", "checking");
  try {
    if (!(await serviceWorker())) {
      l.set("read from the server as needed (no service worker in this browser)");
      return url;
    }
    const meta = await fetch("image.json", { cache: "no-store" });
    if (!meta.ok) throw new Error(`image.json: HTTP ${meta.status}`);
    const want = await meta.json();
    const key = `${url}?sha256=${want.sha256}`;
    const cache = await caches.open(IMAGE_CACHE);
    if (await cache.match(key)) {
      l.set(`${mb(want.size)} MB, from this browser's cache`, "ok");
      return url;
    }
    // Another version, or none: drop it first, so a failed download leaves
    // sw.js nothing stale to serve and the kernel reads the server instead.
    for (const old of await cache.keys()) await cache.delete(old);
    const started = performance.now();
    const res = await fetch(url, { cache: "no-store" });
    if (!res.ok) throw new Error(`${url}: HTTP ${res.status}`);
    const bytes = new Uint8Array(want.size);
    const reader = res.body.getReader();
    let got = 0;
    let shown = 0;
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      if (got + value.length > bytes.length) throw new Error(`${url}: longer than image.json says`);
      bytes.set(value, got);
      got += value.length;
      if (performance.now() - shown > 100) {
        shown = performance.now();
        l.set(`${mb(got)}/${mb(want.size)} MB`);
      }
    }
    if (got !== want.size) throw new Error(`${url}: ${got} bytes, image.json says ${want.size}`);
    const sum = hex(await crypto.subtle.digest("SHA-256", bytes));
    if (sum !== want.sha256) throw new Error(`${url}: sha256 ${sum.slice(0, 12)}, image.json says ${want.sha256.slice(0, 12)}`);
    await cache.put(key, new Response(bytes, { headers: { etag: `"sha256-${sum}"`, "content-length": String(got) } }));
    l.set(`${mb(got)} MB in ${((performance.now() - started) / 1000).toFixed(1)}s, sha256 checked`, "ok");
    return url;
  } catch (e) {
    l.set(`read from the server as needed (${describe(e)})`);
    return url;
  }
}

// ---- the machine

// Runs hostthis-config as root, retrying while the guest's terminal service starts.
async function config(...args) {
  for (let i = 0; ; i++) {
    try {
      const r = await vm.exec(CONFIG, args, { user: "root" });
      if (r.exitCode === 0) return r.stdout.trim();
      throw new Error(r.stderr.trim() || `exit ${r.exitCode}`);
    } catch (e) {
      if (i >= 30) throw e;
      await sleep(500);
    }
  }
}

let toldRenewed = false; // the host key notice, shown once a visit

const isUp = (s) => /worker=up/.test(s) && /ssh=up/.test(s);

// Logs each service as it first answers, until both do. One that has not
// answered after 30 s, and every minute after, gets its log's last lines
// printed, so a stall says why.
async function waitForStack() {
  const seen = { worker: false, ssh: false };
  const started = performance.now();
  let next = 30000;
  for (;;) {
    const s = await config("status").catch(() => "");
    if (!seen.worker && /worker=up/.test(s)) {
      seen.worker = true;
      line("celld", "up on :80 (the Worker)", "ok");
    }
    if (!seen.ssh && /ssh=up/.test(s)) {
      seen.ssh = true;
      line("hostthisd", "up on :22 (ssh)", "ok");
    }
    if (!toldRenewed && /hostkey=renewed/.test(s)) {
      toldRenewed = true;
      line("hostthisd", "ssh host key was unreadable; made a new one, so your ssh will warn once", "bad");
    }
    if (seen.worker && seen.ssh) return;
    if (performance.now() - started > next) {
      next += 60000;
      for (const [svc, up] of [["celld", seen.worker], ["hostthisd", seen.ssh]]) {
        if (!up) await stalled(svc, Math.round((performance.now() - started) / 1000));
      }
    }
    await sleep(500);
  }
}

// What a service that will not come up is doing: running or not, and the
// last lines it wrote.
async function stalled(svc, secs) {
  const r = await vm
    .exec("/bin/sh", ["-c", `pgrep -f '^/opt/hostthis/bin/${svc}' >/dev/null && echo running || echo 'not running (init restarts it)'; tail -n 8 /run/hostthis/${svc}.log 2>&1`], { user: "root" })
    .catch((e) => ({ stdout: `cannot read its log: ${describe(e)}` }));
  const [how, ...tail] = r.stdout.trimEnd().split("\n");
  line(svc, `not up after ${secs}s; ${how}${tail.length ? "; its log ends:" : ""}`, "bad");
  for (const t of tail) line("", t);
}

// Point hostthis at the name devices use (and its full name, served the same),
// then wait until it answers.
async function useName(name, ...aliases) {
  if (applied === name) return;
  applied = name;
  await booting;
  line("hostthis", `starting as ${name}`);
  state("starting");
  await config("apex", name, ...aliases);
  await waitForStack();
  ready(name);
}

function ready(name) {
  const url = `http://${name}/`;
  for (const el of document.querySelectorAll(".name")) el.textContent = name;
  $("http-link").href = url;
  $("http-link").textContent = url;
  const qr = qrcode(0, "M");
  qr.addData(url);
  qr.make();
  $("qr").innerHTML = qr.createSvgTag({ cellSize: 4, margin: 0, scalable: true });
  $("leave").hidden = local;
  line("ready", url, "ok");
  $("ready").hidden = false;
  state(`running: ${name}`, "up");
  watch();
}

// The title follows the services for as long as the tab runs.
function watch() {
  let up = true;
  watching = setInterval(async () => {
    const now = isUp(await config("status").catch(() => ""));
    if (now === up) return;
    up = now;
    line("hostthis", now ? "up again" : "not answering; init restarts it", now ? "ok" : "bad");
    state(now ? `running: ${applied}` : "restarting", now ? "up" : "bad");
  }, 10000);
}

let tsState = "";

function onStatus(status) {
  if (status.state !== tsState) {
    tsState = status.state;
    const said = {
      starting: "starting",
      "needs-login": "waiting for you to log in",
      "needs-machine-auth": "waiting for an admin to approve this machine",
      connecting: "connecting",
      stopped: "stopped",
      "logged-out": "logged out",
    }[status.state];
    if (status.state === "running" && status.name) {
      line("tailscale", `joined as ${status.name.replace(/\.$/, "")}`, "ok");
    } else if (said) {
      line("tailscale", said);
      if (status.state === "needs-login" || status.state === "needs-machine-auth") state("waiting for login");
    }
  }
  if (status.state === "running" && status.name) {
    const full = status.name.replace(/\.$/, "").toLowerCase();
    const short = full.split(".")[0];
    useName(short, ...(full === short ? [] : [full])).catch((e) => fail(describe(e)));
  }
}

function onLogin(url) {
  // A link, never opened for the visitor.
  const a = document.createElement("a");
  a.href = url;
  a.target = "_blank";
  a.rel = "noopener";
  a.textContent = "log in to Tailscale";
  line("tailscale", [a, " (opens a new tab)"]);
}

// Leave the tailnet now (the node key is expired at control, so the node goes
// at once rather than when Tailscale notices it is gone), and stop.
async function disconnect() {
  $("disconnect").disabled = true;
  stopping = true;
  state("disconnecting");
  line("tailscale", "logging out");
  try {
    await vm.tailscale?.logout();
    line("tailscale", "logged out; the node has left your tailnet", "ok");
  } finally {
    localStorage.removeItem(STATE_KEY);
    clearInterval(watching);
    // A clean power-off, so the data disk is left consistent; stop() if it hangs.
    vm.exec("/sbin/poweroff", [], { user: "root" }).catch(() => {});
    const timeout = sleep(15000).then(() => "timeout");
    if ((await Promise.race([vm.exited, timeout])) === "timeout") await vm.stop();
    line("machine", "powered off; pastes kept in this browser", "ok");
    $("ready").hidden = true;
    $("restart").textContent = "connect";
    $("again").hidden = false;
    state("disconnected");
  }
}

async function start(authKey) {
  t0 = performance.now();
  $("synopsis").hidden = true;
  $("status").hidden = false;
  state("booting");
  window.addEventListener("beforeunload", (e) => {
    if (!stopping) e.preventDefault();
  });

  const distro = await loadImage();
  const tailscale = local ? undefined : {
    hostname: HOSTNAME,
    state: savedState(),
    authKey: authKey || undefined,
  };
  let kernelLine;
  vm = await createKernel({
    // The kernel runs in a worker, so the page stays responsive.
    worker: true,
    // Read whole at open: boot reads much of it, and from the cache sw.js
    // answers it costs a copy, not a download.
    distro: { kind: "http", url: distro, prefetch: Number.MAX_SAFE_INTEGER },
    disks: [{ kind: "data", template: "bundled", name: "hostthis" }],
    net: { kind: "net", backend: OFFLINE, tailscale },
    onTailscale: (e) => {
      if (e.type === "state") localStorage.setItem(STATE_KEY, JSON.stringify(e.state));
      if (e.type === "authurl") onLogin(e.url);
      if (e.type === "status") onStatus(e.status);
    },
    memoryMiB: 768,
    onProgress: (p) => {
      if (p.stage === "download" && p.what === "kernel") {
        kernelLine ??= line("kernel", "");
        const n = p.total ? `${mb(p.loaded)}/${mb(p.total)} MB` : `${mb(p.loaded)} MB`;
        kernelLine.set(p.done ? `${mb(p.loaded)} MB` : n, p.done ? "ok" : "");
      } else if (p.stage === "compiled") {
        line("kernel", `compiled in ${Math.round(p.ms)} ms`, "ok");
      } else if (p.stage === "memory") {
        line("memory", "768 MiB");
      } else if (p.stage === "start") {
        line("linux", "starting");
      }
    },
  });
  window.hostthisTab = { vm };
  vm.exited.then((r) => fail(`the machine exited (${r.kind ?? r.code}); pastes kept`));
  line("linux", local ? "running" : "running; hostthis starts once the tab has joined your tailnet", "ok");
  // Unless Tailscale already said it waits on a login.
  if (!local && $("state").textContent === "booting") state("joining tailnet");
  booted();
  if (local) {
    line("tailscale", "skipped (?local)");
    await useName(HOSTNAME);
  }
}

async function main() {
  $("restart").onclick = () => location.reload();
  const support = await checkSupport();
  if (!support.ok) {
    $("status").hidden = false;
    line("browser", support.problems.join(" "), "bad");
    line("browser", "needs Chrome or Edge 137+, Firefox 153+ or Safari 27+", "bad");
    state("unsupported", "bad");
    return;
  }
  // One tab owns the data disk.
  const held = await new Promise((resolve) => {
    navigator.locks.request("hostthis-tab", { ifAvailable: true }, (lock) => {
      resolve(Boolean(lock));
      return lock ? new Promise(() => {}) : undefined;
    });
  });
  if (!held) {
    $("status").hidden = false;
    fail("already running in another tab of this browser; use that one");
    return;
  }
  $("disconnect").onclick = () => disconnect().catch((e) => fail(describe(e)));
  const go = (key = "") => start(key).catch((e) => fail(describe(e)));
  // Back with a saved node (or testing locally): no need to ask again.
  if (local || savedState()) {
    go();
    return;
  }
  $("synopsis").hidden = false;
  state("waiting for connect");
  $("connect").onclick = () => go();
  const withKey = () => {
    const key = $("authkey").value.trim();
    if (key) go(key);
    else $("authkey").focus();
  };
  $("connect-key").onclick = () => {
    if ($("authkey").hidden) {
      $("authkey").hidden = false;
      $("authkey").focus();
    } else {
      withKey();
    }
  };
  $("authkey").onkeydown = (e) => {
    if (e.key === "Enter") withKey();
  };
}

main();
