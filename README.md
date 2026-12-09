# hydra

[![CI](https://github.com/Petatron/hydra/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Petatron/hydra/actions/workflows/ci.yml)
[![E2E](https://github.com/Petatron/hydra/actions/workflows/e2e.yml/badge.svg?branch=main)](https://github.com/Petatron/hydra/actions/workflows/e2e.yml)
[![Coverage](https://codecov.io/gh/Petatron/hydra/branch/main/graph/badge.svg)](https://codecov.io/gh/Petatron/hydra)
[![Go](https://img.shields.io/github/go-mod/go-version/Petatron/hydra?logo=go&logoColor=white)](./go.mod)
[![Cluster API](https://img.shields.io/badge/Cluster%20API-v1.14-326CE5?logo=kubernetes&logoColor=white)](https://cluster-api.sigs.k8s.io/)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](./LICENSE)

`hydra` is the command-line tool for **Project Hydra**, an open-source on-prem Kubernetes
lifecycle platform built on [Cluster API](https://cluster-api.sigs.k8s.io/), with libvirt/KVM as its
infrastructure provider
([`cluster-api-provider-hydra`](https://github.com/Petatron/cluster-api-provider-hydra)).

You describe a cluster in one file, `hydra.yaml` (its control plane, node pools, CNI and platform
addons), and `hydra` turns it into Cluster API resources, keeps the live cluster matching it, and
removes what you take out of it, within safe limits.
The CLI is a **stateless orchestrator**: every cluster's desired and actual state lives in
Kubernetes, never on your machine. There is no local database, cache or inventory, and an
interrupted command can always be re-run.

> **Status:** early, latest release v0.13.1. `validate`, `render`, `bootstrap`,
> `cluster create/apply/plan/status/delete`, platform addons (`spec.addons`), Cilium through CAAPH
> (`cni: hydra`, `spec.network.ciliumVersion`), the self-hosting pivot,
> self-hosted teardown, and CI deploy access (`ci render/init/token`, OIDC issuers in
> `spec.controlPlane.authentication`) work today.

## Install

With [Homebrew](https://brew.sh), on macOS or Linux (amd64 and arm64):

```bash
brew install petatron/tap/hydra
```

Always use the full name `petatron/tap/hydra`. A bare `brew install hydra` installs homebrew-core's
`hydra`, an unrelated tool (THC-Hydra). The formula installs shell completions for bash, zsh and
fish, and `brew upgrade` picks up each release.

Without Homebrew, release binaries with SHA256 sums in `checksums.txt` are on the
[releases page](https://github.com/Petatron/hydra/releases). For example, on Linux amd64:

```bash
v=v0.13.1; os=linux; arch=amd64
curl -fsSLO https://github.com/Petatron/hydra/releases/download/$v/hydra-$os-$arch
curl -fsSLO https://github.com/Petatron/hydra/releases/download/$v/checksums.txt
grep " hydra-$os-$arch\$" checksums.txt | sha256sum -c -   # macOS: shasum -a 256 -c -
mkdir -p ~/.local/bin && install -m 0755 hydra-$os-$arch ~/.local/bin/hydra
~/.local/bin/hydra version   # add ~/.local/bin to PATH to call it as plain `hydra`
```

For the latest commit on main, `go install github.com/Petatron/hydra/cmd/hydra@main`. For your own
checkout, `go install ./cmd/hydra`, or `make build` (the binary lands in `bin/hydra`).

## Quickstart: a self-hosted cluster and back

**What the machine running hydra needs:**

- A container runtime kind can use: Docker, Podman or nerdctl, usable without sudo.
- Network reach, from that runtime's containers, to the hypervisor's libvirt TLS port (16514) and
  to the cluster's control-plane endpoint. The bootstrap cluster's controllers run in a container
  and dial from there; `hydra validate` checks this.
- **On a host that is itself a Kubernetes node or a hypervisor**, install Docker so it cannot change
  the iptables `FORWARD` policy, which those hosts rely on. Before installing Docker:
  `echo '{"ip-forward-no-drop": true}' | sudo tee /etc/docker/daemon.json`.
- The hypervisor's TLS client credentials in a directory: `cacert.pem`, `clientcert.pem`,
  `clientkey.pem`.

**The whole path:**

```bash
# 1. Describe the cluster in hydra.yaml (see examples/), then check the host and hypervisor
hydra validate -f hydra.yaml --hypervisor-credentials ./libvirt-pki

# 2. Build it and make it manage itself (bootstrap kind, create, pivot, delete kind)
hydra cluster create -f hydra.yaml --self-hosted --hypervisor-credentials ./libvirt-pki

# 3. Day 2: change hydra.yaml (pool sizes, an addon), preview, apply, against the cluster itself
hydra cluster plan   -f hydra.yaml --management-kubeconfig ./<name>.kubeconfig
hydra cluster apply  -f hydra.yaml --management-kubeconfig ./<name>.kubeconfig
hydra cluster status -f hydra.yaml --management-kubeconfig ./<name>.kubeconfig

# 4. Tear it down: move it into a bootstrap cluster, delete it there, remove kind
hydra cluster delete -f hydra.yaml --self-hosted
```

- `create --self-hosted` refuses to build when it cannot show the cluster does not already exist
  (this machine cannot reach the endpoint, or Hydra chooses it). Pass `--fresh` once you have
  checked.
- `apply` also removes what you took out of `hydra.yaml`: a dropped addon is uninstalled, a removed
  pool only with `--prune-pools=<pool>`. `plan` shows each one first; see
  [Create, inspect and delete a cluster](#create-inspect-and-delete-a-cluster).
- Every step can be interrupted and run again: each command finds where things are and continues.
  A move interrupted part way leaves the Cluster on both sides; the command says so, and
  `--finish-split` finishes it.

## Describe a cluster

```yaml
apiVersion: hydra.io/v1alpha1
kind: ClusterConfig
metadata:
  name: lab
spec:
  storagePool: vm-pool                 # libvirt pool for machine disks
  image:
    name: ubuntu-24.04-server-cloudimg-amd64.img   # must already be in that pool
  network:
    controlPlaneEndpoint: 192.168.15.11            # outside every DHCP range
    bridges: [br0]
  controlPlane:
    replicas: 3
    vcpus: 2
    memory: 6Gi
    diskSize: 40Gi
```

More complete examples, including a Hydra-managed network, per-cluster hypervisor credentials and
autoscaled node pools, are in [`examples/`](examples/).

| Field | Default | Notes |
|---|---|---|
| `metadata.namespace` | `default` | Management-cluster namespace for the objects |
| `spec.kubernetesVersion` | `v1.35.3` | |
| `spec.hypervisor` | (provider-wide) | `address` + `credentialsSecretName` (default `<name>-libvirt-pki`) |
| `spec.image.bootstrap` | `packages` | `packages` installs containerd and Kubernetes at boot, from the distribution mirror and pkgs.k8s.io; `prebaked` boots the [Hydra node image](images/node/README.md), which carries them, so no package mirror is needed at boot (PET-77) |
| `spec.network.controlPlaneEndpoint` | — | IPv4 or DNS name (port 6443 only). Required unless `managedNetwork` is set, in which case Hydra picks it |
| `spec.network.podCIDR` / `serviceCIDR` | `10.244.0.0/16` / `10.96.0.0/12` | The pod CIDR is also Cilium's IPAM pool and must hold a /24 per node; the service CIDR may be at most a /12 |
| `spec.network.cni` | `hydra` | `hydra` installs Cilium through CAAPH; `external` installs no CNI, for a CNI managed elsewhere (see below) |
| `spec.network.mtu` | `1500` | Cilium MTU. Only with `cni: hydra` |
| `spec.network.ciliumVersion` | `1.19.1` | Cilium chart version, one hydra allows (`1.19.1`, `1.19.11`); changing it upgrades Cilium. Only with `cni: hydra` |
| `spec.network.nodeInterface` / `vipInterface` | `enp1s0` / derived | Guest NICs for the Node address and the API VIP |
| `spec.controlPlane` | 3 × 4 vCPU / 8Gi / 40Gi | Replicas must be 1, 3 or 5 |
| `spec.controlPlane.schedulable` | `true` if no node pools | Removes the control-plane taint |
| `spec.nodePools[]` | — | `name`, `replicas` or `autoscaling: {min, max, scaleDown}`, size, `labels` (not in the `kubernetes.io` / `k8s.io` namespaces, which the kubelet refuses) |
| `spec.autoscaler` | `hydra` | `hydra` runs the cluster's Cluster Autoscaler on the management cluster when a pool is autoscaled; `external` runs none, for one managed elsewhere (see below) |
| `spec.addons[]` | — | Addons, each a Helm chart: declared in full (`name`, `repoURL`, `chart`, `version`, `namespace`, optional `releaseName`, `values`, `protected`), or, deprecated, a catalogue `name` with optional `version` and `params` (see below) |

## Render it

```bash
hydra cluster render -f hydra.yaml            # to stdout
hydra cluster render -f hydra.yaml -o out/    # to out/<name>.yaml
```

The output contains the HydraCluster, Cluster, KubeadmControlPlane (with kube-vip holding the API
endpoint), a MachineHealthCheck, a MachineDeployment for each node pool, a
**HelmChartProxy that installs Cilium** once the cluster's API is up, and, when a pool is
autoscaled, the cluster's **Cluster Autoscaler** with its ServiceAccount, Role and RoleBinding.

Cilium is configured from [`internal/addons/cilium-values.yaml`](internal/addons/cilium-values.yaml),
the canonical values for every Hydra cluster. It is a template: the settings every cluster shares
are cluster-pool IPAM, a VXLAN tunnel, kube-proxy kept, and Hubble certificates issued in the
cluster by a CronJob. Four values are sentinels filled in per cluster: the cluster name
(`metadata.name`), the pod CIDR (`podCIDR`), the MTU (`mtu`), and the operator's replicas, which are
2 when the cluster always has at least two nodes (control plane plus each pool's fixed size or
autoscaling minimum) and 1 otherwise. To install Cilium another way (with `cni: external`), copy the
shared settings and set those four from the cluster's hydra.yaml, so a later hand-over changes
nothing. Never pass the file to Helm unchanged: it would install the sentinels.

### Cilium: `cni: hydra`

`cni: hydra` (the default) renders the HelmChartProxy `<cluster>-cilium`, which
[Cluster API Add-on Provider Helm](https://github.com/kubernetes-sigs/cluster-api-addon-provider-helm)
(CAAPH) installs on the cluster and keeps at `spec.network.ciliumVersion` (ADR-002). So the
management cluster needs CAAPH: `hydra bootstrap` installs it, and `create` refuses without it.

- **The proxy selects the Cluster by its `cni.hydra.io/cilium` label**, valued with the cluster's
  name. hydra sets the label and never removes it, because **removing it uninstalls Cilium from the
  running cluster**, and nodes still read Ready afterwards. Do not remove it by hand.
- **Upgrading Cilium is a hydra.yaml change:** set `ciliumVersion` and run `apply` (`plan` shows the
  change first). CAAPH upgrades the same release in place. The allowed versions are in the
  catalogue (`internal/addons`); `hack/check-cilium.sh` renders the chart with hydra's values at
  each of them, weekly and on every change.
- `create`, `apply` and the pivot wait for CAAPH to report Cilium installed at the version asked for,
  **and then for its agents and operator to roll out at that version.** CAAPH reports the release
  Ready once Helm has applied it, before any agent restarts, so hydra reads the `kube-system/cilium`
  DaemonSet and `cilium-operator` Deployment through the cluster's kubeconfig Secret.
  `status` shows `CNI installing` with CAAPH's reason, then `CNI rolling out (n/m)` (agents updated
  and available, of those desired), then `CNI ready`; `CNI uninstalled` if the Cluster lost its
  label. A pivot refuses to start, or to finish, on a cluster without its CNI rolled out.
- **Reading the rollout needs the workload cluster's API**, at the address in its kubeconfig Secret
  (a self-hosted cluster is read through the management connection, `--bastion` included). Where
  hydra cannot reach it:
  - a `create` or `apply` that **changed the CNI** (created its proxy, or changed `ciliumVersion`
    or its values) fails after a short retry with `CNI rollout unknown`, once everything else is
    done: hydra cannot prove Cilium rolled out. The change itself is applied. hydra records it on
    the proxy (annotation `hydra.io/cni-rollout-pending`), so **every later `create`, `apply`,
    pivot and `status` stays strict**, unrelated changes included, until a `create` or `apply`
    run from where the API is reachable sees the rollout complete and removes the record
    (`status` only reads it, and shows `CNI rollout unknown, change pending verification since
    generation N`). `--bastion` forwards only the management API, so for a cluster that does
    not manage itself that apply must run on a host that routes to the API address in the
    cluster's kubeconfig Secret. Someone who has checked the rollout another way can remove the
    record by hand on the management cluster:
    `kubectl -n <namespace> annotate helmchartproxy <cluster>-cilium hydra.io/cni-rollout-pending-`. An apply
    interrupted between writing the proxy and recording the change leaves no record;
  - any other `create` or `apply`, and `status`, count the CNI ready on its release alone and say
    so: `CNI ready (rollout unverified: <error>)`;
  - a pivot refuses: it is run by hand, from where the cluster is reachable.
- **A change to Cilium's values alone (MTU, pod CIDR) restarts the agents and the operator:**
  hydra's values set `rollOutCiliumPods` and `operator.rollOutPods`, so the pods roll when
  `cilium-config` changes, and the CNI is ready only once they are back (PET-105). Turning these on
  is itself such a change: the first `apply` with a hydra that has them restarts every Cilium agent
  and operator of an existing cluster once.
- hydra trusts the release only once CAAPH has carried the proxy's latest spec into it (the proxy's
  `observedGeneration` and its `HelmReleaseProxySpecsUpToDate` condition), so a change to Cilium's
  values alone is not reported done by the old release.
- **Pin `ciliumVersion`.** Without it a cluster takes the catalogue's default, so a hydra release
  that moves the default upgrades Cilium on your next `apply` (`plan` shows it first), and `upgrade`
  refuses until that has been applied.
- **hydra's Cilium is never put on a running cluster without your say-so.** For a cluster that
  already runs, `create` and `apply` refuse `cni: hydra` unless hydra's proxy installed its CNI:
  when the Cluster lacks the label, or carries it but hydra's proxy never installed anything (built
  or adopted with the label, or an older hydra's ClusterResourceSet removed). Check what runs there,
  then rerun with **`--adopt-cni`**: hydra's Cilium is installed over it, taking over Cilium objects
  that have no Helm release. `plan --adopt-cni` previews it. A new cluster, or one whose API has not
  come up yet, needs no flag.
- The proxy sets `takeOwnership`, so CAAPH adopts Cilium objects that exist without a Helm release
  (a cluster whose Cilium was installed another way) instead of failing. CAAPH applies options only
  when it first installs, so this is set from the first render.
- **The CNI is never removed**: not by `apply`, not with `--allow-remove`, and `create`, `apply` and
  `upgrade` refuse to switch a cluster whose Cilium this proxy installs to `cni: external`, since
  the switch drops the label. `plan` shows the refusal.

#### Leaving hydra's Cilium

Handing Cilium to another tool without uninstalling it is a break-glass procedure, proven in kind
(PET-97) and not automated: with CAAPH running, deleting the proxy or the label uninstalls Cilium
even if its finalizers are removed first. On the management cluster:

1. Scale CAAPH to 0 (`kubectl -n caaph-system scale deployment caaph-controller-manager --replicas 0`).
2. Set every webhook in `caaph-validating-webhook-configuration` and
   `caaph-mutating-webhook-configuration` to `failurePolicy: Ignore`; with CAAPH down they would
   otherwise block the next step.
3. Remove the finalizers from the cluster's Cilium HelmReleaseProxy and HelmChartProxy, delete
   both, and remove the Cluster's `cni.hydra.io/cilium` label.
4. Restore the webhooks to `Fail` and scale CAAPH back to 1.
5. Set `cni: external` in hydra.yaml. Cilium keeps running, with its Helm release, for the new owner
   to adopt.

#### Clusters on the old ClusterResourceSet

hydra v0.5 and earlier installed Cilium through a ClusterResourceSet (`<cluster>-cilium`), which
left no Helm release on the cluster. On such a cluster this hydra refuses `create`, `apply`,
`upgrade` and the pivot with `cni: hydra`, and never switches it over on its own. To keep its
Cilium as it is, set `cni: external`. To move it under CAAPH:

1. Check that the running Cilium matches the canonical values above at the version you will set in
   `ciliumVersion`, so the takeover changes nothing.
2. Delete the old ClusterResourceSet and its ConfigMap on the management cluster
   (`kubectl -n <ns> delete clusterresourceset,configmap <cluster>-cilium`). This leaves Cilium
   running: a ClusterResourceSet never deletes what it applied.
3. `hydra cluster plan --adopt-cni`, then `hydra cluster apply --adopt-cni`. CAAPH takes the
   existing objects over (`takeOwnership`), and any value that differs is set right at CAAPH's next
   resync (up to 10 minutes).

This takeover was proven in kind for a Cilium without a Helm release (PET-97), not yet for one
applied by a ClusterResourceSet on hardware.

### A CNI managed elsewhere: `cni: external`

With `spec.network.cni: external`, the output has no Cilium HelmChartProxy and no
`cni.hydra.io/cilium` label on the Cluster; nothing else changes. Use it when Argo CD, Helm or a
person owns the CNI, including a cluster built before hydra managed it.

- The external CNI must use `podCIDR` as its pod address pool: kubeadm is given that CIDR either way.
- Nodes stay NotReady until the CNI is installed, so `create` keeps waiting until it is. Install it
  while `create` waits, or pass `--wait=false` and follow with `status`.
- `create` refuses `cni: hydra` for an existing Cluster that lacks the CNI label (or carries it with
  a value other than the cluster's name), because hydra's Cilium would then be installed on top of
  the CNI already there, unless `--adopt-cni` says to (see above). `plan` warns about the same case.
- A cluster whose Cilium hydra installs through CAAPH cannot be switched to `external` (see above).
  For one still on the old ClusterResourceSet, `external` leaves Cilium running: the set applied it
  once and never removes it. Server-side apply drops the Cluster's `cni.hydra.io/cilium` label only
  when hydra's field manager is its sole owner. A label that stays keeps the old set selecting the
  cluster, so `create` fails after applying (rerunning is safe), `upgrade` refuses before rolling
  any machine, and `plan` warns when its dry-run keeps the label; all three print the
  `kubectl label` command that removes it, aimed at the management cluster.

### Addons: `spec.addons`

```yaml
spec:
  addons:
    - name: keda                                  # names the proxy: <cluster>-keda
      repoURL: https://kedacore.github.io/charts  # https:// Helm repository, or oci:// registry
      chart: keda
      version: 2.21.1                             # exact; no ranges
      namespace: keda                             # created if missing
      releaseName: keda                           # optional; defaults to name
      values: {}                                  # optional; the chart's Helm values, as written
      protected: true                             # optional; the default (see below)
```

Each addon becomes a `HelmChartProxy` (`<cluster>-<addon>`) that
[Cluster API Add-on Provider Helm](https://github.com/kubernetes-sigs/cluster-api-addon-provider-helm)
(CAAPH) installs on the cluster and keeps in step with hydra.yaml (ADR-002, amended by PET-108).
`hydra bootstrap` installs CAAPH; `create` refuses a hydra.yaml with addons on a management
cluster without it, and `status` shows each addon's state.

- **Any chart, no hydra release needed.** hydra installs a full entry exactly as declared and
  does not vet it: `validate`, `plan`, `create` and `apply` say so on stderr. The CNI is not an
  addon you declare: it is `spec.network.cni`.
- `validate` checks the entry: an `https://` or `oci://` repository with no credentials, query or
  fragment in it (private repositories are not supported yet); an exact chart version; DNS-label
  names; a release name Helm accepts (53 characters); and no `{{` anywhere in `values`, because
  CAAPH would template it and `render` must show what is installed. Two addons, or an addon and
  the CNI, may not share a release.
- **Never put a credential in `values`:** they are rendered, and stored in the HelmChartProxy, where
  anyone who can read hydra.yaml or the management cluster can read them. Point the chart at an
  existing Secret instead; hydra notes values whose keys look like credentials.
- **Protected by default.** Removing a protected addon from hydra.yaml makes `plan` show *refused*
  and `apply` refuse, unless `--allow-remove=<addon>` names it: uninstalling a chart can delete its
  CRDs and every custom resource with them (KEDA's ScaledObjects, for one). `render` records the
  setting on the proxy as `hydra.io/protected`, and `apply` reads it from the live proxy, because by
  then hydra.yaml no longer lists the addon. So to let an addon go without the flag, first apply
  it with `protected: false`, then remove it.
- **Changing an addon's `repoURL`, `chart`, `releaseName` or `namespace` reinstalls it:** CAAPH
  uninstalls the release before installing it again. `plan` shows it as a reinstall; for a
  protected addon `create` and `apply` refuse unless `apply --allow-remove=<addon>` names it, and
  the CNI is never reinstalled. A version or values change is an ordinary upgrade.
- **Renaming an addon** leaves its old proxy to prune, and deleting that proxy uninstalls its
  release. If the renamed entry keeps the same release, `apply` refuses outright: no flag removes a
  proxy whose release hydra.yaml still declares. Keep the name, or give the renamed addon its own
  `releaseName` (a fresh install).
- **Deprecated: naming a catalogue addon.** `- name: metrics-server` (or `keda`), with an optional
  `version` from the catalogue and its `params`, still works. hydra prints the full entry to
  write instead; it renders the same proxy spec, so switching to it reinstalls nothing. The
  catalogue ([`internal/addons`](internal/addons/addons.go)) will drop these entries in a later
  release:

  | Addon | Versions | Params | Protected |
  |---|---|---|---|
  | `keda` | `2.21.0`, `2.21.1` (default) | none; namespace `keda` | yes: its CRDs are part of the release |
  | `metrics-server` | `3.13.1`, `3.14.0` (default) | `kubeletInsecureTLS` (default `true`): kubeadm's kubelets serve self-signed certificates, which metrics-server cannot verify without this | no |

- A version change in hydra.yaml upgrades the addon on the next `create`. A change made on the
  workload cluster behind CAAPH's back is put right at CAAPH's next resync (up to 10 minutes).
- A full entry always names its version. A deprecated catalogue entry without one takes the
  catalogue's default, so a hydra release that moves the default upgrades it on your next
  `create` (`plan` shows the change first).
- `create` does not wait for addons: they settle after the cluster is Available. `status` shows
  each one, and the reason when it is not Ready. A pivot waits for every addon to be Ready on the
  target before it deletes the bootstrap cluster.
- **Removing an unprotected addon from hydra.yaml and running `apply` uninstalls it**; `create`
  leaves its `HelmChartProxy` in place. Protected addons need `--allow-remove=<addon>`; the CNI is
  never removed. Deleting a
  `HelmChartProxy` by hand, or removing the Cluster's `hydra.io/cluster` label, also uninstalls the
  addon within seconds, and CAAPH has no way to keep it.

Machine and bootstrap templates are named after their content (`<cluster>-cp-1a2b3c4d`), so
changing a machine's size or a pool's labels produces a new template and a rolling replacement
rather than an in-place edit Cluster API would refuse or apply only to future machines.

`render` contacts no cluster, and the same input always gives byte-identical output, so you can
review the result, diff it between versions, or commit it to your own GitOps repository. It never
contains secrets: hypervisor credentials are referenced by Secret name only.

### Cluster Autoscaler: `autoscaler: hydra`

When a pool has `autoscaling: {min, max}`, hydra renders the cluster's Cluster Autoscaler: a
Deployment `<cluster>-cluster-autoscaler` in the cluster's namespace **on the management
cluster**, next to the Cluster API objects it scales. It reads the workload cluster through the
`<cluster>-kubeconfig` Secret Cluster API keeps, and runs the release hydra pins for the cluster's
Kubernetes minor (`hydra version`); a minor with no pin is refused by `validate` and `upgrade`.
Its Role reads the cluster's Cluster API objects and may scale **only the autoscaled pools**, by
name; it is not granted Secrets.

```yaml
spec:
  nodePools:
    - name: system
      autoscaling: {min: 2, max: 3, scaleDown: false}   # grows, never shrinks
    - name: md-0
      autoscaling: {min: 1, max: 10}
```

- **`scaleDown: false`** keeps a pool from shrinking: its MachineDeployment carries a
  scale-down utilization threshold of 0 and unneeded and unready times of ten years, so no node
  there, an empty one included, becomes a candidate; its Machines carry a
  `hydra.io/scale-down: "false"` label, on which the admission policy below refuses the delete
  mark. The annotations do the work: Cluster Autoscaler drains a node before it marks it, so the
  policy alone would leave a drained node in place.
- **The machine policy.** The autoscaler marks the Machine it removes with an annotation, which
  needs `update` on Machines, and RBAC cannot narrow that. A ValidatingAdmissionPolicy,
  `hydra-cluster-autoscaler-machines`, lets an autoscaler ServiceAccount change nothing on a
  Machine but that one annotation, only on its own cluster's worker Machines, and never on a
  `scaleDown: false` pool. `hydra bootstrap` and `pivot` install it with the providers;
  `hydra ci render` includes it; otherwise `hydra cluster render --machine-policy` prints it.
  `apply` refuses to create an autoscaler where it is missing or out of date.
- **One autoscaler per cluster.** Leader election uses the Lease `kube-system/cluster-autoscaler`
  on the workload cluster, so an autoscaler already running (by hand, or from Argo CD) keeps it
  until it stops; remove the old one after hydra's is running. An old one started with other
  `--leader-elect-resource-*` flags does not share the Lease, and both would act: stop it first,
  or set `autoscaler: external`. `autoscaler: hydra` is the default, so check before the first
  apply of a cluster whose autoscaler runs elsewhere. `pivot` starts the autoscaler on the cluster itself and removes
  the source's; `delete` removes it before the Cluster.
- **Upgrades.** `hydra cluster upgrade` leaves the autoscaler on the previous minor's release;
  applying hydra.yaml with the new `kubernetesVersion` moves it.
- **Known limitations.** The autoscaler reads the kubeconfig when it starts; when Cluster API
  rotates that Secret's certificate, restart the Deployment. `scaleDown: false` is fenced at the
  Machine (the delete mark), not on the MachineDeployment's scale: the autoscaler needs to patch a
  pool's scale to grow it, and RBAC cannot tell growing from shrinking, so a leaked autoscaler
  token could still lower a `scaleDown: false` pool's replicas.

### Another Cluster Autoscaler: `autoscaler: external`

`external` renders no autoscaler and no RBAC for one; the pools' MachineDeployments still carry
the min and max annotations a Cluster Autoscaler with the `clusterapi` provider reads. `upgrade`
then checks that registry.k8s.io publishes a release for the target minor, and says to move your
autoscaler to it.

## Check the host first

```bash
hydra validate -f hydra.yaml --hypervisor-credentials ./libvirt-pki
```

`validate` checks, read-only, what bootstrap and create will need:
- a container runtime kind can use;
- the hypervisor's libvirt TLS listener (16514), and that its plaintext one (16509) is closed;
- the client certificate (keyEncipherment, validity) and the TLS login;
- the storage pool and its free space, and the base image;
- each bridge: up, and no port holding an address of its own;
- the control-plane endpoint: free, on a network that is reachable (for a managed network,
  through its gateway).

Reachability is judged from where Cluster API's controllers run: inside the bootstrap cluster's
kind node when it exists, else from this machine. Silence from the endpoint proves it free only
once its network is shown reachable; otherwise the check warns rather than passes. Every result is
PASS, WARN or FAIL with a fix, and the command exits non-zero on any FAIL. Without
`--hypervisor-credentials` the checks that need a libvirt login are reported as not checked.

## Bootstrap a management cluster

```bash
hydra bootstrap -f hydra.yaml --hypervisor-credentials ./pki   # cacert.pem, clientcert.pem, clientkey.pem
hydra bootstrap kubeconfig -f hydra.yaml > bootstrap.kubeconfig
hydra bootstrap delete -f hydra.yaml
```

`bootstrap` creates a kind cluster named `hydra-bootstrap-<name>` on this machine (Docker, Podman
or nerdctl is needed, but no `kind` or `clusterctl` binary) and installs cert-manager, Cluster API
the Hydra provider and Cluster API Add-on Provider Helm (for `spec.addons`) at the versions this
CLI pins. It then writes the hypervisor credentials
Secret named in `spec.hypervisor`, labelled so that `clusterctl move` carries it to the cluster's
own control plane later. It takes about 75 seconds from nothing.

- `spec.hypervisor` is required: the temporary cluster has no manager-wide hypervisor settings.
- Nothing is recorded locally. Re-running continues an interrupted run, and a run with nothing
  left to do changes nothing. A provider installed at another version is reported, not changed.
- Your kubeconfig and current context are left alone; use `hydra bootstrap kubeconfig`.
- `delete` refuses while the kind cluster still manages a Cluster API Cluster, because that
  cluster's machines would be left running with nothing managing them. `--force` overrides.
- The controllers run inside the kind node container on this machine, so the hypervisor (TLS, port
  16514) and the new cluster's API endpoint must be reachable from that container, not only from
  this host. An address on `127.0.0.1`, or one only this host can route, will not work.
- `delete` and `kubeconfig` read only `metadata.name`, so a config that fails validation never
  blocks cleanup.
- clusterctl reads release metadata from GitHub; set `GITHUB_TOKEN` if you hit the anonymous
  API rate limit.

## Create, inspect and delete a cluster

```bash
hydra cluster plan   -f hydra.yaml   # what create/apply would change, against the live management cluster
hydra cluster create -f hydra.yaml   # apply, wait for Available, write ./<name>.kubeconfig
hydra cluster apply  -f hydra.yaml   # create, then prune what hydra.yaml no longer lists
hydra cluster status -f hydra.yaml
hydra cluster delete -f hydra.yaml   # asks for the cluster name; --yes skips that
```

These act on `--management-kubeconfig`, or else on the cluster's bootstrap kind cluster; your
current kubectl context is never used.

### A management cluster behind a jump host: `--bastion`

When the management cluster's API is reachable only from inside its network, as with a private EKS
or GKE cluster, go through an SSH jump host:

```bash
hydra cluster plan -f hydra.yaml --management-kubeconfig ./mgmt.kubeconfig --bastion ops@jump.example.com
```

`--bastion user@host[:port]` works on `create`, `apply`, `plan`, `status`, `delete` and `upgrade`,
and needs `--management-kubeconfig`. It does the following:

- hydra starts the system `ssh -N -L` to the API server in the kubeconfig's current context, talks to
  the API through a local port, and stops ssh when the command ends, or when hydra gets SIGTERM,
  SIGHUP or SIGINT, even one sent to hydra alone (on Linux, also if hydra is killed outright). ssh's connection sharing (`ControlMaster`) is
  turned off for the tunnel, so no shared master keeps the forward open afterwards. Your agent is
  never forwarded to the bastion (`ForwardAgent=no`), and a bastion whose `~/.ssh/config` entry has
  a `LocalForward`, `RemoteForward` or `DynamicForward` is refused, since those would stay open
  beside the tunnel; give `--bastion` a `Host` entry without them;
- TLS is still verified against the API server's own name (the kubeconfig's `tls-server-name`, or
  else the server's host), so the jump host only relays encrypted traffic. A kubeconfig with
  `insecure-skip-tls-verify` or `proxy-url` is refused;
- if the tunnel drops while a command runs, hydra says so with ssh's reason. The command then fails
  or times out as for any unreachable API; run it again, which is always safe;
- because it is your own `ssh`, `~/.ssh/config` applies: keys, agent, `known_hosts`, `ProxyJump`,
  and a `ProxyCommand` through Tailscale, Cloudflare Access, AWS SSM or GCP IAP;
- ssh runs with `BatchMode=yes` and never prompts, so a missing key or an unknown host key fails fast
  with ssh's own message (accept the host key once by hand, or pin it in `known_hosts`);
- safety checks that ask which cluster the kubeconfig belongs to (such as `delete` refusing a
  self-hosted cluster) still use the kubeconfig as given, never the tunnel's `127.0.0.1`.

Only the management API goes through the tunnel; hydra does not contact the workload cluster's API.
`create --self-hosted` and `delete --self-hosted` refuse it, and `pivot` does not take it. The
`kubectl --kubeconfig …` commands hydra suggests in its messages do not go through the tunnel; run
them from a host that reaches the API, or through your own `ssh -L`.

- `create` server-side applies the rendered objects (field manager `hydra`) and reports the
  controllers' own conditions until the cluster is Available, its CNI applied (or, with
  `cni: external`, its nodes Ready), and any rollout finished. `--timeout` ends the wait, not the creation; rerunning is always safe.
- It refuses to take over objects of the same name that another cluster owns, or that hydra did
  not make (`--adopt` allows the latter), and refuses while the cluster is being deleted.
- `plan` diffs against the live cluster only, and lists objects labelled for the cluster that
  `hydra.yaml` no longer produces, each with what `apply` would do with it: prune (`-`), keep (`?`)
  or refuse (`!`). `create` never deletes them; `apply` prunes what is safe:

  | No longer in hydra.yaml | `apply` |
  |---|---|
  | hydra's `HelmChartProxy` for a removed addon (`<cluster>-<addon>`; deleting it uninstalls the addon) | deletes it if the proxy is labelled `hydra.io/protected: "false"` (an unlabelled proxy, from an older hydra, is judged by the catalogue, and an addon it does not know counts as protected); a protected addon only with `--allow-remove=<addon>`, otherwise apply refuses before writing anything |
  | hydra's proxy for an addon renamed in hydra.yaml that keeps its release (`releaseName` and `namespace`) | refuses, even with `--allow-remove`: deleting it uninstalls the release the renamed addon uses |
  | Any other proxy labelled for the cluster (a duplicate, one made by hand) | refuses unless named as `--allow-remove=proxy/<name>`: a duplicate shares the release of an addon hydra.yaml still lists, so deleting it uninstalls that release |
  | A superseded machine or bootstrap template | deletes it once no machine, MachineSet or control plane uses it (a later apply removes one still in use) |
  | A node pool (`MachineDeployment`) | keeps it unless named with `--prune-pools=<pool>`, because deleting it deletes its machines and VMs; a value that names more than one removed pool (a pool name can equal another pool's MachineDeployment name) refuses, and `plan` prints a value that names each alone |
  | The CNI's `HelmChartProxy` (`<cluster>-cilium`), or any proxy labelled for the CNI or installing its release | refuses, even with `--allow-remove`: removing it uninstalls Cilium from the running cluster |
  | The control plane, `HydraCluster`, health check, the old CNI ClusterResourceSet and ConfigMap | never |

  `plan` takes `--prune-pools` and `--allow-remove` too, to show exactly what `apply` with them would
  do. Like `create`, `apply` refuses a Kubernetes version change (use `upgrade`). An object that
  changes while apply runs is left, and apply exits non-zero; run it again. Do not run two applies
  for one cluster at once, nor roll a pool back by hand while one runs: hydra keeps no lock
  (ADR-001), and a template that becomes used again between apply's check and its delete could be
  removed.
- **Replacing a control-plane machine keeps the API up (PET-88).** The control-plane template asks
  the provider (v0.2.0 or later) to run `/usr/local/sbin/hydra-pre-drain` in the guest before
  Cluster API drains the machine. If that node holds the control-plane VIP, the script stops
  kube-vip there, waits until another control-plane node holds kube-vip's lease, then drops the
  VIP from the node. That happens before the node's etcd member is removed, so the API stays
  served throughout.
- **Existing clusters roll once.** A cluster created with an earlier hydra rolls its control plane
  once on its next `create`, because the control-plane template changed. That migration roll is
  not protected: the machines it deletes came from the old template and have no hook. Every roll
  after it is.
- **Upgrade the provider first.** Against an older provider, `create` refuses with the field the
  provider does not know, and changes nothing of that object.
- `delete` shows which management cluster it will act on before asking, refuses to delete a
  cluster from itself (a self-hosted management cluster), and then removes everything labelled
  for the cluster once Cluster API has torn down its machines. The credentials Secret is kept.

## Deploy from CI: `hydra ci`

A CI pipeline can plan `hydra.yaml` changes on pull requests and apply them on merge. It runs
`hydra cluster plan` and `hydra cluster apply` as a ServiceAccount on the management cluster.
`hydra ci` sets that identity up from the clusters' own `hydra.yaml` files, so nothing about them is
copied by hand.

```bash
hydra ci render --management clusters/mgmt/hydra.yaml \
  -f clusters/mgmt/hydra.yaml -f clusters/wl0/hydra.yaml -o ci/access.yaml
```

`render` prints:

- the ServiceAccount and its token;
- the RBAC that `plan` and `apply` need in the clusters' namespaces;
- the admission policy `hydra-ci-guard`;
- the machine policy that fences each Cluster Autoscaler (see *Cluster Autoscaler* above).

Each piece is derived from the files:

- **Secrets:** CI may read, by name only, each cluster's `<name>-kubeconfig`, and its
  `spec.hypervisor.credentialsSecretName` when it names a hypervisor. It never gets the
  management cluster's.
- **Plan-only management cluster:** the policy lets CI plan the `--management` cluster (dry runs)
  but refuses every real write to it.
- **Its address:** the policy refuses any cluster that takes the management cluster's
  `controlPlaneEndpoint`.
- **Addon proxies:** CI may create, change or delete only a proxy that selects its own cluster.
- **Cluster Autoscalers:** for each cluster with an autoscaled pool and `autoscaler: hydra`, CI may
  create, change or delete only `<name>-cluster-autoscaler`'s Deployment, ServiceAccount, Role and
  RoleBinding, and the policy pins their shape: a pinned image with exactly hydra's arguments, the
  cluster's own kubeconfig Secret as the only volume at hydra's read-only mount, no environment,
  hydra's resources, no host access, and a Role that reads
  Cluster API objects and scales only that cluster's autoscaled pools, by name. CI may list those
  four kinds in every namespace it deploys to, so `plan` and prune can find an autoscaler
  hydra.yaml no longer renders. CI may delete an autoscaler while the access it runs with still
  lists the cluster: a PR that switches a cluster to `external` (or drops its last autoscaled
  pool) prunes it on merge, if the access file is re-rendered and applied after that. Once it no
  longer lists the cluster, removing a leftover autoscaler takes an administrator's `apply`.

It contacts nothing, and the same files give the same output. A repository can commit the file and
check it against a fresh render. `render` refuses:

- a cluster named `<management>-*`, which the policy would never let CI apply;
- a duplicate cluster name;
- a cluster on the management cluster's address;
- a `-f` file for the management cluster that differs from the `--management` file;
- a cluster in the management cluster's namespace while the management cluster is left out of
  `-f`, since that would grant write rights beside it without planning it;
- a management cluster with no endpoint;
- a cluster that runs hydra's autoscaler while another cluster in its namespace has a name
  starting `<name>-`, or a name its own starts with plus `-`: their MachineDeployment names could
  collide (`edge` with pool `gpu-w` and `edge-gpu` with pool `w`), whichever is autoscaled.

```bash
hydra ci init --management clusters/mgmt/hydra.yaml \
  -f clusters/mgmt/hydra.yaml -f clusters/wl0/hydra.yaml \
  --management-kubeconfig ./mgmt.kubeconfig \
  --repo my-org/my-gitops --env deploy --secret MGMT_KUBECONFIG
```

`init` does the setup. It stops at the first failure, and every step is safe to repeat:

1. Renders the same manifest.
2. Checks that the GitHub environment exists and has a branch policy (`gh api`). It refuses
   before changing anything when:
   - the environment is missing;
   - any branch's workflow could read the secret (`--allow-any-branch` overrides this);
   - the management cluster's file is not among `-f`;
   - the management kubeconfig does not reach the `--management` cluster itself.
3. Lists the objects and asks before applying them (`--yes` skips the prompt).
4. Server-side applies them one by one, exactly as listed: the policy, then each Namespace, then
   the identity. `--force-conflicts` takes over a copy first applied with `kubectl`.
5. Waits for the token, then proves with it that the API server enforces `hydra-ci-guard`. A new
   policy takes a moment to load, and on kind one real write passed in that moment. The probe
   creates, as the CI identity, a copy of the management cluster's live Cluster. The policy denies
   it, or storage answers AlreadyExists, so nothing is written either way.
6. Stores the identity's kubeconfig with `gh secret set`. The kubeconfig
   goes on `gh`'s stdin, so the token is never printed, written to disk, or passed as an argument.
   Its server is `https://<management endpoint>:6443` unless `--server` says how CI reaches the API.
7. Prints a checklist of what it cannot do:
   - the network path from the runner to the management API, which belongs to whoever runs that
     path;
   - the environment's branch policy, flagged loudly when there is none;
   - a proving pull request.

Re-running `init` with an unchanged policy changes nothing. When it changes the policy, the old
version denies the probe as well, so the probe proves that a guard is enforced, not that the new
rules are yet. The token already in GitHub is live while the new rules load, so change the policy
when no deploy is running.
`--bastion` works here too. The token is long-lived: deleting `hydra-ci-access/hydra-ci-token`
revokes it, and running `init` again issues and stores a new one.

`init` warns about a `hydra-ci` Role left in a namespace that none of the given clusters uses (for
example after a cluster was dropped). It only warns: server-side apply never removes objects, and
deleting them is the person's call.

### No stored credential: trust the CI system's OIDC tokens

The ServiceAccount token above is long-lived: whoever reads the GitHub secret holds it until it is
revoked. Instead, the management cluster's API server can trust the token GitHub Actions mints
for each job. Then nothing is stored at all (PET-106).

```yaml
spec:
  controlPlane:
    authentication:
      jwt:
        - issuer: https://token.actions.githubusercontent.com
          usernamePrefix: "github:"            # required; never system:
          requiredClaims:                      # equality; these restrict which tokens authenticate
            repository_id: "123456789"         # numeric ids: names can be re-registered
            repository_owner_id: "987654321"
            job_workflow_ref: my-org/my-gitops/.github/workflows/deploy.yaml@refs/heads/main
            workflow_ref: my-org/my-gitops/.github/workflows/deploy.yaml@refs/heads/main
          # audiences defaults to [hydra:<cluster>]; every audience must name the cluster
```

This renders as the API server's structured authentication configuration: a file on the control
plane, passed with `--authentication-config` (Kubernetes v1.34 or later).

- **Usernames:** a token's user is `usernamePrefix` + its `sub`. No groups, uid or extra are taken
  from a token. GitHub's `sub` names the repository as `repo:owner/repo:…`, or, where the owner
  opted into immutable subject claims, as `repo:owner@<owner id>/repo@<repo id>:…`. Read the real
  value before binding: `kubectl auth whoami` from the workflow, or a dump of the token's claims.
- **Restricting tokens:** GitHub mints tokens for any repository that asks, with any audience.
  `requiredClaims` are what limit which tokens authenticate, so every authenticator needs some.
  For GitHub's issuer, hydra requires:
  - `repository_id` and `repository_owner_id`, as numeric ids;
  - `job_workflow_ref` and `workflow_ref`, each `<owner>/<repo>/.github/workflows/<file>@refs/<ref>`.
    `workflow_ref` names the workflow that started the run, which pins the caller of a reusable
    workflow. A cluster-specific
  audience (one that names the cluster as a whole word) stops a token meant for something else
  being replayed.
- **Refused issuer:** Kubernetes' own ServiceAccount issuer, which the API server rejects.
- **Every change rolls the control plane.** The API server reloads the file, but under Cluster API
  any change is a spec change. On a self-hosted management cluster that means an etcd backup and a
  hand apply.
- **The control plane needs HTTPS egress to the issuer** for its signing keys. If it can't reach
  them, token users are refused and certificates still work.

Then bind the user and write CI's kubeconfig:

```bash
hydra ci render --management mgmt.yaml -f ... --user github:repo:my-org/my-gitops:environment:deploy \
  [--no-service-account] -o ci/access.yaml
hydra ci init ... --user github:repo:my-org/my-gitops:environment:deploy \
  [--no-service-account] --kubeconfig-out ci/mgmt.kubeconfig
```

- **What `--user` checks:** that the user starts with one of the management cluster's
  `usernamePrefix`es, so only that issuer's tokens can yield it.
- **Migrating:** without `--no-service-account`, render binds both the ServiceAccount and the user.
  Drop the ServiceAccount once CI runs as the user, then delete its token Secret to revoke it.
- **What `init` writes for a user:** a kubeconfig with the server and CA, and `hydra ci token` as
  its credential plugin. It holds no credential, so commit it.
- **`init` and GitHub environments:** `init` writes kubeconfigs for GitHub Actions' tokens only, for
  one issuer's users per run. Every `--user` must be the subject of a job in `--env`, ending in
  `:environment:<env>`. Otherwise the environment's branch policy, which `init` checks, wouldn't
  restrict who gets the token. For several issuers, render once with every `--user` and apply it.
- **What `init`'s check proves, and when it binds:** a matching job's token is the credential, and
  it exists already, so `init` binds the user's rights only once the guard is proven.
  - It applies the namespaces, then the bindings shrunk to the subjects that are already bound and
    still rendered, so an identity being dropped loses its rights before the policy stops matching
    it. Then it applies everything else.
  - It impersonates the user with `system:masters`; the policy, matching on the username, still
    applies and must deny.
  - Only then does it apply the bindings, and probe again as a token arrives, with
    `system:authenticated` only.

  That proves RBAC and the policy, not the token path; the first CI run proves that.
- **The leftover ServiceAccount:** with `--no-service-account`, `init` warns when the old
  ServiceAccount still exists. Its token still authenticates until you delete it.

`hydra ci token --audience hydra:<cluster>` runs inside the job, which needs
`permissions: id-token: write`. It asks GitHub for the job's token and prints it as an
`ExecCredential` that expires a minute before the token does, so client-go fetches a fresh one
during long waits.

`make e2e-oidc` proves all of this on kind in GitHub Actions:
- the API server runs with the configuration hydra renders;
- the job's own token authenticates through `hydra ci token`;
- the user gets exactly the rights render binds;
- a token for another audience is refused.

What the policy holds every Cluster API object CI writes to (PET-107). It checks each object before
and after the write:

- **Only clusters given with `-f`.** The object carries `hydra.io/cluster` naming a cluster rendered
  with `-f` in that namespace, never the management cluster, and is named that cluster or
  `<cluster>-*`; a Cluster and its HydraCluster exactly `<cluster>`, its control plane
  `<cluster>-cp`. Unlabelled objects (pre-hydra leftovers) and clusters render was not given are
  refused. Adding a cluster to a namespace CI is already granted therefore needs
  a re-render and `hydra ci init`.
- **References stay in the cluster.** A Cluster points at exactly `<cluster>` and `<cluster>-cp`; a
  control plane's machine template and a pool's bootstrap config and machine template name only
  that cluster's objects, never the management cluster's. Owner references (Cluster API finds a
  control plane's cluster by them) name only the object's own cluster, and a pool's or health
  check's `clusterName` and `cluster.x-k8s.io/cluster-name` label are its own.
- **No Secret but the rendered one.** Fields hydra never renders that have a controller read a
  Secret are refused: a pool's `dataSecretName`, kubeadm `files[].contentFrom` and
  `users[].passwdFrom`, external remediation, a ClusterClass `topology`, and an addon's registry
  `credentials` or `tlsConfig.caSecret`. A HydraCluster names exactly the credentials Secret its
  `hydra.yaml` gives.
- **Only the versions hydra writes**, since the fields above sit at other paths in other versions.
- **The control-plane address is the one `hydra.yaml` gives.** On a managed network, where the
  provider chooses it, CI may not set one; an address already there is left alone, which also
  admits Cluster API's copy on the Cluster; a HydraCluster whose `hydra.yaml` gives an address
  must carry it, so the provider never chooses another. A managed network may not hold the
  management cluster's address, since the provider chooses the endpoint from it. When the
  management cluster's endpoint is a DNS name, give its IP addresses with
  `--management-address` (render refuses a managed-network cluster without them, and `init`
  checks they cover what the name resolves to). `init` also resolves workload endpoints that are
  DNS names, and refuses one that resolves to the management cluster's address.
- **Namespaces are applied, not changed.** CI may not change a Namespace's labels, annotations,
  finalizers, owners or spec, so it cannot relax pod security admission there.

What it still does not cover:

- **Clusters CI deploys are CI's.** Two listed clusters whose names prefix each other (`edge`,
  `edge-gpu`) can reach each other's objects. Both are CI-administered, by design.
- **DNS is trusted after `init`.** The policy compares endpoints as written; repointing a name
  later is the DNS operator's to guard.
- **An address already set is trusted**, whoever set it before the policy.
- **Objects under a cluster's name are that cluster's.** An admission policy cannot read the
  object a reference names, so a pool may point at any template named `<cluster>-*` in its
  namespace, not only one CI wrote. Keep templates you write by hand, especially ones that read a
  Secret (`files[].contentFrom`, `users[].passwdFrom`), out of the namespaces of clusters CI
  deploys, or under names no cluster there starts.
- **Machines are CI's to shape.** A machine template's networks and image URL are its own: CI can
  put a node it roots on any bridge the hypervisor offers, the management cluster's network
  included, or have the image fetched from an address it chooses.

`render` grants the management cluster's namespace only when that cluster is among `-f`, which
`init` requires, since plan needs it. A repository that does not plan the management cluster can
give it a namespace of its own and leave it out of `-f`. CI then holds no rights in that namespace.

## Upgrade Kubernetes

```bash
hydra cluster upgrade -f hydra.yaml --to v1.36.6 --dry-run   # the next stage and what it changes
hydra cluster upgrade -f hydra.yaml --to v1.36.6             # control plane, then each pool
```

Changing `kubernetesVersion` and rerunning `create` would roll the control plane and every pool at
once, so a worker could briefly run a kubelet newer than the API server. `create` refuses that
change on a running cluster, and `plan` flags it. `upgrade` does it in order instead:

- **Control plane first.** It sets the version on the KubeadmControlPlane only, and waits until
  every control-plane machine runs it and the cluster is Available.
- **Then each pool**, in `hydra.yaml`'s order: the pool's new KubeadmConfigTemplate and its
  MachineDeployment. Machines being drained are shown, including pods a PodDisruptionBudget
  holds; drains are waited on, never forced.
- **Resumable.** Each run reads the live versions and continues from there. An interrupted
  upgrade is finished by running the same command again; a rollout already under way is waited
  on, never re-applied.
- **It refuses** a downgrade, a jump of more than one minor version, a cluster that is not settled,
  `hydra.yaml` edits beyond the version (apply them with `create` first), a version whose
  kubelet, kubeadm and kubectl pkgs.k8s.io does not carry, and, when a pool is autoscaled, a minor
  with no Cluster Autoscaler release (hydra's pin with `autoscaler: hydra`, registry.k8s.io with
  `external`). Each refusal says what to do. `--skip-remote-checks` skips the two internet checks.
- Clusters with `bootstrap: prebaked` images are not supported yet: the image carries one version.

`hydra.yaml` may say the running version or the target while the upgrade runs. Afterwards, set
`kubernetesVersion` to the target; then `plan` shows no changes. A control plane cannot go back a
minor version: the way back is restoring etcd from a backup taken before the upgrade.

## Make a cluster manage itself

```bash
hydra cluster create -f hydra.yaml --self-hosted   # bootstrap kind, create, pivot, delete kind
hydra cluster pivot  -f hydra.yaml                 # or pivot an existing cluster on its own
```

`pivot` moves the cluster's Cluster API objects onto the cluster itself with `clusterctl move`.
The VMs are untouched; the cluster's own Hydra provider takes them over. `clusterctl move`
does not carry the Cluster Autoscaler, so `pivot` applies it on the cluster itself and then
removes the source's.

- Before moving it checks that the cluster is Available with no rollout, has its namespace to
  itself (no other Cluster, and nothing else `clusterctl move` could carry), is not paused, every machine has recorded its identity, the credentials Secret and
  Hydra CRDs carry the labels `clusterctl move` needs, and a dry run passes.
- It proves the target is the cluster itself by its certificate authority before moving. Run
  against a cluster that already manages itself, it says so and moves nothing.
- Commands it prints use real kubeconfig files: the cluster's is written to `./<name>.kubeconfig`
  when it came only from the Secret, and the bootstrap cluster's comes from
  `hydra bootstrap kubeconfig`.
- After moving it waits for the cluster to verify on itself. If that fails, the cluster stays on
  the target and the error says how to inspect it and how to undo the move by hand. pivot never
  moves a cluster back on its own: a VM may already have been taken over, and moving that machine
  back would strand it.
- Rerunning is safe: it finds where the objects are. A cluster already on the target is only
  verified. A paused cluster is reported with the commands to run; pivot never unpauses one on its
  own. A copy on both sides (a move interrupted part way) is reported too, and `--finish-split`
  finishes it from the takeover evidence, never from which command is running (on the source
  every machine holds its VM, on the copy clusterctl was building none does). Interrupted while
  creating (the source intact), it unpauses the source and moves again. Interrupted while deleting
  (the target complete, the source depleted), it never resumes the source, whose controllers would
  recreate the machines already deleted: it removes the source's leftovers as clusterctl does,
  finalizers stripped so nothing is torn down, and resumes the complete copy. It refuses when the
  evidence is unclear, or says the split came from a move the other way.
- `create --self-hosted` never builds a second copy: if the cluster's kubeconfig reaches it
  already managing itself, there is nothing to do; if it reaches a cluster that is running but not
  yet self-hosted, or the endpoint already answers, it refuses. When hydra cannot check (Hydra
  chooses the endpoint, or this machine cannot reach it) and nothing local shows whether the cluster
  exists, pass `--fresh`.
- After a pivot, pass the cluster's kubeconfig as `--management-kubeconfig` to every command.

### Tear a self-hosted cluster down

```bash
hydra cluster delete -f hydra.yaml --self-hosted [--cluster-kubeconfig ./<name>.kubeconfig]
```

A cluster cannot delete itself (its controllers run on the machines being deleted), so this moves it
into its bootstrap kind cluster and deletes it from there:

- It proves the kubeconfig is the cluster itself, and that the cluster is hydra's to delete
  (`--adopt` for one hydra did not make), before anything moves.
- It brings kind up without hypervisor credentials (they come back with the move), and refuses a
  kind whose copy of the namespace already holds something.
- It pauses the cluster's MachineHealthChecks, moves it, and waits until kind's provider has taken
  every VM over: deleting a machine before that would wedge it.
- It deletes the cluster from kind, then removes `./<name>.kubeconfig` (only if it is this
  cluster's) and kind.
- It leaves a record in kind before moving, so an interrupted teardown is finished by running the
  same command again; when the cluster cannot be reached and no record shows a teardown, it
  refuses rather than guess.
- It does not require the cluster to be healthy, but its API must answer: nothing can be moved from
  a dead control plane.

## Pinned components

`hydra version` prints them: Kubernetes `v1.35.3` (default), Cilium `1.19.1`, kube-vip `v0.8.9`,
Cluster Autoscaler `v1.35.2` (for Kubernetes 1.35);
and for `bootstrap`, kind node `v1.35.8`, cert-manager `v1.21.1`, Cluster API `v1.14.0`, the Hydra
provider `v0.2.0` and Cluster API Add-on Provider Helm `v0.6.6`. Addon chart versions are in the
catalogue (`internal/addons`).
They change only in a hydra release.

## Contributing

See [`AGENTS.md`](AGENTS.md) for layout and conventions. `make test lint verify` must pass.
`make e2e` (needs Docker) bootstraps a kind management cluster, server-side dry-runs every example
against it, and runs `hydra cluster apply` through creating, refusing and pruning; CI runs it on
every PR that touches code.
Licensed under [Apache 2.0](LICENSE).
