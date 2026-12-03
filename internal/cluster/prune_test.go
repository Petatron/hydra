package cluster

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Petatron/hydra/internal/addons"
	"github.com/Petatron/hydra/internal/render"
)

var (
	hmtGVK = schema.GroupVersionKind{Group: infraGroup, Version: infraVersion, Kind: kindHydraMachineTemplate}
	kctGVK = schema.GroupVersionKind{Group: bootstrapGroup, Version: capiVersion, Kind: kindKubeadmConfigTemplate}
	mhcGVK = schema.GroupVersionKind{Group: capiGroup, Version: capiVersion, Kind: "MachineHealthCheck"}
)

// withCatalogue makes "guarded" a protected addon and "plain" an
// unprotected one for the test.
func withCatalogue(t *testing.T) {
	t.Helper()
	orig := lookupAddon
	t.Cleanup(func() { lookupAddon = orig })
	lookupAddon = func(name string) (addons.Addon, bool) {
		switch name {
		case "guarded":
			return addons.Addon{Name: name, Protected: true}, true
		case "plain":
			return addons.Addon{Name: name}, true
		case addons.Cilium:
			return orig(name)
		}
		return addons.Addon{}, false
	}
}

func proxy(name, addon string) *unstructured.Unstructured {
	o := labelled(hcpGVK, name, "c")
	if addon != "" {
		l := o.GetLabels()
		l[render.AddonLabelKey] = addon
		o.SetLabels(l)
	}
	return o
}

// protectedProxy is hydra's proxy for addon with its hydra.io/protected
// label set to value (PET-108).
func protectedProxy(name, addon, value string) *unstructured.Unstructured {
	o := proxy(name, addon)
	l := o.GetLabels()
	l[render.ProtectedLabelKey] = value
	o.SetLabels(l)
	return o
}

// The decision table, one row per case (ADR-002 decisions 3 and 4).
func TestClassify(t *testing.T) {
	withCatalogue(t)
	pc := func(opts PruneOptions) pruneContext {
		return pruneContext{
			cluster: "c", opts: opts,
			inUse:          map[string]bool{kindHydraMachineTemplate + "/c-cp-used": true, kindKubeadmConfigTemplate + "/c-w-used": true},
			renderedAddons: map[string]bool{"kept": true},
		}
	}
	for _, tc := range []struct {
		name string
		obj  *unstructured.Unstructured
		opts PruneOptions
		want PruneAction
		why  string
	}{
		{"hydra's proxy, unprotected addon removed", proxy("c-plain", "plain"), PruneOptions{}, PruneDelete, "uninstalls"},
		{"hydra's proxy, protected addon", proxy("c-guarded", "guarded"), PruneOptions{}, PruneRefused, "--allow-remove=guarded"},
		{"hydra's proxy, protected addon allowed", proxy("c-guarded", "guarded"), PruneOptions{AllowRemove: []string{"guarded"}}, PruneDelete, "--allow-remove"},
		{"another addon allowed is not this one", proxy("c-guarded", "guarded"), PruneOptions{AllowRemove: []string{"plain"}}, PruneRefused, ""},
		{"hydra's proxy, uncatalogued addon", proxy("c-gone", "gone"), PruneOptions{}, PruneRefused, "--allow-remove=gone"},
		{"hydra's proxy, uncatalogued addon allowed", proxy("c-gone", "gone"), PruneOptions{AllowRemove: []string{"gone"}}, PruneDelete, ""},
		// Deleting a duplicate would uninstall the release the listed addon uses.
		{"duplicate proxy for an addon still listed", proxy("c-kept-copy", "kept"), PruneOptions{AllowRemove: []string{"kept"}}, PruneRefused, "still lists"},
		{"hydra's proxy, protected addon, proxy/ is not enough", proxy("c-guarded", "guarded"), PruneOptions{AllowRemove: []string{"proxy/c-guarded"}}, PruneRefused, "--allow-remove=guarded"},
		{"hydra's proxy, uncatalogued addon, proxy/ is not enough", proxy("c-gone", "gone"), PruneOptions{AllowRemove: []string{"proxy/c-gone"}}, PruneRefused, "--allow-remove=gone"},
		{"hydra's proxy, unprotected addon, proxy/ changes nothing", proxy("c-plain", "plain"), PruneOptions{AllowRemove: []string{"proxy/c-plain"}}, PruneDelete, "no longer in hydra.yaml"},
		// PET-108: protection is read from the live proxy's label; the
		// catalogue decides only for a proxy without it.
		{"user addon labelled unprotected", protectedProxy("c-user", "user", "false"), PruneOptions{}, PruneDelete, "no longer in hydra.yaml"},
		{"user addon labelled protected", protectedProxy("c-user", "user", "true"), PruneOptions{}, PruneRefused, "--allow-remove=user"},
		{"user addon labelled protected, allowed", protectedProxy("c-user", "user", "true"), PruneOptions{AllowRemove: []string{"user"}}, PruneDelete, "--allow-remove"},
		{"the label overrides an unprotected catalogue entry", protectedProxy("c-plain", "plain", "true"), PruneOptions{}, PruneRefused, "protected: false"},
		{"the label overrides a protected catalogue entry", protectedProxy("c-guarded", "guarded", "false"), PruneOptions{}, PruneDelete, ""},
		{"an unreadable label is protected, whatever the catalogue says", protectedProxy("c-plain", "plain", "yes"), PruneOptions{}, PruneRefused, "--allow-remove=plain"},
		{"an unreadable label on a user addon is protected", protectedProxy("c-user", "user", "yes"), PruneOptions{}, PruneRefused, "--allow-remove=user"},
		{"the CNI labelled unprotected is still never removed", protectedProxy("c-cilium", "cilium", "false"), PruneOptions{AllowRemove: []string{"cilium"}}, PruneRefused, "the CNI"},
		{"the CNI", proxy("c-cilium", "cilium"), PruneOptions{}, PruneRefused, "not even with --allow-remove"},
		{"the CNI, named by addon", proxy("c-cilium", "cilium"), PruneOptions{AllowRemove: []string{"cilium"}}, PruneRefused, "the CNI"},
		{"the CNI, named by proxy", proxy("c-cilium", "cilium"), PruneOptions{AllowRemove: []string{"proxy/c-cilium"}}, PruneRefused, "the CNI"},
		{"another proxy for the CNI, named by proxy", proxy("c-cilium-copy", "cilium"), PruneOptions{AllowRemove: []string{"proxy/c-cilium-copy"}}, PruneRefused, "the CNI"},
		{"duplicate proxy allowed by proxy name", proxy("c-kept-copy", "kept"), PruneOptions{AllowRemove: []string{"proxy/c-kept-copy"}}, PruneDelete, ""},
		{"not named like hydra's, unprotected addon", proxy("handmade", "plain"), PruneOptions{}, PruneRefused, "--allow-remove=proxy/handmade"},
		{"proxy without addon label", proxy("c-hand", ""), PruneOptions{}, PruneRefused, "--allow-remove=proxy/c-hand"},
		{"proxy without addon label, bare name is not enough", proxy("c-hand", ""), PruneOptions{AllowRemove: []string{"c-hand"}}, PruneRefused, ""},
		{"proxy without addon label allowed as proxy/", proxy("c-hand", ""), PruneOptions{AllowRemove: []string{"proxy/c-hand"}}, PruneDelete, ""},
		{"unused machine template", labelled(hmtGVK, "c-cp-old", "c"), PruneOptions{}, PruneDelete, "unused"},
		{"used machine template", labelled(hmtGVK, "c-cp-used", "c"), PruneOptions{Pools: []string{"c-cp-used"}}, PruneInUse, "later apply"},
		{"unused bootstrap template", labelled(kctGVK, "c-w-old", "c"), PruneOptions{}, PruneDelete, ""},
		{"used bootstrap template", labelled(kctGVK, "c-w-used", "c"), PruneOptions{}, PruneInUse, ""},
		{"removed pool", labelled(mdGVK, "c-old", "c"), PruneOptions{}, PruneNeedsFlag, "--prune-pools=old"},
		{"removed pool named", labelled(mdGVK, "c-old", "c"), PruneOptions{Pools: []string{"old"}}, PruneDelete, "VMs"},
		{"removed pool named by MachineDeployment", labelled(mdGVK, "c-old", "c"), PruneOptions{Pools: []string{"c-old"}}, PruneDelete, ""},
		{"another pool named is not this one", labelled(mdGVK, "c-old", "c"), PruneOptions{Pools: []string{"other"}}, PruneNeedsFlag, ""},
		{kindHydraCluster, labelled(hydraClusterGVK, "c-x", "c"), PruneOptions{Pools: []string{"x"}, AllowRemove: []string{"c-x"}}, PruneNever, ""},
		{"control plane", labelled(kcpGVK, "c-x", "c"), PruneOptions{Pools: []string{"x"}}, PruneNever, ""},
		{"health check", labelled(mhcGVK, "c-x", "c"), PruneOptions{}, PruneNever, ""},
		{"CNI set", labelled(crsGVK, "c-cilium", "c"), PruneOptions{}, PruneNever, ""},
		{"CNI ConfigMap", labelled(schema.GroupVersionKind{Version: "v1", Kind: kindConfigMap}, "c-cilium", "c"), PruneOptions{}, PruneNever, ""},
	} {
		got := classify(tc.obj, pc(tc.opts))
		if got.Action != tc.want || !strings.Contains(got.Why, tc.why) {
			t.Errorf("%s: got %s (%s), want %s containing %q", tc.name, got.Action, got.Why, tc.want, tc.why)
		}
	}
}

// PlanPrune skips what is rendered or already being deleted, and sees which
// templates live objects still use: the control plane, a pool, a MachineSet,
// and machines cloned from one.
func TestPlanPrune(t *testing.T) {
	withCatalogue(t)
	ctx := context.Background()
	kcp := labelled(kcpGVK, "c-cp", "c")
	_ = unstructured.SetNestedField(kcp.Object, "c-cp-current", "spec", "machineTemplate", "spec", "infrastructureRef", "name")
	ms := obj(msGVK, "ns", "c-w-abc", nil)
	ms.SetLabels(map[string]string{clusterNameLabel: "c"})
	_ = unstructured.SetNestedField(ms.Object, "c-w-ms", "spec", "template", "spec", "infrastructureRef", "name")
	_ = unstructured.SetNestedField(ms.Object, "c-w-kct-ms", "spec", "template", "spec", "bootstrap", "configRef", "name")
	hm := obj(hydraMachineGVK, "ns", "c-cp-x1", nil)
	hm.SetLabels(map[string]string{clusterNameLabel: "c"})
	hm.SetAnnotations(map[string]string{clonedFromName: "c-cp-machine"})
	md := labelled(mdGVK, "c-w", "c")
	_ = unstructured.SetNestedField(md.Object, "c-w-md", "spec", "template", "spec", "infrastructureRef", "name")
	kc := obj(kubeadmConfigGVK, "ns", "c-w-kc1", nil)
	kc.SetLabels(map[string]string{render.ClusterLabelKey: "c"}) // only hydra's label
	kc.SetAnnotations(map[string]string{clonedFromName: "c-w-kct-machine"})
	deleting := labelled(hmtGVK, "c-cp-going", "c")
	deleting.SetFinalizers([]string{"x"})
	objs := []client.Object{
		kcp, ms, hm, md, kc,
		labelled(hmtGVK, "c-w-md", "c"), labelled(kctGVK, "c-w-kct-machine", "c"),
		labelled(hmtGVK, "c-cp-current", "c"), labelled(hmtGVK, "c-w-ms", "c"), labelled(hmtGVK, "c-cp-machine", "c"),
		labelled(hmtGVK, "c-cp-stale", "c"), labelled(kctGVK, "c-w-kct-ms", "c"), deleting,
		proxy("c-plain", "plain"), labelled(hmtGVK, "d-cp-other", "d"),
	}
	c := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(objs...).Build()
	if err := c.Delete(ctx, deleting); err != nil {
		t.Fatal(err)
	}
	m := &Manager{C: c, Out: &bytes.Buffer{}}
	rendered := []*unstructured.Unstructured{kcp, md, labelled(hmtGVK, "c-cp-current", "c")}
	orphans, err := m.PlanPrune(ctx, rendered, "ns", "c", PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]PruneAction{}
	for _, o := range orphans {
		got[o.Object.GetKind()+"/"+o.Object.GetName()] = o.Action
	}
	want := map[string]PruneAction{
		kindHydraMachineTemplate + "/c-w-ms":           PruneInUse,
		kindHydraMachineTemplate + "/c-cp-machine":     PruneInUse,
		kindHydraMachineTemplate + "/c-cp-stale":       PruneDelete,
		kindKubeadmConfigTemplate + "/c-w-kct-ms":      PruneInUse,
		kindHydraMachineTemplate + "/c-w-md":           PruneInUse,
		kindKubeadmConfigTemplate + "/c-w-kct-machine": PruneInUse,
		render.KindHelmChartProxy + "/c-plain":         PruneDelete,
	}
	if len(got) != len(want) {
		t.Fatalf("orphans: %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}
}

// One --prune-pools value never deletes two pools. In cluster edge,
// MachineDeployment edge-gpu is pool gpu and edge-edge-gpu is pool edge-gpu,
// so "edge-gpu" names both: both are refused, and each is offered a value
// that names it alone.
func TestPlanPruneAmbiguousPool(t *testing.T) {
	ctx := context.Background()
	gpu := labelled(mdGVK, "edge-gpu", "edge")
	edgeGPU := labelled(mdGVK, "edge-edge-gpu", "edge")
	c := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(gpu, edgeGPU).Build()
	m := &Manager{C: c, Out: &bytes.Buffer{}}
	plan := func(pools ...string) map[string]Orphan {
		t.Helper()
		orphans, err := m.PlanPrune(ctx, nil, "ns", "edge", PruneOptions{Pools: pools})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]Orphan{}
		for _, o := range orphans {
			got[o.Object.GetName()] = o
		}
		if len(got) != 2 {
			t.Fatalf("orphans: %v", orphans)
		}
		return got
	}

	got := plan()
	for name, flag := range map[string]string{"edge-gpu": "--prune-pools=gpu", "edge-edge-gpu": "--prune-pools=edge-edge-gpu"} {
		if o := got[name]; o.Action != PruneNeedsFlag || !strings.HasSuffix(o.Why, flag) {
			t.Errorf("%s: got %s, want it to need %s", name, o, flag)
		}
	}

	got = plan("edge-gpu")
	for _, name := range []string{"edge-gpu", "edge-edge-gpu"} {
		if o := got[name]; o.Action != PruneRefused || !strings.Contains(o.Why, "--prune-pools=edge-gpu names more than one removed pool") {
			t.Errorf("%s: got %s, want refused", name, o)
		}
	}
	if Refusals(slices.Collect(maps.Values(got))) == nil {
		t.Error("an ambiguous --prune-pools must stop apply")
	}

	got = plan("gpu")
	if got["edge-gpu"].Action != PruneDelete || got["edge-edge-gpu"].Action != PruneNeedsFlag {
		t.Errorf("--prune-pools=gpu: got %v", got)
	}
	got = plan("edge-edge-gpu")
	if got["edge-gpu"].Action != PruneNeedsFlag || got["edge-edge-gpu"].Action != PruneDelete {
		t.Errorf("--prune-pools=edge-edge-gpu: got %v", got)
	}
}

// No value names a MachineDeployment alone when both its forms collide: it
// is kept, and the fix is by hand.
func TestPoolFlagsWithNoUniqueValue(t *testing.T) {
	// edge-gpu's pool "gpu" is also MachineDeployment gpu's name and pool;
	// its name "edge-gpu" is also edge-edge-gpu's pool.
	got := poolFlags([]string{"edge-gpu", "edge-edge-gpu", "gpu"}, "edge")
	if got["edge-gpu"] != "" || got["edge-edge-gpu"] != "edge-edge-gpu" {
		t.Errorf("got %v", got)
	}
	o := classify(labelled(mdGVK, "edge-gpu", "edge"), pruneContext{cluster: "edge", poolFlag: got})
	if o.Action != PruneNeedsFlag || !strings.Contains(o.Why, "by hand") {
		t.Errorf("got %s", o)
	}
}

// Prune deletes only what is marked for deletion, and skips an object that
// changed after it was classified.
func TestPrune(t *testing.T) {
	ctx := context.Background()
	stale := labelled(hmtGVK, "c-cp-stale", "c")
	kept := labelled(mdGVK, "c-old", "c")
	changed := labelled(hmtGVK, "c-cp-changed", "c")
	c := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(stale, kept, changed).Build()
	read := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(o.GroupVersionKind())
		if err := c.Get(ctx, client.ObjectKeyFromObject(o), u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	orphans := []Orphan{
		{Object: read(stale), Action: PruneDelete},
		{Object: read(kept), Action: PruneNeedsFlag},
		{Object: read(changed), Action: PruneDelete},
	}
	// Someone edits it between classification and deletion.
	live := read(changed)
	live.SetAnnotations(map[string]string{"edited": time.Now().String()})
	if err := c.Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	n, skipped, err := (&Manager{C: c, Out: &out}).Prune(ctx, orphans)
	if err != nil || n != 1 || skipped != 1 {
		t.Fatalf("n=%d skipped=%d err=%v\n%s", n, skipped, err, out.String())
	}
	for _, o := range []*unstructured.Unstructured{kept, changed} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(o.GroupVersionKind())
		if err := c.Get(ctx, client.ObjectKeyFromObject(o), u); err != nil {
			t.Errorf("%s must survive: %v", o.GetName(), err)
		}
	}
	if !strings.Contains(out.String(), "skipped") {
		t.Errorf("the changed object must be reported as skipped:\n%s", out.String())
	}
}

func TestRefusals(t *testing.T) {
	if Refusals([]Orphan{{Object: proxy("c-a", "a"), Action: PruneDelete}}) != nil {
		t.Error("nothing refused")
	}
	err := Refusals([]Orphan{{Object: proxy("c-g", "guarded"), Action: PruneRefused, Why: "pass --allow-remove=guarded"}})
	if err == nil || !strings.Contains(err.Error(), "not applying") || !strings.Contains(err.Error(), "--allow-remove=guarded") {
		t.Errorf("got %v", err)
	}
}

// A reference kind that is not served means no references only when the
// templates it protects are not served either; a kind that cannot be listed
// for another reason (Forbidden) stops the prune.
func TestTemplatesInUseFailsClosed(t *testing.T) {
	ctx := context.Background()
	failing := func(kind string, err error) interceptor.Funcs {
		return interceptor.Funcs{List: func(ctx context.Context, w client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if u, ok := list.(*unstructured.UnstructuredList); ok && u.GroupVersionKind().Kind == kind+"List" {
				return err
			}
			return w.List(ctx, list, opts...)
		}}
	}
	served := meta.NewDefaultRESTMapper(nil)
	served.Add(hmtGVK, meta.RESTScopeNamespace)
	served.Add(kctGVK, meta.RESTScopeNamespace)
	notServed := meta.NewDefaultRESTMapper(nil)
	noKind := &meta.NoKindMatchError{GroupKind: hydraMachineGVK.GroupKind()}
	for _, tc := range []struct {
		name    string
		mapper  meta.RESTMapper
		funcs   interceptor.Funcs
		wantErr string
	}{
		{"HydraMachine not served, its template served", served, failing("HydraMachine", noKind), "listing HydraMachine"},
		{"HydraMachine and its template not served", notServed, failing("HydraMachine", noKind), ""},
		{"MachineSets forbidden", served, failing("MachineSet", apierrors.NewForbidden(schema.GroupResource{Resource: "machinesets"}, "", errors.New("denied"))), "listing MachineSet"},
	} {
		c := fake.NewClientBuilder().WithScheme(scheme(t)).WithRESTMapper(tc.mapper).WithInterceptorFuncs(tc.funcs).Build()
		_, err := (&Manager{C: c, Out: &bytes.Buffer{}}).templatesInUse(ctx, "ns", "c")
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: want %q, got %v", tc.name, tc.wantErr, err)
		}
	}
}

// withRelease sets a proxy's release fields; ns "" leaves spec.namespace
// unset.
func withRelease(o *unstructured.Unstructured, ns, release string) *unstructured.Unstructured {
	if ns != "" {
		_ = unstructured.SetNestedField(o.Object, ns, "spec", "namespace")
	}
	_ = unstructured.SetNestedField(o.Object, release, "spec", "releaseName")
	return o
}

// PET-108: renaming an addon that keeps its release must not uninstall the
// release the renamed addon now uses, whatever the flags.
func TestClassifyKeepsAReleaseStillRendered(t *testing.T) {
	withCatalogue(t)
	old := withRelease(protectedProxy("c-keda", "keda", "false"), "keda", "keda")
	pc := pruneContext{cluster: "c", renderedAddons: map[string]bool{"keda2": true}, renderedReleases: map[string]string{"keda/keda": "keda2"}}
	for _, opts := range []PruneOptions{{}, {AllowRemove: []string{"keda"}}, {AllowRemove: []string{"proxy/c-keda"}}} {
		pc.opts = opts
		got := classify(old, pc)
		if got.Action != PruneRefused || !strings.Contains(got.Why, "addon keda2 in hydra.yaml uses") {
			t.Errorf("%+v: %s %s", opts, got.Action, got.Why)
		}
	}
	// Another release is judged as before: hydra's proxy for an unprotected
	// addon is deleted without a flag.
	pc.opts = PruneOptions{}
	pc.renderedReleases = map[string]string{"keda/other": "keda2"}
	if got := classify(old, pc); got.Action != PruneDelete {
		t.Errorf("unrelated release: %s %s", got.Action, got.Why)
	}
}

// A duplicate of a release hydra.yaml still declares (hand-made, or copied
// from hydra's proxy) is refused whatever its addon label, unless named as
// proxy/<name>; a proxy without spec.namespace is in CAAPH's "default".
func TestClassifyDuplicateOfARenderedRelease(t *testing.T) {
	withCatalogue(t)
	pc := pruneContext{cluster: "c", renderedAddons: map[string]bool{"keda": true}, renderedReleases: map[string]string{"keda/keda": "keda", "default/demo": "demo", "kube-system/cilium": "cilium"}}
	for _, tc := range []struct {
		name  string
		o     *unstructured.Unstructured
		allow []string
		want  PruneAction
		why   string
	}{
		{"copy labelled for another addon", withRelease(protectedProxy("c-keda-copy", "other", "false"), "keda", "keda"), nil, PruneRefused, "--allow-remove=proxy/c-keda-copy"},
		{"unlabelled copy", withRelease(proxy("hand-made", ""), "keda", "keda"), nil, PruneRefused, "another proxy for release keda/keda, which addon keda"},
		{"copy named by proxy", withRelease(protectedProxy("c-keda-copy", "other", "false"), "keda", "keda"), []string{"proxy/c-keda-copy"}, PruneDelete, "keda/keda, which addon keda in hydra.yaml uses"},
		{"copy named by addon only", withRelease(protectedProxy("c-keda-copy", "other", "false"), "keda", "keda"), []string{"other"}, PruneRefused, ""},
		{"no namespace is default", withRelease(proxy("hand-made", ""), "", "demo"), nil, PruneRefused, "default/demo"},
		{"copy of the CNI's release, named by proxy", withRelease(proxy("hand-made", ""), "kube-system", "cilium"), []string{"proxy/hand-made"}, PruneRefused, "is the CNI's"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pc.opts = PruneOptions{AllowRemove: tc.allow}
			got := classify(tc.o, pc)
			if got.Action != tc.want || !strings.Contains(got.Why, tc.why) {
				t.Errorf("%s %s", got.Action, got.Why)
			}
		})
	}
}
