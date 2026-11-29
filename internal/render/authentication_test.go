package render

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/Petatron/hydra/internal/config"
)

func TestAuthenticationConfig(t *testing.T) {
	out, err := AuthenticationConfig(&config.AuthenticationSpec{JWT: []config.JWTAuthenticatorSpec{{
		Issuer: "https://issuer.example", Audiences: []string{"hydra:c1", "hydra:c1-alt"},
		UsernameClaim: "sub", UsernamePrefix: "ci:", RequiredClaims: map[string]string{"b": "2", "a": "1"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := yaml.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	j := got["jwt"].([]any)[0].(map[string]any)
	if j["issuer"].(map[string]any)["audienceMatchPolicy"] != "MatchAny" {
		t.Error("several audiences need audienceMatchPolicy MatchAny")
	}
	rules := j["claimValidationRules"].([]any)
	if rules[0].(map[string]any)["claim"] != "a" || rules[1].(map[string]any)["claim"] != "b" {
		t.Errorf("rules must be sorted by claim: %v", rules)
	}
	cm := j["claimMappings"].(map[string]any)
	if len(cm) != 1 || cm["username"] == nil {
		t.Errorf("only the username may be mapped, never groups, uid or extra: %v", cm)
	}
	if !strings.HasPrefix(out, "apiVersion: apiserver.config.k8s.io/v1\n") {
		t.Errorf("apiVersion:\n%s", out)
	}
}

func TestNoAuthenticationRendersNoAPIServerConfig(t *testing.T) {
	out, err := Render(load(t, "../../examples/hydra-mgmt.yaml"), Options{CLIVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "clusterConfiguration:") || strings.Contains(string(out), "authentication-config") {
		t.Error("a cluster without authentication must render exactly as before")
	}
}
