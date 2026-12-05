package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Petatron/hydra/internal/cluster"
	"github.com/Petatron/hydra/internal/config"
	"github.com/Petatron/hydra/internal/render"
)

func autoscalerFixture(t *testing.T) (*config.ClusterConfig, []*unstructured.Unstructured) {
	t.Helper()
	raw, err := os.ReadFile("../../examples/workload-managed-network.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	out, err := render.Render(cfg, render.Options{CLIVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	objs, err := cluster.Objects(out)
	if err != nil {
		t.Fatal(err)
	}
	ca := autoscalerObjects(cfg, objs)
	if len(ca) != 4 {
		t.Fatalf("want the 4 autoscaler objects, got %d", len(ca))
	}
	return cfg, ca
}

func schemeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

// The source's autoscaler is removed only once the target's is applied, and
// never when the target lacks the machine policy.
func TestMoveAutoscaler(t *testing.T) {
	cfg, ca := autoscalerFixture(t)
	name := config.AutoscalerName(cfg.Metadata.Name)
	srcDeployment := func() client.Object {
		return &appsv1.Deployment{ObjectMeta: metaWithClusterLabel(cfg.Metadata.Namespace, name, cfg.Metadata.Name)}
	}
	ctx := context.Background()
	orig := waitAutoscaler
	t.Cleanup(func() { waitAutoscaler = orig })
	waitAutoscaler = func(context.Context, *cluster.Manager, string, string) error { return nil }

	t.Run("moves", func(t *testing.T) {
		sc := schemeClient(t, srcDeployment())
		tc := schemeClient(t, machinePolicyObjects()...)
		var out bytes.Buffer
		src := &target{m: &cluster.Manager{C: sc, Out: &out}, source: "bootstrap cluster"}
		if err := moveAutoscaler(ctx, &out, src, tc, cfg.Metadata, ca, "t.kubeconfig"); err != nil {
			t.Fatalf("%v\n%s", err, &out)
		}
		if err := tc.Get(ctx, client.ObjectKey{Namespace: cfg.Metadata.Namespace, Name: name}, &appsv1.Deployment{}); err != nil {
			t.Errorf("target has no autoscaler: %v", err)
		}
		if err := sc.Get(ctx, client.ObjectKey{Namespace: cfg.Metadata.Namespace, Name: name}, &appsv1.Deployment{}); err == nil {
			t.Error("the source's autoscaler still runs")
		}
	})

	t.Run("target never available", func(t *testing.T) {
		waitAutoscaler = func(context.Context, *cluster.Manager, string, string) error {
			return errors.New("Deployment ns/x did not become available within 5m0s: 0 of 1 pods available")
		}
		t.Cleanup(func() { waitAutoscaler = func(context.Context, *cluster.Manager, string, string) error { return nil } })
		sc := schemeClient(t, srcDeployment())
		tc := schemeClient(t, machinePolicyObjects()...)
		var out bytes.Buffer
		src := &target{m: &cluster.Manager{C: sc, Out: &out}, source: "bootstrap cluster"}
		err := moveAutoscaler(ctx, &out, src, tc, cfg.Metadata, ca, "t.kubeconfig")
		if err == nil || !strings.Contains(err.Error(), "The source's keeps running") {
			t.Fatalf("want the availability refusal, got %v", err)
		}
		if err := sc.Get(ctx, client.ObjectKey{Namespace: cfg.Metadata.Namespace, Name: name}, &appsv1.Deployment{}); err != nil {
			t.Errorf("the source's autoscaler was removed though the target's never ran: %v", err)
		}
	})

	t.Run("target without the machine policy", func(t *testing.T) {
		sc := schemeClient(t, srcDeployment())
		tc := schemeClient(t)
		var out bytes.Buffer
		src := &target{m: &cluster.Manager{C: sc, Out: &out}, source: "bootstrap cluster"}
		err := moveAutoscaler(ctx, &out, src, tc, cfg.Metadata, ca, "t.kubeconfig")
		if err == nil || !strings.Contains(err.Error(), "not started there") {
			t.Fatalf("want the policy refusal, got %v", err)
		}
		if err := sc.Get(ctx, client.ObjectKey{Namespace: cfg.Metadata.Namespace, Name: name}, &appsv1.Deployment{}); err != nil {
			t.Errorf("the source's autoscaler was removed before the target's ran: %v", err)
		}
	})

	t.Run("external", func(t *testing.T) {
		sc := schemeClient(t, srcDeployment())
		src := &target{m: &cluster.Manager{C: sc, Out: &bytes.Buffer{}}, source: "bootstrap cluster"}
		if err := moveAutoscaler(ctx, &bytes.Buffer{}, src, nil, cfg.Metadata, nil, "t.kubeconfig"); err != nil {
			t.Fatal(err)
		}
		if err := sc.Get(ctx, client.ObjectKey{Namespace: cfg.Metadata.Namespace, Name: name}, &appsv1.Deployment{}); err == nil {
			t.Error("the autoscaler hydra ran on the source before still runs")
		}
	})
}

func metaWithClusterLabel(ns, name, clusterName string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{"hydra.io/cluster": clusterName}}
}
