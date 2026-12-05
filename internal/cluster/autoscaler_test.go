package cluster

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

// policyObjects are the rendered machine policy and binding, as the API
// server returns them (its defaults filled in), at version, with edit
// applied to each.
func policyObjects(version string, edit ...func(*unstructured.Unstructured)) []client.Object {
	objs, err := Objects(render.MachinePolicy())
	if err != nil {
		panic(err)
	}
	out := make([]client.Object, 0, len(objs))
	for _, u := range objs {
		u.SetAnnotations(map[string]string{render.MachinePolicyVersionKey: version})
		if u.GroupVersionKind() == vapGVK {
			_ = unstructured.SetNestedField(u.Object, "Equivalent", "spec", "matchConstraints", "matchPolicy")
			_ = unstructured.SetNestedMap(u.Object, map[string]any{}, "spec", "matchConstraints", "namespaceSelector")
			rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "matchConstraints", "resourceRules")
			for _, r := range rules {
				r.(map[string]any)["scope"] = "*"
			}
			_ = unstructured.SetNestedSlice(u.Object, rules, "spec", "matchConstraints", "resourceRules")
		}
		for _, e := range edit {
			e(u)
		}
		out = append(out, u)
	}
	return out
}

// onKind applies f only to objects of kind gvk.
func onKind(gvk schema.GroupVersionKind, f func(*unstructured.Unstructured)) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		if u.GroupVersionKind() == gvk {
			f(u)
		}
	}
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
		{"binding only warns", policyObjects(render.MachinePolicyVersion, onKind(vapBindingGVK, func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedStringSlice(u.Object, []string{"Warn", "Audit"}, "spec", "validationActions")
		})), []*unstructured.Unstructured{ca}, "without Deny"},
		{"binding narrowed by a selector", policyObjects(render.MachinePolicyVersion, onKind(vapBindingGVK, func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedStringMap(u.Object, map[string]string{"nothing": "matches"}, "spec", "matchResources", "objectSelector", "matchLabels")
		})), []*unstructured.Unstructured{ca}, "matchResources differ"},
		{"policy fails open", policyObjects(render.MachinePolicyVersion, onKind(vapGVK, func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "Ignore", "spec", "failurePolicy")
		})), []*unstructured.Unstructured{ca}, "failurePolicy Ignore"},
		{"policy edited under the same version", policyObjects(render.MachinePolicyVersion, onKind(vapGVK, func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"expression": "true"}}, "spec", "validations")
		})), []*unstructured.Unstructured{ca}, "validations differ"},
		{"policy matching other resources", policyObjects(render.MachinePolicyVersion, onKind(vapGVK, func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"apiGroups": []any{"x"}, "apiVersions": []any{"*"}, "operations": []any{"UPDATE"}, "resources": []any{"y"}}}, "spec", "matchConstraints", "resourceRules")
		})), []*unstructured.Unstructured{ca}, "matchConstraints differ"},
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

// Labelled, which delete shows before it asks, lists of the autoscaler's
// kinds only what delete removes.
func TestLabelledListsOnlyTheAutoscaler(t *testing.T) {
	ctx := context.Background()
	objs := []client.Object{
		labelled(deployGVK, "c-cluster-autoscaler", "c"),
		labelled(deployGVK, "mine-by-hand", "c"),
		labelled(roleGVK, "c-cluster-autoscaler-x", "c"),
	}
	m := &Manager{C: fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(objs...).Build(), Out: &bytes.Buffer{}}
	got, err := m.Labelled(ctx, "ns", "c")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !strings.Contains(got[0], "c-cluster-autoscaler") {
		t.Errorf("Labelled = %v, want only the autoscaler Deployment", got)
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

// The autoscaler counts as available only once its latest spec is observed
// and every desired pod is updated and available.
func TestWaitAutoscalerAvailable(t *testing.T) {
	ctx := context.Background()
	one := int32(1)
	deploy := func(gen, observed int64, replicas, updated, available int32) *appsv1.Deployment {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "c-cluster-autoscaler", Generation: gen}}
		d.Spec.Replicas = &one
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: observed, Replicas: replicas, UpdatedReplicas: updated, AvailableReplicas: available}
		return d
	}
	for _, tc := range []struct {
		name    string
		d       *appsv1.Deployment
		wantErr string
	}{
		{"available", deploy(2, 2, 1, 1, 1), ""},
		{"crash-looping", deploy(2, 2, 1, 1, 0), "0 of 1 pods available"},
		{"not yet observed", deploy(3, 2, 1, 1, 1), "not yet observed"},
		{"old pod left", deploy(2, 2, 2, 1, 1), "1 old"},
		{"missing", nil, "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(scheme(t))
			if tc.d != nil {
				b = b.WithObjects(tc.d).WithStatusSubresource(tc.d)
			}
			m := &Manager{C: b.Build(), Out: &bytes.Buffer{}}
			if tc.d != nil {
				live := &appsv1.Deployment{}
				_ = m.C.Get(ctx, client.ObjectKeyFromObject(tc.d), live)
				live.Status = tc.d.Status
				if err := m.C.Status().Update(ctx, live); err != nil {
					t.Fatal(err)
				}
			}
			err := m.WaitAutoscalerAvailable(ctx, "ns", "c", 30*time.Millisecond, 10*time.Millisecond)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatal(err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("want %q, got %v", tc.wantErr, err)
			}
		})
	}
}
