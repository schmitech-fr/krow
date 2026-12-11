package apply

import (
	"errors"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"krow/internal/krow/emit"
	"krow/internal/krow/port"
)

// Follow says whose run it is, from the Job's own label: the screens decide who may read its output by
// that, and the name in the address says nothing about it. A Job that does not exist is not found,
// rather than a run "waiting for its pod" for ever.
func TestFollowNamesTheJobsOwnerAndKnowsAMissingJob(t *testing.T) {
	client := fake.NewClientset(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "krow-nightly-report-abc12", Namespace: "krow-jobs",
		Labels: map[string]string{emit.LabelDefinitionID: "01DEF"},
	}})
	c := &Cluster{Client: client}

	got, err := c.Follow(t.Context(), "krow-jobs", "krow-nightly-report-abc12")
	if err != nil {
		t.Fatalf("follow: %v", err)
	}
	if got.DefinitionID != "01DEF" || got.Status == "" || got.Output != nil {
		t.Errorf("a Job with no pod yet = %+v, want its owner and a status", got)
	}
	if _, err := c.Follow(t.Context(), "krow-jobs", "nobody"); !errors.Is(err, port.ErrNotFound) {
		t.Errorf("a missing Job = %v, want port.ErrNotFound", err)
	}
}
