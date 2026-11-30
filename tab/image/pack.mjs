// node pack.mjs WORKDIR: boots the stock Debian unkernel image (its
// mkfs.erofs has zstd, the one compressor the kernel reads besides microLZMA)
// with the stock Alpine image as a second disk and WORKDIR at /mnt/work, and
// runs pack.sh in it (build.sh stages WORKDIR first).
import { createKernel, fetchDistro, directBackend, bundledBoot, bundledKernelUrl, createImageFromKwsparse, openDisk, nodeFs } from "unkernel/node";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

const work = path.resolve(process.argv[2] ?? "");
if (!fs.existsSync(path.join(work, "rootfs"))) {
  console.error("usage: node pack.mjs WORKDIR (staged by build.sh)");
  process.exit(2);
}
// A scratch data disk: the packer's apt installs and the staged tree.
const scratch = fs.mkdtempSync(path.join(os.tmpdir(), "hostthis-pack-"));
const img = path.join(scratch, "data.img");
const mod = await WebAssembly.compile(fs.readFileSync(new URL(bundledKernelUrl)));
await createImageFromKwsparse(img, bundledBoot(mod).datadisk);

const vm = await createKernel({
  distro: await fetchDistro("debian"),
  net: directBackend(), // apt, at build time only
  // /dev/wdb is the data disk, /dev/wdc the image the tab image derives from.
  disks: [await openDisk(img), await openDisk(await fetchDistro("alpine"), { readOnly: true })],
  memoryMiB: 2048,
  mounts: { "/mnt/work": nodeFs(work) },
});
let code = 1;
try {
  const r = await vm.exec("sh", ["/mnt/work/pack.sh"], { user: "root" });
  process.stdout.write(r.stdout);
  process.stderr.write(r.stderr);
  code = r.exitCode ?? 1;
} finally {
  await vm.exec("poweroff", [], { user: "root" }).catch(() => {});
  await Promise.race([vm.exited, new Promise((r) => setTimeout(r, 5000))]);
  fs.rmSync(scratch, { recursive: true, force: true });
}
process.exit(code);
