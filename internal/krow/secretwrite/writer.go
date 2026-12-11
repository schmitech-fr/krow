// Package secretwrite is the only place in krow that can hold a secret value.
//
// It exists as its own package so that claim is checkable rather than asserted:
// `corev1.Secret` appears in this file and nowhere else in the codebase, and
// writer_test.go walks the repository and fails if that stops being true. Everywhere
// else, Secrets are reached through the metadata-only client, whose
// PartialObjectMetadata type has no Data field at all.
//
// The package has exactly one exported operation and it is a write. There is no Get,
// no read path, and no way to add one without this file's test noticing.
//
// This is gray area 1 resolved as option B. See port.SecretWriter for the exact
// wording of the guarantee it weakens and the four things that enforce the weaker
// one.
package secretwrite

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"krow/internal/krow/port"
)

// Writer creates Secrets. Enabled must be set explicitly, so the zero value refuses
// everything — the safe default is the one you get by forgetting to configure it.
type Writer struct {
	Client  kubernetes.Interface
	Enabled bool
}

var _ port.SecretWriter = (*Writer)(nil)

// New returns a Writer. enabled comes from --allow-secret-creation.
func New(client kubernetes.Interface, enabled bool) *Writer {
	return &Writer{Client: client, Enabled: enabled}
}

// Create POSTs the Secret and forgets the values.
//
// The values are in memory for the duration of this call and are never copied
// anywhere else: not to a log line, not into the returned error, not into any struct
// that outlives the call. The error paths below are written with that in mind — none
// of them formats req.Values, and an error from the API server is wrapped without
// echoing the request body.
func (w *Writer) Create(ctx context.Context, req port.SecretRequest) error {
	if !w.Enabled {
		return fmt.Errorf("create secret %s/%s: %w",
			req.Namespace, req.Name, port.ErrSecretCreationDisabled)
	}
	if w.Client == nil {
		return fmt.Errorf("create secret %s/%s: %w",
			req.Namespace, req.Name, port.ErrClusterUnavailable)
	}
	if req.Name == "" || req.Namespace == "" {
		return fmt.Errorf("create secret: name and namespace are required")
	}
	if len(req.Values) == 0 {
		return fmt.Errorf("create secret %s/%s: no values were supplied",
			req.Namespace, req.Name)
	}

	secretType := corev1.SecretType(req.Type)
	if secretType == "" {
		secretType = corev1.SecretTypeOpaque
	}

	// The one construction of a corev1.Secret in the codebase. Data is assigned from
	// the request and read by nothing else; the object is not retained after the call.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        req.Name,
			Namespace:   req.Namespace,
			Labels:      req.Labels,
			Annotations: req.Annotations,
		},
		Type: secretType,
		Data: req.Values,
	}

	_, err := w.Client.CoreV1().Secrets(req.Namespace).Create(ctx, secret, metav1.CreateOptions{})
	switch {
	case apierrors.IsAlreadyExists(err):
		// Not resolved by overwriting. krow cannot read the existing Secret to see
		// whether it is the same credential, and guessing is how an unrelated job
		// starts failing at 3am.
		return fmt.Errorf("create secret %s/%s: %w", req.Namespace, req.Name, port.ErrSecretExists)
	case apierrors.IsForbidden(err):
		// RBAC, not the flag. Named separately because the fix is different: the
		// operator has to grant `create` on secrets in the jobs namespace.
		return fmt.Errorf(
			"create secret %s/%s: krow's ServiceAccount may not create secrets here "+
				"(grant `create` on secrets in %s, see deploy/helm/krow/values.yaml): %w",
			req.Namespace, req.Name, req.Namespace, err)
	case err != nil:
		return fmt.Errorf("create secret %s/%s: %w", req.Namespace, req.Name, err)
	}
	return nil
}

// Disabled is the implementation used when the flag is off or there is no cluster.
//
// It is a distinct type rather than a nil check at every call site, so the UI always
// has something to call and the refusal always carries a reason the user can act on.
type Disabled struct {
	Reason string
}

var _ port.SecretWriter = Disabled{}

func (d Disabled) Create(_ context.Context, req port.SecretRequest) error {
	reason := d.Reason
	if reason == "" {
		reason = "creating secrets is not enabled"
	}
	return fmt.Errorf("create secret %s/%s: %s: %w",
		req.Namespace, req.Name, reason, port.ErrSecretCreationDisabled)
}

// SecretTypeFor maps a credential type to the Kubernetes Secret type.
//
// A closed mapping, not a passthrough: the Secret type is not decoration, it makes the
// apiserver validate that the required keys are present. kubernetes.io/ssh-auth
// rejects a Secret with no ssh-privatekey, which catches a mistyped key name at
// creation instead of at the first clone.
func SecretTypeFor(kind string) string {
	switch kind {
	case "git-ssh", "machine-ssh":
		// Both are an SSH private key, so both get kubernetes.io/ssh-auth — which makes the
		// apiserver itself refuse one that is missing ssh-privatekey. A machine credential's
		// extra keys (username, passphrase, become-password) ride along: the type constrains
		// what must be present, not what may be.
		return string(corev1.SecretTypeSSHAuth)
	case "git-token":
		return string(corev1.SecretTypeBasicAuth)
	default:
		return string(corev1.SecretTypeOpaque)
	}
}

// IsDisabled reports whether an error is the flag being off, so the UI can offer the
// "point at an existing Secret instead" path rather than showing a dead end.
func IsDisabled(err error) bool {
	return errors.Is(err, port.ErrSecretCreationDisabled)
}

// managedByLabel is what marks a Secret as krow's own, and it is the only proof of ownership the
// delete path accepts.
const (
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByKrow  = "krow"
)

// Delete removes the Secret krow created for a credential, addressed by label.
//
// **It never reads the object, and that is the design rather than a detail.** The obvious
// implementation is Get, check the managed-by label, then Delete by name — and it would have made
// this package able to read a secret value, because a Get returns one. TestWriterExposesOnlyCreate
// exists to forbid exactly that, and the answer was not to weaken it: DeleteCollection with a label
// selector puts the ownership check *in the request*. The apiserver deletes what matches; krow never
// sees an object.
//
// Three properties fall out of that, all better than the read-then-delete version:
//
//   - Ownership is proven by the selector, not by a name. Secret names are derived
//     (model.CredentialSecretName), so a name proves nothing about who created the object — and a
//     delete keyed on the name alone could destroy an unrelated Secret occupying the derived name.
//   - There is no window. Read-then-delete can land on a different object that replaced the one that
//     was checked; a selector cannot.
//   - Nothing to leak. The response carries a status, not a Secret.
//
// Matching nothing is success. The caller is reconciling rather than asserting existence: an operator
// who removed the Secret by hand must not be left holding a credential that cannot be forgotten.
func (w *Writer) Delete(ctx context.Context, namespace, name string) error {
	if !w.Enabled {
		// Symmetric with Create. An instance that cannot write a Secret has none of its own to
		// delete, so this is a statement about configuration rather than a failure.
		return fmt.Errorf("delete secret %s/%s: %w", namespace, name, port.ErrSecretCreationDisabled)
	}
	if w.Client == nil {
		return fmt.Errorf("delete secret %s/%s: %w", namespace, name, port.ErrClusterUnavailable)
	}
	if name == "" || namespace == "" {
		return fmt.Errorf("delete secret: name and namespace are required")
	}

	// Both labels, and the name as a field selector. The labels are the authorisation — only an
	// object krow created carries them — and the name narrows it to the one credential being
	// forgotten. Either alone would be wrong: labels alone would delete every krow Secret in the
	// namespace, the name alone would delete whatever holds it.
	err := w.Client.CoreV1().Secrets(namespace).DeleteCollection(ctx,
		metav1.DeleteOptions{},
		metav1.ListOptions{
			LabelSelector: managedByLabel + "=" + managedByKrow,
			FieldSelector: "metadata.name=" + name,
		})
	switch {
	case err == nil, apierrors.IsNotFound(err):
		return nil
	case apierrors.IsForbidden(err):
		return fmt.Errorf("delete secret %s/%s: krow may not delete Secrets in that namespace. "+
			"Grant `deletecollection` on secrets in %s — not `delete`: krow addresses the object by "+
			"label so that it can never remove one it did not create, and that is the verb a "+
			"selector needs: %w", namespace, name, namespace, err)
	default:
		return fmt.Errorf("delete secret %s/%s: %w", namespace, name, err)
	}
}

// Delete on the disabled writer refuses, exactly as Create does.
func (d Disabled) Delete(_ context.Context, namespace, name string) error {
	return fmt.Errorf("delete secret %s/%s: %w", namespace, name, port.ErrSecretCreationDisabled)
}

// Replace rotates a credential's material: Delete, then Create. See port.SecretWriter.Replace for
// why it is composed of those two rather than being an update.
//
// Two orderings were possible and only one is safe. Delete-then-create leaves a window in which the
// Secret is absent, and a pod starting in it fails loudly to mount — recoverable, visible, and
// bounded by two API calls. Create-then-delete has no window and is *wrong*: Create refuses a name
// that is taken, so it would have to overwrite, and if it did the Delete afterwards would remove
// the object just written. The window is the price of Create never overwriting, which is a property
// worth more than the window costs.
//
// The two failures are returned differently and that is the point of the method rather than a
// nicety. A refusal at the Delete changed nothing — the commonest cause is `secrets.allowDeletion`
// being off, and the old Secret is exactly where it was. A failure at the Create is the other case:
// the material is gone and the row still exists, so it is wrapped in ErrSecretMaterialLost and the
// caller says the urgent thing only when it is true.
func (w *Writer) Replace(ctx context.Context, req port.SecretRequest) error {
	if err := w.Delete(ctx, req.Namespace, req.Name); err != nil {
		// Returned unwrapped: nothing was removed, so this is the same error the caller would
		// have got from Delete alone and means the same thing.
		return err
	}
	if err := w.Create(ctx, req); err != nil {
		return fmt.Errorf("%w: %w", port.ErrSecretMaterialLost, err)
	}
	return nil
}

// Replace on the disabled writer refuses, like the two it is made of.
func (d Disabled) Replace(ctx context.Context, req port.SecretRequest) error {
	return d.Create(ctx, req)
}
