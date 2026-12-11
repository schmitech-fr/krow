package secretwrite

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"krow/internal/krow/port"
)

// TypedInventory is Inventory over the ordinary typed client, for the demo and for nothing else.
//
// It exists because client-go's *fake* metadata client and *fake* clientset are two separate object
// stores: a Secret the demo seed writes through the typed fake is invisible to the metadata fake, so
// every drift check in demo mode reported every credential's Secret as gone — a screen whose purpose
// is honesty, lying about generated data.
//
// It lives in this package because listing Secrets with the typed client mentions corev1.Secret,
// and this package is the only place that type may appear (TestSecretTypesAppearOnlyInThisPackage).
// Only ObjectMeta is read; and in demo mode the "values" a typed list carries exist in this process
// anyway, because the fake apiserver *is* this process. Production wiring stays on the
// metadata-only client, where the no-value guarantee is the type system's rather than this
// comment's.
type TypedInventory struct {
	Client kubernetes.Interface
}

// List mirrors Inventory.List: same label selector, same shape, same refusal to answer without a
// client.
func (i *TypedInventory) List(ctx context.Context, namespace string) ([]port.SecretPresence, error) {
	if i == nil || i.Client == nil {
		return nil, fmt.Errorf("list secrets in %s: %w", namespace, port.ErrClusterUnavailable)
	}
	list, err := i.Client.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: managedByLabel + "=" + managedByKrow,
	})
	if err != nil {
		return nil, fmt.Errorf("list secrets in %s: %w", namespace, err)
	}
	out := make([]port.SecretPresence, 0, len(list.Items))
	for _, item := range list.Items {
		out = append(out, port.SecretPresence{
			Name:           item.Name,
			CredentialName: item.Labels[credentialLabel],
			CreatedAt:      item.CreationTimestamp.Time.UTC(),
		})
	}
	return out, nil
}
