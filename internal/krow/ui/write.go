package ui

import (
	stdcontext "context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"krow/internal/krow/cronspec"
	"krow/internal/krow/emit"
	// Aliased because `forge` reads as a variable in the sentences below, where the word is used
	// for the forge's *name* ("GitHub"), not for the package.
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// This file is the authoring path: the only handlers that change anything.
//
// Two rules hold throughout. Validation happens in one place — model.Validate plus
// the two checks it structurally cannot make (does the catalog entry exist, does the
// cron expression parse) — and a rejected save re-renders the form with the user's
// own text, never a redirect that loses it.

// newDefinition serves the blank form, optionally with a repository pre-chosen — the
// ?project= form is what the Repositories screen's "Create a job" button links to.
// A ?runtime= pre-chooses a catalog runtime: the Runtimes screen's "Use this".
func (s *Server) newDefinition(w http.ResponseWriter, r *http.Request) {
	if name := r.URL.Query().Get("template"); name != "" {
		s.newDefinitionFromTemplate(w, r, name)
		return
	}
	lib, err := s.pickers(r.Context(), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := NewForm(s.DefaultNamespace, s.runtimeOptions(), lib)
	if from := r.URL.Query().Get("from"); from != "" {
		// Copy: the new-template form, filled from an existing one. Not a copy route that writes: the
		// copy needs a name of its own (a template's name cannot change once saved), and going through
		// this form means it is saved by the ordinary create, with every check the create makes.
		d, err := s.jobByRef(r.Context(), from, s.scope(r))
		if err != nil {
			s.fail(w, r, err)
			return
		}
		f = copyForm(d, s.runtimeOptions(), lib)
	} else if project := r.URL.Query().Get("project"); project != "" {
		f = FromProject(s.DefaultNamespace, s.runtimeOptions(), lib, project)
	}
	f.preselectRuntime(r.URL.Query().Get("runtime"))
	s.render(w, r, NextFormPage(s.nav(r, "New template", "definitions"), s.withOwnership(r, s.formOptions(f))))
}

func (s *Server) editDefinition(w http.ResponseWriter, r *http.Request) {
	d, err := s.Defs.Get(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	lib, err := s.pickers(r.Context(), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := FormOf(d, s.runtimeOptions(), lib)
	f.WithPreview(s.Now)
	// Read from the row, which is what makes the hook block on this page trustworthy.
	f.HookName = d.Name
	s.render(w, r, NextFormPage(s.nav(r, "Edit "+d.Name, "definitions"), s.withOwnership(r, s.formOptions(f))))
}

func (s *Server) createDefinition(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	lib, err := s.pickers(r.Context(), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := DecodeForm(r.PostForm, "/jobs", true, s.runtimeOptions(), lib)
	// Stamped, not submitted. The developer authoring a job never chooses a
	// namespace; the operator chose one when they deployed krow.
	f.Namespace = s.DefaultNamespace
	spec, verr := s.validate(r.Context(), f, "", s.scope(r))
	if verr != nil {
		s.rejectForm(w, r, f, verr)
		return
	}

	// The resolved owner replaces the submitted one, and never the other way round: with
	// authentication off there is no picker and no `organisation` field in the body, so what has to be
	// stored is the default organisation and not the empty string the form did not send.
	owner, verr := s.checkOwnership(r, f.Organisation)
	if verr != nil {
		s.rejectForm(w, r, f, verr)
		return
	}
	f.Organisation = owner

	d := model.Definition{Spec: spec}
	d.Name, d.Namespace, d.Organisation = f.Name, f.Namespace, f.Organisation
	if verr := s.checkCacheClaim(r.Context(), d); verr != nil {
		s.rejectForm(w, r, f, verr)
		return
	}
	d.Tags, _ = model.NormaliseTags(f.Labels)
	created, err := s.storeNewDefinition(r.Context(), d)
	if err != nil {
		s.formError(w, r, f, err)
		return
	}

	s.applyAfterSave(r, created)
	http.Redirect(w, r, jobURL(created.Name)+"?saved=created", http.StatusSeeOther)
}

// storeNewDefinition is the write half of creating a job. Shared with the one-screen run in
// quickrun.go, so a create has one path to the store. A job created on a screen is owned by the
// screen: no custom resource is written for it (see docs/INVARIANTS.md, "who owns a job").
func (s *Server) storeNewDefinition(ctx stdcontext.Context, d model.Definition) (model.Definition, error) {
	created, err := s.Defs.Create(ctx, d)
	if err != nil {
		return model.Definition{}, fmt.Errorf("save job: %w", err)
	}
	return created, nil
}

// rejectConcurrentEdit says somebody else saved first, and keeps the submitted text.
//
// Do not merge and do not overwrite: guessing which change wins is how an edit silently disappears.
// One function because there are now two places that detect it — a pre-flight comparison before
// anything is written, and the store's own check — and two wordings for one situation would read as
// two different problems.
func (s *Server) rejectConcurrentEdit(w http.ResponseWriter, r *http.Request, f Form) {
	f.Notice = "Someone else saved this job while you were editing. " +
		"Open it again to see their version — your text is still in the fields above, " +
		"but saving now would discard their change."
	f.NoticeKind = "error"
	s.renderStatus(w, r, http.StatusConflict,
		NextFormPage(s.nav(r, "Edit", "definitions"), s.withOwnership(r, s.formOptions(f))))
}

func (s *Server) updateDefinition(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	lib, err := s.pickers(r.Context(), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := DecodeForm(r.PostForm, jobHere(r), false, s.runtimeOptions(), lib)
	// Keep whatever the definition already had rather than the configured default: a
	// job created before --jobs-namespace changed must not silently move.
	existing, err := s.Defs.Get(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f.Namespace = existing.Namespace
	// The name comes from the row and never from the body, for the same reason the namespace does —
	// and here it is a disclosure and not only a placement mistake.
	//
	// A save already ignored the submitted name (`published.Name = existing.Name`), so pinning it
	// changes nothing about what is stored. What it fixes is the *refusal* path: rejectForm
	// re-renders through formOptions, which builds the paste-into-the-forge block from f.Name — so a
	// hand-made POST naming somebody else's job, plus one field guaranteed to fail validation,
	// answered 422 with that job's three webhook secrets on the page. The webhook routes are
	// deliberately unscoped, so those secrets are the whole authorisation to launch it; the GitLab
	// one is a plaintext token that can simply be replayed.
	f.Name = existing.Name
	f.HookName = existing.Name
	spec, verr := s.validate(r.Context(), f, id, s.scope(r))
	if verr != nil {
		s.rejectForm(w, r, f, verr)
		return
	}
	// The submitted owner is checked before anything is written, even when it is unchanged — the read-only
	// branch of the form posts it back in a hidden field, and a hidden field is a value a hand-made POST
	// can set. Refusing it here is what makes the picker's list the actual rule.
	//
	// Assigning the result back is what heals a row that predates the requirement: an unowned definition
	// saved on an install with no identity model moves into the default organisation instead of staying
	// invisible for ever. It cannot take one *out* of an organisation, because checkOwnership only
	// substitutes for an empty value.
	owner, verr := s.checkOwnership(r, f.Organisation)
	if verr != nil {
		s.rejectForm(w, r, f, verr)
		return
	}
	f.Organisation = owner
	// Moving out of an organisation needs the same entitlement as moving in, and it is the *current* owner
	// that grants it. Without this an author could edit a job an administrator had put in a team they are
	// not in — the form shows them that job read-only — and post a different owner to take it away.
	if f.Organisation != existing.Organisation && !s.mayAssign(r, existing.Organisation) {
		s.rejectForm(w, r, f, &model.ValidationError{Errors: []model.FieldError{{
			Field: "organisation",
			Message: "this job belongs to an organisation you are not a member of, so it cannot be moved " +
				"out of it here. An administrator can move it.",
		}}})
		return
	}

	// After the owner is settled, because it is the owner the claim must belong to — the one this save
	// stores, so a move into another organisation is checked against the destination.
	{
		d := existing
		d.Spec, d.Organisation = spec, f.Organisation
		if verr := s.checkCacheClaim(r.Context(), d); verr != nil {
			s.rejectForm(w, r, f, verr)
			return
		}
	}

	// The concurrent-edit check, answered from the row already read. Update enforces it authoritatively;
	// this only saves a store round trip on the common case of a stale form.
	if f.Generation != existing.Generation {
		s.rejectConcurrentEdit(w, r, f)
		return
	}

	updated, err := s.Defs.Update(r.Context(), id, spec, f.Generation)
	if errors.Is(err, port.ErrConflict) {
		s.rejectConcurrentEdit(w, r, f)
		return
	}
	if err != nil {
		s.formError(w, r, f, fmt.Errorf("save job: %w", err))
		return
	}
	// The labels, on the envelope like the owner below and for the same reason: they are not the spec.
	if tags, _ := model.NormaliseTags(f.Labels); !slices.Equal(tags, existing.Tags) {
		if err := s.Defs.SetTags(r.Context(), id, tags); err != nil {
			s.formError(w, r, f, fmt.Errorf("the template was saved but its labels were not: %w", err))
			return
		}
		updated.Tags = tags
	}

	// Ownership is written separately, and *after* the spec, because Update takes a spec and a generation
	// and the owner is neither — it lives on the envelope precisely so that changing it cannot change the
	// spec hash. Two statements rather than one transaction, so the failure to think about is the second
	// one failing: the text is saved and the job has not moved. That is the harmless half. The reverse
	// order has a worse one — a move that lands while the save it came with is refused for a conflict,
	// which is a permission change nobody asked for and nobody is told about.
	if f.Organisation != existing.Organisation {
		if err := s.Defs.SetOrganisation(r.Context(), id, f.Organisation); err != nil {
			s.formError(w, r, f, fmt.Errorf(
				"the job was saved but could not be moved to another organisation: %w", err))
			return
		}
		s.Logger.Info("job moved between organisations",
			"definition", updated.Name, "from", existing.Organisation, "to", f.Organisation,
			"by", actor(r))
		// `updated` was read by Update, which ran *before* SetOrganisation, so it still carries the
		// previous owner, and the apply below labels what it emits with the owner. Corrected here rather
		// than by re-reading the row, because the value is already known and a second SELECT would only
		// be a slower way to learn it.
		updated.Organisation = f.Organisation
		s.applyAfterSave(r, updated)
		http.Redirect(w, r, jobHere(r)+"?saved=moved", http.StatusSeeOther)
		return
	}

	s.applyAfterSave(r, updated)
	http.Redirect(w, r, jobHere(r)+"?saved=updated", http.StatusSeeOther)
}

// checkOwnership is the ownership rule for both create and update.
//
// Shared because it is the rule the picker's contents *claim*, and a claim made in one handler and not the
// other is the shape of the hole: the list offered is only what the caller may assign, and this is what
// makes that true for a POST somebody wrote by hand.
//
// It returns the owner to write rather than only a verdict, because the two are one decision: with
// authentication off the form posts no organisation at all, and the value that must be stored is
// therefore not the one that arrived. A caller that used the submitted value after asking this would
// write "" — which is the defect, not a style question — so the answer is the value.
func (s *Server) checkOwnership(r *http.Request, submitted string) (string, *model.ValidationError) {
	org, named := s.ownerOf(submitted)
	if !named {
		return "", &model.ValidationError{Errors: []model.FieldError{{
			Field: "organisation",
			Message: "choose an organisation. Since every resource belongs to one, a job with none " +
				"would be visible to nobody but an administrator — including to you. If the picker " +
				"offered none, ask an administrator to add you to one; there is nowhere to save this " +
				"until they do.",
		}}}
	}
	if !s.mayAssign(r, org) {
		return "", &model.ValidationError{Errors: []model.FieldError{{
			Field: "organisation",
			Message: "you are not a member of that organisation, so a job cannot be put in it. " +
				"An administrator can move it there.",
		}}}
	}
	// And it must exist. mayAssign says yes to anything for an administrator, so without this a typo in a
	// hand-made POST writes an owner nobody is a member of — a job present in the database and on no
	// screen at all, including its author's.
	//
	// Only when there is an identity store to ask. With authentication off there is no list of
	// organisations at all, organisationExists answers no to everything, and the owner in that mode is
	// not a submitted value: it is the row the composition root ensured at startup.
	if org != "" && s.Identity != nil && !s.organisationExists(r, org) {
		return "", &model.ValidationError{Errors: []model.FieldError{{
			Field:   "organisation",
			Message: "that organisation does not exist.",
		}}}
	}
	return org, nil
}

// setSchedule is the one-click conversion between the two availability regimes.
//
// It is a plain spec update — Schedule is a nullable field, so "make this a cron job"
// and "make this on-demand again" are the same operation with a different payload.
// There is no separate cron object and no state machine, which is why the conversion
// works in both directions and cannot get stuck halfway.
func (s *Server) setSchedule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	d, err := s.Defs.Get(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}

	spec := d.Spec
	if r.PostForm.Get("remove") == "1" {
		spec.Schedule = nil
	} else {
		cron := r.PostForm.Get("cron")
		tz := r.PostForm.Get("timeZone")
		sc := &model.ScheduleSpec{Cron: cron, TimeZone: tz}
		if d.Spec.Schedule != nil {
			// Keep the concurrency policy and history limits already chosen: this
			// button changes the schedule, not the whole policy.
			sc.ConcurrencyPolicy = d.Spec.Schedule.ConcurrencyPolicy
			sc.StartingDeadlineSeconds = d.Spec.Schedule.StartingDeadlineSeconds
			sc.SuccessfulJobsHistoryLimit = d.Spec.Schedule.SuccessfulJobsHistoryLimit
			sc.FailedJobsHistoryLimit = d.Spec.Schedule.FailedJobsHistoryLimit
		}
		spec.Schedule = sc
		spec.Defaults()
		if err := spec.Validate(); err != nil {
			s.redirectWithNotice(w, r, r.PathValue("name"), "schedule", err.Error())
			return
		}
		if _, err := cronspec.Parse(cron, tz); err != nil {
			s.redirectWithNotice(w, r, r.PathValue("name"), "schedule", err.Error())
			return
		}
	}

	updated, err := s.Defs.Update(r.Context(), id, spec, d.Generation)
	if errors.Is(err, port.ErrConflict) {
		// Somebody else changed this definition between the read and the write. Reported where the user
		// is rather than as a 500: the generation guard did its job, and the remedy is to look at what
		// changed.
		s.redirectWithNotice(w, r, r.PathValue("name"), "definition",
			"Somebody else changed this job while you were looking at it, so nothing was applied. "+
				"Reload to see the current version and try again.")
		return
	}
	if err != nil {
		s.fail(w, r, fmt.Errorf("change schedule of job %s: %w", id, err))
		return
	}
	s.applyAfterSave(r, updated)

	outcome := "scheduled"
	if spec.Schedule == nil {
		outcome = "unscheduled"
	}
	http.Redirect(w, r, jobHere(r)+"?saved="+outcome, http.StatusSeeOther)
}

// setSuspend flips CronJobSpec.suspend. It is the only stop button, and it is a
// Kubernetes field on purpose: a definition suspended before krow goes down stays
// suspended, because kube-controller-manager is the one reading the flag.
func (s *Server) setSuspend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d, err := s.Defs.Get(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	spec := d.Spec
	// The state asked for, when the form names one; a toggle otherwise. A list of many jobs is the page
	// most likely to be stale when its button is pressed, and a toggle from a stale page does the
	// opposite of what its label said — so the Schedules screen sends the state, and a state already
	// held is a no-op rather than an inversion.
	switch r.PostFormValue("suspend") {
	case "true":
		spec.Suspend = true
	case "false":
		spec.Suspend = false
	default:
		spec.Suspend = !spec.Suspend
	}
	outcome := "resumed"
	if spec.Suspend {
		outcome = "suspended"
	}
	// Back to the screen the button was on. A fixed value and not a URL out of the form, so the field
	// cannot be made into an open redirect.
	back := jobHere(r) + "?saved=" + outcome
	if r.PostFormValue("back") == "schedules" {
		back = "/schedules?saved=" + outcome + "&job=" + url.QueryEscape(d.Name)
	}
	if spec.Suspend == d.Spec.Suspend {
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	updated, err := s.Defs.Update(r.Context(), id, spec, d.Generation)
	if errors.Is(err, port.ErrConflict) {
		// Somebody else changed this definition between the read and the write. Reported where the user
		// is rather than as a 500: the generation guard did its job, and the remedy is to look at what
		// changed.
		s.redirectWithNotice(w, r, r.PathValue("name"), "definition",
			"Somebody else changed this job while you were looking at it, so nothing was applied. "+
				"Reload to see the current version and try again.")
		return
	}
	if err != nil {
		s.fail(w, r, fmt.Errorf("suspend job %s: %w", id, err))
		return
	}
	s.applyAfterSave(r, updated)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// deleteDefinition removes the definition and its scheduled work.
//
// The CronJob krow emitted for it goes too (Applier.Remove). It used to be left running, on the
// argument that stopping scheduled work must be an explicit act — but a delete confirmed by typing the
// template's name *is* that act, and the confirmation already said the CronJob was removed. A run in
// progress finishes, and the archive keeps every row either way, because history is not owned by the
// thing that happened to create it.
func (s *Server) deleteDefinition(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// The scoped read is the authorisation, and it is not optional.
	//
	// `store.Delete` takes no scope — it is `DELETE … WHERE id = ?` — so until 2026-08-03 this handler
	// destroyed any row whose id reached it, from any organisation. Nothing on a scoped screen hands out
	// another organisation's id, which is why it was never noticed; but "hard to guess" is not an
	// authorisation model, and this file's own neighbour `deleteCredential` has always resolved through a
	// scoped read first. An invisible definition now reads as not-found, which is the same answer every
	// other scoped read gives and deliberately not "forbidden": that would confirm the row exists.
	existing, err := s.Defs.Get(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !s.confirmByName(w, r, "POST /jobs/{name}/delete", existing.Name, "") {
		return
	}
	// The cluster first. Deleting the row and then failing to remove the CronJob would leave scheduled
	// work firing with no template on any screen to stop it from, so a failure here deletes nothing and
	// says why. No cluster attached is the exception: there is nothing to remove.
	if err := s.Applier.Remove(r.Context(), existing); err != nil && !errors.Is(err, port.ErrClusterUnavailable) {
		s.redirectWithNotice(w, r, existing.Name, "definition",
			"Nothing was deleted: krow could not remove this template's CronJob from the cluster ("+
				err.Error()+"). Fix that and delete again.")
		return
	}
	if err := s.Defs.Delete(r.Context(), id); err != nil {
		s.fail(w, r, err)
		return
	}
	// To the definitions list, which renders the confirmation — this went to "/" for a while,
	// where nothing read the query and the deletion looked unacknowledged (audit BUG-4).
	http.Redirect(w, r, "/jobs?saved=deleted", http.StatusSeeOther)
}

func (s *Server) launchForm(w http.ResponseWriter, r *http.Request) {
	d, err := s.Defs.Get(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	l := NewLaunchView(d, s.contributionsOf(d))
	// ?from=<execution> replays a past run: the survey comes back filled with what that occurrence
	// was launched with. See rerun.go for the two things that makes honest — the values are filtered
	// through what the definition declares *today*, and a definition edited since is said so.
	if from := strings.TrimSpace(r.URL.Query().Get("from")); from != "" {
		l.Notice, l.NoticeKind = s.replayValues(r, &l, d, from)
	}
	s.render(w, r, s.launchPage(r, d.Name, l))
}

// replayValues fills the survey from an archived run, and returns what to say about it.
//
// A failure to read the run is never fatal to the page: the form still renders with the
// definition's own defaults and says the replay did not happen. Somebody who clicked "run again"
// and got an empty survey with no explanation would fill it in by hand believing it was empty on
// purpose.
func (s *Server) replayValues(r *http.Request, l *LaunchView, d model.Definition, id string) (string, string) {
	e, err := s.Arc.Get(r.Context(), id)
	if err != nil {
		return "That run could not be read, so the values below are the job's own defaults.", "warn"
	}
	// The same per-row check the run page makes. A replay reads an occurrence's parameters, which
	// are exactly the kind of thing another organisation's job should not hand over.
	if !s.mayReadExecution(r, e) {
		return "That run could not be read, so the values below are the job's own defaults.", "warn"
	}
	// Comparable exactly, because both sides are stored. An error here means the hash cannot be
	// computed, not that it matches — so it is passed as empty and the notice stays silent about
	// drift rather than claiming there is none.
	current, _ := model.SpecHash(d.Spec)
	if note := l.prefillFrom(e, current); note != "" {
		return note, "warn"
	}
	return "Filled in with the values that run used.", "ok"
}

// contributionsOf returns the selected runtime's contributions, or nil.
//
// Nil for a custom image and nil for a runtime whose descriptor has since been removed, and both are
// ordinary states rather than errors: the launch screen then shows the survey and no options, which
// is what it showed before options existed. A definition must stay launchable after somebody edits
// the catalog ConfigMap.
func (s *Server) contributionsOf(d model.Definition) []model.Contribution {
	if d.Spec.Runtime.Kind != model.RuntimeCatalog || d.Spec.Runtime.Ref == "" {
		return nil
	}
	rt, ok := s.Catalog.Get(d.Spec.Runtime.Ref)
	if !ok {
		return nil
	}
	return rt.Spec.Contributions
}

// launch creates one Job, now, with the values just entered.
//
// krow does not wait for it, does not poll it and keeps no handle on it. The archive
// row appears because the watcher sees the pod terminate, exactly as it would for an
// occurrence of a CronJob applied months ago — which is what keeps the product off the
// critical path of its own launches.
func (s *Server) launch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	d, err := s.Defs.Get(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}

	l := NewLaunchView(d, s.contributionsOf(d))
	values, valuesOK := l.LaunchValues(r.PostForm)
	// Both read before either is judged, so a bad parameter and a bad option are reported together —
	// the same one-pass rule the authoring form follows.
	options, optionsOK := l.LaunchOptions(r.PostForm)
	if !valuesOK || !optionsOK {
		l.Notice, l.NoticeKind = "Some inputs need attention before this can run.", "error"
		s.renderStatus(w, r, http.StatusUnprocessableEntity, s.launchPage(r, d.Name, l))
		return
	}

	// No run id: a person pressing Run twice means two runs, and that is the correct reading of
	// two deliberate clicks. Only a machine-delivered trigger needs deduplicating.
	launched, err := s.Applier.Launch(r.Context(), d, port.LaunchRequest{
		Parameters: port.ParameterValues(values),
		Options:    options,
		LaunchedBy: launchedBy(r),
	})
	if err != nil {
		// A refused launch is reported on the launch screen, not as a 500: the user is
		// mid-task and needs to know whether to retry, fix RBAC, or attach a cluster.
		l.NoticeKind = "error"
		l.Notice = s.launchRefusal(err)
		status := http.StatusServiceUnavailable
		if errors.Is(err, port.ErrLaunchValueRefused) {
			status = http.StatusUnprocessableEntity
		}
		s.Logger.Error("launch job", "definition", id, "err", err)
		s.renderStatus(w, r, status, s.launchPage(r, d.Name, l))
		return
	}

	s.Logger.Info("launched job",
		"definition", id, "namespace", launched.Namespace, "job", launched.JobName)
	s.redirectAfterLaunch(w, r, d.Name, launched.JobName)
}

// launchPage is the launch screen in the skin the request chose. One place for the GET and both
// error re-renders (422, 503), so a refusal never falls back to the other skin mid-task.
func (s *Server) launchPage(r *http.Request, name string, l LaunchView) renderer {
	nav := s.nav(r, "Launch "+name, "definitions")
	return NextLaunchPage(nav, l)
}

// launchRefusal is the sentence for a launch that did not happen.
func (s *Server) launchRefusal(err error) string {
	if errors.Is(err, port.ErrClusterUnavailable) {
		return "Nothing was launched: " + firstNonEmpty(s.ClusterNote, "krow is not connected to a cluster.")
	}
	return "The launch was refused: " + err.Error()
}

// redirectAfterLaunch goes to the live view when this instance can follow a run, and to the definition
// when it cannot.
//
// The redirect target is decided here rather than by the page, because a screen that says "waiting for
// output" on an instance with no cluster attached would be waiting for ever. Live is nil in exactly
// that case.
func (s *Server) redirectAfterLaunch(w http.ResponseWriter, r *http.Request, definition, jobName string) {
	if s.Live != nil {
		http.Redirect(w, r, "/executions/"+url.PathEscape(jobName), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, jobURL(definition)+"?saved=launched&job="+url.QueryEscape(jobName),
		http.StatusSeeOther)
}

// formRow returns one row for a repeatable table: blank when adding, re-rendered from the
// query when a picker inside it changed.
//
// The secret row is the interesting one. Its key picker offers the keys of the credential
// the row names, which means the row has to be re-rendered when that credential changes —
// so the same endpoint serves "give me an empty row" and "this row's credential changed,
// here are its keys". HTMX sends the row's current inputs, this reads them back and
// returns the row with the other columns preserved.
//
// Deriving the key options server-side rather than shipping every credential's keys to the
// browser keeps one rule in one place: the options a picker offers come from the library,
// and the library is read here.
// formSecrets re-renders the whole Secrets category of the Inputs step from the library as it is
// now, carrying the typed rows back through the query string.
//
// It exists for the escape hatch's "reload the pickers", and it re-renders the *section* rather
// than the rows because the interesting reload is the one that changes the section's shape: with an
// empty library the category is a warnbox and no table, and a reload that targeted the rows' tbody
// had nothing to land in — precisely in the state the escape hatch exists for.
func (s *Server) formSecrets(w http.ResponseWriter, r *http.Request) {
	lib, err := s.pickers(r.Context(), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := Form{Library: lib}
	q := r.URL.Query()
	names, credRefs := q["secret.name"], q["secret.credentialRef"]
	keys, targets, dests := q["secret.key"], q["secret.target"], q["secret.destination"]
	pick := func(v []string, i int) string {
		if i < len(v) {
			return strings.TrimSpace(v[i])
		}
		return ""
	}
	for i := range names {
		row := SecretRow{
			Name:          pick(names, i),
			CredentialRef: pick(credRefs, i),
			Key:           pick(keys, i),
			Target:        firstNonEmpty(pick(targets, i), string(model.SecretTargetEnv)),
			Destination:   pick(dests, i),
		}
		// A blank row is not carried across the reload: it was either the one the library being
		// empty stranded, or one the author had not started — and the Add button mints a fresh one.
		if row.Name == "" && row.CredentialRef == "" && row.Destination == "" {
			continue
		}
		f.Secrets = append(f.Secrets, row)
	}
	f.fillSecretKeys()
	s.render(w, r, NextSecretsSection(f))
}

func (s *Server) formRow(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue("kind") {
	case "parameter":
		s.render(w, r, NextParamRowTR(blankParam(), true))
	case "env":
		s.render(w, r, NextEnvRowTR(EnvRow{}, true))
	case "avar":
		s.render(w, r, NextAnsibleVarRowTR(EnvRow{}))
	case "selector":
		s.render(w, r, SelectorRowTR(SelectorRow{}, "", true))
	case "toleration":
		s.render(w, r, TolerationRowTR(TolerationRow{}, "", true))
	case "affinity":
		s.render(w, r, AffinityRowTR(AffinityRow{}, "", true))
	case "secret":
		lib, err := s.pickers(r.Context(), s.scope(r))
		if err != nil {
			s.fail(w, r, err)
			return
		}
		row := blankSecret()
		q := r.URL.Query()
		// A brand-new row is fresh and gets the ×; a re-render is only fresh if the row it
		// replaces was, which the hidden secret.fresh field carries through hx-include. Without
		// that carrier, changing the credential on a just-added row would silently take its ×
		// away — or worse, the opposite polarity would grow one on a saved row.
		fresh := true
		if q.Has("secret.credentialRef") || q.Has("secret.name") {
			fresh = q.Get("secret.fresh") == "1"
			row = SecretRow{
				Name:          strings.TrimSpace(q.Get("secret.name")),
				CredentialRef: strings.TrimSpace(q.Get("secret.credentialRef")),
				Key:           strings.TrimSpace(q.Get("secret.key")),
				Target:        firstNonEmpty(q.Get("secret.target"), string(model.SecretTargetEnv)),
				Destination:   strings.TrimSpace(q.Get("secret.destination")),
			}
		}
		f := Form{Library: lib, Secrets: []SecretRow{row}}
		f.fillSecretKeys()
		// A key that is not the chosen credential's is dropped rather than carried into a
		// picker that does not offer it: leaving it would render a select whose current
		// value is absent from its own options, which browsers resolve by silently picking
		// the first one.
		if len(f.Secrets[0].Keys) > 0 && !containsString(f.Secrets[0].Keys, f.Secrets[0].Key) {
			f.Secrets[0].Key = f.Secrets[0].Keys[0]
		}
		s.render(w, r, NextSecretRowTR(f.Secrets[0], lib, fresh))
	default:
		http.NotFound(w, r)
	}
}

// gitSource re-renders the git panel: when a repository is picked, and when the escape hatch
// reloads the picker after one has been registered in another tab.
//
// Everything derived happens on the server, from the same library rows the save path reads, so
// what lands in the panel is what would have been resolved anyway. Doing it in JavaScript would
// mean the browser holding a copy of the library and the two drifting.
//
// This is also the one route in the product that reaches a third party, now that the manual "ask
// the forge" button is gone: picking a repository whose library entry names a branch asks the
// forge what that branch points at, so the author reads the commit here rather than discovering
// it on the definition page afterwards. One call per pick, and the save path does not repeat it —
// the resolved SHA comes back in the body.
func (s *Server) gitSource(w http.ResponseWriter, r *http.Request) {
	lib, err := s.pickers(r.Context(), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	q := r.URL.Query()
	f := Form{
		Library:          lib,
		GitProjectRef:    strings.TrimSpace(q.Get("gitProjectRef")),
		GitProjectWas:    strings.TrimSpace(q.Get("gitProjectWas")),
		GitCredentialRef: strings.TrimSpace(q.Get("gitCredentialRef")),
		GitRevision:      strings.TrimSpace(q.Get("gitRevision")),
		GitPath:          strings.TrimSpace(q.Get("gitPath")),
		GitEntrypoint:    strings.TrimSpace(q.Get("gitEntrypoint")),
		GitDepth:         strings.TrimSpace(q.Get("gitDepth")),
	}
	// Only overwrite the fields when the selection actually changed, so re-rendering the
	// panel for any other reason does not undo an edit. GitProjectWas is what the panel was
	// rendered with; HTMX sends it back in a hidden input.
	if f.GitProjectRef != f.GitProjectWas {
		if p, ok := lib.Project(f.GitProjectRef); ok {
			f.applyProject(p)
		} else {
			// A name the library does not have can only be a stale page or a crafted request —
			// the picker offers no way to express "somewhere else" any more. Cleared rather than
			// kept, so the panel comes back saying no repository is chosen instead of naming one
			// that does not exist.
			f.GitProjectRef = ""
		}
	}
	// The URL is re-read on every render and not only on a change, because it is derived: it is
	// display of a library value, so the panel showing anything else would be the panel lying
	// about what the save path is going to use.
	if p, ok := lib.Project(f.GitProjectRef); ok {
		f.GitURL = p.URL
	}
	s.render(w, r, NextGitSourceFields(f))
}

// schedulePreview answers "did I write every 5 minutes or every 5 hours" while the
// user is still typing, using the same restricted parser the save path uses. A
// preview computed by a laxer parser would be worse than none.
func (s *Server) schedulePreview(w http.ResponseWriter, r *http.Request) {
	f := Form{
		ScheduleMode: scheduleCron,
		Cron:         r.URL.Query().Get("cron"),
		TimeZone:     r.URL.Query().Get("timeZone"),
	}
	f.WithPreview(s.Now)
	s.render(w, r, NextCronPreview(f))
}

// ---------------------------------------------------------------------------

// validate runs every check a save must pass, in one pass, and returns them together.
//
// The four sources are deliberately separate, each knowing exactly one thing:
// model.Validate knows the rules and can see neither the library nor the catalog,
// Form.Spec knows what parsed, LibraryResolver knows the library, and this function knows
// the catalog and the cron grammar.
//
// The order is load-bearing in one place: library resolution runs before model.Validate,
// because it is what fills in the Secret names Validate then checks. Reversed, every
// definition with a secret reference would be rejected for an empty field the user has no
// way to fill.
func (s *Server) validate(ctx stdcontext.Context, f Form, excludeID string, scope model.Scope) (model.DefinitionSpec, *model.ValidationError) {
	all := &model.ValidationError{}

	if err := model.ValidateName(f.Name, f.Namespace); err != nil {
		merge(all, err)
	}
	// A URL rule and not a model one, so it lives here: /jobs/new is the form, and a job by that name
	// would have no address of its own.
	if _, bad := model.NormaliseTags(f.Labels); bad != "" {
		all.Errors = append(all.Errors, model.FieldError{Field: "labels",
			Message: "\"" + bad + "\" is not a label: lower-case letters, digits and dashes, up to 32 characters."})
	} else if tags, _ := model.NormaliseTags(f.Labels); len(tags) > model.MaxTags {
		all.Errors = append(all.Errors, model.FieldError{Field: "labels",
			Message: fmt.Sprintf("%d labels; a template takes at most %d.", len(tags), model.MaxTags)})
	}
	if isReservedJobName(f.Name) {
		all.Errors = append(all.Errors, model.FieldError{Field: "name",
			Message: "\"" + f.Name + "\" is the address of the new-job form. Choose another name."})
	}
	spec, perr := f.Spec()
	if perr != nil {
		all.Errors = append(all.Errors, perr.Errors...)
	}
	// Before Validate, so a capped or defaulted value is what gets validated and stored.
	all.Errors = append(all.Errors, s.capActiveDeadline(&spec)...)
	all.Errors = append(all.Errors, s.resolver(scope).Resolve(ctx, &spec)...)
	// After resolution and before Validate, for the same reason resolution is: it is what fills the
	// revision Validate then refuses to see a branch in. Reversed, every job whose repository is
	// tracked on a branch would be rejected for an empty field the form no longer offers.
	all.Errors = append(all.Errors, s.pinGitRevision(ctx, f, &spec)...)
	if err := spec.Validate(); err != nil {
		merge(all, err)
	}
	if missing := checkGitProject(spec); len(missing) > 0 {
		// Every message about a field the panel does not render while no repository is chosen is
		// dropped, and replaced by the one sentence that says what to do.
		//
		// The criterion is exactly that — "can the author see the field this names" — and it is worth
		// stating because the list is not obvious. `code.git.url` is never a field at all. And
		// `code.git.revision` is inside the revision block, which renders *nothing* until a repository
		// is picked: submitting `gitRevision=main` with no repository therefore produced "main looks
		// like a branch" with no input anywhere on the page to attach it to. Found by the e2e check,
		// which asserted that message and stopped seeing it — the same defect the credential picker had,
		// an error computed, returned, and rendered nowhere.
		//
		// `code.git.path` and `code.git.entrypoint` are deliberately *not* dropped: those inputs are
		// outside the block and the author can act on them.
		all.Errors = append(withoutField(all.Errors, "code.git.url", "code.git.revision"), missing...)
	}
	all.Errors = append(all.Errors, s.checkRuntime(spec)...)
	all.Errors = append(all.Errors, s.checkSecretEnvNames(spec)...)
	all.Errors = append(all.Errors, s.checkInventory(ctx, spec, scope)...)
	all.Errors = append(all.Errors, s.checkOptions(spec)...)
	all.Errors = append(all.Errors, s.checkCredentialBindings(ctx, s.Defs, spec, scope)...)
	if s.selfContainedRuntime(spec) {
		all.Errors = withoutField(all.Errors, "command")
	}
	all.Errors = append(all.Errors, checkCron(spec)...)
	all.Errors = append(all.Errors, s.checkNotifyTarget(spec)...)
	all.Errors = append(all.Errors, s.checkServiceAccount(spec)...)
	all.Errors = append(all.Errors, s.checkNameFree(ctx, f, excludeID)...)

	if len(all.Errors) == 0 {
		return spec, nil
	}
	return spec, all
}

// ValidateSpec is the authoring rules, without the form.
//
// Exported for the CRD reconciler, and it is deliberately the *same* function body the form's own
// validate() runs — same four sources, same order, same load-bearing detail that library resolution
// comes before model.Validate because it is what fills the Secret names Validate then checks.
//
// A second validator for the GitOps path would be a second definition of what is legal, and the two
// would diverge on the first change to either. So a definition means exactly one thing whether it
// arrived through a browser or through `kubectl apply`, including the parts that are not obviously
// rules: an unpinned Galaxy collection is refused, a machine credential with no known_hosts is
// refused, and an option the chosen runtime does not declare is refused, all with the messages the
// screen would have shown.
//
// **The scope is the caller's**, and it used to be model.AllOrganisations() decided right here. The
// argument for that was recorded in this comment and was true when it was written: a CR is applied by
// whoever holds RBAC on the resource in krow's namespace, the cluster has already answered "may you",
// and organisation ownership of a CR-managed definition was not expressible. --crd-organisation made
// it expressible, and the old sentence outlived it — so validation resolved credential names out of
// every organisation's library while the definition it produced belonged to one. Write access to the
// CR namespace was read access to every organisation's credentials. Audit SEC-20.
//
// It is a parameter rather than a field for the reason model.Scope exists at all: a caller who has
// not thought about whose library is being read cannot reach this without saying so.
func (s *Server) ValidateSpec(ctx stdcontext.Context, spec *model.DefinitionSpec, scope model.Scope) error {
	all := &model.ValidationError{}

	all.Errors = append(all.Errors, s.capActiveDeadline(spec)...)
	all.Errors = append(all.Errors, s.resolver(scope).Resolve(ctx, spec)...)
	if err := spec.Validate(); err != nil {
		merge(all, err)
	}
	all.Errors = append(all.Errors, s.checkRuntime(*spec)...)
	all.Errors = append(all.Errors, s.checkSecretEnvNames(*spec)...)
	// Inventories, and inventories alone, stay unrestricted — this is an asymmetry inside one
	// function and it is deliberate. The scope above decides whose *credentials* a CR may name,
	// which is the disclosure SEC-20 was about: a credential resolves to a Secret the job then
	// mounts. An inventory resolves to a host list and a set of public host keys, with nothing in it
	// a Secret would be protecting — and cmd/krow.inventoryLookup, which the applier calls after
	// this, reads with AllOrganisations for reasons written out there. Narrowing here and not there
	// would make validation refuse what apply would have accepted, which is the two paths
	// disagreeing about what is legal: the exact thing this function exists to prevent. If that
	// reach is to close, it closes in both places at once and it is a change to the documented
	// tenancy model, not a scope argument.
	all.Errors = append(all.Errors, s.checkInventory(ctx, *spec, model.AllOrganisations())...)
	all.Errors = append(all.Errors, s.checkOptions(*spec)...)
	all.Errors = append(all.Errors, s.checkCredentialBindings(ctx, s.Defs, *spec, scope)...)
	if s.selfContainedRuntime(*spec) {
		all.Errors = withoutField(all.Errors, "command")
	}
	all.Errors = append(all.Errors, checkCron(*spec)...)
	all.Errors = append(all.Errors, s.checkNotifyTarget(*spec)...)
	all.Errors = append(all.Errors, s.checkServiceAccount(*spec)...)
	return all.OrNilError()
}

// selfContainedRuntime reports whether the chosen runtime's command is complete without a code path.
//
// It exists to drop one field error, and the layering is the whole point. `model.Validate` demands a
// `command` from every in-image definition because it can see neither the catalogue nor the runtime —
// which is right for `python`, whose argsTemplate wants a code path that an in-image definition does
// not have, and wrong for a runtime that takes no code at all. This layer can tell the difference, so
// this layer removes the error, exactly as validate() already removes `code.git.url` when the library
// resolver has a better message for it.
//
// The predicate is a statement about the descriptor: a non-empty command with an empty argsTemplate is
// a runtime whose argv needs nothing filled in. Naming a particular kind of runtime here instead would
// have made the rule turn on what a runtime is *for*, and the next self-contained one would hit the
// same refusal for a reason nobody could see.
//
// Note what it does not do: it does not let a definition run with no command at all. The runtime's
// own command is what runs, and the emitter uses it whenever the definition names none.
func (s *Server) selfContainedRuntime(spec model.DefinitionSpec) bool {
	if len(spec.Command) > 0 || spec.Code.Kind != model.CodeSourceInImage {
		return false
	}
	if s.Catalog == nil || spec.Runtime.Kind != model.RuntimeCatalog {
		return false
	}
	rt, ok := s.Catalog.Get(spec.Runtime.Ref)
	return ok && len(rt.Spec.Command) > 0 && len(rt.Spec.ArgsTemplate) == 0
}

// checkSecretEnvNames refuses a secret reference whose variable the chosen runtime already sets.
//
// The emitter concatenates the runtime's env, the dependency injection and the secret refs onto
// one container, and Kubernetes merges an env list by name: a repeated key is not last-wins, it
// is an object the apiserver rejects entirely. Without this the definition saves cleanly and
// then fails to reach the cluster, with an error naming a container and a key — nothing that
// points back at the row the user filled in.
//
// model.Validate already claims every name a definition introduces against its own parameters
// and secret refs. What it structurally cannot see is the catalog, by design; this is that
// missing half, and it sits here for the same reason checkCron and checkInventory do.
//
// Refused rather than resolved in the secret's favour: the runtime's variables are what make
// the image work at all — GOMODCACHE against a read-only root, GEM_HOME, PYTHONPATH — so
// letting a secret quietly take one would trade a legible rejection for a job that fails deep
// inside its toolchain.
func (s *Server) checkSecretEnvNames(spec model.DefinitionSpec) []model.FieldError {
	if spec.Runtime.Kind != model.RuntimeCatalog || spec.Runtime.Ref == "" {
		// A custom image contributes no env krow knows about, so there is nothing to collide
		// with: what the image sets internally is invisible here and is not in the manifest.
		return nil
	}
	rt, ok := s.Catalog.Get(spec.Runtime.Ref)
	if !ok {
		// checkRuntime already reports the unknown runtime. A second error from the same
		// cause would inflate the "N fields need attention" count for one mistake.
		return nil
	}

	// Exactly the two lists the emitter puts on the main container, under exactly its
	// condition — see the env block in emit.buildMainContainer. Deriving the set any other
	// way is how this check and the emitter would drift apart.
	taken := make(map[string]bool, len(rt.Spec.Env))
	for _, e := range rt.Spec.Env {
		taken[e.Name] = true
	}
	if spec.Dependencies.Manager != model.DependencyManagerNone {
		for _, e := range rt.Spec.Dependencies.InjectEnv {
			taken[e.Name] = true
		}
	}

	var out []model.FieldError
	for i, ref := range spec.SecretRefs {
		if ref.Target != model.SecretTargetEnv || !taken[ref.EnvName] {
			continue
		}
		out = append(out, model.FieldError{
			Field: fmt.Sprintf("secretRefs[%d].envName", i),
			Message: fmt.Sprintf("the %s runtime already sets %s, and two entries for one variable "+
				"make Kubernetes refuse the whole job. Give this secret another variable name.",
				spec.Runtime.Ref, ref.EnvName),
		})
	}
	return out
}

// checkInventory is the half of inventory validation the model structurally cannot make: whether
// the chosen runtime takes one is the catalog's knowledge, and model.Validate cannot see the
// catalog — the same layering as checkCron and the cron grammar.
//
// A custom image with an explicit command passes: the author owns argv there and can reference the
// mounted path themselves. What is refused is an inventory the runtime would silently never read.
func (s *Server) checkInventory(ctx stdcontext.Context, spec model.DefinitionSpec, scope model.Scope) []model.FieldError {
	rt, known := s.Catalog.Get(spec.Runtime.Ref)
	catalogRuntime := spec.Runtime.Kind == model.RuntimeCatalog && known

	if spec.InventoryRef == "" {
		// A runtime that takes a host list, and a definition that names none.
		//
		// **Refused, and this is the check that was missing when it mattered.** Reported from a real
		// cluster on 2026-08-11: a GitOps definition still carried the pre-2026-08-10 `spec.inventory`
		// block, the apiserver pruned the field its schema no longer declares — silently, as a
		// structural schema does — and what was stored was an Ansible job naming no hosts at all. It
		// applied. `status.applied: true`. Launch it and `ansible-playbook` runs with no `-i`, matches
		// ansible's implicit localhost, touches nothing and **exits 0**: a green run against an empty
		// fleet, which is the one outcome this product is built to refuse.
		//
		// An explicit command is the escape, and the only one. There the author owns argv, so a
		// `hosts: localhost` play — a real pattern, and the reason this is not an unconditional
		// refusal — is expressible by saying so. Guessing from the playbook's contents is not
		// available: krow does not read the code it runs, which is a rule worth more than this check.
		if catalogRuntime && rt.Spec.SupportsInventory() && len(spec.Command) == 0 {
			return []model.FieldError{{
				Field: "inventoryRef",
				Message: fmt.Sprintf("%s runs against a host list and this job names none, so it would "+
					"run against ansible's implicit localhost, touch nothing and report success. Pick "+
					"an inventory, or set an explicit command if the play really does target "+
					"localhost.", spec.Runtime.Ref),
			}}
		}
		return nil
	}

	// 1. Does this runtime take one at all. An explicit command overrides the runtime's template —
	// the file is mounted at /krow/inventory/hosts and the argv is the author's to write — so that
	// case passes and only an inventory nothing would read is refused.
	takesOne := len(spec.Command) > 0 || (catalogRuntime && rt.Spec.SupportsInventory())
	if !takesOne {
		return []model.FieldError{{
			Field: "inventoryRef",
			Message: "this runtime does not take an inventory — nothing would read the mounted file, " +
				"and a play that silently runs against no hosts is worse than a refusal. Pick a " +
				"runtime that declares inventory support (Ansible), or clear the field.",
		}}
	}

	// 2. Does it exist, and 3. does it vouch for its own hosts.
	//
	// Both here rather than in their own top-level checks, and that is a lesson rather than a
	// preference: they *were* two functions, `resolveInventoryForSave` and `checkInventoryCoverage`,
	// each with a test — and neither was ever called, because nothing wired them in.
	// `TestEverySaveCheckIsReachedByValidate` did not catch it either: it reads a
	// []model.FieldError return as "a check validate must call", and a helper returning a single
	// *FieldError is invisible to it. staticcheck found them as dead code. So they live inside a
	// check that *is* on that list, which is the shape that cannot be forgotten.
	inv, ferr := s.resolveInventoryForSave(ctx, spec.InventoryRef, scope)
	if ferr != nil {
		return []model.FieldError{*ferr}
	}
	if cov := checkInventoryCoverage(inv, known && rt.Spec.VerifiesHostKeys()); cov != nil {
		return []model.FieldError{*cov}
	}
	return nil
}

// checkOptions is the catalog half of option validation: whether the runtime declares an option
// under that name, what type it is, and whether the value is one of its choices.
//
// model.Validate checks the shape and the duplicates and can see none of this, for the same reason it
// cannot check the cron grammar. Refusing rather than dropping is the choice worth stating: an option
// the runtime does not declare is a value the author typed and the job would never receive, and the
// silent version of that is a `--limit` that quietly did not apply.
func (s *Server) checkOptions(spec model.DefinitionSpec) []model.FieldError {
	if len(spec.Options) == 0 {
		return nil
	}
	if spec.Runtime.Kind != model.RuntimeCatalog || spec.Runtime.Ref == "" {
		return []model.FieldError{{
			Field: "options",
			Message: "a custom image declares no options, because there is no descriptor to declare " +
				"them in. Put the flags in the command instead.",
		}}
	}
	rt, ok := s.Catalog.Get(spec.Runtime.Ref)
	if !ok {
		// checkRuntime already reports the unknown runtime; a second error for one mistake would
		// inflate the "N fields need attention" count.
		return nil
	}

	var out []model.FieldError
	for i, o := range spec.Options {
		field := fmt.Sprintf("options[%d]", i)
		c, declared := rt.Spec.Contribution(o.Name)
		switch {
		case !declared || c.When != model.ContributionOption:
			out = append(out, model.FieldError{Field: field + ".name", Message: fmt.Sprintf(
				"the %s runtime declares no option called %q, so this value would be discarded. "+
					"It may be left over from a different runtime — re-pick the runtime to reload "+
					"its options.", spec.Runtime.Ref, o.Name)})
			continue
		case c.Type == model.ParameterTypeChoice && !containsString(c.Options, o.Value):
			out = append(out, model.FieldError{Field: field + ".value", Message: fmt.Sprintf(
				"%q is not one of: %s", o.Value, strings.Join(c.Options, ", "))})
		case c.Type == model.ParameterTypeInt && !isWholeNumber(o.Value):
			out = append(out, model.FieldError{Field: field + ".value",
				Message: fmt.Sprintf("%q is not a whole number", o.Value)})
		}
	}
	return out
}

// checkCredentialBindings is the half of binding validation that needs both the catalog and the
// library: is this contribution real, is the credential the type it asks for, and does the credential
// carry the keys the runtime cannot work without.
//
// The third question is the one that matters most, and it is the whole of §2a of READY_2_PROD.
// Ansible's descriptor sets ANSIBLE_HOST_KEY_CHECKING=True, so a machine credential with no
// known_hosts produces "Host key verification failed" against every host in the inventory — a run
// that fails for a reason nothing on any screen points at. Refusing it here names the credential and
// says how to produce the value.
func (s *Server) checkCredentialBindings(ctx stdcontext.Context, lib port.LibraryReader,
	spec model.DefinitionSpec, scope model.Scope) []model.FieldError {
	if len(spec.Credentials) == 0 {
		return nil
	}
	if spec.Runtime.Kind != model.RuntimeCatalog || spec.Runtime.Ref == "" {
		return []model.FieldError{{
			Field: "credentials",
			Message: "a custom image declares no credentials to bind, because there is no descriptor " +
				"to declare them in. Use a secret reference and mount it where the image expects it.",
		}}
	}
	rt, ok := s.Catalog.Get(spec.Runtime.Ref)
	if !ok {
		return nil
	}

	var out []model.FieldError
	for i, b := range spec.Credentials {
		field := fmt.Sprintf("credentials[%d]", i)
		c, declared := rt.Spec.Contribution(b.Contribution)
		if !declared || c.When != model.ContributionCredential {
			out = append(out, model.FieldError{Field: field + ".contribution", Message: fmt.Sprintf(
				"the %s runtime takes no credential called %q. Re-pick the runtime to reload what it "+
					"does take.", spec.Runtime.Ref, b.Contribution)})
			continue
		}
		if b.CredentialRef == "" {
			continue // model.Validate reports it
		}

		// The type. Read from the library rather than trusted from the spec, which carries no type —
		// and deliberately so: a type copied at save time would be a second statement of something
		// the library already knows, and the stale one is the one that would decide.
		cred, err := lib.GetCredentialByName(ctx, s.DefaultNamespace, b.CredentialRef, scope)
		if err != nil {
			// The resolver has already reported this on the same field with a better message.
			continue
		}
		if cred.Spec.Type != c.CredentialType {
			out = append(out, model.FieldError{Field: field + ".credentialRef", Message: fmt.Sprintf(
				"%q is a %s credential; %s needs a %s one for %s. A credential of the wrong kind "+
					"authenticates against nothing and fails at the first run.",
				b.CredentialRef, cred.Spec.Type, spec.Runtime.Ref, c.CredentialType,
				firstNonEmpty(c.Label, b.Contribution))})
			continue
		}
		for _, k := range c.Keys {
			if !k.Required || containsString(cred.Spec.Keys, k.Key) {
				continue
			}
			out = append(out, model.FieldError{Field: field + ".credentialRef", Message: fmt.Sprintf(
				"credential %q carries no %q, which %s needs. It declares: %s. %s",
				b.CredentialRef, k.Key, spec.Runtime.Ref, strings.Join(cred.Spec.Keys, ", "),
				missingKeyHint(k.Key))})
		}
	}
	return out
}

// checkInventoryCoverage refuses a definition whose inventory does not vouch for its own hosts.
//
// The failure this exists for was reported twice from a real cluster and neither report was a
// mistake by the person making it: `ssh-keyscan edge-01` records the inventory alias, ssh looks up
// whatever `ansible_host=` says, and the play fails against every host with a file that is correct
// in every visible way. It survived because nothing in the product could contradict it — the file
// was in a Secret, krow never reads one back, so no screen could say it was keyed wrongly.
//
// What has changed is not this check but what it can stand on. It used to take the hosts from the
// definition and a list of *patterns recorded at the boundary* from a credential, and had to abstain
// wherever that record was missing — which was every credential registered before the recording
// existed. Both halves now live in one object that can simply be read, so there is no third answer
// and no abstention: either every host is vouched for, or these are the ones that are not.
//
// One error at most, and the signature says so rather than returning a slice of one: an inventory
// has a single known_hosts, so naming every uncovered host in one message is the whole of what
// there is to report.
func checkInventoryCoverage(inv model.Inventory, verifies bool) *model.FieldError {
	// Only for a runtime that verifies host keys. That a runtime does is declared, not assumed:
	// Ansible's descriptor sets ANSIBLE_HOST_KEY_CHECKING and wires UserKnownHostsFile, and a
	// runtime that does neither has no coverage to check.
	if !verifies {
		return nil
	}
	if strings.TrimSpace(inv.Spec.KnownHosts) == "" {
		return &model.FieldError{
			Field: "inventoryRef",
			Message: fmt.Sprintf(
				"inventory %q has no host keys, and this runtime verifies them — so every host in it "+
					"would fail with \"Host key verification failed\", from inside the pod, with "+
					"nothing on any screen to say why. Open the inventory and press Scan hosts.",
				inv.Name),
		}
	}
	missing, err := inv.Spec.Coverage()
	if err != nil {
		// The inventory does not parse. Its own form reports that on its own field; a second error
		// here would inflate the "N fields need attention" count for one cause.
		return nil
	}
	if len(missing) == 0 {
		return nil
	}
	return &model.FieldError{
		Field: "inventoryRef",
		Message: fmt.Sprintf(
			"inventory %q has host keys, but nothing in it speaks for %s — and %s is what this play "+
				"connects to, so ssh would fail on it with \"Host key verification failed\". Open the "+
				"inventory and press Scan hosts; an entry has to be keyed on the address in the "+
				"inventory, not on the name in front of it.",
			inv.Name, humanList(missing),
			plural(len(missing), "that address", "those addresses")),
	}
}

// humanList joins for prose rather than for a machine: the message is read by somebody deciding
// which host to go and scan.
func humanList(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// missingKeyHint turns "the credential lacks a key" into something actionable.
//
// Per key rather than generic, because the action really is different: known_hosts is produced by a
// command, and a private key is pasted. A generic "register it again with that value" would be true
// and useless for the case people actually hit.
func missingKeyHint(key string) string {
	switch key {
	case "known_hosts":
		return "Produce it with `ssh-keyscan <host>` and register the credential again with it. " +
			"Host verification cannot be skipped: this runtime checks host keys, and the " +
			"alternative is trusting whatever answered the DNS lookup."
	case "ssh-privatekey":
		return "Register the credential again with the private key pasted in full, BEGIN and END lines included."
	default:
		return "A credential's values cannot be edited — krow never reads them back — so register it " +
			"again with that value included."
	}
}

func isWholeNumber(s string) bool {
	_, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return err == nil
}

// resolver is the library-reference resolver, built per request because the namespace is
// configuration and the library is read fresh on every save.
// The scope is a parameter rather than read from the context, so a caller cannot reach this without
// having thought about whose library is being resolved.
func (s *Server) resolver(scope model.Scope) LibraryResolver {
	return LibraryResolver{Library: s.Defs, Namespace: s.DefaultNamespace, Scope: scope}
}

// pickers loads the two library pickers the authoring form offers. Named for what it
// returns rather than what it reads: the two screens that own those lists are elsewhere.
func (s *Server) pickers(ctx stdcontext.Context, scope model.Scope) (LibraryOptions, error) {
	return libraryOptions(ctx, s.Defs, s.DefaultNamespace, scope)
}

// checkNotifyTarget refuses a target that is not configured, at the form.
//
// This closes audit finding SEC-10, and the finding was not "a check is missing" — it was worse than
// that: a comment on Server.Notifier already claimed "the form offers a picker over the configured
// target names and refuses one that is not configured — at the form, rather than at the first failed
// run". Nothing did. A comment that explains why something is safe, next to code that is not, is worse
// than no comment, because it stops the next reader from looking.
//
// It belongs here for the same reason checkRuntime does: model.Validate can see neither the catalog nor
// the configured notifiers, and it must not learn to — the notification targets come from the process's
// environment, which the model package has no business importing.
//
// A definition whose target has since been removed from the configuration still *loads*, because this
// runs on save and not on read. That is deliberate: refusing to render a definition because an operator
// changed an environment variable would hide the very thing that needs fixing. The dispatcher records
// `no-target` when it happens, which is the same fact reported where it is actionable.
func (s *Server) checkNotifyTarget(spec model.DefinitionSpec) []model.FieldError {
	target := strings.TrimSpace(spec.Notify.Target)
	if target == "" {
		// Empty is legal: it means the definition names no target. Whether that is *allowed* depends
		// on When, and that coupling is model.Validate's — it can see both fields.
		return nil
	}
	if s.Notifier == nil {
		return []model.FieldError{{
			Field: "notify.target",
			Message: "this instance has no notification targets configured, so " + target +
				" cannot be reached. Add a target in the chart's notify.targets, or set " +
				"notifications to 'never'.",
		}}
	}
	// Has, which the interface has carried since notifications were added and which nothing called.
	// That is the shape of this whole finding: the capability existed, the comment claimed it was used,
	// and the check was never written.
	if s.Notifier.Has(target) {
		return nil
	}
	return []model.FieldError{{
		Field: "notify.target",
		Message: "no notification target called " + target + " is configured on this instance. " +
			"Configured: " + strings.Join(s.Notifier.Names(), ", ") + ". A target is process " +
			"configuration rather than part of a job, so this has to be fixed by an operator.",
	}}
}

// checkServiceAccount refuses a job account the operator has not allowed. Audit SEC-56.
//
// The hidden input on the form carries the account through an edit, and a hidden input is a value a
// hand-made POST can set: before this, any name an author posted was stored, and the applier created
// the account if it did not exist. No token is mounted, so the account's RBAC was never the risk; what a
// pod inherits from the name is the account's imagePullSecrets and any admission policy or workload
// identity keyed on it — the repository sync's account among them, in the same namespace.
//
// Here and not in model.Validate, for the reason checkNotifyTarget is: the list is process
// configuration, and the model package must not learn to see it. Validate keeps the rules that hold on
// every instance (present, a DNS label, never "krow"), and this skips what Validate already reports so a
// name is refused once.
//
// It runs on save only. A template stored before the list existed, or before an operator narrowed it,
// still loads, follows its repository and re-applies with the account it has: refusing those would stop
// scheduled jobs over a setting changed in the product, which the product being off must never do. The
// next save through the form refuses it and names the setting, which is where the decision belongs.
func (s *Server) checkServiceAccount(spec model.DefinitionSpec) []model.FieldError {
	sa := spec.ServiceAccountName
	if sa == "" || sa == model.ProductServiceAccountName || !model.IsDNSLabel(sa) {
		return nil
	}
	if s.RepoSyncServiceAccount != "" && sa == s.RepoSyncServiceAccount {
		return []model.FieldError{{
			Field: "serviceAccountName",
			// One line: the error sits under a narrow grid cell. Why the account is refused is in the
			// comment above and in SECURITY.md, not on the screen.
			Message: sa + " is the repository sync's account; use " + defaultServiceAccount,
		}}
	}
	allowed := s.allowedServiceAccounts()
	if slices.Contains(allowed, sa) {
		return nil
	}
	return []model.FieldError{{
		Field: "serviceAccountName",
		// Names the setting and not the list: the allowed accounts, listed here, wrapped into a column
		// of ten lines and pushed the form's grid apart. The operator who can fix it knows the setting.
		Message: sa + " is not in --job-service-accounts (jobs.serviceAccounts)",
	}}
}

// allowedServiceAccounts is the default account followed by the operator's list, without repeats.
func (s *Server) allowedServiceAccounts() []string {
	out := []string{defaultServiceAccount}
	for _, sa := range s.JobServiceAccounts {
		if sa != "" && !slices.Contains(out, sa) {
			out = append(out, sa)
		}
	}
	return out
}

// checkRuntime is the coupling model.Validate structurally cannot check: it needs the
// catalog, which the model package must not import.
func (s *Server) checkRuntime(spec model.DefinitionSpec) []model.FieldError {
	if spec.Runtime.Kind != model.RuntimeCatalog || spec.Runtime.Ref == "" {
		if len(spec.Dependencies.Requirements) > 0 && spec.Runtime.Kind == model.RuntimeCustomImage {
			// The one genuinely non-orthogonal pair among the six combinations.
			return []model.FieldError{{
				Field: "dependencies.requirements",
				Message: "a custom image has no declared package manager, so krow cannot install these. " +
					"Bake them into the image, or use a catalog runtime.",
			}}
		}
		return nil
	}

	rt, ok := s.Catalog.Get(spec.Runtime.Ref)
	if !ok {
		return []model.FieldError{{
			Field:   "runtime.ref",
			Message: fmt.Sprintf("no runtime named %q in the catalog", spec.Runtime.Ref),
		}}
	}
	// Deprecated is deliberately NOT refused here — that would strand every definition the day a
	// runtime is retired. The picker already labels the option "(deprecated)", which is the whole
	// of the warning; a no-op branch used to sit here pretending there was more.
	if len(spec.Dependencies.Requirements) > 0 && rt.Spec.Dependencies.Manager == model.DependencyManagerNone {
		return []model.FieldError{{
			Field: "dependencies.requirements",
			Message: fmt.Sprintf("the %s runtime declares no package manager, so these cannot be installed. "+
				"Pick a runtime that does, or use a custom image with them already inside.",
				spec.Runtime.Ref),
		}}
	}
	// A cache claim against a runtime with nowhere to put a cache would mount the volume and use
	// it for nothing. Silently accepting it is worse than refusing it: the user provisioned
	// storage, attached it, and got no speed-up with nothing to explain why. ansible-galaxy is
	// the case that surfaced this — installing *is* the download, so it has no cache directory
	// to point at.
	if spec.Dependencies.CacheClaim != "" && rt.Spec.Dependencies.CacheDir == "" {
		return []model.FieldError{{
			Field: "dependencies.cacheClaim",
			Message: fmt.Sprintf("the %s runtime has no cache directory to mount this at, so it "+
				"would be attached and never written to. Leave it empty.", spec.Runtime.Ref),
		}}
	}
	if spec.Code.Kind == model.CodeSourceInImage && len(spec.Command) == 0 && len(rt.Spec.Command) == 0 {
		return []model.FieldError{{
			Field:   "command",
			Message: "neither this job nor the runtime declares a command, so there is nothing to run",
		}}
	}
	return nil
}

// checkCron uses the restricted parser, which is the only one whose acceptance matches the
// apiserver's. model.Validate counts the fields; this proves it parses.
func checkCron(spec model.DefinitionSpec) []model.FieldError {
	if spec.Schedule == nil || spec.Schedule.Cron == "" {
		return nil
	}
	if _, err := cronspec.Parse(spec.Schedule.Cron, spec.Schedule.TimeZone); err != nil {
		return []model.FieldError{{Field: "schedule.cron", Message: err.Error()}}
	}
	return nil
}

// checkNameFree turns the store's UNIQUE constraint into a field message. Letting the
// constraint fire instead would produce a 500 and lose the form.
func (s *Server) checkNameFree(ctx stdcontext.Context, f Form, excludeID string) []model.FieldError {
	if f.Name == "" || f.Namespace == "" {
		return nil
	}
	// Unrestricted, and this is the one read that must be. It answers "is this name taken", and the
	// (namespace, name) unique index does not care who may see the row that holds it. Scoped, it would
	// report a name as free and the insert would then fail on a constraint — a confusing error in place
	// of the clear one this check exists to produce. It returns nothing to the caller but a message.
	existing, err := s.Defs.GetByName(ctx, f.Namespace, f.Name, model.AllOrganisations())
	if err != nil {
		return nil // ErrNotFound is the good case; anything else surfaces at insert
	}
	if existing.UID == excludeID {
		return nil
	}
	return []model.FieldError{{
		Field:   "name",
		Message: fmt.Sprintf("%s/%s already exists", f.Namespace, f.Name),
	}}
}

// checkCacheClaim puts the applier's cache-claim refusal (audit SEC-43) on the form field, before
// anything is stored.
//
// Before and not only at apply: applyAfterSave logs a failure and keeps the save, which is right for an
// apiserver hiccup and wrong here — the author would see "saved" over a template that can never be
// applied, and the reason would be in a log they cannot read. An applier with no cluster cannot check
// and is not asked; it applies nothing either, and the applier that can will check again at apply.
func (s *Server) checkCacheClaim(ctx stdcontext.Context, d model.Definition) *model.ValidationError {
	checker, ok := s.Applier.(port.CacheClaims)
	if !ok || d.Spec.Dependencies.CacheClaim == "" {
		return nil
	}
	if err := checker.CheckCacheClaim(ctx, d); err != nil {
		return &model.ValidationError{Errors: []model.FieldError{{
			Field: "dependencies.cacheClaim", Message: err.Error(),
		}}}
	}
	return nil
}

// applyAfterSave installs the manifests, and treats "no cluster" as expected rather
// than as an error: the definition is saved either way, and the UI already says so.
//
// A definition that stores but does not apply is not a broken state — it is the state
// every definition is in for the moment between the two writes, and it is recoverable
// by re-applying. What is not recoverable is a definition applied under a spec nobody
// stored, which is why the store write happens first.
func (s *Server) applyAfterSave(r *http.Request, d model.Definition) {
	applied, err := s.Applier.Apply(r.Context(), d)
	switch {
	case err == nil:
		s.Logger.Info("applied job",
			"definition", d.UID, "namespace", applied.Namespace,
			"cronjob", applied.CronJobName, "specHash", applied.SpecHash)
	case errors.Is(err, port.ErrClusterUnavailable):
		s.Logger.Info("job saved but not applied",
			"definition", d.UID, "reason", s.ClusterNote)
	default:
		// Logged, not returned: the save succeeded, and reporting a failure would tell
		// the user their work was lost when it was not. The definition shows as
		// not-applied on its own page.
		s.Logger.Error("apply job after save", "definition", d.UID, "err", err)
	}
}

func merge(dst *model.ValidationError, err error) {
	if ve, ok := errors.AsType[*model.ValidationError](err); ok {
		dst.Errors = append(dst.Errors, ve.Errors...)
		return
	}
	dst.Errors = append(dst.Errors, model.FieldError{Field: "", Message: err.Error()})
}

func (s *Server) rejectForm(w http.ResponseWriter, r *http.Request, f Form, verr *model.ValidationError) {
	f.Errors = verr
	// Repeatable rows carry their own messages: the summary can only name a field path, and
	// a path is not an explanation. See Form.attachRowErrors.
	f.attachRowErrors()
	f.WithPreview(s.Now)
	s.renderStatus(w, r, http.StatusUnprocessableEntity,
		NextFormPage(s.nav(r, f.Title(), "definitions"), s.withOwnership(r, s.formOptions(f))))
}

func (s *Server) formError(w http.ResponseWriter, r *http.Request, f Form, err error) {
	s.Logger.Error("form submission failed", "path", r.URL.Path, "err", err)
	f.Notice, f.NoticeKind = err.Error(), "error"
	f.WithPreview(s.Now)
	s.renderStatus(w, r, http.StatusInternalServerError,
		NextFormPage(s.nav(r, f.Title(), "definitions"), s.withOwnership(r, s.formOptions(f))))
}

func (s *Server) badRequest(w http.ResponseWriter, r *http.Request, err error) {
	s.Logger.Error("bad request", "path", r.URL.Path, "err", err)
	http.Error(w, "Bad request", http.StatusBadRequest)
}

// redirectWithNotice sends the user back to the page they came from with the problem
// in the query string. State in the URL rather than a session flash: a flash message is
// server-side state whose only purpose is to survive one redirect.
func (s *Server) redirectWithNotice(w http.ResponseWriter, r *http.Request, job, kind, msg string) {
	s.redirectTo(w, r, jobURL(job), kind, msg)
}

// redirectTo is the same thing with an explicit destination, for pages that are not a
// definition — otherwise a library error lands on /jobs/ with an empty id, which
// is a 404 dressed up as an error message.
func (s *Server) redirectTo(w http.ResponseWriter, r *http.Request, path, kind, msg string) {
	// `&` when the caller already carried a query, `?` otherwise. Unconditionally appending `?` was
	// fine while every caller passed a bare path, and produced `/credentials?arm=x?problem=…` — a
	// second `?` is not a separator, so `arm` would have arrived with the whole notice glued to its
	// value and the screen would have armed nothing.
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	http.Redirect(w, r,
		path+sep+"problem="+url.QueryEscape(kind)+"&detail="+url.QueryEscape(msg),
		http.StatusSeeOther)
}

func (s *Server) renderStatus(w http.ResponseWriter, r *http.Request, status int, c renderer) {
	w.Header().Set("content-type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := c.Render(r.Context(), w); err != nil {
		s.Logger.Error("render page", "path", r.URL.Path, "err", err)
	}
}

// badgeFor resolves a definition's language badge from the catalog.
//
// Returns an empty badge for a custom image, which is correct rather than a fallback:
// krow does not know what is inside someone else's image, and inventing a language
// for it would be a guess displayed as a fact.
func (s *Server) badgeFor(sel model.RuntimeSelector) Badge {
	if sel.Kind != model.RuntimeCatalog || sel.Ref == "" {
		return Badge{}
	}
	rt, ok := s.Catalog.Get(sel.Ref)
	if !ok {
		return Badge{}
	}
	return Badge{Text: rt.Metadata.Icon, Color: rt.Metadata.Color}
}

func (s *Server) runtimeOptions() []RuntimeOption {
	entries := s.Catalog.List()
	out := make([]RuntimeOption, 0, len(entries))
	for _, rt := range entries {
		label := firstNonEmpty(rt.Metadata.DisplayName, rt.Metadata.Name)
		if rt.Metadata.Deprecated {
			label += " (deprecated)"
		}
		out = append(out, RuntimeOption{
			Name:              rt.Metadata.Name,
			Label:             label,
			Badge:             Badge{Text: rt.Metadata.Icon, Color: rt.Metadata.Color},
			Language:          rt.Metadata.Language,
			Version:           rt.Metadata.Version,
			Manager:           string(rt.Spec.Dependencies.Manager),
			Deprecated:        rt.Metadata.Deprecated,
			SupportsInventory: rt.Spec.SupportsInventory(),
		})
	}
	return out
}

// formOptions fills the option sets the authoring form offers.
//
// Applied at every render site rather than inside NewForm, because these come from the *instance* —
// which targets an operator configured — and the form constructors deliberately know nothing about
// the server. A form rendered without them shows "no target is configured", which is the honest
// failure and not a silent one.
// formOptions fills in everything the form offers rather than stores: the notification whens and
// targets, and whether a forge can be asked about a ref.
//
// **Every path that renders FormPage goes through here**, and that is a fix rather than tidiness.
// rejectForm and formError did not: a submission that failed validation was re-rendered with an
// empty target list, so the picker offered nothing and the screen claimed no targets were
// configured — at the exact moment the author was trying to correct one field and keep the rest.
func (s *Server) formOptions(f Form) Form {
	f.NotifyWhens = model.NotifyWhens()
	if s.Notifier != nil {
		f.NotifyTargets = s.Notifier.Names()
		slices.Sort(f.NotifyTargets)
	}
	// The trigger's offered set and the two values to paste into the forge. Here for the reason
	// stated above: rendered from the *instance*, and a path that forgot them would show a form
	// claiming this instance cannot receive a hook when it can.
	f.TriggerEventNames = model.TriggerEvents()
	// Only for a definition that exists. A hook has to name one in its URL, so there is nothing to
	// paste while the name is still being typed — and the secret is derived from the name, so it
	// would change under the author as they typed it.
	// HookName and not Name: see Form.HookName. Only a handler that has read the row sets it, so a
	// crafted POST cannot make this page print another definition's secrets.
	if f.HookName != "" && s.WebhookSecret != "" {
		for _, e := range model.ForgeEngines() {
			f.Hooks = append(f.Hooks, FormHook{
				Engine: string(e), Label: e.Label(),
				URL:    "/hooks/" + string(e) + "/" + f.HookName,
				Secret: webhookSecretForEngine(s.WebhookSecret, s.DefaultNamespace, f.HookName, e),
			})
		}
	}
	f.MaxActiveDeadline = s.MaxActiveDeadline
	// The instance floor only. withOwnership runs after this on every render path and raises it when the
	// job's organisation requires a policy — it needs the request, which this deliberately does not have.
	f.NetworkPolicies = s.JobNetworkPolicies
	return s.withContributions(f)
}

// withContributions fills the controls the selected runtime declares: its options, and the
// credentials it takes.
//
// Here rather than in NewForm/FormOf for the reason formOptions itself exists: the two form
// constructors know nothing about the server, and these come from the catalog and the library. Every
// path that renders the form goes through formOptions, so no path can render it with the controls
// missing — which is the failure the notification pickers had before.
//
// A runtime that declares nothing produces two empty lists and the section renders nothing at all.
// That is most runtimes: python has no --limit.
func (s *Server) withContributions(f Form) Form {
	f.Options, f.Credentials = nil, nil
	f.SnippetExample, f.InventoryExample = "", ""
	if f.RuntimeKind == string(model.RuntimeCustomImage) || f.RuntimeRef == "" {
		return f
	}
	rt, ok := s.Catalog.Get(f.RuntimeRef)
	if !ok {
		return f
	}
	// A starting point in this runtime's own language. From the descriptor, so adding a runtime stays
	// a YAML file — the form holds no examples of its own.
	f.SnippetExample, f.InventoryExample = rt.Spec.Example, rt.Spec.InventoryExample
	for _, c := range rt.Spec.Contributions {
		switch c.When {
		case model.ContributionOption:
			f.Options = append(f.Options, OptionField{
				Name:           c.Name,
				Label:          firstNonEmpty(c.Label, c.Name),
				Description:    c.Description,
				Type:           string(c.Type),
				Choices:        c.Options,
				PromptOnLaunch: c.PromptOnLaunch,
				Value:          f.OptionValues[c.Name],
			})
		case model.ContributionCredential:
			f.Credentials = append(f.Credentials, BindingField{
				Contribution:   c.Name,
				Label:          firstNonEmpty(c.Label, c.Name),
				Description:    c.Description,
				CredentialType: string(c.CredentialType),
				// Filtered to the type the runtime asked for. A picker that offered every
				// credential would be a picker that produces definitions failing at their first run
				// — the same rule the repository picker follows.
				Choices:       f.Library.CredentialsOfType(string(c.CredentialType)),
				RequiredKeys:  requiredKeysOf(c),
				MountDir:      emit.CredentialDir(c.Name),
				CredentialRef: f.BindingValues[c.Name],
			})
		}
	}
	return f
}

func requiredKeysOf(c model.Contribution) []string {
	var out []string
	for _, k := range c.Keys {
		if k.Required {
			out = append(out, k.Key)
		}
	}
	return out
}

// formRuntimeExtras re-renders the runtime's own controls when the runtime picker changes.
//
// A fragment rather than client-side visibility, unlike the inventory field beside it, and the
// difference is that these controls' *content* depends on the runtime rather than only their
// relevance: Ansible's options are not Python's, and the credential picker is filtered to the type
// Ansible asked for. Shipping every runtime's controls to the browser and hiding all but one would
// mean the page carried the whole catalog and the whole credential library.
//
// With scripts blocked the controls stay as the page was rendered, and a value that does not match
// the runtime that was finally chosen is refused by checkOptions with a message naming the runtime.
// Degraded, never silently wrong.
func (s *Server) formRuntimeExtras(w http.ResponseWriter, r *http.Request) {
	lib, err := s.pickers(r.Context(), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	q := r.URL.Query()
	f := Form{
		Library:       lib,
		RuntimeKind:   firstNonEmpty(strings.TrimSpace(q.Get("runtimeKind")), string(model.RuntimeCatalog)),
		RuntimeRef:    strings.TrimSpace(q.Get("runtimeRef")),
		OptionValues:  prefixed(q, "option."),
		BindingValues: prefixed(q, "credential."),
	}
	s.render(w, r, NextRuntimeExtras(s.withContributions(f), true))
}

// withOwnership fills the ownership picker and decides whether it is editable.
//
// Separate from formOptions because it needs the request: the choices are the caller's organisations,
// and whether the current owner may be changed depends on who is asking.
func (s *Server) withOwnership(r *http.Request, f Form) Form {
	f.Organisations = s.organisationChoices(r)
	// Editable when the caller may assign the value it already has. A non-admin editing a definition
	// owned by an organisation they left keeps seeing the owner, cannot change it, and cannot silently
	// clear it either — the hidden input carries it through.
	f.CanAssign = len(f.Organisations) > 0 && s.mayAssign(r, f.Organisation)

	// The inventory picker, here rather than in formOptions for the same reason as the ownership
	// picker above: it is a list over the library, and the library is read within the caller's
	// scope. A failure empties the picker rather than failing the render — the same best-effort
	// shape the credential pickers keep — but it is *logged*, because a form silently offering no
	// inventory looks exactly like an install that has none, and one of those is a bug.
	options, err := s.inventoryOptions(r)
	if err != nil && s.Logger != nil {
		s.Logger.Warn("list inventories for the authoring form", "err", err)
	}
	f.Inventories = options
	return f
}

// pinGitRevision is the save path's half of follow-or-pin.
//
// A following template is left alone: LibraryResolver, which runs first, has already replaced
// whatever revision the page carried with the repository's (follow.Apply). A pinned template keeps the commit typed on the form, as a commit — "Pin
// commit" is the only pin the panel offers, so a branch typed there is refused by Validate rather
// than quietly followed.
//
// The commit is cleared when the repository changed since the panel was rendered: it belongs to the
// previous repository, and keeping it would point a job at a commit that repository never contained.
func (s *Server) pinGitRevision(_ stdcontext.Context, f Form, spec *model.DefinitionSpec) []model.FieldError {
	if spec.Code.Kind != model.CodeSourceGit || spec.Code.Git == nil {
		return nil
	}
	g := spec.Code.Git
	if g.ProjectRef == "" {
		return nil // checkGitProject says what to do about that
	}
	if !g.Pinned {
		return nil
	}
	if f.GitProjectWas != g.ProjectRef {
		g.Revision = ""
	}
	g.RefKind = model.GitRefCommit
	if g.Revision == "" {
		return []model.FieldError{{Field: "code.git.revision",
			Message: "type the commit to pin, or follow the repository"}}
	}
	return nil
}

// checkGitProject refuses a git source that names no repository in the library.
//
// The authoring form cannot express one: the picker has no "somewhere else" option and, with an
// empty library, no picker at all. This is the same rule stated where a stale page or a hand-made
// POST meets it, so the refusal is a sentence naming the screen rather than "code.git.url:
// required" — which is what model.Validate would otherwise say, about a field the author has never
// seen.
//
// Deliberately **not** part of ValidateSpec, which is the only intentional difference between the
// two paths. The original reason was that a `Definition` CR had no other way to name a repository —
// requiring one would have refused every GitOps definition that clones anything.
//
// **That reason expired on 2026-09-07**, when `Project` became a CR: a repository can now be
// declared in git, so `projectRef` is expressible on both paths and the exemption is no longer
// necessary. It is kept anyway, and the difference is worth stating precisely because it is now a
// choice rather than a constraint. Moving the check into ValidateSpec would refuse **every existing
// `Definition` CR that carries a bare `spec.code.git.url`**, at the next resync, on clusters where
// nothing has changed — which is the shape of failure this repository has already paid for once,
// when a field removed from a CRD schema turned twelve hosts into none. Tightening it is a
// deliberate migration with a deprecation window, not a tidy-up: the CRD would have to keep `url`
// until the CRs have moved, and something would have to report the ones that had not.
//
// So this stays the screen's rule for now. The invariant table in docs/DESIGN.md records the exemption as
// a compatibility carry-over rather than as a gap.
func checkGitProject(spec model.DefinitionSpec) []model.FieldError {
	if spec.Code.Kind != model.CodeSourceGit || spec.Code.Git == nil {
		return nil
	}
	if spec.Code.Git.ProjectRef != "" {
		return nil
	}
	return []model.FieldError{{
		Field: "code.git.projectRef",
		Message: "pick the repository this job clones. krow clones only repositories registered in " +
			"the library — register one on the Repositories screen if the list is empty.",
	}}
}

// withoutField drops every error on the named fields, for the one case where a check knows a better
// sentence than model.Validate had for the same mistake — or where the field it names is one the
// screen is not currently rendering, so the message would arrive nowhere. Returns a new slice: the
// input is the accumulated error list and mutating it in place would surprise its other appenders.
func withoutField(errs []model.FieldError, fields ...string) []model.FieldError {
	out := make([]model.FieldError, 0, len(errs))
	for _, e := range errs {
		if !slices.Contains(fields, e.Field) {
			out = append(out, e)
		}
	}
	return out
}

// capActiveDeadline applies the instance's ceiling on how long a job may run.
//
// Two effects, and the second is the one that makes the first mean anything. It refuses a value above the
// ceiling, and it *supplies* the ceiling when a job names no timeout at all — because
// ActiveDeadlineSeconds is a pointer and nil means "run until you finish or the node dies". A ceiling that
// only checked explicit values would leave the unbounded case unbounded, and the unbounded case is the one
// you reach by leaving a field blank in a section hidden behind the advanced toggle.
//
// The default is applied rather than reported as an error, and that is deliberate: refusing would block an
// author who never saw the field, on a form where it is behind "Everything". The hint states the ceiling
// when one is configured, and the definition page shows the resulting timeout — so the value is visible
// where somebody would look for it rather than surprising.
//
// Zero means no ceiling, which is every install that predates this.
func (s *Server) capActiveDeadline(spec *model.DefinitionSpec) []model.FieldError {
	if s.MaxActiveDeadline <= 0 {
		return nil
	}
	current := spec.Execution.ActiveDeadlineSeconds
	if current == nil {
		capped := s.MaxActiveDeadline
		spec.Execution.ActiveDeadlineSeconds = &capped
		return nil
	}
	if *current > s.MaxActiveDeadline {
		return []model.FieldError{{
			Field: "execution.activeDeadlineSeconds",
			Message: fmt.Sprintf("this instance caps a job at %d seconds, and %d is longer. Lower it, or "+
				"ask an operator to raise --max-active-deadline.", s.MaxActiveDeadline, *current),
		}}
	}
	return nil
}
