package ui

import (
	"context"
	"fmt"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The test library.
//
// It exists because the rule under test is a *resolution*: a secret reference names a
// credential, and the Secret behind it is looked up when the definition is saved. A test
// that only decoded a form would therefore be testing half of a two-step operation, and the
// half that cannot fail.
//
// stubLibrary is an in-memory port.LibraryReader rather than the SQLite store: the resolver
// is what is being tested, and the store has its own tests. Its contents match the demo
// seed's, so the fixtures in these tests are the same names a reader will see on screen.

type stubLibrary struct {
	projects    map[string]model.Project
	credentials map[string]model.Credential
}

var _ port.LibraryReader = stubLibrary{}

func newStubLibrary() stubLibrary {
	l := stubLibrary{
		projects:    map[string]model.Project{},
		credentials: map[string]model.Credential{},
	}
	l.addCredential("reporting-db", model.CredentialGeneric, "reporting-db", "password")
	l.addCredential("reports-api", model.CredentialGeneric, "reports-api", "token")
	l.addCredential("git-data-pipelines", model.CredentialGitToken, "git-data-pipelines",
		"username", "password")
	l.addCredential("git-docs-site", model.CredentialSSH, "git-docs-site",
		"ssh-privatekey", "known_hosts")
	l.addProject("data-pipelines", "https://github.com/example/data-pipelines.git", "git-data-pipelines")
	return l
}

func (l stubLibrary) addOwnedCredential(org, name string, kind model.CredentialType, secret string, keys ...string) {
	l.addCredential(name, kind, secret, keys...)
	c := l.credentials[name]
	c.Organisation = org
	l.credentials[name] = c
}

func (l stubLibrary) addCredential(name string, kind model.CredentialType, secret string, keys ...string) {
	l.credentials[name] = model.Credential{
		ObjectMeta: model.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: model.CredentialSpec{
			Type: kind, SecretName: secret, Keys: keys,
		},
	}
}

// setHostPatterns records what a credential's known_hosts vouches for, the way the create and
// rotate handlers derive it from the submitted value.
func (l stubLibrary) addProject(name, url, credential string) {
	l.projects[name] = model.Project{
		ObjectMeta: model.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: model.ProjectSpec{
			URL: url, DefaultRevision: "main", DefaultEntrypoint: "run.py",
			CredentialRef: credential,
		},
	}
}

const testNamespace = "krow-jobs"

// The stub filters by scope. Deliberately: a stub that ignored it would let a resolver pass
// model.AllOrganisations() for ever with every test still green, which is precisely the bug the scope
// exists to prevent.
func (l stubLibrary) ListProjects(_ context.Context, _ string, scope model.Scope) ([]model.Project, error) {
	out := make([]model.Project, 0, len(l.projects))
	for _, p := range l.projects {
		if scope.Admits(p.Organisation) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (l stubLibrary) GetProjectByName(_ context.Context, _, name string, scope model.Scope) (model.Project, error) {
	p, ok := l.projects[name]
	// Out of scope is indistinguishable from absent, which is what the real store does — "forbidden"
	// would confirm existence to the one person the scope keeps out.
	if !ok || !scope.Admits(p.Organisation) {
		return model.Project{}, fmt.Errorf("project %s: %w", name, port.ErrNotFound)
	}
	return p, nil
}

func (l stubLibrary) ListCredentials(_ context.Context, _ string, scope model.Scope) ([]model.Credential, error) {
	out := make([]model.Credential, 0, len(l.credentials))
	for _, c := range l.credentials {
		if scope.Admits(c.Organisation) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (l stubLibrary) GetCredentialByName(_ context.Context, _, name string, scope model.Scope) (model.Credential, error) {
	c, ok := l.credentials[name]
	if !ok || !scope.Admits(c.Organisation) {
		return model.Credential{}, fmt.Errorf("credential %s: %w", name, port.ErrNotFound)
	}
	return c, nil
}

// library builds the pickers the form is rendered and decoded with.
func library() LibraryOptions {
	opts, err := libraryOptions(context.Background(), newStubLibrary(), testNamespace, model.AllOrganisations())
	if err != nil {
		panic("test library must load: " + err.Error())
	}
	return opts
}

// resolved runs the library resolution a save would run, and fails the test if it reports a
// problem.
//
// Tests that assert a spec validates must go through this: model.Validate deliberately does
// not fill in a Secret name, so a spec that has been decoded but not resolved is incomplete
// by design rather than by accident.
func resolved(t *testing.T, spec model.DefinitionSpec) model.DefinitionSpec {
	t.Helper()
	r := LibraryResolver{Library: newStubLibrary(), Namespace: testNamespace, Scope: model.AllOrganisations()}
	if errs := r.Resolve(context.Background(), &spec); len(errs) > 0 {
		t.Fatalf("library resolution failed: %v", errs)
	}
	return spec
}
