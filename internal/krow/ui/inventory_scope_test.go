package ui

import (
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// Audit SEC-32: the Inventories screen named every job using an inventory, whoever owned it. An unowned
// inventory used by two organisations printed each one's job names to the other's viewers. The row now
// names what the reader may see and counts the rest — and still counts them, because "nothing uses
// this" is the sentence somebody deletes on.
func TestAnInventoryNamesOnlyTheJobsTheReaderMaySee(t *testing.T) {
	st := scopedStore(t)
	inv, err := st.CreateInventory(t.Context(), model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "fleet", Namespace: "krow-jobs"},
		Spec:       model.InventorySpec{Content: "host-1\n"},
	})
	if err != nil {
		t.Fatalf("create the inventory: %v", err)
	}
	for name, org := range map[string]string{"mine": "org-a", "theirs": "org-b"} {
		d := model.Definition{Spec: minimalSpec()}
		d.Name, d.Namespace, d.Organisation = name, "krow-jobs", org
		d.Spec.InventoryRef = "fleet"
		if _, err := st.Create(t.Context(), d); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}

	s, r := requestAs(t, member("org-a"))
	s.Defs = st
	row := s.inventoryRow(r, inv)

	if len(row.UsedBy) != 1 || row.UsedBy[0] != "mine" || row.UsedByHidden != 1 {
		t.Fatalf("UsedBy = %v, hidden %d; want [mine] and 1 hidden", row.UsedBy, row.UsedByHidden)
	}
	if label := usedByLabel(row); strings.Contains(label, "theirs") || !strings.Contains(label, "1 more in other organisations") {
		t.Errorf("label = %q", label)
	}
	if !row.InUse() {
		t.Error("an inventory another organisation uses read as unused, and would offer a delete")
	}
}
