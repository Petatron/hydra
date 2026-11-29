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
            workflow_ref: "$workflow_ref"
YAML

echo "--- the authentication configuration hydra renders into the KubeadmControlPlane"
mkdir -p "$work/authn"
(cd "$root" && go run ./hack/e2e/authconfig "$cfg") >"$work/authn/authentication-config.yaml"
cat "$work/authn/authentication-config.yaml"
# The claim rules are what restrict which tokens authenticate; a render that
# dropped them would still let this job in. Require each, with its value.
for rule in "repository_id:$repo_id" "repository_owner_id:$owner_id" "job_workflow_ref:$workflow_ref" "workflow_ref:$workflow_ref"; do
  claim=${rule%%:*}
  value=${rule#*:}
  grep -q -A1 -- "- claim: $claim\$" "$work/authn/authentication-config.yaml" &&
    grep -A1 -- "- claim: $claim\$" "$work/authn/authentication-config.yaml" | grep -qF -- "requiredValue: $value" ||
    grep -A1 -- "- claim: $claim\$" "$work/authn/authentication-config.yaml" | grep -qF -- "requiredValue: \"$value\"" ||
    { echo "the rendered configuration does not require $claim = $value" >&2; exit 1; }
done
echo "ok: the rendered configuration requires every pinned claim"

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
# Generic over how an owner's tokens name things: the user must be exactly
# usernamePrefix + this token's own sub (whatever its format: GitHub writes
# repo:owner/repo:... or, with immutable subject claims,
# repo:owner@<id>/repo@<id>:...), and the token must be this repository's.
# Only the two claims are read out of the token; the token is never printed.
claims=$(hydra ci token --audience hydra:oidc-e2e | python3 -c '
import base64, json, sys
payload = json.load(sys.stdin)["status"]["token"].split(".")[1]
claims = json.loads(base64.urlsafe_b64decode(payload + "=" * (-len(payload) % 4)))
print(claims["sub"]); print(claims["repository"])')
sub=$(echo "$claims" | sed -n 1p)
token_repo=$(echo "$claims" | sed -n 2p)
[ "$user" = "github:$sub" ] || { echo "want the user github:$sub (prefix + the token's sub), got $user" >&2; exit 1; }
[ "$token_repo" = "$GITHUB_REPOSITORY" ] || { echo "the token is for $token_repo, not $GITHUB_REPOSITORY" >&2; exit 1; }
echo "ok: the user is the prefix + the token's sub, for $token_repo"

echo "--- hydra ci render --user binds it; it gets exactly CI's rights"
hydra ci render --management "$cfg" -f "$cfg" --user "$user" --no-service-account >"$work/access.yaml"
$admin apply -f "$work/access.yaml" >/dev/null
# The token user asks the API server about itself (SelfSubjectAccessReview),
# naming group and resource explicitly: no CRD needs to exist, and the answer
# is RBAC's for exactly this identity.
check() { # want verb group resource namespace
  got=$(printf '{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","spec":{"resourceAttributes":{"verb":"%s","group":"%s","resource":"%s","namespace":"%s"}}}' "$2" "$3" "$4" "$5" |
    $ci create --validate=false -f - -o jsonpath='{.status.allowed}')
  [ "$got" = "$1" ] || { echo "$2 $3/$4 in $5: want allowed=$1, got $got" >&2; exit 1; }
  echo "ok: $2 $3/$4 in $5: allowed=$got"
}
check true list cluster.x-k8s.io clusters default
check true patch controlplane.cluster.x-k8s.io kubeadmcontrolplanes default
check false delete cluster.x-k8s.io clusters default
check false get "" secrets default
check false list "" pods kube-system

echo "--- a token for another audience is refused"
token_kubeconfig "$work/other.kubeconfig" hydra:another-cluster
if kubectl --kubeconfig "$work/other.kubeconfig" auth whoami >/dev/null 2>"$work/other.err"; then
  echo "a token for hydra:another-cluster authenticated" >&2
  exit 1
fi
grep -qi 'unauthorized' "$work/other.err" || { cat "$work/other.err" >&2; exit 1; }
echo "ok: refused"
echo "--- OIDC e2e passed"
