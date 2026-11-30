// hostthis in a tab: boots the tab image (Alpine with hostthisd and the
// Worker on celld, started by its init) in an unkernel VM in this page, joins
// the visitor's own tailnet, and points hostthis at the name it got there.
import { checkSupport, createKernel } from "./vendor/unkernel/web.mjs";
import qrcode from "./vendor/qrcode/qrcode.mjs";

const HOSTNAME = "hostthis";
const STATE_KEY = "hostthis-tab:tailscale";
const CONFIG = "/opt/hostthis/bin/hostthis-config";
// ?local: no tailnet, for trying the page (and testing it) on one machine.
const local = new URLSearchParams(location.search).has("local");

const $ = (id) => document.getElementById(id);
const show = (...ids) => {
  for (const s of document.querySelectorAll("main > section")) s.hidden = !ids.includes(s.id);
};
const bar = (text, state = "") => {
  $("bar").hidden = false;
  $("bar").className = `bar ${state}`;
  $("bar-text").textContent = text;
};
const step = (id, state) => {
  const order = ["step-boot", "step-tailnet", "step-stack"];
  for (const s of order) $(s).classList.remove("active");
  if (state === "active") $(id).classList.add("active");
  if (state === "done") $(id).classList.add("done");
};

// The guest reaches nothing but the tailnet. Its other traffic would go to a
// Wisp proxy, and this one does not exist: the backend only dials it when the
// guest opens a connection, which then fails, and its DNS answers come from
// the backend itself, so the tab talks to no one else.
const OFFLINE = { kind: "wisp", servers: "wss://offline.invalid/" };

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

// Runs hostthis-config as root, retrying while the guest's terminal service starts.
async function config(...args) {
  for (let i = 0; ; i++) {
    try {
      const r = await vm.exec(CONFIG, args, { user: "root" });
      if (r.exitCode === 0) return r.stdout.trim();
      throw new Error(r.stderr.trim() || `exit ${r.exitCode}`);
    } catch (e) {
      if (i >= 30) throw e;
      await new Promise((r) => setTimeout(r, 500));
    }
  }
}

async function waitForStack() {
  for (;;) {
    const s = await config("status").catch(() => "");
    if (/worker=up/.test(s) && /ssh=up/.test(s)) return;
    await new Promise((r) => setTimeout(r, 1000));
  }
}

// Point hostthis at the name devices use (and its full name, served the same),
// then wait until it answers.
async function useName(name, ...aliases) {
  if (applied === name) return;
  applied = name;
  await booting;
  step("step-stack", "active");
  await config("apex", name, ...aliases);
  await waitForStack();
  step("step-stack", "done");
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
  show("ready");
  bar(`Running in this tab at ${name}. Keep it open.`, "up");
  watch();
}

// The status bar follows the stack for as long as the tab runs.
function watch() {
  setInterval(async () => {
    const s = await config("status").catch(() => "");
    if (/worker=up/.test(s) && /ssh=up/.test(s)) {
      bar(`Running in this tab at ${applied}. Keep it open.`, "up");
    } else {
      bar("hostthis is restarting in this tab", "");
    }
  }, 10000);
}

function onStatus(status) {
  if (status.state === "running" && status.name) {
    step("step-tailnet", "done");
    show("progress");
    const full = status.name.replace(/\.$/, "").toLowerCase();
    const short = full.split(".")[0];
    useName(short, ...(full === short ? [] : [full])).catch((e) => fail(String(e?.message ?? e)));
  } else if (status.state === "needs-machine-auth") {
    bar("Waiting for an admin to approve this machine in Tailscale");
  }
}

function fail(why) {
  $("failed-why").textContent = why;
  show("failed");
  bar("Stopped", "down");
}

async function start(authKey) {
  show("progress");
  step("step-boot", "active");
  bar("Starting in this tab");
  window.addEventListener("beforeunload", (e) => e.preventDefault());

  const tailscale = local ? undefined : {
    hostname: HOSTNAME,
    state: savedState(),
    authKey: authKey || undefined,
  };
  vm = await createKernel({
    // The kernel runs in a worker, so the page stays responsive.
    worker: true,
    // The whole image in one streaming request at open: boot reads much of
    // it, and lazy reads would each be a round trip.
    distro: { kind: "http", url: new URL("hostthis.erofs", location.href).href, prefetch: Number.MAX_SAFE_INTEGER },
    disks: [{ kind: "data", template: "bundled", name: "hostthis" }],
    net: { kind: "net", backend: OFFLINE, tailscale },
    onTailscale: (e) => {
      if (e.type === "state") localStorage.setItem(STATE_KEY, JSON.stringify(e.state));
      if (e.type === "authurl") {
        // Shown as a link, never opened for the visitor.
        $("login-link").href = e.url;
        show("login", "progress");
      }
      if (e.type === "status") onStatus(e.status);
    },
    memoryMiB: 768,
    onProgress: (p) => ($("step-boot").textContent = `Boot the machine (${p.stage})`),
  });
  window.hostthisTab = { vm };
  vm.exited.then((r) => fail(`The machine exited (${r.kind ?? r.code}). Your pastes are kept.`));
  $("step-boot").textContent = "Boot the machine";
  step("step-boot", "done");
  step(local ? "step-stack" : "step-tailnet", "active");
  booted();
  if (local) {
    step("step-tailnet", "done");
    await useName(HOSTNAME);
  }
}

async function main() {
  const support = await checkSupport();
  if (!support.ok) {
    $("unsupported-why").textContent = support.problems.join(" ");
    show("unsupported");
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
    fail("hostthis is already running in another tab of this browser. Use that one.");
    return;
  }
  $("reload").onclick = () => location.reload();
  const go = () => start($("authkey").value.trim()).catch((e) => fail(String(e?.message ?? e)));
  // Back with a saved node (or testing locally): no need to ask again.
  if (local || savedState()) {
    go();
    return;
  }
  show("intro");
  $("connect").onclick = () => {
    $("connect").disabled = true;
    go();
  };
}

main();
