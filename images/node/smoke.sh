#!/usr/bin/env bash
# Boots a built node image with NO network interface and checks, from inside
# the guest, that it carries what `bootstrap: prebaked` promises (PET-77):
# containerd running with the systemd cgroup driver, kubelet/kubeadm/kubectl
# at the image's Kubernetes version and held, and qemu-guest-agent running
# once a guest-agent channel is attached, as the provider attaches one.
# Without a NIC nothing can come from a mirror, so a pass means the image
# alone is enough.
#
# Needs qemu-system-x86_64, qemu-img and cloud-localds (cloud-image-utils);
# uses KVM when /dev/kvm is usable, else TCG (slow).
#
# Usage: images/node/smoke.sh <image.qcow2>
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
arg="${1:?usage: smoke.sh <image.qcow2>}"
img="$(cd "$(dirname "$arg")" && pwd)/$(basename "$arg")"
# shellcheck source-path=SCRIPTDIR source=image.env
. "$here/image.env"
want_pkg="${KUBERNETES_VERSION#v}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

qemu-img create -q -f qcow2 -F qcow2 -b "$img" "$work/disk.qcow2" 10G

cat > "$work/user-data" <<UD
#cloud-config
runcmd:
  - |
    {
      echo "HYDRA-SMOKE-BEGIN"
      cat /etc/hydra/node-image
      echo "containerd=\$(systemctl is-active containerd)"
      echo "systemdcgroup=\$(grep -c 'SystemdCgroup = true' /etc/containerd/config.toml)"
      echo "kubeadm=\$(kubeadm version -o short)"
      echo "kubelet=\$(kubelet --version | awk '{print \$2}')"
      echo "kubectl=\$(kubectl version --client 2>/dev/null | sed -n 's/^Client Version: //p')"
      echo "held=\$(apt-mark showhold | sort | tr '\n' ' ')"
      echo "qga=\$(dpkg-query -W -f '\${Status}' qemu-guest-agent)"
      echo "qgaactive=\$(systemctl is-active qemu-guest-agent)"
      echo "crictl=\$(crictl --runtime-endpoint unix:///run/containerd/containerd.sock info >/dev/null 2>&1 && echo ok || echo fail)"
      echo "HYDRA-SMOKE-END"
    } > /dev/ttyS1 2>&1
  - poweroff
UD
printf 'instance-id: hydra-smoke\nlocal-hostname: hydra-smoke\n' > "$work/meta-data"
cloud-localds "$work/seed.iso" "$work/user-data" "$work/meta-data"

accel=tcg
if [ -w /dev/kvm ]; then accel=kvm; fi
echo "==> booting $(basename "$img") (accel=$accel, no network)"
timeout 900 qemu-system-x86_64 \
  -machine q35,accel="$accel" -cpu max -m 2048 -smp 2 \
  -drive file="$work/disk.qcow2",if=virtio,format=qcow2 \
  -drive file="$work/seed.iso",if=virtio,format=raw,readonly=on \
  -device virtio-serial -chardev socket,path="$work/qga.sock",server=on,wait=off,id=qga0 \
  -device virtserialport,chardev=qga0,name=org.qemu.guest_agent.0 \
  -nic none -display none -no-reboot \
  -serial file:"$work/serial.log" -serial file:"$work/report.log" || {
    echo "qemu failed or timed out; last console lines:" >&2
    tr -d '\r' < "$work/serial.log" | tail -50 >&2 || true
    echo "what the smoke check printed:" >&2
    tr -d '\r' < "$work/report.log" | tail -50 >&2 || true
    exit 1
  }

result="$(sed -n '/HYDRA-SMOKE-BEGIN/,/HYDRA-SMOKE-END/p' "$work/report.log" | tr -d '\r')"
echo "$result"
[ -n "$result" ] || { echo "no smoke output; last console lines:" >&2; tail -80 "$work/serial.log" >&2; exit 1; }

fail=0
check() { # check <key> <expected value>
  got="$(echo "$result" | sed -n "s/^$1=//p")"
  if [ "$got" = "$2" ]; then echo "ok   $1=$got"; else echo "FAIL $1: want '$2', got '$got'"; fail=1; fi
}
check KUBERNETES_VERSION "$KUBERNETES_VERSION"
check HYDRA_NODE_IMAGE_VERSION "${want_pkg}-${IMAGE_REVISION}"
check containerd active
check systemdcgroup 1
check kubeadm "$KUBERNETES_VERSION"
check kubelet "$KUBERNETES_VERSION"
check kubectl "$KUBERNETES_VERSION"
check held "kubeadm kubectl kubelet "
check qga "install ok installed"
# Started by udev when the provider's guest-agent channel appears (the
# unit is static), as this VM's virtio-serial port stands in for.
check qgaactive active
check crictl ok
exit "$fail"
