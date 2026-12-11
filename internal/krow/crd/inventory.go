package crd

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"krow/internal/krow/model"
)

// The Inventory CR: the fleet a play runs against, declarable in git.
//
// It exists because of a regression this package introduced. Until 2026-08-10 a `Definition` CR
// carried its host list inline, under `spec.inventory`, so a GitOps installation could express in
// one file everything a job needed. Moving the inventory into a library object was right for every
// reason written at model.Inventory — one fleet list scanned and corrected in one place, host keys
// beside the hosts they verify — and it took that away: the new `spec.inventoryRef` names something
// only a screen could create.
//
// Found the way these things are found, by somebody's Argo-managed definitions going quiet. The
// apiserver prunes a field a structural schema does not declare, so the old `spec.inventory` block
// was dropped **silently**, the definition applied with `status.applied: true`, and what was left
// was an Ansible job with no hosts at all — which ansible reports as a success having touched
// nothing. That is the single failure mode this product is most careful about, arriving by a door
// the change itself opened.
//
// Shaped like the Definition reconciler and not like the Runtime one. A runtime produces nothing and
// its catalogue is one value replaced wholesale; an inventory is a row in the store with an identity,
// referenced by name, and per-object work is the natural unit — the same reasoning that shapes
// Definition, and the same status contract.

// Inventory identifiers. They match deploy/helm/krow/crds/krow.dev_inventories.yaml.
const (
	InventoryKind     = "Inventory"
	InventoryResource = "inventories"
)

// InventoryGVR is the dynamic client's coordinate for an Inventory.
var InventoryGVR = schema.GroupVersionResource{
	Group: Group, Version: Version, Resource: InventoryResource,
}

// Inventory is the CR as krow reads it: model.InventorySpec unchanged, plus the metadata to key on.
//
// The model type verbatim rather than a parallel struct, which is the payoff of the model's
// stdlib-only rule — the JSON tags are already metav1-shaped, so this is a decode and not a
// translation. Note what that buys here specifically: `knownHosts` is a plain field of the spec, so
// a fleet's host keys are declarable in git beside its hosts. They can be, because a host key is
// public by construction — every client is handed one on connect — which is the whole reason this
// object could leave the Secret it used to live in.
type Inventory struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec model.InventorySpec `json:"spec"`
}

// InventoryFromUnstructured decodes a watched object.
func InventoryFromUnstructured(u *unstructured.Unstructured) (Inventory, error) {
	raw, err := u.MarshalJSON()
	if err != nil {
		return Inventory{}, fmt.Errorf("read Inventory %s/%s: %w", u.GetNamespace(), u.GetName(), err)
	}
	var inv Inventory
	// Not UnmarshalStrict, for the reason FromUnstructured records: a cluster may hold a CR written
	// against a newer krow, and refusing one unknown field would take out every inventory on a
	// rollback. The apiserver has already pruned what the schema does not declare — which is both
	// the check that matters and, as this very object exists to remember, a *silent* one.
	if err := yaml.Unmarshal(raw, &inv); err != nil {
		return Inventory{}, fmt.Errorf("decode Inventory %s/%s: %w", u.GetNamespace(), u.GetName(), err)
	}
	return inv, nil
}

// ToModel converts the CR into the library object.
//
// No field is cleared on the way through, unlike Definition.ToModel — and the absence of that step
// is worth a sentence, because its presence there is a security property. A Definition CR has four
// fields it must not be able to set, all of them resolved Secret names; an Inventory has none. Its
// two values are a host list and a set of public host keys, and there is nothing here a crafted CR
// could point at material krow did not write.
func (inv Inventory) ToModel(namespace, organisation string) model.Inventory {
	out := model.Inventory{
		ObjectMeta: model.ObjectMeta{
			Name:      inv.Name,
			Namespace: namespace,
			// Owned by the organisation the reconciler is configured for, like every CR-managed
			// object. '' is not a possible value here: a row no scope admits is invisible to every
			// screen, which is the defect migration 0007 exists to have closed.
			Organisation: organisation,
			ManagedBy:    inv.Namespace + "/" + inv.Name,
		},
		Spec: inv.Spec,
	}
	return out
}
