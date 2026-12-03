#!/bin/bash
# Run on machine B (K8s node). Imports the tar from build_aether_images.sh and
# points the sd-core release (8 NFs + UPF) at the new tags.
#   ./apply_aether_images.sh <tar>        e.g. ./apply_aether_images.sh aether-NF8HTTP_1108.tar
set -euo pipefail

TAR=${1:?usage: ./apply_aether_images.sh <aether-TAG.tar>}
NFS="amf ausf udm udr pcf nrf nssf smf"           # same as build_aether_images.sh
VALUES=/local/aether/aether-sdcore-values.yaml   # uploaded by Deploy_Aether_K8s.sh / Deploy_Aether_K8s_DPDK.sh
UPF_DPDK_VALUES=/local/aether/aether-sdcore-values-upf-dpdk.yaml   # only there after Deploy_Aether_K8s_DPDK.sh

# TAG comes from the file name build_aether_images.sh gave the tar: aether-<TAG>.tar
name=$(basename "$TAR")
case "$name" in
  aether-?*.tar) TAG=${name#aether-}; TAG=${TAG%.tar} ;;
  *) echo "ERROR: expected aether-<TAG>.tar (as written by build_aether_images.sh), got: $name"; exit 1 ;;
esac

# Every image must be in the tar: 5gc-<nf> for each NF in NFS, upf-bess, upf-pfcp.
# An older tar (6 NFs, or no UPF) stops here, before helm upgrade.
manifest=$(tar -xOf "$TAR" manifest.json)
for img in $(printf '5gc-%s ' $NFS) upf-bess upf-pfcp; do
  grep -q "$img:$TAG\"" <<< "$manifest" || { echo "ERROR: $name has no $img:$TAG -- rebuild it with build_aether_images.sh"; exit 1; }
done

# 1. Import into the node's container runtime
runtime=$(kubectl get nodes -o jsonpath='{.items[0].status.nodeInfo.containerRuntimeVersion}')
case "$runtime" in
  docker://*)     sudo docker load -i "$TAR" ;;
  containerd://*) sudo ctr -n k8s.io images import "$TAR" ;;
  *) echo "ERROR: unknown container runtime: $runtime"; exit 1 ;;
esac

# 2. helm upgrade: same chart / version / values as Deploy_Aether_K8s.sh, plus the new tags.
#    pullPolicy stays IfNotPresent, so the imported images are used without pulling.
#    The UPF is the bess-upf subchart, alias omec-user-plane.
SETS=""
for nf in $NFS; do
  SETS="$SETS --set 5g-control-plane.images.tags.$nf=5gc-$nf:$TAG"
done
SETS="$SETS --set omec-user-plane.images.tags.bess=upf-bess:$TAG --set omec-user-plane.images.tags.pfcp=upf-pfcp:$TAG"
# Without the DPDK overlay this upgrade would turn a DPDK-mode UPF back to af_packet.
VALUES_ARGS="-f $VALUES"
[ -f "$UPF_DPDK_VALUES" ] && VALUES_ARGS="$VALUES_ARGS -f $UPF_DPDK_VALUES"
helm -n aether-5gc upgrade sd-core oci://ghcr.io/omec-project/sd-core --version 6.1.2 $VALUES_ARGS $SETS

# 3. Wait for the new pods, then for NRF registration
for nf in $NFS; do
  kubectl -n aether-5gc rollout status deploy/$nf --timeout=300s
done
# StatefulSet "upf" exists only when omec-user-plane.enable is true in the values
if kubectl -n aether-5gc get statefulset upf >/dev/null 2>&1; then
  kubectl -n aether-5gc rollout status statefulset/upf --timeout=300s
else
  echo "NOTE: UPF images imported, but no UPF is deployed (omec-user-plane.enable: false in $VALUES)"
fi
python3 /local/aether/aether_webui.py --namespace aether-5gc wait-nrf --timeout 300
kubectl -n aether-5gc get pods -o custom-columns='NAME:.metadata.name,IMAGES:.spec.containers[*].image'
