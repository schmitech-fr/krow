package ui

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The structural half of the library-only secrets rule.
//
// README.md claims that a job can only mount a Secret registered in the library, and
// DEFINITION_OF_DONE.md states the mechanism: SecretRef.SecretName and
// GitSource.CredentialsSecret are written by ui.LibraryResolver and by nothing else. The
// behavioural tests in resolve_test.go check that the resolver refuses the wrong things —
// but they say nothing about a *future* handler that sets the field directly and bypasses
// the resolver entirely. Nothing in the repository would notice that.
//
// So this is the same technique secretwrite.TestSecretTypesAppearOnlyInThisPackage uses for
// the first secrets rule, which is why that one holds: walk the repository, find every
// assignment, and compare the set against a committed list. A new write fails the build and
// has to be justified by adding it here — which puts the decision in a diff, in front of a
// reviewer, instead of in a handler nobody re-reads.
//
// It is a golden *set* rather than a per-file allowlist on purpose. Allowing a whole file
// would let a later edit add a second, bad assignment to a file that is already permitted —
// and the files involved are the largest ones in the package, which is exactly where that
// would hide.

// assignment matches `<something>.SecretName =` and `<something>.CredentialsSecret =`,
// excluding `==` so a comparison is not mistaken for a write.
var assignment = regexp.MustCompile(`\.(SecretName|CredentialsSecret)\s*(=[^=]|\+=)`)

// literalWrite matches the field being set in a composite literal — `SecretName: value` — which
// the assignment regex above cannot see. That blindness was audit TEST-1, and it was not
// theoretical: the one historical bypass of this rule (`SecretName: form.SecretName`, the adopt
// path) was exactly this shape and lived here unseen.
var literalWrite = regexp.MustCompile(`\b(SecretName|CredentialsSecret):\s*(.+)$`)

// derivedName is the one literal value that is safe by construction: a name derived from the
// credential's own, taking no user input. Permitted as a *rule* rather than as listed lines,
// because the demo's blueprints use it a dozen times and an exact-line list would make every
// blueprint edit a two-file change without adding any scrutiny — the scrutiny is the derivation.
var derivedName = regexp.MustCompile(`^model\.CredentialSecretName\(`)

// permittedWrites is every place in the repository allowed to assign one of those fields.
//
// Each entry is "<path>: <the line, trimmed>". The line is included, not just the file,
// because the point is to notice a *new* write rather than a new file.
var permittedWrites = []string{
	// The resolver. These four are the rule itself: clear the field, then set it from the
	// credential the author picked — or leave it cleared, which is what makes an unresolved
	// reference impossible to save.
	`internal/krow/ui/resolve.go: g.CredentialsSecret = ""`,
	`internal/krow/ui/resolve.go: g.CredentialsSecret = cred.Spec.SecretName`,
	`internal/krow/ui/resolve.go: ref.SecretName = ""`,
	`internal/krow/ui/resolve.go: ref.SecretName = cred.Spec.SecretName`,
	// The third reference kind, added with the runtime credential bindings. Same two lines and the
	// same rule: cleared first, then set from the credential the author picked — so a binding that
	// did not resolve carries no Secret name and model.Validate refuses to store it.
	//
	// It matters more here than for a SecretRef, because a binding's *path* is derived too: the form
	// has no mount-path field at all, so a crafted POST has nowhere to put either half.
	`internal/krow/ui/resolve.go: b.SecretName = ""`,
	`internal/krow/ui/resolve.go: b.SecretName = cred.Spec.SecretName`,

	// A different field on a different type: CredentialSpec.SecretName is the name of the
	// Secret krow is about to create for a new credential. It is library metadata, not a
	// reference on a definition, and no job reaches a Secret through it — the resolver above
	// is still what copies it onto a spec.
	//
	// Note the right-hand side takes no input: the name is derived from the credential's own
	// name. That is what closed the last gap here. While a credential could adopt an existing
	// Secret, this field was also set from a form value, and the assignment regex never saw it
	// because a composite literal (`SecretName: form.SecretName`) is not an assignment — the
	// blindness that literalWrite now covers (audit TEST-1).
	`internal/krow/ui/library.go: cred.Spec.SecretName = model.CredentialSecretName(form.Name)`,

	// Composite-literal writes, held to the same standard. Each one propagates an
	// already-resolved value or reads one back from storage; none takes form input.
	//
	// The emitter copying the resolved Secret onto the pod's projected volume — the field's
	// whole purpose.
	// The git delivery hands it to the clone container it shares with the repository sync Job, and
	// that builder puts it on the volume.
	`internal/krow/emit/code.go: HostKeys: hostKeys, CredentialsSecret: g.CredentialsSecret,`,
	`internal/krow/emit/code.go: SecretName: c.CredentialsSecret,`,
	// The repository sync Job (emit.RepoSyncJob): the Secret of the credential the *repository*
	// names, looked up in the library under the repository's organisation by apply.RepoSyncer —
	// the same lookup the resolver makes, and no request carries a name to it. Its only input is a
	// stored repository's CredentialRef, which the repository form resolved and checked when it
	// was saved.
	`internal/krow/apply/reposync.go: Project: p, CredentialsSecret: secret, Image: s.Image, ServiceAccount: s.ServiceAccount,`,
	`internal/krow/emit/reposync.go: HostKeys: hostKeys, CredentialsSecret: s.CredentialsSecret,`,
	// The store reading back what the resolver wrote. The value comes from a column, and the
	// only writer of that column is Create/Update persisting a resolved spec.
	`internal/krow/store/sqlite.go: CredentialRef: gitCredentialRef, CredentialsSecret: gitSecret.String,`,
	// Two views copying a credential's own metadata onto screens — CredentialSpec.SecretName
	// again, not a reference on a definition.
	`internal/krow/ui/library.go: SecretName:      c.Spec.SecretName,`,
	`internal/krow/ui/options.go: SecretName:   c.Spec.SecretName,`,
	// The edit screen showing a credential its own Secret's name. Read back from storage, and not
	// steerable: the row is fetched by id under the caller's scope, and the name is whatever was
	// derived from the credential's name when it was created. There is no field on the edit form
	// and no parameter in the body that this reads — the same standard as the two lines above.
	//
	// The rotation *also* names that Secret, as SecretRequest.Name, and is deliberately not listed:
	// that field is not one of the two this rule is about. Worth stating rather than leaving to be
	// rediscovered — the first version of this entry listed it and the test rejected it as a write
	// that does not exist, which is the list doing its other job.
	`internal/krow/ui/library.go: SecretName:  cred.Spec.SecretName,`,
}

func TestOnlyTheResolverWritesAResolvedSecretName(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("locate repository root: %v", err)
	}

	var found []string
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			// Not ours to police, and .krow-data holds a SQLite file that is not source.
			case ".git", "vendor", "node_modules", ".krow-data":
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") {
			return nil
		}
		// Generated template output mirrors whatever the .templ said; policing both would
		// report every finding twice.
		if strings.HasSuffix(name, "_templ.go") {
			return nil
		}
		// This file quotes the assignments it permits, so it would match itself.
		if name == "invariant_test.go" {
			return nil
		}
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		// Test fixtures build specs by hand constantly, and a fixture is not a write path a
		// request can reach. The assignment check still covers tests — an assignment in one has
		// historically meant a helper mutating shared state — but literals in tests are noise.
		isTest := strings.HasSuffix(name, "_test.go")
		for line := range strings.SplitSeq(string(body), "\n") {
			trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			// A comment describing an assignment is documentation, not one.
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			if assignment.MatchString(trimmed) {
				found = append(found, rel+": "+trimmed)
				continue
			}
			if isTest {
				continue
			}
			if m := literalWrite.FindStringSubmatch(trimmed); m != nil {
				// Struct *declarations* ("SecretName string `json:...`") are not writes.
				if strings.HasPrefix(m[2], "string") {
					continue
				}
				if derivedName.MatchString(m[2]) {
					continue
				}
				found = append(found, rel+": "+trimmed)
			}
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk repository: %v", walkErr)
	}

	slices.Sort(found)
	want := slices.Clone(permittedWrites)
	slices.Sort(want)

	// Reported as two lists rather than a diff, because the two failures need different
	// actions: an unexpected write has to be justified or removed, and a missing one means
	// the rule's own implementation moved and this list is now stale.
	for _, got := range found {
		if !slices.Contains(want, got) {
			t.Errorf("unexpected write to a resolved Secret name:\n    %s\n"+
				"  SecretRef.SecretName and GitSource.CredentialsSecret are what reach an emitted\n"+
				"  manifest, and ui.LibraryResolver is meant to be the only thing that sets them —\n"+
				"  that is what makes \"krow mounts only Secrets you registered\" true rather than\n"+
				"  merely intended. If this write is correct, add it to permittedWrites with a\n"+
				"  comment saying why it cannot be used to name an arbitrary Secret.", got)
		}
	}
	for _, expected := range want {
		if !slices.Contains(found, expected) {
			t.Errorf("permittedWrites lists a write that no longer exists:\n    %s\n"+
				"  The rule's implementation has moved. Update the list, and check the rule still\n"+
				"  holds where it went.", expected)
		}
	}
}

// TestTheCredentialFormCannotNameASecret is the same property for the library screen.
//
// A credential exists only if krow created the Secret behind it. That used to be one of two
// modes — the other pointed a credential at a Secret that already existed, by name — and the
// difference matters more than it looks: with adoption available, "registered in the library"
// meant "somebody typed this name into a box", so the library could vouch for material it had
// never written and had no way to inspect. A Secret made by another operator, or by a job, or
// holding a token for something the author was never granted, all registered identically.
//
// The rule now is that the name is derived from the credential's own name and nothing else, so
// the set of Secrets a credential can name is exactly the set krow writes. This asserts the
// two things that make that true and would each be easy to undo by accident: the handler reads
// no name from the request, and the derivation takes no argument other than the credential.
func TestTheCredentialFormCannotNameASecret(t *testing.T) {
	body, err := os.ReadFile("library.go")
	if err != nil {
		t.Fatalf("read library.go: %v", err)
	}
	src := string(body)

	// The parameter names a crafted POST would use to supply one directly, and the mode
	// switch that used to select between creating and adopting.
	for _, param := range []string{`"secretName"`, `"mode"`, `Get("keys")`} {
		if strings.Contains(src, param) {
			t.Errorf("createCredential reads %s. A credential's Secret must be one krow created, "+
				"so its name is derived from the credential — never submitted.", param)
		}
	}
	if !strings.Contains(src, "model.CredentialSecretName(form.Name)") {
		t.Error("the Secret name is no longer derived by model.CredentialSecretName(form.Name). " +
			"If the derivation moved, check it still takes nothing from the request.")
	}
}

// TestTheFormOffersNoSecretNameField is the other half, from the wire rather than the code.
//
// DecodeForm not reading a field is what makes a crafted POST harmless, so this asserts the
// absence of the parameter names a request would have to use. A grep rather than a
// round-trip test because the property is "there is no such field", and you cannot
// round-trip something that does not exist.
func TestTheFormOffersNoSecretNameField(t *testing.T) {
	body, err := os.ReadFile("form.go")
	if err != nil {
		t.Fatalf("read form.go: %v", err)
	}
	// The names a request would send to try to supply a Secret directly.
	for _, param := range []string{`"secret.secretName"`, `"gitCredentialsSecret"`} {
		if strings.Contains(string(body), param) {
			t.Errorf("DecodeForm reads %s. A Secret name must not be submittable: "+
				"it is resolved from the chosen credential, which is the whole of the rule.", param)
		}
	}
}

// TestNoSourceFileCarriesMojibake: audit BUG-34. A file once went through a Windows-1252 round trip and
// every "—" in it became three characters of garbage — 75 of them in write.go, many inside messages the screens print, and
// unnoticed for three months because Go compiles it happily. The sequences below are what UTF-8
// punctuation turns into after that round trip; none of them is ever meant.
func TestNoSourceFileCarriesMojibake(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("locate repository root: %v", err)
	}
	// Spelled as escapes so this file does not match itself: U+00E2 U+20AC, U+00C3 U+2014 and U+00C2 U+00A7 in UTF-8.
	marks := []string{"\u00e2\u20ac", "\u00c3\u2014", "\u00c2\u00a7"}
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "charts":
				return filepath.SkipDir
			}
			return nil
		}
		// Source only. The prose (CHANGELOG, the audit) quotes these sequences on purpose, to say what
		// was fixed, and a test that refused the sentence describing it would be a test of nothing.
		switch filepath.Ext(path) {
		case ".go", ".templ", ".sql", ".yaml", ".js", ".css":
		default:
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range marks {
			if strings.Contains(string(b), m) {
				rel, _ := filepath.Rel(root, path)
				t.Errorf("%s carries mojibake (%q): re-save it as UTF-8 and replace each sequence with "+
					"the character it stood for", rel, m)
				break
			}
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk: %v", walkErr)
	}
}
