// Package library mirrors registered projects into the cluster.
//
// One object per project, a ConfigMap, in the jobs namespace. Non-secret data in a
// ConfigMap and secret material in a Secret is the whole rule; this is the ConfigMap
// half. The Secret half is internal/krow/secretwrite, and it is a separate package
// precisely so the two never share code — nothing here can reach a secret value.
//
// Nothing this package writes is on the critical path of an execution: a project's
// values are copied into a definition's spec when the job is authored, so a running
// job never reads these objects. They exist so the library is reconstructible from the
// cluster and manageable declaratively.
package library

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Labels marking a mirrored object, so it can be listed and pruned without guessing.
const (
	LabelManagedBy = "app.kubernetes.io/managed-by"
	LabelKind      = "krow.dev/kind"
	LabelProject   = "krow.dev/project"
)

// projectLabels marks a mirrored project, including which organisation owns it.
//
// Same shape and same rule as the credential Secret's labels: the organisation appears only when there
// is one, because a label with an empty value would claim the object belongs to an organisation named
// "" — the invisible-row state migration 0007 exists to have ended.
func projectLabels(p model.Project) map[string]string {
	labels := map[string]string{
		LabelManagedBy: "krow",
		LabelKind:      "project",
		LabelProject:   p.Name,
	}
	if p.Organisation != "" {
		labels[model.LabelOrganisation] = p.Organisation
	}
	return labels
}

// Mirror writes projects as ConfigMaps.
type Mirror struct {
	Client    kubernetes.Interface
	Namespace string
}

var _ port.Materialiser = (*Mirror)(nil)

// New returns a Mirror writing into namespace.
func New(client kubernetes.Interface, namespace string) *Mirror {
	return &Mirror{Client: client, Namespace: namespace}
}

// PutProject creates or updates the project's ConfigMap.
//
// Mutable, unlike the code and parameter ConfigMaps the emitter produces. Those are
// content-addressed inputs to a running job and must never change underneath it; this
// is a piece of configuration a human edits. Different lifetime, different rule.
func (m *Mirror) PutProject(ctx context.Context, p model.Project) error {
	if m.Client == nil {
		return fmt.Errorf("mirror project %s: %w", p.Name, port.ErrClusterUnavailable)
	}
	namespace := p.Namespace
	if namespace == "" {
		namespace = m.Namespace
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "krow-project-" + p.Name,
			Namespace: namespace,
			Labels:    projectLabels(p),
			Annotations: map[string]string{
				"argocd.argoproj.io/compare-options": "IgnoreExtraneous",
			},
		},
		// Every value here is safe to be readable by anyone with get on configmaps in
		// the namespace. The credential is referenced by name only; its material is in
		// a Secret that krow cannot read back.
		Data: map[string]string{
			"url":               p.Spec.URL,
			"displayName":       p.Spec.DisplayName,
			"description":       p.Spec.Description,
			"defaultRevision":   p.Spec.DefaultRevision,
			"defaultPath":       p.Spec.DefaultPath,
			"defaultEntrypoint": p.Spec.DefaultEntrypoint,
			"credentialRef":     p.Spec.CredentialRef,
			// The forge's host key, public by construction. The repository sync Job mounts it from
			// here for a clone over ssh, so a sync needs no host-key object of its own.
			"knownHosts": p.Spec.KnownHosts,
		},
	}

	client := m.Client.CoreV1().ConfigMaps(namespace)
	_, err := client.Create(ctx, cm, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		// A patch, not an update: the chart grants `create`/`patch`/`delete` on configmaps and
		// deliberately not `update`, so this branch was forbidden on every call. The mirror is
		// best-effort and logs, so the only symptom was a cluster copy frozen at first registration —
		// latent until repository editing shipped and reachable on every save after.
		//
		// A merge patch is a replace here because all eight keys are written every time, and it needs
		// no verb the operator has not already granted.
		patch, mErr := json.Marshal(map[string]any{
			"metadata": map[string]any{"labels": cm.Labels, "annotations": cm.Annotations},
			"data":     cm.Data,
		})
		if mErr != nil {
			return fmt.Errorf("build patch for project ConfigMap %s: %w", cm.Name, mErr)
		}
		if _, err := client.Patch(ctx, cm.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("patch project ConfigMap %s: %w", cm.Name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("create project ConfigMap %s: %w", cm.Name, err)
	}
	return nil
}

// Unavailable is used when there is no cluster. It refuses with a reason rather than
// silently succeeding, so "the library is mirrored" is never claimed when it is not.
type Unavailable struct {
	Reason string
}

var _ port.Materialiser = Unavailable{}

func (u Unavailable) PutProject(_ context.Context, p model.Project) error {
	reason := u.Reason
	if reason == "" {
		reason = "no cluster is attached"
	}
	return fmt.Errorf("mirror project %s: %s: %w", p.Name, reason, port.ErrClusterUnavailable)
}
