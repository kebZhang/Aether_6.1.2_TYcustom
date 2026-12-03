#!/bin/bash
# Run on machine A (build machine). Builds one image per NF in NFS plus the UPF
# (upf-bess + upf-pfcp) from the Aether_6.1.2_TYcustom checkout this script lives
# in, and saves them all into one tar.
#   ./build_aether_images.sh <TAG>        e.g. ./build_aether_images.sh NF8HTTP_1108
set -euo pipefail

TAG=${1:?usage: ./build_aether_images.sh <TAG>}  # new tag per build
NFS="amf ausf udm udr pcf nrf nssf smf"          # always all 8 NFs; apply_aether_images.sh must use the same
OUT=/local/aether-$TAG.tar                       # outside the repo, so git never sees it; apply_aether_images.sh reads TAG from this name

# Images are named ghcr.io/omec-project/5gc-<nf>:<TAG> because the chart builds
# every image as <images.repository><images.tags.X> with one shared repository
# prefix (the init container uses it too), so only the tag is overridden on B.
# Same for the UPF: ghcr.io/omec-project/upf-bess:<TAG>, upf-pfcp:<TAG>.
HERE="$(cd "$(dirname "$0")" && pwd)"            # <repo>/Update_Aether
SRC="$(dirname "$HERE")"                         # repo root = build context
UPF_SRC="$SRC/NFs/upf"                           # omec-project/upf v2.6.3, its own Dockerfile and build context

# Log switch: one "const Enabled = true|false" per NF in internal/accesslog/switch.go,
# plus bessd's "constexpr bool kTyLogEnabled = true|false;" in NFs/upf/bess/core/ty_rpclog.h
# [logON 1203]. All 10 (8 NFs + upf + bessd) must agree. The tag is NOT changed:
# name logs-on / logs-off builds yourself.
LOG=""
for d in $NFS upf; do
  f="$SRC/NFs/$d/internal/accesslog/switch.go"
  v=$(sed -n 's/^const Enabled = \(true\|false\)[[:space:]]*$/\1/p' "$f" 2>/dev/null || true)
  [ -n "$v" ] || { echo "ERROR: no 'const Enabled = true|false' line in $f"; exit 1; }
  [ -z "$LOG" ] || [ "$v" = "$LOG" ] || { echo "ERROR: log switch differs: $f is $v, earlier NFs are $LOG"; exit 1; }
  LOG=$v
done
f="$UPF_SRC/bess/core/ty_rpclog.h"
v=$(sed -n 's/^constexpr bool kTyLogEnabled = \(true\|false\);[[:space:]]*$/\1/p' "$f" 2>/dev/null || true)
[ -n "$v" ] || { echo "ERROR: no 'constexpr bool kTyLogEnabled = true|false;' line in $f"; exit 1; }
[ "$v" = "$LOG" ] || { echo "ERROR: log switch differs: $f is $v, the 9 switch.go are $LOG"; exit 1; }
echo "logs: Enabled = $LOG in all 10 (8 NFs + upf + bessd) (tag $TAG)"

# The BESS build runs ./build.py and copies bin/bessd, a symlink. A checkout
# without symlinks / exec bits (e.g. a Windows copy) would give a broken image.
if [ ! -L "$UPF_SRC/bess/bin/bessd" ] || [ ! -x "$UPF_SRC/bess/build.py" ]; then
  echo "ERROR: $UPF_SRC has no symlinks / exec bits: use a git checkout on Linux"; exit 1
fi

# Install Docker (official get.docker.com script, includes BuildKit) if missing
if ! command -v docker >/dev/null; then
  curl -fsSL https://get.docker.com | sudo sh
fi
# Use sudo when the current user is not in the docker group
DOCKER=docker
docker info >/dev/null 2>&1 || DOCKER="sudo DOCKER_BUILDKIT=1 docker"

export DOCKER_BUILDKIT=1
IMAGES=""
for nf in $NFS; do
  bin=$nf
  [ "$nf" = webui ] && bin=webconsole            # chart runs "webconsole -cfg ..."
  img=ghcr.io/omec-project/5gc-$nf:$TAG
  $DOCKER build -f "$HERE/Dockerfile.nf" --build-arg NF=$nf --build-arg BIN=$bin -t "$img" "$SRC"
  IMAGES="$IMAGES $img"
done

# UPF: the upstream Dockerfile's targets "bess" (BESS data plane) and "pfcp"
# (PFCP agent). CPU=haswell is the Dockerfile default (the Makefile's "native"
# would tie bessd to A's CPU). The first BESS build compiles DPDK and takes long;
# later builds reuse the cached layers unless bess/ changed.
for t in bess pfcp; do
  img=ghcr.io/omec-project/upf-$t:$TAG
  $DOCKER build -f "$UPF_SRC/Dockerfile" --target $t --build-arg CPU=haswell \
    --build-arg MAKEFLAGS=-j"$(nproc)" -t "$img" "$UPF_SRC"
  IMAGES="$IMAGES $img"
done

$DOCKER save $IMAGES -o "$OUT"
sudo chmod 644 "$OUT"                            # readable for scp when saved via sudo
ls -lh "$OUT"
