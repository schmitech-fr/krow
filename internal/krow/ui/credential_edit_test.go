package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Tests for editing a credential, which is two operations behind one button: change what it says,
// and replace the material behind it.
//
// The reason it exists at all is that rotating used to mean forgetting and re-adding, and forgetting
// is *refused* while a definition still references the credential — so correcting a known_hosts that
// did not cover a host meant detaching the job, forgetting, re-adding and re-attaching. Four steps
// where the problem was one field.
//
// What these pin is the seam between the two operations. They must not be able to become each other:
// an empty form must never touch the cluster, and a filled one must replace every key rather than
// merge, because krow cannot read what it would be merging with.

// recordingSecrets is a SecretWriter that remembers rather than calls. It cannot be a partial
// implementation — port.SecretWriter is deliberately small and every method has to exist — which is
// the point: adding a read method to that interface would break this file too.
type recordingSecrets struct {
	created  []port.SecretRequest
	replaced []port.SecretRequest
	deleted  []string
}

func (f *recordingSecrets) Create(_ context.Context, req port.SecretRequest) error {
	f.created = append(f.created, req)
	return nil
}

func (f *recordingSecrets) Replace(_ context.Context, req port.SecretRequest) error {
	f.replaced = append(f.replaced, req)
	return nil
}

func (f *recordingSecrets) Delete(_ context.Context, _, name string) error {
	f.deleted = append(f.deleted, name)
	return nil
}

// editableCredential stores one credential and returns the server that can edit it.
func editableCredential(t *testing.T, allowSecrets bool) (*Server, *recordingSecrets, model.Credential) {
	t.Helper()
	st := scopedStore(t)
	secrets := &recordingSecrets{}
	cred, err := st.CreateCredential(context.Background(), model.Credential{
		ObjectMeta: model.ObjectMeta{Name: "fleet-ssh", Namespace: "krow-jobs"},
		Spec: model.CredentialSpec{
			DisplayName: "Fleet SSH",
			Description: "before",
			Type:        model.CredentialSSH,
			SecretName:  model.CredentialSecretName("fleet-ssh"),
			Managed:     true,
			Keys:        []string{"ssh-privatekey", "username"},
		},
	})
	if err != nil {
		t.Fatalf("create credential: %v", err)
	}
	return &Server{
		Logger:              slog.New(slog.DiscardHandler),
		Defs:                st,
		Secrets:             secrets,
		DefaultNamespace:    "krow-jobs",
		AllowSecretCreation: allowSecrets,
	}, secrets, cred
}

// editableTokenCredential is the same fixture over a git token: the type whose Secret kind requires
// two keys, which is what a partial rotation has to be tested against.
func editableTokenCredential(t *testing.T) (*Server, *recordingSecrets, model.Credential) {
	t.Helper()
	st := scopedStore(t)
	secrets := &recordingSecrets{}
	cred, err := st.CreateCredential(context.Background(), model.Credential{
		ObjectMeta: model.ObjectMeta{Name: "forge-token", Namespace: "krow-jobs"},
		Spec: model.CredentialSpec{
			DisplayName: "Forge token",
			Type:        model.CredentialGitToken,
			SecretName:  model.CredentialSecretName("forge-token"),
			Managed:     true,
			Keys:        []string{"username", "password"},
		},
	})
	if err != nil {
		t.Fatalf("create credential: %v", err)
	}
	return &Server{
		Logger:              slog.New(slog.DiscardHandler),
		Defs:                st,
		Secrets:             secrets,
		DefaultNamespace:    "krow-jobs",
		AllowSecretCreation: true,
	}, secrets, cred
}

// rotating is a stored machine credential holding the named keys, for the rotation form's view.
func rotating(keys ...string) model.Credential {
	return model.Credential{
		ObjectMeta: model.ObjectMeta{Name: "fleet-ssh", Namespace: "krow-jobs"},
		Spec:       model.CredentialSpec{Type: model.CredentialSSH, Keys: keys},
	}
}

func submitEdit(t *testing.T, s *Server, id string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/library/credentials/"+id,
		strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	s.updateCredential(w, r)
	return w
}

// TestEditingOnlyTheTextNeverTouchesTheCluster.
//
// The two halves are gated differently on purpose: an instance that may not write Secrets may still
// fix a description. Conflating them would mean an operator who turned secret creation off could no
// longer correct a typo, which is not what that switch is about — and it would put an API call on a
// path that has no business making one.
func TestEditingOnlyTheTextNeverTouchesTheCluster(t *testing.T) {
	// Secret creation *off*, which is the stricter case and must still allow this.
	s, secrets, cred := editableCredential(t, false)

	w := submitEdit(t, s, cred.UID, url.Values{
		"displayName": {"Fleet SSH (prod)"},
		"description": {"after"},
	})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body: %s", w.Code, w.Body.String())
	}
	if len(secrets.replaced)+len(secrets.created)+len(secrets.deleted) != 0 {
		t.Errorf("a text-only edit reached the cluster: replaced=%d created=%d deleted=%d",
			len(secrets.replaced), len(secrets.created), len(secrets.deleted))
	}

	got, err := s.Defs.GetCredential(context.Background(), cred.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.DisplayName != "Fleet SSH (prod)" || got.Spec.Description != "after" {
		t.Errorf("text not saved: %+v", got.Spec)
	}
	// And the key list is untouched, because no value was submitted.
	if strings.Join(got.Spec.Keys, ",") != "ssh-privatekey,username" {
		t.Errorf("keys = %v, want the stored pair — a text edit must not rewrite the key list",
			got.Spec.Keys)
	}
}

// TestRotatingReplacesTheSecretUnderItsDerivedName, and records the new key list.
//
// The name is the one derived when the credential was created and is read back from storage, never
// from the request: that is what keeps every definition already referencing it working, and what
// makes a crafted POST unable to point the rotation at another object.
func TestRotatingReplacesTheSecretUnderItsDerivedName(t *testing.T) {
	s, secrets, cred := editableCredential(t, true)

	w := submitEdit(t, s, cred.UID, url.Values{
		"displayName":           {"Fleet SSH"},
		"value.ssh-privatekey":  {"-----BEGIN OPENSSH PRIVATE KEY-----"},
		"value.username":        {"ansible"},
		"value.become-password": {"sudo-secret"},
	})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body: %s", w.Code, w.Body.String())
	}
	if len(secrets.replaced) != 1 {
		t.Fatalf("Replace called %d times, want 1", len(secrets.replaced))
	}
	req := secrets.replaced[0]
	if req.Name != model.CredentialSecretName("fleet-ssh") {
		t.Errorf("replaced Secret %q, want the name derived from the credential", req.Name)
	}
	if req.Namespace != "krow-jobs" {
		t.Errorf("replaced in namespace %q", req.Namespace)
	}
	if len(secrets.created) != 0 {
		t.Error("Create was called as well as Replace; the rotation must be one operation")
	}

	// The key list follows the material, because a rotation may legitimately change it — here a
	// become-password is new, and a library still advertising the old pair would be describing a
	// Secret that no longer matches it.
	got, err := s.Defs.GetCredential(context.Background(), cred.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	// As a set. The order is the credential type's own field order, which is meaningful to the form
	// and to nothing here — asserting it would pin a detail of a different component.
	keys := map[string]bool{}
	for _, k := range got.Spec.Keys {
		keys[k] = true
	}
	for _, want := range []string{"ssh-privatekey", "username", "become-password"} {
		if !keys[want] {
			t.Errorf("keys = %v, missing %q of the three that were submitted", got.Spec.Keys, want)
		}
	}
	if len(got.Spec.Keys) != 3 {
		t.Errorf("keys = %v, want exactly the three submitted — a rotation replaces the list rather "+
			"than merging with what was there", got.Spec.Keys)
	}
}

// TestTheEditFormSaysAValueIsSetWithoutEchoingOne.
//
// Reported as "when I click edit the value should be here, even hidden, to show it has already been
// assigned — currently I see nothing". Both halves of that are requirements and they pull against
// each other: the screen has to say a value exists, and it must never contain one. krow cannot read
// back what it wrote, so the only truthful indicator is metadata it recorded itself —
// CredentialSpec.Keys, written when the material was written.
//
// So: dots as a placeholder, a sentence for each state, and no value anywhere. The fixture's
// credential holds ssh-privatekey and username and *not* known_hosts, which is the interesting
// case: an optional key somebody believes they filled in and did not.
func TestTheEditFormSaysAValueIsSetWithoutEchoingOne(t *testing.T) {
	view := (&Server{}).fieldsForRotation(rotating("ssh-privatekey", "username"))
	html := render(t, NextCredentialFields(view))

	// A key with material behind it: dots, and a sentence saying what they mean. Dots alone would
	// be indistinguishable from a value somebody typed.
	if !strings.Contains(html, `placeholder="`+mask+`"`) {
		t.Errorf("no masked placeholder on a key that has material:\n%s", html)
	}
	if !strings.Contains(html, "On record — not shown") {
		t.Errorf("the dots are not explained; an unexplained indicator is a guess:\n%s", html)
	}
	// And the negative, which is the half that answers a real question: known_hosts was never
	// written, and the only thing that says so today is a failed run.
	if !strings.Contains(html, "Not set.") {
		t.Errorf("a key with no material says nothing about it:\n%s", html)
	}

	// The placeholder is a fixed run of dots. A length that tracked the value would be krow
	// disclosing something about a secret — and it has no value to measure in the first place.
	for _, keys := range [][]string{{"username"}, {"username", "ssh-privatekey", "known_hosts"}} {
		got := (&Server{}).fieldsForRotation(rotating(keys...)).Mask("username")
		if got != mask {
			t.Errorf("mask for %v = %q, want the fixed run of dots", keys, got)
		}
	}

	// The add form is unchanged: no placeholder, no sentence. There is nothing on record for a
	// credential that does not exist yet, and dots there would be an indicator of nothing.
	fresh := render(t, NextCredentialFields((&Server{}).fieldsFor(model.CredentialSSH)))
	if strings.Contains(fresh, mask) || strings.Contains(fresh, "on record") {
		t.Errorf("the add form claims something is on record:\n%s", fresh)
	}
	// A value attribute is what would actually leak, so it is asserted separately from the
	// placeholder: no input on either form may carry one.
	for name, page := range map[string]string{"rotation": html, "add": fresh} {
		if strings.Contains(page, `value="`) {
			t.Errorf("the %s form renders a value attribute on a credential input; krow has no "+
				"value to put there and must never look as though it does:\n%s", name, page)
		}
	}
}

// TestAPartialRotationIsRefusedBeforeAnythingIsDeleted.
//
// The bug the dots made likely, and it destroyed credentials. Replace is Delete-then-Create of the
// whole Secret, so filling in one field and leaving the rest blank does not rotate one key — it
// drops the others. For `ssh-auth` and `basic-auth` the apiserver refuses the Create and the old
// Secret is *already gone*; for an Opaque type the Create succeeds and the key list silently
// shrinks, because nothing on this path calls CredentialSpec.Validate and the store validates
// nothing either.
//
// Merging is impossible — krow cannot read what it would merge with — and a patch method is the one
// thing port.SecretWriter must not grow. So the submission is refused before the delete, naming the
// keys, with nothing touched.
func TestAPartialRotationIsRefusedBeforeAnythingIsDeleted(t *testing.T) {
	// A git token, because it is the type with more than one *required* key: kubernetes.io/basic-auth
	// demands username and password together. An SSH credential requires only the key since the two
	// SSH types merged — a clone credential has no username to give — so it is no longer the example
	// that exercises this path.
	s, secrets, cred := editableTokenCredential(t)

	// Only the password is filled in, so the submission cannot produce a complete credential.
	w := submitEdit(t, s, cred.UID, url.Values{
		"value.password": {"ghp_replacement"},
	})
	if len(secrets.replaced)+len(secrets.deleted)+len(secrets.created) != 0 {
		t.Fatalf("the Secret was touched by a rotation that could not have completed: "+
			"replaced=%d deleted=%d created=%d",
			len(secrets.replaced), len(secrets.deleted), len(secrets.created))
	}
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want a redirect carrying the refusal", w.Code)
	}
	loc, err := url.QueryUnescape(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	// Back to the form it was submitted from, not to the list: the values are gone either way, and
	// landing on a list reads as a save that failed afterwards.
	if !strings.HasPrefix(loc, "/credentials/"+cred.UID+"/edit") {
		t.Errorf("the refusal did not come back to the edit form: %s", loc)
	}
	for _, want := range []string{"username", "nothing was deleted", cred.Spec.SecretName} {
		if !strings.Contains(loc, want) {
			t.Errorf("the refusal does not mention %q: %s", want, loc)
		}
	}

	// And the row is untouched, key list included.
	got, gerr := s.Defs.GetCredential(context.Background(), cred.UID, model.AllOrganisations())
	if gerr != nil {
		t.Fatal(gerr)
	}
	if strings.Join(got.Spec.Keys, ",") != "username,password" {
		t.Errorf("keys = %v, want the stored pair — a refused rotation must change nothing",
			got.Spec.Keys)
	}

	// The complete submission still goes through, so the check narrows nothing that worked.
	w = submitEdit(t, s, cred.UID, url.Values{
		"value.username": {"ci-bot"},
		"value.password": {"ghp_replacement"},
	})
	if w.Code != http.StatusSeeOther || len(secrets.replaced) != 1 {
		t.Errorf("a complete rotation was refused: %d, replaced=%d", w.Code, len(secrets.replaced))
	}
}

// TestAnOptionalKeyMayStillBeDropped is the other side of the refusal, and it is deliberate.
//
// known_hosts is optional, and rotating a credential *without* it is a legitimate thing to want —
// moving to a host whose key is verified from the image, for instance. Refusing every key that was
// previously present would make the check a lock rather than a guard, so only the keys the type
// cannot work without are enforced. The form says the rest are dropped.
func TestAnOptionalKeyMayStillBeDropped(t *testing.T) {
	s, secrets, cred := editableCredential(t, true)

	w := submitEdit(t, s, cred.UID, url.Values{
		"value.ssh-privatekey": {"key"},
		"value.username":       {"ansible"},
	})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d: dropping an optional key must be allowed", w.Code)
	}
	if len(secrets.replaced) != 1 {
		t.Fatalf("Replace called %d times, want 1", len(secrets.replaced))
	}
	got, err := s.Defs.GetCredential(context.Background(), cred.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Keys) != 2 {
		t.Errorf("keys = %v, want the two submitted: the key list follows the material",
			got.Spec.Keys)
	}
}

// TestTheEditFormCannotRenameRetypeOrRepointACredential.
//
// The four fields a submission must not move: the name (which the Secret's name is derived from),
// the type (which decides the key set and what it may be bound to), the Secret name itself, and the
// organisation (which is who may see it). None has a field on the form — this asserts that sending
// them anyway changes nothing, because "there is no input for it" is a property of the template and
// this is a property of the handler.
func TestTheEditFormCannotRenameRetypeOrRepointACredential(t *testing.T) {
	s, secrets, cred := editableCredential(t, true)

	submitEdit(t, s, cred.UID, url.Values{
		"name":         {"someone-elses"},
		"type":         {"git-token"},
		"secretName":   {"someone-elses-secret"},
		"organisation": {"another-org"},
		// Every key the *stored* type requires, so the rotation path actually runs and the Secret
		// name it uses can be inspected. Filling in only the private key would now be refused by the
		// pre-flight check — see TestAPartialRotationIsRefusedBeforeAnythingIsDeleted — and this test
		// is about which object the rotation points at, not about whether it happens.
		"value.ssh-privatekey": {"x"},
		"value.username":       {"deploy"},
		// A key belonging to the type it tried to become. It must be ignored: the allowlist comes
		// from the *stored* type, so a smuggled type cannot smuggle its keys in behind it.
		"value.password": {"y"},
	})

	got, err := s.Defs.GetCredential(context.Background(), cred.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "fleet-ssh" {
		t.Errorf("name = %q; a submitted name renamed the credential", got.Name)
	}
	if got.Spec.Type != model.CredentialSSH {
		t.Errorf("type = %q; a submitted type changed the key set", got.Spec.Type)
	}
	if got.Spec.SecretName != model.CredentialSecretName("fleet-ssh") {
		t.Errorf("secret name = %q; it must stay derived from the credential's own name",
			got.Spec.SecretName)
	}
	if len(secrets.replaced) != 1 || secrets.replaced[0].Name != model.CredentialSecretName("fleet-ssh") {
		t.Errorf("the rotation was pointed at %v, not at the credential's own Secret", secrets.replaced)
	}
	for _, k := range got.Spec.Keys {
		if k == "password" {
			t.Error("a key from the smuggled type was written; the allowlist must come from the " +
				"stored type and not from the body")
		}
	}
}

// TestRotationIsRefusedWhenKrowMayNotWriteSecrets, and says so instead of half-doing it.
//
// The credential's text is not saved either in that case: reporting "saved" while the material the
// user actually came to change was refused is the kind of half-success that gets discovered at the
// next run.
func TestRotationIsRefusedWhenKrowMayNotWriteSecrets(t *testing.T) {
	s, secrets, cred := editableCredential(t, false)

	w := submitEdit(t, s, cred.UID, url.Values{
		"description":          {"after"},
		"value.ssh-privatekey": {"x"},
	})
	if len(secrets.replaced) != 0 {
		t.Error("the Secret was replaced on an instance that may not write Secrets")
	}
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want a redirect carrying the refusal", w.Code)
	}
	if !strings.Contains(w.Header().Get("Location"), "problem=credential") {
		t.Errorf("the refusal is not reported to the user: %s", w.Header().Get("Location"))
	}

	got, err := s.Defs.GetCredential(context.Background(), cred.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Description != "before" {
		t.Error("the text was saved while the rotation was refused; a partial save reads as success")
	}
}

// TestARepositoryScreenListsOnlyDefinitionsTheCallerMaySee.
//
// The store query is by namespace and repository name and knows nothing about organisations, so
// without the scope filter this screen would be a way to learn that another organisation's jobs
// exist — by name, from a repository two organisations happen to share. Not-found rather than
// filtered-with-a-count, like every other scoped read: a count is itself a disclosure.
func TestARepositoryScreenListsOnlyDefinitionsTheCallerMaySee(t *testing.T) {
	st := scopedStore(t)
	s := &Server{
		Logger: slog.New(slog.DiscardHandler), Defs: st,
		Secrets: &recordingSecrets{}, DefaultNamespace: "krow-jobs",
	}

	names, err := s.definitionsInScope(
		httptest.NewRequest(http.MethodGet, "/library/projects/x", nil),
		"krow-jobs", []string{"never-created"})
	if err != nil {
		t.Fatalf("filtering a name that does not exist must not error: %v", err)
	}
	if len(names) != 0 {
		t.Errorf("got %v, want nothing: a definition the caller cannot read is absent, not listed", names)
	}
}

// refusingDelete fails the way a cluster without `deletecollection` does: at the delete, having
// removed nothing.
type refusingDelete struct{ recordingSecrets }

func (f *refusingDelete) Replace(_ context.Context, _ port.SecretRequest) error {
	return errors.New("krow may not delete Secrets in that namespace")
}

// losingMaterial fails the other way: the delete succeeded and the create did not.
type losingMaterial struct{ recordingSecrets }

func (f *losingMaterial) Replace(_ context.Context, _ port.SecretRequest) error {
	return fmt.Errorf("%w: apiserver said no", port.ErrSecretMaterialLost)
}

// TestTheTwoRotationFailuresSayOppositeThings.
//
// Replace is Delete then Create, and reporting both the same way is how somebody gets sent to
// check a cluster that is fine. A refusal at the delete — `secrets.allowDeletion` off, which is the
// chart's default — changed nothing at all. A failure at the create means the credential has no
// material behind it and every screen still lists it as if it had.
//
// This was live before it was a test: the first version printed "may now be missing" for a delete
// that was refused, over a Secret that was exactly where it had always been.
func TestTheTwoRotationFailuresSayOppositeThings(t *testing.T) {
	for _, tc := range []struct {
		name         string
		writer       port.SecretWriter
		wantContains string
		wantAbsent   string
	}{
		{
			name:         "refused at the delete, nothing changed",
			writer:       &refusingDelete{},
			wantContains: "untouched",
			wantAbsent:   "no material behind it",
		},
		{
			name:         "the material is genuinely gone",
			writer:       &losingMaterial{},
			wantContains: "no material behind it",
			wantAbsent:   "untouched",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, cred := editableCredential(t, true)
			s.Secrets = tc.writer

			// A complete submission, because these two failures are about what happens *at* the
			// Replace: an incomplete one is now refused before it, which is a third message and a
			// different test.
			w := submitEdit(t, s, cred.UID, url.Values{
				"value.ssh-privatekey": {"x"},
				"value.username":       {"deploy"},
			})
			loc, err := url.QueryUnescape(w.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(loc, tc.wantContains) {
				t.Errorf("message does not say %q:\n%s", tc.wantContains, loc)
			}
			if strings.Contains(loc, tc.wantAbsent) {
				t.Errorf("message wrongly says %q:\n%s", tc.wantAbsent, loc)
			}
		})
	}
}

// TestAnUppercaseRepositoryNameComesBackToTheFormWithWhatWasTyped.
//
// Reported as "I got the error message after creation", and that reading was the bug rather than a
// misunderstanding: nothing had been created — validation runs before the insert — but the refusal
// redirected to the library *list*, which is exactly where a save that failed afterwards would have
// left you. Everything typed was gone with it.
//
// 422 and the form, like the job form has always done. The status matters as much as the body: a
// 303 to the list is a different outcome to a browser, to the back button, and to the CI check.
func TestAnUppercaseRepositoryNameComesBackToTheFormWithWhatWasTyped(t *testing.T) {
	st := scopedStore(t)
	s := &Server{
		Logger: slog.New(slog.DiscardHandler), Defs: st,
		Secrets: &recordingSecrets{}, DefaultNamespace: "krow-jobs",
	}

	form := url.Values{
		"name":            {"Schmitech-Hosts"},
		"url":             {"https://github.com/acme/infra.git"},
		"defaultRevision": {"main"},
		"description":     {"the fleet"},
	}
	r := httptest.NewRequest(http.MethodPost, "/library/projects", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.createProject(w, r)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 — a redirect to the list reads as a save that went wrong "+
			"after the fact", w.Code)
	}
	body := w.Body.String()
	// The values are still in the page, so the one bad field is the only thing to fix.
	for _, want := range []string{"Schmitech-Hosts", "https://github.com/acme/infra.git", "the fleet"} {
		if !strings.Contains(body, want) {
			t.Errorf("the form came back without %q; everything typed has to survive a refusal", want)
		}
	}
	// And nothing was stored.
	projects, err := st.ListProjects(context.Background(), "krow-jobs", model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 0 {
		t.Errorf("%d repositories were created by a refused submission", len(projects))
	}
}

// TestTheEditFormLetsTheTextBeChangedAndSaysNothingIsRotated.
//
// Reported as "when I edit a credential I see neither its name nor its description, and I cannot
// edit a secret". The first half was a real defect and it was one character: the display name and
// the description were rendered through textField's *non*-editable branch — a disabled box plus a
// hidden field — which was inherited from the definition form, where the same helper renders a name
// that is baked into every emitted object and must not move. Neither of these is: they reach no
// manifest, and updateCredential has always read both out of the body. So the screen whose reason
// for existing is "this credential is wrong, here is the correction" collected two values nothing
// could change, and a credential registered without a display name showed two empty greyed-out
// boxes — which reads as a page that failed to load.
//
// The second half is not a defect and must not become one: a value cannot be edited because krow
// cannot read what it wrote, so there is nothing to edit *from*. It can only be replaced, all keys
// at once. TestAPartialRotationIsRefusedBeforeAnythingIsDeleted is that rule; this asserts the form
// says so out loud rather than looking like a field that failed to prefill.
func TestTheEditFormLetsTheTextBeChangedAndSaysNothingIsRotated(t *testing.T) {
	s, _, cred := editableCredential(t, true)

	r := httptest.NewRequest(http.MethodGet, "/credentials/"+cred.UID+"/edit", nil)
	r.SetPathValue("id", cred.UID)
	w := httptest.NewRecorder()
	s.editCredential(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	// A real input carrying the stored value: the editable branch of textField is the only one that
	// puts the name attribute on a visible text input.
	for _, want := range []string{
		`type="text" name="displayName" value="Fleet SSH"`,
		`type="text" name="description" value="before"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the edit form does not offer %s as an editable field:\n%s", want, body)
		}
	}
	// And not the disabled-plus-hidden pair, which is what made them look broken.
	if strings.Contains(body, `<input type="hidden" name="displayName"`) {
		t.Errorf("the display name is still submitted from a hidden field, so the visible box is "+
			"decoration:\n%s", body)
	}
	// The values half is present and honest: dots, and the sentence saying what they mean.
	if !strings.Contains(body, "On record — not shown") {
		t.Errorf("the form does not say which keys have material behind them:\n%s", body)
	}
	if strings.Contains(body, `name="value.ssh-privatekey" value=`) {
		t.Fatalf("a credential value was echoed into the form:\n%s", body)
	}

	// And the round trip: what the form offers, the handler saves.
	if code := submitEdit(t, s, cred.UID, url.Values{
		"displayName": {"Fleet SSH (prod)"},
		"description": {"after"},
	}).Code; code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", code)
	}
	got, err := s.Defs.GetCredential(context.Background(), cred.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.DisplayName != "Fleet SSH (prod)" || got.Spec.Description != "after" {
		t.Errorf("the text the form offers is not what is saved: %+v", got.Spec)
	}
}

// TestTheTextOfACredentialIsEditableWhereSecretsCannotBeWritten.
//
// The page rendered *nothing* — a heading and a warning box — when --allow-secret-creation was off,
// because the whole form was inside that condition. Meanwhile updateCredential's own refusal on that
// path says "The description and display name can still be changed": the screen and the handler
// disagreed, and the screen was the pessimistic one.
//
// The distinction the flag draws is between registering material and not. A credential *is* a Secret
// krow created, so an instance that cannot write one cannot add a credential — the add form is
// correctly absent. Rewriting text touches no cluster, so only the "Replace the values" half is
// gated.
func TestTheTextOfACredentialIsEditableWhereSecretsCannotBeWritten(t *testing.T) {
	s, secrets, cred := editableCredential(t, false)

	r := httptest.NewRequest(http.MethodGet, "/credentials/"+cred.UID+"/edit", nil)
	r.SetPathValue("id", cred.UID)
	w := httptest.NewRecorder()
	s.editCredential(w, r)

	body := w.Body.String()
	if !strings.Contains(body, `type="text" name="description"`) {
		t.Errorf("with secret creation off the form has no description field at all, so a typo in "+
			"a credential is permanent:\n%s", body)
	}
	if !strings.Contains(body, "Save credential") {
		t.Errorf("the form cannot be submitted:\n%s", body)
	}
	// The half that would be refused is not offered. A form whose every submission is refused is
	// worse than a form that says what it cannot do — which is the argument the add form already
	// makes by being absent.
	if strings.Contains(body, `name="value.`) {
		t.Errorf("the form offers value inputs on an instance that cannot write a Secret:\n%s", body)
	}
	if strings.Contains(body, "Replace the values") {
		t.Errorf("the rotation half is still advertised:\n%s", body)
	}
	// And the notice says why, rather than leaving the missing section to be noticed.
	if !strings.Contains(body, "--allow-secret-creation") {
		t.Errorf("nothing on the page explains why the values cannot be replaced:\n%s", body)
	}

	if code := submitEdit(t, s, cred.UID, url.Values{"description": {"after"}}).Code; code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", code)
	}
	if len(secrets.replaced)+len(secrets.created)+len(secrets.deleted) != 0 {
		t.Error("a text-only edit reached the cluster")
	}
}

// TestABrowsersLineEndingsDoNotReachTheSecret.
//
// The bug this pins was reported as "failed to connect to host via ssh: Host key verification
// failed — I followed the doc and it still fails", and the user was right: the doc was fine and the
// product was wrong.
//
// The HTML form-submission algorithm normalises every newline in a textarea to CRLF. So `known_hosts`
// and `ssh-privatekey` arrive with a `\r` on every line however they were pasted, and krow wrote those
// bytes into the Secret unchanged. OpenSSH parses known_hosts line by line, which puts the `\r` inside
// the base64 key blob — the entry matches no host, the pod sets BatchMode=yes so nothing can prompt,
// and every play fails against every host. What made it invisible from outside is that the *key* still
// worked: PEM was defined with CRLF, so authentication succeeded and only the host key check failed,
// which reads exactly like a known_hosts somebody got wrong. And krow cannot show the file to prove
// otherwise, because it never reads back what it wrote.
//
// The body below is what a browser actually sends — verified against Chrome, which encodes a
// textarea's newlines as %0D%0A.
//
// Only the private key is left of the two multiline values this guarded. known_hosts moved to the
// inventory, where the same normalisation happens at that form's boundary — see
// TestABrowsersLineEndingsDoNotReachTheInventory. The asymmetry that made the original bug invisible
// is worth restating: PEM is defined with CRLF, so the key kept working and only the host key check
// failed, which reads exactly like a known_hosts somebody got wrong.
func TestABrowsersLineEndingsDoNotReachTheSecret(t *testing.T) {
	s, secrets, cred := editableCredential(t, true)

	if code := submitEdit(t, s, cred.UID, url.Values{
		"value.username":       {"ansible"},
		"value.ssh-privatekey": {"-----BEGIN OPENSSH PRIVATE KEY-----\r\nb3BlbnNzaA==\r\n-----END OPENSSH PRIVATE KEY-----"},
	}).Code; code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", code)
	}
	if len(secrets.replaced) != 1 {
		t.Fatalf("Replace called %d times, want 1", len(secrets.replaced))
	}
	got := secrets.replaced[0].Values

	for _, key := range []string{"ssh-privatekey"} {
		if bytes.ContainsRune(got[key], '\r') {
			t.Errorf("%s reached the Secret with a carriage return: %q", key, string(got[key]))
		}
		// A final newline, which OpenSSH requires of a private key and every known_hosts writer emits.
		if !bytes.HasSuffix(got[key], []byte("\n")) {
			t.Errorf("%s has no trailing newline: %q", key, string(got[key]))
		}
	}
	// The value itself is byte-for-byte what was pasted. Normalising line endings must not become
	// normalising the value: krow does not know what a private key is and must not start guessing.
	const wantKey = "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaA==\n-----END OPENSSH PRIVATE KEY-----\n"
	if string(got["ssh-privatekey"]) != wantKey {
		t.Errorf("ssh-privatekey = %q, want %q", string(got["ssh-privatekey"]), wantKey)
	}

	// A single-line value is passed through untouched, and in particular gains no trailing newline. A
	// password is bytes, and ansible reads --vault-password-file's first line whole: appending to one
	// would be krow editing a secret it does not understand.
	s2, secrets2, cred2 := editableCredential(t, true)
	if code := submitEdit(t, s2, cred2.UID, url.Values{
		"value.username":        {"ansible"},
		"value.ssh-privatekey":  {"key\n"},
		"value.become-password": {"trailing space and no newline "},
	}).Code; code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", code)
	}
	if got := string(secrets2.replaced[0].Values["become-password"]); got != "trailing space and no newline " {
		t.Errorf("a single-line value was edited on the way in: %q", got)
	}
}

// Audit BUG-7: the edit form is the recovery screen for a credential whose Secret the list badges as
// gone, and it used to say a value was on record for each key. It now says the Secret is missing and
// shows no dots.
func TestTheEditFormSaysWhenTheSecretIsGone(t *testing.T) {
	s, _, cred := editableCredential(t, true)
	s.SecretsPresent = stubInventory{names: nil} // the cluster holds no Secret at all

	r := httptest.NewRequest(http.MethodGet, "/credentials/"+cred.UID+"/edit", nil)
	r.SetPathValue("id", cred.UID)
	rec := httptest.NewRecorder()
	s.editCredential(rec, r)
	body := rec.Body.String()

	if !strings.Contains(body, "no longer in the cluster") {
		t.Errorf("the edit form does not say the Secret is gone:\n%s", body)
	}
	if strings.Contains(body, `placeholder="`+mask+`"`) || strings.Contains(body, "On record — not shown") {
		t.Error("the edit form still claims a value is on record over a missing Secret")
	}
}
