package config

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	// claimNameRE is a JWT claim name hydra accepts: plain, so it can be
	// written into the authentication config without escaping.
	claimNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	// safeTextRE is a prefix or claim value: no quotes, spaces or newlines.
	safeTextRE = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{1,253}$`)
)

// GitHubActionsIssuer is GitHub Actions' OIDC issuer. It mints a token for
// any repository's job that asks, with any audience, so an authenticator
// trusting it must pin who: the claims in gitHubRequiredClaims.
const GitHubActionsIssuer = "https://token.actions.githubusercontent.com"

// gitHubRequiredClaims must all be in requiredClaims when the issuer is
// GitHub Actions': the repository and its owner by numeric id (names can be
// re-registered after a rename or delete) and the one workflow, at one ref,
// allowed to authenticate.
var gitHubRequiredClaims = []string{"repository_id", "repository_owner_id", "job_workflow_ref", "workflow_ref"}

// gitHubIDClaims are numeric ids, never names.
var gitHubIDClaims = []string{"repository_id", "repository_owner_id"}

// gitHubWorkflowRefRE is a workflow at a ref, as GitHub writes
// job_workflow_ref (the file that runs: a reusable one when called) and
// workflow_ref (the workflow that started the run): owner/repo/.github/
// workflows/<file>@refs/<ref>. Pinning both is what pins the caller of a
// reusable workflow.
var gitHubWorkflowRefRE = regexp.MustCompile(`^[^/@\s]+/[^/@\s]+/\.github/workflows/[^/@\s]+@refs/[^\s]+$`)

var digitsRE = regexp.MustCompile(`^[0-9]+$`)

// serviceAccountIssuers are Kubernetes' own token issuers, which the API
// server refuses as a JWT issuer: listing one would stop it starting.
var serviceAccountIssuers = []string{"https://kubernetes.default.svc", "https://kubernetes.default.svc.cluster.local"}

// DefaultUsernameClaim is the JWT claim a username comes from by default.
const DefaultUsernameClaim = "sub"

// minAuthenticationMinor is the first Kubernetes minor with
// apiserver.config.k8s.io/v1 AuthenticationConfiguration.
const minAuthenticationMinor = 34

// maxJWTAuthenticators bounds the list: each is an issuer the API server
// keeps keys for, and a cluster needs very few.
const maxJWTAuthenticators = 8

// DefaultAudience is the audience a cluster's JWT authenticator accepts
// when none is given: specific to the cluster.
func DefaultAudience(cluster string) string { return "hydra:" + cluster }

func (c *ClusterConfig) defaultAuthentication() {
	a := c.Spec.ControlPlane.Authentication
	if a == nil {
		return
	}
	for i := range a.JWT {
		j := &a.JWT[i]
		if len(j.Audiences) == 0 {
			j.Audiences = []string{DefaultAudience(c.Metadata.Name)}
		}
		if j.UsernameClaim == "" {
			j.UsernameClaim = DefaultUsernameClaim
		}
	}
}

func (c *ClusterConfig) validateAuthentication(errs *fieldErrors) {
	a := c.Spec.ControlPlane.Authentication
	if a == nil {
		return
	}
	const base = "spec.controlPlane.authentication"
	if len(a.JWT) == 0 {
		errs.add(base+".jwt", "must list at least one authenticator, or leave authentication out")
		return
	}
	if len(a.JWT) > maxJWTAuthenticators {
		errs.add(base+".jwt", "at most %d authenticators", maxJWTAuthenticators)
	}
	if minor, ok := kubernetesMinor(c.Spec.KubernetesVersion); ok && minor < minAuthenticationMinor {
		errs.add(base, "needs Kubernetes v1.%d or later (structured authentication configuration v1), got %s", minAuthenticationMinor, c.Spec.KubernetesVersion)
	}
	issuers := map[string]bool{}
	var prefixes []string
	for i, j := range a.JWT {
		field := fmt.Sprintf("%s.jwt[%d]", base, i)
		c.validateIssuer(errs, field, j, issuers)
		validatePrefix(errs, field, j, prefixes)
		if j.UsernamePrefix != "" {
			prefixes = append(prefixes, j.UsernamePrefix)
		}
		validateClaims(errs, field, j)
	}
}

// validateIssuer checks one authenticator's issuer and audiences.
func (c *ClusterConfig) validateIssuer(errs *fieldErrors, field string, j JWTAuthenticatorSpec, seen map[string]bool) {
	if u, err := url.Parse(j.Issuer); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		errs.add(field+".issuer", "must be an https URL with no user, query or fragment, got %q", j.Issuer)
	}
	if slices.Contains(serviceAccountIssuers, strings.TrimSuffix(j.Issuer, "/")) {
		errs.add(field+".issuer", "%q is Kubernetes' own ServiceAccount issuer, which the API server refuses here", j.Issuer)
	}
	if seen[j.Issuer] {
		errs.add(field+".issuer", "%q is listed twice", j.Issuer)
	}
	seen[j.Issuer] = true
	for k, aud := range j.Audiences {
		if c.Metadata.Name != "" && !namesCluster(aud, c.Metadata.Name) {
			errs.add(fmt.Sprintf("%s.audiences[%d]", field, k), "%q must name this cluster (%s), so a token minted for anything else is refused here; e.g. %q", aud, c.Metadata.Name, DefaultAudience(c.Metadata.Name))
		}
	}
	if hasDuplicate(j.Audiences) {
		errs.add(field+".audiences", "must not repeat an audience")
	}
}

// validatePrefix checks one authenticator's username claim and prefix,
// against the prefixes of the authenticators before it.
func validatePrefix(errs *fieldErrors, field string, j JWTAuthenticatorSpec, earlier []string) {
	if !claimNameRE.MatchString(j.UsernameClaim) {
		errs.add(field+".usernameClaim", "must be a plain claim name, got %q", j.UsernameClaim)
	}
	switch {
	case j.UsernamePrefix == "":
		errs.add(field+".usernamePrefix", "is required, so a token's user can never collide with another user (e.g. \"github:\")")
		return
	case strings.HasPrefix(j.UsernamePrefix, "system:"):
		errs.add(field+".usernamePrefix", "must not start with system:, which Kubernetes reserves, got %q", j.UsernamePrefix)
	case !safeTextRE.MatchString(j.UsernamePrefix):
		errs.add(field+".usernamePrefix", "may hold only letters, digits and - _ . : / @, got %q", j.UsernamePrefix)
	}
	for _, p := range earlier {
		if strings.HasPrefix(j.UsernamePrefix, p) || strings.HasPrefix(p, j.UsernamePrefix) {
			errs.add(field+".usernamePrefix", "%q overlaps another authenticator's prefix %q, so their users could collide", j.UsernamePrefix, p)
		}
	}
}

// validateClaims checks one authenticator's required claims: present, plain,
// and for GitHub's issuer the ones that pin the repository and workflow.
func validateClaims(errs *fieldErrors, field string, j JWTAuthenticatorSpec) {
	if len(j.RequiredClaims) == 0 {
		errs.add(field+".requiredClaims", "must pin which tokens authenticate: an issuer may mint tokens for anyone who asks")
	}
	if strings.TrimSuffix(j.Issuer, "/") == GitHubActionsIssuer {
		for _, k := range gitHubRequiredClaims {
			if j.RequiredClaims[k] == "" {
				errs.add(field+".requiredClaims", "GitHub Actions mints tokens for every repository: %s is required (with %s)", k, strings.Join(gitHubRequiredClaims, ", "))
			}
		}
		for _, k := range []string{"job_workflow_ref", "workflow_ref"} {
			if ref := j.RequiredClaims[k]; ref != "" && !gitHubWorkflowRefRE.MatchString(ref) {
				errs.add(field+".requiredClaims."+k, "must be <owner>/<repo>/.github/workflows/<file>@refs/<ref>, got %q", ref)
			}
		}
		for _, k := range gitHubIDClaims {
			if v := j.RequiredClaims[k]; v != "" && !digitsRE.MatchString(v) {
				errs.add(field+".requiredClaims."+k, "must be the numeric id (names can be re-registered), got %q", v)
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(j.RequiredClaims)) {
		if !claimNameRE.MatchString(k) {
			errs.add(field+".requiredClaims", "claim name %q must be a plain claim name", k)
		}
		if v := j.RequiredClaims[k]; v == "" || !safeTextRE.MatchString(v) {
			errs.add(field+".requiredClaims."+k, "must be a non-empty value of letters, digits and - _ . : / @, got %q", v)
		}
	}
}

// namesCluster reports whether an audience names the cluster as a whole
// word: hydra:mgmt names mgmt, hydra:mgmt2 and mgmt-org do not. A leading
// "hydra:" is the default audience's scheme, not a cluster name, so
// hydra:hydra-mgmt does not name a cluster called hydra (hydra:hydra does).
func namesCluster(aud, cluster string) bool {
	if cluster == "" {
		return false
	}
	aud = strings.TrimPrefix(aud, "hydra:")
	for i := 0; i < len(aud); {
		k := strings.Index(aud[i:], cluster)
		if k < 0 {
			return false
		}
		start, end := i+k, i+k+len(cluster)
		if (start == 0 || !labelChar(aud[start-1])) && (end == len(aud) || !labelChar(aud[end])) {
			return true
		}
		i = start + 1
	}
	return false
}

// labelChar is a character that continues a word around a cluster name:
// what a DNS label holds, and upper case, so mgmtB does not name mgmt.
func labelChar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-'
}

func hasDuplicate(s []string) bool {
	seen := map[string]bool{}
	for _, v := range s {
		if seen[v] {
			return true
		}
		seen[v] = true
	}
	return false
}

// kubernetesMinor returns 35 for "v1.35.3".
func kubernetesMinor(v string) (int, bool) {
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) < 2 || parts[0] != "1" {
		return 0, false
	}
	n, err := strconv.Atoi(parts[1])
	return n, err == nil
}
