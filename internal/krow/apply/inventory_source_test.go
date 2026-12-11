package apply

import (
	"context"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// A job whose inventory is read from a repository is refused until a sync has read the file, and while
// the last sync could not use it: emitting it with no hosts is a green run that touched nothing.
func TestARepositoryInventoryIsAppliedOnlyOnceSynced(t *testing.T) {
	src := &model.InventorySource{Project: "infra", Path: "inventory/hosts.ini"}
	d := model.Definition{Spec: model.DefinitionSpec{InventoryRef: "fleet"}}
	for name, tc := range map[string]struct {
		synced  *model.SyncedInventory
		refused string
	}{
		"not synced": {nil, "has not been synced"},
		"unusable":   {&model.SyncedInventory{Error: "inventory/hosts.ini is not in the repository"}, "could not use"},
		"synced":     {&model.SyncedInventory{File: "edge-01\n"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := &Cluster{Inventory: func(context.Context, string, string) (model.InventorySpec, error) {
				return model.InventorySpec{Source: src, Synced: tc.synced, Content: "edge-01\n"}, nil
			}}
			inv, err := c.resolveInventory(context.Background(), d)
			switch {
			case tc.refused == "" && (err != nil || inv == nil):
				t.Errorf("refused a synced inventory: %v", err)
			case tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)):
				t.Errorf("err = %v, want it to say %q", err, tc.refused)
			}
		})
	}
}
