package cluster

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Petatron/hydra/internal/render"
)

// addonProxy is a HelmChartProxy for addon with the given protection label
// ("" for none) and release fields.
func addonProxy(addon, protected, repo, chart, ns, release string) *unstructured.Unstructured {
	o := proxy("c-"+addon, addon)
	if protected != "" {
		l := o.GetLabels()
		l[render.ProtectedLabelKey] = protected
		o.SetLabels(l)
	}
	for k, v := range map[string]string{"repoURL": repo, "chartName": chart, "namespace": ns, "releaseName": release, "version": "1.0.0"} {
		_ = unstructured.SetNestedField(o.Object, v, "spec", k)
	}
	return o
}

// unlabelled drops hydra's addon label from a proxy.
func unlabelled(o *unstructured.Unstructured) *unstructured.Unstructured {
	l := o.GetLabels()
	delete(l, render.AddonLabelKey)
	o.SetLabels(l)
	return o
}

// renamed gives a rendered proxy the name of a live one.
func renamed(o *unstructured.Unstructured, name string) *unstructured.Unstructured {
	o.SetName(name)
	return o
}

// PET-108: CAAPH uninstalls and reinstalls a release whose proxy changes its
// chart, repository, release name or namespace, so create and apply refuse
// that for a protected addon unless --allow-remove names it, and always for
// the CNI.
func TestReinstalls(t *testing.T) {
	withCatalogue(t)
	ctx := context.Background()
	live := []client.Object{
		addonProxy("keda", "true", "https://kedacore.github.io/charts", "keda", "keda", "keda"),
		addonProxy("demo", "false", "https://example.test/charts", "demo", "demo", "demo"),
		addonProxy("plain", "", "https://example.test/charts", "plain", "plain", "plain"),
		addonProxy("guarded", "", "https://example.test/charts", "guarded", "guarded", "guarded"),
		addonProxy("cilium", "true", "https://helm.cilium.io", "cilium", "kube-system", "cilium"),
		// Live proxies without hydra's addon label (made or relabelled by
		// hand), each rendered below as an addon of hydra's.
		unlabelled(addonProxy("bare-cni", "false", "https://helm.cilium.io", "cilium", "kube-system", "cilium")),
		unlabelled(addonProxy("adopted", "", "https://example.test/charts", "adopted", "adopted", "adopted")),
	}
	m := &Manager{C: fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(live...).Build()}
	for _, tc := range []struct {
		name     string
		rendered *unstructured.Unstructured
		allow    []string
		want     string // "" = no reinstall; "refused" or "reinstall"
		why      string
	}{
		{"version and values only: an upgrade", addonProxy("keda", "true", "https://kedacore.github.io/charts", "keda", "keda", "keda"), nil, "", ""},
		{"new proxy", addonProxy("new", "true", "https://x.test", "new", "new", "new"), nil, "", ""},
		{"protected, repo moved", addonProxy("keda", "true", "oci://ghcr.io/kedacore/charts", "keda", "keda", "keda"), nil, "refused", "--allow-remove=keda"},
		{"protected, namespace changed", addonProxy("keda", "true", "https://kedacore.github.io/charts", "keda", "other", "keda"), nil, "refused", `namespace: "keda" -> "other"`},
		{"protected, release renamed, allowed", addonProxy("keda", "true", "https://kedacore.github.io/charts", "keda", "keda", "keda2"), []string{"keda"}, "reinstall", "allowed by --allow-remove=keda"},
		{"protected, another addon allowed", addonProxy("keda", "true", "https://kedacore.github.io/charts", "keda2", "keda", "keda"), []string{"demo"}, "refused", ""},
		// The live label decides, not the rendered one: un-protecting and
		// reinstalling in one apply is refused.
		{"live protected, rendered unprotected", addonProxy("keda", "false", "https://kedacore.github.io/charts", "keda", "other", "keda"), nil, "refused", ""},
		{"protected in the same edit as the change", addonProxy("demo", "true", "https://example.test/charts", "demo2", "demo", "demo"), nil, "refused", "--allow-remove=demo"},
		{"unprotected, chart changed", addonProxy("demo", "false", "https://example.test/charts", "demo2", "demo", "demo"), nil, "reinstall", "unprotected"},
		{"unlabelled, unprotected in the catalogue", addonProxy("plain", "false", "https://other.test", "plain", "plain", "plain"), nil, "reinstall", ""},
		{"unlabelled, protected in the catalogue", addonProxy("guarded", "true", "https://other.test", "guarded", "guarded", "guarded"), nil, "refused", ""},
		{"the CNI, even allowed", addonProxy("cilium", "true", "https://mirror.test/cilium", "cilium", "kube-system", "cilium"), []string{"cilium"}, "refused", "this is the CNI"},
		// The rendered proxy's label names the CNI even when the live one
		// lost it, and its own "false" does not unprotect it.
		{"the CNI, live unlabelled", renamed(addonProxy("cilium", "true", "https://mirror.test/cilium", "cilium", "kube-system", "cilium"), "c-bare-cni"), nil, "refused", "this is the CNI"},
		// An unlabelled live proxy is protected, and named by the rendered
		// label in the message and for the flag.
		{"live unlabelled, protected", renamed(addonProxy("keda", "false", "https://example.test/charts", "adopted", "moved", "adopted"), "c-adopted"), nil, "refused", "--allow-remove=keda"},
		{"live unlabelled, allowed by the rendered name", renamed(addonProxy("keda", "false", "https://example.test/charts", "adopted", "moved", "adopted"), "c-adopted"), []string{"keda"}, "reinstall", "allowed by --allow-remove=keda"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs, err := m.Reinstalls(ctx, []*unstructured.Unstructured{tc.rendered}, tc.allow)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if len(rs) == 1 {
				got = "reinstall"
				if rs[0].Refused {
					got = "refused"
				}
			}
			if got != tc.want || len(rs) > 1 {
				t.Fatalf("got %v", rs)
			}
			if got != "" && !strings.Contains(rs[0].String(), tc.why) {
				t.Errorf("%s does not mention %q", rs[0], tc.why)
			}
			if err := ReinstallRefusals(rs); (err != nil) != (got == "refused") {
				t.Errorf("ReinstallRefusals: %v", err)
			}
		})
	}
}
