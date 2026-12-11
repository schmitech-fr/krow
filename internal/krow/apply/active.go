package apply

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/krow/emit"
	"krow/internal/krow/port"
)

// Active lists the Jobs krow emitted in namespace that still have an active pod, newest first.
//
// One LIST, filtered by the label every emitted Job carries, so pods krow only observes (ARC's runners)
// never appear. status.active rather than "not yet complete": a Job between retries has no active pod
// and is not running, and a page that said otherwise would show a spinner over nothing. The chart grants
// list on jobs already.
func (c *Cluster) Active(ctx context.Context, namespace string) ([]port.ActiveRun, error) {
	if c == nil || c.Client == nil {
		return nil, fmt.Errorf("list active runs in %s: %w", namespace, port.ErrClusterUnavailable)
	}
	jobs, err := c.Client.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: emit.LabelDefinitionID,
	})
	if err != nil {
		return nil, c.wrap(err, "list Jobs", "", namespace)
	}
	var out []port.ActiveRun
	for _, j := range jobs.Items {
		if j.Status.Active == 0 {
			continue
		}
		run := port.ActiveRun{
			Definition:   j.Labels[emit.LabelDefinition],
			DefinitionID: j.Labels[emit.LabelDefinitionID],
			JobName:      j.Name,
			Namespace:    j.Namespace,
			LaunchedBy:   j.Spec.Template.Annotations[emit.AnnotationLaunchedBy],
		}
		if j.Status.StartTime != nil {
			run.StartedAt = j.Status.StartTime.UTC()
		}
		out = append(out, run)
	}
	sort.SliceStable(out, func(i, k int) bool { return out[i].StartedAt.After(out[k].StartedAt) })
	return out, nil
}

// labelScaleSetName is ARC's label on every runner pod. Spelled here rather than imported from watch,
// which this package does not depend on; watch.LabelARCScaleSetName is the same string.
const labelScaleSetName = "actions.github.com/scale-set-name"

// ActiveRunners lists ARC's runner pods in namespace that have not terminated, newest first.
//
// One LIST on pods, filtered by the scale-set label: the chart already grants list/watch on pods in that
// namespace, for the archiving watcher. A pod being deleted is not running any more, whatever its phase
// still says.
func (c *Cluster) ActiveRunners(ctx context.Context, namespace string) ([]port.ActiveRunner, error) {
	if c == nil || c.Client == nil {
		return nil, fmt.Errorf("list runner pods in %s: %w", namespace, port.ErrClusterUnavailable)
	}
	pods, err := c.Client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelScaleSetName})
	if err != nil {
		return nil, c.wrap(err, "list Pods", "", namespace)
	}
	var out []port.ActiveRunner
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil || (p.Status.Phase != corev1.PodPending && p.Status.Phase != corev1.PodRunning) {
			continue
		}
		run := port.ActiveRunner{ScaleSet: p.Labels[labelScaleSetName], PodName: p.Name, Namespace: p.Namespace}
		if p.Status.StartTime != nil {
			run.StartedAt = p.Status.StartTime.UTC()
		}
		out = append(out, run)
	}
	sort.SliceStable(out, func(i, k int) bool { return out[i].StartedAt.After(out[k].StartedAt) })
	return out, nil
}
