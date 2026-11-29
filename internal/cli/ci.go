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
	c.AddCommand(newCIRenderCommand(), newCIInitCommand())
	return c
}

// ciInputs are the flags render and init share.
type ciInputs struct {
	files      []string
	management string
}

func (in *ciInputs) addFlags(c *cobra.Command) {
	c.Flags().StringArrayVarP(&in.files, "file", "f", nil, "hydra.yaml of a cluster CI deploys; repeat for each (the management cluster's may be among them)")
	c.Flags().StringVar(&in.management, "management", "", "hydra.yaml of the management cluster: CI may plan it but never change it")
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
	out, err := ciaccess.Render(ciaccess.Input{Management: mg, Clusters: clusters})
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
	c.Flags().DurationVar(&o.timeout, "timeout", 2*time.Minute, "how long to wait for the token to be issued")
	return c
}

func (o *ciInitOptions) validate() error {
	var missing []string
	for _, f := range []struct{ name, v string }{
		{ciMgmtKubeconfigFlag, o.mgmtKubeconfig}, {ciRepoFlag, o.repo}, {ciEnvFlag, o.env}, {ciSecretFlag, o.secret},
	} {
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
	if err := o.validate(); err != nil {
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
	objs, err := cluster.Objects(manifest)
	if err != nil {
		return err
	}
	ctx, stop := interruptible(cmd)
	defer stop()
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
	if err := applyInOrder(ctx, t.m.C, objs, o.forceConflicts, errOut); err != nil {
		return err
	}
	data, err := waitForToken(ctx, t.m.C, o.timeout, tokenPoll)
	if err != nil {
		return err
	}
	if err := guardEnforced(ctx, t, data["token"], mg, o.timeout, errOut); err != nil {
		return err
	}
	kc, err := ciaccess.Kubeconfig(server, data)
	if err != nil {
		return err
	}
	if _, err := ghRunner(ctx, kc, errOut, "secret", "set", o.secret, "--env", o.env, "--repo", o.repo); err != nil {
		return fmt.Errorf("storing the kubeconfig as secret %s of environment %s with gh: %w. The access is applied; rerun init to store it", o.secret, o.env, err)
	}
	warnStaleRoles(ctx, t, objs, errOut)
	_, _ = fmt.Fprintf(errOut, "stored the kubeconfig of %s (server %s) as secret %s of environment %s in %s\n", ciaccess.Username(), server, o.secret, o.env, o.repo)
	_, err = io.WriteString(cmd.OutOrStdout(), ciChecklist(o, server, env))
	return err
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
	viaBastion := ""
	if t.tunnel != nil {
		viaBastion = "  (that kubeconfig reaches the API only from where it is routable; this run went through --bastion, so run it through an SSH tunnel to the same host)\n"
	}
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
	live := &unstructured.Unstructured{}
	live.SetAPIVersion("cluster.x-k8s.io/v1beta2")
	live.SetKind("Cluster")
	if err := t.m.C.Get(ctx, client.ObjectKey{Namespace: mg.Metadata.Namespace, Name: mg.Metadata.Name}, live); err != nil {
		return fmt.Errorf("reading Cluster %s/%s for the guard probe: %w", mg.Metadata.Namespace, mg.Metadata.Name, err)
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
			return fmt.Errorf("the CI identity created %s: %s is not enforced. Inspect the policy; nothing was stored", what, ciaccess.PolicyName)
		case !apierrors.IsAlreadyExists(err) && ctx.Err() == nil:
			return fmt.Errorf("checking that %s is enforced, as the CI identity (creating a copy of %s): %w. Nothing was stored", ciaccess.PolicyName, what, err)
		}
		if !waiting {
			waiting = true
			_, _ = fmt.Fprintf(errOut, "waiting for the API server to enforce %s (a new policy takes a moment to load)\n", ciaccess.PolicyName)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s was not enforced within %s: the CI identity's writes to %s are not yet refused. Nothing was stored; rerun init", ciaccess.PolicyName, timeout, what)
		case <-time.After(tokenPoll):
		}
	}
}

// ciChecklist is what init cannot do: steps that belong to whoever owns the
// network path and the repository's settings.
func ciChecklist(o *ciInitOptions, server string, env *environment) string {
	var b strings.Builder
	b.WriteString("\nDone by hydra: the access is applied and its kubeconfig stored.\n\nStill to do, by a person:\n")
	fmt.Fprintf(&b, "  [ ] Network: the runner must reach %s and nothing else it does not need.\n"+
		"      Whoever owns the path (a VPN or tailnet admin, a tunnel, a self-hosted runner) sets it up;\n"+
		"      hydra does not. Check it with a run that holds no credentials.\n", server)
	if env.noBranchPolicy() {
		fmt.Fprintf(&b, "  [ ] Environment %s: NO BRANCH POLICY (stored anyway, --allow-any-branch). Any branch's workflow can read the secret.\n"+
			"      Restrict it to your default branch (Settings → Environments → %s).\n", o.env, o.env)
	} else {
		fmt.Fprintf(&b, "  [x] Environment %s has a branch policy; confirm it allows your default branch only.\n", o.env)
	}
	b.WriteString("  [ ] Prove it: open a pull request that changes only a comment in a workload cluster's hydra.yaml.\n" +
		"      Expect a plan with no changes; merging it should apply nothing.\n")
	fmt.Fprintf(&b, "  [ ] Revoking: delete Secret %s/%s on the management cluster; rerun init to issue a new token.\n",
		ciaccess.AccessNamespace, ciaccess.TokenSecret)
	return b.String()
}
