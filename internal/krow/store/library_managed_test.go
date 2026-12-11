package store

import (
	"context"
	"testing"

	"krow/internal/krow/model"
)

// Which custom resource declares a library row has to survive storage, and this is the test that
// would have caught the defect it was added for.
//
// `model.Project` and `model.Inventory` carried ObjectMeta.ManagedBy from the day they existed, and
// until migration 0026 there was no column to keep it in. The field was set on the way into
// CreateInventory and read back empty for ever after — which is not a cosmetic loss, because the
// Inventory reconciler compares exactly this value to decide whether a custom resource may rewrite a
// row. With it always empty, the create succeeded and **every subsequent reconcile refused**: at the
// ten-minute resync, for ever, with a message blaming a collision that did not exist ("an inventory
// named X already exists and this custom resource does not declare it"). A CR-declared fleet could
// be created once and never corrected again.
//
// It lives in the store's own package tests deliberately. The reconcilers are tested against fakes,
// and a fake that keeps a field the real store drops is exactly the shape of fake this repository
// has already been burnt by — it will pass for as long as nobody looks. This is what keeps them
// honest.
func TestTheManagingResourceSurvivesStorageForALibraryRow(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	const marker = "krow-system/gitops-owned"

	p, err := s.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{
			Name: "infra", Namespace: "krow-jobs", Organisation: "platform", ManagedBy: marker,
		},
		Spec: model.ProjectSpec{URL: "https://github.com/acme/infra.git"},
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if p.ManagedBy != marker {
		t.Fatalf("CreateProject returned ManagedBy %q", p.ManagedBy)
	}
	// Both read paths, because the reconciler uses the by-name one and the screens use the by-id one,
	// and a column missing from one column list is a column missing from one of the two answers.
	got, err := s.GetProject(ctx, p.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if got.ManagedBy != marker {
		t.Errorf("GetProject lost the marker: %q. The reconciler would read its own repository as "+
			"somebody else's and refuse to update it, every resync, for ever", got.ManagedBy)
	}
	byName, err := s.GetProjectByName(ctx, "krow-jobs", "infra", model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if byName.ManagedBy != marker {
		t.Errorf("GetProjectByName lost the marker: %q", byName.ManagedBy)
	}

	if _, err := s.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{
			Name: "edge", Namespace: "krow-jobs", Organisation: "platform", ManagedBy: marker,
		},
		Spec: model.InventorySpec{Content: "10.0.0.1\n"},
	}); err != nil {
		t.Fatalf("create inventory: %v", err)
	}
	gotInv, err := s.GetInventoryByName(ctx, "krow-jobs", "edge", model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if gotInv.ManagedBy != marker {
		t.Errorf("GetInventoryByName lost the marker: %q. This is the exact read the Inventory "+
			"reconciler makes before deciding whether it owns the row", gotInv.ManagedBy)
	}
}

// An edit cannot change who owns the row, and this exclusion differs in kind from the other three.
//
// A name, a namespace and an organisation are absent from the UPDATE so that a *submission* cannot
// move them. managed_by is absent so that an *omission* cannot: it is the value the reconciler
// compares to decide whether a custom resource may rewrite the row, so a body that simply did not
// carry it would hand a git-declared repository to whoever posted the form — and every screen would
// go on describing it as declared in git.
func TestALibraryEditCannotChangeWhichResourceDeclaresIt(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	const marker = "krow-system/gitops-owned"

	p, err := s.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{
			Name: "infra", Namespace: "krow-jobs", Organisation: "platform", ManagedBy: marker,
		},
		Spec: model.ProjectSpec{URL: "https://github.com/acme/infra.git"},
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	edited := p
	edited.ManagedBy = ""
	edited.Spec.Description = "after"
	if err := s.UpdateProject(ctx, edited); err != nil {
		t.Fatalf("update project: %v", err)
	}
	got, err := s.GetProject(ctx, p.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if got.ManagedBy != marker {
		t.Errorf("an update cleared managed_by: %q. A save must not be able to take a repository "+
			"away from the resource that declares it", got.ManagedBy)
	}
	if got.Spec.Description != "after" {
		t.Errorf("the spec was not rewritten: %q", got.Spec.Description)
	}

	inv, err := s.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{
			Name: "edge", Namespace: "krow-jobs", Organisation: "platform", ManagedBy: marker,
		},
		Spec: model.InventorySpec{Content: "10.0.0.1\n"},
	})
	if err != nil {
		t.Fatalf("create inventory: %v", err)
	}
	editedInv := inv
	editedInv.ManagedBy = ""
	editedInv.Spec.Content = "10.0.0.2\n"
	if err := s.UpdateInventory(ctx, editedInv); err != nil {
		t.Fatalf("update inventory: %v", err)
	}
	gotInv, err := s.GetInventory(ctx, inv.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if gotInv.ManagedBy != marker {
		t.Errorf("an update cleared managed_by on an inventory: %q", gotInv.ManagedBy)
	}
}

// The marker moves only through the method whose whole job is to move it — which is what lets a row
// registered on the screen be adopted when an operator turns publishing on, and later released.
func TestTheManagingResourceMovesOnlyThroughItsOwnMethod(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	p, err := s.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "infra", Namespace: "krow-jobs", Organisation: "platform"},
		Spec:       model.ProjectSpec{URL: "https://github.com/acme/infra.git"},
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.SetProjectManagedBy(ctx, p.UID, "krow/infra"); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	got, err := s.GetProject(ctx, p.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if got.ManagedBy != "krow/infra" {
		t.Errorf("ManagedBy = %q after adoption, want krow/infra", got.ManagedBy)
	}

	inv, err := s.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "edge", Namespace: "krow-jobs", Organisation: "platform"},
		Spec:       model.InventorySpec{Content: "10.0.0.1\n"},
	})
	if err != nil {
		t.Fatalf("create inventory: %v", err)
	}
	if err := s.SetInventoryManagedBy(ctx, inv.UID, "krow/edge"); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	gotInv, err := s.GetInventory(ctx, inv.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if gotInv.ManagedBy != "krow/edge" {
		t.Errorf("ManagedBy = %q after adoption, want krow/edge", gotInv.ManagedBy)
	}
}
