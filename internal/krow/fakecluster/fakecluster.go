// Package fakecluster provides an in-process Kubernetes for demo mode.
//
// It exists so the whole product can be exercised on a laptop with nothing installed:
// register a credential, register a repository, author a job against it, launch it, read
// the history. Every one of those steps writes to a cluster, and without one the interesting
// half of the product is a screen that explains why the button is disabled.
//
// It is the fake clientset from client-go, which is a real object tracker: apply, create,
// get and list behave, server-side apply records managedFields, and creating a Secret whose
// name is taken returns AlreadyExists exactly as the apiserver would. So the code paths
// under test are the production ones — apply.Cluster, secretwrite.Writer and library.Mirror
// are handed this client and cannot tell the difference — rather than a second set of
// "demo" implementations that would drift from the real ones.
//
// What it is emphatically not is a cluster. Nothing schedules, nothing pulls an image and
// nothing runs: a CronJob applied here will never fire, and a Job created here will never
// start a pod. That distinction is not a footnote — it is the difference between a demo and
// a lie — so it is stated on every screen through Server.ClusterNote, and demo mode says
// which of its facts are generated. See cmd/krow/main.go.
//
// Two things follow from being in-process, and both are deliberate:
//
//   - The state is per-process and vanishes on restart, while the SQLite store does not.
//     A restart therefore shows definitions whose emitted objects are gone, which is a real
//     state the product has to render honestly anyway (a cluster restored from backup does
//     the same), and it is re-applied by saving the definition again.
//   - There is no apiserver validation. The fake tracker accepts an object the real
//     apiserver would refuse — a CronJob name over 52 characters, say. So the demo is not
//     evidence that a manifest is valid; the emitter's golden tests and their strict decode
//     into the k8s.io/api types are, and those run without a cluster either way.
package fakecluster

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"krow/internal/kube"
)

// Source is what Clients.Source reports, and what the diagnostics page prints.
//
// Deliberately not something that could be mistaken for a real cluster in a screenshot or
// a bug report: anyone reading "in-process-fake" knows what they are looking at.
const Source = "in-process-fake"

// Host is the placeholder Config.Host, for the same reason.
const Host = "fake://in-process"

// New returns clients backed by an in-process fake, pre-populated the way the Helm chart
// would have prepared a real namespace.
//
// The two objects it seeds are the ones krow expects to find rather than create: the jobs
// namespace, and the default job ServiceAccount. Seeding them means the demo exercises the
// "apply into a prepared namespace" path instead of the "apply into an empty apiserver"
// path, which is not the one anybody runs in production.
func New(namespace string) (*kube.Clients, error) {
	if namespace == "" {
		return nil, fmt.Errorf("fakecluster: a namespace is required")
	}

	typed := fake.NewClientset(
		&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
				Labels: map[string]string{
					// The same labels deploy/rbac.yaml puts on it, so a demo that displays
					// namespace metadata displays the real thing.
					"pod-security.kubernetes.io/enforce":         "restricted",
					"pod-security.kubernetes.io/enforce-version": "latest",
				},
			},
		},
		&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "krow-job-default", Namespace: namespace},
			AutomountServiceAccountToken: func() *bool {
				b := false
				return &b
			}(),
		},
	)

	typed.PrependReactor("delete-collection", "*", deleteCollection(typed.Tracker()))

	// The metadata-only client. Its one reader in demo mode is the applier's cache-claim check,
	// which finds there the claims AddClaim puts there; it is wired so the shape of Clients is the
	// same in demo mode as in cluster, and no caller has to special-case a nil.
	//
	// Its scheme knows PVCs and nothing else; see metadataScheme.
	return &kube.Clients{
		Typed:    typed,
		Metadata: metadatafake.NewSimpleMetadataClient(metadataScheme()),
		Config:   &rest.Config{Host: Host, UserAgent: "krow (demo)"},
		Source:   Source,
	}, nil
}

// metadataScheme is the fake metadata client's scheme, with the one kind demo mode reads through it.
//
// The fake tracker types every object through its scheme and NewTestScheme is empty, so a PVC recorded
// by AddClaim would be refused as an unregistered kind. It is mapped onto PartialObjectMetadata because
// that is all a metadata client ever returns — no spec exists on this side to be read.
func metadataScheme() *runtime.Scheme {
	scheme := metadatafake.NewTestScheme()
	scheme.AddKnownTypeWithName(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim"),
		&metav1.PartialObjectMetadata{})
	scheme.AddKnownTypeWithName(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaimList"),
		&metav1.PartialObjectMetadataList{})
	return scheme
}

// deleteCollection makes DELETE-with-a-selector actually delete.
//
// **The fake clientset does not implement it at all.** `testing.ObjectReaction` handles get,
// list, create, update, patch and delete, and returns nil for a delete-collection without
// touching the tracker — so the call succeeds and removes nothing. That is not a cosmetic gap
// here, because DeleteCollection is the *only* way krow deletes a Secret: it addresses the
// object by label so that it can never remove one it did not create (see secretwrite.Writer.
// Delete, and the `deletecollection` verb in the Role). In demo mode the consequence was two
// silent lies, both on the loudest paths the product has. Forgetting a credential left its
// Secret behind while reporting success; and rotating one is Delete-then-Create, so the
// Create hit AlreadyExists over an object the Delete had claimed to remove — which surfaced
// as "this credential now has no material behind it", the most alarming sentence in the
// product, over material that was exactly where it had always been.
//
// The reactor is deliberately generic and deliberately not a re-implementation of the
// apiserver: it honours a label selector and a `metadata.name` field selector, which is what
// krow sends, and it reads the tracker through the meta accessors so no typed object appears
// here. That second part is load-bearing rather than stylistic — naming the typed Secret list in
// this file would fail secretwrite.TestSecretTypesAppearOnlyInThisPackage, and rightly: "krow
// never reads a secret value" is checkable because exactly one package could.
func deleteCollection(tracker k8stesting.ObjectTracker) k8stesting.ReactionFunc {
	return func(action k8stesting.Action) (bool, runtime.Object, error) {
		dc, ok := action.(k8stesting.DeleteCollectionActionImpl)
		if !ok {
			return false, nil, nil
		}
		gvr := dc.GetResource()
		list, err := tracker.List(gvr, action.GetResource().GroupVersion().WithKind(""), dc.GetNamespace())
		if err != nil {
			return true, nil, err
		}
		items, err := meta.ExtractList(list)
		if err != nil {
			return true, nil, err
		}
		// An unparseable selector is a bug in the caller, and returning it is how it gets found
		// rather than becoming a delete of everything.
		selector := dc.ListRestrictions.Labels
		wantName := dc.ListRestrictions.Fields
		for _, item := range items {
			obj, err := meta.Accessor(item)
			if err != nil {
				return true, nil, err
			}
			if selector != nil && !selector.Matches(labels.Set(obj.GetLabels())) {
				continue
			}
			// Field selectors are not implemented by the tracker either, so the one krow uses is
			// applied here. Only metadata.name, because that is the only one it sends — a
			// selector this does not understand deletes nothing rather than everything.
			if wantName != nil && !wantName.Empty() {
				if name, found := wantName.RequiresExactMatch("metadata.name"); !found || name != obj.GetName() {
					continue
				}
			}
			if err := tracker.Delete(gvr, obj.GetNamespace(), obj.GetName()); err != nil {
				return true, nil, err
			}
		}
		return true, nil, nil
	}
}

// AddClaim provisions a PersistentVolumeClaim, as an operator would, in both object stores.
//
// Both, because they are separate trackers (see Objects): the applier's cache-claim check reads labels
// through the metadata client, and a claim present only there would be missing to anything that lists
// PVCs through the typed one. AlreadyExists is not an error — the demo calls this on every start.
func AddClaim(ctx context.Context, c *kube.Clients, namespace, name string, labelSet map[string]string) error {
	if !IsFake(c) {
		return fmt.Errorf("fakecluster: these clients are not the in-process fake")
	}
	om := metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labelSet}
	_, err := c.Typed.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: om,
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
		},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("fakecluster: create claim %s/%s: %w", namespace, name, err)
	}
	fakeMeta, ok := c.Metadata.(*metadatafake.FakeMetadataClient)
	if !ok {
		return fmt.Errorf("fakecluster: the metadata client is not the fake one")
	}
	err = fakeMeta.Tracker().Add(&metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: om,
	})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("fakecluster: record claim %s/%s: %w", namespace, name, err)
	}
	return nil
}

// IsFake reports whether clients came from this package.
//
// Used where behaviour has to differ because nothing will ever run — the launch
// confirmation, for one, which must not promise that a watcher will archive an occurrence
// that no kubelet is going to produce. Checked on the Source string rather than on a type
// assertion, because the point is what the cluster *is*, not which Go type carries it.
func IsFake(c *kube.Clients) bool {
	return c != nil && c.Source == Source
}

// Objects lists what has been applied, for the demo's own diagnostics.
//
// It is a read of the fake tracker rather than of the product's state, which is what makes
// it worth having: it answers "did the apply actually land" without trusting the code path
// that reported success.
func Objects(ctx context.Context, c *kube.Clients, namespace string) (map[string]int, error) {
	if !IsFake(c) {
		return nil, fmt.Errorf("fakecluster: these clients are not the in-process fake")
	}
	out := map[string]int{}

	cronJobs, err := c.Typed.BatchV1().CronJobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list cronjobs: %w", err)
	}
	out["cronjobs"] = len(cronJobs.Items)

	jobs, err := c.Typed.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	out["jobs"] = len(jobs.Items)

	configMaps, err := c.Typed.CoreV1().ConfigMaps(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list configmaps: %w", err)
	}
	out["configmaps"] = len(configMaps.Items)

	policies, err := c.Typed.NetworkingV1().NetworkPolicies(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list networkpolicies: %w", err)
	}
	out["networkpolicies"] = len(policies.Items)

	// Secrets are deliberately NOT counted here, and the reason is worth stating because it
	// looks like an omission.
	//
	// A count needs a List, and the typed client's List returns whole Secrets — Data
	// included. Nothing here would read that field, but
	// secretwrite.TestSecretTypesAppearOnlyInThisPackage walks the repository and fails the
	// build when typed Secret handling appears outside internal/krow/secretwrite, and it is
	// right to: "krow never reads a secret value" is checkable precisely because the number
	// of places that *could* is one. Trading that for a number on a diagnostics page would
	// be a bad trade, and arguing the exception is how the invariant erodes.
	//
	// The metadata-only client is the correct instrument, and cannot be used here either:
	// the fake typed client and the fake metadata client are separate object trackers, so
	// it would report zero for Secrets that exist. The Credentials screen already lists the
	// credentials, which is the question anyone actually has.
	return out, nil
}
