package follow

import (
	"context"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/repovars"
)

// A sync that changes a repository's inventory file re-applies the templates using that inventory and
// no other; a sync that leaves the file as it was re-applies nothing.
func TestASyncThatChangesAnInventoryReappliesItsTemplates(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	for _, inv := range []model.Inventory{
		{ObjectMeta: model.ObjectMeta{Name: "fleet", Namespace: ns},
			Spec: model.InventorySpec{Source: &model.InventorySource{Project: "fleet-playbooks", Path: "inventory/inventory.ini"}}},
		{ObjectMeta: model.ObjectMeta{Name: "docker", Namespace: ns},
			Spec: model.InventorySpec{Source: &model.InventorySource{Project: "fleet-playbooks", Path: "inventory/docker.yml"}}},
		{ObjectMeta: model.ObjectMeta{Name: "pasted", Namespace: ns}, Spec: model.InventorySpec{Content: "edge-01\n"}},
	} {
		if _, err := s.CreateInventory(ctx, inv); err != nil {
			t.Fatal(err)
		}
	}
	for name, inv := range map[string]string{"update-servers": "fleet", "docker-maintenance": "docker", "edge": "pasted"} {
		d := scheduled(name, true)
		d.Spec.InventoryRef = inv
		if _, err := s.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	state := func(commit, fleet, docker string) repovars.State {
		return repovars.State{Synced: true, Meta: repovars.Meta{Project: "fleet-playbooks", Commit: commit},
			Snapshot: repovars.Snapshot{Inventories: map[string]repovars.InventoryFile{
				"inventory/inventory.ini": {File: fleet, INI: fleet},
				"inventory/docker.yml":    {File: docker, YAML: true, INI: "[docker_hosts]\ndl\n"},
			}}}
	}
	rec := &recorder{}
	f := Inventories{Store: s, Applier: rec}

	first := state("a1", "[all]\nh1\n", "all: {}\n")
	got, err := f.Changed(ctx, ns, "fleet-playbooks", repovars.State{}, first)
	if err != nil || len(got) != 2 {
		t.Fatalf("first sync re-applied %v (%v), want both sourced templates", got, err)
	}

	rec.applied = nil
	got, err = f.Changed(ctx, ns, "fleet-playbooks", first, state("b2", "[all]\nh1\n", "all: {}\n"))
	if err != nil || len(got) != 0 {
		t.Errorf("a new commit with the same files re-applied %v (%v)", got, err)
	}

	got, err = f.Changed(ctx, ns, "fleet-playbooks", first, state("c3", "[all]\nh1\nh2\n", "all: {}\n"))
	if err != nil || len(got) != 1 || got[0] != "update-servers" || len(rec.applied) != 1 {
		t.Errorf("a host added to inventory.ini re-applied %v (%v), want update-servers alone", got, err)
	}
}

// An inventory saved while its repository's sync was running was not asked of that sync: when the sync
// lands without its file, one more sync is asked for. Once a sync has read every file, none is.
func TestASyncThatMissedAnInventoryFileAsksForAnother(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, err := s.CreateInventory(ctx, model.Inventory{ObjectMeta: model.ObjectMeta{Name: "fleet", Namespace: ns},
		Spec: model.InventorySpec{Source: &model.InventorySource{Project: "fleet-playbooks", Path: "inventory/inventory.ini"}}}); err != nil {
		t.Fatal(err)
	}
	asked := 0
	f := Inventories{Store: s, Sync: func(context.Context, string, string) { asked++ }}
	without := repovars.State{Synced: true}
	if _, err := f.Changed(ctx, ns, "fleet-playbooks", repovars.State{}, without); err != nil || asked != 1 {
		t.Fatalf("a sync without the file asked for %d more (%v), want one", asked, err)
	}
	with := repovars.State{Synced: true, Snapshot: repovars.Snapshot{Inventories: map[string]repovars.InventoryFile{
		"inventory/inventory.ini": {Error: "inventory/inventory.ini is not in the repository at this revision"}}}}
	if _, err := f.Changed(ctx, ns, "fleet-playbooks", without, with); err != nil || asked != 1 {
		t.Errorf("a sync that read the file, even as unusable, asked for another (%d, %v)", asked, err)
	}
}
