package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Petatron/hydra/internal/ciaccess"
	"github.com/Petatron/hydra/internal/cluster"
	"github.com/Petatron/hydra/internal/config"
)

const (
	exMgmt     = "../../examples/hydra-mgmt.yaml"
	exWorkload = "../../examples/workload-managed-network.yaml"
	testToken  = "s3cr3t-t0ken-value"
)

func TestCIRenderWritesTheManifest(t *testing.T) {
	out, _, err := run(t, "ci", "render", "--management", exMgmt, "-f", exMgmt, "-f", exWorkload)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../ciaccess/testdata/examples.golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if out != string(want) {
		t.Error("ci render must print exactly what package ciaccess renders")
	}
	path := filepath.Join(t.TempDir(), "access.yaml")
	if _, _, err := run(t, "ci", "render", "--management", exMgmt, "-f", exWorkload, "-o", path); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), "demo-libvirt-pki") {
		t.Errorf("-o: %v", err)
	}
}

func TestCIRenderNeedsManagementAndClusters(t *testing.T) {
	if _, _, err := run(t, "ci", "render", "-f", exWorkload); err == nil || !strings.Contains(err.Error(), "--management is required") {
		t.Errorf("got %v", err)
	}
	if _, _, err := run(t, "ci", "render", "--management", exMgmt); err == nil || !strings.Contains(err.Error(), "-f") {
		t.Errorf("got %v", err)
	}
}

// fakeGH records gh calls. env is the environment API's reply; envErr fails it.
type fakeGH struct {
	calls  [][]string
	stdin  map[string][]byte
	env    string
	envErr error
	setErr error
}

func withFakeGH(t *testing.T, g *fakeGH) {
	t.Helper()
	g.stdin = map[string][]byte{}
	orig := ghRunner
	ghRunner = func(_ context.Context, stdin []byte, _ io.Writer, args ...string) ([]byte, error) {
		g.calls = append(g.calls, args)
		g.stdin[args[0]] = stdin
		switch args[0] {
		case "api":
			return []byte(g.env), g.envErr
		case "secret":
			return nil, g.setErr
		}
		return nil, errors.New("unexpected gh call")
	}
	origPoll, origGuard := tokenPoll, guardEnforced
	tokenPoll = 10 * time.Millisecond
	guardEnforced = func(context.Context, *target, []byte, *config.ClusterConfig, time.Duration, io.Writer) error {
		return nil
	}
	origAs := guardEnforcedAs
	guardEnforcedAs = func(context.Context, *target, string, []string, *config.ClusterConfig, time.Duration, io.Writer) error {
		return nil
	}
	t.Cleanup(func() { ghRunner, tokenPoll, guardEnforced, guardEnforcedAs = orig, origPoll, origGuard, origAs })
}

// withFakeManagementInterceptor is withFakeManagement with interceptors.
func withFakeManagementInterceptor(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) {
	t.Helper()
	base := withFakeManagement(t, objs...)
	wrapped := interceptor.NewClient(base.(client.WithWatch), funcs)
	connectManagement = func([]byte) (client.Client, error) { return wrapped, nil }
}

func tokenSecret(filled bool) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ciaccess.AccessNamespace, Name: ciaccess.TokenSecret}}
	if filled {
		s.Data = map[string][]byte{"ca.crt": []byte("CA-DATA"), "token": []byte(testToken)}
	}
	return s
}

var initArgs = []string{"ci", "init", "--management", exMgmt, "-f", exMgmt, "-f", exWorkload,
	"--management-kubeconfig", "/m.kubeconfig", "--repo", "org/gitops", "--env", "deploy", "--secret", "MGMT_KUBECONFIG"}

func TestCIInitAppliesAndStoresWithoutPrinting(t *testing.T) {
	// The management cluster manages itself: its Cluster's endpoint is the
	// management API server.
	c := withFakeManagement(t, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(true))
	g := &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":false,"custom_branch_policies":true}}`}
	withFakeGH(t, g)

	out, errOut, err := run(t, append(initArgs, "--yes")...)
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if strings.Contains(out+errOut, testToken) {
		t.Fatal("the token must never be printed")
	}
	for _, obj := range []client.Object{&rbacv1.Role{}, &admissionv1.ValidatingAdmissionPolicy{}} {
		key := client.ObjectKey{Namespace: "demo", Name: ciaccess.ServiceAccount}
		if _, ok := obj.(*admissionv1.ValidatingAdmissionPolicy); ok {
			key = client.ObjectKey{Name: ciaccess.PolicyName}
		}
		if err := c.Get(t.Context(), key, obj); err != nil {
			t.Errorf("not applied: %T %v", obj, err)
		}
	}
	last := g.calls[len(g.calls)-1]
	if strings.Join(last, " ") != "secret set MGMT_KUBECONFIG --env deploy --repo org/gitops" {
		t.Errorf("gh call = %v: the secret must arrive on stdin, never as an argument", last)
	}
	kc, err := clientcmd.Load(g.stdin["secret"])
	if err != nil {
		t.Fatal(err)
	}
	ctx := kc.Contexts[kc.CurrentContext]
	if kc.Clusters[ctx.Cluster].Server != "https://192.168.15.11:6443" || kc.AuthInfos[ctx.AuthInfo].Token != testToken ||
		string(kc.Clusters[ctx.Cluster].CertificateAuthorityData) != "CA-DATA" {
		t.Errorf("stored kubeconfig: %+v", kc.Clusters[ctx.Cluster])
	}
	if !strings.Contains(out, "Network") || !strings.Contains(out, "has a branch policy") {
		t.Errorf("checklist:\n%s", out)
	}
}

func TestCIInitServerOverrideAndMissingBranchPolicy(t *testing.T) {
	withFakeManagement(t, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(true))
	g := &fakeGH{env: `{"deployment_branch_policy":null}`}
	withFakeGH(t, g)
	out, errOut, err := run(t, append(initArgs, "--yes", "--allow-any-branch", "--server", "https://mgmt.ci.example:6443")...)
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	kc, _ := clientcmd.Load(g.stdin["secret"])
	if s := kc.Clusters[kc.Contexts[kc.CurrentContext].Cluster].Server; s != "https://mgmt.ci.example:6443" {
		t.Errorf("server = %s", s)
	}
	if !strings.Contains(out, "NO BRANCH POLICY") {
		t.Errorf("a missing branch policy must be called out:\n%s", out)
	}
}

func TestCIInitRefusesAnEnvironmentAnyBranchCanUse(t *testing.T) {
	for _, env := range []string{`{"deployment_branch_policy":null}`, `{"deployment_branch_policy":{"protected_branches":false,"custom_branch_policies":false}}`} {
		c := withFakeManagement(t, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(true))
		g := &fakeGH{env: env}
		withFakeGH(t, g)
		_, _, err := run(t, append(initArgs, "--yes")...)
		if err == nil || !strings.Contains(err.Error(), "no branch policy") || !strings.Contains(err.Error(), "Nothing was applied") {
			t.Fatalf("%s: got %v", env, err)
		}
		var vap admissionv1.ValidatingAdmissionPolicy
		if err := c.Get(t.Context(), client.ObjectKey{Name: ciaccess.PolicyName}, &vap); err == nil {
			t.Error("nothing may be applied")
		}
		if len(g.calls) != 1 {
			t.Errorf("only the environment may be read: %v", g.calls)
		}
	}
}

func TestCIInitNeedsTheManagementClusterAmongTheFiles(t *testing.T) {
	withFakeManagement(t, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(true))
	withFakeGH(t, &fakeGH{env: `{}`})
	args := []string{"ci", "init", "--management", exMgmt, "-f", exWorkload,
		"--management-kubeconfig", "/m.kubeconfig", "--repo", "org/gitops", "--env", "deploy", "--secret", "S", "--yes"}
	if _, _, err := run(t, args...); err == nil || !strings.Contains(err.Error(), "with -f too") {
		t.Fatalf("got %v", err)
	}
}

// init applies exactly the listed objects, in order: the policy first, and
// no Namespace the prompt did not show.
func TestCIInitAppliesInTheListedOrder(t *testing.T) {
	var applied []string
	withFakeManagementInterceptor(t, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			var m struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			}
			b, _ := json.Marshal(obj)
			_ = json.Unmarshal(b, &m)
			applied = append(applied, m.Kind+"/"+m.Metadata.Name)
			return c.Apply(ctx, obj, opts...)
		},
	}, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(true))
	withFakeGH(t, &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`})
	if _, errOut, err := run(t, append(initArgs, "--yes")...); err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	// Namespaces, then the bindings shrunk to subjects already bound (none
	// on a fresh install), then the policy before any binding that adds a
	// subject.
	want := []string{"Namespace/hydra-ci-access", "Namespace/default", "Namespace/demo",
		"RoleBinding/hydra-ci", "RoleBinding/hydra-ci", "ClusterRoleBinding/hydra-ci",
		"ValidatingAdmissionPolicy/hydra-ci-guard", "ValidatingAdmissionPolicyBinding/hydra-ci-guard"}
	if len(applied) < len(want) || strings.Join(applied[:len(want)], ",") != strings.Join(want, ",") {
		t.Errorf("applied = %v", applied)
	}
}

func TestCIInitRefusesBeforeApplying(t *testing.T) {
	for name, tc := range map[string]struct {
		seed    []client.Object
		gh      fakeGH
		confirm string
		extra   []string
		want    string
	}{
		"environment missing": {
			seed: []client.Object{capiCluster("default", "hydra-mgmt", "mgmt.example", 6443)},
			gh:   fakeGH{envErr: errors.New("HTTP 404")}, extra: []string{"--yes"}, want: "nothing was applied",
		},
		"not the management cluster": {
			seed: []client.Object{capiCluster("default", "hydra-mgmt", "10.9.9.9", 6443)},
			gh:   fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`}, extra: []string{"--yes"}, want: "is not that cluster",
		},
		"no such cluster": {
			gh: fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`}, extra: []string{"--yes"}, want: "holds no Cluster default/hydra-mgmt",
		},
		"not confirmed": {
			seed: []client.Object{capiCluster("default", "hydra-mgmt", "mgmt.example", 6443)},
			gh:   fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`}, confirm: "no\n", want: "not confirmed",
		},
		"bad repo": {
			gh: fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`}, extra: []string{"--yes", "--repo", "justname"}, want: "owner/name",
		},
		"http server": {
			gh: fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`}, extra: []string{"--yes", "--server", "http://x:6443"}, want: "https://",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := withFakeManagement(t, tc.seed...)
			g := tc.gh
			withFakeGH(t, &g)
			origIn := confirmIn
			confirmIn = strings.NewReader(tc.confirm)
			t.Cleanup(func() { confirmIn = origIn })

			_, _, err := run(t, append(initArgs, tc.extra...)...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			var role rbacv1.Role
			if err := c.Get(t.Context(), client.ObjectKey{Namespace: "demo", Name: ciaccess.ServiceAccount}, &role); err == nil {
				t.Error("nothing may be applied")
			}
			for _, call := range g.calls {
				if call[0] == "secret" {
					t.Error("no secret may be stored")
				}
			}
		})
	}
}

func TestCIInitWarnsAboutStaleRoles(t *testing.T) {
	stale := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: "old-team", Name: ciaccess.ServiceAccount}}
	unrelated := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: "old-team", Name: "someone-else"}}
	c := withFakeManagement(t, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(true), stale, unrelated)
	withFakeGH(t, &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`})
	_, errOut, err := run(t, append(initArgs, "--yes")...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut, "old-team/hydra-ci still grant CI rights") || !strings.Contains(errOut, "kubectl --kubeconfig /m.kubeconfig -n old-team delete role,rolebinding hydra-ci") {
		t.Errorf("stale Role not reported:\n%s", errOut)
	}
	if strings.Contains(errOut, "someone-else") || strings.Contains(errOut, "demo/hydra-ci still") {
		t.Errorf("only CI Roles outside the render are stale:\n%s", errOut)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(stale), &rbacv1.Role{}); err != nil {
		t.Error("init only warns; deleting is the person's call")
	}
}

func TestCIInitExplainsAConflict(t *testing.T) {
	withFakeManagementInterceptor(t, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if b, _ := json.Marshal(obj); !strings.Contains(string(b), `"kind":"ValidatingAdmissionPolicy"`) {
				return c.Apply(ctx, obj, opts...)
			}
			return apierrors.NewConflict(schema.GroupResource{Resource: "validatingadmissionpolicies"}, "hydra-ci-guard", errors.New("conflict with kubectl-client-side-apply"))
		},
	}, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443))
	withFakeGH(t, &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`})
	_, _, err := run(t, append(initArgs, "--yes")...)
	if err == nil || !strings.Contains(err.Error(), "earlier `kubectl apply`") || !strings.Contains(err.Error(), "applying ValidatingAdmissionPolicy hydra-ci-guard") {
		t.Fatalf("got %v", err)
	}
}

func TestCIInitStoresNothingUntilTheGuardIsEnforced(t *testing.T) {
	withFakeManagement(t, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(true))
	g := &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`}
	withFakeGH(t, g)
	var gotToken string
	guardEnforced = func(_ context.Context, _ *target, token []byte, _ *config.ClusterConfig, _ time.Duration, _ io.Writer) error {
		gotToken = string(token)
		return errors.New("hydra-ci-guard was not enforced")
	}
	if _, _, err := run(t, append(initArgs, "--yes")...); err == nil || !strings.Contains(err.Error(), "not enforced") {
		t.Fatalf("got %v", err)
	}
	if gotToken != testToken {
		t.Error("the guard must be probed with the CI identity's own token")
	}
	for _, call := range g.calls {
		if call[0] == "secret" {
			t.Error("no secret may be stored before the guard is enforced")
		}
	}
}

func TestProbeGuard(t *testing.T) {
	origPoll := tokenPoll
	tokenPoll = 5 * time.Millisecond
	t.Cleanup(func() { tokenPoll = origPoll })
	live := capiCluster("default", "hydra-mgmt", "mgmt.example", 6443)
	live.SetResourceVersion("42")
	live.SetUID("u-1")
	_ = unstructured.SetNestedField(live.Object, map[string]any{"phase": "Provisioned"}, "status")
	probe := probeCopy(live)
	if probe.GetResourceVersion() != "" || probe.GetUID() != "" || probe.Object["status"] != nil {
		t.Fatalf("the copy must carry nothing the server owns: %v", probe.Object)
	}
	if h, _, _ := unstructured.NestedString(probe.Object, "spec", "controlPlaneEndpoint", "host"); h != "mgmt.example" || probe.GetLabels()["hydra.io/cluster"] != "hydra-mgmt" {
		t.Fatalf("the copy must keep spec and labels, so the CRD schema and webhook accept it: %v", probe.Object)
	}

	denied := apierrors.NewInvalid(schema.GroupKind{Group: "cluster.x-k8s.io", Kind: "Cluster"}, "hydra-mgmt", nil)
	denied.ErrStatus.Message = "ValidatingAdmissionPolicy 'hydra-ci-guard' with binding 'hydra-ci-guard' denied request"
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "clusters"}, "x", errors.New("rbac"))
	exists := apierrors.NewAlreadyExists(schema.GroupResource{Group: "cluster.x-k8s.io", Resource: "clusters"}, "hydra-mgmt")
	for name, tc := range map[string]struct {
		replies []error
		want    string
		deleted bool
		noUID   bool
	}{
		"enforced at once":        {replies: []error{denied}},
		"enforced after a moment": {replies: []error{exists, exists, denied}},
		"never enforced":          {replies: []error{exists}, want: "was not enforced within"},
		"the write went through":  {replies: []error{nil}, want: "is not enforced", deleted: true},
		"created, but no uid":     {replies: []error{nil}, want: "is not enforced", noUID: true},
		"rbac not yet":            {replies: []error{forbidden, forbidden, denied}},
		"rbac never":              {replies: []error{forbidden}, want: "still refused by RBAC"},
		"rbac then policy slow":   {replies: []error{forbidden, exists}, want: "was not enforced within"},
		"another error":           {replies: []error{apierrors.NewBadRequest("no")}, want: "checking that hydra-ci-guard is enforced"},
	} {
		t.Run(name, func(t *testing.T) {
			calls, deletes := 0, 0
			s := runtime.NewScheme()
			ci := interceptor.NewClient(fake.NewClientBuilder().WithScheme(s).Build(), interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					r := tc.replies[min(calls, len(tc.replies)-1)]
					calls++
					if r == nil && !tc.noUID {
						obj.SetUID("created-uid")
					}
					return r
				},
			})
			admin := interceptor.NewClient(fake.NewClientBuilder().WithScheme(s).Build(), interceptor.Funcs{
				Delete: func(_ context.Context, _ client.WithWatch, _ client.Object, opts ...client.DeleteOption) error {
					deletes++
					do := &client.DeleteOptions{}
					do.ApplyOptions(opts)
					if do.Preconditions == nil || do.Preconditions.UID == nil || *do.Preconditions.UID != "created-uid" {
						t.Errorf("delete must be bound to the created object's UID: %+v", do.Preconditions)
					}
					return nil
				},
			})
			err := probeGuard(t.Context(), ci, admin, probe, 100*time.Millisecond, io.Discard)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("want %q, got %v", tc.want, err)
			}
			if (deletes > 0) != tc.deleted {
				t.Errorf("deletes = %d", deletes)
			}
		})
	}
}

func TestCIInitNeedsItsFlags(t *testing.T) {
	_, _, err := run(t, "ci", "init", "--management", exMgmt, "-f", exMgmt)
	if err == nil || !strings.Contains(err.Error(), "--management-kubeconfig, --repo, --env, --secret required") {
		t.Errorf("got %v", err)
	}
}

func TestCIInitWaitsForTheToken(t *testing.T) {
	withFakeManagement(t, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(false))
	g := &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`}
	withFakeGH(t, g)
	_, _, err := run(t, append(initArgs, "--yes", "--timeout", "50ms")...)
	if err == nil || !strings.Contains(err.Error(), "was not filled in") {
		t.Fatalf("got %v", err)
	}
	for _, call := range g.calls {
		if call[0] == "secret" {
			t.Error("no secret may be stored without a token")
		}
	}
}

func TestCIInitReportsAFailedStore(t *testing.T) {
	withFakeManagement(t, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(true))
	withFakeGH(t, &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`, setErr: errors.New("HTTP 403")})
	_, errOut, err := run(t, append(initArgs, "--yes")...)
	if err == nil || !strings.Contains(err.Error(), "rerun init") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error()+errOut, testToken) {
		t.Error("the token must never be printed")
	}
}

// Through --bastion, the printed command's kubeconfig is not routable from
// here once the tunnel is closed: the warning says so.
func TestStaleRoleWarningIsBastionAware(t *testing.T) {
	stale := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: "old-team", Name: ciaccess.ServiceAccount}}
	c := withFakeManagement(t, stale)
	for _, tun := range []tunnel{nil, &fakeTunnel{done: make(chan struct{})}} {
		var out strings.Builder
		tg := &target{m: &cluster.Manager{C: c}, path: "/m.kubeconfig", tunnel: tun}
		warnStaleRoles(t.Context(), tg, nil, &out)
		if got := strings.Contains(out.String(), "--bastion"); got != (tun != nil) {
			t.Errorf("tunnel %v: bastion note = %v\n%s", tun != nil, got, out.String())
		}
	}
}

// A management cluster that trusts GitHub's OIDC tokens, as the example does.
const exOIDC = "../../examples/management-ci-oidc.yaml"

const exUser = "github:repo:example-org/gitops:environment:deploy"

func TestCIRenderWithATokenUser(t *testing.T) {
	out, _, err := run(t, "ci", "render", "--management", exOIDC, "-f", exOIDC, "--user", exUser, "--no-service-account")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "kind: ServiceAccount\n") || !strings.Contains(out, "kind: User") || !strings.Contains(out, "request.userInfo.username == '"+exUser+"'") {
		t.Errorf("render:\n%s", out)
	}
	if _, _, err := run(t, "ci", "render", "--management", exMgmt, "-f", exMgmt, "--user", exUser); err == nil || !strings.Contains(err.Error(), "trusts no token issuer") {
		t.Errorf("a management cluster without an authenticator: got %v", err)
	}
}

// Token users only: no ServiceAccount token waited for or stored, the guard
// proven for the user, and a kubeconfig without a credential written.
func TestCIInitWithATokenUserWritesAKubeconfigAndStoresNothing(t *testing.T) {
	withFakeManagement(t, capiCluster("default", "mgmt", "mgmt.example", 6443))
	// CI's kubeconfig takes its CA from the management kubeconfig.
	withCA := strings.Replace(testKubeconfig, `server: "https://mgmt.example:6443"`,
		`server: "https://mgmt.example:6443", certificate-authority-data: "`+base64.StdEncoding.EncodeToString([]byte("THE-CA"))+`"`, 1)
	managementTarget = func(string, string) ([]byte, string, error) { return []byte(withCA), "test-mgmt", nil }
	g := &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`}
	withFakeGH(t, g)
	var probed []string
	guardEnforcedAs = func(ctx context.Context, tg *target, user string, groups []string, _ *config.ClusterConfig, _ time.Duration, _ io.Writer) error {
		// Before binding, the user has no rights yet: no live binding names it.
		var rb rbacv1.RoleBinding
		bound := false
		if tg.m.C.Get(ctx, client.ObjectKey{Namespace: "default", Name: ciaccess.ServiceAccount}, &rb) == nil {
			for _, sub := range rb.Subjects {
				bound = bound || sub.Name == user
			}
		}
		probed = append(probed, fmt.Sprintf("%s%v bound=%v", user, groups, bound))
		return nil
	}
	tokenProbe := false
	guardEnforced = func(context.Context, *target, []byte, *config.ClusterConfig, time.Duration, io.Writer) error {
		tokenProbe = true
		return nil
	}
	kcPath := filepath.Join(t.TempDir(), "mgmt.kubeconfig")
	out, errOut, err := run(t, "ci", "init", "--management", exOIDC, "-f", exOIDC, "--user", exUser, "--no-service-account",
		"--management-kubeconfig", "/m.kubeconfig", "--repo", "org/gitops", "--env", "deploy", "--kubeconfig-out", kcPath, "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	want := exUser + "[system:masters system:authenticated] bound=false," + exUser + "[system:authenticated] bound=true"
	if strings.Join(probed, ",") != want || tokenProbe {
		t.Errorf("probed users %v, token probe %v", probed, tokenProbe)
	}
	for _, call := range g.calls {
		if call[0] == "secret" {
			t.Error("no secret may be stored for a token user")
		}
	}
	kc, err := clientcmd.LoadFromFile(kcPath)
	if err != nil {
		t.Fatal(err)
	}
	u := kc.AuthInfos[kc.Contexts[kc.CurrentContext].AuthInfo]
	if u.Token != "" || u.Exec == nil || strings.Join(u.Exec.Args, " ") != "ci token --audience hydra:mgmt" {
		t.Errorf("kubeconfig user = %+v", u)
	}
	cl := kc.Clusters[kc.Contexts[kc.CurrentContext].Cluster]
	if cl.Server != "https://192.0.2.10:6443" || string(cl.CertificateAuthorityData) != "THE-CA" {
		t.Errorf("cluster = %s, CA %q", cl.Server, cl.CertificateAuthorityData)
	}
	if !strings.Contains(out, "first run is the proof of the token path") {
		t.Errorf("checklist:\n%s", out)
	}
}

func TestCIInitTokenUserNeedsAKubeconfigPath(t *testing.T) {
	_, _, err := run(t, "ci", "init", "--management", exOIDC, "-f", exOIDC, "--user", exUser, "--no-service-account",
		"--management-kubeconfig", "/m", "--repo", "o/r", "--env", "e")
	if err == nil || !strings.Contains(err.Error(), "--kubeconfig-out required") {
		t.Errorf("got %v", err)
	}
}

func TestCITokenPrintsAnExecCredential(t *testing.T) {
	exp := time.Now().Add(5 * time.Minute).Unix()
	payload, _ := json.Marshal(map[string]any{"exp": exp})
	tok := "h." + base64.RawURLEncoding.EncodeToString(payload) + ".s"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("audience") != "hydra:mgmt" || r.Header.Get("Authorization") != "Bearer rt" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"value":"` + tok + `"}`))
	}))
	defer srv.Close()
	orig := tokenHTTPClient
	tokenHTTPClient = srv.Client()
	t.Cleanup(func() { tokenHTTPClient = orig })
	t.Setenv(ciaccess.EnvTokenRequestURL, srv.URL+"/?x=1")
	t.Setenv(ciaccess.EnvTokenRequestToken, "rt")
	out, _, err := run(t, "ci", "token", "--audience", "hydra:mgmt")
	if err != nil {
		t.Fatal(err)
	}
	var cred struct {
		Kind   string
		Status struct{ Token string }
	}
	if err := json.Unmarshal([]byte(out), &cred); err != nil || cred.Kind != "ExecCredential" || cred.Status.Token != tok {
		t.Errorf("out=%s err=%v", out, err)
	}
}

// If the guard is not proven for a token user, its rights are never bound.
func TestCIInitBindsNoTokenUserWhoseGuardIsUnproven(t *testing.T) {
	c := withFakeManagement(t, capiCluster("default", "mgmt", "mgmt.example", 6443))
	withFakeGH(t, &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`})
	guardEnforcedAs = func(context.Context, *target, string, []string, *config.ClusterConfig, time.Duration, io.Writer) error {
		return errors.New("hydra-ci-guard was not enforced")
	}
	_, _, err := run(t, "ci", "init", "--management", exOIDC, "-f", exOIDC, "--user", exUser, "--no-service-account",
		"--management-kubeconfig", "/m", "--repo", "o/r", "--env", "deploy", "--kubeconfig-out", filepath.Join(t.TempDir(), "k"), "--yes")
	if err == nil || !strings.Contains(err.Error(), "the user's rights were not bound") {
		t.Fatalf("got %v", err)
	}
	var rb rbacv1.RoleBinding
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: ciaccess.ServiceAccount}, &rb); err == nil && len(rb.Subjects) > 0 {
		t.Errorf("no subject may be bound before the guard is proven: %v", rb.Subjects)
	}
	var vap admissionv1.ValidatingAdmissionPolicy
	if err := c.Get(t.Context(), client.ObjectKey{Name: ciaccess.PolicyName}, &vap); err != nil {
		t.Error("the policy itself is applied first")
	}
}

// Moving to --no-service-account leaves the old ServiceAccount, whose token
// still authenticates: init says so.
func TestCIInitWarnsAboutTheOldServiceAccount(t *testing.T) {
	withFakeManagement(t, capiCluster("default", "mgmt", "mgmt.example", 6443),
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ciaccess.AccessNamespace, Name: ciaccess.ServiceAccount}})
	withCA := strings.Replace(testKubeconfig, `server: "https://mgmt.example:6443"`,
		`server: "https://mgmt.example:6443", certificate-authority-data: "`+base64.StdEncoding.EncodeToString([]byte("CA"))+`"`, 1)
	managementTarget = func(string, string) ([]byte, string, error) { return []byte(withCA), "test-mgmt", nil }
	withFakeGH(t, &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`})
	_, errOut, err := run(t, "ci", "init", "--management", exOIDC, "-f", exOIDC, "--user", exUser, "--no-service-account",
		"--management-kubeconfig", "/m.kubeconfig", "--repo", "o/r", "--env", "deploy", "--kubeconfig-out", filepath.Join(t.TempDir(), "k"), "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if !strings.Contains(errOut, "the token still authenticates") || !strings.Contains(errOut, "delete namespace hydra-ci-access") {
		t.Errorf("no warning about the old ServiceAccount:\n%s", errOut)
	}
}

// An identity a render drops loses its rights before the policy stops
// matching it: the bindings shrink first.
func TestCIInitRemovesAnIdentityBeforeNarrowingThePolicy(t *testing.T) {
	saSubject := rbacv1.Subject{Kind: "ServiceAccount", Name: ciaccess.ServiceAccount, Namespace: ciaccess.AccessNamespace}
	live := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: ciaccess.ServiceAccount},
		RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: ciaccess.ServiceAccount}, Subjects: []rbacv1.Subject{saSubject}}
	var order []string
	withFakeManagementInterceptor(t, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			b, _ := json.Marshal(obj)
			var m struct {
				Kind     string
				Metadata struct{ Name string }
				Subjects []map[string]any
			}
			_ = json.Unmarshal(b, &m)
			if m.Kind == "RoleBinding" || (m.Kind == "ValidatingAdmissionPolicy" && m.Metadata.Name == ciaccess.PolicyName) {
				order = append(order, fmt.Sprintf("%s/%d", m.Kind, len(m.Subjects)))
			}
			return c.Apply(ctx, obj, opts...)
		},
	}, capiCluster("default", "mgmt", "mgmt.example", 6443), live)
	withCA := strings.Replace(testKubeconfig, `server: "https://mgmt.example:6443"`,
		`server: "https://mgmt.example:6443", certificate-authority-data: "`+base64.StdEncoding.EncodeToString([]byte("CA"))+`"`, 1)
	managementTarget = func(string, string) ([]byte, string, error) { return []byte(withCA), "test-mgmt", nil }
	withFakeGH(t, &fakeGH{env: `{"deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}`})
	_, errOut, err := run(t, "ci", "init", "--management", exOIDC, "-f", exOIDC, "--user", exUser, "--no-service-account",
		"--management-kubeconfig", "/m", "--repo", "o/r", "--env", "deploy", "--kubeconfig-out", filepath.Join(t.TempDir(), "k"), "--yes",
		"--force-conflicts") // the seeded binding has the fake client's field manager, not init's
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	// The ServiceAccount is dropped: first a binding with no subject (it is
	// not rendered; the user is not bound yet), then the policy, then the user.
	if strings.Join(order, ",") != "RoleBinding/0,ValidatingAdmissionPolicy/0,RoleBinding/1" {
		t.Errorf("apply order = %v", order)
	}
}

func TestCIInitRefusesAUserOfAnotherEnvironment(t *testing.T) {
	withFakeManagement(t, capiCluster("default", "mgmt", "mgmt.example", 6443))
	withFakeGH(t, &fakeGH{env: `{}`})
	for _, user := range []string{"github:repo:example-org/gitops:pull_request", "github:repo:example-org/gitops:environment:deploy-prod"} {
		_, _, err := run(t, "ci", "init", "--management", exOIDC, "-f", exOIDC, "--user", user, "--no-service-account",
			"--management-kubeconfig", "/m", "--repo", "o/r", "--env", "deploy", "--kubeconfig-out", filepath.Join(t.TempDir(), "k"), "--yes")
		if err == nil || !strings.Contains(err.Error(), "is not a job of environment deploy") {
			t.Errorf("%s: got %v", user, err)
		}
	}
}

func TestCIAudience(t *testing.T) {
	mgOIDC, err := config.Load(exOIDC)
	if err != nil {
		t.Fatal(err)
	}
	mgPlain, err := config.Load(exMgmt)
	if err != nil {
		t.Fatal(err)
	}
	other, err := config.Parse([]byte(strings.Replace(mustRead(t, exOIDC), "https://token.actions.githubusercontent.com", "https://issuer.example", 1)))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		o    ciInitOptions
		in   ciInputs
		mg   *config.ClusterConfig
		want string
	}{
		"default":    {in: ciInputs{users: []string{exUser}}, mg: mgOIDC, want: "hydra:mgmt"},
		"given":      {o: ciInitOptions{audience: "hydra:mgmt"}, in: ciInputs{users: []string{exUser}}, mg: mgOIDC, want: "hydra:mgmt"},
		"not listed": {o: ciInitOptions{audience: "other"}, in: ciInputs{users: []string{exUser}}, mg: mgOIDC, want: "!not one of"},
		"no issuer":  {in: ciInputs{users: []string{exUser}}, mg: mgPlain, want: "!trust a token issuer"},
		"no match":   {in: ciInputs{users: []string{"gitlab:x"}}, mg: mgOIDC, want: "!matches no authenticator"},
		"not github": {in: ciInputs{users: []string{exUser}}, mg: other, want: "!GitHub Actions' tokens"},
		"no users":   {mg: mgOIDC, want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ciAudience(&tc.o, &tc.in, tc.mg)
			switch {
			case strings.HasPrefix(tc.want, "!"):
				if err == nil || !strings.Contains(err.Error(), tc.want[1:]) {
					t.Errorf("want error %q, got %q, %v", tc.want[1:], got, err)
				}
			case err != nil || got != tc.want:
				t.Errorf("want %q, got %q, %v", tc.want, got, err)
			}
		})
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
