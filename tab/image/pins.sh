# The pinned inputs of the tab image. Bump a version and its sha256 together.

# The unkernel SDK and kernel, and the Alpine distro image the tab image derives from.
UNKERNEL_VERSION=0.3.0-261129-61519ce

# celld, the Workers runtime the Worker runs on in the VM. It is built for glibc.
CELLD_VERSION=v0.6.1
CELLD_URL=https://github.com/denoland/celld/releases/download/$CELLD_VERSION/celld-aarch64-unknown-linux-gnu.gz
CELLD_SHA256=ab99053bcced225bb5b54f428792260c905b782b8a61947362a12ce3a9c22def

# A private glibc for celld under /opt/glibc (Alpine is musl; gcompat lacks
# symbols celld needs). Debian packages from snapshot.debian.org, which keeps them.
LIBC6_URL=https://snapshot.debian.org/file/69964a69550ba7ebaeed11075c5314898271b9e0
LIBC6_SHA256=a301d59205ca21fb1c35c33d563e76a3d1d5398157f10a0edcb89dd649a0f59f
LIBGCC_URL=https://snapshot.debian.org/file/8f3629cf95590aa5492ea87bbfd3ae785c99ebf3
LIBGCC_SHA256=1108bc87879833d6d9a145f22a4a15cddb34e065b4b5f4b97bee586adbac2851
