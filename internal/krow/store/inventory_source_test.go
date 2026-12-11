package store

import (
	"context"
	"testing"

	"krow/internal/krow/model"
)

// A repository-sourced inventory survives the store both ways, keeps no host list of its own, and is
// found by its repository; switching it back to a pasted list drops the source.
func TestAnInventorySourceRoundTripsThroughTheStore(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	inv, err := s.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "fleet", Namespace: "krow-jobs"},
		Spec: model.InventorySpec{
			Content: "left-over\n",
			Source:  &model.InventorySource{Project: "fleet-playbooks", Path: "inventory/inventory.ini"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if src := inv.Spec.Source; src == nil || src.Project != "fleet-playbooks" || src.Path != "inventory/inventory.ini" {
		t.Fatalf("source = %+v", inv.Spec.Source)
	}
	if inv.Spec.Content != "" {
		t.Errorf("a sourced inventory kept a host list of its own: %q", inv.Spec.Content)
	}
	paths, err := s.InventoryPathsFromProject(ctx, "krow-jobs", "fleet-playbooks")
	if err != nil || len(paths) != 1 || paths[0] != "inventory/inventory.ini" {
		t.Errorf("paths = %v, %v", paths, err)
	}
	names, err := s.InventoriesFromProject(ctx, "krow-jobs", "fleet-playbooks")
	if err != nil || len(names) != 1 || names[0] != "fleet" {
		t.Errorf("names = %v, %v", names, err)
	}

	inv.Spec.Source, inv.Spec.Content = nil, "edge-01\n"
	if err := s.UpdateInventory(ctx, inv); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetInventoryByName(ctx, "krow-jobs", "fleet", model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Source != nil || got.Spec.Content != "edge-01\n" {
		t.Errorf("after the switch back: source %+v, content %q", got.Spec.Source, got.Spec.Content)
	}
}
