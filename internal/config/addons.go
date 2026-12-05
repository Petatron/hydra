package config

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/Petatron/hydra/internal/addons"
)

// maxReleaseName is Helm's limit on a release name.
const maxReleaseName = 53

var (
	// chartVersionRE is an exact SemVer 2 version, what Helm requires of a
	// chart version: no ranges, wildcards or constraints.
	chartVersionRE = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	// chartNameRE is a Helm chart name CAAPH can use: it names each
	// HelmReleaseProxy "<chart>-<cluster>-<suffix>", so the chart name must
	// be valid in an object name (no '_').
	chartNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	// credentialKeyRE matches a values key that looks like it holds a
	// credential.
	credentialKeyRE = regexp.MustCompile(`(?i)(passw|secret|token|api[-_]?key|private[-_]?key|credential)`)
	// secretReferenceKeyRE matches a key that names a Secret rather than
	// holding one (existingSecret, apiKeySecretName, tokenSecretRef): the
	// advice, not the risk.
	secretReferenceKeyRE = regexp.MustCompile(`(?i)(^existing|name$|refs?$)`)
)

// ResolveAddon returns an addon as render installs it. It assumes a
// validated config.
func (a AddonSpec) ResolveAddon() addons.Resolved {
	if !a.Full() {
		entry, _ := addons.Lookup(a.Name)
		params, _ := entry.Resolve(a.Params)
		return entry.FromCatalogue(a.Version, params)
	}
	r := addons.Resolved{
		Name: a.Name, RepoURL: a.RepoURL, Chart: a.Chart, ReleaseName: a.ReleaseName,
		Namespace: a.Namespace, Version: a.Version, Values: a.Values, Protected: true,
	}
	if r.ReleaseName == "" {
		r.ReleaseName = a.Name
	}
	if r.Values == nil {
		r.Values = map[string]any{}
	}
	if a.Protected != nil {
		r.Protected = *a.Protected
	}
	return r
}

// AutoscalerNotes are what hydra says about who sizes the autoscaled pools:
// with autoscaler external, that it runs no Cluster Autoscaler for them.
func (c *ClusterConfig) AutoscalerNotes() []string {
	s := &c.Spec
	pools := s.AutoscaledPools()
	if s.Autoscaler != AutoscalerExternal || len(pools) == 0 {
		return nil
	}
	names := make([]string, len(pools))
	for i, p := range pools {
		names[i] = p.Name
	}
	return []string{fmt.Sprintf("spec.autoscaler: external: hydra runs no Cluster Autoscaler, so pools %s stay at their size until one runs for them (node group discovery clusterapi:namespace=%s,clusterName=%s)",
		strings.Join(names, ", "), c.Metadata.Namespace, c.Metadata.Name)}
}

// AddonNotes are what hydra says about spec.addons without refusing it: each
// name-only entry is deprecated, with the full form to write instead (it
// renders the same proxy spec, so switching to it reinstalls nothing), and
// each full entry is installed as declared, not vetted by hydra.
func (c *ClusterConfig) AddonNotes() []string {
	var notes []string
	for i, a := range c.Spec.Addons {
		r := a.ResolveAddon()
		if a.Full() {
			notes = append(notes, fmt.Sprintf("spec.addons[%d] %s: chart %s %s from %s, installed as declared; hydra does not vet it",
				i, a.Name, r.Chart, r.Version, r.RepoURL))
			for _, path := range credentialPaths(a.Values, "values") {
				notes = append(notes, fmt.Sprintf("spec.addons[%d].%s looks like a credential: values are rendered and stored in the HelmChartProxy, readable by anyone who can read hydra.yaml or the management cluster; point the chart at an existing Secret instead", i, path))
			}
			continue
		}
		full := AddonSpec{Name: r.Name, RepoURL: r.RepoURL, Chart: r.Chart, Version: r.Version,
			Namespace: r.Namespace, Values: r.Values, Protected: &r.Protected}
		if r.ReleaseName != r.Name {
			full.ReleaseName = r.ReleaseName
		}
		b, err := yaml.Marshal([]AddonSpec{full})
		if err != nil {
			continue
		}
		notes = append(notes, fmt.Sprintf("spec.addons[%d] %s: naming a catalogue addon is deprecated (PET-108) and will be removed; write it out in full, which renders the same proxy and reinstalls nothing:\n%s",
			i, a.Name, indent(string(b), "    ")))
	}
	return notes
}

func indent(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}

// validateAddons checks spec.addons: unique names that fit the proxy's name,
// each entry valid in its own form, and no two addons sharing a release.
func (c *ClusterConfig) validateAddons(errs *fieldErrors) {
	seen := map[string]bool{}
	releases := map[string]string{}
	if c.Spec.Network.CNI == CNIHydra {
		if cilium, ok := addons.Lookup(addons.Cilium); ok {
			releases[cilium.Namespace+"/"+cilium.ReleaseName] = "the CNI (spec.network.cni)"
		}
	}
	for i, a := range c.Spec.Addons {
		field := fmt.Sprintf("spec.addons[%d]", i)
		if a.Name == addons.Cilium {
			errs.add(field+".name", "%s is the CNI, installed by spec.network.cni: %s (its version is spec.network.ciliumVersion), not listed in spec.addons", a.Name, CNIHydra)
			continue
		}
		var ok bool
		if a.Full() {
			ok = validateFullAddon(errs, field, a)
		} else {
			ok = validateCatalogueAddon(errs, field, a)
		}
		if seen[a.Name] {
			errs.add(field+".name", "%s is listed more than once", a.Name)
		}
		seen[a.Name] = true
		// CAAPH puts the proxy's name, <cluster>-<addon>, in a label value.
		if n := len(c.Metadata.Name) + 1 + len(a.Name); n > validation.LabelValueMaxLength {
			errs.add(field+".name", "%s-%s is %d characters; it names the addon's HelmChartProxy and must fit a label value (%d)", c.Metadata.Name, a.Name, n, validation.LabelValueMaxLength)
		}
		if !ok {
			continue
		}
		r := a.ResolveAddon()
		key := r.Namespace + "/" + r.ReleaseName
		if other, dup := releases[key]; dup {
			errs.add(field, "installs release %s in namespace %s, as %s does; two proxies would fight over one release", r.ReleaseName, r.Namespace, other)
		} else {
			releases[key] = field
		}
	}
}

// validateCatalogueAddon checks the deprecated name-only form against the
// catalogue: known name, an allowed version, declared params.
func validateCatalogueAddon(errs *fieldErrors, field string, a AddonSpec) bool {
	entry, ok := addons.Lookup(a.Name)
	if !ok {
		errs.add(field+".name", "unknown catalogue addon %q (the catalogue has %s); to install any other chart, declare it in full with repoURL, chart, version and namespace", a.Name, strings.Join(addons.Names(), ", "))
		return false
	}
	valid := true
	if !slices.Contains(entry.Versions, a.Version) {
		errs.add(field+".version", "%s allows %s, got %q", a.Name, strings.Join(entry.Versions, ", "), a.Version)
		valid = false
	}
	_, problems := entry.Resolve(a.Params)
	for _, p := range problems {
		errs.add(field, "%s", p)
		valid = false
	}
	return valid
}

// validateFullAddon checks a full entry: every field it needs, each well
// formed, nothing that would leak a credential into rendered output, and no
// values CAAPH would template.
func validateFullAddon(errs *fieldErrors, field string, a AddonSpec) bool {
	n := len(*errs)
	if a.RepoURL == "" && a.Chart == "" {
		if _, ok := addons.Lookup(a.Name); ok {
			errs.add(field, "%s names a catalogue addon, which takes only version and params; protected, values, namespace and releaseName belong to a full entry, which also sets repoURL and chart. Drop those fields and hydra validate prints the full entry for %s", a.Name, a.Name)
			return false
		}
	}
	dnsLabel(errs, field+".name", a.Name)
	if len(a.Params) > 0 {
		errs.add(field+".params", "belong to the name-only catalogue form; a full entry sets values")
	}
	switch u, err := url.Parse(a.RepoURL); {
	case a.RepoURL == "":
		errs.add(field+".repoURL", "is required: an https:// Helm repository or an oci:// registry")
	// CAAPH tells an OCI registry from a Helm repository by the literal,
	// lower-case prefix "oci://", so the scheme is checked as written.
	case err != nil || (!strings.HasPrefix(a.RepoURL, "https://") && !strings.HasPrefix(a.RepoURL, "oci://")) || u.Hostname() == "" || strings.ContainsFunc(a.RepoURL, unicode.IsSpace):
		errs.add(field+".repoURL", "must be an https:// Helm repository or an oci:// registry, got %q", a.RepoURL)
	case u.User != nil:
		// Rendered output is shareable (rules: never render secrets).
		errs.add(field+".repoURL", "must not carry credentials; private repositories are not supported yet")
	case u.RawQuery != "" || u.ForceQuery || strings.Contains(a.RepoURL, "#"):
		errs.add(field+".repoURL", "must not carry a query or fragment, got %q", a.RepoURL)
	}
	switch {
	case a.Chart == "":
		errs.add(field+".chart", "is required")
	case !chartNameRE.MatchString(a.Chart) || len(validation.IsDNS1123Subdomain(a.Chart)) > 0:
		errs.add(field+".chart", "%q is not a chart name CAAPH can use: it names objects, so lowercase letters, digits, '-' and '.', starting and ending with a letter or digit, with no '..', '.-' or '-.'", a.Chart)
	}
	switch {
	case a.Version == "":
		errs.add(field+".version", "is required: an exact chart version, so a chart release never changes the cluster by itself")
	case !chartVersionRE.MatchString(a.Version):
		errs.add(field+".version", "must be an exact chart version such as 2.21.1 (no ranges or wildcards), got %q", a.Version)
	}
	if a.Namespace == "" {
		errs.add(field+".namespace", "is required")
	} else {
		dnsLabel(errs, field+".namespace", a.Namespace)
	}
	release := a.ReleaseName
	if release == "" {
		release = a.Name
	}
	dnsLabel(errs, field+".releaseName", release)
	if len(release) > maxReleaseName {
		errs.add(field+".releaseName", "%q is %d characters; Helm allows %d", release, len(release), maxReleaseName)
	}
	for _, path := range templated(a.Values, "values") {
		errs.add(field+"."+path, "must not contain {{: CAAPH runs values through Go templating, and render must show exactly what is installed")
	}
	return len(*errs) == n
}

// credentialPaths returns the paths in v whose key looks like it names a
// credential and whose value is a non-empty string.
func credentialPaths(v any, path string) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(t)) {
			p := path + "." + k
			if s, ok := t[k].(string); ok && s != "" && credentialKeyRE.MatchString(k) && !secretReferenceKeyRE.MatchString(k) {
				out = append(out, p)
			}
			out = append(out, credentialPaths(t[k], p)...)
		}
	case []any:
		for i, e := range t {
			out = append(out, credentialPaths(e, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return out
}

// templated returns the paths in v whose key or string value contains "{{".
func templated(v any, path string) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(t)) {
			p := path + "." + k
			if strings.Contains(k, "{{") {
				out = append(out, p)
			}
			out = append(out, templated(t[k], p)...)
		}
	case []any:
		for i, e := range t {
			out = append(out, templated(e, fmt.Sprintf("%s[%d]", path, i))...)
		}
	case string:
		if strings.Contains(t, "{{") {
			out = append(out, path)
		}
	}
	return out
}
