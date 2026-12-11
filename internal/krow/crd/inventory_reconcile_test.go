package crd_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"krow/internal/krow/crd"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// testOrganisation is what --crd-organisation resolves to in production: an organisation id, not a name.
// Spelled unlike a name on purpose, so an assertion cannot pass by accident against a default.
const testOrganisation = "org-from-the-flag"

// The Inventory reconciler, through the same fake library store the Project tests use. Its tests used
// to live beside the publishing ones, and went with them when the screens stopped writing custom
// resources (#52) — leaving a reconciler that runs in every --crd install with nothing exercising it.

func (s *libraryStore) inventory(namespace, name string) (model.Inventory, bool) {
	inv, ok := s.inventories[libraryKey(namespace, name)]
	return inv, ok
}

func (s *libraryStore) GetInventoryByName(_ context.Context, namespace, name string, scope model.Scope) (model.Inventory, error) {
	inv, ok := s.inventories[libraryKey(namespace, name)]
	if !ok || !scope.Admits(inv.Organisation) {
		return model.Inventory{}, port.ErrNotFound
	}
	return inv, nil
}

func (s *libraryStore) CreateInventory(_ context.Context, inv model.Inventory) (model.Inventory, error) {
	s.creates++
	key := libraryKey(inv.Namespace, inv.Name)
	if _, taken := s.inventories[key]; taken {
		return model.Inventory{}, fmt.Errorf("insert inventory %s: UNIQUE constraint failed", key)
	}
	inv.UID = "id-" + inv.Name
	s.inventories[key] = inv
	return inv, nil
}

func (s *libraryStore) UpdateInventory(_ context.Context, inv model.Inventory) error {
	s.updates++
	// Only the spec, like the real UPDATE: the identity columns and the marker are not in it.
	key := libraryKey(inv.Namespace, inv.Name)
	stored, ok := s.inventories[key]
	if !ok {
		return port.ErrNotFound
	}
	stored.Spec = inv.Spec
	s.inventories[key] = stored
	return nil
}

func (s *libraryStore) DeleteInventory(_ context.Context, id string) error {
	s.deletes++
	for key, inv := range s.inventories {
		if inv.UID == id {
			delete(s.inventories, key)
			return nil
		}
	}
	return port.ErrNotFound
}

func (s *libraryStore) DefinitionsUsingInventory(_ context.Context, _, name string) ([]string, error) {
	return s.usedBy[name], nil
}

func inventoryCR(name, content string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": crd.Group + "/" + crd.Version,
		"kind":       crd.InventoryKind,
		"metadata":   map[string]any{"name": name, "namespace": "krow", "generation": int64(3)},
		"spec":       map[string]any{"content": content, "description": "the edge fleet"},
	}}
}

func newInventoryReconciler(t *testing.T, store *libraryStore, objects ...runtime.Object) (*crd.InventoryReconciler, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{crd.InventoryGVR: crd.InventoryKind + "List"}, objects...)
	return crd.NewInventory(client, store, "krow-jobs", "krow", testOrganisation,
		slog.New(slog.DiscardHandler)), client
}

// An Inventory CR becomes a library row stamped with the instance's namespace and organisation, and
// marked as the resource's; a second pass updates that row rather than refusing it as a stranger's —
// the defect migration 0026 fixed, which made a CR-declared fleet impossible to correct.
func TestAnInventoryCRBecomesALibraryRowAndStaysCorrectable(t *testing.T) {
	store := newLibraryStore()
	obj := inventoryCR("edge", "edge-01 ansible_host=192.0.2.11\n")
	// A key for another machine only: with no key at all the coverage check abstains, by design.
	_ = unstructured.SetNestedField(obj.Object,
		"192.0.2.99 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample000000000000000000000001\n", "spec", "knownHosts")
	rec, client := newInventoryReconciler(t, store, obj)

	// Prime is the startup path: one LIST, reconciled before the definition reconciler starts.
	if err := rec.Prime(t.Context()); err != nil {
		t.Fatalf("prime: %v", err)
	}
	inv, ok := store.inventory("krow-jobs", "edge")
	if !ok {
		t.Fatal("no inventory was stored")
	}
	if inv.Organisation != testOrganisation || inv.ManagedBy != "krow/edge" {
		t.Errorf("organisation = %q, ManagedBy = %q", inv.Organisation, inv.ManagedBy)
	}
	if inv.Spec.Description != "the edge fleet" || !strings.Contains(inv.Spec.Content, "edge-01") {
		t.Errorf("the spec did not survive: %+v", inv.Spec)
	}
	status := libraryStatus(t, client, crd.InventoryGVR, "edge")
	if status["stored"] != true || status["inventoryID"] != "id-edge" {
		t.Errorf("status = %v", status)
	}
	// The host has no key, which is stored and *said*: a play with host key checking on fails there.
	if msg, _ := status["message"].(string); !strings.Contains(msg, "192.0.2.11") {
		t.Errorf("the status does not name the host with no key: %q", msg)
	}

	edited := inventoryCR("edge", "edge-01 ansible_host=192.0.2.11\nedge-02 ansible_host=192.0.2.12\n")
	if err := rec.Reconcile(t.Context(), edited); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if inv, _ := store.inventory("krow-jobs", "edge"); !strings.Contains(inv.Spec.Content, "edge-02") {
		t.Errorf("the edit did not reach the row: %q", inv.Spec.Content)
	}
	if store.creates != 1 || store.updates != 1 {
		t.Errorf("creates = %d, updates = %d; want one of each", store.creates, store.updates)
	}
}

// A fleet registered on the screen is not adopted by a CR of the same name: two owners for one host
// list is an Argo sync silently reverting a screen edit every ten minutes. Refused, by name, in the
// object's status.
func TestAnInventoryCRDoesNotAdoptAScreenMadeFleet(t *testing.T) {
	store := newLibraryStore()
	store.inventories[libraryKey("krow-jobs", "edge")] = model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "edge", Namespace: "krow-jobs", UID: "id-edge"},
		Spec:       model.InventorySpec{Content: "typed-on-the-screen\n"},
	}
	obj := inventoryCR("edge", "from-git\n")
	rec, client := newInventoryReconciler(t, store, obj)

	_ = rec.Reconcile(t.Context(), obj)
	if inv, _ := store.inventory("krow-jobs", "edge"); inv.Spec.Content != "typed-on-the-screen\n" {
		t.Errorf("the screen's fleet was overwritten: %q", inv.Spec.Content)
	}
	status := libraryStatus(t, client, crd.InventoryGVR, "edge")
	if status["stored"] == true {
		t.Error("the refusal was reported as stored")
	}
	if msg, _ := status["message"].(string); !strings.Contains(msg, "already exists") {
		t.Errorf("the status does not say why: %q", msg)
	}
	if got := rec.Refused(); len(got) != 1 {
		t.Errorf("Refused() = %v, want the one refusal the screens list", got)
	}
}

// A CR that is not a valid inventory is refused in its status and stores nothing.
func TestAnInvalidInventoryCRIsRefusedAndStoresNothing(t *testing.T) {
	store := newLibraryStore()
	obj := inventoryCR("Edge_Fleet", "edge-01\n") // not a DNS-1123 name
	rec, client := newInventoryReconciler(t, store, obj)

	_ = rec.Reconcile(t.Context(), obj)
	if len(store.inventories) != 0 {
		t.Errorf("an invalid CR stored %d rows", len(store.inventories))
	}
	if status := libraryStatus(t, client, crd.InventoryGVR, "Edge_Fleet"); status["stored"] == true || status["message"] == nil {
		t.Errorf("status = %v, want a refusal with a message", status)
	}
}

// Deleting the CR deletes its row — unless a job still runs against it, because a job whose
// inventory is missing does not fail: ansible runs against an implicit localhost and reports success.
// And a row the CR does not own is never deleted on its behalf.
func TestDeletingAnInventoryCRDeletesOnlyAnUnusedRowItOwns(t *testing.T) {
	store := newLibraryStore()
	obj := inventoryCR("edge", "edge-01\n")
	rec, _ := newInventoryReconciler(t, store, obj)
	if err := rec.Reconcile(t.Context(), obj); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	store.usedBy["edge"] = []string{"configure-fleet"}
	rec.OnDelete(t.Context(), obj)
	if _, ok := store.inventory("krow-jobs", "edge"); !ok {
		t.Fatal("an inventory a job runs against was deleted with its CR")
	}

	delete(store.usedBy, "edge")
	rec.OnDelete(t.Context(), obj)
	if _, ok := store.inventory("krow-jobs", "edge"); ok {
		t.Fatal("deleting the CR left its unused row behind")
	}

	store.inventories[libraryKey("krow-jobs", "screen")] = model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "screen", Namespace: "krow-jobs", UID: "id-screen"},
	}
	rec.OnDelete(t.Context(), inventoryCR("screen", "x\n"))
	if _, ok := store.inventory("krow-jobs", "screen"); !ok {
		t.Fatal("a screen-made inventory was deleted because a CR of its name went away")
	}
}
