package model

import (
	"io"
	"text/template"
)

// RuntimeDescriptor is the declarative runtime catalog entry — the AWX "Execution
// Environment", expressed as data.
//
// The catalog is loaded from YAML documents in a directory (a mounted ConfigMap in
// cluster, --catalog-dir locally). Adding Ruby 3.4 must be a new file and a restart,
// never a code change; if you ever find yourself writing `switch runtime.Name` in
// the emitter, a field is missing here.
//
// krow does not build or host images. Every descriptor points at an upstream image
// by digest and the project owns only these metadata.
type RuntimeDescriptor struct {
	// APIVersion and Kind are present so a descriptor can be applied as a CR
	// unchanged the day the catalog moves into the cluster as a CRD.
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`

	Metadata RuntimeMetadata `json:"metadata"`
	Spec     RuntimeSpec     `json:"spec"`
}

// RuntimeMetadata is the catalog-facing identity of a runtime.
type RuntimeMetadata struct {
	// Name is the value a DefinitionSpec references, e.g. "python-3.12".
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	// Language and Version drive the UI's "language + version" pickers and the
	// suggestive detection in docs/step0/02-model.md.
	Language string `json:"language"`
	Version  string `json:"version"`
	// Deprecated hides the entry from the picker without breaking definitions that
	// already reference it.
	Deprecated bool `json:"deprecated,omitempty"`

	// Icon is the short monogram shown on the runtime badge in the UI, e.g. "Py".
	// One to three characters.
	//
	// It lives here, in catalog data, for the same reason everything else does:
	// adding Ruby must be a YAML file and nothing more. A lookup table in Go keyed
	// by language name would make the UI a second place that has to learn about
	// every runtime, and the first one to be forgotten.
	//
	// Deliberately a monogram rather than the language's official logo. Those are
	// trademarks whose artwork krow has no licence to redistribute, and a
	// hand-approximated version would be both wrong and worse-looking. The colour
	// carries the recognition; the letters carry the meaning.
	Icon string `json:"icon,omitempty"`
	// Color is the badge background, as #rgb or #rrggbb.
	//
	// Validated strictly by the catalog loader, because it reaches the browser in a
	// style attribute: catalog files are operator-supplied data, and an unvalidated
	// colour is a CSS injection through a ConfigMap.
	Color string `json:"color,omitempty"`
}

// RuntimeSpec is everything the manifest emitter needs to turn a definition into
// containers.
type RuntimeSpec struct {
	Image ImageRef `json:"image"`

	// WorkingDir is the container working directory, e.g. "/workspace".
	WorkingDir string `json:"workingDir"`
	// CodeMountPath is where snippet ConfigMaps and git clones are mounted.
	CodeMountPath string `json:"codeMountPath"`
	// FileExtension is appended to the snippet filename when the user omits one,
	// and is used by the language-detection hint.
	FileExtension string `json:"fileExtension"`

	// Command is the argv prefix, e.g. ["python"]. ArgsTemplate is appended and is
	// the only templated part; see TemplateVars for the available variables.
	Command      []string `json:"command"`
	ArgsTemplate []string `json:"argsTemplate"`

	// InventoryArgs is the shorthand for "this runtime takes a host list, passed like this":
	// Ansible's descriptor carries ["-i", "{{ .InventoryPath }}"].
	//
	// It is sugar. Normalise desugars it into a Contribution with When = ContributionInventory, and
	// the emitter reads only Contributions — so there is one mechanism rather than two, and this
	// stays because it is the readable way to write the common case. A descriptor may write the
	// contribution out longhand instead; it may not write both.
	InventoryArgs []string `json:"inventoryArgs,omitempty"`

	// Example is a starting point for somebody who has never written one of these: a short, runnable
	// snippet in this runtime's language, offered by the authoring form as "insert an example".
	//
	// In the descriptor rather than in the form, for the reason everything runtime-shaped is: adding
	// a runtime must stay a YAML file. A table in Go keyed by language would be a second place that
	// has to learn about every runtime, and the first one to be forgotten.
	//
	// It is offered, never inserted. The form fills an *empty* field on an explicit click — a
	// pre-filled textarea is a definition somebody saves without reading, and a snippet nobody chose
	// running in a cluster is the failure this product is most careful about.
	//
	// Empty is fine and is what most descriptors will have. The button then does not appear.
	Example string `json:"example,omitempty"`

	// InventoryExample is the same thing for the host list, on runtimes that take one. Separate from
	// Example because they are different languages: one is a playbook, the other is INI.
	InventoryExample string `json:"inventoryExample,omitempty"`

	// Contributions are the conditional parts of the command line: what to add when an inventory is
	// declared, when a credential is bound, when an option is set. See contribution.go for why this
	// is one generic mechanism rather than four Ansible-shaped fields.
	Contributions []Contribution `json:"contributions,omitempty"`

	// Env is injected into every container using this runtime, e.g.
	// PYTHONDONTWRITEBYTECODE=1 (the code mount is read-only).
	Env []EnvVar `json:"env,omitempty"`

	Parameters   ParameterMapping  `json:"parameters"`
	Dependencies DependencySupport `json:"dependencies,omitzero"`
	Logs         LogParsingHint    `json:"logs,omitzero"`
	Security     SecurityDefaults  `json:"security,omitzero"`
	Detection    []DetectionSignal `json:"detection,omitempty"`
}

// ImageRef pins an image by digest. Tag is informational: it records which tag the
// digest was observed on, so the refresh mechanism knows what to re-check. The
// emitter always writes Repository@Digest, never Repository:Tag.
type ImageRef struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag,omitempty"`
	Digest     string `json:"digest"`
}

// ParameterStyle is how declared parameters reach the process.
type ParameterStyle string

const (
	// ParameterStyleEnv projects parameters as environment variables, via an
	// immutable ConfigMap consumed with envFrom.
	ParameterStyleEnv ParameterStyle = "env"
	// ParameterStyleArgs appends them to argv using ArgTemplate.
	ParameterStyleArgs ParameterStyle = "args"
	// ParameterStyleFile writes them as a single file (e.g. Ansible extra-vars).
	ParameterStyleFile ParameterStyle = "file"
)

// ParameterMapping tells the emitter how to hand parameter values to this runtime.
type ParameterMapping struct {
	Style ParameterStyle `json:"style"`
	// EnvPrefix is prepended to the upper-snake-cased parameter name, e.g.
	// "KROW_PARAM_" turns report_date into KROW_PARAM_REPORT_DATE.
	EnvPrefix string `json:"envPrefix,omitempty"`
	// ArgTemplate renders one argv element per parameter, e.g. "--{{ .Name }}={{ .Value }}".
	// Rendered into a single argv element, never into a shell string.
	ArgTemplate string `json:"argTemplate,omitempty"`
	// FilePath and FileFormat are used by ParameterStyleFile.
	FilePath   string `json:"filePath,omitempty"`
	FileFormat string `json:"fileFormat,omitempty"` // "json" | "yaml" | "dotenv"
	// RefuseAtLaunch lists what a value typed at launch may not contain, for a program that evaluates
	// the values it is handed. Ansible templates its extra vars, so `{{ lookup('pipe', …) }}` typed
	// by someone who may only launch would run inside the job, beside the template's SSH key and
	// vault password, and print them to a log they can read. AWX refuses Jinja in survey answers for
	// the same reason (`allow_jinja_in_extra_vars: template`). Defaults saved on the template are the
	// author's, who can change the playbook anyway, and are not checked. See apply.refuseAtLaunch.
	RefuseAtLaunch []string `json:"refuseAtLaunch,omitempty"`
}

// DependencySupport declares whether and how this runtime can install user-declared
// dependencies. A runtime without a Manager makes DependencySpec invalid on any
// definition selecting it — the one place where the two axes are not orthogonal.
type DependencySupport struct {
	Manager DependencyManager `json:"manager,omitempty"`
	// Image is the init container image. It is usually *not* Spec.Image: distroless
	// runtimes ship no package manager, so the install step needs the -dev variant.
	Image ImageRef `json:"image,omitzero"`
	// InstallCommand is the argv prefix; user requirements are appended as
	// individual argv elements.
	InstallCommand []string `json:"installCommand,omitempty"`
	// TargetDir is the emptyDir shared between the init container and the main
	// container, e.g. "/deps".
	TargetDir string `json:"targetDir,omitempty"`
	// CacheDir is where the package manager's cache PVC gets mounted.
	CacheDir string `json:"cacheDir,omitempty"`
	// InjectEnv is added to the main container so it finds the installed packages,
	// e.g. PYTHONPATH=/deps or NODE_PATH=/deps/node_modules.
	InjectEnv []EnvVar `json:"injectEnv,omitempty"`

	// ResolvedPattern extracts "what was actually installed" from the init container's own output,
	// with named capture groups `name` and `version`.
	//
	// It is what makes "which code ran on 12 March" answerable, which is the entire point of an
	// execution archive. Pinning the declaration is half the answer: the other half is the
	// *transitive* set, which a pinned collection still pulls in at whatever version its own
	// requirements allow — and which is nowhere in the definition.
	//
	// Read from the log rather than from a lockfile, because there is no lockfile: krow does not
	// read or write a manifest inside the user's repository. The installer prints what it did, the
	// output is captured anyway, and reading it costs one line scan on bytes already in flight.
	//
	// Empty for a runtime whose installer prints nothing usable. The archive then records the
	// declaration and says nothing about the resolution, which is honest — the alternative is a
	// half-parsed list presented as complete.
	ResolvedPattern string `json:"resolvedPattern,omitempty"`
}

// LogParsingHint is metadata for the log viewer. It is a hint: a wrong regex makes
// the UI less pretty, never the archive wrong. The raw blob is always kept verbatim.
type LogParsingHint struct {
	// Format is "plain" or "json".
	Format string `json:"format,omitempty"`
	// TimestampLayout is a Go time layout for the leading timestamp, if any.
	TimestampLayout string `json:"timestampLayout,omitempty"`
	// LevelPattern extracts a severity into capture group 1.
	LevelPattern string `json:"levelPattern,omitempty"`
	// JSONLevelKey and JSONMessageKey are used when Format is "json".
	JSONLevelKey   string `json:"jsonLevelKey,omitempty"`
	JSONMessageKey string `json:"jsonMessageKey,omitempty"`

	// HostResults declares how to recover a per-host summary from the output, when the runtime
	// prints one. Nil for every runtime that does not — which is all of them but Ansible.
	HostResults *HostResultHint `json:"hostResults,omitempty"`

	// Tasks declares how to cut the main container's output into tasks, when the runtime prints a
	// header per task and a line per host. The pipeline view then draws one tile per task. Nil for
	// every runtime that does not — which is all of them but Ansible.
	Tasks *TaskHint `json:"tasks,omitempty"`
}

// HostResultHint is how a runtime says "my output ends in a table, and here is how to read it".
//
// It exists because a run that touched two hundred hosts has two hundred outcomes and krow stored
// one. What people read after such a run is the ok / changed / unreachable / failed table, not forty
// thousand lines of log — and that table is *in* the log, so recovering it costs no state on the
// path of a running job. It is the past, which is the archive's business.
//
// A descriptor field and not a parser in Go, for the reason every other runtime-shaped thing here is
// data: the archiver must not know that Ansible exists. A second runtime that summarises per host
// (a Terraform plan, a fleet SSH tool) is then a YAML file.
//
// **The recap informs; it never decides.** An occurrence's outcome comes from the pod's exit code,
// as it always has. A play can fail on one host out of two hundred and exit non-zero, and it can
// also print a clean recap and then fail in a handler — so a table derived from text must not be
// allowed to overrule the kernel.
type HostResultHint struct {
	// StartPattern marks the beginning of the block, e.g. "^PLAY RECAP". Lines before the first
	// match are ignored, which is what stops a task printing something table-shaped from being read
	// as a summary.
	StartPattern string `json:"startPattern"`
	// LinePattern extracts one host's counters, with named capture groups. `host` is required; the
	// counters are `ok`, `changed`, `unreachable`, `failed`, `skipped`, `rescued` and `ignored`, all
	// optional — a runtime that reports three of them declares three groups.
	//
	// Named groups rather than positions, so a descriptor can order them however its runtime prints
	// them and so a pattern is readable next to the output it matches.
	LinePattern string `json:"linePattern"`
}

// SecurityDefaults are the per-runtime parts of the pod security context. The hard parts
// (runAsNonRoot, readOnlyRootFilesystem, drop ALL, seccomp RuntimeDefault) are constants in the
// emitter, so a catalog entry cannot weaken them at all: what is left here is which uid a runtime
// runs as and which directories it needs scratch space in.
type SecurityDefaults struct {
	RunAsUser  *int64 `json:"runAsUser,omitempty"`
	RunAsGroup *int64 `json:"runAsGroup,omitempty"`
	FSGroup    *int64 `json:"fsGroup,omitempty"`
	// WritableDirs get an emptyDir each, because readOnlyRootFilesystem is fixed on.
	// Most runtimes need at least /tmp.
	WritableDirs []string `json:"writableDirs,omitempty"`
}

// DetectionSignal is the evidence used to *suggest* this runtime. Suggestive only:
// the UI pre-fills the picker and shows Reason next to it. krow never selects a
// runtime silently.
type DetectionSignal struct {
	// Kind is "file" (a path exists), "shebang" (first line matches) or "extension".
	Kind    string `json:"kind"`
	Pattern string `json:"pattern"`
	// Reason is shown verbatim to the user, e.g. "go.mod found at repository root".
	Reason string `json:"reason"`
	// Weight breaks ties between competing signals; higher wins.
	Weight int32 `json:"weight"`
}

// TemplateVars is the complete set of variables available to ArgsTemplate,
// ArgTemplate and InstallCommand. It is a closed struct rather than a map so that a
// typo in a catalog file fails at load time with a field name, and so that catalog
// data can never reach for something the emitter did not intend to expose.
type TemplateVars struct {
	CodePath   string
	CodeDir    string
	WorkingDir string
	DepsDir    string
	CacheDir   string
	Name       string
	Value      string
	// JSON is the one parameter as a JSON object, `{"name": value}`, with the value typed by the
	// parameter's declared type: a bool is `true`, an int is `5`, everything else a string. For a
	// runtime whose tool reads typed input — ansible-playbook's `--extra-vars` takes JSON — so that
	// `prune: false` reaches the playbook as false and not as the non-empty, truthy string "false".
	// See ParameterJSON.
	JSON string
	// InventoryPath is where the emitted inventory ConfigMap is mounted, for the inventory
	// contribution.
	InventoryPath string
	// KnownHostsPath is the host key file beside it, in the same mount, or **empty when the
	// inventory has none**.
	//
	// The empty case is the one a descriptor has to handle rather than assume away, and Ansible's
	// does: an inventory that has never been scanned mounts no such file, and an ssh pointed at a
	// path that does not exist fails against every host with "Host key verification failed" —
	// which is precisely the failure this variable exists to prevent, arriving by a new route.
	// CheckTemplate executes against a set where this is populated, so a descriptor that reads it
	// parses; whether it *guards* on it is the descriptor's own business, and Ansible's does with
	// a `when` on the contribution key.
	KnownHostsPath string
	// CredentialDir is the directory a credential contribution's files are projected into, and
	// CredentialFile the path of the one key being wired. Both are *derived* by the emitter from
	// the contribution's name and the key — a descriptor names a key, never a path, which is what
	// keeps "the author picks a credential, not a mount point" true one layer down as well.
	CredentialDir  string
	CredentialFile string
}

// CheckTemplate reports whether a catalog template parses and executes against the closed variable
// set, without caring what it produces.
//
// It exists so a bad template fails at *load* time, naming the field, rather than at apply time
// where the failure arrives as a manifest containing a literal "{{ .DepsDir }}". The emitter renders
// with the same package and the same options, which is what makes this a valid pre-check rather than
// a second, laxer parser.
//
// text/template and never a shell: the output is one argv element or one environment value.
// TemplateVars is a struct rather than a map precisely so that a typo in a catalog file is an
// execution error naming the field.
func CheckTemplate(tmpl string) error {
	t, err := template.New("krow").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return err
	}
	// Every field non-empty, so a template referencing any of them succeeds here and the check is
	// about the template's shape rather than about which variables happen to be set for one runtime.
	return t.Execute(io.Discard, TemplateVars{
		CodePath: "/p", CodeDir: "/d", WorkingDir: "/w", DepsDir: "/deps", CacheDir: "/cache",
		Name: "n", Value: "v", JSON: `{"n":"v"}`, InventoryPath: "/i", KnownHostsPath: "/i/known_hosts",
		CredentialDir: "/c", CredentialFile: "/c/k",
	})
}

// Normalise rewrites the shorthand forms of a descriptor into the general ones, so that everything
// downstream reads one shape.
//
// Called by the catalog loader on every descriptor it parses, and by nothing else — a descriptor
// that reached the emitter unnormalised would silently drop its inventory flag, which is why the
// loader is the only door in. Idempotent: running it twice adds nothing, so a descriptor that was
// written longhand passes through untouched.
func (d *RuntimeDescriptor) Normalise() {
	if len(d.Spec.InventoryArgs) == 0 {
		return
	}
	if _, already := d.Spec.InventoryContribution(); already {
		// Both forms declared. The loader rejects this before calling us; refusing to guess here
		// as well means a caller that skipped validation gets the declared contribution rather
		// than two inventory flags on one command line.
		return
	}
	d.Spec.Contributions = append([]Contribution{{
		Name:  InventoryContributionName,
		When:  ContributionInventory,
		Label: "Inventory",
		Args:  d.Spec.InventoryArgs,
	}}, d.Spec.Contributions...)
}

// InventoryContributionName is the name the desugared inventory contribution takes.
//
// Fixed, and prepended rather than appended, so that the flag keeps the position it had when
// InventoryArgs was rendered directly: ansible-playbook reads its options before the playbook
// either way, and a stable position is what keeps the goldens a readable diff.
const InventoryContributionName = "inventory"
