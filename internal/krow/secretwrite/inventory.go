package secretwrite

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"

	"krow/internal/krow/port"
)

// Reconciling the library against the cluster.
//
// This is the other half of "a credential exists only if krow created its Secret": the rule says what
// may exist, and until now nothing checked whether it still did. Two drifts are possible and both are
// invisible from the library screen — a Secret krow made that no credential claims any more, and a
// credential whose Secret somebody removed by hand. The first is litter that blocks re-registering the
// same name; the second is a job that will sit in CreateContainerConfigError for ever.
//
// **It lists metadata, never objects.** kube.Clients.Metadata returns *metav1.PartialObjectMetadata, a
// type with no Data field, so there is no secret value in this process even momentarily — the
// guarantee is enforced by the type system rather than by care. That client was wired months ago and
// used by nothing; this is its first caller.
//
// **It never adopts.** Finding an unclaimed Secret produces a report and not an offer to register it:
// the rule is that a credential exists only if krow created its Secret, and adopt-by-name is precisely
// the path TestTheCredentialFormCannotNameASecret exists to keep closed. The remedy for litter is
// removing it, which is what the delete path does.

// secretsResource is the GroupVersionResource the metadata client needs. Secrets are core/v1, so the
// group is empty — spelled out because a wrong GVR here fails at runtime rather than at compile time.
var secretsResource = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// Inventory lists the Secrets krow created, by label.
type Inventory struct {
	// Client is the metadata-only client. Nil is supported and reports "cannot tell" rather than
	// "nothing there" — an instance with no cluster must not render an empty inventory as though it
	// had checked and found the library clean.
	Client metadata.Interface
}

// List returns the krow-created Secrets in a namespace.
//
// Selected by the same label the writer stamps on, which is what makes this an inventory of *krow's*
// objects rather than of the namespace: an operator's own Secret is not litter and must not be
// reported as such.
//
// port.ErrClusterUnavailable when there is no client, and a named error on a permission failure —
// "cannot tell" has to be distinguishable from "clean", because rendering the second when the truth is
// the first is how a screen lies about the thing it exists to check.
func (i *Inventory) List(ctx context.Context, namespace string) ([]port.SecretPresence, error) {
	if i == nil || i.Client == nil {
		return nil, fmt.Errorf("list secrets in %s: %w", namespace, port.ErrClusterUnavailable)
	}
	list, err := i.Client.Resource(secretsResource).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: managedByLabel + "=" + managedByKrow,
	})
	if err != nil {
		if apierrors.IsForbidden(err) {
			return nil, fmt.Errorf("list secrets in %s: krow may not list Secrets there, so it cannot "+
				"tell whether the library matches the cluster. Grant `list` on secrets in %s: %w",
				namespace, namespace, err)
		}
		return nil, fmt.Errorf("list secrets in %s: %w", namespace, err)
	}

	out := make([]port.SecretPresence, 0, len(list.Items))
	for _, item := range list.Items {
		out = append(out, port.SecretPresence{
			Name: item.Name,
			// The credential this Secret was created for, from the label the writer stamps. Read
			// rather than derived: deriving it would mean reversing CredentialSecretName, and a
			// Secret whose label disagrees with its name is exactly the drift worth seeing.
			CredentialName: item.Labels[credentialLabel],
			CreatedAt:      item.CreationTimestamp.Time.UTC(),
		})
	}
	return out, nil
}

// credentialLabel carries the credential name a Secret was created for.
const credentialLabel = "krow.dev/credential"
