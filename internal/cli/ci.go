package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Petatron/hydra/internal/ciaccess"
	"github.com/Petatron/hydra/internal/cluster"
	"github.com/Petatron/hydra/internal/config"
)

// tokenPoll is how often init reads the token Secret while waiting; tests
// shorten it.
var tokenPoll = 2 * time.Second

// ciFieldManager is the server-side apply field manager of the CI access
// objects: FieldManagerFor("ci-access").
const ciFieldManager = "ci-access"

// ciInitVerb is `hydra ci init`.
const ciInitVerb = "init"

// init's required flags.
const (
	ciMgmtKubeconfigFlag = "management-kubeconfig"
	ciRepoFlag           = "repo"
	ciEnvFlag            = "env"
	ciSecretFlag         = "secret"
)

func newCICommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "ci",
		Short: "Set up a CI deploy of hydra.yaml changes (plan on pull request, apply on merge)",
	}
	c.AddCommand(newCIRenderCommand(), newCIInitCommand(), newCITokenCommand())
	return c
}

// ciInputs are the flags render and init share.
type ciInputs struct {
	files            []string
	management       string
	users            []string
	noServiceAccount bool
	mgAddresses      []string
}

func (in *ciInputs) addFlags(c *cobra.Command) {
	c.Flags().StringArrayVarP(&in.files, "file", "f", nil, "hydra.yaml of a cluster CI deploys; repeat for each (the management cluster's may be among them)")
	c.Flags().StringVar(&in.management, "management", "", "hydra.yaml of the management cluster: CI may plan it but never change it")
	c.Flags().StringArrayVar(&in.users, "user", nil, "token user CI authenticates as (usernamePrefix + claim of one of the management cluster's spec.controlPlane.authentication.jwt); repeatable")
	c.Flags().BoolVar(&in.noServiceAccount, "no-service-account", false, "leave out the ServiceAccount and its long-lived token: CI authenticates as --user only")
	c.Flags().StringArrayVar(&in.mgAddresses, "management-address", nil, "an IP address of the management cluster, when its controlPlaneEndpoint is a DNS name: the policy refuses a managed network holding one, and init checks they cover what the name resolves to; repeatable")
}

// render loads the files and renders the access manifest.
func (in *ciInputs) render() ([]byte, *config.ClusterConfig, []*config.ClusterConfig, error) {
	if in.management == "" {
		return nil, nil, nil, errors.New("--management is required: the hydra.yaml of the management cluster, which CI may plan but never change")
	}
	if len(in.files) == 0 {
		return nil, nil, nil, errors.New("give the hydra.yaml of every cluster CI deploys with -f (repeat it)")
	}
	mg, err := config.Load(in.management)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("--management %s: %w", in.management, err)
	}
	var clusters []*config.ClusterConfig
	for _, f := range in.files {
		c, err := config.Load(f)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		clusters = append(clusters, c)
	}
	out, err := ciaccess.Render(ciaccess.Input{Management: mg, Clusters: clusters, Users: in.users, NoServiceAccount: in.noServiceAccount, ManagementAddresses: in.mgAddresses})
	return out, mg, clusters, err
}

func newCIRenderCommand() *cobra.Command {
	var in ciInputs
	var out string
	c := &cobra.Command{
		Use:   "render",
		Short: "Print the management-cluster access a CI deploy runs with",
		Long: `render prints what a CI deploy needs on the management cluster: a
ServiceAccount and its token, the RBAC that ` + "`hydra cluster plan`" + ` and
` + "`hydra cluster apply`" + ` need for the clusters given with -f, and an admission
policy that lets CI plan the --management cluster but never change it.

Everything comes from the hydra.yaml files: the Secrets CI may read (each
cluster's kubeconfig and hypervisor credentials, never the management
cluster's), the namespaces, and the management cluster's name and address. It
contacts no cluster, and the same files always give the same output, so a
committed copy can be checked against a fresh render.`,
		Example: `  hydra ci render --management clusters/mgmt/hydra.yaml \
    -f clusters/mgmt/hydra.yaml -f clusters/wl0/hydra.yaml -o ci/access.yaml`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			manifest, _, _, err := in.render()
			if err != nil {
				return err
			}
			if out == "" {
				_, err = cmd.OutOrStdout().Write(manifest)
				return err
			}
			if err := os.WriteFile(out, manifest, 0o644); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.ErrOrStderr(), "wrote", out)
			return err
		},
	}
	in.addFlags(c)
	c.Flags().StringVarP(&out, "output", "o", "", "write the manifest to this file instead of stdout")
	return c
}

// tokenHTTPClient fetches the job's OIDC token; tests replace it. It never
// follows a redirect, which would carry the request token elsewhere.
var tokenHTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func newCITokenCommand() *cobra.Command {
	var audience string
	c := &cobra.Command{
		Use:   "token",
		Short: "Print this GitHub Actions job's OIDC token as a kubectl exec credential",
		Long: `token is a client-go exec credential plugin for a CI kubeconfig written by
` + "`hydra ci init --user`" + `. Inside a GitHub Actions job with
` + "`permissions: id-token: write`" + `, it asks GitHub for the job's OIDC token for
--audience and prints it as an ExecCredential, expiring a minute before the
token does so that client-go fetches a fresh one during long waits.

Its output is a credential: kubectl and hydra read it; never run it by hand
where the output is logged.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(contextOf(cmd), 30*time.Second)
			defer cancel()
			tok, err := ciaccess.FetchGitHubToken(ctx, tokenHTTPClient, os.Getenv(ciaccess.EnvTokenRequestURL), os.Getenv(ciaccess.EnvTokenRequestToken), audience)
			if err != nil {
				return err
			}
			out, err := ciaccess.ExecCredential(tok)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(append(out, '\n'))
			return err
		},
	}
	c.Flags().StringVar(&audience, "audience", "", "audience to request (the API server's authenticator's, e.g. hydra:<cluster>)")
	return c
}

// ghRunner runs the GitHub CLI with stdin, returning its stdout. Tests
// replace it. Its stderr goes to the user, never its stdin.
var ghRunner = func(ctx context.Context, stdin []byte, errOut io.Writer, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stderr = errOut
	return cmd.Output()
}

// ciInitOptions are init's own flags.
type ciInitOptions struct {
	mgmtKubeconfig string
	repo           string
	env            string
	secret         string
	server         string
	yes            bool
	forceConflicts bool
	allowAnyBranch bool
	audience       string
	kubeconfigOut  string
	timeout        time.Duration
}

func newCIInitCommand() *cobra.Command {
	var in ciInputs
	var o ciInitOptions
	c := &cobra.Command{
		Use:   ciInitVerb,
		Short: "Apply the CI access to the management cluster and store its kubeconfig as a GitHub environment secret",
		Long: `init sets up a CI deploy for a site, in this order, and stops at the first
failure. Every step is safe to repeat.

 1. Renders the access exactly as ` + "`hydra ci render`" + ` does.
 2. Checks the GitHub environment exists (gh api), and that the management
    kubeconfig reaches the --management cluster itself.
 3. Lists the objects and asks before applying them (--yes skips the prompt).
 4. Server-side applies them, then waits for the token to be issued.
 5. Proves, with that token, that the API server enforces hydra-ci-guard
    (a new or changed policy takes a moment to load). The probe writes
    nothing.
 6. Builds the identity's kubeconfig and stores it with ` + "`gh secret set`" + `,
    on its stdin: the token is never printed, written to a file, or passed
    as an argument.
 7. Prints what a person must still do: the network path from the runner to
    the management API, the environment's branch policy, and a proving pull
    request.

The kubeconfig's server is the management cluster's controlPlaneEndpoint
(https://<endpoint>:6443) unless --server says how CI reaches it.`,
		Example: `  hydra ci init --management clusters/mgmt/hydra.yaml \
    -f clusters/mgmt/hydra.yaml -f clusters/wl0/hydra.yaml \
    --management-kubeconfig ~/.kube/mgmt.yaml \
    --repo my-org/my-gitops --env deploy --secret MGMT_KUBECONFIG`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCIInit(cmd, &in, &o)
		},
	}
	in.addFlags(c)
	c.Flags().StringVar(&o.mgmtKubeconfig, ciMgmtKubeconfigFlag, "", "admin kubeconfig of the management cluster (required)")
	addBastionFlag(c)
	c.Flags().StringVar(&o.repo, ciRepoFlag, "", "GitHub repository whose deploy runs, owner/name (required)")
	c.Flags().StringVar(&o.env, ciEnvFlag, "", "GitHub environment that holds the secret (required)")
	c.Flags().StringVar(&o.secret, ciSecretFlag, "", "name of the environment secret to store the kubeconfig in (required)")
	c.Flags().StringVar(&o.server, "server", "", "management API URL as CI reaches it (default https://<management controlPlaneEndpoint>:6443)")
	c.Flags().BoolVar(&o.yes, "yes", false, "apply without asking")
	c.Flags().BoolVar(&o.forceConflicts, "force-conflicts", false, "take over fields another manager set differently (an access manifest first applied with kubectl)")
	c.Flags().BoolVar(&o.allowAnyBranch, "allow-any-branch", false, "store the secret even though the environment has no branch policy (any branch's workflow could read it)")
	c.Flags().StringVar(&o.audience, "audience", "", "with --user: the token audience the kubeconfig requests (default: the matching authenticator's only audience)")
	c.Flags().StringVar(&o.kubeconfigOut, "kubeconfig-out", "", "with --user: write CI's kubeconfig here (server, CA and `hydra ci token`; no credential, so it can be committed)")
	c.Flags().DurationVar(&o.timeout, "timeout", 2*time.Minute, "how long to wait for the token to be issued")
	return c
}

func (o *ciInitOptions) validate(in *ciInputs) error {
	required := []struct{ name, v string }{{ciMgmtKubeconfigFlag, o.mgmtKubeconfig}, {ciRepoFlag, o.repo}, {ciEnvFlag, o.env}}
	if !in.noServiceAccount {
		required = append(required, struct{ name, v string }{ciSecretFlag, o.secret})
	}
	if len(in.users) > 0 {
		required = append(required, struct{ name, v string }{"kubeconfig-out", o.kubeconfigOut})
	}
	var missing []string
	for _, f := range required {
		if strings.TrimSpace(f.v) == "" {
			missing = append(missing, "--"+f.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s required", strings.Join(missing, ", "))
	}
	if owner, name, ok := strings.Cut(o.repo, "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("--repo %q: want owner/name", o.repo)
	}
	if strings.ContainsAny(o.env, "/?#%") {
		return fmt.Errorf("--env %q: not an environment name", o.env)
	}
	if o.server != "" {
		u, err := url.Parse(o.server)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			return fmt.Errorf("--server %q: want an https:// URL", o.server)
		}
	}
	return nil
}

// ciServer is the management API URL written into CI's kubeconfig.
func ciServer(o *ciInitOptions, mg *config.ClusterConfig) (string, error) {
	if o.server != "" {
		return o.server, nil
	}
	host, port, err := config.SplitEndpoint(mg.Spec.Network.ControlPlaneEndpoint)
	if err != nil {
		return "", err
	}
	return "https://" + net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// environment is what init reads of a GitHub environment.
type environment struct {
	DeploymentBranchPolicy *struct {
		ProtectedBranches    bool `json:"protected_branches"`
		CustomBranchPolicies bool `json:"custom_branch_policies"`
	} `json:"deployment_branch_policy"`
}

// noBranchPolicy reports whether every branch's workflow may use the
// environment, and so read its secrets.
func (e *environment) noBranchPolicy() bool {
	p := e.DeploymentBranchPolicy
	return p == nil || (!p.ProtectedBranches && !p.CustomBranchPolicies)
}

// readEnvironment reads the environment, or says to create it. A missing
// environment is refused before anything is applied: `gh secret set --env`
// cannot store into it.
func readEnvironment(ctx context.Context, cmd *cobra.Command, o *ciInitOptions) (*environment, error) {
	out, err := ghRunner(ctx, nil, cmd.ErrOrStderr(), "api", "repos/"+o.repo+"/environments/"+url.PathEscape(o.env))
	if err != nil {
		return nil, fmt.Errorf("reading GitHub environment %s of %s with gh (is gh installed and logged in, and does the environment exist? Create it under Settings → Environments, deployable from your default branch only; nothing was applied): %w", o.env, o.repo, err)
	}
	var env environment
	if err := json.Unmarshal(out, &env); err != nil {
		return nil, fmt.Errorf("reading GitHub environment %s: %w", o.env, err)
	}
	return &env, nil
}

func runCIInit(cmd *cobra.Command, in *ciInputs, o *ciInitOptions) error {
	if err := o.validate(in); err != nil {
		return err
	}
	manifest, mg, clusters, err := in.render()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(clusters, func(c *config.ClusterConfig) bool { return c.Metadata.Name == mg.Metadata.Name }) {
		return fmt.Errorf("give the management cluster's hydra.yaml with -f too: init proves the guard in its namespace, where CI must hold the rights plan uses (render alone can leave it out)")
	}
	server, err := ciServer(o, mg)
	if err != nil {
		return err
	}
	audience, err := ciAudience(o, in, mg)
	if err != nil {
		return err
	}
	if err := checkUsersEnvironment(in.users, o.env); err != nil {
		return err
	}
	objs, err := cluster.Objects(manifest)
	if err != nil {
		return err
	}
	ctx, stop := interruptible(cmd)
	defer stop()
	if err := checkEndpointAliases(ctx, mg, clusters, in.mgAddresses); err != nil {
		return err
	}
	env, err := readEnvironment(ctx, cmd, o)
	if err != nil {
		return err
	}
	if env.noBranchPolicy() && !o.allowAnyBranch {
		return fmt.Errorf("GitHub environment %s of %s has no branch policy, so any branch's workflow could read the kubeconfig. Restrict it to your default branch (Settings → Environments → %s), or pass --allow-any-branch if another control covers it. Nothing was applied", o.env, o.repo, o.env)
	}

	t, err := manager(cmd, o.mgmtKubeconfig, mg.Metadata.Name)
	if err != nil {
		return err
	}
	defer t.Close()
	if err := checkIsManagement(ctx, t, mg); err != nil {
		return err
	}

	errOut := cmd.ErrOrStderr()
	_, _ = fmt.Fprintf(errOut, "CI access for %s (%d objects; `hydra ci render` with the same flags prints them in full):\n", t.source, len(objs))
	for _, obj := range objs {
		_, _ = fmt.Fprintf(errOut, "  %s\n", describeObject(obj.GetKind(), obj.GetNamespace(), obj.GetName()))
	}
	if !o.yes {
		if err := confirmCIApply(cmd, t.source); err != nil {
			return err
		}
	}
	if err := applyGuarded(ctx, t, objs, in, o, mg, errOut); err != nil {
		return err
	}
	if len(in.users) > 0 {
		ca := cluster.KubeconfigCA(t.kubeconfig)
		kc, err := ciaccess.ExecKubeconfig(server, ca, "hydra", audience)
		if err != nil {
			return fmt.Errorf("building CI's kubeconfig from %s: %w", t.source, err)
		}
		if err := os.WriteFile(o.kubeconfigOut, kc, 0o644); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(errOut, "wrote %s: CI's kubeconfig as %s (server %s, audience %s; no credential, commit it)\n", o.kubeconfigOut, strings.Join(in.users, ", "), server, audience)
	}
	if !in.noServiceAccount {
		data, err := waitForToken(ctx, t.m.C, o.timeout, tokenPoll)
		if err != nil {
			return err
		}
		if err := guardEnforced(ctx, t, data["token"], mg, o.timeout, errOut); err != nil {
			return fmt.Errorf("%w. The ServiceAccount's token was not stored", err)
		}
		kc, err := ciaccess.Kubeconfig(server, data)
		if err != nil {
			return err
		}
		if _, err := ghRunner(ctx, kc, errOut, "secret", "set", o.secret, "--env", o.env, "--repo", o.repo); err != nil {
			return fmt.Errorf("storing the kubeconfig as secret %s of environment %s with gh: %w. The access is applied; rerun init to store it", o.secret, o.env, err)
		}
		_, _ = fmt.Fprintf(errOut, "stored the kubeconfig of %s (server %s) as secret %s of environment %s in %s\n", ciaccess.Username(), server, o.secret, o.env, o.repo)
	}
	warnStaleRoles(ctx, t, objs, errOut)
	if in.noServiceAccount {
		warnStaleServiceAccount(ctx, t, o, errOut)
	}
	_, err = io.WriteString(cmd.OutOrStdout(), ciChecklist(o, in, server, env))
	return err
}

// applyGuarded applies the access in an order in which no identity ever
// holds CI's rights unguarded, proving the guard for each token user before
// binding it:
//  1. Namespaces (the bindings below live in them).
//  2. The bindings, shrunk to subjects already bound and still rendered:
//     an identity this render drops loses its rights before the policy
//     stops matching it, and nothing new is bound yet.
//  3. Everything else, the narrowed or widened policy first.
//  4. The guard proven for each token user, then the full bindings: a
//     token user's credential is any matching job's token, which exists
//     already, so its rights must not land before the guard.
func applyGuarded(ctx context.Context, t *target, objs []*unstructured.Unstructured, in *ciInputs, o *ciInitOptions, mg *config.ClusterConfig, errOut io.Writer) error {
	namespaces, others, bindings := splitForApply(objs)
	if err := applyInOrder(ctx, t.m.C, namespaces, o.forceConflicts, errOut); err != nil {
		return err
	}
	live, err := liveSubjects(ctx, t.m.C, bindings)
	if err != nil {
		return err
	}
	if err := applyInOrder(ctx, t.m.C, keepSubjects(bindings, live), o.forceConflicts, errOut); err != nil {
		return err
	}
	if err := applyInOrder(ctx, t.m.C, others, o.forceConflicts, errOut); err != nil {
		return err
	}
	// Before binding: impersonate each user with system:masters, which RBAC
	// lets through while the policy, matching on the username, still
	// applies. Denied means the guard is enforced for that user.
	for _, u := range in.users {
		if err := guardEnforcedAs(ctx, t, u, []string{"system:masters", "system:authenticated"}, mg, o.timeout, errOut); err != nil {
			return fmt.Errorf("%w (the user's rights were not bound)", err)
		}
	}
	if err := applyInOrder(ctx, t.m.C, bindings, o.forceConflicts, errOut); err != nil {
		return err
	}
	// After binding: as a token arrives (system:authenticated only), the
	// user holds the rights and is still refused. The token path itself is
	// proven only by the first CI run.
	for _, u := range in.users {
		if err := guardEnforcedAs(ctx, t, u, []string{"system:authenticated"}, mg, o.timeout, errOut); err != nil {
			// The guard was proven before binding; this is RBAC or the API
			// server. The rights are bound, so say so.
			return fmt.Errorf("%w. %s's rights ARE bound (the guard was proven before binding them); remove them by rendering without --user %s and running init again", err, u, u)
		}
	}
	return nil
}

// splitForApply splits objs into Namespaces, the RoleBindings and
// ClusterRoleBindings, and everything else, each in the given order.
func splitForApply(objs []*unstructured.Unstructured) (namespaces, others, bindings []*unstructured.Unstructured) {
	for _, o := range objs {
		switch o.GetKind() {
		case "Namespace":
			namespaces = append(namespaces, o)
		case "RoleBinding", "ClusterRoleBinding":
			bindings = append(bindings, o)
		default:
			others = append(others, o)
		}
	}
	return namespaces, others, bindings
}

// subjectKey identifies an RBAC subject.
func subjectKey(m map[string]any) string {
	ns, _ := m["namespace"].(string)
	return fmt.Sprint(m["kind"], "/", ns, "/", m["name"])
}

// liveSubjects are the subjects the live counterparts of bindings name now.
func liveSubjects(ctx context.Context, c client.Client, bindings []*unstructured.Unstructured) (map[string]bool, error) {
	live := map[string]bool{}
	for _, b := range bindings {
		cur := &unstructured.Unstructured{}
		cur.SetGroupVersionKind(b.GroupVersionKind())
		err := c.Get(ctx, client.ObjectKey{Namespace: b.GetNamespace(), Name: b.GetName()}, cur)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", describeObject(b.GetKind(), b.GetNamespace(), b.GetName()), err)
		}
		subjects, _, _ := unstructured.NestedSlice(cur.Object, "subjects")
		for _, s := range subjects {
			if m, ok := s.(map[string]any); ok {
				live[subjectKey(m)] = true
			}
		}
	}
	return live, nil
}

// keepSubjects copies bindings, each with only the subjects in keep.
func keepSubjects(bindings []*unstructured.Unstructured, keep map[string]bool) []*unstructured.Unstructured {
	out := make([]*unstructured.Unstructured, 0, len(bindings))
	for _, b := range bindings {
		cp := b.DeepCopy()
		subjects, _, _ := unstructured.NestedSlice(cp.Object, "subjects")
		kept := []any{}
		for _, s := range subjects {
			if m, ok := s.(map[string]any); ok && keep[subjectKey(m)] {
				kept = append(kept, s)
			}
		}
		_ = unstructured.SetNestedSlice(cp.Object, kept, "subjects")
		out = append(out, cp)
	}
	return out
}

// warnStaleServiceAccount names a ServiceAccount left from before
// --no-service-account. Server-side apply never deletes it: its long-lived
// token still authenticates (as system:serviceaccounts), though the bindings
// no longer name it and the policy no longer matches it. Revoking is the
// person's call.
func warnStaleServiceAccount(ctx context.Context, t *target, o *ciInitOptions, errOut io.Writer) {
	var sa corev1.ServiceAccount
	err := t.m.C.Get(ctx, client.ObjectKey{Namespace: ciaccess.AccessNamespace, Name: ciaccess.ServiceAccount}, &sa)
	if apierrors.IsNotFound(err) {
		return
	}
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "warning: could not check for the old ServiceAccount %s/%s: %v\n", ciaccess.AccessNamespace, ciaccess.ServiceAccount, err)
		return
	}
	secret := o.secret
	if secret == "" {
		secret = "<the secret that holds its kubeconfig>"
	}
	_, _ = fmt.Fprintf(errOut, "warning: ServiceAccount %s/%s and its long-lived token still exist. They no longer hold CI's rights, but the token still authenticates. Once CI runs as the token user, revoke it and remove the stored copy:\n  %s delete namespace %s\n  gh secret delete %s --env %s --repo %s\n%s",
		ciaccess.AccessNamespace, ciaccess.ServiceAccount, t.kubectl(""), ciaccess.AccessNamespace, secret, o.env, o.repo, bastionNote(t))
}

// bastionNote says that a printed kubectl command needs a tunnel, when this
// run reached the API through --bastion.
func bastionNote(t *target) string {
	if t.tunnel == nil {
		return ""
	}
	return "  (that kubeconfig reaches the API only from where it is routable; this run went through --bastion, so run it through an SSH tunnel to the same host)\n"
}

// warnStaleRoles names the CI Roles left in namespaces this render no longer
// covers. Server-side apply never removes objects, so a cluster dropped from
// -f keeps CI's rights in its namespace until a person deletes them. It only
// warns: deleting is the person's call. A failure to list is reported, not
// fatal.
func warnStaleRoles(ctx context.Context, t *target, objs []*unstructured.Unstructured, errOut io.Writer) {
	rendered := map[string]bool{}
	for _, o := range objs {
		if o.GetKind() == "Role" {
			rendered[o.GetNamespace()] = true
		}
	}
	var roles rbacv1.RoleList
	if err := t.m.C.List(ctx, &roles); err != nil {
		_, _ = fmt.Fprintf(errOut, "warning: could not look for CI Roles outside the rendered namespaces: %v\n", err)
		return
	}
	viaBastion := bastionNote(t)
	for _, r := range roles.Items {
		if r.Name == ciaccess.ServiceAccount && !rendered[r.Namespace] {
			_, _ = fmt.Fprintf(errOut, "warning: Role and RoleBinding %s/%s still grant CI rights in a namespace none of the given clusters uses; if no cluster CI deploys lives there, delete them:\n  %s -n %s delete role,rolebinding %s\n%s",
				r.Namespace, r.Name, t.kubectl(""), r.Namespace, r.Name, viaBastion)
		}
	}
}

func describeObject(kind, namespace, name string) string {
	if namespace == "" {
		return kind + " " + name
	}
	return kind + " " + namespace + "/" + name
}

// checkIsManagement refuses a management kubeconfig that does not reach the
// --management cluster itself: the access would grant CI another cluster's
// objects, and protect a cluster that is not there.
func checkIsManagement(ctx context.Context, t *target, mg *config.ClusterConfig) error {
	ns, name := mg.Metadata.Namespace, mg.Metadata.Name
	st, err := t.m.State(ctx, ns, name)
	if err != nil {
		return fmt.Errorf("reading Cluster %s/%s on %s: %w", ns, name, t.source, err)
	}
	if !st.Exists {
		return fmt.Errorf("%s holds no Cluster %s/%s: --management-kubeconfig must reach the --management cluster, which CI connects to and which manages itself. Nothing was applied", t.source, ns, name)
	}
	self, _, err := t.m.SelfHosted(ctx, ns, name, t.kubeconfig, st)
	if err != nil {
		return err
	}
	if !self {
		return fmt.Errorf("%s holds Cluster %s/%s but is not that cluster: --management-kubeconfig must reach the --management cluster itself. Nothing was applied", t.source, ns, name)
	}
	return nil
}

func confirmCIApply(cmd *cobra.Command, source string) error {
	if f, ok := confirmIn.(*os.File); ok && !term.IsTerminal(int(f.Fd())) {
		return errors.New("refusing to apply without --yes when there is no terminal to confirm on")
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Apply these to %s? Type yes to continue: ", source)
	line, err := bufio.NewReader(confirmIn).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(line) != "yes" {
		return errors.New("not confirmed; nothing applied")
	}
	return nil
}

// waitForToken waits for the token controller to fill in the token Secret
// and returns its data. The data is never printed.
func waitForToken(ctx context.Context, c client.Client, timeout, poll time.Duration) (map[string][]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	key := client.ObjectKey{Namespace: ciaccess.AccessNamespace, Name: ciaccess.TokenSecret}
	for {
		var s corev1.Secret
		err := c.Get(ctx, key, &s)
		switch {
		case err == nil && len(s.Data["token"]) > 0 && len(s.Data["ca.crt"]) > 0:
			return s.Data, nil
		case err != nil && !apierrors.IsNotFound(err) && ctx.Err() == nil:
			return nil, fmt.Errorf("reading Secret %s/%s: %w", key.Namespace, key.Name, err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the token Secret %s/%s was not filled in within %s (is the token controller running?)", key.Namespace, key.Name, timeout)
		case <-time.After(poll):
		}
	}
}

// applyInOrder server-side applies the objects exactly as listed and
// confirmed, one by one: the policy first, then each Namespace, then the
// identity and its rights. Nothing is applied that the prompt did not show.
func applyInOrder(ctx context.Context, c client.Client, objs []*unstructured.Unstructured, force bool, errOut io.Writer) error {
	opts := []client.ApplyOption{client.FieldOwner(cluster.FieldManagerFor(ciFieldManager))}
	if force {
		opts = append(opts, client.ForceOwnership)
	}
	for _, o := range objs {
		what := describeObject(o.GetKind(), o.GetNamespace(), o.GetName())
		if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(o.DeepCopy()), opts...); err != nil {
			if apierrors.IsConflict(err) {
				return fmt.Errorf("applying %s: another field manager, usually an earlier `kubectl apply` of this access, owns fields set differently; nothing of theirs was changed. Review `hydra ci render`, then rerun with --force-conflicts: %w", what, err)
			}
			return fmt.Errorf("applying %s: %w", what, err)
		}
	}
	_, _ = fmt.Fprintf(errOut, "applied %d objects\n", len(objs))
	return nil
}

// checkUsersEnvironment refuses a token user that is not the subject GitHub
// gives a job of environment env. That subject is what makes the
// environment's branch policy (checked before applying) cover the token:
// with no stored secret, the policy restricts only jobs that run in it.
func checkUsersEnvironment(users []string, env string) error {
	for _, u := range users {
		if !strings.HasSuffix(u, ":environment:"+env) {
			return fmt.Errorf("--user %s is not a job of environment %s (its sub must end in :environment:%s), so that environment's branch policy would not restrict it. Bind the environment's subject, e.g. <prefix>repo:<owner>/<repo>:environment:%s", u, env, env, env)
		}
	}
	return nil
}

// ciAudience is the audience CI's kubeconfig requests a token for: --audience,
// or the only audience of the management cluster's authenticator whose
// prefix the first --user carries.
func ciAudience(o *ciInitOptions, in *ciInputs, mg *config.ClusterConfig) (string, error) {
	if len(in.users) == 0 {
		return "", nil
	}
	a := mg.Spec.ControlPlane.Authentication
	if a == nil {
		return "", errors.New("--user needs the management cluster's hydra.yaml to trust a token issuer (spec.controlPlane.authentication)")
	}
	for _, j := range a.JWT {
		if !strings.HasPrefix(in.users[0], j.UsernamePrefix) {
			continue
		}
		// hydra ci token speaks GitHub Actions' token endpoint only.
		if strings.TrimSuffix(j.Issuer, "/") != config.GitHubActionsIssuer {
			return "", fmt.Errorf("--user %s comes from %s; init writes a kubeconfig for GitHub Actions' tokens (%s) only. For another issuer, bind the user with `hydra ci render --user` and apply it, and give CI a kubeconfig that fetches that issuer's token", in.users[0], j.Issuer, config.GitHubActionsIssuer)
		}
		// One kubeconfig requests one audience from one issuer: every user
		// must come from this authenticator.
		for _, u := range in.users[1:] {
			if !strings.HasPrefix(u, j.UsernamePrefix) {
				return "", fmt.Errorf("--user %s and %s come from different authenticators; init manages one issuer's users. Running it again for another would replace these bindings: for several issuers, render once with every --user (`hydra ci render`) and apply that", in.users[0], u)
			}
		}
		if o.audience != "" {
			if !slices.Contains(j.Audiences, o.audience) {
				return "", fmt.Errorf("--audience %q is not one of the authenticator's audiences %q", o.audience, j.Audiences)
			}
			return o.audience, nil
		}
		if len(j.Audiences) != 1 {
			return "", fmt.Errorf("the authenticator for %s lists several audiences %q: choose one with --audience", in.users[0], j.Audiences)
		}
		return j.Audiences[0], nil
	}
	return "", fmt.Errorf("--user %s matches no authenticator of the management cluster", in.users[0])
}

// guardEnforcedAs is guardEnforced for a token user, impersonated with groups:
// with system:masters before its rights are bound (the policy alone), with
// system:authenticated after (as a real token arrives). It proves RBAC and
// the policy for that username, not the token path.
var guardEnforcedAs = func(ctx context.Context, t *target, user string, groups []string, mg *config.ClusterConfig, timeout time.Duration, errOut io.Writer) error {
	rc, err := clientcmd.RESTConfigFromKubeConfig(t.dialled)
	if err != nil {
		return err
	}
	rc.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: groups}
	c, err := client.New(rc, client.Options{})
	if err != nil {
		return err
	}
	live, err := liveCluster(ctx, t, mg)
	if err != nil {
		return err
	}
	return probeGuard(ctx, c, t.m.C, probeCopy(live), timeout, errOut)
}

// liveCluster reads the management cluster's Cluster, as admin.
func liveCluster(ctx context.Context, t *target, mg *config.ClusterConfig) (*unstructured.Unstructured, error) {
	live := &unstructured.Unstructured{}
	live.SetAPIVersion("cluster.x-k8s.io/v1beta2")
	live.SetKind("Cluster")
	if err := t.m.C.Get(ctx, client.ObjectKey{Namespace: mg.Metadata.Namespace, Name: mg.Metadata.Name}, live); err != nil {
		return nil, fmt.Errorf("reading Cluster %s/%s for the guard probe: %w", mg.Metadata.Namespace, mg.Metadata.Name, err)
	}
	return live, nil
}

// guardEnforced waits until the API server enforces hydra-ci-guard for the
// CI identity, proven with its own token, before that token is stored
// anywhere. A policy just created takes the API server a moment to load, and
// in that moment the identity's RBAC stands unguarded (seen on kind: one real
// write to the management cluster's Cluster passed right after an update,
// the next was denied).
//
// The probe writes nothing: it creates, as CI, a copy of the management
// cluster's live Cluster (spec and labels, so that the CRD schema and Cluster
// API's webhook accept the body). The policy runs before storage, so an
// enforced policy denies it, and otherwise storage answers AlreadyExists.
//
// It proves that a guard is enforced, not which version: when init changes
// an already-loaded policy, the old one denies the probe too, and the new
// rules may still be loading for a moment after init returns.
var guardEnforced = func(ctx context.Context, t *target, token []byte, mg *config.ClusterConfig, timeout time.Duration, errOut io.Writer) error {
	live, err := liveCluster(ctx, t, mg)
	if err != nil {
		return err
	}
	rc, err := clientcmd.RESTConfigFromKubeConfig(t.dialled)
	if err != nil {
		return err
	}
	ci := rest.AnonymousClientConfig(rc)
	ci.BearerToken = string(token)
	c, err := client.New(ci, client.Options{})
	if err != nil {
		return err
	}
	return probeGuard(ctx, c, t.m.C, probeCopy(live), timeout, errOut)
}

// probeCopy is the live Cluster's identity, labels and spec, nothing the
// server owns (resourceVersion, uid, status), so its create reaches storage.
func probeCopy(live *unstructured.Unstructured) *unstructured.Unstructured {
	p := &unstructured.Unstructured{Object: map[string]any{}}
	p.SetAPIVersion(live.GetAPIVersion())
	p.SetKind(live.GetKind())
	p.SetNamespace(live.GetNamespace())
	p.SetName(live.GetName())
	p.SetLabels(live.GetLabels())
	if spec, ok := live.Object["spec"]; ok {
		p.Object["spec"] = spec
	}
	return p
}

// probeGuard creates probe through ci, which authenticates as the CI
// identity, until the guard denies it. admin removes a copy that was created
// (only if the original vanished meanwhile), so a race leaves nothing behind.
func probeGuard(ctx context.Context, ci, admin client.Client, probe *unstructured.Unstructured, timeout time.Duration, errOut io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	what := describeObject(probe.GetKind(), probe.GetNamespace(), probe.GetName())
	waiting := false
	var last error
	for {
		attempt := probe.DeepCopy()
		err := ci.Create(ctx, attempt)
		switch {
		case err != nil && strings.Contains(err.Error(), ciaccess.PolicyName):
			return nil
		case err == nil:
			// Delete exactly the object CI created (its UID, which Create
			// filled in), never one that replaced it meanwhile.
			uid := attempt.GetUID()
			if uid == "" {
				_, _ = fmt.Fprintf(errOut, "warning: the probe created %s but the server returned no UID; not deleting it. Inspect it by hand\n", what)
			} else if derr := admin.Delete(context.WithoutCancel(ctx), attempt, client.Preconditions{UID: &uid}); derr != nil && !apierrors.IsNotFound(derr) {
				_, _ = fmt.Fprintf(errOut, "warning: could not delete the probe's copy of %s (uid %s): %v\n", what, uid, derr)
			}
			return fmt.Errorf("the CI identity created %s: %s is not enforced. Inspect the policy", what, ciaccess.PolicyName)
		case apierrors.IsForbidden(err):
			// RBAC has not seen a binding just applied yet: retry, and say
			// so if it never does.
			last = err
		case apierrors.IsAlreadyExists(err):
			// Past RBAC: what is left to wait for is the policy.
			last = nil
		case !apierrors.IsAlreadyExists(err) && ctx.Err() == nil:
			return fmt.Errorf("checking that %s is enforced, as the CI identity (creating a copy of %s): %w", ciaccess.PolicyName, what, err)
		}
		if !waiting {
			waiting = true
			_, _ = fmt.Fprintf(errOut, "waiting for the API server to enforce %s (a new policy takes a moment to load)\n", ciaccess.PolicyName)
		}
		select {
		case <-ctx.Done():
			if last != nil {
				return fmt.Errorf("the CI identity was still refused by RBAC after %s, so %s could not be checked: %w", timeout, ciaccess.PolicyName, last)
			}
			return fmt.Errorf("%s was not enforced within %s: the CI identity's writes to %s are not yet refused; rerun init", ciaccess.PolicyName, timeout, what)
		case <-time.After(tokenPoll):
		}
	}
}

// ciChecklist is what init cannot do: steps that belong to whoever owns the
// network path and the repository's settings.
func ciChecklist(o *ciInitOptions, in *ciInputs, server string, env *environment) string {
	var b strings.Builder
	b.WriteString("\nDone by hydra: the access is applied")
	if !in.noServiceAccount {
		b.WriteString(", the ServiceAccount's kubeconfig stored")
	}
	if len(in.users) > 0 {
		fmt.Fprintf(&b, ", the token users' kubeconfig written to %s", o.kubeconfigOut)
	}
	b.WriteString(".\n\nStill to do, by a person:\n")
	fmt.Fprintf(&b, "  [ ] Network: the runner must reach %s and nothing else it does not need.\n"+
		"      Whoever owns the path (a VPN or tailnet admin, a tunnel, a self-hosted runner) sets it up;\n"+
		"      hydra does not. Check it with a run that holds no credentials.\n", server)
	if env.noBranchPolicy() {
		fmt.Fprintf(&b, "  [ ] Environment %s: NO BRANCH POLICY (--allow-any-branch). Any branch's workflow can use it.\n"+
			"      Restrict it to your default branch (Settings → Environments → %s).\n", o.env, o.env)
	} else {
		fmt.Fprintf(&b, "  [x] Environment %s has a branch policy; confirm it allows your default branch only.\n", o.env)
	}
	if len(in.users) > 0 {
		fmt.Fprintf(&b, "  [ ] Commit %s. The workflow points KUBECONFIG at it, needs `permissions: id-token: write`,\n"+
			"      and runs `hydra` from PATH. Its first run is the proof of the token path: init checked the\n"+
			"      policy by impersonating the user, not GitHub's token or the API server's authenticator.\n", o.kubeconfigOut)
	}
	b.WriteString("  [ ] Prove it: open a pull request that changes only a comment in a workload cluster's hydra.yaml.\n" +
		"      Expect a plan with no changes; merging it should apply nothing.\n")
	if !in.noServiceAccount {
		fmt.Fprintf(&b, "  [ ] Revoking the ServiceAccount: delete Secret %s/%s on the management cluster; rerun init to issue a new token.\n",
			ciaccess.AccessNamespace, ciaccess.TokenSecret)
	}
	if len(in.users) > 0 {
		b.WriteString("  [ ] Revoking a token user: delete its subject from the hydra-ci RoleBindings and ClusterRoleBinding\n" +
			"      (render without that --user and apply), or remove the authenticator from the management cluster's hydra.yaml.\n")
	}
	return b.String()
}

// lookupHost resolves a DNS name; tests replace it.
var lookupHost = net.DefaultResolver.LookupHost

// sameAddr reports whether two strings are the same IP address.
func sameAddr(a, b string) bool {
	x, errx := netip.ParseAddr(a)
	y, erry := netip.ParseAddr(b)
	return errx == nil && erry == nil && x == y
}

// checkEndpointAliases refuses a cluster CI deploys whose controlPlaneEndpoint
// is a DNS name that resolves, from here, to one of the management cluster's
// addresses. The guard pins each cluster's endpoint to the string its
// hydra.yaml gives and refuses the management cluster's own, but cannot
// resolve names: render stays offline, so init checks it. A name that is
// later pointed elsewhere is DNS's to guard, not hydra's.
func checkEndpointAliases(ctx context.Context, mg *config.ClusterConfig, clusters []*config.ClusterConfig, given []string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resolve := func(host string) ([]string, error) {
		if _, err := netip.ParseAddr(host); err == nil {
			return []string{host}, nil
		}
		addrs, err := lookupHost(ctx, host)
		if err != nil {
			return nil, err
		}
		return addrs, nil
	}
	mgHost, _, err := config.SplitEndpoint(mg.Spec.Network.ControlPlaneEndpoint)
	if err != nil {
		return fmt.Errorf("the management cluster's controlPlaneEndpoint: %w", err)
	}
	mgAddrs, err := resolve(mgHost)
	if err != nil {
		return fmt.Errorf("resolving the management cluster's controlPlaneEndpoint %s: %w. Nothing was applied", mgHost, err)
	}
	if _, err := netip.ParseAddr(mgHost); err != nil {
		// The policy holds the addresses render was given for the name:
		// each one the name resolves to must be among them.
		for _, a := range mgAddrs {
			if !slices.ContainsFunc(given, func(g string) bool { return sameAddr(g, a) }) {
				return fmt.Errorf("the management cluster's controlPlaneEndpoint %s resolves to %s, which is not among --management-address %v: the policy would not refuse a managed network holding it. Nothing was applied", mgHost, a, given)
			}
		}
	}
	for _, c := range clusters {
		ep := c.Spec.Network.ControlPlaneEndpoint
		if c.Metadata.Name == mg.Metadata.Name || ep == "" {
			continue // a managed network's subnet is render's and the guard's to check
		}
		host, _, err := config.SplitEndpoint(ep)
		if err != nil {
			return fmt.Errorf("cluster %s: spec.network.controlPlaneEndpoint: %w", c.Metadata.Name, err)
		}
		addrs, err := resolve(host)
		if err != nil {
			return fmt.Errorf("cluster %s: resolving its controlPlaneEndpoint %s: %w. init checks it is not the management cluster's address; nothing was applied", c.Metadata.Name, host, err)
		}
		for _, a := range addrs {
			if slices.ContainsFunc(mgAddrs, func(m string) bool { return sameAddr(m, a) }) {
				return fmt.Errorf("cluster %s: its controlPlaneEndpoint %s resolves to %s, the management cluster's address: kube-vip would contest the management API. Nothing was applied", c.Metadata.Name, host, a)
			}
		}
	}
	return nil
}
