package render

import (
	"maps"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/Petatron/hydra/internal/config"
)

// Where the API server's authentication configuration lives on a
// control-plane node, and the directory mounted into the API server.
const (
	AuthConfigDir  = "/etc/kubernetes/hydra-authentication"
	AuthConfigPath = AuthConfigDir + "/authentication-config.yaml"
)

// The subset of apiserver.config.k8s.io/v1 AuthenticationConfiguration hydra
// renders. Field order is the struct's, so the output is deterministic.
type authenticationConfiguration struct {
	APIVersion string             `json:"apiVersion"`
	Kind       string             `json:"kind"`
	JWT        []jwtAuthenticator `json:"jwt"`
}

type jwtAuthenticator struct {
	Issuer               issuer                `json:"issuer"`
	ClaimValidationRules []claimValidationRule `json:"claimValidationRules,omitempty"`
	ClaimMappings        claimMappings         `json:"claimMappings"`
}

type issuer struct {
	URL                 string   `json:"url"`
	Audiences           []string `json:"audiences"`
	AudienceMatchPolicy string   `json:"audienceMatchPolicy,omitempty"`
}

type claimValidationRule struct {
	Claim         string `json:"claim"`
	RequiredValue string `json:"requiredValue"`
}

type claimMappings struct {
	Username prefixedClaim `json:"username"`
}

type prefixedClaim struct {
	Claim  string `json:"claim"`
	Prefix string `json:"prefix"`
}

// AuthenticationConfig renders the API server's AuthenticationConfiguration
// for a validated spec. It maps no groups, uid or extra: a token only ever
// yields a prefixed username.
func AuthenticationConfig(a *config.AuthenticationSpec) (string, error) {
	out := authenticationConfiguration{APIVersion: "apiserver.config.k8s.io/v1", Kind: "AuthenticationConfiguration"}
	for _, j := range a.JWT {
		ja := jwtAuthenticator{
			Issuer:        issuer{URL: j.Issuer, Audiences: j.Audiences},
			ClaimMappings: claimMappings{Username: prefixedClaim{Claim: j.UsernameClaim, Prefix: j.UsernamePrefix}},
		}
		if len(j.Audiences) > 1 {
			// Required by the API server whenever several audiences are listed.
			ja.Issuer.AudienceMatchPolicy = "MatchAny"
		}
		for _, k := range slices.Sorted(maps.Keys(j.RequiredClaims)) {
			ja.ClaimValidationRules = append(ja.ClaimValidationRules, claimValidationRule{Claim: k, RequiredValue: j.RequiredClaims[k]})
		}
		out.JWT = append(out.JWT, ja)
	}
	b, err := yaml.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// indentLines indents every non-empty line of s by n spaces, dropping the
// final newline, for a YAML block scalar in the template.
func indentLines(n int, s string) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = pad + l
		}
	}
	return strings.Join(lines, "\n")
}
