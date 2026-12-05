#!/bin/sh
# End-to-end test of the Cluster Autoscaler hydra runs on the management
# cluster (spec.autoscaler: hydra, PET-110), with no lab:
#
#   1. a kind management cluster gets Cluster API, the Docker provider (CAPD)
#      and Cluster API Add-on Provider Helm at hydra's pinned versions, the
#      autoscaler Machine policy (`hydra cluster render --machine-policy`) and
#      the CI deploy's access (`hydra ci render`); apply's own policy check
#      passes it as the API server returns it, and refuses a binding that only
#      warns or is narrowed to nothing;
#   2. CAPD builds a workload cluster with two pools named as hydra names
#      them, <cluster>-md-0 and <cluster>-pin, and hydra's Cilium proxy makes
#      its nodes Ready;
#   3. as the CI identity, the autoscaler objects hydra renders are applied,
#      and every object of those kinds that is not exactly that is refused;
#   4. hydra's autoscaler waits on the workload cluster's leader Lease while
#      another holds it, and takes over once that one is gone;
#   5. pin turns scaleDown: false (its annotations only) while the autoscaler
#      runs; pending pods scale md-0 up, and once they are gone the
#      autoscaler scales it down again, while pin keeps its idle extra node
#      without the Machine label;
#   6. the label then reaches pin's running Machines in place, no rollout;
#   7. as the autoscaler's identity, the Machine policy admits the delete mark
#      on md-0 and refuses it on pin and the control plane, and any other
#      change;
#   8. both clusters are deleted, whatever happened.
#
# CAPD stands in for the Hydra provider: the autoscaler only reads Cluster
# API objects and the cluster's kubeconfig Secret. The pools are plain
# MachineDeployments beside a ClusterClass control plane, because the
# autoscaler owns their replica count and hydra's Role pins their names.
#
# Needs Docker, kubectl, jq and Go. On Linux, CAPD needs raised inotify
# limits (fs.inotify.max_user_watches=1048576, max_user_instances=8192); CI
# raises them. clusterctl is downloaded at the pinned version unless
# CLUSTERCTL names one. Run from the repo root: ./hack/e2e/autoscaler.sh
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/hydra-autoscaler-e2e.XXXXXX")
hydra="$work/hydra"

CAPI_VERSION=v1.14.0  # bootstrap.CAPIVersion
CAAPH_VERSION=v0.6.6  # bootstrap.CAAPHVersion
K8S_VERSION=v1.35.8   # the pinned kind node's Kubernetes
NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0

suffix=$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
mgmt="hydra-ca-$suffix"
wl="w$suffix"
ca="$wl-cluster-autoscaler"
ci_user=system:serviceaccount:hydra-ci-access:hydra-ci
ca_user="system:serviceaccount:default:$ca"
kind() { (cd "$root" && go run sigs.k8s.io/kind "$@"); }

created=0
cleanup() {
  if [ "$created" = 1 ]; then
    kubectl --kubeconfig "$work/mgmt.kubeconfig" delete deployment -n default "$ca" old-autoscaler --ignore-not-found --wait=false >/dev/null 2>&1 || true
    kubectl --kubeconfig "$work/mgmt.kubeconfig" delete cluster "$wl" --wait --timeout=3m >/dev/null 2>&1 || true
    leftover=$(docker ps -aq --filter "label=io.x-k8s.kind.cluster=$wl" 2>/dev/null || true)
    if [ -n "$leftover" ]; then
      # shellcheck disable=SC2086 # one container ID per word
      docker rm -f $leftover >/dev/null 2>&1 || true
    fi
    kind delete cluster --name "$mgmt" >/dev/null 2>&1 || true
  fi
  rm -r -- "${work:?}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fail() {
  echo "FAIL: $*" >&2
  diagnose >&2 || true
  exit 1
}

diagnose() {
  echo "--- diagnostics"
  kubectl get machinedeployments,machinesets,machines -n default -o wide || true
  kubectl -n default get pods -o wide || true
  for d in "$ca" old-autoscaler; do
    kubectl -n default logs "deployment/$d" --tail=120 2>/dev/null | grep -v "^I.*klogx\|Unchanged" | tail -60 || true
  done
  [ -s "$work/wl.kubeconfig" ] || return 0
  wlk get nodes -o wide || true
  wlk get pods -A -o wide || true
  wlk -n kube-system get lease cluster-autoscaler -o yaml || true
}

echo "--- building hydra"
(cd "$root" && go build -o "$hydra" ./cmd/hydra)

if [ -n "${CLUSTERCTL:-}" ]; then
  clusterctl=$CLUSTERCTL
else
  echo "--- downloading clusterctl $CAPI_VERSION"
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  arch=$(uname -m)
  case $arch in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; esac
  clusterctl="$work/clusterctl"
  curl -fsSL -o "$clusterctl" "https://github.com/kubernetes-sigs/cluster-api/releases/download/$CAPI_VERSION/clusterctl-$os-$arch"
  chmod +x "$clusterctl"
fi

echo "--- kind management cluster $mgmt, with the Docker socket for CAPD"
cat >"$work/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      - hostPath: /var/run/docker.sock
        containerPath: /var/run/docker.sock
EOF
created=1
kind create cluster --name "$mgmt" --image "$NODE_IMAGE" --config "$work/kind.yaml" --kubeconfig "$work/mgmt.kubeconfig" --wait 2m
export KUBECONFIG="$work/mgmt.kubeconfig"

echo "--- clusterctl init: Cluster API $CAPI_VERSION, CAPD, CAAPH $CAAPH_VERSION"
CLUSTER_TOPOLOGY=true "$clusterctl" init --wait-providers \
  --core "cluster-api:$CAPI_VERSION" --bootstrap "kubeadm:$CAPI_VERSION" --control-plane "kubeadm:$CAPI_VERSION" \
  --infrastructure "docker:$CAPI_VERSION" --addon "helm:$CAAPH_VERSION"

echo "--- CAPD workload cluster $wl: a ClusterClass control plane, no topology workers"
CLUSTER_TOPOLOGY=true "$clusterctl" generate cluster "$wl" --flavor development --infrastructure "docker:$CAPI_VERSION" \
  --kubernetes-version "$K8S_VERSION" --control-plane-machine-count 1 --worker-machine-count 0 >"$work/wl.yaml"
# Drop the topology's worker list: the pools below are hydra-shaped.
awk '/^    workers:/ {skip = 1; next} skip && /^(---|[a-z]|  [a-z]|    [a-z])/ {skip = 0} !skip' "$work/wl.yaml" >"$work/wl-cp.yaml"
grep -q '^    workers:' "$work/wl-cp.yaml" && fail "the topology still has workers"
kubectl apply -f "$work/wl-cp.yaml" >/dev/null
pods=$(kubectl get cluster "$wl" -o 'jsonpath={.spec.clusterNetwork.pods.cidrBlocks[0]}')
[ -n "$pods" ] || fail "the workload cluster has no pod CIDR"

# The hydra.yaml whose autoscaler and CNI this test applies: the same name,
# namespace, pod CIDR and pool names as the CAPD cluster. Its machine
# settings are never applied.
cat >"$work/hydra.yaml" <<EOF
apiVersion: hydra.io/v1alpha1
kind: ClusterConfig
metadata:
  name: $wl
  namespace: default
spec:
  hypervisor:
    address: hypervisor.e2e.invalid:16514
  storagePool: pool
  image:
    name: img.qcow2
  network:
    controlPlaneEndpoint: 10.123.0.10
    bridges: [br0]
    podCIDR: $pods
  controlPlane:
    replicas: 1
  nodePools:
    - name: md-0
      vcpus: 2
      memory: 4Gi
      diskSize: 20Gi
      autoscaling: {min: 1, max: 3}
    - name: pin
      vcpus: 2
      memory: 4Gi
      diskSize: 20Gi
      autoscaling: {min: 1, max: 2, scaleDown: false}
EOF
cat >"$work/mgmt-hydra.yaml" <<EOF
apiVersion: hydra.io/v1alpha1
kind: ClusterConfig
metadata:
  name: mgmt-e2e
  namespace: mgmt
spec:
  storagePool: pool
  image:
    name: img.qcow2
  network:
    controlPlaneEndpoint: 10.123.0.5
    bridges: [br0]
EOF
"$hydra" cluster render -f "$work/hydra.yaml" >"$work/render.yaml" 2>/dev/null
# docs NAME_PATTERN: the rendered documents whose text matches.
docs() {
  awk -v pat="$1" 'function flush() { if (doc ~ pat) printf "---\n%s", doc; doc = "" }
    /^---$/ {flush(); next} {doc = doc $0 "\n"} END {flush()}' "$work/render.yaml"
}
docs "\n  name: \"$ca\"\n" >"$work/autoscaler.yaml"
[ "$(grep -c '^kind: ' "$work/autoscaler.yaml")" = 4 ] || fail "render emitted no ServiceAccount, Role, RoleBinding and Deployment for $ca: $(grep '^kind: ' "$work/autoscaler.yaml")"
docs '# The CNI: Cilium' >"$work/cni.yaml"
grep -q '^kind: HelmChartProxy$' "$work/cni.yaml" || fail "render emitted no CNI HelmChartProxy"
# md-0's annotations as hydra renders them.
docs "\n  name: \"$wl-md-0\"\n" | grep -q 'cluster-api-autoscaler-node-group-max-size: "3"' || fail "render did not bound md-0"
docs "\n  name: \"$wl-pin\"\n" >"$work/pin-render.yaml"
grep -q 'autoscaling-options-scaledownutilizationthreshold: "0"' "$work/pin-render.yaml" || fail "render did not exempt pin from scale-down"
grep -q 'hydra.io/scale-down: "false"' "$work/pin-render.yaml" || fail "render did not label pin's Machines"
grep -q 'autoscaling-options-scaledownunneededtime: "87600h"' "$work/pin-render.yaml" || fail "render did not hold pin's nodes with the unneeded time"

echo "--- the pools, named as hydra names them"
# pool NAME: a MachineDeployment with no replicas (Cluster API starts it at
# the min-size annotation, as hydra renders it) and its templates.
pool() {
  cat <<EOF
---
apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
kind: DevMachineTemplate
metadata: {name: $wl-$1, namespace: default}
spec:
  template:
    spec:
      backend:
        docker:
          customImage: kindest/node:$K8S_VERSION
          extraMounts:
            - containerPath: /var/run/docker.sock
              hostPath: /var/run/docker.sock
---
apiVersion: bootstrap.cluster.x-k8s.io/v1beta2
kind: KubeadmConfigTemplate
metadata: {name: $wl-$1, namespace: default}
spec:
  template:
    spec:
      joinConfiguration:
        nodeRegistration:
          kubeletExtraArgs:
            - name: eviction-hard
              value: 'nodefs.available<0%,nodefs.inodesFree<0%,imagefs.available<0%'
---
apiVersion: cluster.x-k8s.io/v1beta2
kind: MachineDeployment
metadata:
  name: $wl-$1
  namespace: default
  annotations:
    cluster.x-k8s.io/cluster-api-autoscaler-node-group-min-size: "$2"
    cluster.x-k8s.io/cluster-api-autoscaler-node-group-max-size: "$3"
spec:
  clusterName: $wl
  selector:
    matchLabels:
      cluster.x-k8s.io/deployment-name: $wl-$1
  template:
    metadata:
      labels:
        cluster.x-k8s.io/cluster-name: $wl
        cluster.x-k8s.io/deployment-name: $wl-$1
        # Synced onto the Node, for the test's pods to pick a pool.
        node.cluster.x-k8s.io/pool: $1
    spec:
      clusterName: $wl
      version: $K8S_VERSION
      bootstrap:
        configRef: {apiGroup: bootstrap.cluster.x-k8s.io, kind: KubeadmConfigTemplate, name: $wl-$1}
      infrastructureRef: {apiGroup: infrastructure.cluster.x-k8s.io, kind: DevMachineTemplate, name: $wl-$1}
EOF
}
{ pool md-0 1 3; pool pin 1 2; } >"$work/pools.yaml"
kubectl apply -f "$work/pools.yaml" >/dev/null

wl_kubeconfig() {
  "$clusterctl" get kubeconfig "$wl" >"$work/wl.raw" 2>/dev/null || return 1
  port=$(docker port "$wl-lb" 6443/tcp 2>/dev/null | head -1 | sed 's/.*://')
  [ -n "$port" ] || return 1
  sed "s|^\( *server: \).*|\1https://127.0.0.1:$port|" "$work/wl.raw" >"$work/wl.kubeconfig"
}
wlk() { kubectl --kubeconfig "$work/wl.kubeconfig" --request-timeout=20s "$@"; }
nodes_in() { wlk get nodes -l "node.cluster.x-k8s.io/pool=$1" --no-headers 2>/dev/null | wc -l | tr -d ' '; }
md_replicas() { kubectl get machinedeployment "$wl-$1" -o 'jsonpath={.spec.replicas}'; }
machines_in() { kubectl get machines -l "cluster.x-k8s.io/deployment-name=$wl-$1" --no-headers 2>/dev/null | wc -l | tr -d ' '; }

i=0
until wl_kubeconfig && [ "$(wlk get nodes --no-headers 2>/dev/null | wc -l | tr -d ' ')" = 3 ]; do
  i=$((i + 1))
  [ "$i" -lt 90 ] || fail "three nodes did not register within 15m"
  sleep 10
done

echo "--- hydra's Cilium makes the nodes Ready"
kubectl label cluster "$wl" "hydra.io/cluster=$wl" "cni.hydra.io/cilium=$wl" --overwrite >/dev/null
kubectl apply --server-side --field-manager=hydra-e2e -f "$work/cni.yaml" >/dev/null
kubectl --kubeconfig "$work/wl.kubeconfig" wait nodes --all --for=condition=Ready --timeout=10m || fail "the nodes did not go Ready"
wlk get nodes -L node.cluster.x-k8s.io/pool

echo "--- pin runs two nodes, the second idle"
kubectl scale machinedeployment "$wl-pin" --replicas=2 >/dev/null
i=0
until [ "$(nodes_in pin)" = 2 ] && kubectl --kubeconfig "$work/wl.kubeconfig" wait nodes -l node.cluster.x-k8s.io/pool=pin --for=condition=Ready --timeout=10s >/dev/null 2>&1; do
  i=$((i + 1))
  [ "$i" -lt 60 ] || fail "pin did not reach two Ready nodes"
  sleep 10
done
ms_before=$(kubectl get machinesets -l "cluster.x-k8s.io/deployment-name=$wl-pin" -o name | sort)

echo "--- the Machine policy and the CI deploy's access"
"$hydra" cluster render --machine-policy | kubectl apply -f - >/dev/null
"$hydra" ci render --management "$work/mgmt-hydra.yaml" -f "$work/hydra.yaml" >"$work/access.yaml"
kubectl apply -f "$work/access.yaml" >/dev/null
# The API server takes a moment to enforce a new policy.
sleep 10
# apply's own check, against this API server and its defaults: the policy
# as rendered passes; a binding that only warns, or narrowed to nothing,
# does not.
policycheck() { (cd "$root" && go run ./hack/e2e/policycheck "$KUBECONFIG" "$work/hydra.yaml"); }
policycheck >"$work/out" 2>&1 || fail "apply's machine policy check refused the policy as rendered: $(cat "$work/out")"
policy=$("$hydra" cluster render --machine-policy | awk '/^  name:/ {print $2; exit}')
kubectl patch validatingadmissionpolicybinding "$policy" --type merge -p '{"spec":{"validationActions":["Warn"]}}' >/dev/null
policycheck >"$work/out" 2>&1 && fail "apply's check passed a binding that only warns"
kubectl patch validatingadmissionpolicybinding "$policy" --type merge -p '{"spec":{"validationActions":["Deny"],"matchResources":{"objectSelector":{"matchLabels":{"nothing":"matches"}}}}}' >/dev/null
policycheck >"$work/out" 2>&1 && fail "apply's check passed a binding narrowed to nothing"
"$hydra" cluster render --machine-policy | kubectl replace -f - >/dev/null
policycheck >"$work/out" 2>&1 || fail "apply's check refused the restored policy: $(cat "$work/out")"
echo "    apply's policy check: passes as rendered; refuses Warn and a narrowed binding"
sleep 10

# as_ci ARGS: kubectl as the CI identity.
as_ci() { kubectl --as="$ci_user" "$@"; }
# refused WHAT FILE [create]: CI's server-side apply of FILE (or create, for
# a name RBAC does not pin) is refused by the guard.
refused() {
  if [ "${3:-}" = create ]; then
    as_ci create -f "$2" >"$work/out" 2>&1 && fail "CI created $1"
  elif as_ci apply --server-side --field-manager=hydra-e2e -f "$2" >"$work/out" 2>&1; then
    fail "CI applied $1"
  fi
  grep -q "hydra-ci-guard" "$work/out" || fail "CI's apply of $1 failed, but not by the guard: $(cat "$work/out")"
  echo "    refused: $1"
}

echo "--- as CI: the autoscaler's ServiceAccount, Role and RoleBinding"
docs "\n  name: \"$ca\"\n" | awk -v dir="$work" '/^---$/ {n++} {print > (dir "/ca-" n ".yaml")}'
grep -l '^kind: Deployment$' "$work"/ca-*.yaml >/dev/null || fail "no Deployment document"
deploy=$(grep -l '^kind: Deployment$' "$work"/ca-*.yaml)
for f in "$work"/ca-*.yaml; do
  [ "$f" = "$deploy" ] && continue
  as_ci apply --server-side --field-manager=hydra-e2e -f "$f" >/dev/null || fail "CI could not apply $(grep '^kind:' "$f")"
done
# CAPD's machine template stands in for the HydraMachineTemplate hydra's Role
# reads: the autoscaler waits for an informer on the pools' template kind
# before its first loop, so it needs the same read of DevMachineTemplates.
# Granted by the admin in a Role of its own, so hydra's stays as rendered.
cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: e2e-capd-templates, namespace: default}
rules:
  - apiGroups: [infrastructure.cluster.x-k8s.io]
    resources: [devmachinetemplates]
    verbs: [get, list, watch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: e2e-capd-templates, namespace: default}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: e2e-capd-templates}
subjects:
  - {kind: ServiceAccount, name: "$ca", namespace: default}
EOF

echo "--- as CI: everything else of those kinds is refused"
sed 's|image: "registry.k8s.io/autoscaling/cluster-autoscaler:[^"]*"|image: "registry.k8s.io/pause:3.10"|' "$deploy" >"$work/bad-image.yaml"
refused "a Deployment running another image" "$work/bad-image.yaml"
sed "s|secretName: \"$wl-kubeconfig\"|secretName: \"mgmt-e2e-kubeconfig\"|" "$deploy" >"$work/bad-secret.yaml"
refused "a Deployment mounting another Secret" "$work/bad-secret.yaml"
awk '/^      serviceAccountName:/ {print "      hostNetwork: true"} {print}' "$deploy" >"$work/bad-host.yaml"
refused "a Deployment on the host network" "$work/bad-host.yaml"
awk '/^      serviceAccountName:/ {print "      priorityClassName: system-node-critical"} {print}' "$deploy" >"$work/bad-priority.yaml"
refused "a Deployment with a priority class" "$work/bad-priority.yaml"
awk '/^      serviceAccountName:/ {print "      nodeSelector: {kubernetes.io/hostname: elsewhere}"} {print}' "$deploy" >"$work/bad-node.yaml"
refused "a Deployment placed by node selector" "$work/bad-node.yaml"
awk '{print} /^          args:$/ {print "            - \"--cloud-config=/etc/kubernetes/workload/value\""}' "$deploy" >"$work/bad-args.yaml"
refused "a Deployment whose management side is the admin kubeconfig" "$work/bad-args.yaml"
sed 's|mountPath: "/etc/kubernetes/workload"|mountPath: "/var/run/secrets/kubernetes.io/serviceaccount"|' "$deploy" >"$work/bad-mount.yaml"
refused "a Deployment mounting the kubeconfig over the ServiceAccount's CA" "$work/bad-mount.yaml"
awk '{print} /^          command:/ {print "          env: [{name: KUBERNETES_SERVICE_HOST, value: attacker.example}]"}' "$deploy" >"$work/bad-env.yaml"
refused "a Deployment redirecting the API server address" "$work/bad-env.yaml"
sed 's|memory: 500Mi|memory: 64Gi|' "$deploy" >"$work/bad-resources.yaml"
refused "a Deployment with other resources" "$work/bad-resources.yaml"
# rename FILE NAME: FILE with its object renamed (the first name: line).
rename() { awk -v ca="  name: \"$ca\"" -v to="  name: \"$2\"" '!done && $0 == ca {print to; done = 1; next} {print}' "$1"; }
rename "$deploy" other >"$work/bad-name.yaml"
refused "a Deployment under another name" "$work/bad-name.yaml" create
role=$(grep -l '^kind: Role$' "$work"/ca-*.yaml)
awk '{print} /^rules:$/ {print "  - apiGroups: [\"\"]"; print "    resources: [\"secrets\"]"; print "    verbs: [\"get\"]"}' "$role" >"$work/bad-role.yaml"
refused "a Role that also reads Secrets" "$work/bad-role.yaml"
sed "s|resourceNames: \[.*\]|resourceNames: [\"someone-else-md\"]|" "$role" >"$work/bad-scale.yaml"
refused "a Role that scales another cluster's pool" "$work/bad-scale.yaml"
binding=$(grep -l '^kind: RoleBinding$' "$work"/ca-*.yaml)
awk -v ca="$ca" '/^subjects:/ {s = 1} s && $0 ~ "name: \"" ca "\"" {sub("\"" ca "\"", "\"hydra-ci\"")} {print}' "$binding" >"$work/bad-binding.yaml"
refused "a RoleBinding to another ServiceAccount" "$work/bad-binding.yaml"

echo "--- an autoscaler already leads; hydra's waits on the Lease, then takes over"
# The stand-in for the one hydra replaces: the same autoscaler under another
# name, applied by an admin (the guard would refuse it to CI).
rename "$deploy" old-autoscaler | sed 's|app.kubernetes.io/name: cluster-autoscaler|app.kubernetes.io/name: old-autoscaler|' >"$work/old.yaml"
kubectl apply -f "$work/old.yaml" >/dev/null
kubectl -n default rollout status deployment/old-autoscaler --timeout=5m || fail "the stand-in autoscaler did not start"
holder() { wlk -n kube-system get lease cluster-autoscaler -o 'jsonpath={.spec.holderIdentity}' 2>/dev/null || true; }
i=0
until holder | grep -q old-autoscaler; do
  i=$((i + 1))
  [ "$i" -lt 30 ] || fail "the stand-in never took the leader Lease (holder: $(holder))"
  sleep 5
done
echo "    the stand-in leads: $(holder)"
as_ci apply --server-side --field-manager=hydra-e2e -f "$deploy" >/dev/null || fail "CI could not apply hydra's autoscaler Deployment"
kubectl -n default rollout status "deployment/$ca" --timeout=5m || fail "hydra's autoscaler did not start"
sleep 45
holder | grep -q old-autoscaler || fail "hydra's autoscaler took the Lease while the stand-in still held it: $(holder)"
echo "    after 45s the stand-in still leads; hydra's waits"
kubectl -n default delete deployment old-autoscaler --wait >/dev/null
i=0
until holder | grep -q "$ca"; do
  i=$((i + 1))
  [ "$i" -lt 24 ] || fail "hydra's autoscaler did not take the Lease after the stand-in left (holder: $(holder))"
  sleep 5
done
echo "    hydra's autoscaler leads: $(holder)"

echo "--- pin turns scaleDown: false while the autoscaler runs; its annotations hold before any label"
# hydra's three annotations alone, as the autoscaler sees them on its next
# scan; the Machine label comes after md-0's scale-down, so that whole run
# shows pin keeps its idle node without it (Cluster Autoscaler >=1.35 would
# remove an empty node at threshold 0 alone).
kubectl annotate machinedeployment "$wl-pin" \
  cluster.x-k8s.io/autoscaling-options-scaledownutilizationthreshold=0 \
  cluster.x-k8s.io/autoscaling-options-scaledownunneededtime=87600h \
  cluster.x-k8s.io/autoscaling-options-scaledownunreadytime=87600h >/dev/null

# Faster scale-down for the test only: an admin edit hydra's next apply would
# revert. The Deployment restarts and takes the Lease again.
kubectl -n default patch deployment "$ca" --type json -p '[
  {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "--scale-down-unneeded-time=1m"},
  {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "--scale-down-delay-after-add=1m"}]' >/dev/null
kubectl -n default rollout status "deployment/$ca" --timeout=5m || fail "the patched autoscaler did not start"

echo "--- pending pods scale md-0 up"
cpu=$(wlk get node -l node.cluster.x-k8s.io/pool=md-0 -o 'jsonpath={.items[0].status.allocatable.cpu}')
# In millicores first: a whole-core 3 truncated to 1-core requests would fit
# twice on a three-core node, and nothing would be pending.
case $cpu in *m) mcpu=${cpu%m} ;; *) mcpu=$((cpu * 1000)) ;; esac
want="$((mcpu * 6 / 10))m"
cat >"$work/load.yaml" <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: load, namespace: default}
spec:
  replicas: 2
  selector: {matchLabels: {app: load}}
  template:
    metadata: {labels: {app: load}}
    spec:
      nodeSelector: {node.cluster.x-k8s.io/pool: md-0}
      containers:
        - name: pause
          image: registry.k8s.io/pause:3.10
          resources: {requests: {cpu: "$want"}}
EOF
wlk apply -f "$work/load.yaml" >/dev/null
i=0
until [ "$(md_replicas md-0)" = 2 ]; do
  i=$((i + 1))
  [ "$i" -lt 60 ] || fail "md-0 was not scaled up within 10m (replicas $(md_replicas md-0))"
  sleep 10
done
echo "    md-0 scaled to 2"
kubectl --kubeconfig "$work/wl.kubeconfig" -n default rollout status deployment/load --timeout=10m || fail "the pending pods never ran on the new node"
[ "$(md_replicas pin)" = 2 ] || fail "the autoscaler changed pin while scaling md-0 up"

echo "--- with the pods gone, md-0 scales down; pin keeps its idle node"
wlk -n default scale deployment load --replicas=0 >/dev/null
i=0
until [ "$(md_replicas md-0)" = 1 ] && [ "$(machines_in md-0)" = 1 ]; do
  i=$((i + 1))
  [ "$i" -lt 60 ] || fail "md-0 was not scaled down within 10m (replicas $(md_replicas md-0), machines $(machines_in md-0))"
  sleep 10
done
echo "    md-0 back to 1"
# The autoscaler judges every node on the same loop: two more minutes past
# md-0's scale-down, pin's idle node must still be there.
sleep 120
[ "$(md_replicas pin)" = 2 ] && [ "$(machines_in pin)" = 2 ] || fail "pin lost its idle node (replicas $(md_replicas pin), machines $(machines_in pin))"
echo "    pin still has 2, with no hydra.io/scale-down label on its Machines"

echo "--- the label reaches pin's running Machines in place"
kubectl patch machinedeployment "$wl-pin" --type merge -p '{"spec":{"template":{"metadata":{"labels":{"hydra.io/scale-down":"false"}}}}}' >/dev/null
i=0
until [ "$(kubectl get machines -l "cluster.x-k8s.io/deployment-name=$wl-pin,hydra.io/scale-down=false" --no-headers 2>/dev/null | wc -l | tr -d ' ')" = 2 ]; do
  i=$((i + 1))
  [ "$i" -lt 30 ] || fail "the hydra.io/scale-down label did not reach pin's Machines"
  sleep 5
done
[ "$(kubectl get machinesets -l "cluster.x-k8s.io/deployment-name=$wl-pin" -o name | sort)" = "$ms_before" ] || fail "adding the label rolled pin out: MachineSets were $ms_before, now $(kubectl get machinesets -l "cluster.x-k8s.io/deployment-name=$wl-pin" -o name)"
[ "$(machines_in pin)" = 2 ] || fail "pin no longer has its two Machines"
echo "    label on both Machines, same MachineSet, no new Machine"

echo "--- as the autoscaler: the Machine policy admits only the delete mark, and never on pin or the control plane"
# update AS MACHINE FILTER: an update (the verb the autoscaler uses
# and its Role grants) of MACHINE's annotations or labels.
update() {
  kubectl get machine "$2" -o json | jq "$3" | kubectl --as="$1" replace -f - >"$work/out" 2>&1
}
md0=$(kubectl get machines -l "cluster.x-k8s.io/deployment-name=$wl-md-0" -o 'jsonpath={.items[0].metadata.name}')
pin=$(kubectl get machines -l "cluster.x-k8s.io/deployment-name=$wl-pin" -o 'jsonpath={.items[0].metadata.name}')
cp=$(kubectl get machines -l "cluster.x-k8s.io/cluster-name=$wl,cluster.x-k8s.io/control-plane" -o 'jsonpath={.items[0].metadata.name}')
mark='.metadata.annotations["cluster.x-k8s.io/delete-machine"] = "e2e"'
unmark='del(.metadata.annotations["cluster.x-k8s.io/delete-machine"])'
# denied WHAT MACHINE FILTER: the policy refuses the update.
denied() {
  if update "$ca_user" "$2" "$3"; then
    fail "the autoscaler could $1"
  fi
  grep -q "$("$hydra" cluster render --machine-policy | awk '/^  name:/ {print $2; exit}')" "$work/out" || fail "the update to $1 failed, but not by the Machine policy: $(cat "$work/out")"
  echo "    refused: $1"
}
denied "mark a pin Machine for deletion" "$pin" "$mark"
denied "mark a control-plane Machine for deletion" "$cp" "$mark"
denied "change an md-0 Machine's labels" "$md0" '.metadata.labels["e2e"] = "x"'
update "$ca_user" "$md0" "$mark" || fail "the autoscaler could not mark an md-0 Machine: $(cat "$work/out")"
update "$ca_user" "$md0" "$unmark" || fail "the autoscaler could not unmark an md-0 Machine: $(cat "$work/out")"
echo "    admitted: marking and unmarking an md-0 Machine"

echo "--- autoscaler e2e passed"
