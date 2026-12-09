// Package ciaccess renders the management-cluster access a CI deploy runs
// with (PET-104): a ServiceAccount, the RBAC that `hydra cluster plan` and
// `hydra cluster apply` need for a set of clusters, and an admission policy
// that keeps the management cluster itself plan-only.
//
// Like package render it is a pure function of its input: the clusters'
// hydra.yaml files, no cluster, no network, no clock. The Secret names it
// grants and the address it protects come from those files, so they are
// never copied by hand.
package ciaccess

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/Petatron/hydra/internal/addons"
	"github.com/Petatron/hydra/internal/config"
	"github.com/Petatron/hydra/internal/render"
)

// The identity's fixed names. They are hydra's, not a site's: a site has one
// CI identity per management cluster.
const (
	// AccessNamespace holds the ServiceAccount and its token.
	AccessNamespace = "hydra-ci-access"
	// ServiceAccount is the CI identity, and the name of its Roles and
	// ClusterRole.
	ServiceAccount = "hydra-ci"
	// TokenSecret holds the ServiceAccount's long-lived token.
	TokenSecret = "hydra-ci-token"
	// PolicyName is the ValidatingAdmissionPolicy and its binding.
	PolicyName = "hydra-ci-guard"
)

// Username is the identity as the API server sees it.
func Username() string {
	return "system:serviceaccount:" + AccessNamespace + ":" + ServiceAccount
}

// Input is what Render reads.
type Input struct {
	// Management is the management cluster's own hydra.yaml. Its name and
	// control-plane address are what the policy protects; CI may plan it but
	// never change it, and is never given its Secrets.
	Management *config.ClusterConfig
	// Users are token users CI may authenticate as instead of, or during a
	// migration beside, the ServiceAccount: usernamePrefix + the mapped
	// claim of one of Management's JWT authenticators (PET-106).
	Users []string
	// NoServiceAccount leaves the ServiceAccount and its long-lived token
	// out, once CI authenticates with Users only.
	NoServiceAccount bool
	// Clusters are every cluster CI deploys. Management may be among them,
	// recognised by name: then CI may plan it (dry runs) in its namespace.
	// Left out, CI gets no rights in the management cluster's namespace unless
	// another cluster lives there.
	Clusters []*config.ClusterConfig
	// ManagementAddresses are the management cluster's IP addresses when
	// its controlPlaneEndpoint is a DNS name, which render cannot resolve.
	// The policy refuses a managed network holding any of them; init checks
	// they cover what the name resolves to. An IP endpoint is its own.
	ManagementAddresses []string
}

var (
	//go:embed templates/access.yaml.tmpl
	accessTemplate string

	tmpl = template.Must(template.New("access").
		Funcs(template.FuncMap{"q": strconv.Quote, "cel": celString, "celList": celList, "list": quotedList, "usernameMatch": usernameMatch}).
		Option("missingkey=error").
		Parse(accessTemplate))
)

type namespace struct {
	Name    string
	Secrets []string
	// Autoscalers name the Cluster Autoscaler objects hydra renders for the
	// clusters here (<cluster>-cluster-autoscaler, PET-110): the only ones
	// of their kinds CI may change.
	Autoscalers []string
}

type data struct {
	AccessNamespace    string
	ServiceAccount     string
	TokenSecret        string
	PolicyName         string
	Usernames          []string
	Users              []string
	BindServiceAccount bool
	Protected          string
	ProtectedEndpoint  string
	// ProtectedAddresses are the management cluster's IP addresses: its
	// endpoint when that is one, and Input.ManagementAddresses.
	ProtectedAddresses []string
	Namespaces         []namespace
	NamespaceNames     []string
	// Autoscaled are the clusters, as namespace/name, whose autoscaler CI
	// may write (never the management cluster's): the guard pins every
	// autoscaler object CI writes to one of them.
	Autoscaled []string
	// MachinePolicy is the admission policy that fences every autoscaler's
	// Machine updates, applied with this file.
	MachinePolicy string
	// MachinePolicyName names it, for CI's read of it.
	MachinePolicyName string
	// AutoscalerSuffix names an autoscaler: <cluster> + AutoscalerSuffix.
	AutoscalerSuffix string
	// ClusterLabelKey labels every object hydra renders with its cluster.
	ClusterLabelKey string
	// AutoscalerImages are the only images an autoscaler may run: the
	// releases this hydra pins.
	AutoscalerImages []string
	// The autoscaler's pinned mount and resources (render's Autoscaler*
	// constants).
	AutoscalerMountPath, AutoscalerCPURequest, AutoscalerMemoryRequest, AutoscalerMemoryLimit string
	// AutoscalerArgs is a CEL list expression of the arguments an autoscaler
	// must run with, render.AutoscalerArgs for the object's namespace and
	// cluster.
	AutoscalerArgs string
	// Scalable is a CEL map literal: for each cluster in Autoscaled, the
	// MachineDeployments its autoscaler may scale.
	Scalable string
	// Listed are the clusters CI deploys, as namespace/name, the management
	// cluster never among them (PET-107): every Cluster API object CI writes
	// must be one of theirs.
	Listed []string
	// Endpoints is a CEL map literal: for each cluster in Listed, the host of
	// its spec.network.controlPlaneEndpoint, or '' when hydra.yaml names none
	// (on a managed network the provider chooses it).
	Endpoints string
	// Credentials is a CEL map literal: for each cluster in Listed, the
	// hypervisor credentials Secret its HydraCluster names, or ''.
	Credentials string
	// Versions is a CEL map literal: for each Cluster API group, the only
	// version CI may write it in, the one hydra renders.
	Versions string
}

// capiVersion is the version of Cluster API's own groups hydra renders.
const capiVersion = "v1beta2"

// APIVersions are the versions hydra renders each Cluster API group in, and
// the only ones the policy lets CI write: the reference fields it checks sit
// at other paths in other versions. A test keeps this equal to render's
// output.
var APIVersions = map[string]string{
	"cluster.x-k8s.io":                capiVersion,
	"controlplane.cluster.x-k8s.io":   capiVersion,
	"bootstrap.cluster.x-k8s.io":      capiVersion,
	"infrastructure.cluster.x-k8s.io": "v1alpha1",
	"addons.cluster.x-k8s.io":         "v1alpha1",
}

// Render returns the access manifest for in, or why it cannot be rendered.
// Every reason is a configuration that CI could not deploy, or that the
// policy would get wrong.
func Render(in Input) ([]byte, error) {
	d, err := build(in)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, d); err != nil {
		return nil, fmt.Errorf("rendering CI access: %w", err)
	}
	return buf.Bytes(), nil
}

func build(in Input) (*data, error) {
	mg := in.Management
	if mg == nil {
		return nil, errors.New("no management cluster: its hydra.yaml names the cluster CI must never change")
	}
	if mg.Spec.Network.ControlPlaneEndpoint == "" {
		return nil, fmt.Errorf("management cluster %s has no spec.network.controlPlaneEndpoint: the policy needs its address, so that no cluster CI deploys can take it", mg.Metadata.Name)
	}
	endpoint, _, err := config.SplitEndpoint(mg.Spec.Network.ControlPlaneEndpoint)
	if err != nil {
		return nil, fmt.Errorf("management cluster %s: spec.network.controlPlaneEndpoint: %w", mg.Metadata.Name, err)
	}
	if len(in.Clusters) == 0 {
		return nil, errors.New("no clusters: give the hydra.yaml of every cluster CI deploys")
	}
	addrs, err := protectedAddresses(endpoint, in.ManagementAddresses)
	if err != nil {
		return nil, err
	}
	if err := checkUsers(in); err != nil {
		return nil, err
	}

	if err := checkNamespace(mg.Metadata.Name, mg.Metadata.Namespace); err != nil {
		return nil, err
	}
	// A namespace is granted only when a cluster CI deploys lives there. The
	// management cluster's is granted only when it is among Clusters: its Role
	// is what authorizes plan's dry runs, and nothing else needs it.
	secrets := map[string][]string{}
	autoscalers := map[string][]string{}
	var autoscaled, listed []string
	endpoints, credentials := map[string]string{}, map[string]string{}
	scalable := map[string][]string{}
	seen := map[string]string{}
	planned := false
	for _, c := range in.Clusters {
		name, ns := c.Metadata.Name, c.Metadata.Namespace
		if prev, dup := seen[name]; dup {
			return nil, fmt.Errorf("cluster %s is given twice (namespaces %s and %s): hydra labels a cluster's objects by name, so names must be unique", name, prev, ns)
		}
		seen[name] = ns
		if err := checkNamespace(name, ns); err != nil {
			return nil, err
		}
		if name == mg.Metadata.Name {
			if ns != mg.Metadata.Namespace {
				return nil, fmt.Errorf("cluster %s/%s has the management cluster's name but not its namespace (%s)", ns, name, mg.Metadata.Namespace)
			}
			if !reflect.DeepEqual(*c, *mg) {
				return nil, fmt.Errorf("the -f file for cluster %s differs from the --management file: give the same hydra.yaml for both, so the cluster CI plans is the one the policy protects", name)
			}
			planned = true
			if _, ok := secrets[ns]; !ok {
				secrets[ns] = nil
			}
			// Plan dry-runs its autoscaler's objects, which RBAC authorizes
			// like the real write; the guard refuses the real one.
			if c.Spec.RunsAutoscaler() {
				autoscalers[ns] = append(autoscalers[ns], config.AutoscalerName(name))
			}
			continue // planned, never written; its Secrets are never granted
		}
		if strings.HasPrefix(name, mg.Metadata.Name+"-") {
			return nil, fmt.Errorf("cluster %s: names starting %q are the management cluster's to the policy (pre-hydra objects carry no label), so CI could never apply it; rename the cluster", name, mg.Metadata.Name+"-")
		}
		key := ns + "/" + name
		listed = append(listed, key)
		endpoints[key], credentials[key] = "", ""
		if endpoints[key], err = workloadHost(c, endpoint, addrs); err != nil {
			return nil, err
		}
		s := append(secrets[ns], name+"-kubeconfig")
		if h := c.Spec.Hypervisor; h != nil && h.CredentialsSecretName != "" {
			if err := checkCredentials(c, mg); err != nil {
				return nil, err
			}
			s = append(s, h.CredentialsSecretName)
			credentials[key] = h.CredentialsSecretName
		}
		secrets[ns] = s
		if c.Spec.RunsAutoscaler() {
			autoscalers[ns] = append(autoscalers[ns], config.AutoscalerName(name))
			autoscaled = append(autoscaled, ns+"/"+name)
			scalable[ns+"/"+name] = render.ScaledPools(c)
		}
	}
	if err := checkAutoscalerPrefixes(in, mg); err != nil {
		return nil, err
	}
	if _, shared := secrets[mg.Metadata.Namespace]; shared && !planned {
		return nil, fmt.Errorf("namespace %s holds the management cluster %s and a cluster CI deploys, so CI would get write rights beside the management cluster without planning it: give the management cluster's hydra.yaml with -f too, or move the other cluster to a namespace of its own", mg.Metadata.Namespace, mg.Metadata.Name)
	}
	d := &data{
		AccessNamespace:    AccessNamespace,
		ServiceAccount:     ServiceAccount,
		TokenSecret:        TokenSecret,
		PolicyName:         PolicyName,
		BindServiceAccount: !in.NoServiceAccount,
		Users:              slices.Sorted(slices.Values(in.Users)),
		Protected:          mg.Metadata.Name,
		ProtectedEndpoint:  endpoint,
		ProtectedAddresses: addrs,
		Autoscaled:         slices.Sorted(slices.Values(autoscaled)),
		Listed:             slices.Sorted(slices.Values(listed)),
		MachinePolicy:      strings.TrimPrefix(string(render.MachinePolicy()), "---\n"),
		MachinePolicyName:  render.MachinePolicyName,
		AutoscalerSuffix:   config.AutoscalerSuffix,
		ClusterLabelKey:    render.ClusterLabelKey,
		AutoscalerImages:   autoscalerImages(),

		AutoscalerMountPath:     render.AutoscalerMountPath,
		AutoscalerCPURequest:    render.AutoscalerCPURequest,
		AutoscalerMemoryRequest: render.AutoscalerMemoryRequest,
		AutoscalerMemoryLimit:   render.AutoscalerMemoryLimit,
	}
	if d.Scalable, err = celMap(scalable); err != nil {
		return nil, err
	}
	if d.AutoscalerArgs, err = autoscalerArgs(); err != nil {
		return nil, err
	}
	if err := d.setClusterMaps(endpoints, credentials); err != nil {
		return nil, err
	}
	for ns, s := range secrets {
		slices.Sort(s)
		a := slices.Sorted(slices.Values(autoscalers[ns]))
		d.Namespaces = append(d.Namespaces, namespace{Name: ns, Secrets: slices.Compact(s), Autoscalers: a})
		d.NamespaceNames = append(d.NamespaceNames, ns)
	}
	slices.SortFunc(d.Namespaces, func(a, b namespace) int { return strings.Compare(a.Name, b.Name) })
	slices.Sort(d.NamespaceNames)
	if d.BindServiceAccount {
		d.Usernames = append(d.Usernames, Username())
	}
	d.Usernames = append(d.Usernames, d.Users...)
	return d, nil
}

// protectedAddresses are the management cluster's IP addresses: its
// endpoint host when that is an IP, and the addresses given for it, sorted
// and without repeats. A name with none given is refused.
func protectedAddresses(endpoint string, given []string) ([]string, error) {
	var out []string
	if a, err := netip.ParseAddr(endpoint); err == nil {
		out = append(out, a.String())
	}
	for _, g := range given {
		a, err := netip.ParseAddr(g)
		if err != nil {
			return nil, fmt.Errorf("management address %q is not an IP address", g)
		}
		out = append(out, a.String())
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the management cluster's controlPlaneEndpoint %s is a DNS name, which render cannot resolve: give its IP addresses with --management-address, so the policy refuses them as a cluster's address or in a managed network (init checks they cover what the name resolves to)", endpoint)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// workloadHost is the host of c's controlPlaneEndpoint, or "" when its
// hydra.yaml names none, refusing the management cluster's address: its
// endpoint host mgHost, or one of its IP addresses addrs.
func workloadHost(c *config.ClusterConfig, mgHost string, addrs []string) (string, error) {
	ep := c.Spec.Network.ControlPlaneEndpoint
	if m := c.Spec.Network.ManagedNetwork; m != nil {
		if p, err := netip.ParsePrefix(m.Subnet); err == nil {
			for _, s := range addrs {
				if p.Contains(netip.MustParseAddr(s)) {
					return "", fmt.Errorf("cluster %s: its managed network %s holds the management cluster's address %s; the policy refuses it, since the provider could choose that address", c.Metadata.Name, m.Subnet, s)
				}
			}
		}
	}
	if ep == "" {
		return "", nil
	}
	host, _, err := config.SplitEndpoint(ep)
	if err != nil {
		return "", fmt.Errorf("cluster %s: spec.network.controlPlaneEndpoint: %w", c.Metadata.Name, err)
	}
	if host == mgHost || slices.Contains(addrs, host) {
		return "", fmt.Errorf("cluster %s: its controlPlaneEndpoint %s is the management cluster's address; the policy refuses it, and kube-vip would contest the management API", c.Metadata.Name, host)
	}
	return host, nil
}

// checkAutoscalerPrefixes refuses a cluster hydra runs the autoscaler for
// while another cluster in its namespace, the management cluster included,
// has a name that starts with its name plus "-", or that its own name starts
// with. The guard pins the autoscaler's scale rights to its pools' exact
// MachineDeployment names, <cluster>-<pool>, and either way round one of
// those names could be the neighbour's: edge with pool gpu-w and edge-gpu
// with pool w both render edge-gpu-w, whichever of the two is autoscaled.
// Decided on names, not today's pools, so adding a pool later cannot
// introduce a collision the access file was rendered without.
func checkAutoscalerPrefixes(in Input, mg *config.ClusterConfig) error {
	all := append([]*config.ClusterConfig{mg}, in.Clusters...)
	for _, c := range in.Clusters {
		if !c.Spec.RunsAutoscaler() || c.Metadata.Name == mg.Metadata.Name {
			continue
		}
		for _, o := range all {
			if o == c || o.Metadata.Namespace != c.Metadata.Namespace {
				continue
			}
			if strings.HasPrefix(o.Metadata.Name, c.Metadata.Name+"-") || strings.HasPrefix(c.Metadata.Name, o.Metadata.Name+"-") {
				return fmt.Errorf("cluster %s: hydra runs its Cluster Autoscaler, which may scale MachineDeployments named %s-<pool>, and cluster %s in the same namespace %s has a name that one of the two starts with plus \"-\", so a MachineDeployment of each could share a name; rename one, or move it to another namespace", c.Metadata.Name, c.Metadata.Name, o.Metadata.Name, c.Metadata.Namespace)
			}
		}
	}
	return nil
}

// userRE is a token user hydra binds: the characters a prefixed sub
// claim holds, and nothing that could break the policy's CEL or YAML.
var userRE = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{1,253}$`)

// checkUsers refuses token users no token could carry, or that could be
// someone else: each must start with the usernamePrefix of one of the
// management cluster's JWT authenticators, so it is a user only a token from
// that issuer yields, never a system: user or a certificate's.
func checkUsers(in Input) error {
	if in.NoServiceAccount && len(in.Users) == 0 {
		return errors.New("no identity: without the ServiceAccount, give at least one token user (--user)")
	}
	var prefixes []string
	if a := in.Management.Spec.ControlPlane.Authentication; a != nil {
		for _, j := range a.JWT {
			prefixes = append(prefixes, j.UsernamePrefix)
		}
	}
	seen := map[string]bool{}
	for _, u := range in.Users {
		if seen[u] {
			return fmt.Errorf("user %q is given twice", u)
		}
		seen[u] = true
		if len(prefixes) == 0 {
			return fmt.Errorf("user %q: the management cluster's hydra.yaml trusts no token issuer (spec.controlPlane.authentication), so no token can carry this user", u)
		}
		if !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(u, p) && len(u) > len(p) }) {
			return fmt.Errorf("user %q starts with none of the management cluster's usernamePrefixes %q, so no token yields it", u, prefixes)
		}
		if strings.HasPrefix(u, "system:") || !userRE.MatchString(u) {
			return fmt.Errorf("user %q cannot be bound: only letters, digits and - _ . : / @, and never a system: user", u)
		}
	}
	return nil
}

// usernameMatch is the policy's CEL match on the CI identities: one
// equality when there is one, as the hand-kept policy had.
func usernameMatch(names []string) (string, error) {
	quoted := make([]string, len(names))
	for i, n := range names {
		c, err := celString(n)
		if err != nil {
			return "", err
		}
		quoted[i] = c
	}
	if len(quoted) == 1 {
		return "request.userInfo.username == " + quoted[0], nil
	}
	return "request.userInfo.username in [" + strings.Join(quoted, ", ") + "]", nil
}

// checkNamespace refuses namespaces CI must never be granted rights in: the
// cluster's own system namespaces, and the one holding CI's token.
func checkNamespace(name, ns string) error {
	if ns == AccessNamespace || strings.HasPrefix(ns, "kube-") {
		return fmt.Errorf("cluster %s is in namespace %s: CI would get write and Secret rights there; hydra never grants them in %s or kube-*", name, ns, AccessNamespace)
	}
	return nil
}

// checkCredentials refuses a hypervisor credentials Secret name that would
// grant CI one of the management cluster's Secrets (its kubeconfig, CA and
// the rest Cluster API names after it, or its own hypervisor credentials), or
// any cluster's kubeconfig. The name comes from hydra.yaml, so a mistaken or
// hostile file must not widen what CI may read.
func checkCredentials(c, mg *config.ClusterConfig) error {
	cred, prefix := c.Spec.Hypervisor.CredentialsSecretName, mg.Metadata.Name+"-"
	why := ""
	switch {
	case strings.HasPrefix(cred, prefix):
		why = fmt.Sprintf("names starting %q are the management cluster's Secrets", prefix)
	case strings.HasSuffix(cred, "-kubeconfig"):
		why = "a <cluster>-kubeconfig Secret is a cluster's admin credentials"
	case c.Metadata.Namespace == mg.Metadata.Namespace && mg.Spec.Hypervisor != nil && cred == mg.Spec.Hypervisor.CredentialsSecretName:
		why = "it is the management cluster's own hypervisor credentials Secret"
	default:
		return nil
	}
	return fmt.Errorf("cluster %s: spec.hypervisor.credentialsSecretName %q cannot be granted to CI: %s. Give the cluster its own credentials Secret", c.Metadata.Name, cred, why)
}

// celString is s as a CEL string literal. Its inputs are DNS names, IPv4
// addresses and a ServiceAccount username, which hold no quote or backslash;
// anything else is refused at render time rather than escaped.
func celString(s string) (string, error) {
	if strings.ContainsAny(s, `'"\`+"\n") {
		return "", fmt.Errorf("%q cannot be written into the policy", s)
	}
	return "'" + s + "'", nil
}

// celMap is a CEL map literal from string to a list of strings, in key order.
func celMap(m map[string][]string) (string, error) {
	entries := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		key, err := celString(k)
		if err != nil {
			return "", err
		}
		v, err := celList(m[k])
		if err != nil {
			return "", err
		}
		entries = append(entries, key+": "+v)
	}
	return "{" + strings.Join(entries, ", ") + "}", nil
}

// setClusterMaps writes the policy's per-cluster endpoint and credentials
// maps and its version map.
func (d *data) setClusterMaps(endpoints, credentials map[string]string) error {
	var err error
	if d.Endpoints, err = celStringMap(endpoints); err != nil {
		return err
	}
	if d.Credentials, err = celStringMap(credentials); err != nil {
		return err
	}
	d.Versions, err = celStringMap(APIVersions)
	return err
}

// celStringMap is a CEL map literal from string to string, in key order.
func celStringMap(m map[string]string) (string, error) {
	entries := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		key, err := celString(k)
		if err != nil {
			return "", err
		}
		v, err := celString(m[k])
		if err != nil {
			return "", err
		}
		entries = append(entries, key+": "+v)
	}
	return "{" + strings.Join(entries, ", ") + "}", nil
}

// autoscalerArgs is render.AutoscalerArgs as a CEL list expression, its
// namespace and cluster read from the request and the object's label.
func autoscalerArgs() (string, error) {
	const ns, cl = "\x00ns\x00", "\x00cl\x00"
	l, err := celList(render.AutoscalerArgs(ns, cl))
	if err != nil {
		return "", err
	}
	l = strings.ReplaceAll(l, ns, "' + request.namespace + '")
	return strings.ReplaceAll(l, cl, "' + variables.cl + '"), nil
}

// autoscalerImages are the Cluster Autoscaler images this hydra pins.
func autoscalerImages() []string {
	tags := addons.ClusterAutoscalerTags()
	images := make([]string, len(tags))
	for i, t := range tags {
		images[i] = addons.ClusterAutoscalerRepository + ":" + t
	}
	return images
}

// celList is a CEL list literal of strings.
func celList(items []string) (string, error) {
	q := make([]string, len(items))
	for i, s := range items {
		c, err := celString(s)
		if err != nil {
			return "", err
		}
		q[i] = c
	}
	return "[" + strings.Join(q, ", ") + "]", nil
}

// quotedList is a YAML flow-sequence body of double-quoted strings.
func quotedList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = strconv.Quote(s)
	}
	return strings.Join(q, ", ")
}

// Kubeconfig builds the CI identity's kubeconfig from its token Secret's data
// (ca.crt and token) and the management API's URL. The result holds the
// token: callers hand it straight to where it is stored, never to output.
func Kubeconfig(server string, data map[string][]byte) ([]byte, error) {
	ca, token := data["ca.crt"], data["token"]
	if len(ca) == 0 || len(token) == 0 {
		return nil, fmt.Errorf("the token Secret %s/%s holds no token yet (the token controller fills it in)", AccessNamespace, TokenSecret)
	}
	const name = "hydra-ci"
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["management"] = &clientcmdapi.Cluster{Server: server, CertificateAuthorityData: ca}
	cfg.AuthInfos[name] = &clientcmdapi.AuthInfo{Token: string(token)}
	cfg.Contexts[name] = &clientcmdapi.Context{Cluster: "management", AuthInfo: name}
	cfg.CurrentContext = name
	return clientcmd.Write(*cfg)
}
