package apply

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/krow/emit"
	"krow/internal/krow/port"
)

// Reading back what was applied.
//
// This lives in the apply package because it is the read half of the same conversation: Apply
// stamps the spec hash and claims the field manager, and this is what checks, later, whether either
// still holds. Putting it anywhere else would split the two ends of one protocol across packages.
//
// It reads with the ordinary typed client rather than an informer. The status is wanted by one
// screen when one person opens it — the same argument as the live view's poll: an informer and its
// cache exist to serve convergence loops and hot paths, and a page view is neither. One GET per
// page load, and the answer is as fresh as the page.
func (c *Cluster) CronJobState(ctx context.Context, namespace, name string) (port.WorkloadState, error) {
	if c == nil || c.Client == nil {
		return port.WorkloadState{}, fmt.Errorf("inspect %s/%s: %w", namespace, name, port.ErrClusterUnavailable)
	}
	cj, err := c.Client.BatchV1().CronJobs(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// A state, not an error: for a scheduled definition this is the sharpest finding the
		// inspector produces — the screen says "scheduled" and nothing will ever fire.
		return port.WorkloadState{Exists: false}, nil
	}
	if err != nil {
		if apierrors.IsForbidden(err) {
			return port.WorkloadState{}, fmt.Errorf("inspect %s/%s: krow may not read CronJobs in that "+
				"namespace, so drift cannot be checked. Grant `get` on cronjobs in %s: %w",
				namespace, name, namespace, err)
		}
		return port.WorkloadState{}, fmt.Errorf("inspect %s/%s: %w", namespace, name, err)
	}

	state := port.WorkloadState{
		Exists:   true,
		SpecHash: cj.Annotations[emit.AnnotationSpecHash],
	}
	// Field managers on the spec, deduplicated, krow and the status writers excluded. The
	// subresource check is what keeps kube-controller-manager out of the list: the controller
	// owns .status on every CronJob it runs, and reporting the system doing its job as drift
	// would bury the one entry that matters — a person with kubectl edit.
	seen := map[string]bool{}
	for _, mf := range cj.ManagedFields {
		if mf.Manager == c.FieldManager || mf.Subresource != "" || seen[mf.Manager] {
			continue
		}
		seen[mf.Manager] = true
		state.ForeignManagers = append(state.ForeignManagers, mf.Manager)
	}
	// The policy shares the CronJob's name (emit.Builder.networkPolicy). Read whether or not policies
	// are on: whether its absence matters is the screen's decision, which knows the flag.
	_, err = c.Client.NetworkingV1().NetworkPolicies(namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		state.NetworkPolicy = true
	case apierrors.IsNotFound(err):
	case apierrors.IsForbidden(err):
		state.NetworkPolicyErr = "krow may not read NetworkPolicies in " + namespace + "; grant `get` on networkpolicies"
	default:
		state.NetworkPolicyErr = err.Error()
	}
	return state, nil
}
