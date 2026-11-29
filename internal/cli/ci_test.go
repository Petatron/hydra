package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Petatron/hydra/internal/ciaccess"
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
	guardEnforced = func(context.Context, *target, []byte, *config.ClusterConfig, time.Duration) error { return nil }
	t.Cleanup(func() { ghRunner, tokenPoll, guardEnforced = orig, origPoll, origGuard })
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
	out, errOut, err := run(t, append(initArgs, "--yes", "--server", "https://mgmt.ci.example:6443")...)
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
			gh:   fakeGH{env: `{}`}, extra: []string{"--yes"}, want: "is not that cluster",
		},
		"no such cluster": {
			gh: fakeGH{env: `{}`}, extra: []string{"--yes"}, want: "holds no Cluster default/hydra-mgmt",
		},
		"not confirmed": {
			seed: []client.Object{capiCluster("default", "hydra-mgmt", "mgmt.example", 6443)},
			gh:   fakeGH{env: `{}`}, confirm: "no\n", want: "not confirmed",
		},
		"bad repo": {
			gh: fakeGH{env: `{}`}, extra: []string{"--yes", "--repo", "justname"}, want: "owner/name",
		},
		"http server": {
			gh: fakeGH{env: `{}`}, extra: []string{"--yes", "--server", "http://x:6443"}, want: "https://",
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
	withFakeGH(t, &fakeGH{env: `{}`})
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
	withFakeGH(t, &fakeGH{env: `{}`})
	_, _, err := run(t, append(initArgs, "--yes")...)
	if err == nil || !strings.Contains(err.Error(), "earlier `kubectl apply`") || !strings.Contains(err.Error(), "applying ValidatingAdmissionPolicy /hydra-ci-guard") {
		t.Fatalf("got %v", err)
	}
}

func TestCIInitStoresNothingUntilTheGuardIsEnforced(t *testing.T) {
	withFakeManagement(t, capiCluster("default", "hydra-mgmt", "mgmt.example", 6443), tokenSecret(true))
	g := &fakeGH{env: `{}`}
	withFakeGH(t, g)
	var gotToken string
	guardEnforced = func(_ context.Context, _ *target, token []byte, _ *config.ClusterConfig, _ time.Duration) error {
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
	mg, err := config.Load(exMgmt)
	if err != nil {
		t.Fatal(err)
	}
	denied := apierrors.NewInvalid(schema.GroupKind{Group: "cluster.x-k8s.io", Kind: "Cluster"}, "hydra-mgmt", nil)
	denied.ErrStatus.Message = "ValidatingAdmissionPolicy 'hydra-ci-guard' with binding 'hydra-ci-guard' denied request"
	exists := apierrors.NewAlreadyExists(schema.GroupResource{Group: "cluster.x-k8s.io", Resource: "clusters"}, "hydra-mgmt")
	for name, tc := range map[string]struct {
		replies []error
		want    string
	}{
		"enforced at once":        {[]error{denied}, ""},
		"enforced after a moment": {[]error{exists, exists, denied}, ""},
		"never enforced":          {[]error{exists}, "was not enforced within"},
		"the write went through":  {[]error{nil}, "is not enforced"},
		"another error":           {[]error{apierrors.NewForbidden(schema.GroupResource{Resource: "clusters"}, "x", errors.New("rbac"))}, "checking that hydra-ci-guard is enforced"},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			s := runtime.NewScheme()
			c := interceptor.NewClient(fake.NewClientBuilder().WithScheme(s).Build(), interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					r := tc.replies[min(calls, len(tc.replies)-1)]
					calls++
					return r
				},
			})
			err := probeGuard(t.Context(), c, mg, 100*time.Millisecond)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("want %q, got %v", tc.want, err)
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
	g := &fakeGH{env: `{}`}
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
	withFakeGH(t, &fakeGH{env: `{}`, setErr: errors.New("HTTP 403")})
	_, errOut, err := run(t, append(initArgs, "--yes")...)
	if err == nil || !strings.Contains(err.Error(), "rerun init") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error()+errOut, testToken) {
		t.Error("the token must never be printed")
	}
}
