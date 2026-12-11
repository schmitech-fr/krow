package ui

import (
	"errors"
	"fmt"
	"net/http"
	"slices"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// setNotify changes who is told about a job's runs, from its Notifications tab.
//
// The same two fields the edit form carries, and the same rules: the target is one of the names the
// instance configured — offered as a picker, and checked here because a POST can name anything — and a
// job git declares is changed in git. The URL is never a field anywhere: it is a credential, and lives
// in the instance's environment (see cmd/krow/notify.go and the chart's notify.targets).
func (s *Server) setNotify(w http.ResponseWriter, r *http.Request) {
	d, err := s.Defs.Get(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	back := jobHere(r) + "?tab=" + tabNotifications
	when := model.NotifyWhen(r.PostFormValue("notifyWhen"))
	if !when.Valid() {
		s.redirectTo(w, r, back, "notify", fmt.Sprintf("%q is not a choice for when to notify.", string(when)))
		return
	}
	target := r.PostFormValue("notifyTarget")
	if when != model.NotifyNever {
		if s.Notifier == nil || !s.Notifier.Has(target) {
			s.redirectTo(w, r, back, "notify", fmt.Sprintf("%q is not a notification target this instance "+
				"has. An operator configures targets in the chart's notify.targets.", target))
			return
		}
	} else {
		target = ""
	}
	// The default target is stored as empty, the way the edit form stores it, so the two ways of saving
	// the same choice produce the same spec — and the same hash.
	if target == model.DefaultNotifyTarget {
		target = ""
	}
	spec := d.Spec
	spec.Notify = model.NotifySpec{When: when, Target: target}
	if spec.Notify == d.Spec.Notify {
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	updated, err := s.Defs.Update(r.Context(), d.UID, spec, d.Generation)
	if errors.Is(err, port.ErrConflict) {
		s.redirectTo(w, r, back, "notify", "Somebody else changed this job while you were looking "+
			"at it, so nothing was applied. Reload to see the current version and try again.")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Re-applied like any other save: the notification policy is part of the spec, and the spec hash on
	// the cluster's objects would otherwise read as drift.
	s.applyAfterSave(r, updated)
	http.Redirect(w, r, back+"&saved=notify", http.StatusSeeOther)
}

// notifyChoices is what the tab's form offers: every "when", and the configured targets by name.
func (s *Server) notifyChoices() ([]model.NotifyWhen, []string) {
	var targets []string
	if s.Notifier != nil {
		targets = s.Notifier.Names()
		slices.Sort(targets)
	}
	return model.NotifyWhens(), targets
}
