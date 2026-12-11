package ui

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"krow/internal/krow/apply"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/repovars"
)

// What a repository defines for the machines of an inventory — host_vars and group_vars — read from
// the ConfigMap the repository's sync Job writes. krow never clones for this: see package repovars
// and emit.RepoSyncJob. Read-only; the repository is where these change.

// RepoSyncer starts a repository's sync Job and reports on it. apply.RepoSyncer in production.
type RepoSyncer interface {
	Sync(ctx context.Context, p model.Project, force bool) (bool, error)
	Running(ctx context.Context, p model.Project) (bool, error)
	LastFailed(ctx context.Context, p model.Project) (bool, error)
}

// RepoVarsReader reads a repository's variables ConfigMap. repovars.Reader in production.
type RepoVarsReader interface {
	Read(ctx context.Context, namespace, project string) (repovars.State, error)
}

// SyncState is one repository's variables, as a badge: the state and the facts behind it.
type SyncState struct {
	Project   string
	ProjectID string
	State     repovars.State
	Running   bool
	Failed    bool
	// Stale is variables taken at another revision or URL than the repository now has.
	Stale bool
	Err   string
}

// Badge is the one word the state comes down to, and its tone.
func (s SyncState) Badge() (string, string) {
	switch {
	case s.Err != "":
		return "unreadable", "fail"
	case s.Running:
		return "syncing", "info"
	case s.Failed:
		return "sync failed", "fail"
	case !s.State.Synced:
		return "not synced", "muted"
	case s.State.TooLarge > 0:
		return "too large", "fail"
	case s.Stale:
		return "out of date", "warn"
	}
	return shortRev(firstNonEmpty(s.State.Meta.Commit, s.State.Meta.Revision)), "ok"
}

// Tip is the badge's tooltip: where the variables came from, or why there are none.
func (s SyncState) Tip() string {
	switch {
	case s.Err != "":
		return s.Err
	case s.State.TooLarge > 0:
		return humanBytes(int64(s.State.TooLarge)) + " > " + humanBytes(repovars.MaxBytes)
	case !s.State.Synced:
		return ""
	}
	parts := []string{s.State.Meta.Revision}
	if s.State.Meta.Commit != "" {
		parts = append(parts, s.State.Meta.Commit)
	}
	if !s.State.SyncedAt.IsZero() {
		parts = append(parts, s.State.SyncedAt.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return strings.Join(parts, " · ")
}

// VarSource is one place a host's variables come from: a repository, and the playbook directory a
// template running against the inventory reads them beside.
type VarSource struct {
	Sync SyncState
	Dir  string
	// Templates are the templates that read this source, by name.
	Templates []string
	// Overrides is variable -> the templates that set it as a parameter or an Ansible variable,
	// which `-e` passes above anything a repository defines.
	Overrides map[string][]string
}

// Label names the source: the repository, and the directory when it is not the root.
func (v VarSource) Label() string {
	if v.Dir == "" {
		return v.Sync.Project
	}
	return v.Sync.Project + " · " + v.Dir
}

// HostVar is one row of a host's table.
type HostVar struct {
	repovars.Effective
	OverriddenBy []string
}

// Origin is the row's tooltip: the file that wins, and the ones it shadows.
func (h HostVar) Origin() string {
	s := h.File
	if len(h.Shadowed) > 0 {
		s += " (over " + strings.Join(h.Shadowed, ", ") + ")"
	}
	return s
}

// HostVarsView is the page of one machine of an inventory.
type HostVarsView struct {
	Inventory   string
	InventoryID string
	Host        string
	Groups      []string
	Sources     []HostSource
}

// HostSource is one source's table for the host.
type HostSource struct {
	VarSource
	Vars []HostVar
	// Files are the files that apply and name no variable it can show: vault-encrypted whole, or not
	// readable as variables.
	Files []repovars.File
}

// InventoryVars is the inventory page's card: one row per host, per source.
type InventoryVars struct {
	Sources []VarSource
	Hosts   []InventoryHostVars
}

// InventoryHostVars is one host's row on the inventory page.
type InventoryHostVars struct {
	Host  string
	Count int
	Vault int
}

// varSources finds where the inventory's hosts get repository variables from: every template the
// reader may see that runs against it from a library repository, grouped by repository and playbook
// directory.
func (s *Server) varSources(r *http.Request, inv model.Inventory) ([]VarSource, map[string]repovars.State, error) {
	used, err := s.Defs.DefinitionsUsingInventory(r.Context(), inv.Namespace, inv.Name)
	if err != nil {
		return nil, nil, err
	}
	scope := s.scope(r)
	byKey := map[string]*VarSource{}
	var keys []string
	for _, name := range used {
		d, err := s.Defs.GetByName(r.Context(), inv.Namespace, name, scope)
		if errors.Is(err, port.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		g := d.Spec.Code.Git
		if d.Spec.Code.Kind != model.CodeSourceGit || g == nil || g.ProjectRef == "" {
			continue
		}
		dir := repovars.PlaybookDir(g.Path, g.Entrypoint)
		key := g.ProjectRef + "\x00" + dir
		src := byKey[key]
		if src == nil {
			src = &VarSource{Sync: SyncState{Project: g.ProjectRef}, Dir: dir, Overrides: map[string][]string{}}
			byKey[key] = src
			keys = append(keys, key)
		}
		src.Templates = append(src.Templates, d.Name)
		for _, p := range d.Spec.Parameters {
			src.Overrides[p.Name] = append(src.Overrides[p.Name], d.Name)
		}
	}
	sort.Strings(keys)
	states := map[string]repovars.State{}
	var out []VarSource
	for _, k := range keys {
		src := byKey[k]
		src.Sync = s.syncState(r, inv.Namespace, src.Sync.Project)
		states[src.Sync.Project] = src.Sync.State
		out = append(out, *src)
	}
	return out, states, nil
}

// syncState reads one repository's variables and its sync Jobs. Errors become the badge rather than
// failing the page: the inventory's own facts are still worth showing.
func (s *Server) syncState(r *http.Request, namespace, project string) SyncState {
	st := SyncState{Project: project}
	p, err := s.Defs.GetProjectByName(r.Context(), namespace, project, s.scope(r))
	if err != nil {
		st.Err = err.Error()
		return st
	}
	st.ProjectID = p.UID
	if s.RepoVars != nil {
		if st.State, err = s.RepoVars.Read(r.Context(), p.Namespace, p.Name); err != nil {
			st.Err = err.Error()
			return st
		}
	}
	st.Stale = st.State.Stale(p.Spec.URL, p.Spec.DefaultRevision)
	if s.RepoSync != nil {
		st.Running, _ = s.RepoSync.Running(r.Context(), p)
		if !st.Running {
			st.Failed, _ = s.RepoSync.LastFailed(r.Context(), p)
		}
	}
	return st
}

// inventoryVars builds the inventory page's card.
func (s *Server) inventoryVars(r *http.Request, inv model.Inventory) (InventoryVars, error) {
	sources, states, err := s.varSources(r, inv)
	if err != nil {
		return InventoryVars{}, err
	}
	out := InventoryVars{Sources: sources}
	if len(sources) == 0 {
		return out, nil
	}
	inv, _ = s.resolvedInventory(r, inv)
	parsed := repovars.ParseInventory(inv.Spec.Content)
	for _, h := range parsed.Hosts {
		row := InventoryHostVars{Host: h}
		groups := parsed.GroupsOf(h)
		for _, src := range sources {
			for _, e := range states[src.Sync.Project].Snapshot.For(src.Dir, h, groups) {
				row.Count++
				if e.Vault {
					row.Vault++
				}
			}
		}
		out.Hosts = append(out.Hosts, row)
	}
	return out, nil
}

// hostVars is GET /inventories/{id}/hosts/{host}: one machine, every variable the repositories its
// templates run from define for it.
func (s *Server) hostVars(w http.ResponseWriter, r *http.Request) {
	inv, err := s.Defs.GetInventory(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.failInventoryLookup(w, r, err)
		return
	}
	host := r.PathValue("host")
	inv, _ = s.resolvedInventory(r, inv)
	parsed := repovars.ParseInventory(inv.Spec.Content)
	found := false
	for _, h := range parsed.Hosts {
		found = found || h == host
	}
	if !found {
		s.fail(w, r, port.ErrNotFound)
		return
	}
	sources, states, err := s.varSources(r, inv)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	groups := parsed.GroupsOf(host)
	view := HostVarsView{Inventory: inv.Name, InventoryID: inv.UID, Host: host, Groups: groups}
	for _, src := range sources {
		snap := states[src.Sync.Project].Snapshot
		hs := HostSource{VarSource: src}
		for _, e := range snap.For(src.Dir, host, groups) {
			hs.Vars = append(hs.Vars, HostVar{Effective: e, OverriddenBy: src.Overrides[e.Name]})
		}
		for _, f := range snap.Files(src.Dir, host, groups) {
			if f.Vault || f.Error != "" {
				hs.Files = append(hs.Files, f)
			}
		}
		view.Sources = append(view.Sources, hs)
	}
	s.render(w, r, NextHostVarsPage(s.nav(r, host, "inventories"), view))
}

// syncRepository is POST /repositories/{id}/sync: start a sync now, whatever is on file — the branch
// may have moved, and only a person knows it is worth looking again.
func (s *Server) syncRepository(w http.ResponseWriter, r *http.Request) {
	p, err := s.Defs.GetProject(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	back := "/repositories/" + url.PathEscape(p.UID)
	if s.RepoSync == nil {
		s.redirectTo(w, r, back, "repository", apply.ErrRepoSyncOff.Error())
		return
	}
	started, err := s.RepoSync.Sync(r.Context(), p, true)
	switch {
	case err != nil:
		s.redirectTo(w, r, back, "repository", err.Error())
	case !started:
		http.Redirect(w, r, back, http.StatusSeeOther)
	default:
		http.Redirect(w, r, back+"?saved=sync", http.StatusSeeOther)
	}
}

// syncProject starts a sync after a repository is saved, when its variables are not current. Best
// effort, as the mirror is: the repository is saved either way, and its page shows the badge.
func (s *Server) syncProject(r *http.Request, p model.Project) {
	if s.RepoSync == nil {
		return
	}
	started, err := s.RepoSync.Sync(r.Context(), p, false)
	switch {
	case err == nil && started:
		s.Logger.Info("started a repository sync", "project", p.Name, "revision", p.Spec.DefaultRevision)
	case errors.Is(err, port.ErrClusterUnavailable), errors.Is(err, apply.ErrRepoSyncOff):
	case err != nil:
		s.Logger.Error("start a repository sync", "project", p.Name, "err", err)
	}
}

func hostURL(inventoryID, host string) string {
	return "/inventories/" + url.PathEscape(inventoryID) + "/hosts/" + url.PathEscape(host)
}
