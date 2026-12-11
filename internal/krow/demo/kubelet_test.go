package demo

import (
	"log/slog"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"krow/internal/krow/emit"
)

// The fake cluster has no Job controller, so the demo kubelet writes status.active itself: 1 while its
// simulated pod runs, 0 once it has terminated. Without it no run in progress could ever be shown.
func TestTheDemoKubeletMarksAJobActiveWhileItsPodRuns(t *testing.T) {
	client := fake.NewClientset()
	k := NewKubelet(client, "krow-jobs", slog.New(slog.DiscardHandler))
	k.ARCNamespace = ""
	k.Delay = 800 * time.Millisecond
	ctx := t.Context()
	go func() { _ = k.Run(ctx) }()

	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "krow-nightly-1", Namespace: "krow-jobs",
		Labels: map[string]string{emit.LabelManagedBy: emit.ManagedByValue, emit.LabelDefinitionID: "D", emit.LabelDefinition: "nightly"}}}
	if _, err := client.BatchV1().Jobs("krow-jobs").Create(ctx, job, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create job: %v", err)
	}
	waitFor := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			j, err := client.BatchV1().Jobs("krow-jobs").Get(ctx, job.Name, metav1.GetOptions{})
			if err == nil && j.Status.Active == want && (want == 0) == (j.Status.Succeeded == 1) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("status.active never became %d", want)
	}
	waitFor(1)
	waitFor(0)
}
