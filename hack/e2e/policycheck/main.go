// Command policycheck runs the check `hydra cluster apply` makes before it
// starts a cluster's Cluster Autoscaler, that the management cluster's
// machine policy and binding are the ones hydra renders and in force,
// against a real API server, so the autoscaler e2e (hack/e2e/autoscaler.sh)
// proves the comparison tolerates the server's defaults and refuses an edit.
//
//	go run ./hack/e2e/policycheck kubeconfig hydra.yaml
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/Petatron/hydra/internal/cluster"
	"github.com/Petatron/hydra/internal/config"
	"github.com/Petatron/hydra/internal/render"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "policycheck:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 3 {
		return fmt.Errorf("usage: policycheck kubeconfig hydra.yaml")
	}
	kc, err := os.ReadFile(os.Args[1])
	if err != nil {
		return err
	}
	c, err := config.Load(os.Args[2])
	if err != nil {
		return err
	}
	out, err := render.Render(c, render.Options{CLIVersion: "e2e"})
	if err != nil {
		return err
	}
	objs, err := cluster.Objects(out)
	if err != nil {
		return err
	}
	cl, err := cluster.Connect(kc)
	if err != nil {
		return err
	}
	m := &cluster.Manager{C: cl, Out: os.Stderr}
	return m.CheckAutoscalerPolicy(context.Background(), objs)
}
