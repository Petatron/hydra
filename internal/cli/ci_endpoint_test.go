package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Petatron/hydra/internal/config"
)

func endpointCluster(t *testing.T, name, endpoint string) *config.ClusterConfig {
	t.Helper()
	c, err := config.Parse([]byte(`apiVersion: hydra.io/v1alpha1
kind: ClusterConfig
metadata: {name: ` + name + `, namespace: ` + name + `}
spec:
  storagePool: p
  image: {name: i}
  network: {controlPlaneEndpoint: "` + endpoint + `", bridges: [br0]}
`))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func withLookup(t *testing.T, names map[string][]string) {
	t.Helper()
	orig := lookupHost
	lookupHost = func(_ context.Context, host string) ([]string, error) {
		if a, ok := names[host]; ok {
			return a, nil
		}
		return nil, errors.New("no such host")
	}
	t.Cleanup(func() { lookupHost = orig })
}

func TestCheckEndpointAliases(t *testing.T) {
	withLookup(t, map[string][]string{
		"mgmt.lab.example":  {"10.0.0.5"},
		"alias.lab.example": {"10.0.0.7", "10.0.0.5"},
		"wl.lab.example":    {"10.0.0.9"},
	})
	for _, c := range []struct {
		name, mgmt, wl string
		given          []string
		want           string
	}{
		{"an address", "10.0.0.5", "10.0.0.9", nil, ""},
		{"a name for another address", "10.0.0.5", "wl.lab.example", nil, ""},
		{"a name for the management address", "10.0.0.5", "alias.lab.example", nil, "resolves to 10.0.0.5, the management cluster's address"},
		{"both names, one address", "mgmt.lab.example", "alias.lab.example", []string{"10.0.0.5"}, "resolves to 10.0.0.5"},
		// Found in review: render cannot compare an address to a name.
		{"an address that is the management name's", "mgmt.lab.example", "10.0.0.5", []string{"10.0.0.5"}, "resolves to 10.0.0.5, the management cluster's address"},
		{"a management name, its addresses given", "mgmt.lab.example", "10.0.0.9", []string{"10.0.0.5"}, ""},
		{"a management name, its address not given", "mgmt.lab.example", "10.0.0.9", nil, "resolves to 10.0.0.5, which is not among --management-address"},
		{"a management name, another address given", "mgmt.lab.example", "10.0.0.9", []string{"10.0.0.6"}, "not among --management-address"},
		{"a name that does not resolve", "10.0.0.5", "gone.lab.example", nil, "resolving its controlPlaneEndpoint gone.lab.example"},
		{"a management name that does not resolve", "gone.lab.example", "10.0.0.9", nil, "resolving the management cluster's controlPlaneEndpoint"},
	} {
		t.Run(c.name, func(t *testing.T) {
			mg := endpointCluster(t, "mgmt", c.mgmt)
			err := checkEndpointAliases(t.Context(), mg, []*config.ClusterConfig{mg, endpointCluster(t, "wl", c.wl)}, c.given)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}
