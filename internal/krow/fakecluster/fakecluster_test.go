package fakecluster

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestADeleteWithASelectorActuallyDeletes.
//
// The fake clientset does not implement delete-collection: `testing.ObjectReaction` covers get,
// list, create, update, patch and delete, and returns nil for a collection delete without touching
// the tracker. So the call succeeded and removed nothing — and DeleteCollection is the *only* way
// krow deletes a Secret, because it addresses the object by label so that it can never remove one
// it did not create.
//
// Two silent lies followed in demo mode, both on loud paths. Forgetting a credential reported
// success and left the Secret. And rotating one is Delete-then-Create, so the Create hit
// AlreadyExists over an object the Delete claimed to have removed — reported as "this credential
// now has no material behind it", which is the most alarming sentence the product has, over
// material that had never moved.
//
// Asserted over ConfigMaps rather than Secrets on purpose: the reactor is generic, and a typed
// Secret in this file would fail secretwrite.TestSecretTypesAppearOnlyInThisPackage — which is the
// test that makes "krow never reads a secret value" checkable rather than asserted.
func TestADeleteWithASelectorActuallyDeletes(t *testing.T) {
	const ns = "krow-jobs"
	clients, err := New(ns)
	if err != nil {
		t.Fatalf("new fake cluster: %v", err)
	}
	maps := clients.Typed.CoreV1().ConfigMaps(ns)

	// Two objects krow made, and one it did not. The third is the point of using a selector at
	// all: krow must not be able to delete an object it did not create.
	for name, labelSet := range map[string]map[string]string{
		"krow-one":   {"app.kubernetes.io/managed-by": "krow"},
		"krow-two":   {"app.kubernetes.io/managed-by": "krow"},
		"not-ours":   {"app.kubernetes.io/managed-by": "somebody-else"},
		"unlabelled": nil,
	} {
		if _, err := maps.Create(context.Background(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labelSet},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}

	// The exact call shape secretwrite.Writer.Delete makes: krow's label, plus the one name.
	del := func(name string) error {
		return maps.DeleteCollection(context.Background(), metav1.DeleteOptions{}, metav1.ListOptions{
			LabelSelector: "app.kubernetes.io/managed-by=krow",
			FieldSelector: "metadata.name=" + name,
		})
	}
	gone := func(name string) bool {
		_, err := maps.Get(context.Background(), name, metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	}

	if err := del("krow-one"); err != nil {
		t.Fatalf("delete krow-one: %v", err)
	}
	if !gone("krow-one") {
		t.Error("the object addressed by the selector is still there; a delete that removes " +
			"nothing and reports success is what made the demo lie about forgetting a credential")
	}
	// The name selector has to narrow as well as the label one, or one delete would take every
	// object krow ever made in the namespace.
	if gone("krow-two") {
		t.Error("a second krow-labelled object went with it; the metadata.name selector is " +
			"not being applied")
	}

	// And an object krow did not create is untouched even when named directly. This is the
	// property the whole label-scoped delete exists for.
	if err := del("not-ours"); err != nil {
		t.Fatalf("delete not-ours: %v", err)
	}
	if gone("not-ours") {
		t.Error("an object without krow's managed-by label was deleted; the label selector is " +
			"what stops krow removing something it did not make")
	}
	if err := del("unlabelled"); err != nil {
		t.Fatalf("delete unlabelled: %v", err)
	}
	if gone("unlabelled") {
		t.Error("an unlabelled object was deleted")
	}
}
