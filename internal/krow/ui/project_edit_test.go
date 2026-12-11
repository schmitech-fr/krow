package ui

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// Tests for editing a repository that is already registered.
//
// Reported as "I want to be able to edit a repository I have already added", and the reason it was a
// dead end rather than a missing form is worth keeping: correcting a URL, a moved default branch or a
// repository that has become private meant *forgetting* the row and registering it again — and
// forgetting takes the name with it, which is what every definition authored from the repository
// recorded as its provenance. Since the job form's picker became the only way to choose a git source,
// an uncorrectable row is an uncorrectable job.
//
// What these pin is the boundary of the edit. Three fields must be unreachable from the body — the
// name, the namespace and the organisation — and the *jobs* must be unreachable too: a definition
// copied these values when it was saved, which is what makes an emitted manifest reproducible.

// editableProject stores one repository, its git credential, and returns the server that can edit it.
func editableProject(t *testing.T) (*Server, model.Project) {
	t.Helper()
	st := scopedStore(t)
	ctx := context.Background()
	if _, err := st.CreateCredential(ctx, model.Credential{
		ObjectMeta: model.ObjectMeta{Name: "git-infra", Namespace: "krow-jobs"},
		Spec: model.CredentialSpec{
			Type: model.CredentialGitToken, SecretName: model.CredentialSecretName("git-infra"),
			Managed: true, Keys: []string{"username", "password"},
		},
	}); err != nil {
		t.Fatalf("create credential: %v", err)
	}
	// And one that cannot authenticate a clone, for the refusal below.
	if _, err := st.CreateCredential(ctx, model.Credential{
		ObjectMeta: model.ObjectMeta{Name: "ledger-db", Namespace: "krow-jobs"},
		Spec: model.CredentialSpec{
			Type: model.CredentialGeneric, SecretName: model.CredentialSecretName("ledger-db"),
			Managed: true, Keys: []string{"dsn"},
		},
	}); err != nil {
		t.Fatalf("create credential: %v", err)
	}
	p, err := st.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "infra", Namespace: "krow-jobs"},
		Spec: model.ProjectSpec{
			Description:     "before",
			URL:             "https://github.com/acme/infra.git",
			DefaultRevision: "master",
			CredentialRef:   "git-infra",
		},
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return &Server{
		Logger: slog.New(slog.DiscardHandler), Defs: st, DefaultNamespace: "krow-jobs",
	}, p
}

func submitProjectEdit(t *testing.T, s *Server, id string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/repositories/"+id, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	s.updateProject(w, r)
	return w
}

// storedProject reads a repository back with no scope restriction, which is what makes an assertion
// about a *stored* value rather than about what one reader can see.
func storedProject(t *testing.T, s *Server, id string) model.Project {
	t.Helper()
	p, err := s.Defs.GetProject(context.Background(), id, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestARepositoryCanBeCorrectedAndKeepsItsName.
//
// The reason for the test is the second half. The name is what a definition recorded as where it came
// from — DefinitionsUsingProject reads it, the repository page lists it, and the mirrored ConfigMap is
// called after it — so a rename would empty that list rather than move it. It is not offered on the
// form; this asserts that a body carrying one anyway is ignored rather than obeyed, because a form
// field is not a boundary.
func TestARepositoryCanBeCorrectedAndKeepsItsName(t *testing.T) {
	s, p := editableProject(t)

	w := submitProjectEdit(t, s, p.UID, url.Values{
		"name":              {"renamed"},
		"displayName":       {"Infrastructure"},
		"description":       {"after"},
		"url":               {"https://github.com/acme/infrastructure.git"},
		"defaultRevision":   {"main"},
		"defaultPath":       {"terraform"},
		"defaultEntrypoint": {"main.tf"},
		"credentialRef":     {"git-infra"},
	})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body: %s", w.Code, w.Body.String())
	}

	got := storedProject(t, s, p.UID)
	if got.Name != "infra" {
		t.Errorf("name = %q, want it unchanged: a rename would orphan every definition that "+
			"recorded this repository as its provenance", got.Name)
	}
	if got.Spec.URL != "https://github.com/acme/infrastructure.git" ||
		got.Spec.DefaultRevision != "main" || got.Spec.Description != "after" ||
		got.Spec.DefaultPath != "terraform" || got.Spec.DefaultEntrypoint != "main.tf" ||
		got.Spec.DisplayName != "Infrastructure" {
		t.Errorf("the edit did not reach the row: %+v", got.Spec)
	}
	// And the redirect says the templates following it moved with it (package follow).
	notice, kind := outcomeNotice(url.Values{"saved": {"project-updated"}})
	if kind != "ok" || !strings.Contains(notice, "follow it are re-applied") {
		t.Errorf("the confirmation does not say the following templates were re-applied: %q", notice)
	}
}

// TestARepositoryEditCannotMoveItToAnotherOrganisation.
//
// Ownership is a transfer and not an edit, exactly as for a credential: the form renders no picker,
// store.UpdateProject has no column for it, and a crafted body is ignored. The interesting failure is
// the silent one — a repository moved to an organisation nobody in it chose would vanish from the
// screen of the person who just edited it.
func TestARepositoryEditCannotMoveItToAnotherOrganisation(t *testing.T) {
	s, p := editableProject(t)
	if p.Organisation != "" {
		t.Fatalf("fixture owner = %q, want the empty pre-organisation owner", p.Organisation)
	}

	w := submitProjectEdit(t, s, p.UID, url.Values{
		"organisation": {"another-org"},
		"url":          {"https://github.com/acme/infra.git"},
	})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body: %s", w.Code, w.Body.String())
	}
	if got := storedProject(t, s, p.UID); got.Organisation != "" {
		t.Errorf("organisation = %q; a submission must not be able to transfer a repository",
			got.Organisation)
	}
}

// TestAnotherOrganisationsRepositoryCannotBeEdited.
//
// store.UpdateProject takes no scope — it is `UPDATE … WHERE id = ?` — so the scoped read at the top
// of the handler is the whole of the authorisation. This is the same defect deleteProject carried
// until 2026-08-03, when it destroyed any repository whose id reached it; a write path that reads
// unscoped is the shape to look for.
func TestAnotherOrganisationsRepositoryCannotBeEdited(t *testing.T) {
	s, _ := editableProject(t)
	// A repository that belongs to one organisation, and a reader who belongs to another.
	s.Identity = stubIdentity{}
	p, err := s.Defs.CreateProject(context.Background(), model.Project{
		ObjectMeta: model.ObjectMeta{
			Name: "theirs", Namespace: "krow-jobs", Organisation: "owners",
		},
		Spec: model.ProjectSpec{URL: "https://github.com/acme/infra.git"},
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	r := httptest.NewRequest(http.MethodPost, "/repositories/"+p.UID,
		strings.NewReader(url.Values{"url": {"https://evil.example/x.git"}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", p.UID)
	r = r.WithContext(withPrincipal(r.Context(), member("strangers")))
	w := httptest.NewRecorder()
	s.updateProject(w, r)

	if w.Code == http.StatusSeeOther {
		t.Fatalf("the edit was accepted across an organisation boundary")
	}
	if got := storedProject(t, s, p.UID); got.Spec.URL != "https://github.com/acme/infra.git" {
		t.Errorf("url = %q, want it untouched", got.Spec.URL)
	}
}

// TestARepositoryEditWithACredentialThatCannotCloneIsRefusedAndChangesNothing.
//
// The same check the registration form makes, in the same words, because an edit that could point a
// repository at a database password while the add form refused one would be a second door into the
// state the first door exists to prevent. The whole submission is refused rather than the one field
// dropped: a partially applied form is worse than a rejected one.
func TestARepositoryEditWithACredentialThatCannotCloneIsRefusedAndChangesNothing(t *testing.T) {
	s, p := editableProject(t)

	w := submitProjectEdit(t, s, p.UID, url.Values{
		"url":           {"https://github.com/acme/infra.git"},
		"description":   {"after"},
		"credentialRef": {"ledger-db"},
	})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "cannot authenticate a git clone") {
		t.Errorf("the refusal does not say why the credential was rejected:\n%s", body)
	}
	// Back on the form with what was typed, not on the list: nothing was saved, and a message over
	// the list reads as a save that went wrong afterwards.
	if !strings.Contains(body, `value="after"`) {
		t.Errorf("the refused form lost what was typed:\n%s", body)
	}
	got := storedProject(t, s, p.UID)
	if got.Spec.CredentialRef != "git-infra" || got.Spec.Description != "before" {
		t.Errorf("a refused edit changed the row: %+v", got.Spec)
	}
}

// TestARepositoryWithNoURLIsRefused, which is model.ProjectSpec.Validate's rule reaching this path.
//
// Worth its own test because the edit handler deliberately skips model.ValidateName — the name is the
// stored one — and a handler that skipped one validator is a handler somebody could have written to
// skip both. The URL is the field that makes a repository a repository.
func TestARepositoryWithNoURLIsRefused(t *testing.T) {
	s, p := editableProject(t)

	w := submitProjectEdit(t, s, p.UID, url.Values{"url": {""}, "description": {"after"}})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body: %s", w.Code, w.Body.String())
	}
	if got := storedProject(t, s, p.UID); got.Spec.URL == "" {
		t.Error("the stored URL was cleared by a submission that was refused")
	}
}

// TestTheRepositoryEditFormShowsWhatIsStoredAndNoNameField.
//
// The form is the whole feature: a screen that renders empty inputs over a stored row is the defect
// this was reported as on the credential form beside it. And the name is a fact rather than an input,
// because a disabled box is a control that looks like a mistake — the reason it cannot change is
// written next to it instead.
func TestTheRepositoryEditFormShowsWhatIsStoredAndNoNameField(t *testing.T) {
	s, p := editableProject(t)

	r := httptest.NewRequest(http.MethodGet, "/repositories/"+p.UID+"/edit", nil)
	r.SetPathValue("id", p.UID)
	w := httptest.NewRecorder()
	s.editProject(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		`value="https://github.com/acme/infra.git"`, // the URL as registered
		`value="master"`,                       // the branch it follows, which is the thing that moves
		`value="before"`,                       // the description
		`action="/repositories/` + p.UID + `"`, // posting to the update route
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the edit form does not carry %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, `name="name"`) {
		t.Errorf("the form offers a name field; a rename would orphan every definition authored "+
			"from this repository:\n%s", body)
	}
	// The stored credential is the selected option rather than a name in prose.
	if !strings.Contains(body, `value="git-infra" selected`) {
		t.Errorf("the picker does not preselect the stored credential:\n%s", body)
	}
	// And the page says which templates the edit reaches.
	if !strings.Contains(body, "following templates") {
		t.Errorf("the form does not say the edit reaches the following templates:\n%s", body)
	}
}

// TestTheEditFormSaysWhenTheStoredCredentialIsNotOffered.
//
// A <select> can only show what it was given, so a repository whose credential has been forgotten —
// or belongs to an organisation this reader cannot see — renders with "None — public repository"
// selected. That reads as a fact about the repository and is one save away from becoming one: a
// private repository krow then tries to clone anonymously.
func TestTheEditFormSaysWhenTheStoredCredentialIsNotOffered(t *testing.T) {
	s, p := editableProject(t)
	stored := storedProject(t, s, p.UID)
	stored.Spec.CredentialRef = "was-forgotten"
	if err := s.Defs.UpdateProject(context.Background(), stored); err != nil {
		t.Fatalf("update project: %v", err)
	}

	r := httptest.NewRequest(http.MethodGet, "/repositories/"+p.UID+"/edit", nil)
	r.SetPathValue("id", p.UID)
	w := httptest.NewRecorder()
	s.editProject(w, r)

	body := w.Body.String()
	if !strings.Contains(body, "was-forgotten") {
		t.Errorf("the form does not name the credential the row still references:\n%s", body)
	}
	if !strings.Contains(body, "not in the library") {
		t.Errorf("the form does not say the picker cannot offer it, so the empty selection reads "+
			"as the repository being public:\n%s", body)
	}
}
