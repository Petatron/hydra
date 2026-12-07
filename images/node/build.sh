#!/usr/bin/env bash
# Builds the Hydra node image (PET-77) from image.env.
#
# Needs Linux with libguestfs-tools (virt-customize), qemu-utils and curl, and
# read access to the host kernel in /boot (libguestfs boots it in its
# appliance; on Ubuntu run as root, or chmod 0644 /boot/vmlinuz-*).
#
# The appliance resolves names with the host's /etc/resolv.conf, so it must name
# a server the appliance can reach: not a loopback stub such as
# systemd-resolved's 127.0.0.53 (on such hosts, use /run/systemd/resolve/resolv.conf).
#
# Usage: images/node/build.sh <output dir>
# Writes into <output dir>:
#   hydra-node-ubuntu-<ubuntu>-k8s-<k8s>-<rev>-amd64.qcow2   the image (compressed qcow2)
#   <image>.sha256                                            its SHA256, sha256sum format
#   <image>.packages.txt                                      every installed package and version
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
out="${1:?usage: build.sh <output dir>}"
mkdir -p "$out"
out="$(cd "$out" && pwd)"

# shellcheck source-path=SCRIPTDIR source=image.env
. "$here/image.env"

for v in KUBERNETES_VERSION IMAGE_REVISION UBUNTU_VERSION UBUNTU_SERIES UBUNTU_SERIAL UBUNTU_IMAGE_SHA256; do
  [ -n "${!v:-}" ] || { echo "image.env: $v is empty" >&2; exit 1; }
done
[[ "$KUBERNETES_VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "image.env: KUBERNETES_VERSION must be vX.Y.Z" >&2; exit 1; }
[[ "$IMAGE_REVISION" =~ ^[1-9][0-9]*$ ]] || { echo "image.env: IMAGE_REVISION must be a positive integer" >&2; exit 1; }
[[ "$UBUNTU_IMAGE_SHA256" =~ ^[0-9a-f]{64}$ ]] || { echo "image.env: UBUNTU_IMAGE_SHA256 must be 64 hex digits" >&2; exit 1; }

version="${KUBERNETES_VERSION#v}-${IMAGE_REVISION}"
name="hydra-node-ubuntu-${UBUNTU_VERSION}-k8s-${KUBERNETES_VERSION}-${IMAGE_REVISION}-amd64.qcow2"
base_url="https://cloud-images.ubuntu.com/${UBUNTU_SERIES}/${UBUNTU_SERIAL}/${UBUNTU_SERIES}-server-cloudimg-amd64.img"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

echo "==> fetching $base_url"
curl -fsSL --retry 5 -o "$work/base.img" "$base_url"
echo "$UBUNTU_IMAGE_SHA256  $work/base.img" | sha256sum -c -

# Work on a full copy, never on a backing chain: the result must stand alone.
qemu-img convert -O qcow2 "$work/base.img" "$work/node.qcow2"
# Room for the packages; machines are resized from the image at clone time.
qemu-img resize "$work/node.qcow2" 6G

if grep -qE '^nameserver[[:space:]]+127\.' /etc/resolv.conf; then
  echo "/etc/resolv.conf names a loopback resolver, which the libguestfs appliance cannot reach;" >&2
  echo "point it at real servers first (e.g. ln -sf /run/systemd/resolve/resolv.conf /etc/resolv.conf)" >&2
  exit 1
fi

echo "==> customizing (Kubernetes $KUBERNETES_VERSION, image $version)"
export LIBGUESTFS_BACKEND="${LIBGUESTFS_BACKEND:-direct}"
virt-customize -a "$work/node.qcow2" \
  --run-command 'growpart /dev/sda 1 && resize2fs /dev/sda1' \
  --upload "$here/customize.sh:/root/hydra-customize.sh" \
  --run-command "sh /root/hydra-customize.sh '$KUBERNETES_VERSION' '$version'" \
  --delete /root/hydra-customize.sh

virt-customize -a "$work/node.qcow2" --no-network \
  --run-command "dpkg-query -W -f '\${Package}\t\${Version}\n' > /root/hydra-packages.txt"
virt-copy-out -a "$work/node.qcow2" /root/hydra-packages.txt "$work/"
virt-customize -a "$work/node.qcow2" --no-network --delete /root/hydra-packages.txt
mv "$work/hydra-packages.txt" "$out/$name.packages.txt"

echo "==> compressing"
qemu-img convert -c -O qcow2 "$work/node.qcow2" "$out/$name"
(cd "$out" && sha256sum "$name" > "$name.sha256")

echo "==> built $out/$name"
cat "$out/$name.sha256"
grep -E '^(containerd|kubelet|kubeadm|kubectl|qemu-guest-agent)\s' "$out/$name.packages.txt"
