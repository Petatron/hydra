package ciaccess

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// The environment GitHub Actions gives a job that may mint OIDC tokens
// (permissions: id-token: write).
const (
	EnvTokenRequestURL   = "ACTIONS_ID_TOKEN_REQUEST_URL"
	EnvTokenRequestToken = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"
)

// execAPIVersion is the client-go exec credential protocol version.
const execAPIVersion = "client.authentication.k8s.io/v1"

// ExpiryMargin is how long before a token's own exp hydra reports it
// expired, so client-go fetches a fresh one before a request can race the
// API server's own expiry check during a long wait.
const ExpiryMargin = 60 * time.Second

// FetchGitHubToken asks GitHub Actions for this job's OIDC token for
// audience. The token is returned, never logged: errors carry the HTTP
// status, not the response body.
func FetchGitHubToken(ctx context.Context, c *http.Client, requestURL, requestToken, audience string) (string, error) {
	if requestURL == "" || requestToken == "" {
		return "", fmt.Errorf("%s and %s are not set: run inside a GitHub Actions job with `permissions: id-token: write`", EnvTokenRequestURL, EnvTokenRequestToken)
	}
	if audience == "" {
		return "", errors.New("no audience: pass the one the API server's authenticator expects (e.g. hydra:<cluster>)")
	}
	u, err := url.Parse(requestURL)
	if err != nil || u.Scheme != "https" {
		return "", fmt.Errorf("%s is not an https URL", EnvTokenRequestURL)
	}
	q := u.Query()
	q.Set("audience", audience)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+requestToken)
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("requesting the job's OIDC token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("requesting the job's OIDC token: HTTP %d", resp.StatusCode)
	}
	var body struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil || body.Value == "" {
		return "", errors.New("requesting the job's OIDC token: the response held no token")
	}
	return body.Value, nil
}

// ExecCredential is the client-go exec credential for token, reporting it
// expired ExpiryMargin before its exp claim (or at exp, for a token that
// close to it); an expired token is refused. The token is read, not
// verified: the API server verifies it.
func ExecCredential(token string) ([]byte, error) {
	exp, err := tokenExpiry(token)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if !exp.After(now) {
		return nil, fmt.Errorf("the OIDC token expired at %s", exp.UTC().Format(time.RFC3339))
	}
	expires := exp.Add(-ExpiryMargin)
	if !expires.After(now) {
		// Inside the margin: a fresh token from GitHub has a new exp, so
		// reporting this one's own keeps client-go from re-running at once.
		expires = exp
	}
	return json.Marshal(map[string]any{
		"apiVersion": execAPIVersion,
		"kind":       "ExecCredential",
		"status":     execStatus{Token: token, ExpirationTimestamp: expires.UTC().Format(time.RFC3339)},
	})
}

// execStatus is an ExecCredential's status.
type execStatus struct {
	Token               string `json:"token"`
	ExpirationTimestamp string `json:"expirationTimestamp"`
}

// tokenExpiry reads a JWT's exp claim without verifying it.
func tokenExpiry(token string) (time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("the OIDC token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, errors.New("the OIDC token's payload is not base64url")
	}
	var claims struct {
		Exp json.Number `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, errors.New("the OIDC token's payload is not JSON")
	}
	sec, err := claims.Exp.Int64()
	if err != nil || sec <= 0 {
		return time.Time{}, errors.New("the OIDC token has no exp claim")
	}
	return time.Unix(sec, 0), nil
}

// ExecKubeconfig is a kubeconfig for the management API that authenticates
// with `<command> ci token --audience <audience>`. It holds the server and
// its CA, and no credential, so it can be committed and reviewed.
func ExecKubeconfig(server string, ca []byte, command, audience string) ([]byte, error) {
	if len(ca) == 0 {
		return nil, errors.New("no certificate authority for the management API")
	}
	const name = "hydra-ci"
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["management"] = &clientcmdapi.Cluster{Server: server, CertificateAuthorityData: ca}
	cfg.AuthInfos[name] = &clientcmdapi.AuthInfo{Exec: &clientcmdapi.ExecConfig{
		APIVersion:      execAPIVersion,
		Command:         command,
		Args:            []string{"ci", "token", "--audience", audience},
		InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
	}}
	cfg.Contexts[name] = &clientcmdapi.Context{Cluster: "management", AuthInfo: name}
	cfg.CurrentContext = name
	return clientcmd.Write(*cfg)
}
