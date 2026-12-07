#!/bin/sh
# Runs as root inside a stock Debian unkernel VM (pack.mjs), with the staged
# inputs at /mnt/work and the stock Alpine image on /dev/wdc: derives the tab
# image from that Alpine image and writes /mnt/work/hostthis.erofs.
set -eu
work=/mnt/work
root=/data/root
export DEBIAN_FRONTEND=noninteractive
apt-get -qq update
apt-get -qq install -y erofs-utils patchelf libarchive-tools >/dev/null

rm -rf "$root" /data/x && mkdir -p "$root" /data/x /mnt/alpine
mountpoint -q /mnt/alpine || mount -t erofs -o ro /dev/wdc /mnt/alpine
cp -a /mnt/alpine/. "$root/"
umount /mnt/alpine
cp -a "$work/rootfs/." "$root/"

# celld is built for glibc: give it a private one and point it there.
for deb in libc6 libgcc; do mkdir -p "/data/x/$deb" && bsdtar -xOf "$work/$deb.deb" 'data.tar.*' | bsdtar -xf - -C "/data/x/$deb"; done
mkdir -p "$root/opt/glibc"
for lib in libc6/usr/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1 libc6/usr/lib/aarch64-linux-gnu/libc.so.6 \
  libc6/usr/lib/aarch64-linux-gnu/libm.so.6 libgcc/usr/lib/aarch64-linux-gnu/libgcc_s.so.1; do
  install -m 755 "/data/x/$lib" "$root/opt/glibc/"
done
gunzip -c "$work/celld.gz" > "$root/opt/hostthis/bin/celld"
patchelf --set-interpreter /opt/glibc/ld-linux-aarch64.so.1 --set-rpath /opt/glibc "$root/opt/hostthis/bin/celld"
install -m 755 "$work/hostthisd" "$root/opt/hostthis/bin/hostthisd"
mkdir -p "$root/opt/hostthis/web"
cp "$work/web/landing.html" "$work/web/apps.html" "$work/web/llms.txt" "$root/opt/hostthis/web/"
chmod 755 "$root/opt/hostthis/bin/celld"

# The Worker project celld runs: its state and its variables live outside the image.
w=$root/opt/hostthis/worker
mkdir -p "$w"
cp -a "$work/worker/." "$w/"
ln -s /data/hostthis/celld "$w/.celld"
ln -s /run/hostthis/dev.vars "$w/.dev.vars"
chown -R 0:0 "$root/opt" "$root/etc/inittab"

# A distro of its own: the base keeps its changes in /data/distros/hostthis/.
echo hostthis > "$root/usr/lib/kw-distro"
echo "hostthis-$(cat "$work/version")" > "$root/usr/lib/kw-image"

# zstd, as the stock images: the kernel's lz4 reads fail (ENOMEM).
rm -f "$work/hostthis.erofs"
mkfs.erofs --quiet -zzstd,level=15 -C65536 -Efragments -L kwroot -T 0 "$work/hostthis.erofs" "$root"
echo "packed $(wc -c < "$work/hostthis.erofs") bytes"
