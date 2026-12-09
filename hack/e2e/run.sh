#!/bin/sh
# End-to-end test against a real (kind) management cluster, with no lab:
#
#   1. `hydra bootstrap` creates a kind cluster and installs cert-manager,
#      Cluster API and the Hydra provider from its GitHub release;
#   2. every file in examples/ is rendered and server-side dry-run against
#      that cluster, so a template field the CRDs or webhooks reject fails here;
#   3. `hydra cluster apply` creates the e2e cluster's objects, then prunes
#      what hydra.yaml stops listing: an addon and a superseded template are
#      deleted, an addon it does not know is refused before anything is
#      written, and a removed pool is kept until --prune-pools names it. The
#      hypervisor never resolves, so no VM is made;
#   4. dropping the CNI (cni: external) is refused by plan and apply, even
#      with --allow-remove, and the Cilium proxy and the Cluster's CNI label
#      stay;
#   5. as the CI deploy's identity (`hydra ci render`, a ServiceAccount
#      token), hydra's own plan and apply pass hydra-ci-guard, and the guard
#      refuses each write PET-107 closes: references out of the cluster, a
#      Secret hydra never names, objects of clusters render was not given,
#      another control-plane address, and Namespace label or annotation edits;
#   6. the bootstrap cluster is deleted, whatever happened.
#
# Needs Docker (or Podman/nerdctl), kubectl, openssl and Go. Run from the repo
# root: ./hack/e2e/run.sh
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/hydra-e2e.XXXXXX")
hydra="$work/hydra"

# A name unique to this run, so the test never reuses (and its cleanup never
# deletes) a bootstrap cluster that already exists on this machine.
name="e2e-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
cfg="$work/hydra.yaml"
sed "s/^  name: e2e$/  name: $name/" "$root/hack/e2e/hydra.yaml" >"$cfg"
grep -q "^  name: $name$" "$cfg"

# Only a cluster this run created is ever deleted.
created=0
cleanup() {
  if [ "$created" = 1 ]; then
    "$hydra" bootstrap delete -f "$cfg" --force >/dev/null 2>&1 || true
  fi
  # ${work:?} refuses to expand if work were ever empty.
  rm -r -- "${work:?}"
}
# On INT or TERM, clean up and stop: a trap that only cleaned up would let
# the script carry on without its work directory. EXIT cleans up otherwise.
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

echo "--- building hydra"
(cd "$root" && go build -o "$hydra" ./cmd/hydra)

echo "--- throwaway hypervisor credentials (never used to connect)"
pki="$work/pki"
mkdir -p "$pki"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout "$work/ca.key" -out "$pki/cacert.pem" -days 1 -subj /CN=hydra-e2e-ca 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout "$pki/clientkey.pem" -out "$work/client.csr" -subj /CN=hydra-e2e 2>/dev/null
openssl x509 -req -in "$work/client.csr" -CA "$pki/cacert.pem" -CAkey "$work/ca.key" \
  -CAcreateserial -out "$pki/clientcert.pem" -days 1 2>/dev/null

if "$hydra" bootstrap kubeconfig -f "$cfg" >/dev/null 2>&1; then
  echo "kind cluster hydra-bootstrap-$name already exists; refusing to touch it" >&2
  exit 1
fi

echo "--- hydra bootstrap (hydra-bootstrap-$name)"
created=1
"$hydra" bootstrap -f "$cfg" --hypervisor-credentials "$pki"

kubeconfig="$work/kubeconfig"
"$hydra" bootstrap kubeconfig -f "$cfg" > "$kubeconfig"
export KUBECONFIG="$kubeconfig"

# No pipelines below: /bin/sh has no pipefail, so a pipeline's status is its
# last command's, and a failing hydra or kubectl ahead of `sed` would pass.
# Each command writes to a file, so `set -e` sees its real exit status.

echo "--- a rerun is a no-op"
rerun="$work/rerun.out"
if ! "$hydra" bootstrap -f "$cfg" >"$rerun" 2>&1; then
  cat "$rerun" >&2
  exit 1
fi
cat "$rerun"
grep -q "reusing it" "$rerun"

echo "--- server-side dry-run of every example"
for example in "$root"/examples/*.yaml; do
  echo "  $(basename "$example")"
  ns=$(awk '/^  namespace:/ {print $2; exit}' "$example")
  ns=${ns:-default}
  kubectl create namespace "$ns" --dry-run=client -o yaml >"$work/ns.yaml"
  kubectl apply -f "$work/ns.yaml" >/dev/null
  "$hydra" cluster render -f "$example" >"$work/render.yaml"
  kubectl apply --server-side --field-manager=hydra-e2e --dry-run=server -f "$work/render.yaml" >"$work/apply.out"
  sed 's/^/    /' "$work/apply.out"
done

# --- hydra cluster apply ----------------------------------------------------

# run NAME CMD...: CMD must succeed; its output is kept in $work/NAME.out.
run() {
  out="$work/$1.out"
  shift
  if ! "$@" >"$out" 2>&1; then
    cat "$out" >&2
    echo "FAIL: expected success: $*" >&2
    exit 1
  fi
  sed 's/^/    /' "$out"
}

# refused NAME CMD...: CMD must fail; its output is kept in $work/NAME.out.
refused() {
  out="$work/$1.out"
  shift
  if "$@" >"$out" 2>&1; then
    cat "$out" >&2
    echo "FAIL: expected a refusal: $*" >&2
    exit 1
  fi
  sed 's/^/    /' "$out"
}

# says NAME TEXT: $work/NAME.out contains TEXT.
says() {
  if ! grep -qF -- "$2" "$work/$1.out"; then
    echo "FAIL: $1 output lacks: $2" >&2
    exit 1
  fi
}

# lacks NAME TEXT: $work/NAME.out does not contain TEXT.
lacks() {
  if grep -qF -- "$2" "$work/$1.out"; then
    echo "FAIL: $1 output contains: $2" >&2
    exit 1
  fi
}

# kept NAME KIND: the KIND apply kept as still referenced for the removed
# pool, by the name it printed (templates are named after their content).
kept() {
  sed -n "s|^kept: still referenced $2 $ns/\($name-extra-[0-9a-f]*\) .*|\1|p" "$work/$1.out" >"$work/kept.out"
  k=$(cat "$work/kept.out")
  if [ -z "$k" ]; then
    echo "FAIL: $1 did not keep the pool's $2 as still referenced" >&2
    exit 1
  fi
  echo "$k"
}

# state KIND NAME: "live", or "gone" when it is deleted or being deleted (a
# finalizer may hold it while its controller cleans up).
ns=e2e
state() {
  kubectl get -n "$ns" "$1" "$2" --ignore-not-found \
    -o 'jsonpath={.metadata.name}/{.metadata.deletionTimestamp}' >"$work/state.out"
  s=$(cat "$work/state.out")
  if [ "$s" = "$2/" ]; then echo live; else echo gone; fi
}

# expect KIND NAME live|gone
expect() {
  got=$(state "$1" "$2")
  if [ "$got" != "$3" ]; then
    echo "FAIL: $1 $ns/$2 is $got, want $3" >&2
    exit 1
  fi
  echo "    $1 $ns/$2: $3"
}

# full lists a node pool and addons; $cfg is the same cluster without them.
full="$work/full.yaml"
cp "$cfg" "$full"
cat >>"$full" <<'EOF'
  nodePools:
    - name: extra
      replicas: 1
      vcpus: 2
      memory: 4Gi
      diskSize: 20Gi
  addons:
    - name: metrics-server
    - name: podinfo-https
      repoURL: https://stefanprodan.github.io/podinfo
      chart: podinfo
      version: 6.9.2
      namespace: podinfo-https
      protected: false
    - name: podinfo-oci
      repoURL: oci://ghcr.io/stefanprodan/charts
      chart: podinfo
      version: 6.9.2
      namespace: podinfo-oci
      values:
        replicaCount: 1
EOF

# protected_label ADDON: the hydra.io/protected label on ADDON's proxy.
protected_label() {
  kubectl get helmchartproxy -n "$ns" "$name-$1" -o 'jsonpath={.metadata.labels.hydra\.io/protected}'
}

echo "--- hydra cluster apply: creates the cluster, its pool and its addons"
run apply-create "$hydra" cluster apply -f "$full" --wait=false
expect machinedeployment "$name-extra" live
expect helmchartproxy "$name-metrics-server" live
# PET-108: user addons from a Helm repository and an OCI registry, with their
# protection recorded on the proxy; the deprecated name-only entry says so.
expect helmchartproxy "$name-podinfo-https" live
expect helmchartproxy "$name-podinfo-oci" live
says apply-create "metrics-server: naming a catalogue addon is deprecated"
says apply-create "podinfo-oci: chart podinfo 6.9.2 from oci://ghcr.io/stefanprodan/charts, installed as declared"
for want in "metrics-server false" "podinfo-https false" "podinfo-oci true"; do
  got="${want% *} $(protected_label "${want% *}")"
  [ "$got" = "$want" ] || { echo "FAIL: hydra.io/protected: $got, want $want" >&2; exit 1; }
  echo "    $name-${want% *}: hydra.io/protected=${want#* }"
done

echo "--- an addon hydra does not know, and a superseded template"
# An uncatalogued addon takes the same refusal as a protected one (keda), and
# needs the same --allow-remove=<addon>.
cat >"$work/planted.yaml" <<EOF
apiVersion: addons.cluster.x-k8s.io/v1alpha1
kind: HelmChartProxy
metadata:
  name: $name-cert-manager
  namespace: $ns
  labels:
    hydra.io/cluster: $name
    hydra.io/addon: cert-manager
spec:
  clusterSelector:
    matchLabels:
      hydra.io/e2e-selects-nothing: "true"
  repoURL: https://charts.jetstack.io
  chartName: cert-manager
---
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: HydraMachineTemplate
metadata:
  name: $name-cp-stale
  namespace: $ns
  labels:
    hydra.io/cluster: $name
spec:
  template:
    spec:
      vcpus: 2
      memory: 4Gi
      diskSize: 20Gi
EOF
run planted kubectl apply -f "$work/planted.yaml"

echo "--- apply refuses before writing anything"
refused apply-refused "$hydra" cluster apply -f "$full" --wait=false
says apply-refused "not applying"
says apply-refused "--allow-remove=cert-manager"
# Manager.Apply logs this only after writing: the refusal must come first.
lacks apply-refused "applied "
expect hydramachinetemplate "$name-cp-stale" live
expect helmchartproxy "$name-cert-manager" live

echo "--- apply --allow-remove prunes the addon and the unused template"
run apply-allowed "$hydra" cluster apply -f "$full" --wait=false --allow-remove=cert-manager
expect helmchartproxy "$name-cert-manager" gone
expect hydramachinetemplate "$name-cp-stale" gone
expect helmchartproxy "$name-metrics-server" live
expect machinedeployment "$name-extra" live

echo "--- a protected addon is never reinstalled or renamed away by accident"
# Changing an addon's namespace (or chart, repository, release name) makes
# CAAPH uninstall the release before installing it again.
moved="$work/moved.yaml"
sed 's/^      namespace: podinfo-oci$/      namespace: podinfo-moved/' "$full" >"$moved"
grep -q '^      namespace: podinfo-moved$' "$moved"
run plan-moved "$hydra" cluster plan -f "$moved"
says plan-moved "! refused reinstall HelmChartProxy $ns/$name-podinfo-oci"
refused apply-moved "$hydra" cluster apply -f "$moved" --wait=false
says apply-moved "--allow-remove=podinfo-oci"
lacks apply-moved "applied "
# Renaming it but keeping its release: deleting the old proxy would
# uninstall the release the renamed one uses, so no flag allows it.
renamed="$work/renamed.yaml"
sed 's/^    - name: podinfo-oci$/    - name: podinfo-renamed\n      releaseName: podinfo-oci/' "$full" >"$renamed"
grep -q '^    - name: podinfo-renamed$' "$renamed"
refused apply-renamed "$hydra" cluster apply -f "$renamed" --wait=false --allow-remove=podinfo-oci
says apply-renamed "not even with --allow-remove"
lacks apply-renamed "applied "
expect helmchartproxy "$name-podinfo-oci" live
expect helmchartproxy "$name-podinfo-renamed" gone

echo "--- dropping the user addons: the protected one is refused, by its live label"
run plan-user "$hydra" cluster plan -f "$cfg"
says plan-user "- prune HelmChartProxy $ns/$name-podinfo-https"
says plan-user "! refused HelmChartProxy $ns/$name-podinfo-oci"
says plan-user "--allow-remove=podinfo-oci"
refused apply-user "$hydra" cluster apply -f "$cfg" --wait=false
says apply-user "--allow-remove=podinfo-oci"
lacks apply-user "applied "
expect helmchartproxy "$name-podinfo-https" live
expect helmchartproxy "$name-podinfo-oci" live

echo "--- applying protected: false first lets the addon go without a flag"
unprotected="$work/unprotected.yaml"
awk '{print} /^      namespace: podinfo-oci$/ {print "      protected: false"}' "$full" >"$unprotected"
grep -q '^      protected: false$' "$unprotected"
run apply-unprotect "$hydra" cluster apply -f "$unprotected" --wait=false
[ "$(protected_label podinfo-oci)" = false ] || { echo "FAIL: podinfo-oci is still labelled protected" >&2; exit 1; }
echo "    $name-podinfo-oci: hydra.io/protected=false"

echo "--- plan shows what dropping the pool and the addons does"
run plan-dropped "$hydra" cluster plan -f "$cfg"
says plan-dropped "- prune HelmChartProxy $ns/$name-metrics-server"
says plan-dropped "- prune HelmChartProxy $ns/$name-podinfo-https"
says plan-dropped "- prune HelmChartProxy $ns/$name-podinfo-oci"
says plan-dropped "needs --prune-pools=extra"
# Dropping the pool and the addon changes nothing else.
says plan-dropped "No changes to apply;"

echo "--- apply prunes the dropped addons and keeps the pool"
run apply-dropped "$hydra" cluster apply -f "$cfg" --wait=false
says apply-dropped "needs --prune-pools=extra"
expect helmchartproxy "$name-metrics-server" gone
expect helmchartproxy "$name-podinfo-https" gone
expect helmchartproxy "$name-podinfo-oci" gone
expect machinedeployment "$name-extra" live
# The pool's templates are in use while its MachineSet is: kept, not pruned.
hmt=$(kept apply-dropped HydraMachineTemplate)
kct=$(kept apply-dropped KubeadmConfigTemplate)
expect hydramachinetemplate "$hmt" live
expect kubeadmconfigtemplate "$kct" live

echo "--- apply --prune-pools=extra deletes the pool"
run apply-pool "$hydra" cluster apply -f "$cfg" --wait=false --prune-pools=extra
expect machinedeployment "$name-extra" gone
# Decided while the MachineDeployment still existed, so its templates are
# still in use: kept. (A later apply removes them once the MachineSet is gone;
# when that happens is up to the controllers, so it is not checked here.)
hmt2=$(kept apply-pool HydraMachineTemplate)
kct2=$(kept apply-pool KubeadmConfigTemplate)
if [ "$hmt2" != "$hmt" ] || [ "$kct2" != "$kct" ]; then
  echo "FAIL: apply-pool kept $hmt2 and $kct2, want $hmt and $kct" >&2
  exit 1
fi
expect hydramachinetemplate "$hmt" live
expect kubeadmconfigtemplate "$kct" live

echo "--- the CNI is never removed, not even with --allow-remove"
# cni: external would drop the Cluster's CNI label and orphan the Cilium
# proxy; Cluster API Add-on Provider Helm would then uninstall Cilium from the
# running cluster. Cilium is the catalogue's first protected addon.
external="$work/external.yaml"
awk '{print} /^    bridges: \[br0\]$/ {print "    cni: external"}' "$cfg" >"$external"
grep -q '^    cni: external$' "$external"
run plan-cni "$hydra" cluster plan -f "$external" --allow-remove=cilium
says plan-cni "! refused HelmChartProxy $ns/$name-cilium"
says plan-cni "not even with --allow-remove"
says plan-cni "would uninstall Cilium from the running cluster"
refused apply-cni "$hydra" cluster apply -f "$external" --wait=false
says apply-cni "would uninstall Cilium from the running cluster"
lacks apply-cni "applied "
refused apply-cni-allowed "$hydra" cluster apply -f "$external" --wait=false --allow-remove=cilium "--allow-remove=proxy/$name-cilium"
lacks apply-cni-allowed "applied "
expect helmchartproxy "$name-cilium" live
kubectl get cluster -n "$ns" "$name" -o 'jsonpath={.metadata.labels.cni\.hydra\.io/cilium}' >"$work/label.out"
[ "$(cat "$work/label.out")" = "$name" ] || { echo "FAIL: the Cluster lost its CNI label" >&2; exit 1; }
echo "    Cluster $ns/$name keeps cni.hydra.io/cilium=$name"

# --- the CI deploy's identity (PET-107) -------------------------------------

echo "--- CI access: hydra's own plan and apply pass the guard as CI"
"$hydra" ci render --management "$root/examples/hydra-mgmt.yaml" -f "$cfg" >"$work/access.yaml"
run ci-access kubectl apply -f "$work/access.yaml"
# The API server takes a moment to enforce a new policy.
sleep 10
# CI's kubeconfig: this cluster, authenticated as the CI ServiceAccount by a
# short-lived token (never printed).
cikc="$work/ci.kubeconfig"
cp "$kubeconfig" "$cikc"
kubectl create token hydra-ci -n hydra-ci-access --duration=1h >"$work/ci.token"
kubectl --kubeconfig "$cikc" config set-credentials hydra-ci --token="$(cat "$work/ci.token")" >/dev/null
kubectl --kubeconfig "$cikc" config set-context --current --user=hydra-ci >/dev/null
run ci-whoami kubectl --kubeconfig "$cikc" auth whoami -o 'jsonpath={.status.userInfo.username}'
says ci-whoami system:serviceaccount:hydra-ci-access:hydra-ci
as_ci() { kubectl --kubeconfig "$cikc" "$@"; }

run ci-plan "$hydra" cluster plan -f "$full" --management-kubeconfig "$cikc"
run ci-apply "$hydra" cluster apply -f "$full" --wait=false --management-kubeconfig "$cikc"
expect machinedeployment "$name-extra" live
# Addons pruned earlier stay Terminating (CAAPH has no cluster to uninstall
# from), so CI's prune is checked on a superseded template instead.
cat >"$work/stale2.yaml" <<YAML
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: HydraMachineTemplate
metadata:
  name: $name-cp-stale2
  namespace: $ns
  labels:
    hydra.io/cluster: $name
spec:
  template:
    spec:
      vcpus: 2
      memory: 4Gi
      diskSize: 20Gi
YAML
run stale2 kubectl apply -f "$work/stale2.yaml"
expect hydramachinetemplate "$name-cp-stale2" live
# CI prunes addons and templates; deleting a pool (its machines) is left to
# a person, so CI's Role holds no delete on MachineDeployments.
run ci-prune "$hydra" cluster apply -f "$cfg" --wait=false --management-kubeconfig "$cikc" --allow-remove=podinfo-oci
expect hydramachinetemplate "$name-cp-stale2" gone
says ci-prune "needs --prune-pools=extra"

# guarded NAME CMD...: CMD, run as CI, is refused by hydra-ci-guard (not by
# RBAC or a schema).
guarded() {
  refused "$@"
  says "$1" hydra-ci-guard
}

echo "--- the guard refuses each PET-107 gap, as CI"
# Gap 1: references out of the cluster, and Secrets hydra never names.
guarded gap1-ref as_ci patch cluster -n "$ns" "$name" --type merge -p '{"spec":{"controlPlaneRef":{"name":"hydra-mgmt-cp"}}}'
guarded gap1-file as_ci patch kubeadmcontrolplane -n "$ns" "$name-cp" --type merge \
  -p '{"spec":{"kubeadmConfigSpec":{"files":[{"path":"/x","contentFrom":{"secret":{"name":"hydra-mgmt-ca","key":"tls.key"}}}]}}}'
guarded gap1-creds as_ci patch hydracluster -n "$ns" "$name" --type merge -p "{\"spec\":{\"hypervisor\":{\"credentialsSecretRef\":{\"name\":\"$name-kubeconfig\"}}}}"
# Gap 3: objects of clusters render was not given, named apart from their
# label, or unlabelled. A generateName Cluster is named by the API server
# before admission, and a Cluster may be named only <cluster>.
cat >"$work/evil.yaml" <<YAML
apiVersion: cluster.x-k8s.io/v1beta2
kind: Cluster
metadata:
  name: evil
  namespace: $ns
  labels:
    hydra.io/cluster: $name
spec:
  controlPlaneRef:
    apiGroup: controlplane.cluster.x-k8s.io
    kind: KubeadmControlPlane
    name: hydra-mgmt-cp
YAML
guarded gap3-name as_ci create -f "$work/evil.yaml"
# A dry run (what plan sends) still passes.
run gap3-dry-run as_ci create --dry-run=server -f "$work/evil.yaml"
sed "s/^    hydra.io\/cluster: $name\$/    hydra.io\/cluster: evil/" "$work/evil.yaml" >"$work/unlisted.yaml"
grep -q '^    hydra.io/cluster: evil$' "$work/unlisted.yaml"
guarded gap3-unlisted as_ci create -f "$work/unlisted.yaml"
sed "s/^  name: evil\$/  generateName: $name-/" "$work/evil.yaml" >"$work/generate.yaml"
grep -q "^  generateName: $name-\$" "$work/generate.yaml"
guarded gap3-generate as_ci create -f "$work/generate.yaml"
cat >"$work/leftover.yaml" <<YAML
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: HydraMachineTemplate
metadata:
  name: $name-leftover
  namespace: $ns
spec:
  template:
    spec:
      vcpus: 2
      memory: 4Gi
      diskSize: 20Gi
YAML
run leftover kubectl apply -f "$work/leftover.yaml"
guarded gap3-leftover as_ci delete hydramachinetemplate -n "$ns" "$name-leftover"
expect hydramachinetemplate "$name-leftover" live
# Gap 4: another control-plane address. The provider already holds a set
# host immutable, so this is refused before the guard sees it; the guard's
# own rule (no address but hydra.yaml's, none on a managed network) is
# unit-tested in internal/ciaccess.
refused gap4-endpoint as_ci patch hydracluster -n "$ns" "$name" --type merge -p '{"spec":{"controlPlaneEndpoint":{"host":"10.123.0.99"}}}'
# Owned by another Cluster: Cluster API finds a control plane's cluster by
# its owner reference.
guarded gap1-owner as_ci patch kubeadmcontrolplane -n "$ns" "$name-cp" --type merge \
  -p '{"metadata":{"ownerReferences":[{"apiVersion":"cluster.x-k8s.io/v1beta2","kind":"Cluster","name":"hydra-mgmt","uid":"00000000-0000-0000-0000-000000000000"}]}}'
# Gap 2: the namespace's labels and annotations.
guarded gap2-label as_ci label namespace "$ns" pod-security.kubernetes.io/enforce=privileged
guarded gap2-annotation as_ci annotate namespace "$ns" hydra.io/e2e=x

echo "--- hydra's apply as CI still passes afterwards"
run ci-reapply "$hydra" cluster apply -f "$cfg" --wait=false --management-kubeconfig "$cikc"

echo "--- e2e passed"
