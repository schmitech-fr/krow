package ui

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"krow/internal/krow/catalog"
	"krow/internal/krow/model"
)

// The custom-runtime generator: a form that writes a catalog file for you to commit.
//
// It generates text and writes nothing. That is not a limitation to be fixed later — the catalog
// is data the operator owns, no code path in krow writes to it, and `TestNoCodeWritesACatalogFile`
// keeps it that way. A UI that wrote into catalog/ would make "which runtimes exist" answerable
// only by asking the running process, instead of by reading a git repository.
//
// So the honest thing a UI *can* do is remove the tedium and the guesswork: ask the handful of
// questions that matter, fill in the fifteen fields that are the same for every runtime, and —
// this is the part that earns the feature — **run the result through the real loader** and show
// what it says. A generator whose output the loader refuses is worse than no generator, because
// the refusal would arrive at the next restart rather than on the screen where the mistake was
// made.

// CustomRuntimeForm is what the generator asks for.
//
// Nine fields. Everything else in a descriptor is either derivable, or the same for every runtime,
// or an optional refinement the operator can add by hand afterwards — and asking for it would turn
// a two-minute task into a form nobody finishes.
type CustomRuntimeForm struct {
	Name        string
	DisplayName string
	Language    string
	Version     string
	Icon        string
	Color       string

	Repository string
	Tag        string
	Digest     string

	// Command is the entrypoint, space-separated as a person would type it. Split on whitespace
	// into argv, never passed to a shell.
	Command string
	// Extension is the snippet file extension, with or without the leading dot.
	Extension string

	// Manager is the dependency manager, or empty for "installs nothing".
	Manager string
	// InstallCommand and CacheDir are only meaningful with a manager.
	InstallCommand string
	CacheDir       string
}

// CustomRuntimeView is the generator screen.
type CustomRuntimeView struct {
	Form CustomRuntimeForm
	CSRF string
	// YAML is the generated file. Empty until the form has a name and an image.
	YAML string
	// Filename is what to save it as, so the instruction is copy-pasteable.
	Filename string
	// Accepted reports that the generated YAML passed the real catalog loader. Shown as the
	// result of a check rather than as a promise, because the loader is the authority.
	Accepted bool
	// LoaderError is what the loader said, verbatim. Verbatim on purpose: the loader's messages
	// name the field and the expected shape, and paraphrasing them would lose that.
	LoaderError string
	// Managers is the closed set offered by the picker. Closed because it is a SQL CHECK and a
	// Go enum — a free-text value here would produce YAML the store later refuses.
	Managers []string
}

// managerHints explains each dependency manager, for the (i) next to the picker.
// The set is the model's closed enum, not a list of every package manager that exists. Widening it
// means a table rebuild — it is mirrored as a SQL CHECK — so a runtime needing something else
// declares no manager and ships the dependencies in its image.
var managerHints = map[model.DependencyManager]string{
	model.DependencyManagerNone: "The image already contains everything. Nothing is installed " +
		"before your code runs, and there is no init container at all.",
	model.DependencyManagerPip: "Python packages, installed into a directory added to PYTHONPATH.",
	model.DependencyManagerNpm: "Node packages.",
	model.DependencyManagerGo:  "Go modules.",
	model.DependencyManagerGem: "Ruby gems.",
	model.DependencyManagerGalaxy: "Ansible collections and roles. This one has no cache " +
		"directory: installing is the download, so a cache volume would buy nothing and krow " +
		"refuses to claim one for it.",
}

// dependencyManagers is the enum in offer order, weakest commitment first.
func dependencyManagers() []model.DependencyManager {
	return []model.DependencyManager{
		model.DependencyManagerNone,
		model.DependencyManagerPip,
		model.DependencyManagerNpm,
		model.DependencyManagerGo,
		model.DependencyManagerGem,
		model.DependencyManagerGalaxy,
	}
}

// customRuntime renders the generator, and regenerates on every GET.
//
// A GET and not a POST, deliberately, even though it produces output: nothing changes. That makes
// the result bookmarkable and shareable — an operator can send the URL to whoever owns the catalog
// repository and they see the same file. Every mutation in this product is a POST; this is not a
// mutation.
func (s *Server) customRuntime(w http.ResponseWriter, r *http.Request) {
	form := customRuntimeFormFrom(r.URL.Query().Get)

	v := CustomRuntimeView{
		Form: form, CSRF: s.CSRFToken(r), Managers: managerNames(),
	}
	if form.Name != "" && form.Repository != "" && form.Digest != "" && form.Command != "" {
		v.YAML = form.YAML()
		v.Filename = form.Name + ".yaml"
		// The check that makes this worth shipping: the same parser and the same validator the
		// catalog directory goes through, so what the screen says is what the next restart will
		// do.
		if _, err := catalog.Parse([]byte(v.YAML)); err != nil {
			v.LoaderError = err.Error()
		} else {
			v.Accepted = true
		}
	}
	s.render(w, r, NextCustomRuntimePage(s.nav(r, "Custom runtime", "runtimes"), v))
}

func managerNames() []string {
	out := make([]string, 0, len(dependencyManagers()))
	for _, m := range dependencyManagers() {
		out = append(out, string(m))
	}
	return out
}

// ManagerHint is the (i) text for one manager value, for the template.
func ManagerHint(name string) string {
	if h, ok := managerHints[model.DependencyManager(name)]; ok {
		return h
	}
	return ""
}

// ManagerLabel names the empty value, which a picker cannot show as a blank option.
func ManagerLabel(name string) string {
	if name == "" {
		return "none — everything is already in the image"
	}
	return name
}

// YAML renders the descriptor.
//
// Hand-written rather than marshalled from the struct, and that is the one decision here worth
// defending. A `yaml.Marshal` of model.RuntimeDescriptor would emit every zero-valued field, in
// struct order, with no comments — a wall of `tag: ""` and `deprecated: false` that an operator
// then has to prune before committing. The point of this file is that someone reads it in six
// months, so it carries the same comments the hand-written catalog entries carry, and it omits
// what it does not set.
//
// The cost is that this function has to stay in step with the schema. That is what
// TestTheGeneratedYAMLIsAcceptedByTheLoader is for: it parses the output with the real loader, so
// a field renamed in the model breaks this test rather than someone's cluster.
func (f CustomRuntimeForm) YAML() string {
	var b strings.Builder

	fmt.Fprintf(&b, `# Runtime catalog entry, generated by krow's custom-runtime helper.
#
# Data, not code: adding a runtime is this file plus a restart, never a change to the
# emitter. krow neither builds nor hosts images — this points at an upstream image by
# digest and owns only the metadata.
#
# Commit it to the repository that provides your catalog directory, or add it to the
# chart's catalog.runtimes values. Note that setting catalog.runtimes REPLACES the
# images baked into the krow image rather than merging with them, so copy across the
# entries you still want.
apiVersion: %s
kind: %s
metadata:
  name: %s
`, catalog.APIVersion, catalog.Kind, yamlScalar(f.Name))

	writeIf(&b, "  displayName: %s\n", yamlScalar(f.DisplayName))
	writeIf(&b, "  language: %s\n", yamlScalar(f.Language))
	if f.Version != "" {
		// Quoted: an unquoted 3.12 is a YAML float and 1.26 would lose nothing while "3.10"
		// would become 3.1 — a version that silently changes is the worst kind of typo.
		fmt.Fprintf(&b, "  version: %q\n", f.Version)
	}
	if f.Icon != "" {
		fmt.Fprintf(&b, "  icon: %q\n", f.Icon)
	}
	if f.Color != "" {
		fmt.Fprintf(&b, "  color: %q\n", f.Color)
	}

	fmt.Fprintf(&b, `
spec:
  image:
    repository: %s
`, yamlScalar(f.Repository))
	if f.Tag != "" {
		fmt.Fprintf(&b, `    # Informational: it records which tag the digest was observed on, so a
    # refresh job knows what to re-check. The emitter always writes repository@digest.
    tag: %q
`, f.Tag)
	}
	fmt.Fprintf(&b, "    digest: %s\n", yamlScalar(f.Digest))

	fmt.Fprintf(&b, `
  # Where your code is mounted, and where the process starts. The mount is read-only:
  # anything the runtime needs to write to must be listed under security.writableDirs
  # and gets an emptyDir.
  workingDir: /workspace
  codeMountPath: /krow/code
`)
	if ext := normaliseExtension(f.Extension); ext != "" {
		fmt.Fprintf(&b, "  fileExtension: %s\n", yamlScalar(ext))
	}

	fmt.Fprintf(&b, `
  # Exec-form argv, never a shell string, so a parameter value can never become a
  # shell token. {{ .CodePath }} is substituted with the mounted file.
  command: [%s]
  argsTemplate: ["{{ .CodePath }}"]

  parameters:
    style: env
    envPrefix: KROW_PARAM_
`, quoteList(splitCommand(f.Command)))

	if f.Manager != "" && f.Manager != string(model.DependencyManagerNone) {
		fmt.Fprintf(&b, `
  dependencies:
    manager: %s
    # The image that performs the install. Often the same as above — but a distroless
    # runtime ships no package manager and would name its -dev variant here, which is
    # exactly why this is a separate field rather than an assumption.
    image:
      repository: %s
      digest: %s
`, yamlScalar(f.Manager), yamlScalar(f.Repository), yamlScalar(f.Digest))
		if cmd := splitCommand(f.InstallCommand); len(cmd) > 0 {
			fmt.Fprintf(&b, "    installCommand: [%s]\n", quoteList(cmd))
		}
		b.WriteString("    targetDir: /deps\n")
		if f.CacheDir != "" {
			fmt.Fprintf(&b, `    # Attach a PersistentVolumeClaim here and repeat runs skip the download.
    cacheDir: %s
`, yamlScalar(f.CacheDir))
		}
	}

	fmt.Fprintf(&b, `
  logs:
    format: plain

  security:
    runAsUser: 65532
    runAsGroup: 65532
    fsGroup: 65532
    # readOnlyRootFilesystem is fixed on by the emitter, so list anything the runtime
    # writes to. Most package managers need a real TMPDIR.
    writableDirs:
      - /tmp
`)
	return b.String()
}

// yamlScalar writes an operator-supplied value as a YAML scalar that can only ever be that one value
// (audit SEC-23). A plain value stays plain, because this file is meant to be read and committed and
// `repository: ghcr.io/acme/python` reads better than its quoted twin; anything else — a space, a
// newline, a `#`, a leading indicator — is double-quoted with Go's escapes, which YAML's double-quoted
// style shares. Before this, a newline in a field injected sibling keys the loader then accepted.
func yamlScalar(v string) string {
	if plainYAML.MatchString(v) {
		return v
	}
	return fmt.Sprintf("%q", v)
}

// plainYAML is deliberately narrow: what image references, digests, names and paths are made of, and
// nothing YAML could read as structure. A colon is safe here because a space can never follow it.
var plainYAML = regexp.MustCompile(`^[A-Za-z0-9_./][A-Za-z0-9_./@:+-]*$`)

func writeIf(b *strings.Builder, format, value string) {
	if value != "" {
		fmt.Fprintf(b, format, value)
	}
}

// splitCommand turns "pip install --target {{ .DepsDir }}" into argv, keeping template
// placeholders whole.
//
// Plain strings.Fields was the first version and it produced a file the loader *accepted* while
// being wrong, which is the worst outcome available: `{{ .DepsDir }}` became three argv elements
// — "{{", ".DepsDir", "}}" — so the install command would have run with two literal braces as
// arguments and no target directory. A rejection would have been visible; this was plausible.
//
// So the scanner knows about exactly one construct: a {{ … }} placeholder is one token whatever
// whitespace it contains. It still does no quote handling and no shell parsing — that would be
// implementing a shell, which this codebase refuses to do anywhere — and an argument needing a
// genuine embedded space is one to finish by hand in the generated file. The form says so.
func splitCommand(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0

	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		switch {
		case strings.HasPrefix(s[i:], "{{"):
			depth++
			cur.WriteString("{{")
			i++ // consume the second brace
		case strings.HasPrefix(s[i:], "}}"):
			if depth > 0 {
				depth--
			}
			cur.WriteString("}}")
			i++
		case depth == 0 && isSpace(s[i]):
			flush()
		default:
			cur.WriteByte(s[i])
		}
	}
	flush()
	return out
}

// isSpace is the token separator: ASCII whitespace only.
//
// A byte check and not unicode.IsSpace, because an argv separator has to be exactly the character
// a person typed. A non-breaking space pasted from a wiki must NOT split an argument — it would
// silently produce two tokens where the author sees one word.
// isSpace is the token separator: ASCII whitespace only.
//
// A byte check rather than unicode.IsSpace, because an argv separator has to be exactly the
// character a person typed. A non-breaking space pasted from a wiki must NOT split an argument:
// it would silently produce two tokens where the author sees one word.
func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func quoteList(items []string) string {
	quoted := make([]string, 0, len(items))
	for _, it := range items {
		quoted = append(quoted, fmt.Sprintf("%q", it))
	}
	return strings.Join(quoted, ", ")
}

// normaliseExtension accepts "py", ".py" and "*.py" and returns ".py".
//
// Three spellings because all three are what people type, and refusing two of them would be a
// validation error about punctuation rather than about anything real.
func normaliseExtension(ext string) string {
	ext = strings.TrimPrefix(strings.TrimSpace(ext), "*")
	if ext == "" {
		return ""
	}
	if !strings.HasPrefix(ext, ".") {
		return "." + ext
	}
	return ext
}

// customRuntimeFormFrom reads the generator's fields from a getter.
func customRuntimeFormFrom(get func(string) string) CustomRuntimeForm {
	field := func(name string) string { return strings.TrimSpace(get(name)) }
	return CustomRuntimeForm{
		Name:           field("name"),
		DisplayName:    field("displayName"),
		Language:       field("language"),
		Version:        field("version"),
		Icon:           field("icon"),
		Color:          field("color"),
		Repository:     field("repository"),
		Tag:            field("tag"),
		Digest:         field("digest"),
		Command:        field("command"),
		Extension:      field("extension"),
		Manager:        field("manager"),
		InstallCommand: field("installCommand"),
		CacheDir:       field("cacheDir"),
	}
}
