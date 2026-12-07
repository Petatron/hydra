# Hydra node image (PET-77)

A machine booted from the stock Ubuntu cloud image installs containerd, kubelet, kubeadm and kubectl
at boot, from the Ubuntu archive and `pkgs.k8s.io` (`image.bootstrap: packages`, the default). If a
mirror is slow, the boot outlasts the control-plane MachineHealthCheck's 600 s startup timeout, and
Cluster API replaces a healthy but slow machine with one that boots into the same outage. This
happened on hardware on 2026-11-10.

The node image is the same cloud image with those packages already installed. A cluster whose
`hydra.yaml` says `image.bootstrap: prebaked` boots from it with no apt call and no package mirror.

## What is in it

- The Ubuntu cloud image named in [`image.env`](image.env), pinned by serial and SHA256.
- `containerd` from the Ubuntu archive, configured for the systemd cgroup driver, enabled.
- `kubelet`, `kubeadm`, `kubectl` at `KUBERNETES_VERSION` from `pkgs.k8s.io`, held.
- `qemu-guest-agent`. Its unit is static: udev starts it when the machine's guest-agent channel
  appears, which the provider adds to every domain. It is not, and cannot be, `systemctl enable`d.
- `/etc/hydra/node-image`, which records the image version and Kubernetes version.

No machine-id, SSH host keys, cloud-init state or apt lists are kept, so each machine gets its own.
These are exactly the packages the `packages` bootstrap in
[`cluster.yaml.tmpl`](../../internal/render/templates/cluster.yaml.tmpl) installs. Keep the two in
step.

**Still fetched at boot:** the control-plane and kube-proxy container images from
`registry.k8s.io`, and Cilium's from `quay.io`. The image removes the package mirrors only.

**One Kubernetes version per image.** `spec.kubernetesVersion` must equal the image's
`KUBERNETES_VERSION`, and `hydra cluster upgrade` refuses `prebaked` clusters for now.

## Versions

Release tag `node-image/v<kubernetes>-<revision>`, e.g. `node-image/v1.35.3-1`. Image file
`hydra-node-ubuntu-24.04-k8s-v1.35.3-1-amd64.qcow2`. These tags are separate from the CLI's `v*`
tags, and the release is never marked latest.

To publish a new image, change `image.env` in a PR:

- new Kubernetes patch: set `KUBERNETES_VERSION` and reset `IMAGE_REVISION` to 1;
- anything else, such as a newer Ubuntu serial for security fixes or a change to `customize.sh`:
  bump `IMAGE_REVISION`.

When a merge to `main` carries an `image.env` whose tag does not exist yet,
[`node-image.yml`](../../.github/workflows/node-image.yml) builds the image, boots it with no
network to check it, then tags that commit and publishes the release with the image, its `.sha256`
and its package list. A PR runs the same build and check, and publishes nothing. How often to
refresh the Ubuntu serial is PET-63's decision.

## Use it

Anywhere with `virsh` access to the hypervisor that holds the cluster's storage pool (`k8s-workers`
here; through libvirt, so no root on the hypervisor):

```bash
tag=node-image/v1.35.3-1
img=hydra-node-ubuntu-24.04-k8s-v1.35.3-1-amd64.qcow2
gh release download "$tag" -R Petatron/hydra -p "$img" -p "$img.sha256"
sha256sum -c "$img.sha256"
virsh vol-create-as k8s-workers "$img" "$(wc -c < "$img" | tr -d ' ')" --format qcow2
virsh vol-upload --pool k8s-workers "$img" "$img"
virsh pool-refresh k8s-workers
virsh vol-dumpxml --pool k8s-workers "$img" | grep -E "<format|<capacity"
```

`hydra validate` checks that the image is in the pool.

Then, in `hydra.yaml`:

```yaml
spec:
  kubernetesVersion: v1.35.3            # must match the image
  image:
    name: hydra-node-ubuntu-24.04-k8s-v1.35.3-1-amd64.qcow2
    bootstrap: prebaked
```

Machines clone the image as a backing store, so **never overwrite or delete an image file that a
machine still uses**. Each version has its own file name, so add new ones and remove old ones
only once no machine refers to them.

Changing the image of a running cluster rolls every machine onto it, the control plane first.

## Build it yourself

On Linux with `qemu-system-x86`, `qemu-utils`, `cloud-image-utils` and `curl` (KVM strongly
recommended), no root:

```bash
images/node/build.sh out          # boots the cloud image once, runs customize.sh in it via cloud-init
images/node/smoke.sh out/*.qcow2  # boots the result with no NIC and checks what it carries
```
