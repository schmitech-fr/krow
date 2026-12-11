package store

import (
	"reflect"
	"testing"

	"krow/internal/krow/model"
)

// Placement through the real store: written, read back by Get, then cleared by an Update. The clear is
// the half a fake would never catch — Update rewrites the definition by delete and insert, so a child
// table missing its ON DELETE CASCADE would keep the old rows and hand them back on the next read.
func TestPlacementRoundTripsAndAnEditCanClearIt(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()

	spec := fullSpec()
	d := model.Definition{Spec: spec}
	d.Name, d.Namespace = "placed", "krow-jobs"
	created, err := s.Create(ctx, d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.Get(ctx, created.UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !reflect.DeepEqual(got.Spec.Placement, spec.Placement) {
		t.Fatalf("placement did not survive storage:\n  wrote %+v\n  read  %+v", spec.Placement, got.Spec.Placement)
	}
	want, _ := model.SpecHash(spec)
	if read, _ := model.SpecHash(got.Spec); read != want {
		t.Errorf("spec hash changed across storage: wrote %s, read %s", want, read)
	}

	cleared := got.Spec
	cleared.Placement = model.PlacementSpec{}
	if _, err := s.Update(ctx, created.UID, cleared, got.Generation); err != nil {
		t.Fatalf("update: %v", err)
	}
	after, err := s.Get(ctx, created.UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if !after.Spec.Placement.IsZero() {
		t.Errorf("an edit clearing the placement left %+v", after.Spec.Placement)
	}
	for _, table := range []string{"definition_node_selector", "definition_toleration", "definition_node_affinity"} {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s still holds %d rows after the edit cleared the placement", table, n)
		}
	}
}
