package apply

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Cancel stops one run: capture what it printed, then delete its Job.
//
// **It deletes the Job and never the CronJob.** Those are different acts by a wide margin — one
// stops a run somebody started by mistake, the other stops all future work — and the only thing
// standing between them is that this function cannot express the second. The screen that offers it
// is worded accordingly.
//
// Cancelling passes the product's gate rather than bending it. It is a human's one-off instruction,
// so it does not have to keep working while krow is down: `kubectl delete job` is the same act, and
// anybody can perform it. Nothing is queued, nothing is remembered, no attempt is counted. It is an
// imperative write exactly like Launch, and it needs no RBAC verb krow did not already hold.
//
// **It deletes only a Job of d.** The job name arrives from a query string, and the caller's scope
// check covers the template in the path, not the name beside it. So the Job is read first, and one
// whose krow.dev/definition-id is not d's — another template's, another organisation's, or nothing
// krow emitted — answers port.ErrNotFound, as any out-of-scope read does (audit SEC-38). The delete
// then carries the UID it checked, so a Job deleted and recreated under the same name in between is
// not the one removed.
func (c *Cluster) Cancel(ctx context.Context, d model.Definition, jobName string) (port.Cancelled, error) {
	namespace := d.Namespace
	out := port.Cancelled{JobName: jobName, Namespace: namespace}

	job, err := c.Client.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		// Finished and collected between the page rendering and the click, or cancelled by
		// somebody else: the caller asked for it not to run, and it does not.
		out.AlreadyGone = true
		return out, nil
	case err != nil:
		return out, c.wrap(err, "get Job", jobName, namespace)
	case d.UID == "" || job.Labels[emit.LabelDefinitionID] != d.UID:
		return out, fmt.Errorf("job %s/%s is not a run of %s: %w", namespace, jobName, d.Name, port.ErrNotFound)
	}

	// History first, because the delete destroys the evidence. Best effort and never fatal: a
	// cancel that refuses to cancel because it could not write a row is a cancel that does not
	// work, and the operator asked for the job to stop rather than for it to be archived.
	if c.Capture != nil {
		captured, err := c.Capture(ctx, namespace, jobName)
		out.Captured = captured
		if err != nil {
			// Carried, not returned. The caller renders it beside the confirmation so the person
			// who pressed the button knows the run stopped *and* that its output may be missing —
			// which is exactly the pair of facts that a single error message would collapse.
			out.CaptureError = err.Error()
		}
	}

	// PropagationPolicy is the whole correctness of this function.
	//
	// The default for a Job is orphan-ish depending on the client: the object disappears and its
	// pods keep running, so the button reports success and the job carries on doing whatever it was
	// doing wrong. Background hands the pods to the garbage collector, which is what makes "cancel"
	// mean the work stops.
	policy := metav1.DeletePropagationBackground
	uid := job.UID
	err = c.Client.BatchV1().Jobs(namespace).Delete(ctx, jobName, metav1.DeleteOptions{
		PropagationPolicy: &policy,
		Preconditions:     &metav1.Preconditions{UID: &uid},
	})
	switch {
	case err == nil:
		out.Deleted = true
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		// Conflict: the UID precondition failed, so the Job checked above is gone and another
		// took its name. That one is not touched, and the run asked about no longer exists.
		//
		// Already gone — it finished by itself between the page rendering and the click, or somebody
		// else cancelled it. Not an error: the caller asked for the job not to be running, and it is
		// not running. Reported so the screen can say which of the two happened.
		out.AlreadyGone = true
	default:
		return out, c.wrap(err, "delete Job", jobName, namespace)
	}
	return out, nil
}

// CaptureFunc archives a running job's pods before they are deleted.
//
// A function rather than an interface because there is one implementation and one call site, and
// because the dependency runs the wrong way for a type: the archiving watcher owns the archive and
// the log source, and this package owns the only path that writes to a cluster. Wiring them with a
// value in the composition root keeps apply from importing watch, which would put the archive
// behind the write path and make each of them harder to test alone.
//
// Nil is supported and is what a test or a demo gets: the delete still happens, nothing is
// captured, and port.Cancelled says so rather than implying an archive that was never attempted.
type CaptureFunc func(ctx context.Context, namespace, jobName string) (int, error)
