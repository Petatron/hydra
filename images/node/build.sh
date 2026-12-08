#!/usr/bin/env bash
# Builds the Hydra node image (PET-77) from image.env.
#
# Boots the pinned Ubuntu cloud image once in QEMU, with user-mode networking,
# and runs customize.sh in it through cloud-init; the result, powered off and
# compressed, is the image. Needs Linux with qemu-system-x86_64, qemu-img,
# cloud-localds (cloud-image-utils) and curl; uses KVM when /dev/kvm is usable,
# else TCG (much slower). No root.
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

# A full copy, never a backing chain: the result must stand alone. The extra
# room is for the packages; cloud-init grows the root filesystem into it, and
# machines are grown again from the image when they are cloned.
qemu-img convert -O qcow2 "$work/base.img" "$work/node.qcow2"
qemu-img resize "$work/node.qcow2" 6G

# The build boot: no user (cloud-init creates none), no SSH. customize.sh
# reports on the second serial port (ttyS1), not the console: the console's
# getty hangs ttyS0 up when it starts, which would kill the script. Then the
# guest powers off.
cat > "$work/user-data" <<UD
#cloud-config
users: []
ssh_pwauth: false
# Keep apt's own timers out of this boot, so nothing upgrades packages
# before customize.sh or refills the apt lists after it. --runtime: the image
# keeps them as Ubuntu ships them (PET-63 decides node updates).
bootcmd:
  - systemctl mask --runtime --now apt-daily.timer apt-daily-upgrade.timer apt-daily.service apt-daily-upgrade.service
write_files:
  - path: /root/hydra-customize.sh
    permissions: "0700"
    encoding: b64
    content: $(base64 -w0 "$here/customize.sh")
runcmd:
  - |
    exec > /dev/ttyS1 2>&1
    echo "HYDRA-BUILD-BEGIN"
    if sh -x /root/hydra-customize.sh '$KUBERNETES_VERSION' '$version'; then
      echo "HYDRA-PACKAGES-BEGIN"
      dpkg-query -W -f '\${Package}\t\${Version}\n'
      echo "HYDRA-PACKAGES-END"
      echo "HYDRA-BUILD-OK"
    else
      echo "HYDRA-BUILD-FAILED"
    fi
    rm -f /root/hydra-customize.sh
    sync
  - poweroff
UD
printf 'instance-id: hydra-node-image-build\nlocal-hostname: hydra-node-image-build\n' > "$work/meta-data"
cloud-localds "$work/seed.iso" "$work/user-data" "$work/meta-data"

accel=tcg
if [ -w /dev/kvm ]; then accel=kvm; fi
echo "==> customizing in a build VM (Kubernetes $KUBERNETES_VERSION, image $version, accel=$accel)"
timeout 1800 qemu-system-x86_64 \
  -machine q35,accel="$accel" -cpu max -m 2048 -smp 2 \
  -drive file="$work/node.qcow2",if=virtio,format=qcow2 \
  -drive file="$work/seed.iso",if=virtio,format=raw,readonly=on \
  -nic user,model=virtio-net-pci -display none -no-reboot \
  -serial file:"$work/serial.log" -serial file:"$work/report.log" || {
    echo "build VM failed or timed out; last console lines:" >&2
    tr -d '\r' < "$work/serial.log" | tail -80 >&2 || true
    echo "last lines customize.sh printed:" >&2
    tr -d '\r' < "$work/report.log" | tail -80 >&2 || true
    exit 1
  }
tr -d '\r' < "$work/report.log" > "$work/console.log"

# What customize.sh printed (its `sh -x` trace), without the package list.
sed -n '/^HYDRA-BUILD-BEGIN$/,/^HYDRA-\(PACKAGES-BEGIN\|BUILD-FAILED\)$/p' "$work/console.log"
if ! grep -q '^HYDRA-BUILD-OK$' "$work/console.log"; then
  if ! grep -q '^HYDRA-BUILD-BEGIN$' "$work/console.log"; then
    echo "customize.sh never started in the build VM; console:" >&2
    tr -d '\r' < "$work/serial.log" | tail -150 >&2
  fi
  echo "customize.sh did not succeed in the build VM" >&2
  exit 1
fi
sed -n '/^HYDRA-PACKAGES-BEGIN$/,/^HYDRA-PACKAGES-END$/p' "$work/console.log" \
  | sed '1d;$d' > "$out/$name.packages.txt"

echo "==> compressing"
qemu-img convert -c -O qcow2 "$work/node.qcow2" "$out/$name"
(cd "$out" && sha256sum "$name" > "$name.sha256")

echo "==> built $out/$name"
cat "$out/$name.sha256"
grep -E '^(containerd|kubelet|kubeadm|kubectl|qemu-guest-agent)\s' "$out/$name.packages.txt"
