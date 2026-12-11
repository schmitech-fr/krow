package apply

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The cache claim's owner (audit SEC-43).
//
// `dependencies.cacheClaim` is a PVC name, mounted read-write into the dependency step, and every
// organisation's pods share one jobs namespace. Before this check the name only had to be a DNS label,
// so an author could mount another team's cache and leave a package in it that the other team's next
// run would import. The claim now has to say whose it is: model.LabelOrganisation, set by whoever
// provisioned it, equal to the definition's organisation.
//
// Two alternatives were rejected. Deriving the claim name from the organisation makes krow assume a
// claim exists that nobody provisioned — the pod then sits Pending until its deadline, which reads as a
// timeout rather than as a missing volume (see the chart's cache-pvc.yaml). And a per-organisation
// column in the database is state the author's choice would have to be reconciled against; it was
// dropped in schema 0029 for that reason. A label on the object the operator already creates is the
// one answer nobody has to keep in step with anything.
//
// **When.** At apply and at launch, never at run time: a CronJob already in the cluster carries the
// claim it was rendered with, and keeps running if krow is switched off or the label is removed. The
// refusal happens before anything is written, so it never touches a workload already there either.
//
// **How.** Through the metadata-only client, like the Secret inventory: a PVC's spec is not secret,
// but the check needs a label and nothing else, and reading less is what keeps the RBAC the chart
// grants (`get` on persistentvolumeclaims) the whole of what this needs.

var pvcResource = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}

var _ port.CacheClaims = (*Cluster)(nil)

// CheckCacheClaim refuses a definition whose cache claim does not belong to its organisation.
//
// No claim, no check. Every refusal — missing claim, missing or other label, unowned definition, a read
// that failed — is an error that names the claim and what to run, because "could not check" answered
// as "allowed" is exactly the hole this closes.
func (c *Cluster) CheckCacheClaim(ctx context.Context, d model.Definition) error {
	claim := d.Spec.Dependencies.CacheClaim
	if claim == "" {
		return nil
	}
	// Unowned is a real state (rows from before organisations), and it cannot own a claim: a label
	// with an empty value would match nothing anybody set on purpose, and accepting an unlabelled
	// claim for it would reopen the hole for every unowned template.
	if d.Organisation == "" {
		return fmt.Errorf("cache claim %q: template %s belongs to no organisation, so no claim can be "+
			"shown to be its own. Move the template into an organisation, then label the claim with %s",
			claim, d.Name, model.LabelOrganisation)
	}
	fix := fmt.Sprintf("kubectl label pvc %s -n %s %s=%s --overwrite",
		claim, d.Namespace, model.LabelOrganisation, d.Organisation)
	if c.Metadata == nil {
		return fmt.Errorf("cache claim %q: this instance has no metadata client to read "+
			"PersistentVolumeClaims with, so it cannot tell whose the claim is. Remove the claim from the template",
			claim)
	}
	pvc, err := c.Metadata.Resource(pvcResource).Namespace(d.Namespace).Get(ctx, claim, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("cache claim %q does not exist in namespace %s. Create it with the label "+
			"%s=%s, or remove it from the template", claim, d.Namespace, model.LabelOrganisation, d.Organisation)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("cache claim %q: krow may not get persistentvolumeclaims in %s, so it cannot "+
			"tell whose the claim is. Grant `get` on persistentvolumeclaims in %s (the chart's Role does): %w",
			claim, d.Namespace, d.Namespace, err)
	case err != nil:
		return fmt.Errorf("cache claim %q: could not get persistentvolumeclaim %s/%s to check its owner, so "+
			"the template is not applied: %w", claim, d.Namespace, claim, err)
	}
	got, labelled := pvc.Labels[model.LabelOrganisation]
	switch {
	case !labelled:
		return fmt.Errorf("cache claim %q carries no %s label, so it may belong to any organisation. "+
			"If it is this organisation's cache, run: %s", claim, model.LabelOrganisation, fix)
	case got != d.Organisation:
		// The other organisation's id is not repeated: the author does not need it to act, and naming
		// it would tell them whose cache they just tried to mount.
		return fmt.Errorf("cache claim %q is labelled %s for another organisation, so this template may "+
			"not mount it. Use a claim of this organisation (%s=%s), or ask an administrator to provision one",
			claim, model.LabelOrganisation, model.LabelOrganisation, d.Organisation)
	}
	return nil
}
