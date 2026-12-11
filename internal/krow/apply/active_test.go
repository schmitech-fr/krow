package apply

import (
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"krow/internal/krow/emit"
)

func job(name, defID string, active int32, started time.Time, launchedBy string) *batchv1.Job {
	j := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "krow-jobs"},
		Status:     batchv1.JobStatus{Active: active, StartTime: &metav1.Time{Time: started}},
	}
	if defID != "" {
		j.Labels = map[string]string{emit.LabelDefinitionID: defID, emit.LabelDefinition: "tpl-" + defID}
	}
	if launchedBy != "" {
		j.Spec.Template = corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{emit.AnnotationLaunchedBy: launchedBy}}}
	}
	return j
}

// A run in progress is a krow-emitted Job with an active pod. A finished Job, a Job between retries
// and a Job krow did not emit (an ARC runner) are not.
func TestActiveListsOnlyKrowsJobsWithARunningPod(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	client := fake.NewClientset(
		job("krow-a-1", "A", 1, now.Add(-time.Minute), "ada"),
		job("krow-b-1", "B", 1, now, ""),
		job("krow-a-0", "A", 0, now.Add(-time.Hour), ""), // finished, or between retries
		job("runner-xyz", "", 1, now, ""),                // not krow's
	)
	runs, err := (&Cluster{Client: client}).Active(t.Context(), "krow-jobs")
	if err != nil {
		t.Fatalf("active: %v", err)
	}
	if len(runs) != 2 || runs[0].JobName != "krow-b-1" || runs[1].JobName != "krow-a-1" {
		t.Fatalf("runs = %+v; want krow-b-1 then krow-a-1, newest first", runs)
	}
	if runs[1].DefinitionID != "A" || runs[1].Definition != "tpl-A" || runs[1].LaunchedBy != "ada" || !runs[1].StartedAt.Equal(now.Add(-time.Minute)) {
		t.Errorf("run = %+v", runs[1])
	}
	if runs[0].LaunchedBy != "" {
		t.Errorf("a scheduled run names a launcher: %+v", runs[0])
	}
}

// A runner in progress is a pod with ARC's scale-set label that has not terminated and is not being
// deleted. Anything else in the namespace is not one.
func TestActiveRunnersListsOnlyLiveRunnerPods(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	pod := func(name string, phase corev1.PodPhase, labelled, deleting bool) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "arc-runners"},
			Status: corev1.PodStatus{Phase: phase, StartTime: &metav1.Time{Time: now}}}
		if labelled {
			p.Labels = map[string]string{labelScaleSetName: "cairn-ci"}
		}
		if deleting {
			p.DeletionTimestamp = &metav1.Time{Time: now}
			p.Finalizers = []string{"x"}
		}
		return p
	}
	client := fake.NewClientset(
		pod("running", corev1.PodRunning, true, false),
		pod("pending", corev1.PodPending, true, false),
		pod("done", corev1.PodSucceeded, true, false),
		pod("going", corev1.PodRunning, true, true),
		pod("listener", corev1.PodRunning, false, false),
	)
	got, err := (&Cluster{Client: client}).ActiveRunners(t.Context(), "arc-runners")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, r := range got {
		names[r.PodName] = true
		if r.ScaleSet != "cairn-ci" {
			t.Errorf("%s: scale set %q", r.PodName, r.ScaleSet)
		}
	}
	if len(names) != 2 || !names["running"] || !names["pending"] {
		t.Errorf("runners in progress = %v, want running and pending", names)
	}
}
