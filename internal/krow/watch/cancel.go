package watch

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/archive"
	"krow/internal/krow/emit"
)

// CancelReason is what the archived row says happened. Plain, because it is shown as-is.
const CancelReason = "Cancelled"

// CancelMessage explains the row on the screen that shows it.
const CancelMessage = "Stopped from krow before it finished. Whatever the job printed up to that " +
	"moment is below; anything it would have printed afterwards never existed."

// CaptureNow archives the pods of a job that is still running, with their output, before somebody
// deletes it.
//
// It exists for one caller — cancellation — and the reason it exists rather than being left to the
// ordinary path is a race that always resolves the wrong way. Deleting a Job removes its pods, and
// this watcher archives pods it sees *terminate*; a deleted pod usually just disappears, so the
// informer's next event is the removal rather than a terminal status. Without this, cancelling
// would lose the output of precisely the run somebody cared enough to stop.
//
// **Best effort by contract.** The caller deletes the job whether or not this succeeded, because a
// cancel that refuses to cancel because it could not write history is a cancel that does not work.
// The count and the error are for reporting, never for aborting — see apply.Cluster.Cancel, and see
// the sentence the UI shows when the count is zero.
//
// Idempotent, like every other write here: the row id is derived from the pod UID, so capturing a
// pod the watcher later archives properly overwrites rather than duplicates.
func (w *Watcher) CaptureNow(ctx context.Context, namespace, jobName string) (int, error) {
	if w.Client == nil || w.Archive == nil {
		return 0, fmt.Errorf("capture %s/%s: no cluster or no archive is wired", namespace, jobName)
	}
	// job-name is the label the Job controller puts on every pod it creates. Selected at the
	// apiserver rather than filtered here, so a namespace full of other workloads costs nothing.
	pods, err := w.Client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "job-name=" + jobName,
	})
	if err != nil {
		return 0, fmt.Errorf("list the pods of job %s/%s: %w", namespace, jobName, err)
	}

	var captured int
	var firstErr error
	for i := range pods.Items {
		pod := &pods.Items[i]
		// Somebody else's pod that happens to share a job name is not ours to archive.
		if !Managed(pod) {
			continue
		}
		e, ok := ExecutionCancelled(pod, w.clock())
		if !ok {
			continue
		}
		ev := archive.TerminationEvent{
			Execution: e,
			// Read while the pod still exists, which is the entire point of doing this before the
			// delete rather than after it.
			Sections: sectionsFor(pod, w.logs()),
			Runtime:  pod.Annotations[emit.AnnotationRuntime],
		}
		if err := w.Archive.OnTerminated(ctx, ev); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		captured++
	}
	return captured, firstErr
}
