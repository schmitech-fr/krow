package ui

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/krow/catalog"
	"krow/internal/krow/jobtemplate"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
)

// The job templates, through the real mux, the real store and the real catalog directory.
//
// A fake library here would prove nothing for the reason the store-shallow-list gotcha records: a fake
// can express a state the process cannot produce. And the shipped catalog rather than a test descriptor,
// because the question is whether what ships works with what ships.

// templateServer is a krow with an empty library, against the catalog this repository ships.
func templateServer(t *testing.T) (*Server, *store.Store, http.Handler) {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "catalog"))
	if err != nil {
		t.Fatal(err)
	}
	loader := catalog.NewLoader(dir)
	if _, err := loader.Reload(); err != nil {
		t.Fatalf("load the shipped catalog: %v", err)
	}
	st := scopedStore(t)
	s := &Server{
		Logger:              slog.New(slog.DiscardHandler),
		Catalog:             loader,
		Defs:                st,
		Applier:             &recordingApplier{},
		DefaultNamespace:    testNamespace,
		DefaultOrganisation: "acme",
	}
	return s, st, s.Routes()
}

// fillLibrary stores exactly one candidate for every picker a template can preselect.
func fillLibrary(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	for name, spec := range map[string]model.CredentialSpec{
		"git-token": {Type: model.CredentialGitToken, Keys: []string{"username", "password"}},
		"hosts":     {Type: model.CredentialSSH, Keys: []string{"username", "ssh-privatekey"}},
		"relay":     {Type: model.CredentialGeneric, Keys: []string{"value"}},
	} {
		spec.SecretName, spec.Managed = model.CredentialSecretName(name), true
		if _, err := st.CreateCredential(ctx, model.Credential{
			ObjectMeta: model.ObjectMeta{Name: name, Namespace: testNamespace, Organisation: "acme"},
			Spec:       spec,
		}); err != nil {
			t.Fatalf("create credential %s: %v", name, err)
		}
	}
	if _, err := st.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "plays", Namespace: testNamespace, Organisation: "acme"},
		Spec: model.ProjectSpec{
			URL:            "https://forge.example.invalid/acme/plays.git",
			DefaultRefKind: model.GitRefBranch, DefaultRevision: "main",
			DefaultEntrypoint: "site.yml", CredentialRef: "git-token",
		},
	}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := st.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "fleet", Namespace: testNamespace, Organisation: "acme"},
		Spec: model.InventorySpec{
			Content:    "edge-01 ansible_host=192.0.2.11\n",
			KnownHosts: "192.0.2.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample000000000000000000000001\n",
		},
	}); err != nil {
		t.Fatalf("create inventory: %v", err)
	}
}

func get(h http.Handler, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	return w
}

// renderedFormValues is what a browser would submit for the authoring form in this page.
//
// Reading the rendered page rather than calling the constructor and encoding its fields is the whole
// value of this helper: this repository has twice shipped a control the handler's tests were happy with
// and the browser did not submit. Standard library only, since the HTML parser is not a direct dependency.
// authoringForm opens the template form, as NextFormPage renders it.
const authoringForm = `<form class="group/form grid gap-4"`

func renderedFormValues(t *testing.T, page string) url.Values {
	t.Helper()
	start := strings.Index(page, authoringForm)
	if start < 0 {
		t.Fatalf("no authoring form in the page: %.300s", page)
	}
	end := strings.Index(page[start:], "</form>")
	if end < 0 {
		t.Fatal("the authoring form does not close")
	}
	dec := xml.NewDecoder(strings.NewReader(page[start : start+end+len("</form>")]))
	dec.Strict, dec.AutoClose, dec.Entity = false, xml.HTMLAutoClose, xml.HTMLEntity

	attr := func(e xml.StartElement, name string) (string, bool) {
		for _, a := range e.Attr {
			if a.Name.Local == name {
				return a.Value, true
			}
		}
		return "", false
	}
	out := url.Values{}
	var selectName, firstOption, chosenOption string
	var inSelect, chose bool
	var textareaName string
	var text strings.Builder
	skip := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("parse the rendered form: %v", err)
		}
		switch e := tok.(type) {
		case xml.StartElement:
			// A <template> is an inert example the browser does not submit.
			if e.Name.Local == "template" {
				skip++
			}
			if skip > 0 {
				continue
			}
			name, _ := attr(e, "name")
			switch e.Name.Local {
			case "input":
				kind, _ := attr(e, "type")
				_, checked := attr(e, "checked")
				if name == "" || ((kind == "checkbox" || kind == "radio") && !checked) {
					continue
				}
				value, _ := attr(e, "value")
				out.Add(name, value)
			case "select":
				selectName, inSelect, chose, firstOption, chosenOption = name, true, false, "", ""
				firstOption = "\x00"
			case "option":
				value, _ := attr(e, "value")
				if firstOption == "\x00" {
					firstOption = value
				}
				if _, sel := attr(e, "selected"); sel {
					chosenOption, chose = value, true
				}
			case "textarea":
				textareaName = name
				text.Reset()
			}
		case xml.CharData:
			if textareaName != "" && skip == 0 {
				text.Write(e)
			}
		case xml.EndElement:
			switch e.Name.Local {
			case "template":
				skip--
			case "select":
				if inSelect && skip == 0 {
					if chose {
						out.Add(selectName, chosenOption)
					} else if firstOption != "\x00" {
						out.Add(selectName, firstOption)
					}
				}
				inSelect = false
			case "textarea":
				if skip == 0 && textareaName != "" {
					out.Add(textareaName, text.String())
				}
				textareaName = ""
			}
		}
	}
}

// TestEveryTemplateSavesAsRenderedWithAFilledLibrary is the promise the screen makes, for every file.
//
// One candidate of everything, press Use, press Create job, and nothing else: the form as rendered goes
// through the real POST /jobs with every check in place, and the job lands. That covers model
// validation, the galaxy pin, the catalog's options and contributions, the inventory check and the
// credential bindings, without this test having to list any of them.
func TestEveryTemplateSavesAsRenderedWithAFilledLibrary(t *testing.T) {
	all, err := jobtemplate.All()
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range all {
		t.Run(tmpl.Name, func(t *testing.T) {
			_, st, h := templateServer(t)
			fillLibrary(t, st)

			page := get(h, "/jobs/new?template="+tmpl.Name)
			if page.Code != http.StatusOK {
				t.Fatalf("GET the form = %d: %s", page.Code, page.Body.String())
			}
			if strings.Contains(page.Body.String(), "Still to choose") {
				t.Errorf("one candidate of everything still left something to choose")
			}
			values := renderedFormValues(t, page.Body.String())

			r := httptest.NewRequest(http.MethodPost, "/jobs", strings.NewReader(values.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusSeeOther {
				t.Fatalf("POST = %d, the form was refused:\n%s", w.Code, refusalsIn(w.Body.String()))
			}

			rows, err := st.List(context.Background(), "", model.AllOrganisations())
			if err != nil || len(rows) != 1 {
				t.Fatalf("list = %d rows, %v", len(rows), err)
			}
			d, err := st.Get(context.Background(), rows[0].UID, model.AllOrganisations())
			if err != nil {
				t.Fatal(err)
			}
			sp := d.Spec
			if d.Name != tmpl.Name || sp.Runtime.Ref != tmpl.Runtime {
				t.Errorf("saved %s on %s", d.Name, sp.Runtime.Ref)
			}
			if sp.Code.Git == nil || sp.Code.Git.Entrypoint != tmpl.Entrypoint {
				t.Errorf("git source = %+v, want the template's entrypoint rather than the repository's", sp.Code.Git)
			}
			if sp.Code.Git != nil && sp.Code.Git.ProjectRef != "plays" {
				t.Errorf("the one repository was not preselected: %+v", sp.Code.Git)
			}
			if sp.InventoryRef != "fleet" {
				t.Errorf("the one inventory was not preselected: %q", sp.InventoryRef)
			}
			if len(sp.Credentials) != len(tmpl.Credentials) {
				t.Errorf("bindings = %+v, want %v", sp.Credentials, tmpl.Credentials)
			}
			if len(sp.Parameters) != len(tmpl.Parameters) {
				t.Errorf("parameters = %d, want %d: a form row lost one", len(sp.Parameters), len(tmpl.Parameters))
			}
			if len(sp.Dependencies.Requirements) != len(tmpl.Requirements) {
				t.Errorf("requirements = %v, want %v", sp.Dependencies.Requirements, tmpl.Requirements)
			}
			if len(sp.Options) != len(tmpl.Options) {
				t.Errorf("options = %+v, want %+v", sp.Options, tmpl.Options)
			}
			if len(sp.SecretRefs) != len(tmpl.Secrets) {
				t.Errorf("secret refs = %+v, want %+v", sp.SecretRefs, tmpl.Secrets)
			}
			if sp.Network.EgressMode != tmpl.Network.EgressMode {
				t.Errorf("egress = %q, want %q", sp.Network.EgressMode, tmpl.Network.EgressMode)
			}
			if sp.Execution.ActiveDeadlineSeconds == nil ||
				*sp.Execution.ActiveDeadlineSeconds != tmpl.Execution.ActiveDeadlineSeconds {
				t.Errorf("deadline = %v, want %d", sp.Execution.ActiveDeadlineSeconds, tmpl.Execution.ActiveDeadlineSeconds)
			}
			if tmpl.Schedule != nil {
				if sp.Schedule == nil || sp.Schedule.Cron != tmpl.Schedule.Cron {
					t.Errorf("schedule = %+v, want %s", sp.Schedule, tmpl.Schedule.Cron)
				}
				if !sp.Suspend {
					t.Error("a template's suggested schedule was created active; it must start suspended")
				}
			} else if sp.Schedule != nil {
				t.Errorf("a template with no schedule produced %+v", sp.Schedule)
			}
		})
	}
}

// refusalsIn pulls the field messages out of a refused page, so a failure names the rule and not 900
// lines of markup.
func refusalsIn(page string) string {
	var out []string
	for rest := page; ; {
		_, after, ok := strings.Cut(rest, `class="ferr"`)
		if !ok {
			break
		}
		_, after, _ = strings.Cut(after, ">")
		msg, tail, _ := strings.Cut(after, "<")
		out = append(out, msg)
		rest = tail
	}
	if len(out) == 0 {
		return page
	}
	return strings.Join(out, "\n")
}

// TestAGETFromATemplateWritesNothing: GET stays free of side effects, which is the rule that stops a
// prefetcher creating jobs. Rendered with a full library, so there is everything needed to write one.
func TestAGETFromATemplateWritesNothing(t *testing.T) {
	_, st, h := templateServer(t)
	fillLibrary(t, st)
	for _, target := range []string{"/templates", "/jobs/new?template=docker-maintenance"} {
		if w := get(h, target); w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", target, w.Code)
		}
	}
	rows, err := st.List(context.Background(), "", model.AllOrganisations())
	if err != nil || len(rows) != 0 {
		t.Fatalf("a GET produced %d definitions (%v)", len(rows), err)
	}
}

func TestAnUnknownTemplateIsNotFoundAndSaysSo(t *testing.T) {
	_, _, h := templateServer(t)
	w := get(h, "/jobs/new?template=no-such-thing")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if body := w.Body.String(); !strings.Contains(body, "no-such-thing") || !strings.Contains(body, "Templates screen") {
		t.Errorf("the 404 does not name the problem and the way out: %q", body)
	}
	// Plain text, because the name is the visitor's own input and it goes straight back out.
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("content type = %q; a reflected name must not be served as markup", ct)
	}
}

// TestATemplateWhoseRuntimeIsNotInTheCatalogSaysSo: catalog.runtimes REPLACES the shipped directory, so
// this is an ordinary state and not a broken install.
func TestATemplateWhoseRuntimeIsNotInTheCatalogSaysSo(t *testing.T) {
	s, _, h := templateServer(t)
	s.Catalog = emptyCatalog(t)

	w := get(h, "/jobs/new?template=update-fleet")
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}
	if !strings.Contains(w.Body.String(), "ansible-2.21") {
		t.Errorf("the refusal does not name the runtime: %q", w.Body.String())
	}
	list := get(h, "/templates").Body.String()
	if strings.Contains(list, "template=update-fleet") {
		t.Error("the list offered Use on a template that cannot open")
	}
	if !strings.Contains(list, "ansible-2.21") {
		t.Error("the list does not say which runtime is missing")
	}
}

// TestThePickersArePreselectedOnlyWhenThereIsOneCandidate: with two, either choice would be krow
// deciding which fleet a play touches.
func TestThePickersArePreselectedOnlyWhenThereIsOneCandidate(t *testing.T) {
	_, st, h := templateServer(t)
	fillLibrary(t, st)
	ctx := context.Background()
	if _, err := st.CreateCredential(ctx, model.Credential{
		ObjectMeta: model.ObjectMeta{Name: "other-hosts", Namespace: testNamespace, Organisation: "acme"},
		Spec: model.CredentialSpec{
			Type: model.CredentialSSH, SecretName: model.CredentialSecretName("other-hosts"), Managed: true,
			Keys: []string{"username", "ssh-privatekey"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "more-plays", Namespace: testNamespace, Organisation: "acme"},
		Spec:       model.ProjectSpec{URL: "https://forge.example.invalid/acme/more.git", DefaultRevision: "main"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "other-fleet", Namespace: testNamespace, Organisation: "acme"},
		Spec:       model.InventorySpec{Content: "edge-02\n"},
	}); err != nil {
		t.Fatal(err)
	}

	page := get(h, "/jobs/new?template=update-fleet").Body.String()
	v := renderedFormValues(t, page)
	for _, field := range []string{"gitProjectRef", "inventoryRef", "credential.machine-identity"} {
		if got := v.Get(field); got != "" {
			t.Errorf("%s = %q with two candidates; nothing should be preselected", field, got)
		}
	}
	for _, want := range []string{"a repository", "an inventory", "a machine credential"} {
		if !strings.Contains(page, want) {
			t.Errorf("the notice does not say %q is still to choose", want)
		}
	}
}

// TestAFormWithNothingInTheLibraryStillOpens: an empty library is how every install starts, and it is
// where a template is most useful. It must say what to register and not preselect anything.
func TestAFormWithNothingInTheLibraryStillOpens(t *testing.T) {
	_, _, h := templateServer(t)
	w := get(h, "/jobs/new?template=wireguard-send-config-mail")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if body := w.Body.String(); !strings.Contains(body, "Still to choose") || !strings.Contains(body, "SMTP_PASSWORD") {
		t.Error("the notice does not list what the library has to supply")
	}
}

// TestASecretRowIsPreselectedOnlyFromItsOwnCredentialType: the repository's git token and the machine
// key are credentials too, and neither is what a play's SMTP password should resolve to.
func TestASecretRowIsPreselectedOnlyFromItsOwnCredentialType(t *testing.T) {
	_, st, h := templateServer(t)
	fillLibrary(t, st)
	v := renderedFormValues(t, get(h, "/jobs/new?template=wireguard-send-config-mail").Body.String())
	if got := v.Get("secret.credentialRef"); got != "relay" {
		t.Errorf("secret credential = %q, want the one generic credential", got)
	}
	if got := v.Get("secret.key"); got != "value" {
		t.Errorf("secret key = %q, want value", got)
	}
}

// TestUncheckingSuspendCreatesAnActiveSchedule pins the box against the other failure: a checkbox whose
// absence means nothing would make "create it suspended" the only thing the form could ever do.
func TestUncheckingSuspendCreatesAnActiveSchedule(t *testing.T) {
	_, st, h := templateServer(t)
	fillLibrary(t, st)
	v := renderedFormValues(t, get(h, "/jobs/new?template=docker-maintenance").Body.String())
	if v.Get("suspend") != "1" {
		t.Fatalf("the suspended box is not ticked on a template's schedule: %q", v.Get("suspend"))
	}
	v.Del("suspend")

	r := httptest.NewRequest(http.MethodPost, "/jobs", strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	rows, err := st.List(context.Background(), "", model.AllOrganisations())
	if err != nil || len(rows) != 1 {
		t.Fatalf("list = %d rows, %v", len(rows), err)
	}
	d, err := st.Get(context.Background(), rows[0].UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if d.Spec.Schedule == nil || d.Spec.Suspend {
		t.Errorf("the box was unticked: schedule = %+v, suspend = %v", d.Spec.Schedule, d.Spec.Suspend)
	}
}

// TestSavingAnEditDoesNotResumeASuspendedSchedule. A template's promise that nothing fires until somebody
// resumes it is worth nothing if correcting the description resumes it, and before this field existed
// on the form that is exactly what every save did: Spec() builds a new spec and nothing carried the flag.
func TestSavingAnEditDoesNotResumeASuspendedSchedule(t *testing.T) {
	_, st, h := templateServer(t)
	fillLibrary(t, st)
	v := renderedFormValues(t, get(h, "/jobs/new?template=docker-maintenance").Body.String())
	r := httptest.NewRequest(http.MethodPost, "/jobs", strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("create = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	rows, err := st.List(context.Background(), "", model.AllOrganisations())
	if err != nil || len(rows) != 1 {
		t.Fatalf("list = %d rows, %v", len(rows), err)
	}
	id := rows[0].UID

	edit := renderedFormValues(t, get(h, "/jobs/"+id+"/edit").Body.String())
	edit.Set("description", "Corrected.")
	r = httptest.NewRequest(http.MethodPost, "/jobs/"+id, strings.NewReader(edit.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("edit = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	d, err := st.Get(context.Background(), id, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if d.Spec.Description != "Corrected." {
		t.Errorf("the edit did not land: %q", d.Spec.Description)
	}
	if !d.Spec.Suspend {
		t.Error("saving an edit resumed a suspended schedule")
	}
}

// TestOnlyAnAuthorReachesTheTemplates goes through the guard and the real route table: a policy naming
// the wrong pattern would otherwise pass TestEveryRouteHasAnExplicitPolicy and still not be the rule.
func TestOnlyAnAuthorReachesTheTemplates(t *testing.T) {
	id := newFakeIdentity()
	viewer := id.add("vera", model.RoleViewer)
	cookie, _ := id.session(viewer)
	s, _, _ := templateServer(t)
	s.Identity = id
	h := s.Guard(s.Routes())

	r := httptest.NewRequest(http.MethodGet, "/templates", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("viewer GET /templates = %d, want 403", w.Code)
	}
}

// TestTheScreenListsEveryTemplate: the list is the only way to discover a template, so a row that went
// missing would be a shipped file nobody can reach.
func TestTheScreenListsEveryTemplate(t *testing.T) {
	_, _, h := templateServer(t)
	w := get(h, "/templates")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	all, err := jobtemplate.All()
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range all {
		if !strings.Contains(w.Body.String(), "/jobs/new?template="+tmpl.Name) {
			t.Errorf("no Use link for %s", tmpl.Name)
		}
	}
}

// TestNoTemplateIsPrefilledWithAResolvedSecret: a rendered form may show a preview of the Secret behind a
// chosen credential, which is how SecretRow.ResolvesTo works, but a value naming one must never be a
// control the browser submits. The field does not exist on the template, and this keeps it off the wire.
func TestNoTemplateIsPrefilledWithAResolvedSecret(t *testing.T) {
	_, st, h := templateServer(t)
	fillLibrary(t, st)
	all, err := jobtemplate.All()
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range all {
		v := renderedFormValues(t, get(h, "/jobs/new?template="+tmpl.Name).Body.String())
		for name, values := range v {
			for _, value := range values {
				if strings.Contains(value, model.CredentialSecretName("relay")) ||
					strings.Contains(value, model.CredentialSecretName("hosts")) {
					t.Errorf("%s: control %s submits a resolved Secret name: %q", tmpl.Name, name, value)
				}
			}
		}
	}
}

// TestShippedTemplatesNameADeclaredContribution: the screen skips an unknown contribution rather than
// inventing a slot, so a typo in a file would otherwise become a job with no machine credential.
func TestShippedTemplatesNameADeclaredContribution(t *testing.T) {
	s, _, _ := templateServer(t)
	all, err := jobtemplate.All()
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range all {
		rt, ok := s.Catalog.Get(tmpl.Runtime)
		if !ok {
			t.Errorf("%s: the shipped catalog has no runtime %q", tmpl.Name, tmpl.Runtime)
			continue
		}
		for _, name := range tmpl.Credentials {
			c, declared := rt.Spec.Contribution(name)
			if !declared || c.When != model.ContributionCredential {
				t.Errorf("%s: %s declares no credential contribution %q", tmpl.Name, tmpl.Runtime, name)
			}
		}
	}
}
