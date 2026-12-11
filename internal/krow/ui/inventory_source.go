package ui

import (
	"net/http"

	"krow/internal/krow/model"
	"krow/internal/krow/repovars"
)

// A repository-sourced inventory on the screens (model.InventorySource): its hosts are the file its
// repository's last sync read, so every screen that counts, scans or resolves hosts reads them through
// resolvedInventory, and the stored row's empty Content is never shown as an empty fleet.

// InventorySourceRow is where a sourced inventory's hosts come from, as its page shows it.
type InventorySourceRow struct {
	Project string
	Path    string
	Sync    SyncState
	// Synced is false until a sync has read the file; Error is why the last one could not use it.
	Synced bool
	Error  string
}

// Badge is the source's state in one word, and its tone.
func (s InventorySourceRow) Badge() (string, string) {
	switch {
	case s.Sync.Err != "":
		return "unreadable", "fail"
	case s.Error != "":
		return "file unusable", "fail"
	case !s.Synced && s.Sync.Running:
		return "syncing", "info"
	case !s.Synced:
		return "not synced", "muted"
	}
	return s.Sync.Badge()
}

// Tip is the badge's tooltip.
func (s InventorySourceRow) Tip() string {
	if s.Error != "" {
		return s.Error
	}
	return s.Sync.Tip()
}

// resolvedInventory fills a sourced inventory from its repository's sync, and says where it came from.
// An inventory holding its own list is returned unchanged with a nil source row.
func (s *Server) resolvedInventory(r *http.Request, inv model.Inventory) (model.Inventory, *InventorySourceRow) {
	src := inv.Spec.Source
	if src == nil {
		return inv, nil
	}
	row := &InventorySourceRow{Project: src.Project, Path: src.Path, Sync: s.syncState(r, inv.Namespace, src.Project)}
	inv.Spec = repovars.Resolve(inv.Spec, row.Sync.State)
	if inv.Spec.Synced != nil {
		row.Synced, row.Error = true, inv.Spec.Synced.Error
	}
	return inv, row
}

// projectNames is the repositories the reader may pick as an inventory's source.
func (s *Server) projectNames(r *http.Request) []string {
	if s.Defs == nil {
		return nil
	}
	ps, err := s.Defs.ListProjects(r.Context(), s.DefaultNamespace, s.scope(r))
	if err != nil {
		s.Logger.Warn("list repositories for an inventory source", "err", err)
		return nil
	}
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Name)
	}
	return out
}

// inventorySource reads the form's source, checking the repository is one the reader may see. A
// repository named that does not exist or is out of scope is refused on its field, like a template's.
func (s *Server) inventorySource(r *http.Request, form InventoryForm) (*model.InventorySource, map[string]string) {
	if form.SourceProject == "" {
		return nil, nil
	}
	if _, err := s.Defs.GetProjectByName(r.Context(), s.DefaultNamespace, form.SourceProject, s.scope(r)); err != nil {
		return nil, map[string]string{"source.project": "no repository named " + form.SourceProject + " in the library"}
	}
	return &model.InventorySource{Project: form.SourceProject, Path: form.SourcePath}, nil
}

// syncInventorySource starts a sync of the inventory's repository when its last one did not read the
// file — a new source, or a new path. Best effort, as a repository save's sync is.
func (s *Server) syncInventorySource(r *http.Request, inv model.Inventory) {
	if inv.Spec.Source == nil {
		return
	}
	p, err := s.Defs.GetProjectByName(r.Context(), inv.Namespace, inv.Spec.Source.Project, s.scope(r))
	if err != nil {
		return
	}
	s.syncProject(r, p)
}
