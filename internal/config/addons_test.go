package config

import (
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/Petatron/hydra/internal/addons"
)

const fullKeda = `
  addons:
    - name: keda
      repoURL: https://kedacore.github.io/charts
      chart: keda
      version: 2.21.1
      namespace: keda
`

func TestFullAddonDefaults(t *testing.T) {
	c, err := Parse([]byte(valid + fullKeda))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Spec.Addons[0].ResolveAddon()
	want := addons.Resolved{Name: "keda", RepoURL: "https://kedacore.github.io/charts", Chart: "keda",
		ReleaseName: "keda", Namespace: "keda", Version: "2.21.1", Values: map[string]any{}, Protected: true}
	if !reflect.DeepEqual(r, want) {
		t.Errorf("got %+v\nwant %+v", r, want)
	}
	// A full entry named like a catalogue addon keeps its own version: a
	// hydra release must not change it.
	_, err = Parse([]byte(valid + strings.Replace(fullKeda, "      version: 2.21.1\n", "", 1)))
	if err == nil || !strings.Contains(err.Error(), "spec.addons[0].version: is required") {
		t.Errorf("a full entry without a version: %v", err)
	}
}

func TestFullAddonOptionalFields(t *testing.T) {
	c, err := Parse([]byte(valid + fullKeda + `      releaseName: autoscaling
      protected: false
      values:
        operator: {replicaCount: 2}
        list: [a, b]
`))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Spec.Addons[0].ResolveAddon()
	if r.ReleaseName != "autoscaling" || r.Protected || r.Catalogued {
		t.Errorf("got %+v", r)
	}
	if got, _ := yaml.Marshal(r.Values); string(got) != "list:\n- a\n- b\noperator:\n  replicaCount: 2\n" {
		t.Errorf("values: %s", got)
	}
}

func TestFullAddonRejects(t *testing.T) {
	for _, tc := range []struct{ name, from, to, want string }{
		{"no repo", "      repoURL: https://kedacore.github.io/charts\n", "", "repoURL: is required"},
		{"http repo", "https://kedacore", "http://kedacore", "must be an https:// Helm repository or an oci:// registry"},
		{"git repo", "https://kedacore.github.io/charts", "git@github.com:kedacore/charts", "must be an https://"},
		{"credentials in the URL", "https://kedacore", "https://user:pass@kedacore", "must not carry credentials"},
		{"query in the URL", "/charts\n", "/charts?token=x\n", "query or fragment"},
		{"no chart", "      chart: keda\n", "", "chart: is required"},
		{"chart with a path", "chart: keda", "chart: kedacore/keda", "is not a chart name"},
		{"version range", "version: 2.21.1", "version: ^2.21.0", "exact chart version"},
		{"version wildcard", "version: 2.21.1", "version: 2.21.x", "exact chart version"},
		{"no namespace", "      namespace: keda\n", "", "namespace: is required"},
		{"bad namespace", "namespace: keda", "namespace: Keda_NS", "namespace"},
		{"long release name", "namespace: keda\n", "namespace: keda\n      releaseName: " + strings.Repeat("r", 54) + "\n", "Helm allows 53"},
		{"params in a full entry", "namespace: keda\n", "namespace: keda\n      params: {x: 1}\n", "params: belong to the name-only catalogue form"},
		{"templated value", "namespace: keda\n", "namespace: keda\n      values: {image: {tag: '{{ .Cluster.metadata.name }}'}}\n", "values.image.tag: must not contain {{"},
		{"templated key", "namespace: keda\n", "namespace: keda\n      values: {'{{x}}': 1}\n", "must not contain {{"},
		{"templated list item", "namespace: keda\n", "namespace: keda\n      values: {args: [ok, '{{x}}']}\n", "values.args[1]: must not contain {{"},
		{"the CNI as a user addon", "- name: keda", "- name: cilium", "is the CNI"},
		{"underscore in a chart name", "chart: keda", "chart: my_keda", "is not a chart name"},
		{"upper-case OCI scheme", "https://kedacore.github.io/charts", "OCI://ghcr.io/kedacore/charts", "must be an https://"},
		{"protected on a catalogue name", "      repoURL: https://kedacore.github.io/charts\n      chart: keda\n", "", "names a catalogue addon, which takes only version and params"},
		{"empty host with a port", "https://kedacore.github.io/charts", "https://:443/charts", "must be an https://"},
		{"space in the URL", "https://kedacore.github.io/charts", "https://kedacore.github.io/my charts", "must be an https://"},
		{"bare ? in the URL", "/charts\n", "/charts?\n", "query or fragment"},
		{"bare # in the URL", "/charts\n", "/charts#\n", "query or fragment"},
		{"double dot in a chart name", "chart: keda", "chart: a..b", "is not a chart name"},
		{"dot-dash in a chart name", "chart: keda", "chart: a.-b", "is not a chart name"},
		{"unknown field", "namespace: keda\n", "namespace: keda\n      valuesFile: x.yaml\n", "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(fullKeda, tc.from) {
				t.Fatalf("test bug: %q not in the entry", tc.from)
			}
			_, err := Parse([]byte(valid + strings.Replace(fullKeda, tc.from, tc.to, 1)))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error does not mention %q:\n%v", tc.want, err)
			}
		})
	}
}

func TestAddonsMustNotShareARelease(t *testing.T) {
	two := fullKeda + `    - name: keda-again
      repoURL: oci://ghcr.io/kedacore/charts
      chart: keda
      version: 2.21.1
      namespace: keda
      releaseName: keda
`
	_, err := Parse([]byte(valid + two))
	if err == nil || !strings.Contains(err.Error(), "installs release keda in namespace keda, as spec.addons[0] does") {
		t.Errorf("got %v", err)
	}
	// Nor the CNI's release.
	cni := strings.Replace(valid, "    bridges: [br0]\n", "    bridges: [br0]\n    cni: hydra\n", 1) + `  addons:
    - name: my-cilium
      repoURL: https://helm.cilium.io
      chart: cilium
      version: 1.19.1
      namespace: kube-system
      releaseName: cilium
`
	if _, err := Parse([]byte(cni)); err == nil || !strings.Contains(err.Error(), "the CNI (spec.network.cni)") {
		t.Errorf("CNI release: %v", err)
	}
}

// The deprecation note prints a full form; pasted back in, it must resolve to
// exactly what the name-only entry did (only Catalogued differs), so moving
// to it changes no proxy spec and reinstalls nothing (PET-108).
func TestNameOnlyFormMatchesItsFullForm(t *testing.T) {
	for _, name := range addons.Names() {
		entry, _ := addons.Lookup(name)
		for _, version := range entry.Versions {
			t.Run(name+"@"+version, func(t *testing.T) {
				c, err := Parse([]byte(valid + "  addons:\n    - name: " + name + "\n      version: " + version + "\n"))
				if err != nil {
					t.Fatal(err)
				}
				notes := c.AddonNotes()
				if len(notes) != 1 || !strings.Contains(notes[0], "deprecated") {
					t.Fatalf("notes: %v", notes)
				}
				full := notes[0][strings.Index(notes[0], "\n")+1:]
				c2, err := Parse([]byte(valid + "  addons:\n" + full + "\n"))
				if err != nil {
					t.Fatalf("the printed full form does not parse: %v\n%s", err, full)
				}
				if n := c2.AddonNotes(); len(n) != 1 || strings.Contains(n[0], "deprecated") {
					t.Errorf("the full form is still deprecated: %v", n)
				}
				before, after := c.Spec.Addons[0].ResolveAddon(), c2.Spec.Addons[0].ResolveAddon()
				if !before.Catalogued || after.Catalogued {
					t.Errorf("catalogued: %v then %v", before.Catalogued, after.Catalogued)
				}
				before.Catalogued = false
				// Values decoded from YAML hold []any where the catalogue
				// built []string; what is rendered is their YAML.
				vb, _ := yaml.Marshal(before.Values)
				va, _ := yaml.Marshal(after.Values)
				before.Values, after.Values = nil, nil
				if !reflect.DeepEqual(before, after) || string(vb) != string(va) {
					t.Errorf("name-only %+v %s\nfull      %+v %s", before, vb, after, va)
				}
			})
		}
	}
}

func TestCredentialLookingValuesAreNoted(t *testing.T) {
	c, err := Parse([]byte(valid + fullKeda + `      values:
        auth: {adminPassword: hunter2, apiKeySecretName: keda-api}
        tokenTTL: 3600
`))
	if err != nil {
		t.Fatal(err)
	}
	var credential []string
	for _, n := range c.AddonNotes() {
		if strings.Contains(n, "looks like a credential") {
			credential = append(credential, n)
		}
	}
	// apiKeySecretName names a Secret, which is the advice; tokenTTL is a
	// number. Neither is flagged.
	if len(credential) != 1 || !strings.Contains(credential[0], "values.auth.adminPassword") {
		t.Errorf("notes: %v", credential)
	}
}
