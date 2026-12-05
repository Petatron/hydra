package render

import (
	"bytes"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/Petatron/hydra/internal/addons"
	"github.com/Petatron/hydra/internal/config"
)

// rendered returns every rendered document as a map, by "Kind name".
func rendered(t *testing.T, c *config.ClusterConfig) map[string]map[string]any {
	t.Helper()
	out, err := Render(c, Options{})
	if err != nil {
		t.Fatal(err)
	}
	objs := map[string]map[string]any{}
	for doc := range bytes.SplitSeq(out, []byte("\n---\n")) {
		var m map[string]any
		if err := yaml.Unmarshal(doc, &m); err != nil {
			t.Fatal(err)
		}
		if len(m) == 0 {
			continue
		}
		objs[m["kind"].(string)+" "+m["metadata"].(map[string]any)["name"].(string)] = m
	}
	return objs
}

func dig(m map[string]any, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

// hydra renders the autoscaler only for a cluster with an autoscaled pool
// and autoscaler hydra; it scales exactly those pools.
func TestAutoscalerRenderedOnlyWhenHydraRunsIt(t *testing.T) {
	c := load(t, "../../examples/workload-managed-network.yaml")
	objs := rendered(t, c)
	for _, kind := range []string{"ServiceAccount", "Role", "RoleBinding", "Deployment"} {
		if objs[kind+" demo-cluster-autoscaler"] == nil {
			t.Errorf("no %s demo-cluster-autoscaler", kind)
		}
	}
	d := objs["Deployment demo-cluster-autoscaler"]
	image, _ := addons.ClusterAutoscalerImage(c.Spec.KubernetesMinor())
	ctr := dig(d, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	if ctr["image"] != image {
		t.Errorf("image %v, want %s", ctr["image"], image)
	}
	args := strings.Join(func() []string {
		raw := ctr["args"].([]any)
		s := make([]string, 0, len(raw))
		for _, a := range raw {
			s = append(s, a.(string))
		}
		return s
	}(), " ")
	for _, want := range []string{"--kubeconfig=/etc/kubernetes/workload/value", "--clusterapi-cloud-config-authoritative",
		"--node-group-auto-discovery=clusterapi:namespace=demo,clusterName=demo", "--skip-nodes-with-local-storage=true"} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %s: %s", want, args)
		}
	}
	if strings.Contains(args, "--cloud-config") {
		t.Error("the management side is in-cluster: no --cloud-config")
	}
	vols := dig(d, "spec", "template", "spec", "volumes").([]any)
	if len(vols) != 1 || dig(vols[0].(map[string]any), "secret", "secretName") != "demo-kubeconfig" {
		t.Errorf("volumes %v, want only the demo-kubeconfig Secret", vols)
	}
	var scaled []any
	for _, r := range objs["Role demo-cluster-autoscaler"]["rules"].([]any) {
		if names, ok := r.(map[string]any)["resourceNames"]; ok {
			scaled = names.([]any)
		}
	}
	if len(scaled) != 2 || scaled[0] != "demo-system" || scaled[1] != "demo-compute" {
		t.Errorf("scale resourceNames %v, want the two autoscaled pools", scaled)
	}

	c.Spec.Autoscaler = config.AutoscalerExternal
	for k := range rendered(t, c) {
		if strings.HasSuffix(k, config.AutoscalerSuffix) {
			t.Errorf("autoscaler: external rendered %s", k)
		}
	}
	c = load(t, "../../examples/hydra-mgmt.yaml")
	for k := range rendered(t, c) {
		if strings.HasSuffix(k, config.AutoscalerSuffix) {
			t.Errorf("a cluster with no autoscaled pool rendered %s", k)
		}
	}
}

// scaleDown: false exempts the pool by annotation and labels its Machines;
// a pool that scales down carries neither.
func TestScaleDownFalse(t *testing.T) {
	objs := rendered(t, load(t, "../../examples/workload-managed-network.yaml"))
	const threshold = "cluster.x-k8s.io/autoscaling-options-scaledownutilizationthreshold"
	sys, compute := objs["MachineDeployment demo-system"], objs["MachineDeployment demo-compute"]
	if dig(sys, "metadata", "annotations", threshold) != "0" || dig(sys, "spec", "template", "metadata", "labels", ScaleDownLabelKey) != "false" {
		t.Errorf("demo-system (scaleDown: false) lacks the exemption: %v", sys["metadata"])
	}
	if dig(compute, "metadata", "annotations", threshold) != nil || dig(compute, "spec", "template", "metadata", "labels", ScaleDownLabelKey) != nil {
		t.Error("demo-compute scales down, yet carries the exemption")
	}
	// Threshold 0 alone lets an empty node go on Cluster Autoscaler >=1.35
	// (at or below the threshold): the unneeded and unready times hold it.
	for _, opt := range []string{"scaledownunneededtime", "scaledownunreadytime"} {
		key := "cluster.x-k8s.io/autoscaling-options-" + opt
		if dig(sys, "metadata", "annotations", key) != "87600h" {
			t.Errorf("demo-system (scaleDown: false) lacks %s", key)
		}
		if dig(compute, "metadata", "annotations", key) != nil {
			t.Errorf("demo-compute scales down, yet carries %s", key)
		}
	}
}

// The policy is versioned on both objects, and keys on the names render
// uses.
func TestMachinePolicy(t *testing.T) {
	out := string(MachinePolicy())
	for _, want := range []string{
		"name: " + MachinePolicyName,
		MachinePolicyVersionKey + `: "` + MachinePolicyVersion + `"`,
		"endsWith('" + config.AutoscalerSuffix + "')",
		"'" + ScaleDownLabelKey + "' in variables.oldLabels",
		"policyName: " + MachinePolicyName,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("policy lacks %q", want)
		}
	}
	if strings.Count(out, "\n---\n")+1 != 2 || !strings.HasPrefix(out, "---\n") {
		t.Error("want two documents, each starting ---")
	}
}
