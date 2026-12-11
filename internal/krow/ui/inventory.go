package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The Inventories screen: the fleet a play runs against, and the host keys that verify it.
//
// The third library screen, and the only one whose content krow can read back — which is the whole
// reason it exists. A repository is a URL, a credential is a pointer to material nobody can look at
// again, and an inventory is two files that are both public: a list of machines and the keys those
// machines present on connect. That difference is what this screen is built around, and what makes
// **Scan hosts** here a different control from the one it replaces.
//
// On the credential form, scanning had to ask which hosts to scan — the credential does not know.
// The answer had to be typed a second time, and typing it a second time is precisely how an entry
// ends up keyed on `edge-01` when the play connects to `10.42.7.11`: correct in every visible way,
// failing against every host, unexplainable from any screen because the file was in a Secret. Here
// the control asks nothing. The targets come from model.InventorySpec.ScanTargets, which is the same
// parser the NetworkPolicy stands on, so what is scanned is what is connected to by construction.

// InventoryView is the Inventories screen.
type InventoryView struct {
	Namespace  string
	Items      []InventoryRow
	Table      Table
	Form       InventoryForm
	Editing    *InventoryRow
	Notice     string
	NoticeKind string
	// CanScan offers the Scan hosts control. False when no scanner is wired, which is a supported
	// install and not a degraded one — the file is then pasted in, exactly as a known_hosts always
	// was. Said on the form rather than implied by a missing button.
	CanScan bool
	// Refused is the Inventory custom resources krow would not store. Above the table, for the
	// reason the other two screens put theirs there — and it matters most here: an inventory that
	// was refused is a fleet no play can name, and the symptom is a definition that will not save.
	Refused []RefusedRow
	Errors  map[string]string
	// Vars is what the repositories of the templates running against the inventory define for its
	// hosts. Nil on the list and the add form.
	Vars *InventoryVars
}

// InventoryRow is one inventory as the list shows it.
type InventoryRow struct {
	ID           string
	Name         string
	DisplayName  string
	Description  string
	Content      string
	KnownHosts   string
	Organisation string
	// ScannedAt is when the host keys were fetched, already formatted, or "" for never.
	ScannedAt string
	// Hosts is how many connection targets the file names, and Missing which of them no host key
	// speaks for.
	Hosts   []string
	Missing []string
	// Unreadable carries a parse failure instead of pretending the counts above mean anything. A
	// row that cannot be parsed must not render as a row with zero hosts — that is the same rule
	// the overview screen keeps about figures that cannot be computed.
	Unreadable string
	// UsedBy names the definitions that run against this *and that the reader may see*; UsedByHidden
	// counts the rest (audit SEC-32: an unowned inventory used to print other organisations' job
	// names to any viewer). Deleting is refused while either is non-zero — see deleteInventory for why
	// this one refuses where the repository screen only warns.
	UsedBy       []string
	UsedByHidden int
	UsedByErr    bool
	// ManagedBy names the Inventory custom resource that declares this fleet, or "" for one
	// registered on the screen. Shown as a badge, for the reason the definitions list shows one: a
	// row the list describes as ordinary, whose Edit leads to a form with no Save and no
	// explanation, is the report that badge answers one page earlier.
	ManagedBy string
	// Source is where a repository-sourced inventory's hosts come from; nil for one holding its own.
	Source *InventorySourceRow
	// Pending is a sourced inventory no sync has read yet: no hosts to count, and nothing wrong either.
	Pending bool
}

// Coverage is the sentence the row and the form both show about host keys.
//
// Three states and not two, and the third is the one worth having: never scanned is different from
// scanned and incomplete, because the remedy differs — press the button, versus find out why that
// host did not answer.
func (r InventoryRow) Coverage() string {
	switch {
	case r.Pending:
		return "Not synced"
	case r.Unreadable != "":
		return "This inventory cannot be read, so krow cannot say which hosts it names: " + r.Unreadable
	case strings.TrimSpace(r.KnownHosts) == "":
		return "No host keys. A play with host key checking on — which is Ansible's default here — " +
			"fails against every host in this list until they are scanned."
	case len(r.Missing) > 0:
		return fmt.Sprintf("Host keys for %d of %d hosts. Nothing in the file speaks for %s, "+
			"so a play would fail on %s.",
			len(r.Hosts)-len(r.Missing), len(r.Hosts), humanList(r.Missing),
			plural(len(r.Missing), "it", "them"))
	default:
		return fmt.Sprintf("Host keys for all %d hosts.", len(r.Hosts))
	}
}

// Covered reports whether every host has a key, for the row's colour.
func (r InventoryRow) Covered() bool {
	return !r.Pending && r.Unreadable == "" && strings.TrimSpace(r.KnownHosts) != "" && len(r.Missing) == 0
}

// InventoryForm is what the add and edit forms submit.
type InventoryForm struct {
	ID          string
	Name        string
	DisplayName string
	Description string
	Content     string
	KnownHosts  string
	// ReadOnly hides the Save button, and ReadOnlyReason says where to make the change instead. A
	// form with no Save and no reason is the dead end this pair exists to remove.
	ReadOnly       bool
	ReadOnlyReason string
	// GitOps says the reason is a custom resource declaring the inventory, which renders as a badge
	// carrying the reason as its tooltip. Without it the reason is a failure (the row could not be
	// read back) and renders as the one line a failure gets.
	GitOps bool
	// SourceProject and SourcePath take the hosts from a file in a library repository instead of
	// Content (model.InventorySource); Projects is what the picker offers.
	SourceProject string
	SourcePath    string
	Projects      []string
}

func (v InventoryView) Err(field string) string { return v.Errors[field] }

// inventories renders the list.
func (s *Server) inventories(w http.ResponseWriter, r *http.Request) {
	view, err := s.inventoryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.Notice, view.NoticeKind = outcomeNotice(r.URL.Query())
	view.Table = newTable("/inventories", r.URL.Query(), inventoryColumns)
	sortInventories(view.Items, view.Table.Sort)
	s.render(w, r, NextInventoriesPage(s.nav(r, "Inventories", "inventories"), view))
}

func (s *Server) newInventory(w http.ResponseWriter, r *http.Request) {
	view, err := s.inventoryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.Notice, view.NoticeKind = outcomeNotice(r.URL.Query())
	view.Form.Projects = s.projectNames(r)
	s.render(w, r, NextNewInventoryPage(s.nav(r, "Add an inventory", "inventories"), view))
}

func (s *Server) inventoryView(r *http.Request) (InventoryView, error) {
	ctx := r.Context()
	ns := s.DefaultNamespace

	items, err := s.Defs.ListInventories(ctx, ns, s.scope(r))
	if err != nil {
		return InventoryView{}, err
	}
	view := InventoryView{Namespace: ns, CanScan: s.HostKeys != nil}
	view.Refused = s.refusedRows(s.InventoryRefusals)
	for _, inv := range items {
		view.Items = append(view.Items, s.inventoryRow(r, inv))
	}
	return view, nil
}

func (s *Server) inventoryRow(r *http.Request, inv model.Inventory) InventoryRow {
	inv, source := s.resolvedInventory(r, inv)
	row := InventoryRow{
		Source: source,
		ID:     inv.UID, Name: inv.Name,
		DisplayName:  inv.Spec.DisplayName,
		Description:  inv.Spec.Description,
		Content:      inv.Spec.Content,
		KnownHosts:   inv.Spec.KnownHosts,
		Organisation: inv.Organisation,
		ManagedBy:    inv.ManagedBy,
	}
	if inv.ScannedAt != nil {
		row.ScannedAt = inv.ScannedAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	hosts, err := model.InventoryHosts(inv.Spec.Content)
	switch {
	case err != nil:
		row.Unreadable = err.Error()
	case source != nil && !source.Synced:
		// No file to count yet: neither zero hosts nor a fault.
		row.Pending = true
	case source != nil && source.Error != "":
		// A file the sync could not use: the row must not read as a fleet of zero hosts.
		row.Unreadable = source.Error
	default:
		row.Hosts = hosts
		row.Missing, _ = model.HostsWithoutHostKey(hosts, model.KnownHostsPatterns([]byte(inv.Spec.KnownHosts)))
	}
	// Which jobs run against it, so the row can say what deleting it would break. Best effort — one
	// failing column must not take the screen down — but *reported* as unknown rather than as none,
	// because "nothing uses this" is exactly the sentence somebody deletes on.
	used, err := s.Defs.DefinitionsUsingInventory(r.Context(), inv.Namespace, inv.Name)
	if err != nil {
		row.UsedByErr = true
		s.Logger.Warn("count jobs using an inventory", "inventory", inv.Name, "err", err)
	} else if row.UsedBy, err = s.definitionsInScope(r, inv.Namespace, used); err != nil {
		row.UsedBy, row.UsedByErr = nil, true
		s.Logger.Warn("scope the jobs using an inventory", "inventory", inv.Name, "err", err)
	} else {
		row.UsedByHidden = len(used) - len(row.UsedBy)
	}
	return row
}

// InUse reports whether any job runs against the inventory, visible to the reader or not: what a
// delete control and the "nothing uses this" sentence have to answer.
func (r InventoryRow) InUse() bool { return len(r.UsedBy)+r.UsedByHidden > 0 }

// usedByTotal is every job using the inventory, for counting and sorting.
func (r InventoryRow) usedByTotal() int { return len(r.UsedBy) + r.UsedByHidden }

// createInventory registers one.
func (s *Server) createInventory(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	form := inventoryForm(r)

	// ownerOf consults no query on purpose — a transient read failure must never downgrade
	// ownership into '', which is a row nobody can see. See guard.go.
	owner, ok := s.ownerOf(r.PostForm.Get("organisation"))
	if !ok {
		s.renderInventoryForm(w, r, http.StatusUnprocessableEntity, form, map[string]string{
			"name": "there is no organisation to own this — create one first"})
		return
	}

	inv := model.Inventory{
		ObjectMeta: model.ObjectMeta{
			Name: form.Name, Namespace: s.DefaultNamespace, Organisation: owner,
		},
		Spec: model.InventorySpec{
			DisplayName: form.DisplayName,
			Description: form.Description,
			// Normalised here and nowhere downstream. A browser posts CRLF for every newline in a
			// textarea, and a `\r` in an inventory is not cosmetic: `ansible_connection=local\r` is
			// not the `local` plugin, and a `\r` inside a known_hosts line lands in the base64 blob
			// so the entry matches no host. Both were shipped once. This is the one boundary the
			// bytes cross, which is where they have to be right.
			Content:    normaliseLines(form.Content),
			KnownHosts: normaliseLines(form.KnownHosts),
		},
	}
	source, srcErrs := s.inventorySource(r, form)
	if srcErrs != nil {
		s.renderInventoryForm(w, r, http.StatusUnprocessableEntity, form, srcErrs)
		return
	}
	inv.Spec.Source = source

	all := &model.ValidationError{Subject: "inventory"}
	if err := model.ValidateName(inv.Name, inv.Namespace); err != nil {
		merge(all, err)
	}
	if err := inv.Spec.Validate(); err != nil {
		merge(all, err)
	}
	if len(all.Errors) > 0 {
		s.renderInventoryForm(w, r, http.StatusUnprocessableEntity, form, fieldErrorMap(all))
		return
	}

	created, err := s.Defs.CreateInventory(r.Context(), inv)
	if err != nil {
		s.renderInventoryForm(w, r, http.StatusUnprocessableEntity, form, map[string]string{"name": err.Error()})
		return
	}
	s.syncInventorySource(r, created)
	http.Redirect(w, r, "/inventories?saved=inventory", http.StatusSeeOther)
}

// editInventory renders the edit form.
func (s *Server) editInventory(w http.ResponseWriter, r *http.Request) {
	inv, err := s.Defs.GetInventory(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.failInventoryLookup(w, r, err)
		return
	}
	view, err := s.inventoryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	row := s.inventoryRow(r, inv)
	view.Editing = &row
	view.Form = InventoryForm{
		ID: inv.UID, Name: inv.Name, DisplayName: inv.Spec.DisplayName,
		Description: inv.Spec.Description, Content: inv.Spec.Content,
		KnownHosts: inv.Spec.KnownHosts, Projects: s.projectNames(r),
	}
	if src := inv.Spec.Source; src != nil {
		view.Form.SourceProject, view.Form.SourcePath = src.Project, src.Path
	}
	s.noticeForInventoryForm(&view.Form, inv)
	if vars, err := s.inventoryVars(r, inv); err != nil {
		s.Logger.Warn("read the repository variables of an inventory", "inventory", inv.Name, "err", err)
	} else {
		view.Vars = &vars
	}
	s.render(w, r, NextEditInventoryPage(s.nav(r, "Edit "+inv.Name, "inventories"), view))
}

// updateInventory rewrites the host list and the host keys. Never the name, the namespace or the
// organisation — the three columns UpdateInventory's UPDATE does not mention.
//
// Unlike a repository edit, this reaches jobs that are already scheduled: a definition names an
// inventory rather than copying it. That is the trade, and the form says so above the fields rather
// than leaving somebody to discover it.
func (s *Server) updateInventory(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	inv, err := s.Defs.GetInventory(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.failInventoryLookup(w, r, err)
		return
	}
	// A fleet a custom resource declares is changed in git. Refused rather than saved-and-reverted: the
	// next reconcile would put the git-declared host list back and the edit would disappear with
	// nothing saying why — and for an inventory that means a play silently running against
	// yesterday's machines.
	if editable, why := s.editableManagedInventory(inv); !editable {
		s.redirectTo(w, r, "/inventories", "inventory", why+" Nothing was changed.")
		return
	}

	form := inventoryForm(r)
	form.ID, form.Name = inv.UID, inv.Name

	inv.Spec.DisplayName = form.DisplayName
	inv.Spec.Description = form.Description
	inv.Spec.Content = normaliseLines(form.Content)
	inv.Spec.KnownHosts = normaliseLines(form.KnownHosts)
	source, srcErrs := s.inventorySource(r, form)
	if srcErrs != nil {
		s.renderInventoryForm(w, r, http.StatusUnprocessableEntity, form, srcErrs)
		return
	}
	inv.Spec.Source = source
	// A save that changes the host keys by hand is not a scan, so the timestamp is cleared rather
	// than left saying they were fetched at a moment that no longer describes this file. "Pasted"
	// and "scanned three weeks ago" must not look alike.
	if r.PostForm.Get("scanned") != "1" {
		inv.ScannedAt = nil
	}

	if err := inv.Spec.Validate(); err != nil {
		all := &model.ValidationError{Subject: "inventory"}
		merge(all, err)
		s.renderInventoryForm(w, r, http.StatusUnprocessableEntity, form, fieldErrorMap(all))
		return
	}
	if err := s.Defs.UpdateInventory(r.Context(), inv); err != nil {
		s.renderInventoryForm(w, r, http.StatusUnprocessableEntity, form, map[string]string{"content": err.Error()})
		return
	}
	s.syncInventorySource(r, inv)
	http.Redirect(w, r, "/inventories?saved=inventory-updated", http.StatusSeeOther)
}

// deleteInventory removes one, and refuses while a definition still names it.
//
// This refuses where the repository screen only warns, and the difference is not a matter of taste.
// A definition *copies* a repository's URL when it is saved, so deleting the repository breaks
// nothing that already exists. A definition *references* an inventory, so deleting it leaves a job
// with no host list — and ansible-playbook with no inventory does not fail. It runs against an
// implicit localhost and reports success having touched nothing, which is the single worst outcome
// this product can produce: a green run that did not do the thing.
func (s *Server) deleteInventory(w http.ResponseWriter, r *http.Request) {
	inv, err := s.Defs.GetInventory(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.failInventoryLookup(w, r, err)
		return
	}
	// A fleet git declares is removed in git: forgetting only the row would be undone by the next pass.
	if editable, why := s.editableManagedInventory(inv); !editable {
		s.redirectTo(w, r, "/inventories", "inventory", why)
		return
	}
	used, err := s.Defs.DefinitionsUsingInventory(r.Context(), inv.Namespace, inv.Name)
	if err != nil {
		// Could not check is not permission to proceed. The whole point of the refusal is the list,
		// and deleting on a failed read would be deciding the question by not asking it.
		s.redirectTo(w, r, "/inventories", "inventory", fmt.Sprintf(
			"%s was not deleted: krow could not check which jobs run against it (%v). Try again.",
			inv.Name, err))
		return
	}
	if len(used) > 0 {
		visible, err := s.definitionsInScope(r, inv.Namespace, used)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.redirectTo(w, r, "/inventories", "inventory", fmt.Sprintf(
			"%s was not deleted: %s still %s it (%s). A job whose inventory is missing does not "+
				"fail — ansible runs against an implicit localhost and reports success having touched "+
				"nothing — so point those jobs somewhere else first.",
			inv.Name, plural(len(used), "one job", fmt.Sprintf("%d jobs", len(used))),
			plural(len(used), "runs against", "run against"), describeUsers(visible, len(used))))
		return
	}
	if !s.confirmByName(w, r, "POST /inventories/{id}/delete", inv.Name, "") {
		return
	}
	if err := s.Defs.DeleteInventory(r.Context(), inv.UID); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/inventories?saved=inventory-deleted", http.StatusSeeOther)
}

// renderInventoryForm re-renders the form with what was typed and why it was refused.
//
// `status` is a parameter rather than a constant because the two refusals are not the same kind of
// thing and must not answer alike: 422 is "fix what you typed", 502 is "fix the cluster and submit
// this again unchanged". It used to be 422 always, so an RBAC denial or a missing CRD arrived as
// though the author had chosen a bad name — the runtime form has distinguished them since it
// shipped, and this one had not.
func (s *Server) renderInventoryForm(w http.ResponseWriter, r *http.Request, status int, form InventoryForm, errs map[string]string) {
	view, err := s.inventoryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.Form = form
	view.Form.Projects = s.projectNames(r)
	view.Errors = errs
	// A refused save re-renders the form, so the notice has to be put back — and from the *stored*
	// row, never from the body, which is the rule the definition form's hook block records. A form
	// with no id has no row to read: it is the add form, and has nothing to say.
	//
	// **A failed read is treated as read-only, not as editable.** It used to be ignored, which meant
	// a transient database error dropped the banner *and* rendered the Save button over a fleet a
	// custom resource declares — a control that silently stops applying is one somebody believes is
	// protecting them, which is the rule the scan control's `hx-params` already carries.
	switch {
	case form.ID == "":
	default:
		inv, rerr := s.Defs.GetInventory(r.Context(), form.ID, s.scope(r))
		if rerr != nil {
			view.Form.ReadOnly = true
			view.Form.ReadOnlyReason = "krow could not read this inventory back, so it cannot say " +
				"whether a custom resource declares it. Saving is refused until it can: reload the " +
				"page. Nothing was changed."
			break
		}
		s.noticeForInventoryForm(&view.Form, inv)
	}
	w.WriteHeader(status)
	switch {
	case form.ID != "":
		s.render(w, r, NextEditInventoryPage(s.nav(r, "Edit "+form.Name, "inventories"), view))
	default:
		s.render(w, r, NextNewInventoryPage(s.nav(r, "Add an inventory", "inventories"), view))
	}
}

// noticeForInventoryForm fills in the three mutually exclusive things a form can say about custom
// resources: this one is read-only and here is where to change it, this one is declared by a
// resource that a save will rewrite, or a save here will create one.
//
// One helper because the edit handler and the refusal path both need it, and two copies would let
// them disagree — which on this screen means one of them showing a Save button the other hides.
func (s *Server) noticeForInventoryForm(form *InventoryForm, inv model.Inventory) {
	switch editable, why := s.editableManagedInventory(inv); {
	case !editable:
		form.ReadOnly, form.ReadOnlyReason, form.GitOps = true, why, true
	}
}

func inventoryForm(r *http.Request) InventoryForm {
	return InventoryForm{
		Name:        strings.TrimSpace(r.PostForm.Get("name")),
		DisplayName: strings.TrimSpace(r.PostForm.Get("displayName")),
		Description: strings.TrimSpace(r.PostForm.Get("description")),
		Content:     r.PostForm.Get("content"),
		KnownHosts:  r.PostForm.Get("knownHosts"),
		// Both or neither: a path with no repository is ignored, as Content is with one.
		SourceProject: strings.TrimSpace(r.PostForm.Get("sourceProject")),
		SourcePath:    strings.TrimSpace(r.PostForm.Get("sourcePath")),
	}
}

// normaliseLines turns a browser's CRLF into LF and ensures a trailing newline on a non-empty file.
//
// The HTML form-submission algorithm normalises every newline in a textarea to CRLF, verified
// against Chrome. That cost this product two separate bugs — a known_hosts whose `\r` landed inside
// the base64 blob so no entry matched any host, and an inventory whose `ansible_connection=local\r`
// was not the `local` plugin — and both were invisible, the first because krow could not read the
// file back and the second because it merely made a play slow. Doing it here, at the one boundary
// the bytes cross, is the lesson from both.
func normaliseLines(s string) string {
	// A box holding only whitespace is an empty box. Returning the whitespace would make "no host
	// keys" and "a file of three blank lines" two states that look identical on every screen and
	// behave differently in the emitter — one mounts a second ConfigMap key, the other does not.
	if strings.TrimSpace(s) == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimRight(s, "\n") + "\n"
}

// InventoryScanView is the host-keys half of the form, rendered on its own.
//
// Its own swap target because it is the one part of this form that something other than the person
// typing may write: a scan replaces this block with the same block, textarea filled and fingerprints
// above it. No JavaScript reaches into a textarea; the server renders the box with the lines already
// in it, and nothing is stored until the form itself is submitted.
//
// The confirmation is the point of the layout and not decoration. A scan trusts whatever answered
// the lookup, exactly as `ssh-keyscan` at a terminal does; showing the fingerprints and asking is
// what turns that into a decision somebody made rather than one the product made for them.
type InventoryScanView struct {
	CanScan bool
	// Content is what the known_hosts textarea holds.
	Content string
	// Targets is what the scan aimed at, taken from the inventory in the form and never from an
	// input of its own. Shown because "which hosts is this about to dial" is a question worth being
	// able to answer before pressing the button, not after.
	Targets []string
	Results []port.HostKeys
	// Scanned distinguishes "no scan has run" from "a scan found nothing".
	Scanned bool
	Refused string
	// Scanned host keys came from krow rather than a paste, which the form carries back so a save
	// can record it. See updateInventory.
	FromScan bool
}

// Failed reports whether any host produced nothing, which decides whether the sentence explaining
// why that matters is worth the space.
func (v InventoryScanView) Failed() bool {
	for _, r := range v.Results {
		if r.Err != "" {
			return true
		}
	}
	return false
}

// inventoryKeyscan fetches the host keys for the inventory currently in the form.
//
// It takes no host list. That is the entire improvement over the control it replaces: the targets
// come from the inventory content posted alongside, through model.InventorySpec.ScanTargets, which
// is the same parser that decides what the NetworkPolicy admits and what ansible connects to. An
// entry keyed on a name nobody looks up is not something a person can get wrong here, because
// nobody types the name twice.
//
// Stores nothing. What comes back is markup holding candidate lines and their fingerprints; the
// inventory is written when the form is submitted.
func (s *Server) inventoryKeyscan(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	view := InventoryScanView{
		CanScan: true, Scanned: true,
		Content: r.PostForm.Get("knownHosts"),
	}
	if s.HostKeys == nil {
		// Reachable only by a hand-made request — the control is not rendered without a scanner —
		// so this refuses rather than crashing, and says which install state it is in.
		view.Refused = "This instance has no host key scanner wired, so it cannot scan. Paste the " +
			"output of `ssh-keyscan` instead."
		s.render(w, r, inventoryScanComponent(r, view))
		return
	}

	spec := model.InventorySpec{Content: normaliseLines(r.PostForm.Get("content"))}
	// A repository-sourced inventory scans the hosts its last sync read, not the textarea, which it
	// ignores. Read from the stored row, never from the body, so a request cannot point the scan at a
	// source the inventory does not have.
	if id := r.PostForm.Get("inventoryId"); id != "" {
		if inv, err := s.Defs.GetInventory(r.Context(), id, s.scope(r)); err == nil && inv.Spec.Source != nil {
			resolved, _ := s.resolvedInventory(r, inv)
			spec = resolved.Spec
		}
	}
	targets, err := spec.ScanTargets()
	switch {
	case err != nil:
		view.Refused = "The inventory cannot be read, so there is nothing to scan: " + err.Error()
		s.render(w, r, inventoryScanComponent(r, view))
		return
	case len(targets) == 0:
		view.Refused = "This inventory names no host to scan. Write the host list first — the scan " +
			"reads it, which is what keeps every entry keyed on the address the play connects to."
		s.render(w, r, inventoryScanComponent(r, view))
		return
	}
	view.Targets = targets

	results, err := s.HostKeys.Scan(r.Context(), targets)
	if err != nil {
		// A refusal of the whole request — too many hosts, most likely. Per-host failures come back
		// inside results with their own message; see port.HostKeyScanner.
		view.Refused = err.Error()
		s.render(w, r, inventoryScanComponent(r, view))
		return
	}
	view.Results = results

	// Merged with what is already in the box rather than replacing it, and de-duplicated, because a
	// second scan after adding one host must not discard the keys of the hosts that did answer the
	// first time — nor silently drop a line somebody pasted by hand for a host krow cannot reach.
	var lines []string
	seen := map[string]bool{}
	add := func(line string) {
		line = strings.TrimSpace(line)
		if line != "" && !seen[line] {
			seen[line] = true
			lines = append(lines, line)
		}
	}
	for existing := range strings.SplitSeq(view.Content, "\n") {
		add(existing)
	}
	for _, res := range results {
		for _, k := range res.Keys {
			add(k.Line)
		}
	}
	if len(lines) > 0 {
		view.Content = strings.Join(lines, "\n") + "\n"
		view.FromScan = true
	}
	// The targets are named, not just counted. This is the one route that makes krow open outbound
	// connections to addresses out of a request, so the log line is its audit record — an address is
	// not a secret, and "which hosts did somebody point this at" is a question an operator is
	// entitled to be able to answer afterwards.
	s.Logger.Info("scanned host keys for an inventory", "hosts", targets, "lines", len(lines))
	s.render(w, r, inventoryScanComponent(r, view))
}

// inventoryOptions is the picker the authoring form offers, with the coverage of each.
//
// The label carries the coverage rather than leaving it to a separate check, because the moment
// somebody chooses an inventory is the moment the information is worth something — telling them
// afterwards, on save, is telling them once they have stopped thinking about it.
func (s *Server) inventoryOptions(r *http.Request) ([]InventoryOption, error) {
	// A Server with no store renders an empty picker rather than panicking. That is not a
	// production state — the composition root always wires one — but it is the shape of half the
	// form tests, which build the smallest Server the thing under test needs. A picker that
	// requires a database to *not crash* would make every one of them carry a store.
	if s.Defs == nil {
		return nil, nil
	}
	items, err := s.Defs.ListInventories(r.Context(), s.DefaultNamespace, s.scope(r))
	if err != nil {
		return nil, err
	}
	var out []InventoryOption
	for _, inv := range items {
		label := firstNonEmpty(inv.Spec.DisplayName, inv.Name)
		inv, _ = s.resolvedInventory(r, inv)
		hosts, herr := model.InventoryHosts(inv.Spec.Content)
		switch {
		case herr != nil:
			label += " (cannot be read)"
		case strings.TrimSpace(inv.Spec.KnownHosts) == "":
			label += fmt.Sprintf(" (%d hosts, no host keys)", len(hosts))
		default:
			missing, _ := model.HostsWithoutHostKey(hosts,
				model.KnownHostsPatterns([]byte(inv.Spec.KnownHosts)))
			if len(missing) > 0 {
				label += fmt.Sprintf(" (%d hosts, %d without a host key)", len(hosts), len(missing))
			} else {
				label += fmt.Sprintf(" (%d hosts)", len(hosts))
			}
		}
		out = append(out, InventoryOption{Name: inv.Name, Label: label})
	}
	return out, nil
}

// InventoryOption is one entry in the authoring form's picker.
type InventoryOption struct {
	Name  string
	Label string
}

// resolveInventoryForSave looks up the inventory a definition names, for the save checks.
//
// Returns the zero value and no error when the definition names none, which is every non-Ansible
// job. A named inventory that does not exist is a field error and not a 500: it is what a stale
// bookmark, a CR written by hand, or a deleted inventory produces.
func (s *Server) resolveInventoryForSave(ctx context.Context, ref string, scope model.Scope) (model.Inventory, *model.FieldError) {
	if ref == "" {
		return model.Inventory{}, nil
	}
	inv, err := s.Defs.GetInventoryByName(ctx, s.DefaultNamespace, ref, scope)
	if err != nil {
		if errors.Is(err, port.ErrNotFound) {
			return model.Inventory{}, &model.FieldError{
				Field: "inventoryRef",
				Message: fmt.Sprintf("no inventory named %q is registered. Add it on the "+
					"Inventories screen — a job cannot carry its own host list any more, which is "+
					"what lets one fleet be scanned and corrected in one place.", ref),
			}
		}
		return model.Inventory{}, &model.FieldError{
			Field: "inventoryRef", Message: err.Error(),
		}
	}
	return inv, nil
}

// fieldErrorMap flattens a ValidationError for the form, which shows one message per field.
//
// First message per field wins. Two errors on one input can only render as one line, and the first
// is the one the validator considered most fundamental — a name that is empty is reported before a
// name that is too long.
func fieldErrorMap(v *model.ValidationError) map[string]string {
	out := make(map[string]string, len(v.Errors))
	for _, e := range v.Errors {
		if _, seen := out[e.Field]; !seen {
			out[e.Field] = e.Message
		}
	}
	return out
}

// failInventoryLookup answers a missing or invisible inventory as 404 and anything else as 500.
//
// Invisible reads as not-found, which is the rule every scoped read in the product keeps: a
// "forbidden" would confirm that something exists to the one person the scope is keeping out.
func (s *Server) failInventoryLookup(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, port.ErrNotFound) {
		http.Error(w, "No such inventory.", http.StatusNotFound)
		return
	}
	s.fail(w, r, err)
}

// inventoryTitle is the display name where there is one, the name otherwise.
func inventoryTitle(r InventoryRow) string { return firstNonEmpty(r.DisplayName, r.Name) }

// hostCount renders the number of connection targets, never a bare zero for a file that could not
// be read — Unreadable is checked by the caller, and the two must not look alike.
func hostCount(r InventoryRow) string {
	return fmt.Sprintf("%d %s", len(r.Hosts), plural(len(r.Hosts), "host", "hosts"))
}

// usedByLabel names the jobs rather than counting them, up to a point.
//
// A count is what somebody has to go and look up; a name is what they act on. Past a few the list
// stops being readable and the count is the honest summary.
func usedByLabel(r InventoryRow) string {
	if r.usedByTotal() > 3 {
		return fmt.Sprintf("%d jobs", r.usedByTotal())
	}
	return describeUsers(r.UsedBy, r.usedByTotal())
}

// editReachesJobs is the warning above the edit form.
//
// Present because this is the one library edit that changes what is already running. A repository
// edit cannot: a definition copied its values when it was saved. An inventory is referenced, which
// is deliberate — one fleet list serving fifty jobs is the point — and the cost of that choice is a
// sentence here rather than a surprise later.
func editReachesJobs(r InventoryRow) string {
	return fmt.Sprintf(
		"%s %s against this inventory (%s). Unlike a repository, a job does not copy it — so a host "+
			"added or removed here changes what those jobs connect to at their next run, with no "+
			"save on their side.",
		plural(r.usedByTotal(), "One job runs", fmt.Sprintf("%d jobs run", r.usedByTotal())),
		"", describeUsers(r.UsedBy, r.usedByTotal()))
}
