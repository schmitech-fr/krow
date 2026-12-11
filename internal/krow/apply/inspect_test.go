package apply

import (
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"krow/internal/krow/emit"
)

// Tests for the read-back half of apply: what CronJobState reports about an object.
//
// The subtle case is the managedFields filter. Every CronJob a controller runs has
// kube-controller-manager in its managedFields for the status subresource, and a filter that
// reported it would flag every healthy CronJob in every cluster — a false alarm on 100% of objects
// is a detector nobody reads. The manager that matters is the one writing *spec* fields under a
// name that is not krow's.
func TestCronJobStateReportsWhatTheClusterHolds(t *testing.T) {
	client := fake.NewClientset(&batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name: "krow-nightly", Namespace: "krow-jobs",
			Annotations: map[string]string{emit.AnnotationSpecHash: "sha256:abc"},
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "krow", Operation: metav1.ManagedFieldsOperationApply},
				{Manager: "kube-controller-manager", Operation: metav1.ManagedFieldsOperationUpdate, Subresource: "status"},
				{Manager: "kubectl-edit", Operation: metav1.ManagedFieldsOperationUpdate},
				{Manager: "kubectl-edit", Operation: metav1.ManagedFieldsOperationUpdate}, // duplicates collapse
			},
		},
	})
	c := &Cluster{Client: client, FieldManager: "krow"}

	state, err := c.CronJobState(t.Context(), "krow-jobs", "krow-nightly")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !state.Exists {
		t.Fatal("the CronJob exists and was reported missing")
	}
	if state.SpecHash != "sha256:abc" {
		t.Errorf("SpecHash = %q", state.SpecHash)
	}
	if len(state.ForeignManagers) != 1 || state.ForeignManagers[0] != "kubectl-edit" {
		t.Errorf("ForeignManagers = %v, want exactly kubectl-edit: krow is not foreign, and the "+
			"controller writing status is the system working", state.ForeignManagers)
	}
}

// TestAMissingCronJobIsAStateNotAnError: for a scheduled definition, absence is the single most
// important thing this reader can say, and an error would route it to "could not check" — the one
// place it must not go, because unchecked is deliberately never rendered as a finding.
func TestAMissingCronJobIsAStateNotAnError(t *testing.T) {
	c := &Cluster{Client: fake.NewClientset(), FieldManager: "krow"}
	state, err := c.CronJobState(t.Context(), "krow-jobs", "krow-gone")
	if err != nil {
		t.Fatalf("a missing object must not be an error: %v", err)
	}
	if state.Exists {
		t.Error("a missing CronJob was reported as existing")
	}
}

// Audit SEC-19: the inspector reads the NetworkPolicy that shares the CronJob's name, and a missing one
// is a state, not an error — the screen decides whether it matters.
func TestCronJobStateReportsTheNetworkPolicy(t *testing.T) {
	cj := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "krow-nightly", Namespace: "krow-jobs"}}
	c := &Cluster{Client: fake.NewClientset(cj), FieldManager: "krow"}
	state, err := c.CronJobState(t.Context(), "krow-jobs", "krow-nightly")
	if err != nil || state.NetworkPolicy || state.NetworkPolicyErr != "" {
		t.Fatalf("no policy: state=%+v err=%v", state, err)
	}

	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "krow-nightly", Namespace: "krow-jobs"}}
	c = &Cluster{Client: fake.NewClientset(cj, np), FieldManager: "krow"}
	state, err = c.CronJobState(t.Context(), "krow-jobs", "krow-nightly")
	if err != nil || !state.NetworkPolicy {
		t.Fatalf("policy present: state=%+v err=%v", state, err)
	}
}
