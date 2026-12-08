// Package config defines hydra.yaml, the CLI's only input (ADR-001).
//
// hydra.yaml is a user-facing artifact, never a state system: the CLI reads it,
// translates it into Cluster API resources, and keeps nothing about it anywhere.
package config

import "k8s.io/apimachinery/pkg/api/resource"

const (
	// APIVersion is the only apiVersion this CLI accepts.
	APIVersion = "hydra.io/v1alpha1"
	// Kind is the only kind this CLI accepts.
	Kind = "ClusterConfig"
)

// CNI modes. See NetworkSpec.CNI.
const (
	CNIHydra    = "hydra"
	CNIExternal = "external"
)

// Cluster Autoscaler modes. See ClusterSpec.Autoscaler.
const (
	AutoscalerHydra    = "hydra"
	AutoscalerExternal = "external"
)

// Node bootstrap modes. See ImageSpec.Bootstrap.
const (
	BootstrapPackages = "packages"
	BootstrapPrebaked = "prebaked"
)

// ClusterConfig describes one Hydra cluster.
type ClusterConfig struct {
	APIVersion string      `json:"apiVersion"`
	Kind       string      `json:"kind"`
	Metadata   Metadata    `json:"metadata"`
	Spec       ClusterSpec `json:"spec"`
}

// Metadata names the cluster.
type Metadata struct {
	// Name is the cluster's name. It becomes the Cluster API object names and
	// Cilium's cluster name, so it must be a DNS label of at most 32 characters.
	Name string `json:"name"`
	// Namespace is the management-cluster namespace the objects are created in.
	// Defaults to "default".
	Namespace string `json:"namespace,omitempty"`
}

// ClusterSpec is the desired cluster.
type ClusterSpec struct {
	// KubernetesVersion, e.g. v1.35.3. Defaults to the version this CLI is
	// tested with.
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`

	// Hypervisor names the libvirt TLS endpoint for this cluster. When omitted,
	// the provider's manager-wide hypervisor configuration is used.
	Hypervisor *HypervisorSpec `json:"hypervisor,omitempty"`

	// StoragePool is the libvirt pool machine disks are created in, and where
	// the base image must already be.
	StoragePool string `json:"storagePool"`

	Image        ImageSpec        `json:"image"`
	Network      NetworkSpec      `json:"network"`
	ControlPlane ControlPlaneSpec `json:"controlPlane"`
	NodePools    []NodePoolSpec   `json:"nodePools,omitempty"`

	// Autoscaler is who runs Cluster Autoscaler for the autoscaled pools:
	//   hydra     hydra renders one on the management cluster, in the
	//             cluster's namespace, at the release it pins for
	//             KubernetesVersion's minor (the default; PET-110). It reads
	//             Cluster API objects there and reaches the cluster through
	//             the <cluster>-kubeconfig Secret Cluster API maintains.
	//   external  hydra runs none. The pools still carry their bounds, and
	//             something else must run Cluster Autoscaler for them, or
	//             they stay at their minimum.
	// It changes nothing for a cluster without autoscaled pools.
	Autoscaler string `json:"autoscaler,omitempty"`

	// Addons are the cluster's user addons, each installed by Cluster API
	// Add-on Provider Helm (ADR-002, amended by PET-108). An entry either
	// declares its chart in full, or names a catalogue entry (deprecated).
	Addons []AddonSpec `json:"addons,omitempty"`
}

// AddonSpec is one user addon. The full form gives the chart itself
// (repoURL, chart, version, namespace, and optionally releaseName, values and
// protected); hydra installs it as declared and does not vet it. The
// name-only form names an entry of hydra's catalogue (internal/addons),
// optionally with a version and params; it is deprecated, and resolves to
// exactly what its full form would render.
type AddonSpec struct {
	// Name names the addon: its HelmChartProxy is <cluster>-<name>. In the
	// name-only form it is the catalogue entry, e.g. metrics-server.
	Name string `json:"name"`
	// Version is the chart version. The full form requires an exact
	// version; the name-only form takes one the catalogue allows, and
	// defaults to the catalogue's default.
	Version string `json:"version,omitempty"`
	// Params are a catalogue addon's declared settings (name-only form only);
	// unset ones take their defaults.
	Params map[string]any `json:"params,omitempty"`

	// RepoURL is the chart repository: an https:// Helm repository or an
	// oci:// registry. Full form only, and required there.
	RepoURL string `json:"repoURL,omitempty"`
	// Chart is the chart's name in that repository. Full form only.
	Chart string `json:"chart,omitempty"`
	// Namespace is where the release is installed on the workload cluster;
	// CAAPH creates it. Full form only.
	Namespace string `json:"namespace,omitempty"`
	// ReleaseName is the Helm release's name. Full form only; defaults to
	// Name.
	ReleaseName string `json:"releaseName,omitempty"`
	// Values are the chart's Helm values. Full form only. render writes
	// them into the HelmChartProxy as YAML (keys sorted, numbers as YAML
	// reads them), which is how Helm reads them too. "{{" is refused
	// anywhere in them: CAAPH runs values through Go templating, and render
	// must show what is installed. Never put a credential here: rendered
	// output and the proxy are readable; point the chart at a Secret.
	Values map[string]any `json:"values,omitempty"`
	// Protected makes removing the addon from hydra.yaml need
	// `apply --allow-remove=<name>`, because removing its proxy uninstalls
	// the release (and the CRDs and custom resources a chart may carry).
	// Full form only; defaults to true. render records it on the proxy
	// (hydra.io/protected), and apply reads it from there, so a change to it
	// takes effect once applied.
	Protected *bool `json:"protected,omitempty"`
}

// Full reports whether a declares its chart itself, rather than naming a
// catalogue entry: any full-form field makes it a full entry.
func (a AddonSpec) Full() bool {
	return a.RepoURL != "" || a.Chart != "" || a.Namespace != "" || a.ReleaseName != "" ||
		a.Values != nil || a.Protected != nil
}

// HypervisorSpec points the cluster at a hypervisor.
type HypervisorSpec struct {
	// Address is the libvirt TLS listener, host or host:port (default port 16514).
	Address string `json:"address"`
	// CredentialsSecretName names the Secret, in the cluster's namespace, that
	// holds cacert.pem, clientcert.pem and clientkey.pem. render references it
	// and never emits it: key material does not belong in rendered output.
	// Defaults to <cluster>-libvirt-pki.
	CredentialsSecretName string `json:"credentialsSecretName,omitempty"`
}

// ImageSpec selects what machines boot from.
type ImageSpec struct {
	// Name of the image volume in StoragePool.
	Name string `json:"name"`
	// Bootstrap is how a booted machine gets its container runtime and
	// Kubernetes packages:
	//   packages  install them from the distribution and pkgs.k8s.io at boot
	//             (the default; needs the package mirrors to be reachable)
	//   prebaked  the image already carries them (PET-77): containerd
	//             configured for the systemd cgroup driver, kubelet, kubeadm
	//             and kubectl at KubernetesVersion, qemu-guest-agent (started by
	//             udev on the guest-agent channel); see images/node
	Bootstrap string `json:"bootstrap,omitempty"`
}

// NetworkSpec is the cluster's addressing.
type NetworkSpec struct {
	// ControlPlaneEndpoint is the API address kube-vip holds: an IPv4 address
	// or DNS name, optionally with :6443 (the only port supported, since the
	// API server binds 6443 and kube-vip moves the address, not the port). It
	// must be outside every DHCP range on its network. Leave it empty with a
	// ManagedNetwork to let Hydra choose one on that network.
	ControlPlaneEndpoint string `json:"controlPlaneEndpoint,omitempty"`
	// Bridges are the site networks every machine is attached to, in order.
	Bridges []string `json:"bridges"`
	// ManagedNetwork asks Hydra to create and own a network for the cluster.
	// Machines get an interface on it in addition to Bridges.
	ManagedNetwork *ManagedNetworkSpec `json:"managedNetwork,omitempty"`
	// PodCIDR is shared by kubeadm and Cilium's IPAM pool, which gives each
	// node a /24 from it, so it must hold one /24 per node the cluster can
	// reach. Default 10.244.0.0/16.
	PodCIDR string `json:"podCIDR,omitempty"`
	// ServiceCIDR. Default 10.96.0.0/12.
	ServiceCIDR string `json:"serviceCIDR,omitempty"`
	// CNI is who installs the cluster's network plugin:
	//   hydra     hydra renders a Cilium HelmChartProxy, which Cluster API
	//             Add-on Provider Helm installs once the API is up and keeps
	//             at CiliumVersion (the default)
	//   external  hydra installs no CNI. Something else must (Argo CD, Helm, a
	//             person), with a pod CIDR matching PodCIDR. Nodes stay
	//             NotReady, and create keeps waiting, until it does.
	CNI string `json:"cni,omitempty"`
	// MTU for hydra's Cilium. Default 1500. Only valid with CNI hydra: an
	// external CNI takes its MTU from its own configuration.
	MTU int `json:"mtu,omitempty"`
	// CiliumVersion is hydra's Cilium chart version, one of those the
	// catalogue allows. Default: the catalogue's. Changing it upgrades
	// Cilium on the next apply. Only valid with CNI hydra.
	CiliumVersion string `json:"ciliumVersion,omitempty"`
	// NodeInterface is the guest interface whose address a node registers
	// with. Default enp1s0, the first virtio NIC.
	NodeInterface string `json:"nodeInterface,omitempty"`
	// VIPInterface is the guest interface kube-vip puts the endpoint on.
	// Defaults to NodeInterface when the endpoint is on the site network, or
	// to enp2s0 when it is on a ManagedNetwork behind a single bridge (the
	// managed NIC comes after the bridges). Must be set explicitly otherwise.
	VIPInterface string `json:"vipInterface,omitempty"`
}

// ManagedNetworkSpec mirrors HydraCluster.spec.managedNetwork.
type ManagedNetworkSpec struct {
	Name      string `json:"name"`
	Subnet    string `json:"subnet"`
	DHCPStart string `json:"dhcpStart"`
	DHCPEnd   string `json:"dhcpEnd"`
}

// MachineSize is the shape of one VM.
type MachineSize struct {
	VCPUs    int32             `json:"vcpus,omitempty"`
	Memory   resource.Quantity `json:"memory,omitzero"`
	DiskSize resource.Quantity `json:"diskSize,omitzero"`
}

// ControlPlaneSpec sizes the control plane.
type ControlPlaneSpec struct {
	// Replicas must be odd: 1, 3 or 5. Default 3.
	Replicas    int32 `json:"replicas,omitempty"`
	MachineSize `json:",inline"`
	// Schedulable removes the control-plane taint so workloads run on the
	// control plane. Defaults to true when there are no node pools.
	Schedulable *bool `json:"schedulable,omitempty"`
	// Authentication adds token authenticators to the API server, rendered
	// as its structured authentication configuration (--authentication-config,
	// Kubernetes v1.34 or later). The API server reloads that file, but under
	// Cluster API every change here is a control-plane spec change: it rolls
	// every control-plane machine.
	Authentication *AuthenticationSpec `json:"authentication,omitempty"`
}

// AuthenticationSpec configures how the API server authenticates bearer
// tokens beyond its own ServiceAccount tokens and certificates.
type AuthenticationSpec struct {
	// JWT authenticators, each trusting one OIDC issuer: for example a CI
	// system's workload identity tokens (GitHub Actions'), so that a deploy
	// holds no stored credential (PET-106).
	JWT []JWTAuthenticatorSpec `json:"jwt,omitempty"`
}

// JWTAuthenticatorSpec is one trusted issuer: a deliberately small subset of
// the API server's JWTAuthenticator. No groups are ever taken from a token,
// so a token can never add a group RBAC trusts.
type JWTAuthenticatorSpec struct {
	// Issuer is the issuer URL, https only; the API server fetches its
	// discovery document and keys from there, so the control plane needs
	// egress to it. Unreachable keys fail closed: token users are refused,
	// certificates still work.
	Issuer string `json:"issuer"`
	// Audiences the token must carry one of. Each must name this cluster,
	// so a token minted for another relying party, or another cluster
	// trusting the same issuer, is refused here. Default hydra:<cluster>.
	Audiences []string `json:"audiences,omitempty"`
	// UsernameClaim is the claim whose value becomes the username. Default
	// sub.
	UsernameClaim string `json:"usernameClaim,omitempty"`
	// UsernamePrefix is prepended to that value, so that a token's user can
	// never collide with another authenticator's or a system: user. Required.
	UsernamePrefix string `json:"usernamePrefix"`
	// RequiredClaims must each be present with exactly this string value.
	// An issuer such as GitHub's mints tokens for anyone who asks, so these
	// are what restrict which tokens authenticate (repository_id, the
	// workflow's job_workflow_ref, ...).
	RequiredClaims map[string]string `json:"requiredClaims,omitempty"`
}

// NodePoolSpec is one MachineDeployment of workers.
type NodePoolSpec struct {
	Name string `json:"name"`
	// Replicas is the fixed node count. Omit it when Autoscaling is set.
	Replicas    int32 `json:"replicas,omitempty"`
	MachineSize `json:",inline"`
	// Labels are applied to the pool's Nodes through the kubelet.
	Labels map[string]string `json:"labels,omitempty"`
	// Autoscaling, when set, gives Cluster Autoscaler the pool's bounds.
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`
}

// AutoscalingSpec bounds a pool for Cluster Autoscaler.
type AutoscalingSpec struct {
	Min int32 `json:"min"`
	Max int32 `json:"max"`
	// ScaleDown: false keeps Cluster Autoscaler from removing the pool's
	// nodes; it still adds them, up to Max. Default true. render sets the
	// pool's scale-down utilization threshold to "0" and its unneeded and
	// unready times to ten years, so no node there, an empty one included,
	// becomes a candidate; and labels its Machines hydra.io/scale-down:
	// "false", on which the management cluster's admission policy refuses the
	// autoscaler's delete mark. The annotations are what stop a drain:
	// Cluster Autoscaler evicts before it marks, so the policy alone would
	// leave a drained node in place.
	ScaleDown *bool `json:"scaleDown,omitempty"`
}

// ScalesDown reports whether Cluster Autoscaler may remove the pool's nodes.
func (a *AutoscalingSpec) ScalesDown() bool { return a.ScaleDown == nil || *a.ScaleDown }

// AutoscaledPools are the pools Cluster Autoscaler sizes.
func (s *ClusterSpec) AutoscaledPools() []NodePoolSpec {
	var out []NodePoolSpec
	for _, p := range s.NodePools {
		if p.Autoscaling != nil {
			out = append(out, p)
		}
	}
	return out
}

// RunsAutoscaler reports whether hydra runs the cluster's Cluster
// Autoscaler: autoscaler hydra and at least one autoscaled pool.
func (s *ClusterSpec) RunsAutoscaler() bool {
	return s.Autoscaler == AutoscalerHydra && len(s.AutoscaledPools()) > 0
}
