package apply

import (
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The cache claim must belong to the template's organisation (audit SEC-43). See cacheclaim.go.

const (
	claimOwner = "01KORGPLATFORM00000000000A"
	claimOther = "01KORGDATA0000000000000000"
)

// claimDefinition is a scheduled definition owned by claimOwner that names the cache claim "pip-cache".
func claimDefinition() model.Definition {
	d := definition(true)
	d.Organisation = claimOwner
	d.Spec.Dependencies.CacheClaim = "pip-cache"
	return d
}

// claimApplier is the ordinary test applier with a metadata client holding the given PVCs.
func claimApplier(t *testing.T, client *fake.Clientset, pvcs ...*metav1.PartialObjectMetadata) (*Cluster, *metadatafake.FakeMetadataClient) {
	t.Helper()
	objects := make([]runtime.Object, 0, len(pvcs))
	for _, p := range pvcs {
		objects = append(objects, p)
	}
	// The fake tracker types objects through the scheme, and NewTestScheme is empty: the PVC kind has to be
	// mapped onto PartialObjectMetadata, which is all the metadata client ever returns.
	scheme := metadatafake.NewTestScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"},
		&metav1.PartialObjectMetadata{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaimList"},
		&metav1.PartialObjectMetadataList{})
	meta := metadatafake.NewSimpleMetadataClient(scheme, objects...)
	a := applier(t, client)
	a.Metadata = meta
	return a, meta
}

func pvc(name string, labels map[string]string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "krow-jobs", Labels: labels},
	}
}

// workloadWrites counts the creates and patches the typed client saw: a refused claim must reach none.
func workloadWrites(client *fake.Clientset) int {
	n := 0
	for _, a := range client.Actions() {
		if v := a.GetVerb(); v == "create" || v == "patch" || v == "update" || v == "delete" {
			n++
		}
	}
	return n
}

// TestAClaimOfTheTemplatesOrganisationIsMounted is the case that has to keep working.
func TestAClaimOfTheTemplatesOrganisationIsMounted(t *testing.T) {
	client := fake.NewClientset()
	a, _ := claimApplier(t, client, pvc("pip-cache", map[string]string{model.LabelOrganisation: claimOwner}))
	if _, err := a.Apply(t.Context(), claimDefinition()); err != nil {
		t.Fatalf("apply with the organisation's own claim: %v", err)
	}
	// Whether the claim is then mounted is the emitter's business (emit's cache tests; this test runtime
	// declares no cacheDir). What is asserted here is that the check let the apply through.
	if _, err := client.BatchV1().CronJobs("krow-jobs").Get(t.Context(), "krow-nightly-report", metav1.GetOptions{}); err != nil {
		t.Fatalf("the CronJob was not applied: %v", err)
	}
	if _, err := a.Launch(t.Context(), claimDefinition(), port.LaunchRequest{}); err != nil {
		t.Errorf("launch with the organisation's own claim: %v", err)
	}
}

// TestAClaimOfAnotherOrganisationIsRefusedAndNothingIsWritten is the hole SEC-43 names: one team mounting
// another's cache read-write. The error must not repeat the other organisation's id.
func TestAClaimOfAnotherOrganisationIsRefusedAndNothingIsWritten(t *testing.T) {
	client := fake.NewClientset()
	a, _ := claimApplier(t, client, pvc("pip-cache", map[string]string{model.LabelOrganisation: claimOther}))

	_, err := a.Apply(t.Context(), claimDefinition())
	if err == nil {
		t.Fatal("a claim labelled for another organisation was applied")
	}
	for _, want := range []string{`"pip-cache"`, model.LabelOrganisation, claimOwner} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), claimOther) {
		t.Errorf("the refusal names the other organisation's id: %v", err)
	}
	if n := workloadWrites(client); n != 0 {
		t.Errorf("a refused apply made %d writes; it must make none", n)
	}

	if _, err := a.Launch(t.Context(), claimDefinition(), port.LaunchRequest{}); err == nil {
		t.Error("a launch mounted another organisation's claim")
	}
	if n := workloadWrites(client); n != 0 {
		t.Errorf("a refused launch made %d writes; it must make none", n)
	}
}

// TestAnUnlabelledClaimIsRefusedWithTheCommandThatLabelsIt: every claim in the namespace before this
// change is unlabelled, so this is the message an upgrading operator reads first. It has to be the fix.
func TestAnUnlabelledClaimIsRefusedWithTheCommandThatLabelsIt(t *testing.T) {
	a, _ := claimApplier(t, fake.NewClientset(), pvc("pip-cache", map[string]string{"app": "cache"}))
	_, err := a.Apply(t.Context(), claimDefinition())
	if err == nil {
		t.Fatal("an unlabelled claim was applied")
	}
	want := "kubectl label pvc pip-cache -n krow-jobs " + model.LabelOrganisation + "=" + claimOwner
	if !strings.Contains(err.Error(), want) {
		t.Errorf("the refusal does not give the command %q: %v", want, err)
	}
}

// TestAMissingClaimIsRefused: a claim that does not exist leaves the pod Pending until its deadline,
// which reads as a timeout. Refused at apply, by name.
func TestAMissingClaimIsRefused(t *testing.T) {
	client := fake.NewClientset()
	a, _ := claimApplier(t, client)
	_, err := a.Apply(t.Context(), claimDefinition())
	if err == nil || !strings.Contains(err.Error(), "does not exist") || !strings.Contains(err.Error(), `"pip-cache"`) {
		t.Fatalf("a missing claim: %v, want a refusal naming it as missing", err)
	}
	if n := workloadWrites(client); n != 0 {
		t.Errorf("a refused apply made %d writes", n)
	}
}

// TestAClaimThatCannotBeReadIsRefusedAndNamesTheVerb: "could not check" answered as "allowed" would be
// the hole again, with RBAC as the way in. The refusal names the verb and the resource to grant.
func TestAClaimThatCannotBeReadIsRefusedAndNamesTheVerb(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want []string
	}{
		"forbidden": {
			err: apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, "pip-cache",
				errors.New("RBAC")),
			want: []string{"`get` on persistentvolumeclaims", "krow-jobs"},
		},
		"apiserver error": {
			err:  apierrors.NewInternalError(errors.New("etcd is down")),
			want: []string{"could not get persistentvolumeclaim krow-jobs/pip-cache"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewClientset()
			a, meta := claimApplier(t, client, pvc("pip-cache", map[string]string{model.LabelOrganisation: claimOwner}))
			meta.PrependReactor("get", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, tc.err
			})
			_, err := a.Apply(t.Context(), claimDefinition())
			if err == nil {
				t.Fatal("a claim whose owner could not be read was applied")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the refusal does not say %q: %v", w, err)
				}
			}
			if n := workloadWrites(client); n != 0 {
				t.Errorf("a refused apply made %d writes", n)
			}
		})
	}
}

// TestAnUnownedTemplateOrAnInstanceWithNoMetadataClientCannotMountAClaim: neither can show the claim is
// the template's own, so neither may mount one.
func TestAnUnownedTemplateOrAnInstanceWithNoMetadataClientCannotMountAClaim(t *testing.T) {
	a, _ := claimApplier(t, fake.NewClientset(), pvc("pip-cache", map[string]string{model.LabelOrganisation: ""}))
	unowned := claimDefinition()
	unowned.Organisation = ""
	if _, err := a.Apply(t.Context(), unowned); err == nil || !strings.Contains(err.Error(), "belongs to no organisation") {
		t.Errorf("an unowned template with a claim: %v, want a refusal", err)
	}

	bare := applier(t, fake.NewClientset())
	if _, err := bare.Apply(t.Context(), claimDefinition()); err == nil {
		t.Error("an applier with no metadata client mounted a claim it could not check")
	}
	// And no claim, no read: a definition without a cache must not need the metadata client at all.
	if _, err := bare.Apply(t.Context(), definition(true)); err != nil {
		t.Errorf("a definition with no claim needs no check: %v", err)
	}
}

// TestARefusedClaimLeavesTheCronJobAlreadyThere is the gate: a CronJob in the cluster keeps running
// whatever krow decides afterwards. A re-apply refused for its claim must not touch it.
func TestARefusedClaimLeavesTheCronJobAlreadyThere(t *testing.T) {
	client := fake.NewClientset()
	a, meta := claimApplier(t, client, pvc("pip-cache", map[string]string{model.LabelOrganisation: claimOwner}))
	if _, err := a.Apply(t.Context(), claimDefinition()); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	before, err := client.BatchV1().CronJobs("krow-jobs").Get(t.Context(), "krow-nightly-report", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Somebody relabels the claim for another team.
	if err := meta.Tracker().Update(pvcResource,
		pvc("pip-cache", map[string]string{model.LabelOrganisation: claimOther}), "krow-jobs"); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	if _, err := a.Apply(t.Context(), claimDefinition()); err == nil {
		t.Fatal("the re-apply was not refused")
	}
	if n := workloadWrites(client); n != 0 {
		t.Errorf("the refused re-apply made %d writes", n)
	}
	after, err := client.BatchV1().CronJobs("krow-jobs").Get(t.Context(), "krow-nightly-report", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the CronJob already in the cluster is gone: %v", err)
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Error("the CronJob already in the cluster was rewritten by a refused apply")
	}
}
