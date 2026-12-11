package ui

import (
	"strings"
	"testing"

	"krow/internal/krow/catalog"
	"krow/internal/krow/model"
)

// The generator's contract: what it writes, the catalog loader accepts.
//
// This is the test that makes the feature worth having. A generator whose output the loader refuses
// is worse than no generator at all, because the refusal arrives at the next restart of a cluster
// rather than on the screen where the mistake was made. And because the YAML is hand-written rather
// than marshalled — for the comments, which are the point of a file someone reads in six months —
// nothing but a round-trip through the real parser can keep it in step with the schema.

func filledForm() CustomRuntimeForm {
	return CustomRuntimeForm{
		Name: "chainguard-python", DisplayName: "Python (Chainguard)",
		Language: "python", Version: "3.12", Icon: "Py", Color: "#3776ab",
		Repository: "cgr.dev/chainguard/python", Tag: "latest",
		Digest:  "sha256:57cd7c3a7a273101a6485ba99423ee568157882804b1124b4dd04266317710de",
		Command: "python", Extension: ".py",
		Manager: "pip", InstallCommand: "pip install --target {{ .DepsDir }}",
		CacheDir: "/cache/pip",
	}
}

// TestTheGeneratedYAMLIsAcceptedByTheLoader parses the output with catalog.Parse — the same
// function readDir uses, not a copy of it.
func TestTheGeneratedYAMLIsAcceptedByTheLoader(t *testing.T) {
	form := filledForm()
	got, err := catalog.Parse([]byte(form.YAML()))
	if err != nil {
		t.Fatalf("the loader refused the generated file: %v\n\n%s", err, form.YAML())
	}

	// The fields the form asked for have to survive into the descriptor. A generator that
	// produced a *valid* file describing a different runtime would pass the parse and be useless.
	if got.Metadata.Name != form.Name {
		t.Errorf("name = %q, want %q", got.Metadata.Name, form.Name)
	}
	if got.Metadata.Version != form.Version {
		t.Errorf("version = %q, want %q — an unquoted 3.12 would have become a float here",
			got.Metadata.Version, form.Version)
	}
	if got.Spec.Image.Repository != form.Repository || got.Spec.Image.Digest != form.Digest {
		t.Errorf("image = %s@%s, want %s@%s", got.Spec.Image.Repository, got.Spec.Image.Digest,
			form.Repository, form.Digest)
	}
	if len(got.Spec.Command) != 1 || got.Spec.Command[0] != "python" {
		t.Errorf("command = %v, want [python]", got.Spec.Command)
	}
	if got.Spec.Dependencies.Manager != model.DependencyManagerPip {
		t.Errorf("manager = %q, want pip", got.Spec.Dependencies.Manager)
	}
	if got.Spec.Dependencies.CacheDir != "/cache/pip" {
		t.Errorf("cacheDir = %q", got.Spec.Dependencies.CacheDir)
	}
	// The emitter relies on this one and has no fallback for it, which is why the loader checks
	// it and why the generator must not leave it out.
	if got.Spec.CodeMountPath == "" {
		t.Error("codeMountPath is empty; the emitter has no default for it")
	}
}

// TestAMinimalFormStillProducesALoadableFile: only four fields are marked required on the screen,
// so all four and nothing else has to be enough. If it is not, the form is lying about what it
// needs.
func TestAMinimalFormStillProducesALoadableFile(t *testing.T) {
	form := CustomRuntimeForm{
		Name:       "minimal",
		Repository: "example.com/minimal",
		Digest:     "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		Command:    "run",
	}
	if _, err := catalog.Parse([]byte(form.YAML())); err != nil {
		t.Fatalf("the four required fields are not enough: %v\n\n%s", err, form.YAML())
	}
}

// TestATagInsteadOfADigestIsRefused. The whole reproducibility claim rests on the digest, so the
// generator must not be a way around it — and the refusal has to arrive on this screen rather than
// at the next restart.
func TestATagInsteadOfADigestIsRefused(t *testing.T) {
	form := filledForm()
	form.Digest = "3.12-slim" // a tag, pasted into the wrong box
	_, err := catalog.Parse([]byte(form.YAML()))
	if err == nil {
		t.Fatal("a tag was accepted where a digest is required")
	}
	// The message must name the field, because "invalid" sends someone to read source.
	if !strings.Contains(err.Error(), "digest") {
		t.Errorf("the refusal does not mention the digest: %v", err)
	}
}

// TestAnInjectedColourIsRefused. The badge colour is interpolated into a style attribute, and a
// catalog file is operator-supplied data — so this is a CSS injection route, and the generator must
// not be able to produce one even if someone types it in.
func TestAnInjectedColourIsRefused(t *testing.T) {
	form := filledForm()
	form.Color = "#fff; background-image: url(https://evil.example/x)"
	if _, err := catalog.Parse([]byte(form.YAML())); err == nil {
		t.Fatal("a colour carrying extra CSS declarations was accepted")
	}
}

// TestTheEntrypointIsArgvAndNotAShellString.
//
// "no shell strings" is a rule the whole product holds: exec-form argv everywhere, so a parameter
// value can never become a shell token. The generator takes a space-separated entrypoint for
// convenience and must split it, not embed it.
func TestTheEntrypointIsArgvAndNotAShellString(t *testing.T) {
	form := filledForm()
	form.Command = "python -m mymodule"
	got, err := catalog.Parse([]byte(form.YAML()))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []string{"python", "-m", "mymodule"}
	if len(got.Spec.Command) != len(want) {
		t.Fatalf("command = %v, want %v — one string would be a shell invocation",
			got.Spec.Command, want)
	}
	for i := range want {
		if got.Spec.Command[i] != want[i] {
			t.Errorf("command[%d] = %q, want %q", i, got.Spec.Command[i], want[i])
		}
	}
}

// TestTheExtensionAcceptsEverySpellingPeopleType. Refusing two of the three would be a validation
// error about punctuation rather than about anything real.
func TestTheExtensionAcceptsEverySpellingPeopleType(t *testing.T) {
	for _, in := range []string{"py", ".py", "*.py"} {
		form := filledForm()
		form.Extension = in
		got, err := catalog.Parse([]byte(form.YAML()))
		if err != nil {
			t.Fatalf("extension %q: %v", in, err)
		}
		if got.Spec.FileExtension != ".py" {
			t.Errorf("extension %q became %q, want .py", in, got.Spec.FileExtension)
		}
	}
}

// TestTheGeneratedFileCarriesItsReasons. The generated file is committed to somebody's repository
// and read by somebody else, so it has to explain itself — that is why it is not a yaml.Marshal of
// the struct, and the property is worth pinning so a future refactor to Marshal fails here.
func TestTheGeneratedFileCarriesItsReasons(t *testing.T) {
	out := filledForm().YAML()
	for _, want := range []string{
		"Data, not code",                  // why the catalog is a file at all
		"always writes repository@digest", // why the tag is informational
		"never a shell string",            // the argv rule
		"REPLACES",                        // the chart's catalog.runtimes footgun
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the generated file no longer explains %q. If this became a yaml.Marshal, "+
				"the comments are gone and so is the reason anyone can maintain the result.", want)
		}
	}
	// And it must not carry the noise a Marshal would: empty optional fields.
	for _, unwanted := range []string{`tag: ""`, "deprecated: false", `displayName: ""`} {
		if strings.Contains(out, unwanted) {
			t.Errorf("the generated file contains %q, which an operator would have to prune", unwanted)
		}
	}
}

// TestATemplatePlaceholderSurvivesArgvSplitting is a regression test for a bug that produced a
// file the loader *accepted*.
//
// The first version split on whitespace with strings.Fields, so `pip install --target
// {{ .DepsDir }}` became six argv elements — "pip", "install", "--target", "{{", ".DepsDir", "}}".
// Valid YAML, valid descriptor, and an install command that would have run with two literal braces
// as arguments and no target directory at all. A rejection would have been visible on the screen;
// this was plausible, which is worse.
//
// The generated file is not checked by the loader for this — nothing about argv shape is
// checkable there — so this test is the only thing standing between the generator and that class
// of silently-wrong output.
func TestATemplatePlaceholderSurvivesArgvSplitting(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{in: "pip install --target {{ .DepsDir }}",
			want: []string{"pip", "install", "--target", "{{ .DepsDir }}"}},
		{in: "python {{ .CodePath }}", want: []string{"python", "{{ .CodePath }}"}},
		// No placeholder: ordinary splitting, and repeated spaces collapse.
		{in: "go  run   ./cmd", want: []string{"go", "run", "./cmd"}},
		// A placeholder with no spaces inside is still one token.
		{in: "sh {{.X}}", want: []string{"sh", "{{.X}}"}},
		// Two placeholders in one command.
		{in: "cp {{ .A }} {{ .B }}", want: []string{"cp", "{{ .A }}", "{{ .B }}"}},
		{in: "", want: nil},
	} {
		got := splitCommand(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("splitCommand(%q) = %#v, want %#v", tc.in, got, tc.want)
			continue
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Errorf("splitCommand(%q)[%d] = %q, want %q", tc.in, i, got[i], tc.want[i])
			}
		}
	}

	// And end to end, through the generated file: the install command must survive into the
	// descriptor as four elements with the placeholder intact.
	form := filledForm()
	got, err := catalog.Parse([]byte(form.YAML()))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	install := got.Spec.Dependencies.InstallCommand
	if len(install) != 4 || install[3] != "{{ .DepsDir }}" {
		t.Errorf("installCommand = %#v, want the placeholder as one element", install)
	}
}

// Audit SEC-23: a newline in any field is that field's value, never a sibling key. Before, the
// repository field below injected `pullPolicy` into spec.image and the loader accepted it.
func TestANewlineInAFieldCannotInjectAKey(t *testing.T) {
	inject := "\n    pullPolicy: Always"
	for name, set := range map[string]func(*CustomRuntimeForm){
		"repository":  func(f *CustomRuntimeForm) { f.Repository += inject },
		"displayName": func(f *CustomRuntimeForm) { f.DisplayName += "\n  deprecated: true" },
		"language":    func(f *CustomRuntimeForm) { f.Language += "\n  deprecated: true" },
		"digest":      func(f *CustomRuntimeForm) { f.Digest += inject },
		"cacheDir":    func(f *CustomRuntimeForm) { f.CacheDir += "\n    targetDir: /etc" },
	} {
		t.Run(name, func(t *testing.T) {
			form := filledForm()
			set(&form)
			out := form.YAML()
			if strings.Contains(out, "\n    pullPolicy:") || strings.Contains(out, "\n  deprecated:") ||
				strings.Contains(out, "\n    targetDir: /etc") {
				t.Fatalf("the newline became structure:\n%s", out)
			}
		})
	}
}

// A plain value stays plain: the file is meant to be read and committed.
func TestPlainValuesStayUnquoted(t *testing.T) {
	out := filledForm().YAML()
	form := filledForm()
	if !strings.Contains(out, "repository: "+form.Repository+"\n") {
		t.Errorf("repository was quoted or changed:\n%s", out)
	}
}
