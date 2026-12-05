package addons

import "slices"

// ClusterAutoscalerRepository is where Cluster Autoscaler's official images
// are published. hydra renders only these, and hydra-ci-guard refuses an
// autoscaler Deployment running anything else (PET-110).
const ClusterAutoscalerRepository = "registry.k8s.io/autoscaling/cluster-autoscaler"

// clusterAutoscalerTags pins Cluster Autoscaler per Kubernetes minor: its
// minor tracks Kubernetes', and each entry is a release hydra was tested
// with. A minor missing here cannot run hydra's autoscaler; validation says
// so, and `spec.autoscaler: external` is the way round it. A change here is a
// reviewed change, like any pin.
//
// v1.35.2 is the release proven on hydra-wl0 (PET-10/12/13, PET-54). 1.33 is
// the first that resolves Cluster API v1beta2's apiGroup-shaped
// infrastructureRef, which scale-from-zero needs.
var clusterAutoscalerTags = map[string]string{
	"v1.35": "v1.35.2",
}

// ClusterAutoscalerImage is the image hydra runs for a Kubernetes minor
// ("v1.35"), and whether it pins one.
func ClusterAutoscalerImage(minor string) (string, bool) {
	tag, ok := clusterAutoscalerTags[minor]
	if !ok {
		return "", false
	}
	return ClusterAutoscalerRepository + ":" + tag, true
}

// ClusterAutoscalerTags lists the pinned releases, in minor order.
func ClusterAutoscalerTags() []string {
	minors := make([]string, 0, len(clusterAutoscalerTags))
	for m := range clusterAutoscalerTags {
		minors = append(minors, m)
	}
	slices.Sort(minors)
	tags := make([]string, len(minors))
	for i, m := range minors {
		tags[i] = clusterAutoscalerTags[m]
	}
	return tags
}
