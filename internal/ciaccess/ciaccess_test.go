package ciaccess

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"github.com/Petatron/hydra/internal/config"
)

var update = flag.Bool("update", false, "rewrite the golden file in testdata/")

func mustLoad(t *testing.T, path string) *config.ClusterConfig {
	t.Helper()
	c, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustParse(t *testing.T, doc string) *config.ClusterConfig {
	t.Helper()
	c, err := config.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const mgmtDoc = `apiVersion: hydra.io/v1alpha1
kind: ClusterConfig
metadata: {name: mgmt}
spec:
  storagePool: p
  image: {name: i}
  network: {controlPlaneEndpoint: "10.0.0.5:6443", bridges: [br0]}
`

// workload is a cluster named name in namespace ns, with extra spec lines.
func workload(t *testing.T, name, ns, extra string) *config.ClusterConfig {
	t.Helper()
	return mustParse(t, `apiVersion: hydra.io/v1alpha1
kind: ClusterConfig
metadata: {name: `+name+`, namespace: `+ns+`}
spec:
  storagePool: p
  image: {name: i}
  network: {controlPlaneEndpoint: 10.0.0.9, bridges: [br0]}
`+extra)
}

// objects parses rendered output into maps keyed "Kind namespace/name".
func objects(t *testing.T, manifest []byte) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for doc := range bytes.SplitSeq(manifest, []byte("\n---\n")) {
		var m map[string]any
		if err := yaml.Unmarshal(doc, &m); err != nil {
			t.Fatalf("rendered YAML does not parse: %v\n%s", err, doc)
		}
		if len(m) == 0 {
			continue
		}
		md := m["metadata"].(map[string]any)
		ns, _ := md["namespace"].(string)
		out[m["kind"].(string)+" "+ns+"/"+md["name"].(string)] = m
	}
	return out
}

// secretNames is the Role's Secret resourceNames, and whether it has a Secret
// rule at all.
func secretNames(t *testing.T, role map[string]any) ([]string, bool) {
	t.Helper()
	for _, r := range role["rules"].([]any) {
		rule := r.(map[string]any)
		if slices.Contains(rule["resources"].([]any), any("secrets")) {
			names, _ := rule["resourceNames"].([]any)
			s := make([]string, 0, len(names))
			for _, n := range names {
				s = append(s, n.(string))
			}
			return s, true
		}
	}
	return nil, false
}

func TestRenderExamplesGolden(t *testing.T) {
	mg := mustLoad(t, "../../examples/hydra-mgmt.yaml")
	got, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{
		mustLoad(t, "../../examples/hydra-mgmt.yaml"),
		mustLoad(t, "../../examples/workload-managed-network.yaml"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "examples.golden.yaml")
	if *update {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/ciaccess -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("output differs from %s; if intended, run go test ./internal/ciaccess -update and review the diff", golden)
	}
}

func TestRenderGrantsOnlyWorkloadSecrets(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	custom := workload(t, "wl1", "default", "  hypervisor: {address: h.example, credentialsSecretName: shared-pki}\n")
	plain := workload(t, "wl2", "default", "") // no hypervisor: the provider's own credentials
	other := workload(t, "wl3", "team-a", "  hypervisor: {address: h.example}\n")
	out, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg, custom, plain, other}})
	if err != nil {
		t.Fatal(err)
	}
	objs := objects(t, out)

	names, ok := secretNames(t, objs["Role default/hydra-ci"])
	if !ok || !slices.Equal(names, []string{"shared-pki", "wl1-kubeconfig", "wl2-kubeconfig"}) {
		t.Errorf("default Secrets = %v: want each workload's kubeconfig and named credentials, never mgmt's", names)
	}
	names, _ = secretNames(t, objs["Role team-a/hydra-ci"])
	if !slices.Equal(names, []string{"wl3-kubeconfig", "wl3-libvirt-pki"}) {
		t.Errorf("team-a Secrets = %v", names)
	}
	if _, ok := objs["RoleBinding team-a/hydra-ci"]; !ok {
		t.Error("each namespace needs its RoleBinding")
	}
	ns := objs["ClusterRole /hydra-ci"]["rules"].([]any)[0].(map[string]any)["resourceNames"]
	if !slices.Equal(ns.([]any), []any{"default", "team-a"}) {
		t.Errorf("namespaces = %v", ns)
	}
	if strings.Contains(string(out), "mgmt-kubeconfig") {
		t.Error("the management cluster's kubeconfig must never be granted")
	}
}

// An empty resourceNames grants every Secret in the namespace: a namespace
// holding only the management cluster must get no Secret rule at all.
func TestRenderNeverGrantsAllSecrets(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	out, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg, workload(t, "wl1", "team-a", "")}})
	if err != nil {
		t.Fatal(err)
	}
	objs := objects(t, out)
	if names, ok := secretNames(t, objs["Role default/hydra-ci"]); ok {
		t.Errorf("default holds only mgmt, yet has a Secret rule %v", names)
	}
	if strings.Contains(string(out), "resourceNames: []") {
		t.Error("an empty resourceNames list grants everything")
	}
}

// The guard comes first, so an apply that stops part way never leaves the
// identity with rights and no policy.
func TestRenderPutsThePolicyFirst(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	out, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg, workload(t, "wl1", "default", "")}})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for doc := range bytes.SplitSeq(out, []byte("\n---\n")) {
		var m map[string]any
		if err := yaml.Unmarshal(doc, &m); err == nil && len(m) > 0 {
			kinds = append(kinds, m["kind"].(string))
		}
	}
	// Both policies (the guard, then the autoscaler Machine fence) before
	// anything that grants a right.
	want := []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding", "Namespace", "Namespace"}
	if len(kinds) < len(want) || !slices.Equal(kinds[:len(want)], want) {
		t.Errorf("order = %v", kinds)
	}
}

// Left out of Clusters, the management cluster's namespace gets no rights,
// unless another cluster lives there; and its namespace is checked anyway.
func TestRenderGrantsTheManagementNamespaceOnlyWhenPlanned(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	out, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{workload(t, "wl1", "team-a", "")}})
	if err != nil {
		t.Fatal(err)
	}
	objs := objects(t, out)
	if _, ok := objs["Role default/hydra-ci"]; ok {
		t.Error("the management namespace must not be granted when mgmt is not planned")
	}
	ns := objs["ClusterRole /hydra-ci"]["rules"].([]any)[0].(map[string]any)["resourceNames"]
	if !slices.Equal(ns.([]any), []any{"team-a"}) {
		t.Errorf("namespaces = %v", ns)
	}
	for _, bad := range []string{"kube-system", AccessNamespace} {
		reserved := mustParse(t, strings.Replace(mgmtDoc, "{name: mgmt}", "{name: mgmt, namespace: "+bad+"}", 1))
		if _, err := Render(Input{Management: reserved, Clusters: []*config.ClusterConfig{workload(t, "wl1", "team-a", "")}}); err == nil || !strings.Contains(err.Error(), "never grants") {
			t.Errorf("management in %s, left out of Clusters: want a refusal, got %v", bad, err)
		}
	}
}

// A cluster in the management cluster's namespace would give CI write rights
// beside it: allowed only when the management cluster is planned too.
func TestRenderRefusesTheManagementNamespaceUnplanned(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	if _, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{workload(t, "wl1", "default", "")}}); err == nil || !strings.Contains(err.Error(), "without planning it") {
		t.Errorf("got %v", err)
	}
}

// The -f file for the management cluster must be the --management file, so
// the cluster CI plans is the one the policy protects.
func TestRenderRefusesADifferentManagementFile(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	other := mustParse(t, strings.Replace(mgmtDoc, `"10.0.0.5:6443"`, `"10.0.0.6:6443"`, 1))
	if _, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{other}}); err == nil || !strings.Contains(err.Error(), "differs from the --management file") {
		t.Errorf("got %v", err)
	}
	same := mustParse(t, mgmtDoc) // parsed again: equal content, not the same pointer
	if _, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{same}}); err != nil {
		t.Errorf("the same file loaded twice must be accepted: %v", err)
	}
}

func TestRenderTakesProtectedValuesFromManagement(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	out, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg, workload(t, "wl1", "default", "")}})
	if err != nil {
		t.Fatal(err)
	}
	vap := objects(t, out)["ValidatingAdmissionPolicy /hydra-ci-guard"]
	vars := map[string]string{}
	for _, v := range vap["spec"].(map[string]any)["variables"].([]any) {
		vm := v.(map[string]any)
		vars[vm["name"].(string)] = vm["expression"].(string)
	}
	if vars["protected"] != "'mgmt'" || vars["protectedEndpoint"] != "'10.0.0.5'" {
		t.Errorf("protected = %s, endpoint = %s: want mgmt's name, and its address without the port", vars["protected"], vars["protectedEndpoint"])
	}
	mc := vap["spec"].(map[string]any)["matchConditions"].([]any)[0].(map[string]any)["expression"]
	if mc != "request.userInfo.username == 'system:serviceaccount:hydra-ci-access:hydra-ci'" {
		t.Errorf("match condition = %v", mc)
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	a, b, c := workload(t, "wl1", "default", ""), workload(t, "wl2", "team-a", ""), workload(t, "wl3", "default", "")
	first, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{a, b, c, mg}})
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		again, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg, c, b, a}})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, again) {
			t.Fatal("output depends on input order or map iteration")
		}
	}
}

func TestRenderRefuses(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	// Hydra chooses the endpoint on a managed network: nothing to protect yet.
	noEndpoint := mustParse(t, strings.Replace(mgmtDoc, `{controlPlaneEndpoint: "10.0.0.5:6443", bridges: [br0]}`,
		`{bridges: [br0], managedNetwork: {name: n, subnet: 192.168.70.0/24, dhcpStart: 192.168.70.100, dhcpEnd: 192.168.70.200}}`, 1))
	sameNameOtherNS := mustParse(t, strings.Replace(mgmtDoc, "{name: mgmt}", "{name: mgmt, namespace: x}", 1))
	for name, tc := range map[string]struct {
		in   Input
		want string
	}{
		"no management":     {Input{Clusters: []*config.ClusterConfig{mg}}, "no management cluster"},
		"no clusters":       {Input{Management: mg}, "no clusters"},
		"no endpoint":       {Input{Management: noEndpoint, Clusters: []*config.ClusterConfig{mg}}, "no spec.network.controlPlaneEndpoint"},
		"management's name": {Input{Management: mg, Clusters: []*config.ClusterConfig{workload(t, "mgmt-tools", "default", "")}}, `names starting "mgmt-"`},
		"duplicate":         {Input{Management: mg, Clusters: []*config.ClusterConfig{workload(t, "wl1", "a", ""), workload(t, "wl1", "b", "")}}, "given twice"},
		"twice the same":    {Input{Management: mg, Clusters: []*config.ClusterConfig{mg, mg}}, "given twice"},
		"name, not ns":      {Input{Management: mg, Clusters: []*config.ClusterConfig{sameNameOtherNS}}, "not its namespace"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Render(tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestRenderRefusesTheManagementAddress(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	taker := mustParse(t, strings.Replace(strings.Replace(mgmtDoc, "{name: mgmt}", "{name: wl1}", 1), `"10.0.0.5:6443"`, "10.0.0.5", 1))
	if _, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{taker}}); err == nil || !strings.Contains(err.Error(), "management cluster's address") {
		t.Errorf("want a refusal, got %v", err)
	}
}

// A credentials Secret name comes from hydra.yaml: it must never widen what CI
// may read to the management cluster's Secrets or any kubeconfig.
func TestRenderRefusesCredentialsThatWidenTheGrant(t *testing.T) {
	mgWithPKI := mustParse(t, strings.Replace(mgmtDoc, "spec:\n", "spec:\n  hypervisor: {address: h.example, credentialsSecretName: site-pki}\n", 1))
	for name, cred := range map[string]string{
		"management's kubeconfig":      "mgmt-kubeconfig",
		"management's CA":              "mgmt-ca",
		"another cluster's kubeconfig": "wl9-kubeconfig",
		"management's credentials":     "site-pki",
	} {
		t.Run(name, func(t *testing.T) {
			wl := workload(t, "wl1", "default", "  hypervisor: {address: h.example, credentialsSecretName: "+cred+"}\n")
			if out, err := Render(Input{Management: mgWithPKI, Clusters: []*config.ClusterConfig{wl}}); err == nil || !strings.Contains(err.Error(), "cannot be granted") {
				t.Errorf("want a refusal, got %v\n%s", err, out)
			}
		})
	}
	// The same name in another namespace is a different Secret.
	other := workload(t, "wl1", "team-a", "  hypervisor: {address: h.example, credentialsSecretName: site-pki}\n")
	if _, err := Render(Input{Management: mgWithPKI, Clusters: []*config.ClusterConfig{other}}); err != nil {
		t.Errorf("site-pki in team-a is not the management cluster's: %v", err)
	}
}

func TestRenderRefusesReservedNamespaces(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	for _, ns := range []string{"kube-system", "kube-public", AccessNamespace} {
		if _, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{workload(t, "wl1", ns, "")}}); err == nil || !strings.Contains(err.Error(), "never grants") {
			t.Errorf("%s: want a refusal, got %v", ns, err)
		}
	}
}

func TestCELString(t *testing.T) {
	if s, err := celString("a.b-c"); err != nil || s != "'a.b-c'" {
		t.Errorf("got %s, %v", s, err)
	}
	for _, bad := range []string{"a'b", `a"b`, `a\b`, "a\nb"} {
		if _, err := celString(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestKubeconfig(t *testing.T) {
	kc, err := Kubeconfig("https://10.0.0.5:6443", map[string][]byte{"ca.crt": []byte("CA"), "token": []byte("T0K")})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := clientcmd.Load(kc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts[cfg.CurrentContext]
	cl, user := cfg.Clusters[ctx.Cluster], cfg.AuthInfos[ctx.AuthInfo]
	if cl.Server != "https://10.0.0.5:6443" || string(cl.CertificateAuthorityData) != "CA" || user.Token != "T0K" || cl.InsecureSkipTLSVerify {
		t.Errorf("kubeconfig = %+v %+v", cl, user)
	}
	if _, err := Kubeconfig("https://x:6443", map[string][]byte{"ca.crt": []byte("CA")}); err == nil {
		t.Error("a Secret without a token must be refused")
	}
}
