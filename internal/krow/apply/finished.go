package apply

import (
	"context"
	"errors"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

var _ port.FinishedRuns = (*Cluster)(nil)

// Finished implements port.FinishedRuns.
func (c *Cluster) Finished(ctx context.Context, d model.Definition, jobName string) (bool, error) {
	job, err := c.runOf(ctx, d, jobName)
	if errors.Is(err, port.ErrNotFound) {
		return false, nil
	}
	return err == nil && jobEnded(job), err
}

// RemoveFinished implements port.FinishedRuns.
//
// Cancel deletes whether or not the output was saved, because it was asked to stop something. Nothing
// is running here, so there is no reason to lose anything: a pod the archive has no output for stops
// the delete, and Kubernetes removes the Job at its ttlSecondsAfterFinished as it would have.
func (c *Cluster) RemoveFinished(ctx context.Context, d model.Definition, jobName string, archived map[string]bool) error {
	job, err := c.runOf(ctx, d, jobName)
	if err != nil {
		return err
	}
	if !jobEnded(job) {
		return fmt.Errorf("job %s/%s: %w", job.Namespace, jobName, port.ErrNotFinished)
	}
	pods, err := c.Client.CoreV1().Pods(job.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + jobName})
	if err != nil {
		return c.wrap(err, "list the pods of Job", jobName, job.Namespace)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if metav1.IsControlledBy(pod, job) && !archived[string(pod.UID)] {
			return fmt.Errorf("pod %s/%s: %w", pod.Namespace, pod.Name, port.ErrNotArchived)
		}
	}

	// Background, so the pods go with the Job, and the UID of the Job checked above.
	policy, uid := metav1.DeletePropagationBackground, job.UID
	err = c.Client.BatchV1().Jobs(job.Namespace).Delete(ctx, jobName, metav1.DeleteOptions{
		PropagationPolicy: &policy,
		Preconditions:     &metav1.Preconditions{UID: &uid},
	})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return fmt.Errorf("job %s/%s: %w", job.Namespace, jobName, port.ErrNotFound)
	}
	if err != nil {
		return c.wrap(err, "delete Job", jobName, job.Namespace)
	}
	return nil
}

// runOf reads a Job and answers ErrNotFound unless it is one of d's runs, as Cancel does.
func (c *Cluster) runOf(ctx context.Context, d model.Definition, jobName string) (*batchv1.Job, error) {
	job, err := c.Client.BatchV1().Jobs(d.Namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, c.wrap(err, "get Job", jobName, d.Namespace)
	}
	if err != nil || d.UID == "" || job.Labels[emit.LabelDefinitionID] != d.UID {
		return nil, fmt.Errorf("job %s/%s is not a run of %s: %w", d.Namespace, jobName, d.Name, port.ErrNotFound)
	}
	return job, nil
}

// jobEnded reads the two conditions the Job controller sets once every pod is done.
func jobEnded(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
