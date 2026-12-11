package watch

import (
	"context"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"

	"krow/internal/archive"
)

// LogSource opens one container's output.
//
// An interface rather than a direct call to pods/log for two reasons, and only the second is
// about testing. The first is that log capture is the one part of archiving that streams
// unbounded data from the cluster, so it is worth being able to see exactly where that happens:
// there is one implementation, it holds the only GetLogs call in the codebase, and the RBAC grants
// `get` on pods/log and nothing else.
//
// The second is demo mode. client-go's fake clientset answers every GetLogs with the literal
// string "fake logs", which would make the demo's archive technically correct and completely
// useless to look at. Demo mode injects a source that generates output shaped like the runtime
// that would have produced it — faking the *cluster*, exactly as demo.Kubelet does, while the
// watcher's own logic runs for real.
type LogSource interface {
	// Open streams a terminated container's output. It returns an error satisfying
	// IsGone when the pod has already been deleted, which the caller must record as
	// LogStateMissing rather than as a capture failure.
	Open(ctx context.Context, namespace, pod, container string) (io.ReadCloser, error)
}

// PodLogs reads from the API server. The only place in krow that calls pods/log.
type PodLogs struct {
	Client kubernetes.Interface
}

var _ LogSource = PodLogs{}

// Open streams one container's log.
//
// Previous=false, deliberately: emitted pods set restartPolicy: Never, so a container never
// restarts in place and there is no previous instance to read. If one somehow exists, its output
// belongs to a pod the archive already has a separate row for.
//
// No TailLines and no LimitBytes. The cap belongs to the archive, which enforces
// MaxLogBytesPerExecution across all sections and records that it truncated — a limit applied
// here would silently drop the tail of a long run and leave nothing saying so.
func (p PodLogs) Open(ctx context.Context, namespace, pod, container string) (io.ReadCloser, error) {
	stream, err := p.Client.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{
		Container: container,
		Follow:    false,
		Previous:  false,
		// Timestamps off: the archive stores the stream as the process wrote it, and prefixing
		// every line would change the bytes a user compares against their own local run.
		Timestamps: false,
	}).Stream(ctx)
	if err != nil {
		return nil, fmt.Errorf("stream logs of %s/%s container %s: %w", namespace, pod, container, err)
	}
	return stream, nil
}

// IsGone reports whether an error means the pod is no longer there.
//
// This is failure mode 3, and it is the difference between two states the archive keeps
// deliberately distinct: a pod deleted before its output could be read is LogStateMissing — the
// run happened, the record of what it printed is gone for good — while a read that failed for any
// other reason is LogStateFailed, which is a problem an operator can act on. Collapsing them would
// make the archive unable to say which of the two it was, and the TTL race is common enough that
// the answer matters.
func IsGone(err error) bool {
	return apierrors.IsNotFound(err) || apierrors.IsGone(err)
}

// sectionsFor lists the containers whose output is worth asking for, in run order.
//
// Init containers first, then the main container: that is the order they ran and the order the
// archive stores them in, so the execution page reads top to bottom as the pod happened. A clone
// that failed is the most useful section on the page and the main container's is empty, which is
// the case that makes the ordering load-bearing rather than cosmetic.
//
// Containers that never started are skipped. There is nothing to stream — the kubelet has no log
// file for a container it did not create — and asking would produce a failed capture that looks
// like a problem instead of a container that never ran.
func sectionsFor(pod *corev1.Pod, source LogSource) []archive.LogSectionReader {
	var out []archive.LogSectionReader
	add := func(status corev1.ContainerStatus, isInit bool) {
		if !ranAtAll(status) {
			return
		}
		namespace, podName, container := pod.Namespace, pod.Name, status.Name
		out = append(out, archive.LogSectionReader{
			Container: container,
			IsInit:    isInit,
			// Lazy: the archive decides when to read each section and stops early on the size
			// cap, so a runaway first container is not fully downloaded before the limit applies.
			Open: func(ctx context.Context) (io.ReadCloser, error) {
				return source.Open(ctx, namespace, podName, container)
			},
		})
	}
	for _, status := range pod.Status.InitContainerStatuses {
		add(status, true)
	}
	for _, status := range pod.Status.ContainerStatuses {
		add(status, false)
	}
	return out
}

// ranAtAll reports whether a container ever existed to have written anything.
//
// Terminated means it ran and stopped. Running means it started, which for a pod the watcher
// considers terminal means the status is merely stale — the logs are still there. Waiting means it
// never started: a missing Secret, an image that would not pull, a failed init container before
// it. Those have no output, and the pod-level reason already records why.
func ranAtAll(status corev1.ContainerStatus) bool {
	return status.State.Terminated != nil || status.State.Running != nil
}
