package ui

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// TestDriftDistinguishesNotCheckedFromClean is the property the whole report hangs on.
//
// An instance with no cluster, or without `list` on secrets, has verified nothing. Rendering that as
// "the library is clean" would be a screen lying about the one thing it exists to confirm — the same
// failure the overview avoids by printing "—" instead of 100%.
func TestDriftDistinguishesNotCheckedFromClean(t *testing.T) {
	creds := []model.Credential{credentialNamed("db")}

	failed := newDrift(creds, nil, errors.New("krow may not list Secrets there"), testNow)
	if failed.Checked {
		t.Error("a failed comparison reported itself as checked")
	}
	if failed.Clean() {
		t.Error("a failed comparison reported the library clean")
	}
	if failed.Note == "" {
		t.Error("a failed comparison must say why")
	}
	// And it must not invent findings out of a failure: an empty list from an error is not evidence
	// that anything is missing.
	if len(failed.Missing) != 0 || len(failed.Orphans) != 0 {
		t.Errorf("a failed comparison produced findings: %+v", failed)
	}

	clean := newDrift(creds, []port.SecretPresence{{Name: "krow-cred-db"}}, nil, testNow)
	if !clean.Checked || !clean.Clean() {
		t.Errorf("a matching library was not reported clean: %+v", clean)
	}
}

// TestAMissingSecretIsReportedAgainstItsCredential: the urgent half. Every job mounting it sits in
// CreateContainerConfigError for ever, which internal/krow/watch now records instead of omitting.
func TestAMissingSecretIsReportedAgainstItsCredential(t *testing.T) {
	creds := []model.Credential{
		credentialNamed("db"),
		credentialNamed("api"),
	}
	d := newDrift(creds, []port.SecretPresence{{Name: "krow-cred-api"}}, nil, testNow)

	if len(d.Missing) != 1 || d.Missing[0] != "db" {
		t.Errorf("Missing = %v, want the credential name and not the Secret name", d.Missing)
	}
	if len(d.Orphans) != 0 {
		t.Errorf("Orphans = %+v, want none", d.Orphans)
	}
}

// TestAnUnclaimedSecretIsReportedAsAnOrphan: litter, and not harmless — the Secret name is derived from
// the credential name, so an orphan blocks registering that name again.
func TestAnUnclaimedSecretIsReportedAsAnOrphan(t *testing.T) {
	d := newDrift(
		[]model.Credential{credentialNamed("db")},
		[]port.SecretPresence{
			{Name: "krow-cred-db"},
			{Name: "krow-cred-old", CredentialName: "old", CreatedAt: testNow.Add(-72 * time.Hour)},
		},
		nil, testNow)

	if len(d.Orphans) != 1 {
		t.Fatalf("Orphans = %+v, want one", d.Orphans)
	}
	o := d.Orphans[0]
	if o.Name != "krow-cred-old" || o.Credential != "old" {
		t.Errorf("orphan = %+v", o)
	}
	if o.Age != "3d" {
		t.Errorf("age = %q, want 3d — coarse is the point, an exact age is never the question", o.Age)
	}
	if len(d.Missing) != 0 {
		t.Errorf("Missing = %v, want none", d.Missing)
	}
}

// TestASecretNotCreatedByKrowIsNotAnOrphan is about what the inventory is asked for rather than about
// newDrift: the label selector means an operator's own Secret is never in the list, so it can never be
// reported as litter. Asserted here because the consequence of getting it wrong is telling somebody to
// delete a Secret krow did not make.
func TestASecretNotCreatedByKrowIsNotAnOrphan(t *testing.T) {
	// The inventory only ever returns krow-labelled objects, so an empty presence list with a
	// credential registered means "the Secret is gone" — never "there is a foreign Secret here".
	d := newDrift([]model.Credential{credentialNamed("db")}, nil, nil, testNow)
	if len(d.Orphans) != 0 {
		t.Errorf("orphans invented from an empty inventory: %+v", d.Orphans)
	}
	if len(d.Missing) != 1 {
		t.Errorf("Missing = %v, want the credential whose Secret is absent", d.Missing)
	}
}

// TestTheCompactDriftReportStillKeepsThreeStatesApart.
//
// "The library and the cluster" was a card with two headings, two paragraphs and a table, and it
// was removed because the screen it sat on was long enough that the table people came for was
// below the fold. What must not have gone with it is the *report*: a Secret vanishing from under a
// credential is the failure this product is least willing to be silent about, because every job
// mounting one sits in CreateContainerConfigError for ever and nothing else on any screen says
// why.
//
// So the compression is presentational and this asserts the part that is not presentational: three
// states, three different renderings, and "could not check" never rendered as clean — the same rule
// the overview follows when it prints "—" instead of 100%.
func TestTheCompactDriftReportStillKeepsThreeStatesApart(t *testing.T) {
	creds := []model.Credential{credentialNamed("db")}

	unchecked := LibraryView{
		Namespace: "krow-jobs",
		Drift:     newDrift(creds, nil, errors.New("krow may not list Secrets there"), testNow),
	}
	got := unchecked.DriftNotices()
	if len(got) != 1 {
		t.Fatalf("an unchecked library produced %d notices: %+v", len(got), got)
	}
	if got[0].Class == "" {
		t.Error("an unchecked comparison renders as a plain sentence, which is how it gets read " +
			"as a clean one")
	}
	if !strings.Contains(got[0].Text, "may not list Secrets") {
		t.Errorf("the notice does not carry the reason: %q", got[0].Text)
	}

	clean := LibraryView{
		Namespace: "krow-jobs",
		Drift:     newDrift(creds, []port.SecretPresence{{Name: "krow-cred-db"}}, nil, testNow),
	}
	got = clean.DriftNotices()
	if len(got) != 1 {
		t.Fatalf("a clean library produced %d notices: %+v", len(got), got)
	}
	// A positive sentence, and it has to exist: with nothing rendered, "we looked and it is fine"
	// and "we did not look" would both be an absence.
	if got[0].Class != "" {
		t.Errorf("a clean library is reported in a %q box", got[0].Class)
	}
	if !strings.Contains(got[0].Text, "krow-jobs") {
		t.Errorf("the clean sentence does not name the namespace it checked: %q", got[0].Text)
	}

	drifted := LibraryView{
		Namespace: "krow-jobs",
		Drift: newDrift(
			[]model.Credential{credentialNamed("db"), credentialNamed("api")},
			[]port.SecretPresence{
				{Name: "krow-cred-api"},
				{Name: "krow-cred-old", CredentialName: "old", CreatedAt: testNow.Add(-72 * time.Hour)},
			},
			nil, testNow),
	}
	got = drifted.DriftNotices()
	if len(got) != 2 {
		t.Fatalf("missing material and litter produced %d notices, want one each: %+v", len(got), got)
	}
	// The urgent one first, and in the error box: the two findings are not equally bad, and a
	// credential with no material behind it is the one somebody has to act on now.
	if got[0].Class != "errbox" {
		t.Errorf("a missing Secret is reported in %q, want errbox", got[0].Class)
	}
	if !strings.Contains(got[0].Text, "db") || strings.Contains(got[0].Text, "krow-cred-old") {
		t.Errorf("the missing notice names the wrong thing: %q", got[0].Text)
	}
	if !strings.Contains(got[0].Text, "CreateContainerConfigError") {
		t.Errorf("the missing notice does not say what it costs: %q", got[0].Text)
	}
	if got[1].Class != "warnbox" {
		t.Errorf("litter is reported in %q, want warnbox", got[1].Class)
	}
	if !strings.Contains(got[1].Text, "krow-cred-old (3d)") {
		t.Errorf("the orphan notice does not name the Secret and its age: %q", got[1].Text)
	}
	// And still no adopt path offered, in the words as well as in the code: a credential exists
	// only if krow created its Secret.
	if !strings.Contains(got[1].Text, "kubectl delete secret") {
		t.Errorf("the orphan notice does not say how to clear it: %q", got[1].Text)
	}
}

// TestAMissingSecretIsBadgedOnItsOwnRowOnlyWhenTheCheckRan.
//
// The row badge is what replaced the list of names in the removed card, and it is only honest when
// the comparison actually happened. An instance with no cluster must render no badges *and* say so
// above the table — a table of unbadged rows on an unchecked library is the screen claiming
// something it never looked at.
func TestAMissingSecretIsBadgedOnItsOwnRowOnlyWhenTheCheckRan(t *testing.T) {
	rows := []CredentialRow{{Name: "db"}, {Name: "api"}}

	checked := LibraryView{Credentials: append([]CredentialRow(nil), rows...)}
	checked.Drift = DriftView{Checked: true, Missing: []string{"db"}}
	applyDriftToRows(&checked)
	if !checked.Credentials[0].SecretMissing || checked.Credentials[1].SecretMissing {
		t.Errorf("badges = %+v, want it on db alone", checked.Credentials)
	}

	unchecked := LibraryView{Credentials: append([]CredentialRow(nil), rows...)}
	unchecked.Drift = DriftView{Note: "no cluster is attached"}
	applyDriftToRows(&unchecked)
	for _, c := range unchecked.Credentials {
		if c.SecretMissing {
			t.Errorf("%s is badged as missing on a library that was never compared", c.Name)
		}
	}
}

// TestTheUnassignedWarningIsAboutTheTableItSitsOn.
//
// One count became two when the screen became two, and this is why: a combined figure on the
// Repositories screen would say "4 entries" over a table of two, which reads as a bug in the count
// rather than as a warning about credentials somewhere else.
func TestTheUnassignedWarningIsAboutTheTableItSitsOn(t *testing.T) {
	repo := unassignedNote(2, "repository")
	cred := unassignedNote(2, "credential")
	if repo == cred {
		t.Error("both screens carry the same sentence; an unassigned repository is a clone URL and " +
			"an unassigned credential is the production database password")
	}
	if !strings.Contains(repo, "2 repositories") || !strings.Contains(cred, "2 credentials") {
		t.Errorf("the warnings do not name what they are about:\n%s\n%s", repo, cred)
	}
	// Singular reads as English, because a warning with "1 credentials" in it is a warning people
	// stop reading.
	one := unassignedNote(1, "credential")
	if !strings.Contains(one, "1 credential here belongs") {
		t.Errorf("the singular does not agree: %q", one)
	}
	for _, s := range []string{repo, cred, one} {
		if !strings.Contains(s, "administrator") {
			t.Errorf("the warning does not say who can fix it: %q", s)
		}
	}
}

var testNow = time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

// credentialNamed builds a credential whose Secret name is *derived*, never assigned.
//
// The first version of this helper set c.Spec.SecretName directly and TestNoOneElseWritesASecretName
// refused it: ui.LibraryResolver is the sole writer of that field, and a test that assigns it is a test
// that would keep passing after the derivation changed. Using model.CredentialSecretName is both what
// the invariant demands and the stronger assertion — the drift report is compared against the same name
// the writer would produce.
func credentialNamed(name string) model.Credential {
	c := model.Credential{}
	c.Name = name
	c.Spec = model.CredentialSpec{SecretName: model.CredentialSecretName(name)}
	return c
}

// stubNotifier is the configured target set.
type stubNotifier struct{ names []string }

func (s stubNotifier) Names() []string { return s.names }

func (s stubNotifier) Has(name string) bool {
	return slices.Contains(s.names, name)
}

// TestAnUnconfiguredNotifyTargetIsRefusedAtTheForm closes SEC-10, whose real content was not a missing
// check but a comment claiming one existed.
//
// Server.Notifier's doc said "the form offers a picker over the configured target names and refuses one
// that is not configured — at the form, rather than at the first failed run". Nothing did. A definition
// could name anything and the first sign of trouble was a run that notified nobody.
func TestAnUnconfiguredNotifyTargetIsRefusedAtTheForm(t *testing.T) {
	s := &Server{Notifier: stubNotifier{names: []string{"ops-slack"}}}

	spec := model.DefinitionSpec{}
	spec.Notify = model.NotifySpec{When: model.NotifyOnFailure, Target: "does-not-exist"}
	errs := s.checkNotifyTarget(spec)
	if len(errs) != 1 {
		t.Fatalf("errors = %+v, want one", errs)
	}
	if errs[0].Field != "notify.target" {
		t.Errorf("field = %q", errs[0].Field)
	}
	// The message has to name what *is* configured, or the author cannot act on it: the fix is
	// choosing a real name or asking an operator, and neither is guessable from "invalid target".
	if !strings.Contains(errs[0].Message, "ops-slack") {
		t.Errorf("message does not say what is configured: %q", errs[0].Message)
	}

	// A configured one passes.
	spec.Notify.Target = "ops-slack"
	if errs := s.checkNotifyTarget(spec); len(errs) != 0 {
		t.Errorf("a configured target was refused: %+v", errs)
	}

	// Empty is legal here. Whether it is *allowed* depends on When, and that coupling belongs to
	// model.Validate, which can see both fields — duplicating it here would put the same rule in two
	// places and eventually in disagreement.
	spec.Notify.Target = ""
	if errs := s.checkNotifyTarget(spec); len(errs) != 0 {
		t.Errorf("an empty target was refused here: %+v", errs)
	}
}

// TestNoNotifierConfiguredNamesTheOperatorFix: with nothing configured at all, the message must not
// read as "your target is wrong" — the target may be perfectly reasonable and the instance simply has
// no way to reach anything.
func TestNoNotifierConfiguredNamesTheOperatorFix(t *testing.T) {
	s := &Server{}
	spec := model.DefinitionSpec{}
	spec.Notify = model.NotifySpec{When: model.NotifyOnFailure, Target: "ops-slack"}

	errs := s.checkNotifyTarget(spec)
	if len(errs) != 1 {
		t.Fatalf("errors = %+v, want one", errs)
	}
	if !strings.Contains(errs[0].Message, "no notification targets configured") {
		t.Errorf("message = %q", errs[0].Message)
	}
}

// TestACredentialCannotBeRegisteredInAnotherOrganisation is the write-side check, and it is the one that
// matters — the picker only offers what the caller may assign, which a hand-made POST ignores entirely.
//
// It is asserted on mayAssign rather than through the handler because the handler writes a Secret, and a
// test that had to stub the secret writer to check an authorisation rule would be testing two things and
// failing for either reason.
func TestACredentialCannotBeRegisteredInAnotherOrganisation(t *testing.T) {
	member := &model.Principal{
		Account:  model.Account{ObjectMeta: model.ObjectMeta{UID: "1"}, Role: model.RoleAuthor},
		OrgRoles: map[string]model.Role{"org-a": model.RoleAuthor},
	}
	s := &Server{Logger: slog.New(slog.DiscardHandler), Identity: stubIdentity{}}
	r := httptest.NewRequest(http.MethodPost, "/library/credentials", nil)
	r = r.WithContext(withPrincipal(r.Context(), member))

	if !s.mayAssign(r, "org-a") {
		t.Error("a member could not register in their own organisation")
	}
	if s.mayAssign(r, "org-b") {
		t.Error("a member registered a credential in an organisation they are not in")
	}
	// Unassigned is always permitted at this layer. The *form* requires a choice — that is where the
	// stricter rule for credentials lives — but the model still accepts "" because every row written
	// before organisations existed carries it, and refusing those would empty the library on upgrade.
	if !s.mayAssign(r, "") {
		t.Error("leaving something unassigned was refused; that is what every pre-upgrade row is")
	}

	// An admin may assign anywhere: an admin who could not reach an organisation could not fix it.
	admin := &model.Principal{
		Account: model.Account{ObjectMeta: model.ObjectMeta{UID: "2"}, Role: model.RoleAdmin},
	}
	ar := httptest.NewRequest(http.MethodPost, "/library/credentials", nil)
	ar = ar.WithContext(withPrincipal(ar.Context(), admin))
	if !s.mayAssign(ar, "org-b") {
		t.Error("an admin could not assign to an organisation they are not a member of")
	}
}

// TestUnassignedEntriesAreCountedOnlyWhenThereIsSomewhereToPutThem.
//
// On an install with no organisations, "unassigned" is not a gap — it is the only possible state, and a
// warning about it would be noise on every screen for ever. The count exists to drive a warning, so it
// must be zero exactly when the warning would be wrong.
func TestUnassignedEntriesAreCountedOnlyWhenThereIsSomewhereToPutThem(t *testing.T) {
	// With authentication disabled organisationChoices returns nothing, so nothing is counted.
	s := &Server{Logger: slog.New(slog.DiscardHandler)}
	r := httptest.NewRequest(http.MethodGet, "/library", nil)
	if got := s.organisationChoices(r); len(got) != 0 {
		t.Errorf("choices with no identity store = %v, want none", got)
	}
}

// stubIdentity is enough of the store for the ownership checks: they never read it, because membership
// comes from the principal and not from a query.
type stubIdentity struct{ IdentityStore }

// TestTheDeadlineCeilingAppliesToABlankTimeout is the half without which the ceiling is not one.
//
// ActiveDeadlineSeconds is a pointer and Kubernetes treats absent as "no deadline". So an author who leaves
// the field blank — and it lives behind the advanced toggle, so most never see it — gets a job that runs until
// it finishes or its node dies. Refusing only larger explicit values would cap the careful author and leave
// everybody else unbounded.
func TestTheDeadlineCeilingAppliesToABlankTimeout(t *testing.T) {
	s := &Server{MaxActiveDeadline: 3600}

	var spec model.DefinitionSpec
	if errs := s.capActiveDeadline(&spec); len(errs) != 0 {
		t.Fatalf("a blank timeout was refused: %+v", errs)
	}
	got := spec.Execution.ActiveDeadlineSeconds
	if got == nil {
		t.Fatal("a blank timeout was left unbounded, so the ceiling caps nothing")
	}
	if *got != 3600 {
		t.Errorf("timeout = %d, want the ceiling 3600", *got)
	}
}

// TestTheDeadlineCeilingRefusesALongerValue, and names the number so the author knows what to type.
func TestTheDeadlineCeilingRefusesALongerValue(t *testing.T) {
	s := &Server{MaxActiveDeadline: 3600}
	tooLong := int64(7200)
	spec := model.DefinitionSpec{}
	spec.Execution.ActiveDeadlineSeconds = &tooLong

	errs := s.capActiveDeadline(&spec)
	if len(errs) != 1 {
		t.Fatalf("errors = %+v, want one", errs)
	}
	if errs[0].Field != "execution.activeDeadlineSeconds" {
		t.Errorf("field = %q", errs[0].Field)
	}
	if !strings.Contains(errs[0].Message, "3600") {
		t.Errorf("the message does not name the ceiling: %q", errs[0].Message)
	}
	// Refused rather than silently lowered: an author who asked for two hours and got one without being told
	// would debug a job killed at an hour they never chose.
	if *spec.Execution.ActiveDeadlineSeconds != 7200 {
		t.Error("a refused value was rewritten anyway")
	}

	// A shorter value passes untouched.
	shorter := int64(600)
	ok := model.DefinitionSpec{}
	ok.Execution.ActiveDeadlineSeconds = &shorter
	if errs := s.capActiveDeadline(&ok); len(errs) != 0 {
		t.Errorf("a value under the ceiling was refused: %+v", errs)
	}
	if *ok.Execution.ActiveDeadlineSeconds != 600 {
		t.Error("a value under the ceiling was rewritten")
	}
}

// TestNoCeilingChangesNothing: every install before this had none, and their next save must not acquire a
// timeout nobody asked for.
func TestNoCeilingChangesNothing(t *testing.T) {
	s := &Server{}
	var spec model.DefinitionSpec
	if errs := s.capActiveDeadline(&spec); len(errs) != 0 {
		t.Fatalf("errors with no ceiling: %+v", errs)
	}
	if spec.Execution.ActiveDeadlineSeconds != nil {
		t.Errorf("a timeout of %d was invented with no ceiling configured",
			*spec.Execution.ActiveDeadlineSeconds)
	}
	huge := int64(1 << 40)
	spec.Execution.ActiveDeadlineSeconds = &huge
	if errs := s.capActiveDeadline(&spec); len(errs) != 0 {
		t.Errorf("a huge value was refused with no ceiling configured: %+v", errs)
	}
}

// TestTheTimeoutHintSaysWhatBlankMeans. The same field means two different things on two instances — no
// deadline, or the ceiling — and a static sentence would be wrong on one of them.
func TestTheTimeoutHintSaysWhatBlankMeans(t *testing.T) {
	if got := (Form{}).TimeoutHint(); !strings.Contains(got, "no deadline at all") {
		t.Errorf("with no ceiling the hint does not say blank means unbounded: %q", got)
	}
	got := Form{MaxActiveDeadline: 3600}.TimeoutHint()
	if !strings.Contains(got, "3600") {
		t.Errorf("with a ceiling the hint does not name it: %q", got)
	}
	if strings.Contains(got, "no deadline at all") {
		t.Errorf("with a ceiling the hint still claims blank is unbounded: %q", got)
	}
}

// A username is not a secret, and masking it was a copy-paste rather than a decision.
//
// Every single-line credential field rendered as type=password, username included. The cost is
// one-sided: nobody can check what they typed, so a transposed character in a login name is
// discovered hours later as "ssh connected as the wrong user"; the browser is invited to save it as
// a password; and a screen reader announces it as one. There is nothing on the other side — the
// account a machine credential names is usually printed in the playbook that uses it.
//
// The other half of the assertion matters more: everything else must still be masked, and the zero
// value must be the masked one, so a key added to the table without a thought is safe.
func TestOnlyTheUsernameIsShownInTheClear(t *testing.T) {
	for _, kind := range []model.CredentialType{
		model.CredentialGitToken, model.CredentialSSH, model.CredentialSSH,
		model.CredentialGeneric, model.CredentialVaultPassword,
	} {
		t.Run(string(kind), func(t *testing.T) {
			for _, f := range kind.Fields() {
				if f.Key == "username" {
					if !f.Plain {
						t.Error("the username is masked; it is not a secret and hiding it only " +
							"stops the person typing it from checking it")
					}
					continue
				}
				if f.Plain {
					t.Errorf("%q renders in the clear; only a field that is demonstrably not a "+
						"secret may, and the zero value must stay masked", f.Key)
				}
			}
		})
	}
}

// And through the template, because the field flag is only worth what the markup does with it.
func TestTheCredentialFormMasksEverythingButTheUsername(t *testing.T) {
	html := render(t, NextCredentialFields((&Server{}).fieldsFor(model.CredentialSSH)))

	if !strings.Contains(html, `type="text"`) || !strings.Contains(html, `name="value.username"`) {
		t.Errorf("the username is not a visible text input:\n%s", html)
	}
	// The password-typed inputs must still be there for the rest.
	if !strings.Contains(html, `type="password"`) {
		t.Error("nothing is masked any more; the change was meant to exempt one field, not all")
	}
	// A username typed into a field the browser thinks is a password gets offered to the password
	// manager, which is how a login name ends up saved as a credential nobody can find again.
	i := strings.Index(html, `name="value.username"`)
	if i < 0 {
		t.Fatal("no username field")
	}
	start := strings.LastIndex(html[:i], "<input")
	if start < 0 {
		t.Fatal("no input around the username field")
	}
	field := html[start : i+200]
	if strings.Contains(field, "new-password") {
		t.Errorf("the username field still asks for password autocomplete:\n%s", field)
	}
}
