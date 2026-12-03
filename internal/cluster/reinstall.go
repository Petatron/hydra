package cluster

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Petatron/hydra/internal/render"
)

// reinstallFields are the HelmChartProxy fields whose change makes Cluster
// API Add-on Provider Helm delete and recreate the release rather than
// upgrade it (v0.6.6, shouldReinstallHelmRelease): the release is
// uninstalled first, and with it any CRDs it carries and every custom
// resource of theirs.
var reinstallFields = []string{"chartName", "repoURL", "releaseName", "namespace"}

// proxySpec reads a string field of a HelmChartProxy's spec.
func proxySpec(o *unstructured.Unstructured, field string) string {
	spec, _ := o.Object["spec"].(map[string]any)
	v, _ := spec[field].(string)
	return v
}

// Reinstall is an addon whose proxy apply would change in a field that
// makes CAAPH uninstall and reinstall its release.
type Reinstall struct {
	// Name is the HelmChartProxy; Addon its addon.
	Name, Addon string
	// Changed lists the fields, as "field: live -> rendered".
	Changed []string
	// Refused is set when the addon is protected (or the CNI) and not
	// allowed; Why says why and what to do.
	Refused bool
	Why     string
}

// String is the reinstall as plan prints it and apply refuses or notes it.
func (r Reinstall) String() string {
	refused := ""
	if r.Refused {
		refused = "refused "
	}
	return fmt.Sprintf("%sreinstall HelmChartProxy %s (%s; %s)", refused, r.Name, strings.Join(r.Changed, ", "), r.Why)
}

// Reinstalls compares each addon proxy in objs with its live proxy and
// returns those whose chart, repository, release name or namespace would
// change: CAAPH uninstalls such a release before installing it again, so a
// protected addon needs --allow-remove=<addon>, and the CNI is never
// reinstalled (PET-108). allowRemove is apply's --allow-remove; create passes
// nil. Nothing is changed.
func (m *Manager) Reinstalls(ctx context.Context, objs []*unstructured.Unstructured, allowRemove []string) ([]Reinstall, error) {
	var out []Reinstall
	for _, o := range objs {
		if o.GetKind() != render.KindHelmChartProxy {
			continue
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(hcpGVK)
		switch err := m.C.Get(ctx, client.ObjectKey{Namespace: o.GetNamespace(), Name: o.GetName()}, live); {
		case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
			continue
		case err != nil:
			return nil, fmt.Errorf("reading HelmChartProxy %s/%s: %w", o.GetNamespace(), o.GetName(), err)
		}
		// A proxy being deleted is uninstalling already; one naming no chart
		// or repository never installed anything (CAAPH's CRD requires both)
		// and has no release to lose.
		if live.GetDeletionTimestamp() != nil || proxySpec(live, "chartName") == "" || proxySpec(live, "repoURL") == "" {
			continue
		}
		var changed []string
		for _, f := range reinstallFields {
			if was, now := proxySpec(live, f), proxySpec(o, f); was != now {
				changed = append(changed, fmt.Sprintf("%s: %q -> %q", f, was, now))
			}
		}
		if len(changed) == 0 {
			continue
		}
		// Protection is the live proxy's, or the rendered one's when this
		// edit protects it: a live proxy without hydra's addon label (made
		// or relabelled by hand) is judged as uncatalogued, so it is
		// protected unless its own hydra.io/protected says "false". The
		// addon's name, for the flag and the messages, falls back to the
		// rendered proxy's label.
		liveAddon := live.GetLabels()[render.AddonLabelKey]
		entry, known := lookupAddon(liveAddon)
		addon := liveAddon
		if addon == "" {
			addon = o.GetLabels()[render.AddonLabelKey]
		}
		rendered, renderedKnown := lookupAddon(o.GetLabels()[render.AddonLabelKey])
		r := Reinstall{Name: o.GetNamespace() + "/" + o.GetName(), Addon: addon, Changed: changed}
		switch {
		case (known && entry.CNI) || rendered.CNI:
			r.Refused = true
			r.Why = fmt.Sprintf("this is the CNI (%s): CAAPH would uninstall it from the running cluster before installing it again, so no flag allows it", addon)
		// Protection declared in the same edit as the change counts too.
		case !proxyProtected(live, entry, known) && !proxyProtected(o, rendered, renderedKnown):
			r.Why = "CAAPH uninstalls the release and installs it afresh; it is unprotected, so apply goes ahead"
		case addon != "" && slices.Contains(allowRemove, addon):
			r.Why = "CAAPH uninstalls the release and installs it afresh; allowed by --allow-remove=" + addon
		default:
			r.Refused = true
			r.Why = fmt.Sprintf("CAAPH would uninstall the release, and any CRDs it carries with every resource of theirs, before installing it again, and addon %s is protected. Put the field back, or run `hydra cluster apply --allow-remove=%s` to reinstall it", addon, addon)
		}
		out = append(out, r)
	}
	return out, nil
}

// ReinstallRefusals returns the refused reinstalls as one error, or nil.
func ReinstallRefusals(rs []Reinstall) error {
	var lines []string
	for _, r := range rs {
		if r.Refused {
			lines = append(lines, r.String())
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return fmt.Errorf("not applying: these addons would be uninstalled and installed again:\n  %s", strings.Join(lines, "\n  "))
}
