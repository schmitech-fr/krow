package ui

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/krow/auth"
	"krow/internal/krow/catalog"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/store"
)

// The one-screen launch, through the real mux and the real Guard with a real store.
//
// Through the mux because this codebase has already shipped a button that passed every handler test and
// did nothing: a fragment tested by calling its handler is a fragment whose middleware is untested, and a
// CSRF refusal is exactly what such a test cannot see. With a real store because the reuse rule reads what
// a row *comes back as*, and a fake that keeps a field the store drops would prove nothing.

const quickRunOrg, quickRunOtherOrg = "org-a", "org-b"

const quickRunPython = `
apiVersion: krow.dev/v1alpha1
kind: Runtime
metadata:
  name: python-3.14
spec:
  fileExtension: .py
  image:
    repository: docker.io/library/python
    digest: sha256:0000000000000000000000000000000000000000000000000000000000000002
  command: ["python"]
  codeMountPath: /krow/code
  argsTemplate: ["{{ .CodePath }}"]
`

// quickRunIdentity adds to fakeIdentity the two things this test needs and it deliberately lacks:
// memberships, because scope is what is under test, and organisations, because checkOwnership asks.
type quickRunIdentity struct {
	*fakeIdentity
	memberships map[string]map[string]model.Role
}

func (i quickRunIdentity) MembershipsOf(_ context.Context, id string) (map[string]model.Role, error) {
	return i.memberships[id], nil
}

func (i quickRunIdentity) ListOrganisations(context.Context) ([]model.Organisation, error) {
	return []model.Organisation{namedOrg(quickRunOrg, "alpha"), namedOrg(quickRunOtherOrg, "beta")}, nil
}

type quickRunFixture struct {
	t       *testing.T
	s       *Server
	st      *store.Store
	app     *recordingApplier
	id      quickRunIdentity
	handler http.Handler
	cookie  string
	csrf    string
}

// newQuickRun is a server with both runtimes and no library, signed in as an author of org-a.
func newQuickRun(t *testing.T) *quickRunFixture {
	t.Helper()
	dir := t.TempDir()
	ansible := strings.Replace(contributionCatalog, "spec:\n", "spec:\n  fileExtension: .yml\n", 1)
	for name, body := range map[string]string{"ansible.yaml": ansible, "python.yaml": quickRunPython} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write the catalog: %v", err)
		}
	}
	loader := catalog.NewLoader(dir)
	if _, err := loader.Reload(); err != nil {
		t.Fatalf("load the catalog: %v", err)
	}

	id := quickRunIdentity{fakeIdentity: newFakeIdentity(), memberships: map[string]map[string]model.Role{}}
	st := scopedStore(t)
	app := &recordingApplier{}
	s := &Server{
		Logger: slog.New(slog.DiscardHandler), Identity: id, Throttle: auth.NewThrottle(),
		Defs: st, Catalog: loader, DefaultNamespace: testNamespace, Applier: app,
	}
	f := &quickRunFixture{t: t, s: s, st: st, app: app, id: id, handler: s.Guard(s.Routes())}
	f.signIn("ana", model.RoleAuthor)
	return f
}

// signIn replaces the session with an account of this role, a member of org-a.
func (f *quickRunFixture) signIn(username string, role model.Role) {
	a := f.id.add(username, role)
	f.id.memberships[a.UID] = map[string]model.Role{quickRunOrg: role}
	f.cookie, f.csrf = f.id.session(a)
}

func (f *quickRunFixture) repository(name, org, credential string) model.Project {
	f.t.Helper()
	p, err := f.st.CreateProject(f.t.Context(), model.Project{
		ObjectMeta: model.ObjectMeta{Name: name, Namespace: testNamespace, Organisation: org},
		Spec: model.ProjectSpec{
			URL: "https://github.com/acme/" + name + ".git", DefaultRefKind: model.GitRefBranch,
			DefaultRevision: "main", DefaultEntrypoint: "site.yml", CredentialRef: credential,
		},
	})
	if err != nil {
		f.t.Fatalf("create repository: %v", err)
	}
	return p
}

func (f *quickRunFixture) credential(name, org string, kind model.CredentialType, keys ...string) {
	f.t.Helper()
	_, err := f.st.CreateCredential(f.t.Context(), model.Credential{
		ObjectMeta: model.ObjectMeta{Name: name, Namespace: testNamespace, Organisation: org},
		Spec:       model.CredentialSpec{Type: kind, SecretName: "krow-cred-" + name, Keys: keys},
	})
	if err != nil {
		f.t.Fatalf("create credential: %v", err)
	}
}

func (f *quickRunFixture) inventory(name string) {
	f.t.Helper()
	_, err := f.st.CreateInventory(f.t.Context(), model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: name, Namespace: testNamespace, Organisation: quickRunOrg},
		Spec: model.InventorySpec{
			Content:    "[edge]\nedge-01 ansible_host=10.0.0.1\n",
			KnownHosts: "10.0.0.1 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDemoNotARealHostKey000000000000000001\n",
		},
	})
	if err != nil {
		f.t.Fatalf("create inventory: %v", err)
	}
}

func (f *quickRunFixture) get(path string, headers ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: f.cookie})
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// post submits as a browser does, CSRF token included, unless the body says otherwise.
func (f *quickRunFixture) post(path string, body url.Values) *httptest.ResponseRecorder {
	f.t.Helper()
	body = cloneValues(body)
	if !body.Has(csrfField) {
		body.Set(csrfField, f.csrf)
	}
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body.Encode()))
	r.Host = "krow.test"
	r.Header.Set("Origin", "http://krow.test")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: f.cookie})
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func cloneValues(v url.Values) url.Values {
	out := url.Values{}
	for k, vals := range v {
		out[k] = vals
	}
	return out
}

func (f *quickRunFixture) rows() []model.Definition {
	f.t.Helper()
	rows, err := f.st.List(f.t.Context(), "", model.AllOrganisations())
	if err != nil {
		f.t.Fatalf("list definitions: %v", err)
	}
	return rows
}

func (f *quickRunFixture) wantNothingHappened() {
	f.t.Helper()
	if rows := f.rows(); len(rows) != 0 {
		f.t.Errorf("%d rows exist after a refusal, want none: %s", len(rows), rows[0].Name)
	}
	if len(f.app.launches) != 0 {
		f.t.Errorf("launched %v after a refusal", f.app.launches)
	}
}

func ansiblePress(inventory, machine string) url.Values {
	return url.Values{
		"gitEntrypoint":               {"site.yml"},
		"runtimeRef":                  {"ansible-2.21"},
		"inventoryRef":                {inventory},
		"credential.machine-identity": {machine},
	}
}

func pythonPress(entrypoint string) url.Values {
	return url.Values{"gitEntrypoint": {entrypoint}, "runtimeRef": {"python-3.14"}}
}

// selected reports whether the page marks this option as chosen.
func selected(html, value string) bool {
	return strings.Contains(html, `<option value="`+value+`" selected>`)
}

// --- preselection ---------------------------------------------------------------------------------

func TestTheOnlyCandidateIsPreselected(t *testing.T) {
	f := newQuickRun(t)
	f.credential("git-infra", quickRunOrg, model.CredentialGitToken, "username", "password")
	f.credential("fleet-hosts", quickRunOrg, model.CredentialSSH, "username", "ssh-privatekey")
	f.inventory("edge")
	f.repository("infra", quickRunOrg, "git-infra")

	w := f.get("/repositories/infra/run")
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", w.Code, w.Body.String())
	}
	html := w.Body.String()
	for _, want := range []string{"git-infra", "fleet-hosts", "edge", "ansible-2.21"} {
		if !selected(html, want) {
			t.Errorf("%s is the only candidate and is not preselected:\n%s", want, html)
		}
	}
	// A credential of the wrong kind is not a candidate, so it cannot make the picker ambiguous.
	if !strings.Contains(html, `name="credential.vault-password"`) || selected(html, "fleet-hosts-vault") {
		t.Errorf("the vault picker is missing or wrong:\n%s", html)
	}
}

func TestWithTwoCandidatesNothingIsPreselected(t *testing.T) {
	f := newQuickRun(t)
	f.credential("hosts-a", quickRunOrg, model.CredentialSSH, "username", "ssh-privatekey")
	f.credential("hosts-b", quickRunOrg, model.CredentialSSH, "username", "ssh-privatekey")
	f.inventory("edge")
	f.inventory("core")
	f.repository("infra", quickRunOrg, "")

	html := f.get("/repositories/infra/run").Body.String()
	for _, value := range []string{"hosts-a", "hosts-b", "edge", "core"} {
		if selected(html, value) {
			t.Errorf("%s is preselected with another candidate beside it:\n%s", value, html)
		}
	}
}

// A repository registered with no credential said it is public. One git credential existing somewhere in
// the library does not change that, and mounting it into the clone would be a choice nobody made.
func TestAPublicRepositoryStaysPublicWithOneGitCredentialOnOffer(t *testing.T) {
	f := newQuickRun(t)
	f.credential("git-other", quickRunOrg, model.CredentialGitToken, "username", "password")
	f.repository("infra", quickRunOrg, "")

	html := f.get("/repositories/infra/run").Body.String()
	if selected(html, "git-other") {
		t.Errorf("a public repository was given a credential:\n%s", html)
	}
}

func TestTheRuntimeOpensOnWhatTheEntrypointSaysThenOnWhatTheRepositoryUses(t *testing.T) {
	f := newQuickRun(t)
	p := f.repository("infra", quickRunOrg, "")
	if html := f.get("/repositories/infra/run").Body.String(); !selected(html, "ansible-2.21") {
		t.Errorf("site.yml did not open on the runtime declaring .yml:\n%s", html)
	}
	if html := f.get("/repositories/infra/run?gitEntrypoint=run.py").Body.String(); !selected(html, "python-3.14") {
		t.Errorf("run.py did not open on the runtime declaring .py:\n%s", html)
	}
	if w := f.post("/repositories/"+p.Name+"/run", pythonPress("site.yml")); w.Code != http.StatusSeeOther {
		t.Fatalf("press = %d: %s", w.Code, w.Body.String())
	}
	if html := f.get("/repositories/infra/run").Body.String(); !selected(html, "python-3.14") {
		t.Errorf("the screen does not open on what the job a press would reuse runs:\n%s", html)
	}
}

// --- the screen -----------------------------------------------------------------------------------

func TestTheEntrypointSuggestsWhatKrowKnowsAndSaysWhyItCannotList(t *testing.T) {
	f := newQuickRun(t)
	f.repository("infra", quickRunOrg, "")
	if w := f.post("/repositories/infra/run", pythonPress("tools/report.py")); w.Code != http.StatusSeeOther {
		t.Fatalf("press = %d: %s", w.Code, w.Body.String())
	}
	// A job on the same repository in another organisation: its entrypoint is not this caller's to read.
	secret := model.Definition{Spec: minimalSpec()}
	secret.Spec.Code = model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
		ProjectRef: "infra", Entrypoint: "other-org-secret.yml",
		URL: "https://github.com/acme/infra.git", Revision: "main", RefKind: model.GitRefBranch,
	}}
	secret.Name, secret.Namespace, secret.Organisation = "theirs", testNamespace, quickRunOtherOrg
	if _, err := f.st.Create(t.Context(), secret); err != nil {
		t.Fatalf("create: %v", err)
	}

	html := f.get("/repositories/infra/run").Body.String()
	for _, want := range []string{`<option value="site.yml">`, `<option value="tools/report.py">`} {
		if !strings.Contains(html, want) {
			t.Errorf("the datalist misses %s:\n%s", want, html)
		}
	}
	if strings.Contains(html, "other-org-secret") {
		t.Error("the datalist shows an entrypoint from another organisation's job")
	}
	if !strings.Contains(html, "never contacts the forge") {
		t.Errorf("the screen does not say why it cannot list the repository:\n%s", html)
	}
}

// The filter on this attribute is a security control twice over: GET parameters land in access logs, so
// the token must stay out of the query; and no POST carries this filter, so the token is not stripped
// from the request that needs it. Asserted on the rendered markup, per the "button that did nothing".
func TestTheRuntimeRefetchLeavesTheTokenOutOfTheURLAndNotOutOfThePost(t *testing.T) {
	f := newQuickRun(t)
	f.repository("infra", quickRunOrg, "")
	html := f.get("/repositories/infra/run").Body.String()
	if !strings.Contains(html, `hx-params="not csrf_token"`) {
		t.Errorf("the refetch would put the CSRF token in a URL:\n%s", html)
	}
	if !strings.Contains(html, `name="csrf_token" value="`+f.csrf+`"`) {
		t.Errorf("the form carries no CSRF token:\n%s", html)
	}
}

func TestTheInventoryFieldFollowsTheRuntime(t *testing.T) {
	f := newQuickRun(t)
	f.inventory("edge")
	f.repository("infra", quickRunOrg, "")

	python := f.get("/repositories/infra/run?runtimeRef=python-3.14", "HX-Request", "true")
	if strings.Contains(python.Body.String(), `name="inventoryRef"`) {
		t.Errorf("a runtime that takes no inventory offers one:\n%s", python.Body.String())
	}
	ansible := f.get("/repositories/infra/run?runtimeRef=ansible-2.21", "HX-Request", "true").Body.String()
	if !selected(ansible, "edge") {
		t.Errorf("the fragment did not preselect the only inventory:\n%s", ansible)
	}
	if strings.Contains(ansible, "<html") {
		t.Errorf("the fragment is a whole page:\n%s", ansible)
	}
	// An inventory cleared by hand stays cleared across the refetch.
	cleared := f.get("/repositories/infra/run?runtimeRef=ansible-2.21&inventoryRef=", "HX-Request", "true").Body.String()
	if selected(cleared, "edge") {
		t.Errorf("a cleared inventory came back:\n%s", cleared)
	}
}

// --- what a press does ----------------------------------------------------------------------------

func TestAPressCreatesAnUnscheduledJobAndLaunchesIt(t *testing.T) {
	f := newQuickRun(t)
	f.credential("git-infra", quickRunOrg, model.CredentialGitToken, "username", "password")
	f.repository("infra", quickRunOrg, "git-infra")

	press := pythonPress("site.yml")
	press.Set("gitCredentialRef", "git-infra")
	w := f.post("/repositories/infra/run", press)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("press = %d: %s", w.Code, w.Body.String())
	}
	d, err := f.st.GetByName(t.Context(), testNamespace, "infra-site-yml", model.AllOrganisations())
	if err != nil {
		t.Fatalf("the job was not stored: %v", err)
	}
	if d.Spec.Schedule != nil {
		t.Errorf("schedule = %+v, want none", d.Spec.Schedule)
	}
	if d.Organisation != quickRunOrg {
		t.Errorf("owner = %q, want the repository's", d.Organisation)
	}
	if d.ManagedBy != "" {
		t.Errorf("ManagedBy = %q with publishing off", d.ManagedBy)
	}
	if g := d.Spec.Code.Git; g.Revision != "main" {
		t.Errorf("revision = %s; it should be the repository's", g.Revision)
	}
	if want := jobURL(d.Name) + "?saved=launched"; !strings.HasPrefix(w.Header().Get("Location"), want) {
		t.Errorf("redirect = %q, want the launch's own, %s", w.Header().Get("Location"), want)
	}
	if len(f.app.launches) != 1 || f.app.launches[0] != "infra-site-yml" {
		t.Errorf("launches = %v", f.app.launches)
	}
}

func TestASecondPressRunsTheSameJobAgain(t *testing.T) {
	f := newQuickRun(t)
	f.repository("infra", quickRunOrg, "")

	first := f.post("/repositories/infra/run", pythonPress("site.yml"))
	second := f.post("/repositories/infra/run", pythonPress("site.yml"))
	if first.Code != http.StatusSeeOther || second.Code != http.StatusSeeOther {
		t.Fatalf("presses = %d, %d: %s", first.Code, second.Code, second.Body.String())
	}
	if rows := f.rows(); len(rows) != 1 {
		t.Errorf("%d rows after two presses, want one", len(rows))
	}
	if len(f.app.launches) != 2 {
		t.Errorf("launches = %v, want two: two deliberate presses are two runs", f.app.launches)
	}
	if first.Header().Get("Location") != second.Header().Get("Location") {
		t.Errorf("the two presses went to different places: %q, %q",
			first.Header().Get("Location"), second.Header().Get("Location"))
	}
	if d := f.rows()[0]; d.Generation != 1 {
		t.Errorf("generation = %d: a reuse must not write to the job", d.Generation)
	}
}

// Same repository and entrypoint, another fleet on the screen. Launching the job would run against the
// fleet it names while this page displays a different one, and would report success.
func TestAPressAskingForSomethingTheJobDoesNotDoIsRefused(t *testing.T) {
	f := newQuickRun(t)
	f.credential("fleet-hosts", quickRunOrg, model.CredentialSSH, "username", "ssh-privatekey")
	f.inventory("edge")
	f.inventory("core")
	f.repository("infra", quickRunOrg, "")

	if w := f.post("/repositories/infra/run", ansiblePress("edge", "fleet-hosts")); w.Code != http.StatusSeeOther {
		t.Fatalf("first press = %d: %s", w.Code, w.Body.String())
	}
	w := f.post("/repositories/infra/run", ansiblePress("core", "fleet-hosts"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("second press = %d, want 422", w.Code)
	}
	if body := w.Body.String(); !strings.Contains(body, "inventory") || !strings.Contains(body, "core") {
		t.Errorf("the refusal does not say what differs:\n%s", body)
	}
	if len(f.app.launches) != 1 {
		t.Errorf("launches = %v, want only the first", f.app.launches)
	}
}

// A repository corrected after the job was saved: the job copied the old URL, and would clone it under a
// page displaying the new one.
func TestAJobCloningAnOutdatedURLIsNotReused(t *testing.T) {
	f := newQuickRun(t)
	p := f.repository("infra", quickRunOrg, "")
	if w := f.post("/repositories/infra/run", pythonPress("site.yml")); w.Code != http.StatusSeeOther {
		t.Fatalf("first press = %d: %s", w.Code, w.Body.String())
	}
	p.Spec.URL = "https://github.com/acme/moved.git"
	if err := f.st.UpdateProject(t.Context(), p); err != nil {
		t.Fatalf("update repository: %v", err)
	}
	if w := f.post("/repositories/infra/run", pythonPress("site.yml")); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("second press = %d, want 422", w.Code)
	}
	if len(f.app.launches) != 1 {
		t.Errorf("launches = %v", f.app.launches)
	}
}

func TestANameHeldByAnotherJobIsACollisionAndNamesIt(t *testing.T) {
	f := newQuickRun(t)
	f.repository("infra", quickRunOrg, "")
	other := model.Definition{Spec: minimalSpec()}
	other.Name, other.Namespace, other.Organisation = "infra-site-yml", testNamespace, quickRunOrg
	created, err := f.st.Create(t.Context(), other)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	w := f.post("/repositories/infra/run", pythonPress("site.yml"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("press = %d, want 422: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "infra-site-yml") || !strings.Contains(w.Body.String(), "taken") {
		t.Errorf("the refusal does not name the collision:\n%s", w.Body.String())
	}
	if len(f.app.launches) != 0 {
		t.Errorf("launched %v", f.app.launches)
	}
	after, err := f.st.Get(t.Context(), created.UID, model.AllOrganisations())
	if err != nil || after.Spec.Code.Kind != model.CodeSourceSnippet || after.Generation != created.Generation {
		t.Errorf("the job holding the name was changed: %+v, %v", after.Spec.Code, err)
	}
}

// Another organisation's job under the name, same repository and entrypoint and all. It is not launched,
// and the refusal says the name is taken without saying by what.
func TestAJobInAnotherOrganisationIsNeitherLaunchedNorDescribed(t *testing.T) {
	f := newQuickRun(t)
	f.repository("infra", quickRunOrg, "")
	theirs := model.Definition{Spec: minimalSpec()}
	theirs.Spec.DisplayName = "their private title"
	theirs.Spec.Code = model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
		ProjectRef: "infra", Entrypoint: "site.yml",
		URL: "https://github.com/acme/infra.git", Revision: "main", RefKind: model.GitRefBranch,
	}}
	theirs.Name, theirs.Namespace, theirs.Organisation = "infra-site-yml", testNamespace, quickRunOtherOrg
	created, err := f.st.Create(t.Context(), theirs)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	w := f.post("/repositories/infra/run", pythonPress("site.yml"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("press = %d, want 422: %s", w.Code, w.Body.String())
	}
	if len(f.app.launches) != 0 {
		t.Errorf("launched another organisation's job: %v", f.app.launches)
	}
	body := w.Body.String()
	if strings.Contains(body, created.UID) || strings.Contains(body, "their private title") {
		t.Errorf("the refusal describes a job the caller cannot see:\n%s", body)
	}
}

func TestALaunchThatFailsKeepsTheJobAndTheNextPressRunsIt(t *testing.T) {
	f := newQuickRun(t)
	f.repository("infra", quickRunOrg, "")
	f.app.err = port.ErrClusterUnavailable

	w := f.post("/repositories/infra/run", pythonPress("site.yml"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("press = %d, want 503: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "infra-site-yml is saved") {
		t.Errorf("the page does not say the job was saved and not run:\n%s", w.Body.String())
	}
	f.app.err = nil
	if w := f.post("/repositories/infra/run", pythonPress("site.yml")); w.Code != http.StatusSeeOther {
		t.Fatalf("next press = %d: %s", w.Code, w.Body.String())
	}
	if rows := f.rows(); len(rows) != 1 {
		t.Errorf("%d rows, want one", len(rows))
	}
}

// --- refusals: no row, no launch ------------------------------------------------------------------

func TestAnAnsibleJobWithNoInventoryIsRefusedAndLeavesNoRow(t *testing.T) {
	f := newQuickRun(t)
	f.credential("fleet-hosts", quickRunOrg, model.CredentialSSH, "username", "ssh-privatekey")
	// One inventory exists, and that is the point: preselection is the screen's, so a press that did not
	// send it has not chosen it.
	f.inventory("edge")
	f.repository("infra", quickRunOrg, "")

	w := f.post("/repositories/infra/run", ansiblePress("", "fleet-hosts"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("press = %d, want 422: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "runs against a host list") {
		t.Errorf("the refusal does not say why:\n%s", body)
	}
	// The screen comes back with what was typed.
	if !strings.Contains(body, `value="site.yml"`) || !selected(body, "ansible-2.21") {
		t.Errorf("the refusal lost the submitted values:\n%s", body)
	}
	f.wantNothingHappened()
}

func TestAnSSHCloneWithNoHostKeyIsRefusedAndLeavesNoRow(t *testing.T) {
	f := newQuickRun(t)
	_, err := f.st.CreateProject(t.Context(), model.Project{
		ObjectMeta: model.ObjectMeta{Name: "infra", Namespace: testNamespace, Organisation: quickRunOrg},
		Spec: model.ProjectSpec{
			URL: "ssh://git@github.com/acme/infra.git", DefaultRefKind: model.GitRefBranch, DefaultRevision: "main",
		},
	})
	if err != nil {
		t.Fatalf("create repository: %v", err)
	}
	w := f.post("/repositories/infra/run", pythonPress("site.py"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("press = %d, want 422: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "carries no host key") || !strings.Contains(w.Body.String(), "Scan hosts") {
		t.Errorf("the refusal does not name the fix:\n%s", w.Body.String())
	}
	f.wantNothingHappened()
}

// A repository whose revision is a branch name with no kind beside it, which the model reads as a commit
// and refuses. The screen has no revision box, so the fix has to be named somewhere else.
func TestARepositoryWithAnUnusableRevisionIsRefusedAndSaysWhereToFixIt(t *testing.T) {
	f := newQuickRun(t)
	_, err := f.st.CreateProject(t.Context(), model.Project{
		ObjectMeta: model.ObjectMeta{Name: "infra", Namespace: testNamespace, Organisation: quickRunOrg},
		Spec:       model.ProjectSpec{URL: "https://github.com/acme/infra.git", DefaultRevision: "main"},
	})
	if err != nil {
		t.Fatalf("create repository: %v", err)
	}
	w := f.post("/repositories/infra/run", pythonPress("site.py"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("press = %d, want 422: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Edit the repository") {
		t.Errorf("the refusal does not say where to fix it:\n%s", w.Body.String())
	}
	f.wantNothingHappened()
}

func TestAnEmptyEntrypointIsRefusedAndLeavesNoRow(t *testing.T) {
	f := newQuickRun(t)
	f.repository("infra", quickRunOrg, "")
	if w := f.post("/repositories/infra/run", pythonPress("   ")); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("press = %d, want 422: %s", w.Code, w.Body.String())
	}
	f.wantNothingHappened()
}

// Every value here is one a hand-made POST might try, and each of them names something the screen derives.
func TestTheBodyCannotSupplyAURLASecretOrAnIdentity(t *testing.T) {
	f := newQuickRun(t)
	f.credential("git-infra", quickRunOrg, model.CredentialGitToken, "username", "password")
	f.repository("infra", quickRunOrg, "git-infra")

	press := pythonPress("site.yml")
	press.Set("gitCredentialRef", "git-infra")
	for field, value := range map[string]string{
		"gitURL": "https://evil.example/x.git", "url": "https://evil.example/x.git",
		"code.git.url": "https://evil.example/x.git", "gitProjectRef": "elsewhere",
		"secretName": "stolen", "credentialsSecret": "stolen", "gitCredentialsSecret": "stolen",
		"secret.name": "stolen", "secret.credentialRef": "git-infra", "secret.destination": "STOLEN",
		"runtimeKind": string(model.RuntimeCustomImage), "customImage": "evil.example/x@sha256:00",
		"command": "sh", "args": "-c", "name": "chosen-by-the-body", "namespace": "kube-system",
		"organisation": quickRunOtherOrg, "serviceAccount": "cluster-admin", "scheduleMode": "cron",
		"cron": "* * * * *", "egressMode": "all",
	} {
		press.Set(field, value)
	}
	if w := f.post("/repositories/infra/run", press); w.Code != http.StatusSeeOther {
		t.Fatalf("press = %d: %s", w.Code, w.Body.String())
	}
	rows := f.rows()
	if len(rows) != 1 || rows[0].Name != "infra-site-yml" {
		t.Fatalf("rows = %+v, want one under the derived name", rows)
	}
	d, err := f.st.Get(t.Context(), rows[0].UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	g := d.Spec.Code.Git
	if g.URL != "https://github.com/acme/infra.git" || g.ProjectRef != "infra" {
		t.Errorf("clone source = %s (%s), want the library's", g.URL, g.ProjectRef)
	}
	if g.CredentialsSecret != "krow-cred-git-infra" {
		t.Errorf("the clone's Secret = %q, want the one the library resolves to", g.CredentialsSecret)
	}
	if len(d.Spec.SecretRefs) != 0 {
		t.Errorf("secret references = %+v, want none", d.Spec.SecretRefs)
	}
	if d.Namespace != testNamespace || d.Organisation != quickRunOrg {
		t.Errorf("placed in %s owned by %s", d.Namespace, d.Organisation)
	}
	if d.Spec.Runtime.Kind != model.RuntimeCatalog || d.Spec.Runtime.Ref != "python-3.14" || d.Spec.Runtime.Image != "" {
		t.Errorf("runtime = %+v", d.Spec.Runtime)
	}
	if len(d.Spec.Command) != 0 || len(d.Spec.Args) != 0 {
		t.Errorf("argv from the body: %v %v", d.Spec.Command, d.Spec.Args)
	}
	if d.Spec.Schedule != nil {
		t.Errorf("a schedule came from the body: %+v", d.Spec.Schedule)
	}
	if d.Spec.ServiceAccountName == "cluster-admin" || d.Spec.Network.EgressMode == "all" {
		t.Errorf("identity or egress came from the body: %s, %s", d.Spec.ServiceAccountName, d.Spec.Network.EgressMode)
	}
}

// A credential that is not in the caller's library cannot be reached by naming it.
func TestACredentialFromAnotherOrganisationIsRefusedByName(t *testing.T) {
	f := newQuickRun(t)
	f.credential("their-key", quickRunOtherOrg, model.CredentialGitToken, "username", "password")
	f.repository("infra", quickRunOrg, "")

	press := pythonPress("site.yml")
	press.Set("gitCredentialRef", "their-key")
	if w := f.post("/repositories/infra/run", press); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("press = %d, want 422: %s", w.Code, w.Body.String())
	}
	f.wantNothingHappened()
}

// --- who may ---------------------------------------------------------------------------------------

func TestAnotherOrganisationsRepositoryReadsAsNotFound(t *testing.T) {
	f := newQuickRun(t)
	f.repository("theirs", quickRunOtherOrg, "")

	if w := f.get("/repositories/theirs/run"); w.Code != http.StatusNotFound {
		t.Errorf("GET = %d, want 404", w.Code)
	}
	if w := f.post("/repositories/theirs/run", pythonPress("site.yml")); w.Code != http.StatusNotFound {
		t.Errorf("POST = %d, want 404", w.Code)
	}
	if w := f.get("/repositories/no-such-repository/run"); w.Code != http.StatusNotFound {
		t.Errorf("an absent repository = %d, want the same 404", w.Code)
	}
	f.wantNothingHappened()
}

func TestOnlyAnAuthorMayReachTheScreen(t *testing.T) {
	for _, role := range []model.Role{model.RoleViewer, model.RoleOperator} {
		t.Run(string(role), func(t *testing.T) {
			f := newQuickRun(t)
			f.repository("infra", quickRunOrg, "")
			f.signIn("someone", role)

			if w := f.get("/repositories/infra/run"); w.Code != http.StatusForbidden {
				t.Errorf("GET = %d, want 403", w.Code)
			}
			if w := f.post("/repositories/infra/run", pythonPress("site.yml")); w.Code != http.StatusForbidden {
				t.Errorf("POST = %d, want 403", w.Code)
			}
			f.wantNothingHappened()
		})
	}
}

// The link follows the same rule: a viewer is not shown a button that will refuse them.
func TestTheRunLinkIsShownToAnAuthorAndNotToAViewer(t *testing.T) {
	f := newQuickRun(t)
	p := f.repository("infra", quickRunOrg, "")
	const link = `href="/repositories/infra/run"`
	for _, page := range []string{"/repositories", "/repositories/" + p.UID} {
		if html := f.get(page).Body.String(); !strings.Contains(html, link) {
			t.Errorf("%s offers an author no Run link:\n%s", page, html)
		}
	}
	f.signIn("vera", model.RoleViewer)
	for _, page := range []string{"/repositories", "/repositories/" + p.UID} {
		if html := f.get(page).Body.String(); strings.Contains(html, link) {
			t.Errorf("%s offers a viewer a Run link", page)
		}
	}
}

func TestAPressWithoutACSRFTokenIsRefused(t *testing.T) {
	f := newQuickRun(t)
	f.repository("infra", quickRunOrg, "")
	press := pythonPress("site.yml")
	press.Set(csrfField, "not-the-token")
	if w := f.post("/repositories/infra/run", press); w.Code != http.StatusForbidden {
		t.Errorf("press = %d, want 403", w.Code)
	}
	f.wantNothingHappened()
}

// --- the name --------------------------------------------------------------------------------------

func TestTheDerivedNameFitsTheBudgetAndIsAFunctionOfThePair(t *testing.T) {
	long := strings.Repeat("deep/", 30)
	for _, tc := range []struct {
		repository, entrypoint, want string
	}{
		{repository: "infra", entrypoint: "site.yml", want: "infra-site-yml"},
		{repository: "infra", entrypoint: "Playbooks/Deploy_App.YML", want: "infra-playbooks-deploy-app-yml"},
		{repository: "infra", entrypoint: long + "a.yml"},
		{repository: strings.Repeat("r", 40), entrypoint: "a-very-long-entrypoint-name.yml"},
		{repository: "infra", entrypoint: "///"},
	} {
		got := quickRunName(tc.repository, tc.entrypoint)
		if tc.want != "" && got != tc.want {
			t.Errorf("quickRunName(%q, %q) = %q, want %q", tc.repository, tc.entrypoint, got, tc.want)
		}
		if err := model.ValidateName(got, testNamespace); err != nil {
			t.Errorf("quickRunName(%q, %q) = %q: %v", tc.repository, tc.entrypoint, got, err)
		}
		if again := quickRunName(tc.repository, tc.entrypoint); again != got {
			t.Errorf("not deterministic: %q then %q", got, again)
		}
	}
	// Two long entrypoints differing only past the cut.
	if a, b := quickRunName("infra", long+"a.yml"), quickRunName("infra", long+"b.yml"); a == b {
		t.Errorf("two different long entrypoints collapsed onto %q", a)
	}
}

// errors.Is on the sentinel the launch path keys on is what picks the sentence; this keeps the shared
// helper honest now that two screens read it.
func TestLaunchRefusalNamesTheClusterWhenThereIsNone(t *testing.T) {
	s := &Server{ClusterNote: "no cluster here"}
	if got := s.launchRefusal(port.ErrClusterUnavailable); !strings.Contains(got, "no cluster here") {
		t.Errorf("launchRefusal = %q", got)
	}
	if got := s.launchRefusal(errors.New("forbidden: jobs")); !strings.Contains(got, "forbidden: jobs") {
		t.Errorf("launchRefusal = %q", got)
	}
}
