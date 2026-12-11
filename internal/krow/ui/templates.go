package ui

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"krow/internal/krow/jobtemplate"
	"krow/internal/krow/model"
)

// The Templates screen, and what happens when one of its buttons is pressed.
//
// The whole of it is a GET that renders a form. A template creates no row and no custom resource; the
// "one click" is opening the ordinary authoring form with its fields already written, and the save is
// the ordinary POST /jobs with every check unchanged. That is what keeps a template out of the
// product's state: there is no template id on the wire, so the save path cannot tell a job that started
// from one from a job somebody typed.

// TemplatesView is the Templates screen.
type TemplatesView struct {
	Rows []TemplateRow
}

// TemplateRow is one template, ready to render.
type TemplateRow struct {
	Name        string
	DisplayName string
	Description string
	// Runtime is the label to show, and Missing says this instance's catalog does not have it. An
	// operator's catalog.runtimes replaces the shipped directory rather than merging, so a shipped
	// template can name a runtime that is not here, and the row has to say that in place of a button.
	Runtime string
	Missing bool
	// When is one phrase: on demand, or the suggested schedule and that it starts suspended.
	When string
	// Asks is the launch-time questions, by name. Needs is what only the library can supply.
	Asks  []string
	Needs []string
}

// templates renders the list.
func (s *Server) templates(w http.ResponseWriter, r *http.Request) {
	all, err := jobtemplate.All()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v := TemplatesView{Rows: make([]TemplateRow, 0, len(all))}
	for _, t := range all {
		v.Rows = append(v.Rows, s.templateRow(t))
	}
	s.render(w, r, NextPresetsPage(s.nav(r, "Presets", "templates"), v))
}

func (s *Server) templateRow(t jobtemplate.Template) TemplateRow {
	row := TemplateRow{
		Name: t.Name, DisplayName: t.DisplayName, Description: t.Description,
		Runtime: t.Runtime, When: "On demand",
	}
	if rt, ok := s.Catalog.Get(t.Runtime); ok {
		row.Runtime = firstNonEmpty(rt.Metadata.DisplayName, t.Runtime)
	} else {
		row.Missing = true
	}
	if t.Schedule != nil {
		row.When = t.Schedule.Cron + ", created disabled"
	}
	for _, p := range t.Parameters {
		row.Asks = append(row.Asks, p.Name)
	}
	row.Needs = []string{"a repository"}
	if rt, ok := s.Catalog.Get(t.Runtime); ok && rt.Spec.SupportsInventory() {
		row.Needs = append(row.Needs, "an inventory")
	}
	for _, slot := range s.templateSlots(t) {
		row.Needs = append(row.Needs, slot.what)
	}
	return row
}

// templateSlot is one credential a template wants, in the words the screens use for it.
type templateSlot struct {
	what           string
	credentialType string
	// contribution is set for a runtime binding, secret for a secret reference.
	contribution string
	secret       int
}

// templateSlots lists them, reading each binding's type out of the descriptor: a template names a
// contribution and never restates what it accepts, so the two cannot disagree. A contribution the
// runtime does not declare is skipped here and caught by the shipped-template test.
func (s *Server) templateSlots(t jobtemplate.Template) []templateSlot {
	var out []templateSlot
	if rt, ok := s.Catalog.Get(t.Runtime); ok {
		for _, name := range t.Credentials {
			if c, declared := rt.Spec.Contribution(name); declared {
				out = append(out, templateSlot{
					what:           "a " + strings.ToLower(firstNonEmpty(c.Label, c.Name)),
					credentialType: string(c.CredentialType),
					contribution:   name,
				})
			}
		}
	}
	for i, sec := range t.Secrets {
		out = append(out, templateSlot{
			what:           "a " + string(sec.CredentialType) + " credential for " + sec.Destination,
			credentialType: string(sec.CredentialType),
			secret:         i,
		})
	}
	return out
}

// newDefinitionFromTemplate serves GET /jobs/new?template=<name>.
//
// Both refusals are plain text with a sentence in them rather than s.fail's bare status, because the
// status alone does not say which of the two things is wrong, and what fixes each is different.
func (s *Server) newDefinitionFromTemplate(w http.ResponseWriter, r *http.Request, name string) {
	t, err := jobtemplate.Get(name)
	if errors.Is(err, jobtemplate.ErrUnknown) {
		http.Error(w, fmt.Sprintf("There is no job template named %q. The Templates screen lists the ones "+
			"this version of krow ships.", name), http.StatusNotFound)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Refused rather than opened on whichever runtime the picker falls back to: the form would then
	// show Ansible's playbook path and questions over, say, Python, and only the save would object.
	if _, ok := s.Catalog.Get(t.Runtime); !ok {
		http.Error(w, fmt.Sprintf("The job template %q runs on the runtime %q, which this instance's catalog "+
			"does not have. Add that runtime to the catalog, or start from a blank job.", name, t.Runtime),
			http.StatusConflict)
		return
	}
	lib, err := s.pickers(r.Context(), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := s.formFromTemplate(t, lib)
	f = s.withOwnership(r, s.formOptions(f))
	// Here and not in formFromTemplate, because the inventory list is read within the caller's scope by
	// withOwnership and the constructor has no request. withContributions does not read this field, so
	// nothing has to be rendered again.
	if len(f.Inventories) == 1 {
		f.InventoryRef = f.Inventories[0].Name
	}
	f.WithPreview(s.Now)
	f.Notice, f.NoticeKind = templateNotice(s, t, f)
	s.render(w, r, NextFormPage(s.nav(r, "New template", "definitions"), f))
}

// formFromTemplate writes a template's values into a blank form, in the spelling a browser would submit.
//
// **A suggested schedule always starts suspended, and there is no field in a template to say otherwise.**
// A template is the shortest path from nothing to a CronJob, and pressing Create job should not be the
// moment a maintenance play starts running unattended against a fleet somebody picked from a dropdown
// seconds ago. Deciding per template which schedules are destructive enough would be a judgement about
// playbooks krow does not read. The box is on the form and visibly ticked, so resuming is one untick now
// or the Resume button later.
//
// Pickers are preselected only when there is exactly one candidate: with two, choosing either would be
// krow guessing which fleet a play touches, and with none there is nothing to choose.
func (s *Server) formFromTemplate(t jobtemplate.Template, lib LibraryOptions) Form {
	f := NewForm(s.DefaultNamespace, s.runtimeOptions(), lib)
	f.Name, f.DisplayName, f.Description = t.Name, t.DisplayName, t.Description
	f.RuntimeKind, f.RuntimeRef = string(model.RuntimeCatalog), t.Runtime

	f.CodeKind = string(model.CodeSourceGit)
	if len(lib.Projects) == 1 {
		f.applyProject(lib.Projects[0])
	}
	// After the repository, which also carries an entrypoint: that one is a default for whatever job is
	// authored from the repository, and this one names the playbook this template is about.
	f.GitEntrypoint = t.Entrypoint

	f.Requirements = strings.Join(t.Requirements, "\n")
	for _, o := range t.Options {
		if f.OptionValues == nil {
			f.OptionValues = map[string]string{}
		}
		f.OptionValues[o.Name] = o.Value
	}
	for _, p := range t.Parameters {
		f.Params = append(f.Params, ParamRow{
			Name: p.Name, Type: string(p.Type), Default: p.Default,
			Required: boolValue(p.Required), Description: p.Description,
			Options: strings.Join(p.Options, ", "),
		})
	}
	for _, sec := range t.Secrets {
		f.Secrets = append(f.Secrets, SecretRow{
			Name: sec.Name, Key: sec.Key, Target: string(sec.Target), Destination: sec.Destination,
		})
	}
	for _, slot := range s.templateSlots(t) {
		candidates := lib.CredentialsOfType(slot.credentialType)
		if len(candidates) != 1 {
			continue
		}
		if slot.contribution != "" {
			if f.BindingValues == nil {
				f.BindingValues = map[string]string{}
			}
			f.BindingValues[slot.contribution] = candidates[0].Name
		} else {
			f.Secrets[slot.secret].CredentialRef = candidates[0].Name
		}
	}
	f.fillSecretKeys()

	if sc := t.Schedule; sc != nil {
		f.ScheduleMode = scheduleCron
		f.Suspend = true
		f.Cron = sc.Cron
		f.ConcurrencyPolicy = string(sc.ConcurrencyPolicy)
		f.TimeZone = firstNonEmpty(sc.TimeZone, f.TimeZone)
		if sc.StartingDeadlineSeconds > 0 {
			f.StartingDeadline = strconv.FormatInt(sc.StartingDeadlineSeconds, 10)
		}
	}
	f.BackoffLimit = strconv.Itoa(int(t.Execution.BackoffLimit))
	f.ActiveDeadline = strconv.FormatInt(t.Execution.ActiveDeadlineSeconds, 10)
	f.TTL = strconv.Itoa(int(t.Execution.TTLSecondsAfterFinished))
	f.CPURequest, f.CPULimit = t.Resources.CPURequest, t.Resources.CPULimit
	f.MemoryRequest, f.MemoryLimit = t.Resources.MemoryRequest, t.Resources.MemoryLimit
	f.EgressMode = string(t.Network.EgressMode)
	return f
}

// templateNotice says what the form is and what is left to do. A pre-filled form looks finished, so
// without this the first anyone hears of a missing repository is the refusal.
//
// Green only when nothing is left to choose, and even then it says nothing has been saved: a page full
// of values that were not typed reads as a job that already exists.
func templateNotice(s *Server, t jobtemplate.Template, f Form) (string, string) {
	var missing []string
	if f.GitProjectRef == "" {
		missing = append(missing, "a repository")
	}
	if rt, ok := s.Catalog.Get(t.Runtime); ok && rt.Spec.SupportsInventory() && f.InventoryRef == "" {
		missing = append(missing, "an inventory")
	}
	for _, slot := range s.templateSlots(t) {
		chosen := false
		if slot.contribution != "" {
			chosen = f.BindingValues[slot.contribution] != ""
		} else {
			chosen = f.Secrets[slot.secret].CredentialRef != ""
		}
		if !chosen {
			missing = append(missing, slot.what)
		}
	}

	parts := []string{"Started from the template “" + t.DisplayName + "”. Nothing is saved until you press Create job."}
	if len(missing) > 0 {
		parts = append(parts, "Still to choose: "+strings.Join(missing, ", ")+
			". krow cannot invent these; what it could fill in from the library, it has.")
	}
	parts = append(parts, "Check that the entrypoint "+t.Entrypoint+" exists in the repository you pick.")
	if t.Schedule != nil {
		parts = append(parts, "The suggested schedule is filled in and the job will be created disabled, "+
			"so nothing fires until you resume it.")
	}
	if t.Notes != "" {
		parts = append(parts, t.Notes)
	}
	kind := "ok"
	if len(missing) > 0 {
		kind = "warn"
	}
	return strings.Join(parts, " "), kind
}
