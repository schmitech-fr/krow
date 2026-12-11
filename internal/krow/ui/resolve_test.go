package ui

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// These tests are the enforcement half of the product's central secrets rule:
//
//	a definition may only reference a credential registered in the library.
//
// The rule is worth testing at two levels, because it is claimed at two levels. It is claimed
// mechanically — the field does not exist on the wire, so a request cannot supply a Secret
// name — and it is claimed semantically — a credential that is not there, or is the wrong
// kind, or does not declare the key, is refused with a message that says which. A test of
// only the second would leave the first resting on a comment.

func resolveErrors(t *testing.T, spec *model.DefinitionSpec) map[string]string {
	t.Helper()
	r := LibraryResolver{Library: newStubLibrary(), Namespace: testNamespace, Scope: model.AllOrganisations()}
	out := map[string]string{}
	for _, fe := range r.Resolve(context.Background(), spec) {
		out[fe.Field] = fe.Message
	}
	return out
}

// TestASecretNameCannotBeSubmitted is the mechanical half, and it is the one the user asked
// for: krow must not mount a Secret that was not installed through the UI.
//
// The form offers a credential picker and no Secret-name field. This asserts the stronger
// property that the *decoder* has no such field either — so a hand-made POST, a stale page,
// or a script hitting the endpoint directly cannot reach past the picker. The Secret name is
// only ever produced by resolution from the library.
func TestASecretNameCannotBeSubmitted(t *testing.T) {
	v := baseValues()
	v["secret.name"] = []string{"sneaky"}
	v["secret.credentialRef"] = []string{"reporting-db"}
	v["secret.key"] = []string{"password"}
	v["secret.target"] = []string{"env"}
	v["secret.destination"] = []string{"DB_PASSWORD"}
	// The fields a crafted request would try. None of them is read.
	v["secret.secretName"] = []string{"kube-system-admin-token"}
	v.Set("gitCredentialsSecret", "kube-system-admin-token")

	spec, perr := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if perr != nil {
		t.Fatalf("unexpected parse errors: %v", perr.Errors)
	}
	if got := spec.SecretRefs[0].SecretName; got != "" {
		t.Fatalf("a submitted Secret name reached the spec: %q", got)
	}

	if errs := resolveErrors(t, &spec); len(errs) > 0 {
		t.Fatalf("resolution should succeed for a registered credential: %v", errs)
	}
	// After resolution it is the credential's Secret, not the submitted one.
	if got := spec.SecretRefs[0].SecretName; got != "reporting-db" {
		t.Errorf("resolved Secret = %q, want reporting-db", got)
	}
}

// TestAnUnregisteredCredentialIsRefused is the semantic half.
func TestAnUnregisteredCredentialIsRefused(t *testing.T) {
	spec := specWithSecretRef("not-in-the-library", "password")
	errs := resolveErrors(t, &spec)

	msg, ok := errs["secretRefs[0].credentialRef"]
	if !ok {
		t.Fatalf("an unregistered credential must be refused, got %v", errs)
	}
	// The message has to say what to do, because the fix is on another screen.
	if !strings.Contains(msg, "Library") && !strings.Contains(msg, "library") {
		t.Errorf("the refusal should point at the library: %q", msg)
	}
	if spec.SecretRefs[0].SecretName != "" {
		t.Errorf("a refused reference must resolve to no Secret, got %q", spec.SecretRefs[0].SecretName)
	}

	// And the spec must not validate either, so a caller that ignored the resolution errors
	// still cannot save it. Two independent refusals, because this one matters.
	if err := spec.Validate(); err == nil {
		t.Error("a spec whose credential did not resolve must not validate")
	}
}

// TestAKeyOutsideTheCredentialIsRefused: krow cannot read the Secret to confirm a key is in
// it, but it knows which key names were registered. A key outside that list is a typo that
// would otherwise surface as a pod stuck in CreateContainerConfigError.
func TestAKeyOutsideTheCredentialIsRefused(t *testing.T) {
	spec := specWithSecretRef("reporting-db", "not-a-declared-key")
	errs := resolveErrors(t, &spec)

	msg, ok := errs["secretRefs[0].key"]
	if !ok {
		t.Fatalf("a key the credential does not declare must be refused, got %v", errs)
	}
	// The message lists what is available, because the author cannot look it up from here.
	if !strings.Contains(msg, "password") {
		t.Errorf("the refusal should list the declared keys: %q", msg)
	}
}

// TestANonGitCredentialCannotCloneARepository: attaching a database password to a clone URL
// is a job that fails on its first run, for a reason nobody connects back to the field.
func TestANonGitCredentialCannotCloneARepository(t *testing.T) {
	spec := specWithGit("reporting-db")
	errs := resolveErrors(t, &spec)

	msg, ok := errs["code.git.credentialRef"]
	if !ok {
		t.Fatalf("a generic credential must not be usable for a clone, got %v", errs)
	}
	if !strings.Contains(msg, "generic") {
		t.Errorf("the refusal should name the type that was wrong: %q", msg)
	}
	if spec.Code.Git.CredentialsSecret != "" {
		t.Error("a refused git credential must resolve to no Secret")
	}
}

// TestAGitCredentialResolvesToItsSecret is the positive case for the clone path.
func TestAGitCredentialResolvesToItsSecret(t *testing.T) {
	spec := specWithGit("git-data-pipelines")
	if errs := resolveErrors(t, &spec); len(errs) > 0 {
		t.Fatalf("a git-token credential must resolve: %v", errs)
	}
	if got := spec.Code.Git.CredentialsSecret; got != "git-data-pipelines" {
		t.Errorf("resolved clone Secret = %q, want git-data-pipelines", got)
	}
	if err := spec.Validate(); err != nil {
		t.Errorf("the resolved spec must validate: %v", err)
	}
}

// TestAnUnknownRepositoryIsRefused: the reference is what the clone URL is read from, so a dangling
// one is a job with nowhere to clone from rather than merely a lie about provenance.
func TestAnUnknownRepositoryIsRefused(t *testing.T) {
	spec := specWithGit("")
	spec.Code.Git.ProjectRef = "no-such-repo"
	errs := resolveErrors(t, &spec)
	msg, ok := errs["code.git.projectRef"]
	if !ok {
		t.Fatalf("an unknown repository must be refused, got %v", errs)
	}
	// The old message ended "or clear the selection and type the URL directly", which is advice for
	// a field that no longer exists. A refusal naming a control the screen does not have is worse
	// than a vague one, because the reader goes looking for it.
	if strings.Contains(msg, "type the URL") {
		t.Errorf("the refusal offers a way out the form no longer has: %q", msg)
	}
	if !strings.Contains(msg, "Repositories") {
		t.Errorf("the refusal should name the screen that fixes it: %q", msg)
	}
}

// TestTheCloneURLComesFromTheLibraryAndNotTheBody is the mechanical half of this change, and the
// same shape as TestASecretNameCannotBeSubmitted above.
//
// The rule is not "the form has no URL box" — that is a fact about a template. It is that a URL
// cannot be submitted at all: the decoder has no such field, so a hand-made POST, a stale page or a
// script hitting the endpoint directly cannot make a job clone something the library does not
// describe. The URL is produced only by resolution, from the repository that was picked.
func TestTheCloneURLComesFromTheLibraryAndNotTheBody(t *testing.T) {
	v := baseValues()
	v.Set("codeKind", "git")
	v.Set("gitProjectRef", "data-pipelines")
	v.Set("gitRevision", "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13")
	v.Set("gitEntrypoint", "run.py")
	// What a crafted request would try, in both vocabularies the form ever used.
	v.Set("gitURL", "https://attacker.example/exfiltrate.git")
	v.Set("gitRef", "main")

	spec, perr := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if perr != nil {
		t.Fatalf("unexpected parse errors: %v", perr.Errors)
	}
	if got := spec.Code.Git.URL; got != "" {
		t.Fatalf("a submitted clone URL reached the spec: %q", got)
	}
	if errs := resolveErrors(t, &spec); len(errs) > 0 {
		t.Fatalf("resolution should succeed for a registered repository: %v", errs)
	}
	if got := spec.Code.Git.URL; got != "https://github.com/example/data-pipelines.git" {
		t.Errorf("resolved URL = %q, want the library's", got)
	}
}

// TestAGitSourceWithNoRepositoryIsRefused covers the submission the form cannot produce: no
// repository chosen, because the page was stale, JavaScript is off and the placeholder was left
// selected, or the request was hand-made.
//
// The message matters more than the refusal here. model.Validate would say "code.git.url: required"
// about a field the author has never seen; this says which control to use and where to register a
// repository when the list is empty.
func TestAGitSourceWithNoRepositoryIsRefused(t *testing.T) {
	v := baseValues()
	v.Set("codeKind", "git")
	v.Set("gitRevision", "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13")
	spec, _ := DecodeForm(v, "/d", true, runtimes(), library()).Spec()

	errs := checkGitProject(spec)
	if len(errs) != 1 || errs[0].Field != "code.git.projectRef" {
		t.Fatalf("errors = %+v, want one on code.git.projectRef", errs)
	}
	if !strings.Contains(errs[0].Message, "Repositories") {
		t.Errorf("the refusal should name the screen that registers one: %q", errs[0].Message)
	}
	// The check is blind to the URL, on purpose. A `Definition` CR may carry a bare URL, and that
	// exemption is expressed by ValidateSpec not calling this — never by this function guessing
	// which door the spec came through.
	//
	// The exemption's original reason expired on 2026-09-07, when `Project` became a CR and a
	// repository became declarable in git. It is kept because removing it would refuse every
	// `Definition` CR already applied with a bare URL, at the next resync, on clusters where nothing
	// changed. What has not changed is where the exemption lives: whichever way that decision goes,
	// it is the *caller* that expresses it, so this assertion stands either way.
	withURL := spec
	withURL.Code.Git.URL = "https://github.com/example/declared-in-yaml.git"
	if errs := checkGitProject(withURL); len(errs) != 1 {
		t.Error("checkGitProject started reading the URL; the CR exemption belongs to its caller")
	}
}

// TestPickingARepositoryFillsInItsDefaults backs the "Create a job from this repository"
// path, which is the shortest route the product has from a registered repo to a job.
func TestPickingARepositoryFillsInItsDefaults(t *testing.T) {
	f := FromProject(testNamespace, runtimes(), library(), "data-pipelines")

	if f.CodeKind != string(model.CodeSourceGit) {
		t.Errorf("code kind = %q, want git", f.CodeKind)
	}
	if f.GitURL != "https://github.com/example/data-pipelines.git" {
		t.Errorf("URL = %q", f.GitURL)
	}
	if f.GitProjectRef != "data-pipelines" {
		t.Errorf("projectRef = %q", f.GitProjectRef)
	}
	// The credential comes with it, so the author does not have to know which one the repo
	// needs — that is the whole reason the library holds the association.
	if f.GitCredentialRef != "git-data-pipelines" {
		t.Errorf("credentialRef = %q, want the repository's own", f.GitCredentialRef)
	}
	// The revision does *not* come with it, and that is the one field where copying the library's
	// value would be wrong: the fixture's default revision is the branch "main", and a branch in
	// GitSource.Revision is refused by model.Validate. Pre-filling it would hand the author a form
	// whose save is guaranteed to fail, over a field they did not fill in.
	if f.GitRevision != "" {
		t.Errorf("revision = %q; a branch from the library must not be pre-filled as a commit",
			f.GitRevision)
	}
	if f.LibraryRevision() != "main" {
		t.Errorf("LibraryRevision() = %q, want the branch the library follows", f.LibraryRevision())
	}
	// An unknown project must leave a usable blank form rather than a half-filled one.
	blank := FromProject(testNamespace, runtimes(), library(), "no-such-repo")
	if blank.GitURL != "" || blank.GitProjectRef != "" {
		t.Errorf("an unknown project must not pre-fill anything: %+v", blank)
	}
}

// TestKeyPickerOffersOnlyTheChosenCredentialsKeys: the key column is a picker over the
// credential's declared keys, and offering another credential's keys would let a stale page
// save a reference that cannot resolve.
func TestKeyPickerOffersOnlyTheChosenCredentialsKeys(t *testing.T) {
	f := Form{Library: library(), Secrets: []SecretRow{{CredentialRef: "git-data-pipelines"}}}
	f.fillSecretKeys()

	got := f.Secrets[0].Keys
	if len(got) != 2 || got[0] != "username" || got[1] != "password" {
		t.Errorf("keys offered = %v, want the credential's own [username password]", got)
	}
	if f.Secrets[0].ResolvesTo != "git-data-pipelines" {
		t.Errorf("the row should preview the Secret it resolves to, got %q", f.Secrets[0].ResolvesTo)
	}

	// An empty credential offers nothing, rather than everything.
	empty := Form{Library: library(), Secrets: []SecretRow{{}}}
	empty.fillSecretKeys()
	if len(empty.Secrets[0].Keys) != 0 {
		t.Errorf("a row with no credential must offer no keys, got %v", empty.Secrets[0].Keys)
	}
}

// ---------------------------------------------------------------------------

func specWithSecretRef(credential, key string) model.DefinitionSpec {
	v := baseValues()
	v["secret.name"] = []string{"ref"}
	v["secret.credentialRef"] = []string{credential}
	v["secret.key"] = []string{key}
	v["secret.target"] = []string{"env"}
	v["secret.destination"] = []string{"SOME_VALUE"}
	return specOf(v)
}

// specWithGit is a submitted job cloning the library's repository.
//
// It names the repository and *not* a URL, because a URL is no longer something a submission can
// carry: resolveGit reads it from the library row. The revision is submitted, which is what a form
// coming back from an install with no forge looks like.
func specWithGit(credential string) model.DefinitionSpec {
	v := baseValues()
	v.Set("codeKind", "git")
	v.Set("gitProjectRef", "data-pipelines")
	v.Set("gitRevision", "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13")
	v.Set("gitEntrypoint", "run.py")
	v.Set("gitCredentialRef", credential)
	return specOf(v)
}

func specOf(v url.Values) model.DefinitionSpec {
	spec, _ := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	return spec
}

// TestARejectedRowCarriesItsOwnMessage: the summary at the top of a rejected form can only
// name a field path, and "secretRefs[0].credentialRef" is not an explanation. The reason has to
// reach the row, because for this particular refusal the fix is on another screen.
func TestARejectedRowCarriesItsOwnMessage(t *testing.T) {
	v := baseValues()
	// Two rows, and the first is one the *spec* skips, so the index arithmetic is actually
	// exercised: the broken row is second on screen and first in the spec.
	//
	// The first row used to be completely blank. DecodeForm now drops a row like that — clearing a
	// row is how the form removes one — so the offset is produced the way it still can be: Spec
	// skips a row that names no credential and has no label, and this one has only a destination
	// typed into it, which is an ordinary half-finished row.
	v["secret.name"] = []string{"", "bad"}
	v["secret.credentialRef"] = []string{"", "not-in-the-library"}
	v["secret.key"] = []string{"", "token"}
	v["secret.target"] = []string{"env", "env"}
	v["secret.destination"] = []string{"HALF_TYPED", "STOLEN"}

	f := DecodeForm(v, "/d", true, runtimes(), library())
	spec, _ := f.Spec()
	verr := &model.ValidationError{}
	verr.Errors = append(verr.Errors, resolverErrors(&spec)...)
	if err := spec.Validate(); err != nil {
		if ve, ok := errors.AsType[*model.ValidationError](err); ok {
			verr.Errors = append(verr.Errors, ve.Errors...)
		}
	}

	f.Errors = verr
	f.attachRowErrors()

	if f.Secrets[0].CredentialErr != "" {
		t.Errorf("the blank row must carry no error, got %q", f.Secrets[0].CredentialErr)
	}
	got := f.Secrets[1].CredentialErr
	if got == "" {
		t.Fatalf("the filled row carries no message; the author would see only a field path")
	}
	if !strings.Contains(got, "not-in-the-library") {
		t.Errorf("the message should name the credential that did not resolve: %q", got)
	}
}

func resolverErrors(spec *model.DefinitionSpec) []model.FieldError {
	r := LibraryResolver{Library: newStubLibrary(), Namespace: testNamespace, Scope: model.AllOrganisations()}
	return r.Resolve(context.Background(), spec)
}

// TestAnAuthorCannotReferenceACredentialTheyCannotSee is the sharpest test of the whole scope
// mechanism, and the reason scoping the library mattered more than scoping definitions.
//
// The interesting thing you can do with another team's database password is not look at it on a screen —
// it is mount it into a job. So the picker hiding it is cosmetic; what counts is that resolving a
// reference *by name* fails. This asserts the resolver carries the author's scope and not an
// unrestricted one, which is the mistake that would leave every other check in place and still leak.
func TestAnAuthorCannotReferenceACredentialTheyCannotSee(t *testing.T) {
	lib := newStubLibrary()
	lib.addOwnedCredential("org-b", "their-db", model.CredentialGeneric, "krow-cred-their-db",
		"username", "password")

	spec := model.DefinitionSpec{}
	spec.SecretRefs = []model.SecretRef{{
		Name: "db", CredentialRef: "their-db", Key: "password",
		Target: model.SecretTargetEnv, EnvName: "DB_PASSWORD",
	}}

	// A member of org-a, naming org-b's credential by its exact name.
	mine := LibraryResolver{Library: lib, Namespace: testNamespace, Scope: model.ScopeOf("org-a")}
	errs := mine.Resolve(context.Background(), &spec)
	if len(errs) == 0 {
		t.Fatal("an author resolved a credential belonging to an organisation they are not in")
	}
	// And nothing was filled in: the whole point of the resolver is that it is the sole writer of
	// SecretName, so a refused reference must leave that field empty rather than half-written.
	if spec.SecretRefs[0].SecretName != "" {
		t.Errorf("SecretName = %q on a refused reference", spec.SecretRefs[0].SecretName)
	}

	// A member of org-b resolves it, or the test above would pass on a broken stub.
	//
	// A *fresh* spec rather than clearing SecretName on the one above: that field may only ever be
	// written by the resolver, and TestOnlyTheResolverWritesAResolvedSecretName walks the repository to
	// keep it that way — including through tests. Rebuilding is also the more honest fixture, since it
	// is what a second save actually submits.
	theirSpec := model.DefinitionSpec{}
	theirSpec.SecretRefs = []model.SecretRef{{
		Name: "db", CredentialRef: "their-db", Key: "password",
		Target: model.SecretTargetEnv, EnvName: "DB_PASSWORD",
	}}
	theirs := LibraryResolver{Library: lib, Namespace: testNamespace, Scope: model.ScopeOf("org-b")}
	if errs := theirs.Resolve(context.Background(), &theirSpec); len(errs) != 0 {
		t.Fatalf("a member of org-b could not resolve their own credential: %+v", errs)
	}
	if theirSpec.SecretRefs[0].SecretName == "" {
		t.Error("a permitted reference was not resolved")
	}
}

// TestAZeroScopeResolvesNothing is the fail-closed half at this layer.
//
// A resolver constructed without a Scope — which is what a call site updated carelessly produces — must
// refuse every reference rather than allow every one. Visibly broken beats quietly permissive, and this
// is the assertion that decides which of the two a mistake becomes.
func TestAZeroScopeResolvesNothing(t *testing.T) {
	lib := newStubLibrary()
	spec := model.DefinitionSpec{}
	spec.SecretRefs = []model.SecretRef{{
		Name: "db", CredentialRef: "reporting-db", Key: "password",
		Target: model.SecretTargetEnv, EnvName: "DB_PASSWORD",
	}}

	var noScope model.Scope
	r := LibraryResolver{Library: lib, Namespace: testNamespace, Scope: noScope}
	if errs := r.Resolve(context.Background(), &spec); len(errs) == 0 {
		t.Error("a resolver with no scope resolved an unowned credential; the zero value must admit " +
			"nothing, so that forgetting it fails loudly")
	}
}

// TestAnUnownedLibraryEntryIsNotResolvable, which reverses what this asserted before.
//
// It used to check the opposite — that an unowned credential stayed usable — because organisations
// arrived after the library did and every existing row carried "". Migration 0007 assigns every one of
// them to the default organisation, so an unowned row is no longer data that exists: it is a row that
// escaped a migration, and resolving it would be the one path that reintroduces "" into a spec.
//
// The safety net is not here. An administrator reads unrestricted so a stray row is visible to whoever
// can fix it, and each library screen counts its own unassigned entries out loud.
func TestAnUnownedLibraryEntryIsNotResolvable(t *testing.T) {
	lib := newStubLibrary() // its fixtures are all unowned
	spec := model.DefinitionSpec{}
	spec.SecretRefs = []model.SecretRef{{
		Name: "db", CredentialRef: "reporting-db", Key: "password",
		Target: model.SecretTargetEnv, EnvName: "DB_PASSWORD",
	}}

	r := LibraryResolver{Library: lib, Namespace: testNamespace, Scope: model.ScopeOf("org-a")}
	if errs := r.Resolve(context.Background(), &spec); len(errs) == 0 {
		t.Error("an unowned credential resolved for a scoped author; since 0007 every row has an " +
			"organisation, so this one escaped the migration and must not be referenced")
	}

	// An administrator still resolves it, which is what makes the stray row fixable rather than stuck.
	admin := LibraryResolver{Library: lib, Namespace: testNamespace, Scope: model.AllOrganisations()}
	fresh := model.DefinitionSpec{}
	fresh.SecretRefs = []model.SecretRef{{
		Name: "db", CredentialRef: "reporting-db", Key: "password",
		Target: model.SecretTargetEnv, EnvName: "DB_PASSWORD",
	}}
	if errs := admin.Resolve(context.Background(), &fresh); len(errs) != 0 {
		t.Errorf("an administrator could not resolve a stray unowned credential: %+v", errs)
	}
}

// TestNoRepositoryDropsTheMessagesThePanelCannotShow.
//
// Found by the e2e check, which asserted "looks like a branch" and stopped seeing it. The cause was
// not that the rule had gone: `gitRevisionFields` renders *nothing at all* until a repository is
// picked, so submitting `gitRevision=main` with no repository produced a `code.git.revision` error
// with no input anywhere on the page to attach it to. Computed, returned, and rendered nowhere —
// which is the same defect the credential picker had, and the one §4 of the definition of done exists
// to forbid.
//
// The criterion is "can the author see the field this names", so `code.git.path` — an input outside
// that block — must survive, or the fix would hide a mistake somebody could have corrected.
func TestNoRepositoryDropsTheMessagesThePanelCannotShow(t *testing.T) {
	drop := []model.FieldError{
		{Field: "code.git.url", Message: "required"},
		{Field: "code.git.revision", Message: `"main" looks like a branch`},
	}
	keep := []model.FieldError{
		{Field: "code.git.path", Message: "must be a relative path inside the repository"},
		{Field: "name", Message: "must be a DNS name"},
	}

	got := withoutField(append(append([]model.FieldError{}, drop...), keep...),
		"code.git.url", "code.git.revision")
	if len(got) != len(keep) {
		t.Fatalf("errors = %+v, want only %+v", got, keep)
	}
	for i, want := range keep {
		if got[i] != want {
			t.Errorf("error %d = %+v, want %+v", i, got[i], want)
		}
	}
	// And the replacement message is the one the author can act on.
	v := baseValues()
	v.Set("codeKind", "git")
	v.Set("gitRevision", "main")
	spec, _ := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	errs := checkGitProject(spec)
	if len(errs) != 1 || errs[0].Field != "code.git.projectRef" {
		t.Fatalf("errors = %+v, want one on code.git.projectRef", errs)
	}
}
