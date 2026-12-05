package ciaccess

import (
	"slices"
	"strings"
	"testing"

	"github.com/Petatron/hydra/internal/addons"
	"github.com/Petatron/hydra/internal/config"
	"github.com/Petatron/hydra/internal/render"
)

// verbList is the rule plan and prune need in every namespace.
const verbList = "list"

const autoscaled = `  nodePools:
    - {name: w, vcpus: 2, memory: 4Gi, diskSize: 20Gi, autoscaling: {min: 1, max: 3}}
`

// rulesFor are the Role's rules over a resource, as "verbs[@names]".
func rulesFor(role map[string]any, resource string) []string {
	var out []string
	for _, r := range role["rules"].([]any) {
		rule := r.(map[string]any)
		if !slices.Contains(rule["resources"].([]any), any(resource)) {
			continue
		}
		var verbs, names []string
		for _, v := range rule["verbs"].([]any) {
			verbs = append(verbs, v.(string))
		}
		rn, _ := rule["resourceNames"].([]any)
		for _, n := range rn {
			names = append(names, n.(string))
		}
		s := strings.Join(verbs, ",")
		if len(names) > 0 {
			s += "@" + strings.Join(names, ",")
		}
		out = append(out, s)
	}
	return out
}

// A cluster hydra runs the autoscaler for gets its four objects' rights in
// its namespace, writes pinned by name, and the policy lists it; a cluster
// without one gets none of them.
func TestRenderAutoscalerAccess(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	out, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{
		workload(t, "wl1", "team-a", autoscaled),
		workload(t, "wl2", "team-b", autoscaled+"  autoscaler: external\n"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	objs := objects(t, out)
	a := objs["Role team-a/hydra-ci"]
	for _, res := range []string{"serviceaccounts", "deployments", "rolebindings"} {
		if got := rulesFor(a, res); !slices.Equal(got, []string{verbList, "create", "get,patch,update,delete@wl1-cluster-autoscaler"}) {
			t.Errorf("team-a %s: %v", res, got)
		}
	}
	if got := rulesFor(a, "roles"); !slices.Equal(got, []string{verbList, "create", "get,patch,update,delete@wl1-cluster-autoscaler", "escalate,bind@wl1-cluster-autoscaler"}) {
		t.Errorf("team-a roles: %v", got)
	}
	b := objs["Role team-b/hydra-ci"]
	for _, res := range []string{"serviceaccounts", "deployments", "roles", "rolebindings"} {
		if got := rulesFor(b, res); !slices.Equal(got, []string{verbList}) {
			t.Errorf("team-b (autoscaler: external) %s: %v", res, got)
		}
	}
	if !strings.Contains(string(out), `expression: "['team-a/wl1']"`) {
		t.Error("the guard does not list team-a/wl1 as the only autoscaled cluster")
	}
	if !strings.Contains(string(out), `- name: scalable
      expression: "{'team-a/wl1': ['wl1-w']}"`) {
		t.Error("the guard must pin wl1's scale rights to its autoscaled pool wl1-w, by name")
	}
	if !strings.Contains(string(out), "c.args == ['--cloud-provider=clusterapi', '--kubeconfig=/etc/kubernetes/workload/value', '--clusterapi-cloud-config-authoritative', '--node-group-auto-discovery=clusterapi:namespace=' + request.namespace + ',clusterName=' + variables.cl + '',") {
		t.Error("the guard must admit exactly render.AutoscalerArgs, so no --cloud-config points the management side at the admin kubeconfig")
	}
	if !strings.Contains(string(out), "c.image in ['"+addons.ClusterAutoscalerRepository+":v1.35.2']") {
		t.Error("the guard must admit only the pinned autoscaler images")
	}
	if objs["ValidatingAdmissionPolicy /"+render.MachinePolicyName] == nil || objs["ValidatingAdmissionPolicyBinding /"+render.MachinePolicyName] == nil {
		t.Error("the Machine policy is not rendered with the access")
	}
	if got := rulesFor(objs["ClusterRole /hydra-ci"], "validatingadmissionpolicies"); !slices.Equal(got, []string{"get@" + render.MachinePolicyName}) {
		t.Errorf("CI must read the Machine policy, and nothing else of its kind: %v", got)
	}
}

// The management cluster's own autoscaler may be planned (dry runs need the
// rights) but is never in the guard's list, so a real write is refused.
func TestRenderPlansTheManagementAutoscaler(t *testing.T) {
	mg := mustParse(t, mgmtDoc+autoscaled)
	out, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg}})
	if err != nil {
		t.Fatal(err)
	}
	if got := rulesFor(objects(t, out)["Role default/hydra-ci"], "deployments"); !slices.Contains(got, "get,patch,update,delete@mgmt-cluster-autoscaler") {
		t.Errorf("plan of mgmt's autoscaler needs its rights: %v", got)
	}
	if !strings.Contains(string(out), `- name: autoscaled
      expression: "[]"`) {
		t.Error("the management cluster's autoscaler must not be writable")
	}
}

// Two clusters whose MachineDeployment names could collide are refused:
// the guard pins scale rights by exact name.
func TestRenderRefusesAnAutoscalerPrefixShared(t *testing.T) {
	mg := mustParse(t, mgmtDoc)
	for _, tc := range []struct {
		name     string
		clusters []*config.ClusterConfig
	}{
		{"another workload", []*config.ClusterConfig{workload(t, "edge", "team-a", autoscaled), workload(t, "edge-gpu", "team-a", "")}},
		{"the other way round", []*config.ClusterConfig{workload(t, "edge-gpu", "team-a", autoscaled), workload(t, "edge", "team-a", "")}},
		{"the management cluster", []*config.ClusterConfig{mustParse(t, strings.Replace(mgmtDoc, "name: mgmt", "name: hub-mgmt", 1)), workload(t, "hub", "default", autoscaled)}},
	} {
		in := Input{Management: mg, Clusters: tc.clusters}
		if tc.name == "the management cluster" {
			in.Management = tc.clusters[0]
		}
		if _, err := Render(in); err == nil || !strings.Contains(err.Error(), "could share a name") {
			t.Errorf("%s: got %v", tc.name, err)
		}
	}
	// Apart in namespaces, or with neither autoscaled by hydra, they are fine.
	if _, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{workload(t, "edge", "team-a", autoscaled), workload(t, "edge-gpu", "team-b", "")}}); err != nil {
		t.Error(err)
	}
	if _, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{workload(t, "edge", "team-a", ""), workload(t, "edge-gpu", "team-a", "")}}); err != nil {
		t.Error(err)
	}
}
