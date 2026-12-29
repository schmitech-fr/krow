package apply

import (
	"errors"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"krow/internal/krow/emit"
	"krow/internal/krow/port"
)

// failedRun is a Job with two attempts still in the cluster, and a pod that only borrows its label.
func failedRun(definitionID string, condition batchv1.JobConditionType) *fake.Clientset {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "run-x", Namespace: "krow-jobs", UID: "job-uid-1",
		Labels: map[string]string{emit.LabelDefinitionID: definitionID}}}
	if condition != "" {
		job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue}}
	}
	pod := func(name string, owned bool) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "krow-jobs",
			Labels: map[string]string{"job-name": "run-x"}}}
		if owned {
			p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
		}
		return p
	}
	first, second, other := pod("run-x-a", true), pod("run-x-b", true), pod("stranger", false)
	first.UID, second.UID, other.UID = "uid-a", "uid-b", "uid-stranger"
	return fake.NewSimpleClientset(job, first, second, other)
}

func TestAFinishedJobIsRemovedOnlyWhenItsOutputIsArchived(t *testing.T) {
	both := map[string]bool{"uid-a": true, "uid-b": true}
	for name, tc := range map[string]struct {
		owner     string
		condition batchv1.JobConditionType
		archived  map[string]bool
		want      error
	}{
		"failed, archived":        {cancelDef.UID, batchv1.JobFailed, both, nil},
		"succeeded, archived":     {cancelDef.UID, batchv1.JobComplete, both, nil},
		"one attempt unarchived":  {cancelDef.UID, batchv1.JobFailed, map[string]bool{"uid-b": true}, port.ErrNotArchived},
		"still running":           {cancelDef.UID, "", both, port.ErrNotFinished},
		"suspended":               {cancelDef.UID, batchv1.JobSuspended, both, port.ErrNotFinished},
		"another template's run":  {"def-other", batchv1.JobFailed, both, port.ErrNotFound},
		"a Job krow did not emit": {"", batchv1.JobFailed, both, port.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			client := failedRun(tc.owner, tc.condition)
			var deletes []k8stesting.DeleteActionImpl
			client.PrependReactor("delete", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
				deletes = append(deletes, a.(k8stesting.DeleteActionImpl))
				return false, nil, nil
			})
			err := (&Cluster{Client: client}).RemoveFinished(t.Context(), cancelDef, "run-x", tc.archived)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				if len(deletes) != 0 {
					t.Errorf("refused, and still deleted %d objects", len(deletes))
				}
				return
			}
			if len(deletes) != 1 || deletes[0].Resource.Resource != "jobs" {
				t.Fatalf("deleted %v, want the one Job", deletes)
			}
			o := deletes[0].DeleteOptions
			if o.PropagationPolicy == nil || *o.PropagationPolicy != metav1.DeletePropagationBackground {
				t.Error("without Background propagation the pods stay behind")
			}
			if o.Preconditions == nil || o.Preconditions.UID == nil || *o.Preconditions.UID != "job-uid-1" {
				t.Error("the delete does not name the Job that was checked")
			}
		})
	}
}

func TestFinishedIsFalseForARunThatIsGoneOrSomebodyElses(t *testing.T) {
	for name, tc := range map[string]struct {
		client *fake.Clientset
		want   bool
	}{
		"ended":              {failedRun(cancelDef.UID, batchv1.JobFailed), true},
		"running":            {failedRun(cancelDef.UID, ""), false},
		"gone":               {fake.NewSimpleClientset(), false},
		"another template's": {failedRun("def-other", batchv1.JobFailed), false},
	} {
		got, err := (&Cluster{Client: tc.client}).Finished(t.Context(), cancelDef, "run-x")
		if err != nil || got != tc.want {
			t.Errorf("%s: got %v, %v; want %v", name, got, err, tc.want)
		}
	}

	refused := failedRun(cancelDef.UID, batchv1.JobFailed)
	refused.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("apiserver down"))
	})
	if got, err := (&Cluster{Client: refused}).Finished(t.Context(), cancelDef, "run-x"); got || err == nil {
		t.Errorf("a failed read answered %v, %v", got, err)
	}
}
