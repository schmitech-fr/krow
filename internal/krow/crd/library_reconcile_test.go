package crd_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"krow/internal/krow/crd"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The two library reconcilers, and the one thing they are most likely to get wrong.
//
// A Definition reconcile is idempotent because the spec hash says so. These two have no hash: they
// decide "is this row mine?" by comparing a marker, so the failure that matters is a reconciler that
// stops recognising its own work. That is not hypothetical — it is what the Inventory reconciler did
// from the day it shipped until migration 0026 gave the row somewhere to keep the marker, and the
// second pass here is the shape of test that would have caught it.

// --- fakes ------------------------------------------------------------------

// libraryStore stands in for the SQLite store.
//
// It keeps ManagedBy, which the real one now does —
// store.TestTheManagingResourceSurvivesStorageForALibraryRow is what makes that faithful rather than
// convenient, and it is the only reason this fake proves anything.
//
// **And it may express only what the real store can express**, which is a rule this repository has
// paid for twice. The git poller's tests used a fake lister returning definitions with their trigger
// refs populated — a shape `store.List` cannot produce — so the feature was a silent no-op and the
// suite was green for as long as nobody looked. `ManagedBy` itself was the second: a field the model
// carried and the table had no column for. So three properties of the real store are modelled here
// deliberately, and each one is a bug this fake would otherwise hide:
//
//   - **rows are keyed on (namespace, name)**, not on name, because that is the real UNIQUE
//     constraint and the real lookup — a namespace-confusion bug in `Project.ToModel` would be
//     invisible to a fake keyed on the bare name;
//   - **a duplicate create fails**, because `UNIQUE (namespace, name)` makes it fail;
//   - **a read applies the scope**, because every real read does, and a component that forgets to
//     pass one must not be handed rows it may not see.
type libraryStore struct {
	projects    map[string]model.Project
	inventories map[string]model.Inventory
	credentials map[string]model.Credential
	usedBy      map[string][]string
	creates     int
	updates     int
	deletes     int
}

func newLibraryStore() *libraryStore {
	return &libraryStore{
		projects:    map[string]model.Project{},
		inventories: map[string]model.Inventory{},
		credentials: map[string]model.Credential{},
		usedBy:      map[string][]string{},
	}
}

// libraryKey is the (namespace, name) pair the real tables are unique on.
func libraryKey(namespace, name string) string { return namespace + "/" + name }

// addCredential registers a credential the reconciler can resolve.
//
// A helper rather than a map write at each site, so a test says *which type* it is registering —
// which is the whole variable in the checks that read it back.
func (s *libraryStore) addCredential(namespace, name string, t model.CredentialType) {
	s.credentials[libraryKey(namespace, name)] = model.Credential{
		ObjectMeta: model.ObjectMeta{Name: name, Namespace: namespace, Organisation: testOrganisation},
		Spec:       model.CredentialSpec{Type: t},
	}
}

// project reads a stored repository back, or reports that there is none.
//
// Tests go through this rather than indexing the map, so the keying above is stated in one place.
func (s *libraryStore) project(namespace, name string) (model.Project, bool) {
	p, ok := s.projects[libraryKey(namespace, name)]
	return p, ok
}

func (s *libraryStore) GetProjectByName(_ context.Context, namespace, name string, scope model.Scope) (model.Project, error) {
	p, ok := s.projects[libraryKey(namespace, name)]
	if !ok || !scope.Admits(p.Organisation) {
		// Invisible reads as not-found, exactly as the real store does: "forbidden" would confirm
		// that something exists to the one caller the scope is keeping out.
		return model.Project{}, port.ErrNotFound
	}
	return p, nil
}

func (s *libraryStore) CreateProject(_ context.Context, p model.Project) (model.Project, error) {
	s.creates++
	key := libraryKey(p.Namespace, p.Name)
	if _, taken := s.projects[key]; taken {
		return model.Project{}, fmt.Errorf("insert project %s: UNIQUE constraint failed", key)
	}
	p.UID = "id-" + p.Name
	s.projects[key] = p
	return p, nil
}

func (s *libraryStore) UpdateProject(_ context.Context, p model.Project) error {
	s.updates++
	// Only the spec, like the real UPDATE: the identity columns and the marker are not in it.
	key := libraryKey(p.Namespace, p.Name)
	stored, ok := s.projects[key]
	if !ok {
		return port.ErrNotFound
	}
	stored.Spec = p.Spec
	stored.HostKeysScannedAt = p.HostKeysScannedAt
	s.projects[key] = stored
	return nil
}

func (s *libraryStore) DeleteProject(_ context.Context, id string) error {
	s.deletes++
	for key, p := range s.projects {
		if p.UID == id {
			delete(s.projects, key)
			return nil
		}
	}
	return port.ErrNotFound
}

func (s *libraryStore) DefinitionsUsingProject(_ context.Context, _, name string) ([]string, error) {
	return s.usedBy[name], nil
}

func (s *libraryStore) GetCredentialByName(_ context.Context, namespace, name string, scope model.Scope) (model.Credential, error) {
	c, ok := s.credentials[libraryKey(namespace, name)]
	if !ok || !scope.Admits(c.Organisation) {
		return model.Credential{}, port.ErrNotFound
	}
	return c, nil
}

// --- helpers ----------------------------------------------------------------

func projectClient(t *testing.T, objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	t.Helper()
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{crd.ProjectGVR: crd.ProjectKind + "List"}, objects...)
}

func projectCR(name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": crd.Group + "/" + crd.Version,
		"kind":       crd.ProjectKind,
		"metadata":   map[string]any{"name": name, "namespace": "krow"},
		"spec":       spec,
	}}
}

func newProjectReconciler(t *testing.T, store *libraryStore, objects ...runtime.Object) (*crd.ProjectReconciler, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	client := projectClient(t, objects...)
	return crd.NewProject(client, store, nil, "krow-jobs", "krow", testOrganisation,
		slog.New(slog.DiscardHandler)), client
}

func libraryStatus(t *testing.T, client *dynamicfake.FakeDynamicClient, gvr schema.GroupVersionResource, name string) map[string]any {
	t.Helper()
	got, err := client.Resource(gvr).Namespace("krow").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read back %s: %v", name, err)
	}
	status, _, _ := unstructured.NestedMap(got.Object, "status")
	return status
}

// --- what a Project CR does -------------------------------------------------

// TestAProjectCRBecomesALibraryRow, which is the whole point: a Definition CR names a repository,
// and until this reconciler existed nothing but a screen could create one.
func TestAProjectCRBecomesALibraryRow(t *testing.T) {
	store := newLibraryStore()
	obj := projectCR("infra", map[string]any{
		"url":             "https://github.com/acme/infra.git",
		"defaultRefKind":  "branch",
		"defaultRevision": "main",
		"description":     "the infrastructure repository",
	})
	rec, client := newProjectReconciler(t, store, obj)

	if err := rec.Reconcile(t.Context(), obj); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	p, ok := store.project("krow-jobs", "infra")
	if !ok {
		t.Fatal("no repository was stored")
	}
	if p.Spec.URL != "https://github.com/acme/infra.git" || p.Spec.DefaultRevision != "main" {
		t.Errorf("the spec did not survive: %+v", p.Spec)
	}
	// The two the CR cannot say, both stamped from the instance's configuration.
	if p.Namespace != "krow-jobs" {
		t.Errorf("namespace = %q, want the jobs namespace and not the CR's", p.Namespace)
	}
	if p.Organisation != testOrganisation {
		t.Errorf("organisation = %q; an unowned row is one no scope admits and no screen shows",
			p.Organisation)
	}
	if p.ManagedBy != "krow/infra" {
		t.Errorf("ManagedBy = %q, want krow/infra", p.ManagedBy)
	}
	if status := libraryStatus(t, client, crd.ProjectGVR, "infra"); status["stored"] != true {
		t.Errorf("status.stored = %v, want true: %v", status["stored"], status)
	}
}

// TestASecondReconcileUpdatesTheRowRatherThanRefusingIt.
//
// This is the regression test for the defect migration 0026 fixed, written against the kind that had
// it. `upsert` compares the stored marker against the one derived from the CR; with nowhere to keep
// the marker the stored value was always "", so the first pass created a row and **every** pass
// after it refused with "a repository named X already exists and this custom resource does not
// declare it". At the ten-minute resync, for ever, blaming a collision that did not exist.
//
// Two passes, and the second must be an update.
func TestASecondReconcileUpdatesTheRowRatherThanRefusingIt(t *testing.T) {
	store := newLibraryStore()
	obj := projectCR("infra", map[string]any{"url": "https://github.com/acme/infra.git"})
	rec, client := newProjectReconciler(t, store, obj)

	if err := rec.Reconcile(t.Context(), obj); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	moved := projectCR("infra", map[string]any{"url": "https://github.com/acme/infrastructure.git"})
	if err := rec.Reconcile(t.Context(), moved); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}

	if store.creates != 1 || store.updates != 1 {
		t.Errorf("creates=%d updates=%d, want 1 and 1", store.creates, store.updates)
	}
	if stored, _ := store.project("krow-jobs", "infra"); stored.Spec.URL != "https://github.com/acme/infrastructure.git" {
		t.Errorf("the second pass did not reach the row: url = %q", stored.Spec.URL)
	}
	status := libraryStatus(t, client, crd.ProjectGVR, "infra")
	if status["stored"] != true || status["message"] != nil {
		t.Errorf("the second pass reported a problem: %v", status)
	}
}

// A CR never adopts a repository somebody registered on the screen. Two owners for one row means an
// Argo sync silently reverting a correction every ten minutes, with nothing anywhere saying why —
// so the collision is named rather than resolved.
func TestAProjectCRDoesNotAdoptAScreenMadeRepository(t *testing.T) {
	store := newLibraryStore()
	store.projects[libraryKey("krow-jobs", "infra")] = model.Project{
		ObjectMeta: model.ObjectMeta{
			UID: "id-infra", Name: "infra", Namespace: "krow-jobs", Organisation: testOrganisation,
		},
		Spec: model.ProjectSpec{URL: "https://github.com/acme/typed-by-hand.git"},
	}
	obj := projectCR("infra", map[string]any{"url": "https://github.com/acme/infra.git"})
	rec, client := newProjectReconciler(t, store, obj)

	if err := rec.Reconcile(t.Context(), obj); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if store.updates != 0 {
		t.Errorf("the CR overwrote a repository it does not declare (%d updates)", store.updates)
	}
	status := libraryStatus(t, client, crd.ProjectGVR, "infra")
	msg, _ := status["message"].(string)
	if !strings.Contains(msg, "already exists") || !strings.Contains(msg, "registered on the screen") {
		t.Errorf("the refusal does not name the conflict: %q", msg)
	}
}

// A repository naming a credential nobody registered is refused, and the message says what to do —
// including the one thing an operator will look for and not find, which is a Credential CR.
func TestAProjectCRNamingAnUnknownCredentialIsRefused(t *testing.T) {
	store := newLibraryStore()
	obj := projectCR("infra", map[string]any{
		"url":           "https://github.com/acme/infra.git",
		"credentialRef": "forge-token",
	})
	rec, client := newProjectReconciler(t, store, obj)

	if err := rec.Reconcile(t.Context(), obj); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(store.projects) != 0 {
		t.Error("a repository with a dangling credential was stored")
	}
	msg, _ := libraryStatus(t, client, crd.ProjectGVR, "infra")["message"].(string)
	for _, want := range []string{"forge-token", "Credentials screen", "custom resource"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal does not mention %q: %q", want, msg)
		}
	}
}

// TestAProjectCRCannotAttachACredentialThatCannotClone.
//
// The branch that stops a repository pointing at a database password, and it had no test at all —
// `libraryStore.credentials` was written by nothing, so only the not-registered arm of
// `checkCredential` was ever reached.
//
// It matters because this is the second door. The repository *form* filters its picker to
// git-usable credentials precisely so nobody attaches a database password to a clone URL and finds
// out at the first run — docs/DESIGN.md calls an edit path that could do what the add path refuses "a
// second door into the state the first door exists to prevent". A `Project` CR is now a third door,
// and an OpenAPI schema cannot make this check: `credentialRef` is a string either way.
func TestAProjectCRCannotAttachACredentialThatCannotClone(t *testing.T) {
	store := newLibraryStore()
	// Registered, resolvable, and the wrong kind of thing entirely.
	store.addCredential("krow-jobs", "prod-db", model.CredentialGeneric)
	obj := projectCR("infra", map[string]any{
		"url":           "https://github.com/acme/infra.git",
		"credentialRef": "prod-db",
	})
	rec, client := newProjectReconciler(t, store, obj)

	if err := rec.Reconcile(t.Context(), obj); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(store.projects) != 0 {
		t.Error("a repository pointing at a credential that cannot authenticate a clone was stored; " +
			"every job authored from it would fail at its first fetch")
	}
	msg, _ := libraryStatus(t, client, crd.ProjectGVR, "infra")["message"].(string)
	// The type has to be in the message: "prod-db cannot clone" sends somebody to check the token,
	// where "prod-db is a generic credential" says what to pick instead.
	for _, want := range []string{"prod-db", string(model.CredentialGeneric), "git-token"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal does not mention %q: %q", want, msg)
		}
	}
}

// TestAProjectCRWithAUsableCredentialIsStored — the success path, which nothing proved at all.
//
// Every other case in this file asserts a refusal, and a validator that refused *everything* would
// have passed all of them. This is the one that says a credentialed repository declared in git
// actually reaches the library, with the reference intact for ui.LibraryResolver to resolve later.
func TestAProjectCRWithAUsableCredentialIsStored(t *testing.T) {
	store := newLibraryStore()
	store.addCredential("krow-jobs", "forge-token", model.CredentialGitToken)
	obj := projectCR("infra", map[string]any{
		"url":           "https://github.com/acme/infra.git",
		"credentialRef": "forge-token",
	})
	rec, client := newProjectReconciler(t, store, obj)

	if err := rec.Reconcile(t.Context(), obj); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	p, ok := store.project("krow-jobs", "infra")
	if !ok {
		t.Fatal("a repository with a valid git credential was not stored")
	}
	// The *name* survives and nothing else: the Secret behind it is derived by the one component
	// allowed to do so, and no schema krow ships has a property for it.
	if p.Spec.CredentialRef != "forge-token" {
		t.Errorf("credentialRef = %q, want it kept — the resolver has nothing to resolve without it",
			p.Spec.CredentialRef)
	}
	status := libraryStatus(t, client, crd.ProjectGVR, "infra")
	if status["stored"] != true || status["message"] != nil {
		t.Errorf("a legitimate repository reported a problem: %v", status)
	}
}

// An ssh clone with no host key is refused here exactly as it is on the form. Worth its own test
// because it is the check an OpenAPI schema cannot make and therefore the one a CRD alone would
// silently skip: the file has to be keyed on the host in *this* URL, not merely be a valid file.
func TestAProjectCRCloningOverSSHNeedsAHostKey(t *testing.T) {
	store := newLibraryStore()
	obj := projectCR("infra", map[string]any{"url": "ssh://git@git.example.int/acme/infra.git"})
	rec, client := newProjectReconciler(t, store, obj)

	if err := rec.Reconcile(t.Context(), obj); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(store.projects) != 0 {
		t.Error("an ssh repository with no host key was stored; every clone from it would fail")
	}
	msg, _ := libraryStatus(t, client, crd.ProjectGVR, "infra")["message"].(string)
	if !strings.Contains(msg, "knownHosts") {
		t.Errorf("the refusal does not name the field: %q", msg)
	}
}

// Deleting the CR deletes the row, and — unlike an inventory — is not refused while jobs name it.
//
// The asymmetry is deliberate and is the difference between copying and referencing. A definition
// copies a repository's URL into its own spec when it is saved, so every job already in the cluster
// keeps cloning exactly what it cloned yesterday. A definition *references* an inventory, and a play
// with no inventory does not fail: it runs against an implicit localhost and reports success having
// touched nothing.
func TestDeletingAProjectCRDeletesTheRowEvenWhileJobsNameIt(t *testing.T) {
	store := newLibraryStore()
	store.usedBy["infra"] = []string{"nightly-report"}
	obj := projectCR("infra", map[string]any{"url": "https://github.com/acme/infra.git"})
	rec, _ := newProjectReconciler(t, store, obj)

	if err := rec.Reconcile(t.Context(), obj); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	rec.OnDelete(t.Context(), obj)
	if _, still := store.project("krow-jobs", "infra"); still {
		t.Error("the row outlived its custom resource, so the screen and the cluster disagree")
	}
}
