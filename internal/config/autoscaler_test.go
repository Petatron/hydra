package config

import (
	"strings"
	"testing"
)

const pools = `  nodePools:
    - name: w
      vcpus: 2
      memory: 4Gi
      diskSize: 20Gi
      autoscaling: {min: 1, max: 3%s}
`

func withPools(extra, scaleDown string) string {
	return valid + extra + strings.Replace(pools, "%s", scaleDown, 1)
}

func TestAutoscalerDefaultsAndRuns(t *testing.T) {
	c, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if c.Spec.Autoscaler != AutoscalerHydra || c.Spec.RunsAutoscaler() {
		t.Errorf("no pools: autoscaler %q, runs %v", c.Spec.Autoscaler, c.Spec.RunsAutoscaler())
	}
	c, err = Parse([]byte(withPools("", "")))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Spec.RunsAutoscaler() || !c.Spec.NodePools[0].Autoscaling.ScalesDown() {
		t.Errorf("an autoscaled pool runs hydra's autoscaler and scales down by default")
	}
	c, err = Parse([]byte(withPools("  autoscaler: external\n", ", scaleDown: false")))
	if err != nil {
		t.Fatal(err)
	}
	if c.Spec.RunsAutoscaler() || c.Spec.NodePools[0].Autoscaling.ScalesDown() {
		t.Error("external runs none; scaleDown: false does not scale down")
	}
	if n := c.AutoscalerNotes(); len(n) != 1 || !strings.Contains(n[0], "pools w stay at their size") {
		t.Errorf("external with autoscaled pools must say who sizes them: %v", n)
	}
}

func TestAutoscalerValidation(t *testing.T) {
	for _, tc := range []struct {
		name, doc, want string
	}{
		{"unknown mode", withPools("  autoscaler: karpenter\n", ""), `must be "hydra" or "external"`},
		{"no pin for the minor", withPools("  kubernetesVersion: v1.99.0\n", ""), "pins no Cluster Autoscaler for Kubernetes v1.99"},
	} {
		if _, err := Parse([]byte(tc.doc)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", tc.name, tc.want, err)
		}
	}
	// No pin matters only when hydra runs one.
	for _, doc := range []string{
		withPools("  kubernetesVersion: v1.99.0\n  autoscaler: external\n", ""),
		valid + "  kubernetesVersion: v1.99.0\n",
	} {
		if _, err := Parse([]byte(doc)); err != nil {
			t.Errorf("want no error, got %v", err)
		}
	}
}
