package apply

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
)

// Pruning the ConfigMaps a definition no longer references.
//
// The code and parameter ConfigMaps are immutable and content-addressed, which is what makes
// an edit safe: changing a snippet produces a *new* object, so a running occurrence can never
// have its file swapped underneath it. The cost of that design is that nothing ever replaces
// the old one — it is simply left behind. Fifty edits, fifty ConfigMaps, all immutable and all
// referenced by nothing.
//
// The RBAC already anticipated this: `delete` on configmaps carries the comment "for
// garbage-collecting the ones no live workload references any more". This is that.
//
// The whole difficulty is the word "live". A ConfigMap unreferenced by the *current* CronJob
// may still be mounted by an occurrence running right now, and deleting it would break a job
// mid-flight — turning a tidy-up into an outage. So the set of names to keep is the union of:
//
//   - what this apply just produced;
//   - what every Job object in the namespace references, which covers occurrences that are
//     running, pending, or finished but not yet cleaned up by the TTL controller;
//   - what every live CronJob's template references, which covers the next occurrence.
//
// Anything else is unreachable and is deleted.
//
// Ownership is not used, deliberately. An ownerReference from the ConfigMap to the CronJob
// would let Kubernetes garbage-collect it — and would delete it the moment the CronJob is
// deleted, including while an occurrence launched from it is still running. Kubernetes'
// collector does not know about the Jobs' references, because they are mounts rather than
// owners.

// prune deletes the definition's ConfigMaps that nothing can still reach.
//
// Best-effort by contract: it runs after a successful apply, and a failure here means some
// objects were left behind, not that the apply did not happen. The caller logs and continues,
// because reporting "your save failed" over a tidy-up would be a lie about the thing the user
// asked for.
func (c *Cluster) prune(ctx context.Context, d model.Definition, keep []string) error {
	live, err := c.referencedConfigMaps(ctx, d)
	if err != nil {
		return err
	}
	for _, name := range keep {
		live[name] = true
	}

	// Listed by definition ID rather than by name: a rename would orphan everything under the
	// old name, and the ID is what the emitter labels every object with for exactly this
	// reason.
	list, err := c.Client.CoreV1().ConfigMaps(d.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: emit.LabelDefinitionID + "=" + d.UID,
	})
	if err != nil {
		return fmt.Errorf("list ConfigMaps of %s/%s: %w", d.Namespace, d.Name, err)
	}

	var deleted int
	for _, cm := range list.Items {
		if live[cm.Name] {
			continue
		}
		// Only ours. The label selector should make this redundant, but a ConfigMap someone
		// else labelled by hand is not something to delete on the strength of a label.
		if cm.Labels[emit.LabelManagedBy] != emit.ManagedByValue {
			continue
		}
		err := c.Client.CoreV1().ConfigMaps(d.Namespace).Delete(ctx, cm.Name, metav1.DeleteOptions{
			// Deleted only if it is still the object we just listed. Without this, a
			// concurrent apply could recreate the name between the list and the delete and
			// this would remove the new one.
			Preconditions: &metav1.Preconditions{UID: &cm.UID},
		})
		switch {
		case apierrors.IsNotFound(err), apierrors.IsConflict(err):
			// Someone else got there first, or it changed under us. Either way it is not this
			// call's problem to resolve.
			continue
		case err != nil:
			return c.wrap(err, "delete ConfigMap", cm.Name, d.Namespace)
		}
		deleted++
	}
	if deleted > 0 && c.Logger != nil {
		c.Logger.Info("pruned ConfigMaps no live workload references",
			"definition", d.UID, "namespace", d.Namespace, "deleted", deleted)
	}
	return nil
}

// referencedConfigMaps collects every ConfigMap name reachable from a live workload in the namespace.
//
// Every workload, not only this definition's. Before BUG-37 the code ConfigMap was named by content
// alone, so two templates with one snippet shared it and its definition-id label named whichever had
// applied last; selecting on that label let deleting one template remove a map the other's CronJob
// still mounted. The name now carries the template, but the CronJobs applied before that still mount a
// shared map until they are saved again, and a mount by anyone is reason enough to keep an object. The
// candidates for deletion are still only this definition's (see prune); only the reasons to keep one
// widen.
func (c *Cluster) referencedConfigMaps(ctx context.Context, d model.Definition) (map[string]bool, error) {
	out := map[string]bool{}

	jobs, err := c.Client.BatchV1().Jobs(d.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list Jobs of %s/%s: %w", d.Namespace, d.Name, err)
	}
	for i := range jobs.Items {
		collectPodConfigMaps(&jobs.Items[i].Spec.Template.Spec, out)
	}

	cronJobs, err := c.Client.BatchV1().CronJobs(d.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list CronJobs of %s/%s: %w", d.Namespace, d.Name, err)
	}
	for i := range cronJobs.Items {
		collectPodConfigMaps(&cronJobs.Items[i].Spec.JobTemplate.Spec.Template.Spec, out)
	}
	return out, nil
}

// collectPodConfigMaps records every ConfigMap a pod spec can read.
//
// Both mechanisms, because the emitter uses both: the code arrives as a volume, the parameters
// and non-secret env as envFrom. Missing either would delete an object a running pod needs,
// which is the one outcome this whole file exists to avoid — so it also reads the places the
// emitter does *not* currently use (per-container volumes, valueFrom on a single variable),
// rather than assuming the emitter's current shape.
func collectPodConfigMaps(spec *corev1.PodSpec, out map[string]bool) {
	for _, v := range spec.Volumes {
		if v.ConfigMap != nil {
			out[v.ConfigMap.Name] = true
		}
		if v.Projected != nil {
			for _, src := range v.Projected.Sources {
				if src.ConfigMap != nil {
					out[src.ConfigMap.Name] = true
				}
			}
		}
	}
	containers := make([]corev1.Container, 0, len(spec.InitContainers)+len(spec.Containers))
	containers = append(containers, spec.InitContainers...)
	containers = append(containers, spec.Containers...)
	for _, ctr := range containers {
		for _, from := range ctr.EnvFrom {
			if from.ConfigMapRef != nil {
				out[from.ConfigMapRef.Name] = true
			}
		}
		for _, env := range ctr.Env {
			if env.ValueFrom != nil && env.ValueFrom.ConfigMapKeyRef != nil {
				out[env.ValueFrom.ConfigMapKeyRef.Name] = true
			}
		}
	}
}

// pruneAfterApply is the wrapper the apply path calls.
//
// Separate from prune so the "no cluster" and "not our business" cases are decided in one
// place, and so Launch can skip it: a launch applies prerequisites and *then* creates the Job,
// so pruning between those two steps would consider the Job it is about to create as
// non-existent and could delete the very ConfigMap it is about to mount.
func (c *Cluster) pruneAfterApply(ctx context.Context, d model.Definition, keep []string) {
	if err := c.prune(ctx, d, keep); err != nil {
		if c.Logger != nil {
			c.Logger.Warn("could not prune old ConfigMaps; they are harmless but will accumulate",
				"definition", d.UID, "err", err)
		}
	}
}
