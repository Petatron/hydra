#!/bin/sh
# End-to-end test of a CI deploy that holds no credential (PET-106), on kind:
#
#   1. a hydra.yaml whose control plane trusts GitHub Actions' OIDC tokens
#      (spec.controlPlane.authentication) is rendered, and the authentication
#      configuration is read back out of the rendered KubeadmControlPlane;
#   2. a kind cluster's API server runs with exactly that file, the way the
#      KubeadmControlPlane passes it (--authentication-config, read-only
#      mount);
#   3. inside GitHub Actions (permissions: id-token: write), a kubeconfig whose
#      credential is `hydra ci token` authenticates as the user the
#      authenticator maps, restricted to this repository and workflow by its
#      required claims; `hydra ci render --user` binds that user, and the
#      rights it gets are checked; a token for another audience is refused.
#
# Outside Actions only steps 1-2 run: there is no OIDC token to present.
# Needs Docker (or Podman), kubectl and Go. Run from the repo root:
# ./hack/e2e/oidc.sh
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/hydra-oidc-e2e.XXXXXX")
name="hydra-oidc-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
created=0
cleanup() {
  if [ "$created" = 1 ]; then
    (cd "$root" && go run sigs.k8s.io/kind delete cluster --name "$name" >/dev/null 2>&1) || true
  fi
  rm -r -- "${work:?}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

echo "--- building hydra"
(cd "$root" && go build -o "$work/hydra" ./cmd/hydra)
PATH="$work:$PATH"
export PATH

in_actions=0
if [ -n "${ACTIONS_ID_TOKEN_REQUEST_URL:-}" ]; then
  in_actions=1
elif [ "${GITHUB_ACTIONS:-}" = true ]; then
  echo "running in GitHub Actions without an OIDC token: the job needs permissions: id-token: write" >&2
  exit 1
fi

# The claims this job's token carries; locally, placeholders (no token is
# presented there).
repo_id=${GITHUB_REPOSITORY_ID:-1}
owner_id=${GITHUB_REPOSITORY_OWNER_ID:-2}
workflow_ref=${GITHUB_WORKFLOW_REF:-local/hydra/.github/workflows/e2e.yml@refs/heads/local}

cfg="$work/hydra.yaml"
cat >"$cfg" <<YAML
apiVersion: hydra.io/v1alpha1
kind: ClusterConfig
metadata:
  name: oidc-e2e
spec:
  storagePool: pool
  image:
    name: img.qcow2
  network:
    controlPlaneEndpoint: 192.0.2.10
    bridges: [br0]
    cni: external
  controlPlane:
    replicas: 1
    authentication:
      jwt:
        - issuer: https://token.actions.githubusercontent.com
          usernamePrefix: "github:"
          requiredClaims:
            repository_id: "$repo_id"
            repository_owner_id: "$owner_id"
            job_workflow_ref: "$workflow_ref"
YAML

echo "--- the authentication configuration hydra renders into the KubeadmControlPlane"
mkdir -p "$work/authn"
(cd "$root" && go run ./hack/e2e/authconfig "$cfg") >"$work/authn/authentication-config.yaml"
cat "$work/authn/authentication-config.yaml"

image=$(hydra version | sed -n 's/^ *bootstrap: kind node //p')
test -n "$image"
cat >"$work/kind.yaml" <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      - hostPath: $work/authn
        containerPath: /etc/kubernetes/hydra-authentication
        readOnly: true
# kind generates kubeadm v1beta3, where extraArgs is a map (Cluster API's
# KubeadmControlPlane, which hydra renders, takes a list).
kubeadmConfigPatches:
  - |
    kind: ClusterConfiguration
    apiServer:
      extraArgs:
        authentication-config: /etc/kubernetes/hydra-authentication/authentication-config.yaml
      extraVolumes:
        - name: hydra-authentication
          hostPath: /etc/kubernetes/hydra-authentication
          mountPath: /etc/kubernetes/hydra-authentication
          readOnly: true
          pathType: Directory
YAML

echo "--- kind cluster $name ($image)"
created=1
(cd "$root" && go run sigs.k8s.io/kind create cluster --name "$name" --image "$image" --config "$work/kind.yaml" \
  --kubeconfig "$work/admin.kubeconfig" --wait 120s)
admin="kubectl --kubeconfig $work/admin.kubeconfig"

pod="$work/apiserver.yaml"
$admin -n kube-system get pod -l component=kube-apiserver -o yaml >"$pod"
grep -q -- '--authentication-config=/etc/kubernetes/hydra-authentication/authentication-config.yaml' "$pod"
echo "ok: the API server runs with hydra's authentication configuration"

if [ "$in_actions" = 0 ]; then
  echo "local run: the token steps need a GitHub Actions job with id-token: write; stopping here"
  exit 0
fi

server=$($admin config view --minify -o jsonpath='{.clusters[0].cluster.server}')
ca="$work/ca.crt"
$admin config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d >"$ca"
token_kubeconfig() { # file audience
  kubectl config --kubeconfig "$1" set-cluster e2e --server "$server" --certificate-authority "$ca" --embed-certs >/dev/null
  kubectl config --kubeconfig "$1" set-credentials ci --exec-api-version client.authentication.k8s.io/v1 \
    --exec-command hydra --exec-arg ci --exec-arg token --exec-arg --audience --exec-arg "$2" \
    --exec-interactive-mode Never >/dev/null
  kubectl config --kubeconfig "$1" set-context ci --cluster e2e --user ci >/dev/null
  kubectl config --kubeconfig "$1" use-context ci >/dev/null
}
token_kubeconfig "$work/ci.kubeconfig" hydra:oidc-e2e
ci="kubectl --kubeconfig $work/ci.kubeconfig"

echo "--- the job's OIDC token authenticates, as the prefixed sub"
user=""
for _ in 1 2 3 4 5 6; do # the API server fetches GitHub's keys in the background
  user=$($ci auth whoami -o jsonpath='{.status.userInfo.username}' 2>"$work/whoami.err") && break
  sleep 5
done
test -n "$user" || { cat "$work/whoami.err" >&2; exit 1; }
echo "authenticated as $user"
# GitHub's sub names the repository by name (repo:owner/repo:...) or, where
# the owner opted into immutable subject claims, also by id
# (repo:owner@<owner id>/repo@<repo id>:...). Either must be this repository.
owner=${GITHUB_REPOSITORY%%/*}
repo=${GITHUB_REPOSITORY#*/}
case "$user" in
  "github:repo:${GITHUB_REPOSITORY}:"*) ;;
  "github:repo:${owner}@${owner_id}/${repo}@${repo_id}:"*) ;;
  *) echo "want a user github:repo:${GITHUB_REPOSITORY}:... or github:repo:${owner}@${owner_id}/${repo}@${repo_id}:..., got $user" >&2; exit 1 ;;
esac

echo "--- hydra ci render --user binds it; it gets exactly CI's rights"
hydra ci render --management "$cfg" -f "$cfg" --user "$user" --no-service-account >"$work/access.yaml"
$admin apply -f "$work/access.yaml" >/dev/null
check() { # want verb resource...
  want=$1; shift
  got=$($ci auth can-i "$@" 2>/dev/null || true)
  [ "$got" = "$want" ] || { echo "can-i $*: want $want, got $got" >&2; exit 1; }
  echo "ok: can-i $* = $got"
}
check yes list clusters.cluster.x-k8s.io -n default
check yes patch kubeadmcontrolplanes.controlplane.cluster.x-k8s.io -n default
check no delete clusters.cluster.x-k8s.io -n default
check no get secrets -n default
check no list pods -n kube-system

echo "--- a token for another audience is refused"
token_kubeconfig "$work/other.kubeconfig" hydra:another-cluster
if kubectl --kubeconfig "$work/other.kubeconfig" auth whoami >/dev/null 2>"$work/other.err"; then
  echo "a token for hydra:another-cluster authenticated" >&2
  exit 1
fi
grep -qi 'unauthorized' "$work/other.err" || { cat "$work/other.err" >&2; exit 1; }
echo "ok: refused"
echo "--- OIDC e2e passed"
