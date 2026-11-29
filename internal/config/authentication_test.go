package config

import (
	"strings"
	"testing"
)

const withAuth = valid + `  controlPlane:
    authentication:
      jwt:
        - issuer: https://token.actions.githubusercontent.com
          usernamePrefix: "github:"
          requiredClaims:
            repository_id: "123"
            repository_owner_id: "456"
            job_workflow_ref: org/gitops/.github/workflows/deploy.yaml@refs/heads/main
            workflow_ref: org/gitops/.github/workflows/deploy.yaml@refs/heads/main
`

func TestAuthenticationDefaults(t *testing.T) {
	c, err := Parse([]byte(withAuth))
	if err != nil {
		t.Fatal(err)
	}
	j := c.Spec.ControlPlane.Authentication.JWT[0]
	if len(j.Audiences) != 1 || j.Audiences[0] != "hydra:c1" || j.UsernameClaim != "sub" {
		t.Errorf("defaults: audiences %v, usernameClaim %q", j.Audiences, j.UsernameClaim)
	}
}

func TestAuthenticationRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ from, to, want string }{
		"http issuer":        {"https://token", "http://token", "must be an https URL"},
		"no prefix":          {`usernamePrefix: "github:"`, `usernamePrefix: ""`, "usernamePrefix: is required"},
		"system prefix":      {`usernamePrefix: "github:"`, `usernamePrefix: "system:x:"`, "must not start with system:"},
		"shared audience":    {`usernamePrefix: "github:"`, "usernamePrefix: \"github:\"\n          audiences: [kubernetes]", "must name this cluster"},
		"unsafe claim value": {`repository_id: "123"`, `repository_id: "a b"`, "requiredClaims.repository_id"},
		"bad claim name":     {`repository_id: "123"`, `"a.b": "x"`, `claim name "a.b"`},
		"old kubernetes":     {"  storagePool: pool", "  kubernetesVersion: v1.33.4\n  storagePool: pool", "needs Kubernetes v1.34"},
		"other cluster":      {`usernamePrefix: "github:"`, "usernamePrefix: \"github:\"\n          audiences: [hydra:c12]", "must name this cluster"},
		"sa issuer":          {"https://token.actions.githubusercontent.com", "https://kubernetes.default.svc.cluster.local", "ServiceAccount issuer"},
		"github owner":       {`            repository_owner_id: "456"` + "\n", "", "repository_owner_id is required"},
		"github workflow":    {"            job_workflow_ref: org/gitops/.github/workflows/deploy.yaml@refs/heads/main\n", "", "job_workflow_ref is required"},
		"unpinned workflow":  {"job_workflow_ref: org/gitops/.github/workflows/deploy.yaml@refs/heads/main", "job_workflow_ref: org/gitops/.github/workflows/deploy.yaml", "must be <owner>/<repo>/.github/workflows/<file>@refs/<ref>"},
		"loose workflow":     {"job_workflow_ref: org/gitops/.github/workflows/deploy.yaml@refs/heads/main", "job_workflow_ref: x/.github/workflows/y@refs/", "must be <owner>/<repo>/.github/workflows/<file>@refs/<ref>"},
		"caller unpinned":    {"            workflow_ref: org/gitops/.github/workflows/deploy.yaml@refs/heads/main\n", "", "workflow_ref is required"},
		"repo by name":       {`repository_id: "123"`, `repository_id: org-gitops`, "must be the numeric id"},
		"owner by name":      {`repository_owner_id: "456"`, `repository_owner_id: org`, "must be the numeric id"},
		"groups claim":       {`usernamePrefix: "github:"`, "usernamePrefix: \"github:\"\n          groupsClaim: groups", "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(withAuth, tc.from, tc.to, 1)
			if doc == withAuth {
				t.Fatalf("fixture did not change: %q", tc.from)
			}
			if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestAuthenticationRefusesOverlappingPrefixesAndDuplicateIssuers(t *testing.T) {
	doc := withAuth + `        - issuer: https://token.actions.githubusercontent.com
          usernamePrefix: "github:ci:"
`
	_, err := Parse([]byte(doc))
	if err == nil || !strings.Contains(err.Error(), "listed twice") || !strings.Contains(err.Error(), "overlaps") {
		t.Errorf("got %v", err)
	}
}

// Every authenticator pins which tokens authenticate: an issuer may mint
// tokens for anyone who asks.
func TestAuthenticationNeedsRequiredClaims(t *testing.T) {
	doc := valid + `  controlPlane:
    authentication:
      jwt:
        - issuer: https://issuer.example
          usernamePrefix: "ci:"
`
	if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), "must pin which tokens authenticate") {
		t.Errorf("got %v", err)
	}
	if _, err := Parse([]byte(doc + "          requiredClaims: {aud_extra: x}\n")); err != nil {
		t.Errorf("another issuer needs some claim, not GitHub's: %v", err)
	}
}

func TestNamesCluster(t *testing.T) {
	for aud, want := range map[string]bool{"hydra:mgmt": true, "mgmt": true, "x/mgmt/y": true,
		"hydra:mgmt2": false, "mgmt-org": false, "amgmt": false, "hydra:mgmt2,hydra:mgmt": true,
		"hydra:mgmtB": false, "hydra:Amgmt": false} {
		if got := namesCluster(aud, "mgmt"); got != want {
			t.Errorf("namesCluster(%q, mgmt) = %v, want %v", aud, got, want)
		}
	}
	// The scheme of the default audience is not a cluster name.
	for aud, want := range map[string]bool{"hydra:hydra-mgmt": false, "hydra:hydra": true, "hydra:": false} {
		if got := namesCluster(aud, "hydra"); got != want {
			t.Errorf("namesCluster(%q, hydra) = %v, want %v", aud, got, want)
		}
	}
	for _, aud := range []string{"kubernetes", "hydra:mgmt", "hydra:", ""} {
		if namesCluster(aud, "") { // an invalid hydra.yaml without a name: never a panic, never true
			t.Errorf("namesCluster(%q, \"\") = true", aud)
		}
	}
}

func TestAuthenticationEmptyList(t *testing.T) {
	doc := valid + "  controlPlane:\n    authentication:\n      jwt: []\n"
	if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), "at least one authenticator") {
		t.Errorf("got %v", err)
	}
}

// A missing prefix is reported once, not again as an overlap with every
// later authenticator.
func TestAuthenticationEmptyPrefixIsNotAnOverlap(t *testing.T) {
	doc := valid + `  controlPlane:
    authentication:
      jwt:
        - issuer: https://a.example
          usernamePrefix: ""
          requiredClaims: {x: "1"}
        - issuer: https://b.example
          usernamePrefix: "b:"
          requiredClaims: {x: "1"}
`
	_, err := Parse([]byte(doc))
	if err == nil || !strings.Contains(err.Error(), "is required") || strings.Contains(err.Error(), "overlaps") {
		t.Errorf("got %v", err)
	}
}

// An invalid hydra.yaml without a name must report errors, never panic.
func TestAuthenticationWithoutAClusterNameDoesNotPanic(t *testing.T) {
	doc := strings.Replace(withAuth, "name: c1", `name: ""`, 1) + "          audiences: [kubernetes]\n"
	if _, err := Parse([]byte(doc)); err == nil {
		t.Error("a missing name must be refused")
	}
}
