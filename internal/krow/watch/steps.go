package watch

import (
	"time"

	corev1 "k8s.io/api/core/v1"

	"krow/internal/archive"
)

// Steps reads what each container of a pod did, in the order the pod runs them: init containers as
// the spec lists them, then the main containers. It is what the pipeline view draws.
//
// The spec gives the list and the order, the status gives the outcome. Walking the statuses alone
// would lose exactly the steps worth showing: a container that never started has no status before
// the kubelet reaches it, and "the dependencies never ran because the clone failed" is the tile a
// person needs to see.
//
// over says whether the pod has stopped making progress — terminal, or archived blocked or
// cancelled. A container that never started is then skipped rather than waiting: "not yet" and
// "never" are different answers, and only the caller knows which one the pod is in.
//
// Pure, and shared by the two readers of a pod: the archiving watcher, which stores the result once,
// and the live view, which computes it on every poll and stores nothing. Neither sequences anything:
// Kubernetes runs init containers one after another, and this only reports the order it used.
func Steps(pod *corev1.Pod, over bool) []archive.Step {
	if pod == nil {
		return nil
	}
	out := make([]archive.Step, 0, len(pod.Spec.InitContainers)+len(pod.Spec.Containers))
	stopped := false
	add := func(name string, isInit bool, statuses []corev1.ContainerStatus) {
		st := step(name, isInit, statusOf(statuses, name), over || stopped)
		if st.State == archive.StepFailed {
			// Kubernetes starts nothing after a failed init container under restartPolicy: Never, so
			// everything after it is skipped even while the pod object has not turned terminal yet.
			stopped = true
		}
		out = append(out, st)
	}
	for _, c := range pod.Spec.InitContainers {
		add(c.Name, true, pod.Status.InitContainerStatuses)
	}
	for _, c := range pod.Spec.Containers {
		add(c.Name, false, pod.Status.ContainerStatuses)
	}
	return out
}

func statusOf(statuses []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
	for i := range statuses {
		if statuses[i].Name == name {
			return &statuses[i]
		}
	}
	return nil
}

func step(name string, isInit bool, cs *corev1.ContainerStatus, over bool) archive.Step {
	st := archive.Step{Container: name, IsInit: isInit, State: archive.StepWaiting}
	if cs == nil {
		if over {
			st.State = archive.StepSkipped
		}
		return st
	}
	switch s := cs.State; {
	case s.Terminated != nil:
		code := s.Terminated.ExitCode
		st.ExitCode = &code
		st.Reason = s.Terminated.Reason
		st.State = archive.StepSucceeded
		if code != 0 {
			st.State = archive.StepFailed
		}
		st.StartedAt = timeOrNil(s.Terminated.StartedAt.Time)
		st.FinishedAt = timeOrNil(s.Terminated.FinishedAt.Time)
	case s.Running != nil:
		st.State = archive.StepRunning
		st.StartedAt = timeOrNil(s.Running.StartedAt.Time)
	case s.Waiting != nil:
		st.Reason = s.Waiting.Reason
		// The same closed set the archive uses to record a blocked pod: the kubelet tried and cannot.
		// Anything else — ContainerCreating, PodInitializing — is progress.
		switch {
		case blockingReason(s.Waiting.Reason):
			st.State = archive.StepFailed
		case over:
			st.State = archive.StepSkipped
		}
	default:
		if over {
			st.State = archive.StepSkipped
		}
	}
	return st
}

// timeOrNil keeps a zero kubelet timestamp as "unknown" rather than as year one.
func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}
