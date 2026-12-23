package apply

import (
	"context"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/archive"
	"krow/internal/krow/emit"
	"krow/internal/krow/port"
	"krow/internal/krow/watch"
)

// Following a run while it happens.
//
// The archive answers "what did this do", after the fact, from a captured copy. This answers "what is it
// doing", now, by reading the pod. They are separate on purpose: the archive is the record and must survive
// the pod being deleted, while this is a window that closes when nobody is looking through it.
//
// **Nothing depends on it.** No state is kept, nothing is written, and a failure here changes nothing about
// the run — a pod already created finishes whatever happens to krow. That is what makes a live view
// admissible in a product whose central rule is that it stays off the critical path of an execution.
//
// It is deliberately not a watch or an informer. There is no desired state to converge on and no event to
// react to: somebody has a browser open, and when they close it the stream ends. A goroutine that outlived
// the request would be the product growing a background job to serve a screen nobody is reading.

// Follow implements port.LiveLogs.
//
// Two steps, and the first is the one that carries the information. A Job's pod is found by label rather
// than by name, because the name is the Job's plus a suffix the controller chooses — and asking for a name
// we guessed would report "no pod" for a run that has one. If there is no pod yet, or it has not started,
// the *status* is the answer: an empty pane with no explanation is the worst thing a live view can show.
func (c *Cluster) Follow(ctx context.Context, namespace, jobName string) (port.LiveStream, error) {
	owner, pod, err := c.locate(ctx, namespace, jobName)
	if err != nil {
		return port.LiveStream{}, err
	}
	if pod == nil {
		// Not an error. A Job is created before its pod, so this is the ordinary first half-second — and it
		// is also what a Job with no capacity looks like for much longer, which is why the sentence says
		// what is being waited for rather than "no pod".
		return port.LiveStream{Status: "waiting for Kubernetes to create the pod", DefinitionID: owner}, nil
	}

	stream := port.LiveStream{Pod: pod.Name, DefinitionID: owner}
	switch pod.Status.Phase {
	case corev1.PodSucceeded, corev1.PodFailed:
		// Terminal. Logs are still readable until the TTL controller removes the pod, so they are still
		// served — but Done tells the caller to stop rather than reconnect, because the archive is about to
		// become the authority and two sources of the same output is how they disagree.
		stream.Done = true
	case corev1.PodPending:
		stream.Status = pendingReason(pod)
		// No logs exist yet, and asking for them would return an error rather than nothing.
		return stream, nil
	}

	// Follow. Timestamps off: the log viewer shows what the program printed, and prefixing every line with
	// an RFC3339 stamp doubles the width of the output for information the archive already stores per run.
	req := c.Client.CoreV1().Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Follow: true,
		// The whole of it. A live view that started from "now" would show nothing for a job that had
		// already printed its interesting lines before the browser arrived.
		Timestamps: false,
	})
	out, err := req.Stream(ctx)
	if err != nil {
		if apierrors.IsForbidden(err) {
			return stream, fmt.Errorf("follow %s/%s: krow may not read pod logs in that namespace. "+
				"Grant `get` on pods/log in %s: %w", namespace, pod.Name, namespace, err)
		}
		// A pod that has just moved out of Pending can still refuse a log request for a moment. Reported as
		// a status rather than an error, so the browser retries instead of showing a failure that fixes
		// itself.
		stream.Status = "the pod's output is not available yet"
		return stream, nil
	}
	stream.Output = out
	return stream, nil
}

// pendingReason turns a pending pod into a sentence.
//
// It reuses the distinction the archiving watcher draws: a container waiting for a reason the kubelet only
// reports *after* trying is a fault, and anything else is progress. Saying which is which is the whole
// value of this line — "pulling the image" and "the Secret it mounts is missing" both look like a blank
// screen otherwise.
func pendingReason(pod *corev1.Pod) string {
	for _, group := range [][]corev1.ContainerStatus{
		pod.Status.InitContainerStatuses,
		pod.Status.ContainerStatuses,
	} {
		for _, cs := range group {
			w := cs.State.Waiting
			if w == nil || w.Reason == "" {
				continue
			}
			switch w.Reason {
			case "CreateContainerConfigError":
				return "blocked: a Secret or ConfigMap this job mounts is missing, so it will not start"
			case "ImagePullBackOff", "ErrImageNeverPull":
				return "blocked: the image could not be pulled"
			case "InvalidImageName":
				return "blocked: the image reference is not valid"
			case "CreateContainerError":
				return "blocked: the container could not be created"
			case "ContainerCreating", "PodInitializing":
				return "starting: " + w.Reason
			default:
				return "waiting: " + w.Reason
			}
		}
	}
	// No container status at all: the pod exists and the kubelet has not spoken yet, which is usually
	// scheduling.
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			return "waiting to be scheduled: " + cond.Reason
		}
	}
	return "starting"
}

// locate finds the Job, the definition its label names, and its newest pod — nil while there is none.
// Shared by Follow and the pipeline view's two reads, so all three answer "which pod is this run" the
// same way and refuse with the same RBAC sentences.
func (c *Cluster) locate(ctx context.Context, namespace, jobName string) (string, *corev1.Pod, error) {
	if c == nil || c.Client == nil {
		return "", nil, fmt.Errorf("follow %s/%s: %w", namespace, jobName, port.ErrClusterUnavailable)
	}
	if namespace == "" || jobName == "" {
		return "", nil, fmt.Errorf("follow: namespace and job name are required")
	}

	// The Job first, for whose it is. A run is addressed by its Job's name, and the caller decides who
	// may read its output by the definition this label names — so a Job that does not exist is not
	// found, rather than "waiting for a pod" for ever.
	job, err := c.Client.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil, fmt.Errorf("follow %s/%s: %w", namespace, jobName, port.ErrNotFound)
		}
		if apierrors.IsForbidden(err) {
			return "", nil, fmt.Errorf("follow %s/%s: krow may not get Jobs in that namespace. "+
				"Grant `get` on jobs in %s: %w", namespace, jobName, namespace, err)
		}
		return "", nil, fmt.Errorf("follow %s/%s: %w", namespace, jobName, err)
	}
	owner := job.Labels[emit.LabelDefinitionID]

	pods, err := c.Client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		// The label the Job controller puts on the pods it creates. Not krow's own label: this has to find
		// the pod even for a Job whose template somehow lost ours, and `job-name` is the one the controller
		// guarantees.
		LabelSelector: "job-name=" + jobName,
	})
	if err != nil {
		if apierrors.IsForbidden(err) {
			return "", nil, fmt.Errorf("follow %s/%s: krow may not list pods in that namespace, "+
				"so it cannot find the run's pod. Grant `list` on pods in %s: %w",
				namespace, jobName, namespace, err)
		}
		return "", nil, fmt.Errorf("follow %s/%s: %w", namespace, jobName, err)
	}
	if len(pods.Items) == 0 {
		return owner, nil, nil
	}

	// The newest pod, because a Job that retried has more than one and the interesting output is the
	// current attempt's. Compared on creation time rather than on name: the suffix is not ordered.
	pod := &pods.Items[0]
	for i := range pods.Items {
		if pods.Items[i].CreationTimestamp.After(pod.CreationTimestamp.Time) {
			pod = &pods.Items[i]
		}
	}
	return owner, pod, nil

}

// Steps implements port.LiveSteps: one read of the pod, no log stream.
func (c *Cluster) Steps(ctx context.Context, namespace, jobName string) (port.LiveStream, error) {
	owner, pod, err := c.locate(ctx, namespace, jobName)
	if err != nil {
		return port.LiveStream{}, err
	}
	if pod == nil {
		return port.LiveStream{Status: "waiting for Kubernetes to create the pod", DefinitionID: owner}, nil
	}
	over := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
	stream := port.LiveStream{Pod: pod.Name, DefinitionID: owner, Done: over, Steps: watch.Steps(pod, over)}
	if pod.Status.Phase == corev1.PodPending {
		stream.Status = pendingReason(pod)
	}
	return stream, nil
}

// StepLog implements port.LiveSteps: one container's output as it stands, not followed.
//
// TailLines and not LimitBytes, because LimitBytes keeps the *head*, and the end of a step is where it
// failed. The archive keeps the whole of it once the pod ends; this is a window on a run in progress.
func (c *Cluster) StepLog(ctx context.Context, namespace, jobName, container string, tailLines int64) (io.ReadCloser, error) {
	_, pod, err := c.locate(ctx, namespace, jobName)
	if err != nil {
		return nil, err
	}
	if pod == nil {
		return nil, fmt.Errorf("log of %s in %s/%s: no pod yet: %w", container, namespace, jobName, port.ErrNotFound)
	}
	return c.containerLog(ctx, pod, container, tailLines)
}

// containerLog opens what one container of a pod has printed so far.
func (c *Cluster) containerLog(ctx context.Context, pod *corev1.Pod, container string, tailLines int64) (io.ReadCloser, error) {
	namespace := pod.Namespace
	started := false
	for _, st := range watch.Steps(pod, false) {
		if st.Container == container {
			started = st.State == archive.StepRunning || st.ExitCode != nil
		}
	}
	if !started {
		// The kubelet has no log file for a container it has not created, and asking turns an ordinary
		// "not yet" into an apiserver error.
		return nil, fmt.Errorf("log of %s in %s/%s: not started: %w", container, namespace, pod.Name, port.ErrNotFound)
	}
	opts := &corev1.PodLogOptions{Container: container, Follow: false, Timestamps: false}
	if tailLines > 0 {
		opts.TailLines = &tailLines
	}
	out, err := c.Client.CoreV1().Pods(namespace).GetLogs(pod.Name, opts).Stream(ctx)
	if err != nil {
		if apierrors.IsForbidden(err) {
			return nil, fmt.Errorf("log of %s in %s/%s: krow may not read pod logs in that namespace. "+
				"Grant `get` on pods/log in %s: %w", container, namespace, pod.Name, namespace, err)
		}
		return nil, fmt.Errorf("log of %s in %s/%s: %w", container, namespace, pod.Name, err)
	}
	return out, nil
}
