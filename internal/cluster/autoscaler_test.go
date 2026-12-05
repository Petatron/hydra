package cluster

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Petatron/hydra/internal/render"
)

var (
	deployGVK = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	saGVK     = schema.GroupVersionKind{Version: "v1", Kind: "ServiceAccount"}
	roleGVK   = schema.GroupVersionKind{Group: rbacGroup, Version: "v1", Kind: "Role"}
	rbGVK     = schema.GroupVersionKind{Group: rbacGroup, Version: "v1", Kind: "RoleBinding"}
)

// The autoscaler's objects are pruned when hydra stops rendering them; a
// labelled object of those kinds under any other name is never touched.
func TestPlanPruneAutoscaler(t *testing.T) {
	ctx := context.Background()
	objs := make([]client.Object, 0, 6)
	for _, gvk := range []schema.GroupVersionKind{deployGVK, saGVK, roleGVK, rbGVK} {
		objs = append(objs, labelled(gvk, "c-cluster-autoscaler", "c"))
	}
	objs = append(objs, labelled(deployGVK, "mine-by-hand", "c"), labelled(deployGVK, "d-cluster-autoscaler", "d"))
	m := &Manager{C: fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(objs...).Build(), Out: &bytes.Buffer{}}
	orphans, err := m.PlanPrune(ctx, nil, "ns", "c", PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]PruneAction{}
	for _, o := range orphans {
		got[o.Object.GetKind()+"/"+o.Object.GetName()] = o.Action
	}
	want := map[string]PruneAction{
		"Deployment/c-cluster-autoscaler":     PruneDelete,
		"ServiceAccount/c-cluster-autoscaler": PruneDelete,
		"Role/c-cluster-autoscaler":           PruneDelete,
		"RoleBinding/c-cluster-autoscaler":    PruneDelete,
		"Deployment/mine-by-hand":             PruneNever,
	}
	if len(got) != len(want) {
		t.Fatalf("orphans: %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}
	// Rendered, they are not orphans.
	rendered := []*unstructured.Unstructured{labelled(deployGVK, "c-cluster-autoscaler", "c")}
	orphans, err = m.PlanPrune(ctx, rendered, "ns", "c", PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orphans {
		if o.Object.GetKind() == "Deployment" && o.Object.GetName() == "c-cluster-autoscaler" {
			t.Error("a rendered autoscaler Deployment was listed as an orphan")
		}
	}
}

func policyObjects(version string, actions ...any) []client.Object {
	if len(actions) == 0 {
		actions = []any{"Deny"}
	}
	out := make([]client.Object, 0, 2)
	for _, gvk := range []schema.GroupVersionKind{vapGVK, vapBindingGVK} {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		u.SetGroupVersionKind(gvk)
		u.SetName(render.MachinePolicyName)
		u.SetAnnotations(map[string]string{render.MachinePolicyVersionKey: version})
		if gvk == vapBindingGVK {
			u.Object["spec"] = map[string]any{"policyName": render.MachinePolicyName, "validationActions": actions}
		}
		out = append(out, u)
	}
	return out
}

// apply runs an autoscaler only where the Machine policy fences it, at the
// version this hydra renders; nothing is asked when it runs none.
func TestCheckAutoscalerPolicy(t *testing.T) {
	ctx := context.Background()
	ca := labelled(deployGVK, "c-cluster-autoscaler", "c")
	other := labelled(deployGVK, "something", "c")
	for _, tc := range []struct {
		name    string
		live    []client.Object
		objs    []*unstructured.Unstructured
		wantErr string
	}{
		{"no autoscaler, no policy", nil, []*unstructured.Unstructured{other}, ""},
		{"missing", nil, []*unstructured.Unstructured{ca}, "has no ValidatingAdmissionPolicy " + render.MachinePolicyName},
		{"binding missing", policyObjects(render.MachinePolicyVersion)[:1], []*unstructured.Unstructured{ca}, "has no ValidatingAdmissionPolicyBinding"},
		{"another version", policyObjects("0"), []*unstructured.Unstructured{ca}, `is version "0"`},
		{"binding only warns", policyObjects(render.MachinePolicyVersion, "Warn", "Audit"), []*unstructured.Unstructured{ca}, "must bind " + render.MachinePolicyName + " with Deny"},
		{"present", policyObjects(render.MachinePolicyVersion), []*unstructured.Unstructured{ca}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manager{C: fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(tc.live...).Build()}
			err := m.CheckAutoscalerPolicy(ctx, tc.objs)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatal(err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("want %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// DeleteAutoscaler removes only the cluster's autoscaler, by label and name.
func TestDeleteAutoscaler(t *testing.T) {
	ctx := context.Background()
	objs := make([]client.Object, 0, len(autoscalerKinds)+3)
	for _, gvk := range autoscalerKinds {
		objs = append(objs, labelled(gvk, "c-cluster-autoscaler", "c"))
	}
	keep := []*unstructured.Unstructured{
		labelled(deployGVK, "mine-by-hand", "c"),
		labelled(deployGVK, "c-cluster-autoscaler-x", "c"),
		labelled(roleGVK, "d-cluster-autoscaler", "d"),
	}
	for _, k := range keep {
		objs = append(objs, k)
	}
	c := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(objs...).Build()
	m := &Manager{C: c, Out: &bytes.Buffer{}}
	if err := m.DeleteAutoscaler(ctx, "ns", "c"); err != nil {
		t.Fatal(err)
	}
	for _, gvk := range autoscalerKinds {
		if ok, err := m.exists(ctx, gvk, "ns", "c-cluster-autoscaler"); err != nil || ok {
			t.Errorf("%s c-cluster-autoscaler survived (%v)", gvk.Kind, err)
		}
	}
	for _, k := range keep {
		if ok, err := m.exists(ctx, k.GroupVersionKind(), "ns", k.GetName()); err != nil || !ok {
			t.Errorf("%s was deleted (%v)", describe(k), err)
		}
	}
}

func TestIsAutoscalerObject(t *testing.T) {
	for _, tc := range []struct {
		o    *unstructured.Unstructured
		want bool
	}{
		{labelled(deployGVK, "c-cluster-autoscaler", "c"), true},
		{labelled(roleGVK, "c-cluster-autoscaler", "c"), true},
		{labelled(deployGVK, "d-cluster-autoscaler", "c"), false},
		{labelled(mdGVK, "c-cluster-autoscaler", "c"), false},
	} {
		if got := IsAutoscalerObject(tc.o, "c"); got != tc.want {
			t.Errorf("%s: got %v", describe(tc.o), got)
		}
	}
}
