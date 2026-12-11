package ui

import "krow/internal/krow/model"

// A repository or an inventory a custom resource declares is read-only on every screen.
//
// git (Argo CD, kubectl) owns the object and krow owns nothing but its status, so a save here would be
// reverted by the next reconcile with nothing saying why. The screens used to be able to write the
// custom resources themselves (--crd-authoring); that second writer was removed, because two writers
// for one object is a fight krow could not detect — an Argo tracking annotation is a convention, not
// an API. A repository or an inventory created on a screen stays editable there, and one declared in
// git is changed in git.
//
// Job templates are not in this rule any more: since 2026-11-17 they are authored on the screen only,
// and no custom resource declares one.

// managedSubject names the kind of object a read-only reason is about.
type managedSubject struct {
	Kind     string // "Project"
	Singular string // "This repository"
}

var (
	projectSubject   = managedSubject{"Project", "This repository"}
	inventorySubject = managedSubject{"Inventory", "This inventory"}
)

// managedEditability answers, for any object, whether the screen may edit it and if not why not — in
// words that name where to make the change instead.
func managedEditability(managedBy string, sub managedSubject) (bool, string) {
	if managedBy == "" {
		return true, ""
	}
	return false, sub.Singular + " is declared by the " + sub.Kind + " custom resource " +
		managedBy + ". Change it there: a save here would be reverted by the next reconcile."
}

func (s *Server) editableManagedProject(p model.Project) (bool, string) {
	return managedEditability(p.ManagedBy, projectSubject)
}

func (s *Server) editableManagedInventory(inv model.Inventory) (bool, string) {
	return managedEditability(inv.ManagedBy, inventorySubject)
}
