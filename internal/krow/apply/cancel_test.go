package apply

import (
	"context"
	"errors"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// What cancelling must do, and the two ways it silently would not.

// cancelDef is the template in the cancel route's path.
var cancelDef = model.Definition{ObjectMeta: model.ObjectMeta{Name: "nightly", Namespace: "krow-jobs", UID: "def-nightly"}}

func withJob(t *testing.T, name string) (*Cluster, *fake.Clientset) {
	t.Helper()
	return withJobOf(t, name, cancelDef.UID)
}

func withJobOf(t *testing.T, name, definitionID string) (*Cluster, *fake.Clientset) {
	t.Helper()
	client := fake.NewSimpleClientset(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "krow-jobs", UID: "job-uid-1",
			Labels: map[string]string{emit.LabelDefinitionID: definitionID}},
	})
	return &Cluster{Client: client}, client
}

// The correctness of the whole feature is one field.
//
// Deleting a Job without a propagation policy leaves its pods running: the object disappears, the
// work carries on, and the button reports success. An orphaning cancel is worse than no cancel —
// somebody watches the run vanish from the screen and assumes the job stopped.
func TestCancelDeletesThePodsAndNotJustTheJob(t *testing.T) {
	c, client := withJob(t, "run-x")

	var policy *metav1.DeletionPropagation
	client.PrependReactor("delete", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if d, ok := a.(k8stesting.DeleteActionImpl); ok {
			policy = d.DeleteOptions.PropagationPolicy
		}
		return false, nil, nil
	})

	out, err := c.Cancel(context.Background(), cancelDef, "run-x")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !out.Deleted {
		t.Error("the job was not reported as deleted")
	}
	if policy == nil {
		t.Fatal("the delete carried no propagation policy, so the pods are orphaned and the run " +
			"keeps going after a cancel that reported success")
	}
	if *policy != metav1.DeletePropagationBackground {
		t.Errorf("propagation policy = %q, want Background", *policy)
	}
}

// A run that finished by itself between the page rendering and the click. The caller asked for it
// not to be running, and it is not running — reporting that as a failure would send somebody
// looking for a problem that does not exist.
func TestCancellingAFinishedRunIsNotAnError(t *testing.T) {
	c := &Cluster{Client: fake.NewSimpleClientset()}
	out, err := c.Cancel(context.Background(), cancelDef, "already-done")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if out.Deleted {
		t.Error("nothing was there to delete, but the result claims it deleted something")
	}
	if !out.AlreadyGone {
		t.Error("the result does not distinguish 'already finished' from 'stopped by this call'")
	}
}

// Capture runs first, because the delete destroys the evidence.
func TestTheOutputIsCapturedBeforeTheJobIsDeleted(t *testing.T) {
	c, client := withJob(t, "run-x")
	var order []string
	client.PrependReactor("delete", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		order = append(order, "delete")
		return false, nil, nil
	})
	c.Capture = func(context.Context, string, string) (int, error) {
		order = append(order, "capture")
		return 2, nil
	}

	out, err := c.Cancel(context.Background(), cancelDef, "run-x")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if len(order) != 2 || order[0] != "capture" {
		t.Errorf("order = %v, want capture before delete — afterwards the pods are gone and there "+
			"is nothing left to read", order)
	}
	if out.Captured != 2 {
		t.Errorf("Captured = %d, want 2", out.Captured)
	}
}

// A cancel that refuses to cancel because it could not write history is a cancel that does not
// work. The archive failure is carried so the screen can say the run stopped *and* that its output
// may be missing — two facts a single error would collapse into one wrong one.
func TestAFailedCaptureStillStopsTheRun(t *testing.T) {
	c, _ := withJob(t, "run-x")
	c.Capture = func(context.Context, string, string) (int, error) {
		return 0, errors.New("the shard is full")
	}

	out, err := c.Cancel(context.Background(), cancelDef, "run-x")
	if err != nil {
		t.Fatalf("cancel returned an error for a failed capture: %v", err)
	}
	if !out.Deleted {
		t.Fatal("the run was left running because its output could not be archived")
	}
	if out.CaptureError == "" {
		t.Error("the capture failure was swallowed; the screen would imply the logs are there")
	}
}

// Nil is the ordinary state for a test and a demo: the delete happens and the result says nothing
// was captured, rather than implying an archive that was never attempted.
func TestNoCaptureHookIsSupported(t *testing.T) {
	c, _ := withJob(t, "run-x")
	out, err := c.Cancel(context.Background(), cancelDef, "run-x")
	if err != nil || !out.Deleted {
		t.Fatalf("cancel with no capture hook: deleted=%v err=%v", out.Deleted, err)
	}
	if out.Captured != 0 || out.CaptureError != "" {
		t.Errorf("a missing hook was reported as a capture outcome: %+v", out)
	}
}

// The job name comes from a query string, beside a template the caller may see. A Job of another
// template — another organisation's, or one krow never emitted — must be neither captured nor
// deleted, and must read as not found (audit SEC-38).
func TestCancelDeletesOnlyARunOfTheTemplateNamed(t *testing.T) {
	for _, owner := range []string{"def-other-org", ""} {
		c, client := withJobOf(t, "run-x", owner)
		captured := false
		c.Capture = func(context.Context, string, string) (int, error) { captured = true; return 1, nil }

		out, err := c.Cancel(context.Background(), cancelDef, "run-x")
		if !errors.Is(err, port.ErrNotFound) {
			t.Fatalf("owner %q: err = %v, want ErrNotFound", owner, err)
		}
		if out.Deleted || captured {
			t.Errorf("owner %q: another template's run was touched: deleted=%v captured=%v", owner, out.Deleted, captured)
		}
		if _, err := client.BatchV1().Jobs("krow-jobs").Get(context.Background(), "run-x", metav1.GetOptions{}); err != nil {
			t.Errorf("owner %q: the Job is gone: %v", owner, err)
		}
	}
}

// The delete names the UID that was checked, so a Job recreated under the same name between the
// read and the delete is not the one removed.
func TestCancelDeletesTheJobItChecked(t *testing.T) {
	c, client := withJob(t, "run-x")
	var pre *metav1.Preconditions
	client.PrependReactor("delete", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if d, ok := a.(k8stesting.DeleteActionImpl); ok {
			pre = d.DeleteOptions.Preconditions
		}
		return false, nil, nil
	})
	if _, err := c.Cancel(context.Background(), cancelDef, "run-x"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if pre == nil || pre.UID == nil || *pre.UID != "job-uid-1" {
		t.Errorf("the delete carried no UID precondition: %+v", pre)
	}
}
