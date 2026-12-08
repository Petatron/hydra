#!/bin/sh
# Runs INSIDE the build VM that build.sh boots, as root, once (PET-77).
# Installs exactly what the `packages` bootstrap in
# internal/render/templates/cluster.yaml.tmpl installs at boot, so a machine
# booted from this image with `bootstrap: prebaked` needs no package mirror.
#
# Usage: customize.sh <kubernetes version, e.g. v1.35.3> <image version, e.g. 1.35.3-1>
set -eu

K8S_VERSION="$1"
IMAGE_VERSION="$2"
K8S_PKG="${K8S_VERSION#v}"                       # 1.35.3
K8S_MINOR="$(echo "$K8S_VERSION" | cut -d. -f1,2)" # v1.35

export DEBIAN_FRONTEND=noninteractive
aptget() {
  apt-get -o DPkg::Lock::Timeout=600 -o Acquire::Retries=5 -o Acquire::http::Timeout=30 -o Dpkg::Options::=--force-confold "$@"
}

aptget update
aptget install -y containerd apt-transport-https ca-certificates curl gpg qemu-guest-agent

# containerd with the systemd cgroup driver, which kubeadm's kubelet uses.
mkdir -p /etc/containerd
containerd config default > /etc/containerd/config.toml
sed -i 's/SystemdCgroup = false/SystemdCgroup = true/' /etc/containerd/config.toml
grep -q 'SystemdCgroup = true' /etc/containerd/config.toml
systemctl enable containerd

mkdir -p /etc/apt/keyrings
curl -fsSL --retry 5 "https://pkgs.k8s.io/core:/stable:/${K8S_MINOR}/deb/Release.key" \
  | gpg --batch --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg
echo "deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/${K8S_MINOR}/deb/ /" \
  > /etc/apt/sources.list.d/kubernetes.list
aptget update
aptget install -y "kubelet=${K8S_PKG}-*" "kubeadm=${K8S_PKG}-*" "kubectl=${K8S_PKG}-*"
apt-mark hold kubelet kubeadm kubectl

# What the image is, for whoever logs into a node, and for the smoke test.
mkdir -p /etc/hydra
cat > /etc/hydra/node-image <<INFO
HYDRA_NODE_IMAGE_VERSION=${IMAGE_VERSION}
KUBERNETES_VERSION=${K8S_VERSION}
INFO

# Leave no build state behind: every machine must get its own machine-id and
# SSH host keys, and cloud-init must run as on a fresh cloud image.
apt-get clean
rm -rf /var/lib/apt/lists/*
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id
rm -f /etc/ssh/ssh_host_*
# This boot's cloud-init state, logs, generated network config and machine-id.
cloud-init clean --logs --seed --machine-id --configs all 2>/dev/null \
  || cloud-init clean --logs --seed
journalctl --rotate >/dev/null 2>&1 || true
journalctl --vacuum-time=1s >/dev/null 2>&1 || true
