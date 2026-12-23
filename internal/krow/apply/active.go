package apply

import (
	"context"
	"fmt"
	"io"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/krow/emit"
	"krow/internal/krow/port"
	"krow/internal/krow/watch"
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

// labelScaleSetName is ARC's label on every runner pod.
const labelScaleSetName = watch.LabelARCScaleSetName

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

// Runner implements port.LiveRunners.
//
// A LIST and not a GET: the chart grants krow no `get` on pods in the runners' namespace. Selected by
// ARC's label, so a pod that is not a runner is not found, and compared by name here as well, because
// the fake clientset ignores field selectors.
func (c *Cluster) Runner(ctx context.Context, namespace, name string) (port.LiveStream, error) {
	pod, err := c.runnerPod(ctx, namespace, name)
	if err != nil {
		return port.LiveStream{}, err
	}
	over := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
	out := port.LiveStream{Pod: pod.Name, Done: over, Steps: watch.Steps(pod, over), ScaleSet: pod.Labels[labelScaleSetName]}
	if pod.Status.StartTime != nil {
		out.StartedAt = pod.Status.StartTime.UTC()
	}
	return out, nil
}

// RunnerLog implements port.LiveRunners.
func (c *Cluster) RunnerLog(ctx context.Context, namespace, name, container string, tailLines int64) (io.ReadCloser, error) {
	pod, err := c.runnerPod(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	return c.containerLog(ctx, pod, container, tailLines)
}

func (c *Cluster) runnerPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	if c == nil || c.Client == nil {
		return nil, fmt.Errorf("runner %s/%s: %w", namespace, name, port.ErrClusterUnavailable)
	}
	pods, err := c.Client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labelScaleSetName, FieldSelector: "metadata.name=" + name,
	})
	if err != nil {
		return nil, c.wrap(err, "list Pods", "", namespace)
	}
	for i := range pods.Items {
		if pods.Items[i].Name == name {
			return &pods.Items[i], nil
		}
	}
	return nil, fmt.Errorf("runner %s/%s: %w", namespace, name, port.ErrNotFound)
}
