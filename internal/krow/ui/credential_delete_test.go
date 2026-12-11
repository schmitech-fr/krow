package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// Deleting a credential that jobs still reference.
//
// It used to be refused outright, and that was the wrong shape: a credential nobody should be using
// any more — a leaked key, a closed account — could not be removed until every job referencing it had
// been edited first. Nothing running breaks, because a pod that has started already holds the material,
// and the definitions report the breakage themselves through the derived status. The refusal was what
// made that message unreachable.

// TestAReferencedCredentialIsNotDeletedOnTheFirstPress. The press asks — naming the jobs it would break
// and the name to type — and nothing is touched. Asked by the common confirmation now, which a delete
// answers in its handler because only the handler knows which jobs these are.
func TestAReferencedCredentialIsNotDeletedOnTheFirstPress(t *testing.T) {
	s, secrets, cred := credentialWithAJobUsingIt(t)

	w := submitDelete(t, s, cred.UID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want the question (200)", w.Code)
	}
	if len(secrets.deleted) != 0 {
		t.Error("the first press deleted the Secret")
	}
	if _, err := s.Defs.GetCredential(context.Background(), cred.UID, model.AllOrganisations()); err != nil {
		t.Errorf("the first press deleted the credential row: %v", err)
	}
	body := w.Body.String()
	for _, want := range []string{"etl-nightly", "next run", `name="confirm_name"`, "fleet-ssh"} {
		if !strings.Contains(body, want) {
			t.Errorf("the question does not carry %q", want)
		}
	}
}

// TestAnUnusedCredentialIsNotDeletedOnTheFirstPressEither: krow never reads a credential back, so the
// Secret is the thing at stake even when nothing uses it — and a wrong name is not a confirmation.
func TestAnUnusedCredentialIsNotDeletedOnTheFirstPressEither(t *testing.T) {
	s, secrets, cred := editableCredential(t, true)

	w := submitDelete(t, s, cred.UID, nil)
	if w.Code != http.StatusOK || len(secrets.deleted) != 0 {
		t.Fatalf("first press: status %d, %d deletes; want the question and none", w.Code, len(secrets.deleted))
	}
	if !strings.Contains(w.Body.String(), "not used by any job") {
		t.Error("the question does not say the credential is unused")
	}
	if w = submitDelete(t, s, cred.UID, url.Values{confirmNameField: {"something-else"}}); len(secrets.deleted) != 0 ||
		!strings.Contains(w.Body.String(), "That is not the name") {
		t.Fatal("a mistyped name deleted the credential, or was not told it was wrong")
	}
	w = submitDelete(t, s, cred.UID, url.Values{confirmNameField: {cred.Name}})
	if w.Code != http.StatusSeeOther || len(secrets.deleted) != 1 {
		t.Fatalf("the typed name: status %d, %d deletes; want 303 and one", w.Code, len(secrets.deleted))
	}
}

// TestAReferencedCredentialIsDeletedOnceTheNameIsTyped is the behaviour that did not exist at all before
// credentials in use could be deleted.
func TestAReferencedCredentialIsDeletedOnceTheNameIsTyped(t *testing.T) {
	s, secrets, cred := credentialWithAJobUsingIt(t)

	w := submitDelete(t, s, cred.UID, url.Values{confirmNameField: {cred.Name}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body: %s", w.Code, w.Body.String())
	}
	if len(secrets.deleted) != 1 {
		t.Fatalf("Delete called %d times, want 1 — a confirmed delete must reach the cluster", len(secrets.deleted))
	}
	if _, err := s.Defs.GetCredential(context.Background(), cred.UID, model.AllOrganisations()); err == nil {
		t.Error("the credential row survived a confirmed delete")
	}
}

// TestTheRowSaysWhatDeletingItWouldBreak — before the button, not after. The information existed only
// inside the delete handler, where it was used to say no.
func TestTheRowSaysWhatDeletingItWouldBreak(t *testing.T) {
	row := CredentialRow{Name: "fleet-ssh", UsedBy: []string{"etl-nightly", "deploy-prod"}}
	if !row.Breaks() {
		t.Fatal("a credential with two jobs using it does not report that it breaks anything")
	}
	if got := row.UsedByList(); got != "etl-nightly, deploy-prod" {
		t.Errorf("UsedByList = %q", got)
	}
	if (CredentialRow{Name: "unused"}).Breaks() {
		t.Error("an unused credential claims deleting it would break something")
	}
}

// TestTheOrganisationIsOnTheSecretKrowWrites. The label is what answers "what belongs to this team",
// and it has to be on the Secret as much as on the workloads — a credential is the object an
// organisation most wants to be able to account for.
func TestTheOrganisationIsOnTheSecretKrowWrites(t *testing.T) {
	cred := model.Credential{ObjectMeta: model.ObjectMeta{Name: "fleet-ssh", Organisation: "platform"}}
	labels := credentialLabels(cred)
	if labels[model.LabelOrganisation] != "platform" {
		t.Errorf("labels = %v, want the organisation on it", labels)
	}
	// managed-by has to survive: it is the authorisation the delete selector stands on, and losing it
	// would make the Secret undeletable by krow rather than merely unattributed.
	if labels["app.kubernetes.io/managed-by"] != "krow" {
		t.Errorf("the managed-by label was lost: %v", labels)
	}

	// And absent when there is no organisation. A label with an empty value would claim the object
	// belongs to an organisation named "", which is the invisible-row state 0007 ended.
	if _, ok := credentialLabels(model.Credential{})[model.LabelOrganisation]; ok {
		t.Error("an unowned credential carries an empty organisation label")
	}
}

// ---------------------------------------------------------------------------

// credentialWithAJobUsingIt stores a credential and a definition that references it.
func credentialWithAJobUsingIt(t *testing.T) (*Server, *recordingSecrets, model.Credential) {
	t.Helper()
	s, secrets, cred := editableCredential(t, true)

	spec := model.DefinitionSpec{
		Code: model.CodeSource{
			Kind:    model.CodeSourceSnippet,
			Snippet: &model.SnippetSource{Filename: "site.yml", Content: "- hosts: all\n"},
		},
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "ansible-2.21"},
		Credentials: []model.CredentialBinding{{
			Contribution: "machine-identity", CredentialRef: cred.Name,
			SecretName: cred.Spec.SecretName, Keys: []string{"username", "ssh-privatekey"},
		}},
	}
	spec.Defaults()
	d := model.Definition{Spec: spec}
	d.Name, d.Namespace = "etl-nightly", cred.Namespace
	if _, err := s.Defs.Create(context.Background(), d); err != nil {
		t.Fatalf("store the definition using the credential: %v", err)
	}
	return s, secrets, cred
}

func submitDelete(t *testing.T, s *Server, id string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	if form == nil {
		form = url.Values{}
	}
	r := httptest.NewRequest(http.MethodPost, "/credentials/"+id+"/delete",
		strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	s.deleteCredential(w, r)
	return w
}

// TestTheDeleteWarningNeverNamesAnotherOrganisationsJobs.
//
// The Used by column runs its answer through the scope, so a definition in another organisation is
// dropped and the row reads "—". The delete warning did not, and interpolated the raw list — so
// pressing Delete on a credential the screen had just called unused replied with the names of another
// organisation's jobs, to the one caller the scope exists to hide them from. Both halves matter: the
// names are useful only for jobs you can go and fix, and the *count* is what decides whether to go
// ahead, so it is still reported.
func TestTheDeleteWarningNeverNamesAnotherOrganisationsJobs(t *testing.T) {
	// Two visible, three hidden.
	if got := describeUsers([]string{"etl-nightly", "docs-site"}, 5); got !=
		"etl-nightly and docs-site, and 3 more in other organisations" {
		t.Errorf("describeUsers = %q", got)
	}
	// All hidden: the caller learns that something uses it, and nothing about what.
	got := describeUsers(nil, 2)
	if !strings.Contains(got, "2 job") || strings.Contains(got, "etl") {
		t.Errorf("describeUsers = %q, want a count and no names", got)
	}
	// Nothing hidden: no count, because "and 0 more" is noise.
	if got := describeUsers([]string{"etl-nightly"}, 1); got != "etl-nightly" {
		t.Errorf("describeUsers = %q, want the bare name", got)
	}
}
