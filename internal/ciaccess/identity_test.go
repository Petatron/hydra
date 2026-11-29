package ciaccess

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/tools/clientcmd"

	"github.com/Petatron/hydra/internal/config"
)

const oidcMgmtDoc = mgmtDoc + `  controlPlane:
    authentication:
      jwt:
        - issuer: https://token.actions.githubusercontent.com
          usernamePrefix: "github:"
          requiredClaims:
            repository_id: "1"
            repository_owner_id: "2"
            job_workflow_ref: org/gitops/.github/workflows/deploy.yaml@refs/heads/main
            workflow_ref: org/gitops/.github/workflows/deploy.yaml@refs/heads/main
`

const ciUser = "github:repo:org/gitops:environment:deploy"

func TestRenderBindsTokenUsers(t *testing.T) {
	mg := mustParse(t, oidcMgmtDoc)
	wl := workload(t, "wl1", "default", "")

	// Migration: both identities.
	out, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg, wl}, Users: []string{ciUser}})
	if err != nil {
		t.Fatal(err)
	}
	objs := objects(t, out)
	if _, ok := objs["ServiceAccount hydra-ci-access/hydra-ci"]; !ok {
		t.Error("migration keeps the ServiceAccount")
	}
	subjects := objs["RoleBinding default/hydra-ci"]["subjects"].([]any)
	if len(subjects) != 2 || subjects[1].(map[string]any)["kind"] != "User" || subjects[1].(map[string]any)["name"] != ciUser {
		t.Errorf("subjects = %v", subjects)
	}
	if !strings.Contains(string(out), `request.userInfo.username in ['system:serviceaccount:hydra-ci-access:hydra-ci', '`+ciUser+`']`) {
		t.Error("the policy must match both identities")
	}

	// Token user only: no ServiceAccount, no long-lived token, no access namespace.
	out, err = Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg, wl}, Users: []string{ciUser}, NoServiceAccount: true})
	if err != nil {
		t.Fatal(err)
	}
	objs = objects(t, out)
	for _, k := range []string{"ServiceAccount hydra-ci-access/hydra-ci", "Secret hydra-ci-access/hydra-ci-token", "Namespace /hydra-ci-access"} {
		if _, ok := objs[k]; ok {
			t.Errorf("%s must not be rendered without the ServiceAccount", k)
		}
	}
	if !strings.Contains(string(out), `request.userInfo.username == '`+ciUser+`'`) {
		t.Error("one identity is one equality")
	}
	crb := objs["ClusterRoleBinding /hydra-ci"]["subjects"].([]any)
	if len(crb) != 1 || crb[0].(map[string]any)["kind"] != "User" {
		t.Errorf("ClusterRoleBinding subjects = %v", crb)
	}
}

func TestRenderRefusesUsersNoTokenYields(t *testing.T) {
	plain := mustParse(t, mgmtDoc)
	oidc := mustParse(t, oidcMgmtDoc)
	wl := workload(t, "wl1", "team-a", "")
	for name, tc := range map[string]struct {
		in   Input
		want string
	}{
		"no issuer":    {Input{Management: plain, Clusters: []*config.ClusterConfig{wl}, Users: []string{ciUser}}, "trusts no token issuer"},
		"wrong prefix": {Input{Management: oidc, Clusters: []*config.ClusterConfig{wl}, Users: []string{"gitlab:x"}}, "starts with none"},
		"bare prefix":  {Input{Management: oidc, Clusters: []*config.ClusterConfig{wl}, Users: []string{"github:"}}, "starts with none"},
		"twice":        {Input{Management: oidc, Clusters: []*config.ClusterConfig{wl}, Users: []string{ciUser, ciUser}}, "given twice"},
		"quote":        {Input{Management: oidc, Clusters: []*config.ClusterConfig{wl}, Users: []string{"github:a'b"}}, "cannot be bound"},
		"no identity":  {Input{Management: oidc, Clusters: []*config.ClusterConfig{wl}, NoServiceAccount: true}, "no identity"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Render(tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func jwt(exp int64) string {
	p, _ := json.Marshal(map[string]any{"exp": exp, "sub": "repo:x"})
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(p) + ".sig"
}

func TestExecCredential(t *testing.T) {
	exp := time.Now().Add(10 * time.Minute).Unix()
	out, err := ExecCredential(jwt(exp))
	if err != nil {
		t.Fatal(err)
	}
	var cred struct {
		APIVersion, Kind string
		Status           struct {
			Token               string
			ExpirationTimestamp time.Time
		}
	}
	if err := json.Unmarshal(out, &cred); err != nil {
		t.Fatal(err)
	}
	if cred.APIVersion != "client.authentication.k8s.io/v1" || cred.Kind != "ExecCredential" || cred.Status.Token != jwt(exp) {
		t.Errorf("cred = %+v", cred)
	}
	if want := time.Unix(exp, 0).Add(-ExpiryMargin); !cred.Status.ExpirationTimestamp.Equal(want) {
		t.Errorf("expiry %v, want %v (exp - margin)", cred.Status.ExpirationTimestamp, want)
	}
	// Within the margin: report exp itself, never a time already past.
	near := time.Now().Add(20 * time.Second).Unix()
	out, _ = ExecCredential(jwt(near))
	_ = json.Unmarshal(out, &cred)
	if !cred.Status.ExpirationTimestamp.Equal(time.Unix(near, 0)) {
		t.Errorf("near expiry %v, want exp", cred.Status.ExpirationTimestamp)
	}
	if _, err := ExecCredential(jwt(time.Now().Add(-time.Minute).Unix())); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("an expired token must be refused: %v", err)
	}
	for _, bad := range []string{"notajwt", "a.!!!.c", "a." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"x"}`)) + ".c"} {
		if _, err := ExecCredential(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestFetchGitHubToken(t *testing.T) {
	var gotAuth, gotAudience string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotAudience = r.Header.Get("Authorization"), r.URL.Query().Get("audience")
		if r.URL.Query().Get("api-version") != "2.0" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, `{"value":"the-token"}`)
	}))
	defer srv.Close()
	tok, err := FetchGitHubToken(context.Background(), srv.Client(), srv.URL+"/token?api-version=2.0", "req-tok", "hydra:mgmt")
	if err != nil || tok != "the-token" || gotAuth != "Bearer req-tok" || gotAudience != "hydra:mgmt" {
		t.Errorf("tok=%q err=%v auth=%q audience=%q (the request URL's own query must be kept)", tok, err, gotAuth, gotAudience)
	}

	fail := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"secret":"must-not-leak"}`)
	}))
	defer fail.Close()
	if _, err := FetchGitHubToken(context.Background(), fail.Client(), fail.URL, "req-tok", "a"); err == nil || strings.Contains(err.Error(), "must-not-leak") || !strings.Contains(err.Error(), "403") {
		t.Errorf("got %v", err)
	}
	if _, err := FetchGitHubToken(context.Background(), srv.Client(), "", "", "a"); err == nil || !strings.Contains(err.Error(), "id-token: write") {
		t.Errorf("got %v", err)
	}
	if _, err := FetchGitHubToken(context.Background(), srv.Client(), "http://x/token", "t", "a"); err == nil {
		t.Error("a plain-http request URL must be refused")
	}
}

func TestExecKubeconfig(t *testing.T) {
	kc, err := ExecKubeconfig("https://10.0.0.5:6443", []byte("CA"), "hydra", "hydra:mgmt")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := clientcmd.Load(kc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts[cfg.CurrentContext]
	u := cfg.AuthInfos[ctx.AuthInfo]
	if u.Token != "" || u.Exec == nil || u.Exec.Command != "hydra" || strings.Join(u.Exec.Args, " ") != "ci token --audience hydra:mgmt" ||
		u.Exec.InteractiveMode != "Never" || u.Exec.APIVersion != "client.authentication.k8s.io/v1" {
		t.Errorf("user = %+v exec = %+v", u, u.Exec)
	}
	if string(cfg.Clusters[ctx.Cluster].CertificateAuthorityData) != "CA" {
		t.Error("CA")
	}
	if _, err := ExecKubeconfig("https://x:6443", nil, "hydra", "a"); err == nil {
		t.Error("no CA must be refused")
	}
}

// The order of --user flags never changes the output.
func TestRenderSortsUsers(t *testing.T) {
	mg := mustParse(t, oidcMgmtDoc)
	a, b := "github:repo:org/a:environment:e", "github:repo:org/b:environment:e"
	one, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg}, Users: []string{a, b}})
	if err != nil {
		t.Fatal(err)
	}
	two, err := Render(Input{Management: mg, Clusters: []*config.ClusterConfig{mg}, Users: []string{b, a}})
	if err != nil {
		t.Fatal(err)
	}
	if string(one) != string(two) {
		t.Error("output depends on the order of the users")
	}
}
