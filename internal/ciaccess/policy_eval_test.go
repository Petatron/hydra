package ciaccess

import (
	"context"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	celplugin "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/yaml"

	"github.com/Petatron/hydra/internal/config"
	"github.com/Petatron/hydra/internal/render"
)

// guard is the rendered hydra-ci-guard, compiled and evaluated by the API
// server's own admission CEL library, as a kind or lab API server would. It
// does not evaluate matchConstraints: a test sends only kinds the policy
// matches (TestGuardMatchesWhatItChecks keeps the two in step).
type guard struct {
	policy *admissionregistrationv1.ValidatingAdmissionPolicy
	v      validating.Validator
}

func compileGuard(t *testing.T, manifest []byte) *guard {
	t.Helper()
	var p *admissionregistrationv1.ValidatingAdmissionPolicy
	for doc := range strings.SplitSeq(string(manifest), "\n---\n") {
		var probe struct {
			Kind     string
			Metadata struct{ Name string }
		}
		if err := yaml.Unmarshal([]byte(doc), &probe); err != nil {
			t.Fatal(err)
		}
		if probe.Kind == "ValidatingAdmissionPolicy" && probe.Metadata.Name == PolicyName {
			p = &admissionregistrationv1.ValidatingAdmissionPolicy{}
			if err := yaml.UnmarshalStrict([]byte(doc), p); err != nil {
				t.Fatal(err)
			}
		}
	}
	if p == nil {
		t.Fatalf("no ValidatingAdmissionPolicy %s rendered", PolicyName)
	}
	env := environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion())
	c, err := celplugin.NewCompositedCompiler(env)
	if err != nil {
		t.Fatal(err)
	}
	opts := celplugin.OptionalVariableDeclarations{HasAuthorizer: true}
	vars := make([]celplugin.NamedExpressionAccessor, len(p.Spec.Variables))
	for i, v := range p.Spec.Variables {
		vars[i] = &validating.Variable{Name: v.Name, Expression: v.Expression}
	}
	c.CompileAndStoreVariables(vars, opts, environment.StoredExpressions)
	conds := make([]celplugin.ExpressionAccessor, len(p.Spec.MatchConditions))
	for i := range p.Spec.MatchConditions {
		conds[i] = (*matchconditions.MatchCondition)(&p.Spec.MatchConditions[i])
	}
	matcher := matchconditions.NewMatcher(c.CompileCondition(conds, opts, environment.StoredExpressions), p.Spec.FailurePolicy, "policy", "validate", p.Name)
	vals := make([]celplugin.ExpressionAccessor, len(p.Spec.Validations))
	for i, v := range p.Spec.Validations {
		vals[i] = &validating.ValidationCondition{Expression: v.Expression, Message: v.Message}
	}
	none := c.CompileCondition(nil, opts, environment.StoredExpressions)
	v := validating.NewValidator(c.CompileCondition(vals, opts, environment.StoredExpressions), matcher, none, none, p.Spec.FailurePolicy, nil)
	if err := v.CompileError(); err != nil {
		t.Fatal(err)
	}
	return &guard{policy: p, v: v}
}

// request is one admission request to the guard.
type request struct {
	op       admission.Operation
	user     string
	dryRun   bool
	obj, old map[string]any
	// gvk overrides the kind read from the object, as a request in
	// another version would carry.
	gvk *schema.GroupVersionKind
}

// admit evaluates r and returns "" when the guard admits it, otherwise the
// messages of the validations that refused it. A validation that errors
// (it would fail the request under failurePolicy Fail) fails the test.
func (g *guard) admit(t *testing.T, r request) string {
	t.Helper()
	if r.user == "" {
		r.user = Username()
	}
	src := r.obj
	if src == nil {
		src = r.old
	}
	u := &unstructured.Unstructured{Object: src}
	gvk := u.GroupVersionKind()
	if r.gvk != nil {
		gvk = *r.gvk
	}
	var obj, old runtime.Object
	if r.obj != nil {
		obj = &unstructured.Unstructured{Object: r.obj}
	}
	if r.old != nil {
		old = &unstructured.Unstructured{Object: r.old}
	}
	gvr := schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: strings.ToLower(gvk.Kind) + "s"}
	attr := admission.NewAttributesRecord(obj, old, gvk, u.GetNamespace(), u.GetName(), gvr, "", r.op, nil, r.dryRun, &user.DefaultInfo{Name: r.user})
	va := &admission.VersionedAttributes{
		Attributes:         attr,
		VersionedKind:      gvk,
		VersionedObject:    admission.NewLazyObject(obj),
		VersionedOldObject: admission.NewLazyObject(old),
	}
	res := g.v.Validate(context.Background(), gvr, va, nil, nil, celconfig.RuntimeCELCostBudget, nil)
	var denied []string
	for _, d := range res.Decisions {
		switch d.Evaluation {
		case validating.EvalError:
			t.Fatalf("%s %s %s: the guard errored: %s", r.op, gvk.Kind, u.GetName(), d.Message)
		case validating.EvalDeny:
			denied = append(denied, d.Message)
		}
	}
	return strings.Join(denied, "; ")
}

// mustAdmit and mustRefuse check one request; want is a substring of the
// refusal.
func (g *guard) mustAdmit(t *testing.T, what string, r request) {
	t.Helper()
	if msg := g.admit(t, r); msg != "" {
		t.Errorf("%s: refused: %s", what, msg)
	}
}

func (g *guard) mustRefuse(t *testing.T, what string, r request, want string) {
	t.Helper()
	msg := g.admit(t, r)
	if msg == "" {
		t.Errorf("%s: admitted, want refused (%s)", what, want)
	} else if !strings.Contains(msg, want) {
		t.Errorf("%s: refused with %q, want %q", what, msg, want)
	}
}

// guardFixture renders CI access for the example management cluster
// (planned), the managed-network example demo (no endpoint of its own) and wl,
// a cluster with a fixed endpoint, and returns the compiled guard and each
// workload's rendered objects.
func guardFixture(t *testing.T) (*guard, map[string][]map[string]any) {
	t.Helper()
	mg := mustLoad(t, "../../examples/hydra-mgmt.yaml")
	demo := mustLoad(t, "../../examples/workload-managed-network.yaml")
	wl := workload(t, "wl", "wl", "  hypervisor: {address: \"h.example:16514\"}\n")
	manifest, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg, demo, wl}})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]map[string]any{}
	for _, c := range []*config.ClusterConfig{demo, wl} {
		b, err := render.Render(c, render.Options{CLIVersion: "test"})
		if err != nil {
			t.Fatal(err)
		}
		for doc := range strings.SplitSeq(string(b), "\n---\n") {
			var m map[string]any
			if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
				t.Fatal(err)
			}
			if len(m) > 0 {
				out[c.Metadata.Name] = append(out[c.Metadata.Name], m)
			}
		}
	}
	return compileGuard(t, manifest), out
}

// guarded reports whether the guard's matchConstraints select m's kind.
func guarded(m map[string]any) bool {
	gvk := (&unstructured.Unstructured{Object: m}).GroupVersionKind()
	switch gvk.Kind {
	case "ServiceAccount", "Deployment", "Role", "RoleBinding":
		return true
	}
	return APIVersions[gvk.Group] != ""
}

// pick is a deep copy of the rendered object of kind whose name is name, or
// starts with name when name ends in "-".
func pick(t *testing.T, objs []map[string]any, kind, name string) map[string]any {
	t.Helper()
	for _, m := range objs {
		u := &unstructured.Unstructured{Object: m}
		if u.GetKind() == kind && (u.GetName() == name || strings.HasSuffix(name, "-") && strings.HasPrefix(u.GetName(), name)) {
			return runtime.DeepCopyJSON(m)
		}
	}
	t.Fatalf("no %s %s rendered", kind, name)
	return nil
}

func set(t *testing.T, m map[string]any, v any, path ...string) map[string]any {
	t.Helper()
	if err := unstructured.SetNestedField(m, runtime.DeepCopyJSONValue(v), path...); err != nil {
		t.Fatal(err)
	}
	return m
}

// namespaceObj is Namespace wl with labels and annotations.
func namespaceObj(labels, annotations map[string]any) map[string]any {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"})
	u.SetName("wl")
	u.Object["metadata"].(map[string]any)["labels"] = labels
	if annotations != nil {
		u.Object["metadata"].(map[string]any)["annotations"] = annotations
	}
	return u.Object
}

// TestGuardAdmitsWhatHydraRenders: everything apply writes for a listed
// cluster, created, re-applied and pruned, passes the guard, with an
// endpoint the provider or Cluster API filled in left as it is.
func TestGuardAdmitsWhatHydraRenders(t *testing.T) {
	g, rendered := guardFixture(t)
	for name, objs := range rendered {
		for _, m := range objs {
			if !guarded(m) {
				continue
			}
			what := name + ": " + m["kind"].(string) + " " + (&unstructured.Unstructured{Object: m}).GetName()
			g.mustAdmit(t, what+" create", request{op: admission.Create, obj: m})
			g.mustAdmit(t, what+" update", request{op: admission.Update, obj: m, old: m})
			g.mustAdmit(t, what+" delete", request{op: admission.Delete, old: m})
		}
	}
	// demo is on a managed network: the provider chooses its endpoint, and
	// Cluster API copies it to the Cluster. Re-applying keeps both.
	for _, kind := range []string{"HydraCluster", "Cluster"} {
		live := set(t, pick(t, rendered["demo"], kind, "demo"), "192.168.70.10", "spec", "controlPlaneEndpoint", "host")
		g.mustAdmit(t, "demo "+kind+" re-applied with its chosen endpoint", request{op: admission.Update, obj: live, old: live})
	}
	// wl's endpoint is its hydra.yaml's, on the Cluster too.
	g.mustAdmit(t, "wl Cluster with its endpoint", request{op: admission.Update,
		obj: set(t, pick(t, rendered["wl"], "Cluster", "wl"), "10.0.0.9", "spec", "controlPlaneEndpoint", "host"),
		old: pick(t, rendered["wl"], "Cluster", "wl")})
	// apply server-side applies a bare Namespace: nothing on it changes.
	ns := namespaceObj(map[string]any{"kubernetes.io/metadata.name": "wl"}, nil)
	g.mustAdmit(t, "Namespace wl applied", request{op: admission.Update, obj: ns, old: ns})
}

func TestGuardRefuses(t *testing.T) {
	g, r := guardFixture(t)
	const (
		notListed = "only of a cluster it deploys"
		badRef    = "only at its own cluster's objects"
		secretRef = "reads a Secret"
		version   = "only in the version hydra renders"
		endpoint  = "only the control-plane address its hydra.yaml names"
		nsChange  = "not change its labels"
	)
	demo := func(kind, name string) map[string]any { return pick(t, r["demo"], kind, name) }
	wl := func(kind, name string) map[string]any { return pick(t, r["wl"], kind, name) }
	update := func(old map[string]any, v any, path ...string) request {
		return request{op: admission.Update, old: old, obj: set(t, runtime.DeepCopyJSON(old), v, path...)}
	}
	relabel := func(m map[string]any, cl string) map[string]any {
		return set(t, m, map[string]any{"hydra.io/cluster": cl}, "metadata", "labels")
	}
	v1beta1 := (&unstructured.Unstructured{Object: demo("Cluster", "demo")}).GroupVersionKind()
	v1beta1.Version = "v1beta1"

	cases := []struct {
		name string
		r    request
		want string
	}{
		// Gap 3: objects of clusters render was not given, or named apart
		// from their label.
		{"a Cluster named apart from its label", request{op: admission.Create, obj: set(t, demo("Cluster", "demo"), "evil", "metadata", "name")}, notListed},
		{"a cluster render was not given", request{op: admission.Create, obj: relabel(set(t, demo("Cluster", "demo"), "other", "metadata", "name"), "other")}, notListed},
		{"a listed cluster's label in another namespace", request{op: admission.Create, obj: set(t, demo("Cluster", "demo"), "wl", "metadata", "namespace")}, notListed},
		{"an unlabelled leftover, updated", request{op: admission.Update, obj: set(t, wl("HydraMachineTemplate", "wl-cp-"), map[string]any{}, "metadata", "labels"), old: set(t, wl("HydraMachineTemplate", "wl-cp-"), map[string]any{}, "metadata", "labels")}, notListed},
		{"an unlabelled leftover, deleted", request{op: admission.Delete, old: set(t, wl("HydraMachineTemplate", "wl-cp-"), map[string]any{}, "metadata", "labels")}, notListed},
		{"relabelling an object to another listed cluster", update(wl("MachineHealthCheck", "wl-cp-unhealthy"), map[string]any{"hydra.io/cluster": "wl-x"}, "metadata", "labels"), notListed},
		{"no name (the API server names a generateName object before admission; this is the guard's own fallback)", request{op: admission.Create, obj: set(t, demo("HydraMachineTemplate", "demo-cp-"), map[string]any{"generateName": "demo-", "namespace": "demo", "labels": map[string]any{"hydra.io/cluster": "demo"}}, "metadata")}, notListed},
		{"a Cluster API version hydra does not write", request{op: admission.Create, obj: demo("Cluster", "demo"), gvk: &v1beta1}, version},

		// Gap 1: references out of the cluster.
		{"Cluster controlPlaneRef to the management cluster's", update(demo("Cluster", "demo"), "hydra-mgmt-cp", "spec", "controlPlaneRef", "name"), badRef},
		{"Cluster infrastructureRef to another cluster's", update(demo("Cluster", "demo"), "wl", "spec", "infrastructureRef", "name"), badRef},
		{"KCP machine template from another cluster", update(wl("KubeadmControlPlane", "wl-cp"), "demo-cp-1", "spec", "machineTemplate", "spec", "infrastructureRef", "name"), badRef},
		{"MD bootstrap config from another cluster", update(demo("MachineDeployment", "demo-system"), "wl-md-0-x", "spec", "template", "spec", "bootstrap", "configRef", "name"), badRef},
		{"MD machine template from the management cluster", update(demo("MachineDeployment", "demo-system"), "hydra-mgmt-md-0", "spec", "template", "spec", "infrastructureRef", "name"), badRef},
		{"MD bootstrap data from a Secret", update(demo("MachineDeployment", "demo-system"), "hydra-mgmt-kubeconfig", "spec", "template", "spec", "bootstrap", "dataSecretName"), secretRef},
		{"KCP file from a Secret", update(wl("KubeadmControlPlane", "wl-cp"), []any{map[string]any{"path": "/x", "contentFrom": map[string]any{"secret": map[string]any{"name": "hydra-mgmt-ca", "key": "tls.key"}}}}, "spec", "kubeadmConfigSpec", "files"), secretRef},
		{"KCT user password from a Secret", update(demo("KubeadmConfigTemplate", "demo-system-"), []any{map[string]any{"name": "x", "passwdFrom": map[string]any{"secret": map[string]any{"name": "s", "key": "k"}}}}, "spec", "template", "spec", "users"), secretRef},
		{"MHC external remediation", update(demo("MachineHealthCheck", "demo-cp-unhealthy"), map[string]any{"kind": "X", "name": "y"}, "spec", "remediation", "templateRef"), secretRef},
		{"Cluster topology", update(demo("Cluster", "demo"), map[string]any{"classRef": map[string]any{"name": "c"}}, "spec", "topology"), secretRef},
		{"addon registry credentials", update(pick(t, r["demo"], "HelmChartProxy", "demo-"), map[string]any{"secret": map[string]any{"name": "hydra-mgmt-kubeconfig", "namespace": "default"}, "key": "value"}, "spec", "credentials"), secretRef},
		{"addon CA Secret", update(pick(t, r["demo"], "HelmChartProxy", "demo-"), map[string]any{"name": "hydra-mgmt-ca", "namespace": "default"}, "spec", "tlsConfig", "caSecret"), secretRef},
		{"another credentials Secret on the HydraCluster", update(wl("HydraCluster", "wl"), "demo-libvirt-pki", "spec", "hypervisor", "credentialsSecretRef", "name"), "credentials Secret its hydra.yaml names"},

		// Gap 4: control-plane addresses.
		{"another address for a cluster with one", update(wl("HydraCluster", "wl"), "10.0.0.99", "spec", "controlPlaneEndpoint", "host"), endpoint},
		{"an address for a managed-network cluster", request{op: admission.Create, obj: set(t, demo("HydraCluster", "demo"), "192.168.70.50", "spec", "controlPlaneEndpoint", "host")}, endpoint},
		{"changing a chosen address", request{op: admission.Update,
			old: set(t, demo("HydraCluster", "demo"), "192.168.70.10", "spec", "controlPlaneEndpoint", "host"),
			obj: set(t, demo("HydraCluster", "demo"), "192.168.70.50", "spec", "controlPlaneEndpoint", "host")}, endpoint},
		{"the management cluster's address", update(wl("HydraCluster", "wl"), "192.168.15.11", "spec", "controlPlaneEndpoint", "host"), "control-plane address"},

		// Gap 2: Namespaces.
		{"a Namespace label", request{op: admission.Update,
			old: namespaceObj(map[string]any{"kubernetes.io/metadata.name": "wl"}, nil),
			obj: namespaceObj(map[string]any{"kubernetes.io/metadata.name": "wl", "pod-security.kubernetes.io/enforce": "privileged"}, nil)}, nsChange},
		{"a Namespace label removed", request{op: admission.Update,
			old: namespaceObj(map[string]any{"kubernetes.io/metadata.name": "wl", "team": "a"}, nil),
			obj: namespaceObj(map[string]any{"kubernetes.io/metadata.name": "wl"}, nil)}, nsChange},
		{"a Namespace annotation", request{op: admission.Update,
			old: namespaceObj(map[string]any{"kubernetes.io/metadata.name": "wl"}, nil),
			obj: namespaceObj(map[string]any{"kubernetes.io/metadata.name": "wl"}, map[string]any{"scheduler.alpha.kubernetes.io/node-selector": "x=y"})}, nsChange},
		{"a Namespace finalizer", request{op: admission.Update,
			old: namespaceObj(map[string]any{"kubernetes.io/metadata.name": "wl"}, nil),
			obj: set(t, namespaceObj(map[string]any{"kubernetes.io/metadata.name": "wl"}, nil), []any{"x.io/hold"}, "metadata", "finalizers")}, nsChange},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { g.mustRefuse(t, c.name, c.r, c.want) })
	}

	// The same requests pass as a dry run (plan) and for anyone not CI.
	evil := request{op: admission.Create, obj: set(t, demo("Cluster", "demo"), "evil", "metadata", "name")}
	evil.dryRun = true
	g.mustAdmit(t, "a dry run", evil)
	evil.dryRun, evil.user = false, "kubernetes-admin"
	g.mustAdmit(t, "another user", evil)
}

// TestGuardVersionsAreRendersVersions keeps APIVersions equal to the
// versions render writes Cluster API objects in.
func TestGuardVersionsAreRendersVersions(t *testing.T) {
	_, rendered := guardFixture(t)
	for _, objs := range rendered {
		for _, m := range objs {
			gvk := (&unstructured.Unstructured{Object: m}).GroupVersionKind()
			if strings.HasSuffix(gvk.Group, ".x-k8s.io") && APIVersions[gvk.Group] != gvk.Version {
				t.Errorf("render writes %s in %s, the guard allows %q", gvk.Kind, gvk.GroupVersion(), APIVersions[gvk.Group])
			}
		}
	}
	// Every Cluster API group the guard matches has a version.
	g, _ := guardFixture(t)
	for _, rule := range g.policy.Spec.MatchConstraints.ResourceRules {
		for _, group := range rule.APIGroups {
			if strings.HasSuffix(group, ".x-k8s.io") && APIVersions[group] == "" {
				t.Errorf("the guard matches %s but holds no version for it", group)
			}
		}
	}
}

// TestGuardRefusesTheManagementClusterUnderAPrefix: a workload named hydra
// owns names starting hydra-, the management cluster hydra-mgmt's among them;
// its references still may not reach them.
func TestGuardRefusesTheManagementClusterUnderAPrefix(t *testing.T) {
	mg := mustLoad(t, "../../examples/hydra-mgmt.yaml")
	h := workload(t, "hydra", "hydra", "")
	manifest, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{h}})
	if err != nil {
		t.Fatal(err)
	}
	g := compileGuard(t, manifest)
	b, err := render.Render(h, render.Options{CLIVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var cl map[string]any
	for doc := range strings.SplitSeq(string(b), "\n---\n") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatal(err)
		}
		if m["kind"] == "Cluster" {
			cl = m
		}
	}
	g.mustAdmit(t, "Cluster hydra as rendered", request{op: admission.Create, obj: cl})
	g.mustRefuse(t, "Cluster hydra pointed at hydra-mgmt-cp", request{op: admission.Create,
		obj: set(t, runtime.DeepCopyJSON(cl), "hydra-mgmt-cp", "spec", "controlPlaneRef", "name")}, "never at hydra-mgmt's")
}
