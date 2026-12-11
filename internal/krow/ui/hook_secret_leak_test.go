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

// A definition's webhook secrets are the whole authorisation for launching it: the hook routes are
// deliberately unscoped, because a delivery carries no principal. So the page that prints them must
// print them for the row it is editing and for nothing else.
//
// The hole this pins was real. `updateDefinition` pinned the namespace from the row and left the
// *name* as submitted, and a refused save re-renders the form — so a POST naming somebody else's job
// plus one field guaranteed to fail validation answered 422 with that job's three secrets on the
// page, the GitLab one being a plaintext token an attacker can simply replay.
func TestARefusedSaveCannotPrintAnotherDefinitionsHookSecrets(t *testing.T) {
	st := scopedStore(t)

	mine := model.Definition{Spec: definitionSpecForHookTest()}
	mine.Name, mine.Namespace = "my-report", "krow-jobs"
	created, err := st.Create(context.Background(), mine)
	if err != nil {
		t.Fatalf("store the definition: %v", err)
	}

	victim := model.Definition{Spec: definitionSpecForHookTest()}
	victim.Name, victim.Namespace = "deploy-prod", "krow-jobs"
	if _, err := st.Create(context.Background(), victim); err != nil {
		t.Fatalf("store the victim definition: %v", err)
	}

	s := &Server{
		Logger:           slog.New(slog.DiscardHandler),
		Defs:             st,
		Catalog:          emptyCatalog(t),
		DefaultNamespace: "krow-jobs",
		WebhookSecret:    "s3cr3t",
	}

	// A save that names the victim and is guaranteed to be refused: an unparseable cron.
	form := url.Values{}
	form.Set("name", "deploy-prod")
	form.Set("displayName", "Mine")
	form.Set("codeSource", "snippet")
	form.Set("snippetFilename", "main.py")
	form.Set("snippetContent", "print(1)")
	form.Set("runtimeKind", "catalog")
	form.Set("runtimeRef", "python-3.12")
	form.Set("scheduleMode", "cron")
	form.Set("cron", "not a cron expression")

	r := httptest.NewRequest(http.MethodPost, "/jobs/"+created.UID, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", created.UID)

	rec := httptest.NewRecorder()
	s.updateDefinition(rec, r)

	body := rec.Body.String()
	for _, e := range model.ForgeEngines() {
		leaked := webhookSecretForEngine("s3cr3t", "krow-jobs", "deploy-prod", e)
		if strings.Contains(body, leaked) {
			t.Errorf("the refusal printed %s's secret for deploy-prod", e)
		}
		if strings.Contains(body, "/hooks/"+string(e)+"/deploy-prod") {
			t.Errorf("the refusal printed the %s hook URL for deploy-prod", e)
		}
	}
	// The page is still the edit page for the row that was actually addressed, so its own secrets
	// are what belongs on it — the fix must not be "show nothing", which would break the screen.
	if !strings.Contains(body, webhookSecretForEngine("s3cr3t", "krow-jobs", "my-report", model.ForgeGitHub)) {
		t.Error("the refused form no longer shows the edited job's own hook secret")
	}
}

// The other half of the same rule, at the one place that builds the block: with no name from a row,
// no secret is printed. Fail-closed, so a handler that forgets to pin the identity shows nothing
// rather than something.
func TestTheHookBlockIsEmptyWithoutANameReadFromTheRow(t *testing.T) {
	s := &Server{
		Logger:           slog.New(slog.DiscardHandler),
		Catalog:          emptyCatalog(t),
		DefaultNamespace: "krow-jobs",
		WebhookSecret:    "s3cr3t",
	}
	// A form carrying a name in the ordinary field and nothing pinned by a handler.
	got := s.formOptions(Form{Name: "deploy-prod"})
	if len(got.Hooks) != 0 {
		t.Errorf("hooks = %+v, want none: the name did not come from a row", got.Hooks)
	}
	got = s.formOptions(Form{Name: "deploy-prod", HookName: "deploy-prod"})
	if len(got.Hooks) != len(model.ForgeEngines()) {
		t.Errorf("hooks = %d, want one per engine when the handler pinned the name", len(got.Hooks))
	}
}

func definitionSpecForHookTest() model.DefinitionSpec {
	spec := model.DefinitionSpec{
		Code: model.CodeSource{
			Kind:    model.CodeSourceSnippet,
			Snippet: &model.SnippetSource{Filename: "main.py", Content: "print(1)"},
		},
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
	}
	spec.Defaults()
	return spec
}
