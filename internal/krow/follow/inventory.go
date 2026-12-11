package follow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/repovars"
)

// InventoryStore is the library read a repository-sourced inventory's follower needs.
type InventoryStore interface {
	InventoriesFromProject(ctx context.Context, namespace, project string) ([]string, error)
	InventoryPathsFromProject(ctx context.Context, namespace, project string) ([]string, error)
	GetInventoryByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Inventory, error)
	DefinitionsUsingInventory(ctx context.Context, namespace, name string) ([]string, error)
	GetByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Definition, error)
}

// Inventories re-applies the templates whose inventory a sync has changed.
//
// A job mounts its inventory from the immutable ConfigMap krow wrote at its last apply, and the
// NetworkPolicy admits the hosts of that same list: the two move together or the play times out
// against a host the policy never heard of. So a sync that changes a repository's inventory file is
// followed by an apply of every template using it, as a repository save is (Follower). Jobs never wait
// for it: until the apply, they run against the list of the previous one.
type Inventories struct {
	Store   InventoryStore
	Applier port.Applier
	Logger  *slog.Logger
	// Sync starts a sync of a repository when one is due (apply.RepoSyncer.Sync without force). Called
	// when a sync lands without a file an inventory now asks for: the inventory was saved while that
	// sync was running, so it was not asked for, and nothing else would ask again. Nil asks nobody.
	Sync func(ctx context.Context, namespace, project string)
}

// Changed is called with a repository's sync state before and after a sync rewrote its ConfigMap
// (before is the zero State for a first sync). It re-applies the templates of every inventory of that
// repository whose file changed, and returns their names.
func (f Inventories) Changed(ctx context.Context, namespace, project string, before, after repovars.State) ([]string, error) {
	names, err := f.Store.InventoriesFromProject(ctx, namespace, project)
	if err != nil {
		return nil, err
	}
	var applied []string
	var errs []error
	for _, name := range names {
		inv, err := f.Store.GetInventoryByName(ctx, namespace, name, model.AllOrganisations())
		if err != nil {
			errs = append(errs, fmt.Errorf("read inventory %s: %w", name, err))
			continue
		}
		if inv.Spec.Source == nil || !inventoryChanged(before, after, inv.Spec.Source.Path) {
			continue
		}
		users, err := f.Store.DefinitionsUsingInventory(ctx, namespace, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("list the templates using inventory %s: %w", name, err))
			continue
		}
		for _, u := range users {
			d, err := f.Store.GetByName(ctx, namespace, u, model.AllOrganisations())
			if err != nil {
				errs = append(errs, fmt.Errorf("read template %s: %w", u, err))
				continue
			}
			if f.Applier == nil {
				continue
			}
			if _, err := f.Applier.Apply(ctx, d); err != nil && !errors.Is(err, port.ErrClusterUnavailable) {
				errs = append(errs, fmt.Errorf("re-apply template %s for inventory %s: %w", u, name, err))
				continue
			}
			applied = append(applied, u)
		}
	}
	// A follow-up, never a loop: the collector records every path it is given, unusable ones with their
	// error, so the next sync's snapshot has them all and this does not fire again.
	if f.Sync != nil {
		if paths, err := f.Store.InventoryPathsFromProject(ctx, namespace, project); err != nil {
			errs = append(errs, err)
		} else if !after.HasInventories(paths) {
			f.Sync(ctx, namespace, project)
		}
	}
	if len(applied) > 0 && f.Logger != nil {
		f.Logger.Info("re-applied the templates of a synced inventory", "project", project, "templates", applied)
	}
	return applied, errors.Join(errs...)
}

// inventoryChanged reports whether the sync changed what a job would be given for path: the file, its
// kind, or whether it could be used at all.
func inventoryChanged(before, after repovars.State, path string) bool {
	b, _, bok := before.Inventory(path)
	a, _, aok := after.Inventory(path)
	if !aok {
		return false
	}
	return !bok || a.File != b.File || a.YAML != b.YAML || a.Error != b.Error
}
