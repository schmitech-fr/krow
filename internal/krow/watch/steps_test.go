package watch

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/archive"
)

func stepPod(phase corev1.PodPhase, inits []corev1.ContainerStatus, main *corev1.ContainerStatus) *corev1.Pod {
	p := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "git-clone"}, {Name: "deps"}},
			Containers:     []corev1.Container{{Name: "main"}},
		},
		Status: corev1.PodStatus{Phase: phase, InitContainerStatuses: inits},
	}
	if main != nil {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{*main}
	}
	return p
}

func terminated(name string, code int32, start, end time.Time) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ExitCode: code, StartedAt: metav1.Time{Time: start}, FinishedAt: metav1.Time{Time: end},
	}}}
}

func states(steps []archive.Step) []archive.StepState {
	out := make([]archive.StepState, len(steps))
	for i, s := range steps {
		out[i] = s.State
	}
	return out
}

// The tile a person most needs after a failed clone is the two behind it: they did not fail, they never
// ran. A failed init container has no status for the ones after it, so reading the statuses alone would
// lose them; the spec is what lists them.
func TestAFailedCloneSkipsTheStepsBehindIt(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	pod := stepPod(corev1.PodFailed, []corev1.ContainerStatus{
		terminated("git-clone", 128, t0, t0.Add(2*time.Second)),
		{Name: "deps", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}},
	}, &corev1.ContainerStatus{Name: "main", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}})

	steps := Steps(pod, true)
	want := []archive.StepState{archive.StepFailed, archive.StepSkipped, archive.StepSkipped}
	if got := states(steps); len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("states = %v, want %v", got, want)
	}
	if steps[0].ExitCode == nil || *steps[0].ExitCode != 128 || steps[0].FinishedAt == nil {
		t.Errorf("the clone lost its exit code or its end: %+v", steps[0])
	}
	if !steps[0].IsInit || steps[2].IsInit {
		t.Error("init and main containers were not told apart")
	}

	// Still going, from the live view's side: the failed clone stops the run even before the pod
	// object turns Failed, so nothing behind it is "waiting".
	live := Steps(pod, false)
	if live[1].State != archive.StepSkipped {
		t.Errorf("after a failed init container the next one is %q, want skipped", live[1].State)
	}
}

// A run in progress: one step done, one running, one not started — the live tiles' three states.
func TestARunInProgressHasDoneRunningAndWaitingSteps(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	pod := stepPod(corev1.PodPending, []corev1.ContainerStatus{
		terminated("git-clone", 0, t0, t0.Add(2*time.Second)),
		{Name: "deps", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Time{Time: t0.Add(3 * time.Second)}}}},
	}, nil)

	got := states(Steps(pod, false))
	if got[0] != archive.StepSucceeded || got[1] != archive.StepRunning || got[2] != archive.StepWaiting {
		t.Fatalf("states = %v, want succeeded, running, waiting", got)
	}
}

// A container the kubelet cannot create is a failure, not progress: the same closed set the archive
// uses to record a blocked pod.
func TestABlockedContainerIsAFailedStep(t *testing.T) {
	pod := stepPod(corev1.PodPending, nil, &corev1.ContainerStatus{Name: "main", State: corev1.ContainerState{
		Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError"}}})
	pod.Spec.InitContainers = nil

	steps := Steps(pod, true)
	if steps[0].State != archive.StepFailed || steps[0].Reason != "CreateContainerConfigError" || steps[0].ExitCode != nil {
		t.Fatalf("step = %+v, want failed with the kubelet's reason and no exit code", steps[0])
	}
}

// The archived row carries the steps: the mapping is where they are read, once, from the terminal pod.
func TestTheArchivedRowCarriesTheSteps(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	pod := stepPod(corev1.PodSucceeded, []corev1.ContainerStatus{
		terminated("git-clone", 0, t0, t0.Add(time.Second)),
		terminated("deps", 0, t0.Add(time.Second), t0.Add(5*time.Second)),
	}, func() *corev1.ContainerStatus {
		s := terminated("main", 0, t0.Add(5*time.Second), t0.Add(9*time.Second))
		return &s
	}())
	pod.UID = "uid-1"
	pod.Labels = map[string]string{"app.kubernetes.io/managed-by": "krow"}

	e, ok := execution(pod, t0.Add(time.Minute), false, source{})
	if !ok {
		t.Fatal("a terminal pod produced no row")
	}
	if got := states(e.Steps); len(got) != 3 || got[2] != archive.StepSucceeded {
		t.Fatalf("row steps = %v, want three succeeded", got)
	}
	if d := e.Steps[1].FinishedAt.Sub(*e.Steps[1].StartedAt); d != 4*time.Second {
		t.Errorf("deps took %v, want 4s", d)
	}
}
