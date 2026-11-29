// Command authconfig prints the API server authentication configuration that
// `hydra cluster render` embeds in a cluster's KubeadmControlPlane, read back
// from the rendered manifests, so the OIDC e2e (hack/e2e/oidc.sh) runs the
// API server with exactly what hydra renders. It also checks the KCP passes
// that file to the API server with --authentication-config.
//
//	go run ./hack/e2e/authconfig hydra.yaml > authentication-config.yaml
package main

import (
	"fmt"
	"os"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Petatron/hydra/internal/cluster"
	"github.com/Petatron/hydra/internal/config"
	"github.com/Petatron/hydra/internal/render"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "authconfig:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 2 {
		return fmt.Errorf("usage: authconfig hydra.yaml")
	}
	c, err := config.Load(os.Args[1])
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
	for _, o := range objs {
		if o.GetKind() != "KubeadmControlPlane" {
			continue
		}
		args, _, _ := unstructured.NestedSlice(o.Object, "spec", "kubeadmConfigSpec", "clusterConfiguration", "apiServer", "extraArgs")
		if !hasArg(args, "authentication-config", render.AuthConfigPath) {
			return fmt.Errorf("the KubeadmControlPlane does not pass --authentication-config=%s", render.AuthConfigPath)
		}
		files, _, _ := unstructured.NestedSlice(o.Object, "spec", "kubeadmConfigSpec", "files")
		for _, f := range files {
			m, _ := f.(map[string]any)
			if m["path"] == render.AuthConfigPath {
				content, _ := m["content"].(string)
				_, err := fmt.Print(content)
				return err
			}
		}
		return fmt.Errorf("the KubeadmControlPlane has no file %s", render.AuthConfigPath)
	}
	return fmt.Errorf("no KubeadmControlPlane rendered")
}

func hasArg(args []any, name, value string) bool {
	for _, a := range args {
		m, _ := a.(map[string]any)
		if m["name"] == name && m["value"] == value {
			return true
		}
	}
	return false
}
