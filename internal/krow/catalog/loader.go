// Package catalog loads runtime descriptors from a directory of YAML documents.
//
// The catalog is data the operator owns. In cluster it is a mounted ConfigMap; in
// the compose stack it is a bind mount. There is no write path — adopting a digest
// proposal means a human edits the file — and there is no code path anywhere that
// branches on which runtime is loaded.
package catalog

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/yaml"

	"krow/internal/krow/model"
)

// APIVersion and Kind every descriptor must declare. Checked on load so a stray
// YAML file in the directory fails loudly instead of being half-parsed into a
// runtime with empty fields.
const (
	APIVersion = "krow.dev/v1alpha1"
	Kind       = "Runtime"
)

// Loader reads a directory and caches the result, reloading when a file's mtime or
// size changes.
//
// Polling rather than fsnotify: a directory checked once a minute does not justify a
// dependency, and a ConfigMap remount is an atomic symlink swap that inotify reports
// in ways that need special handling anyway.
type Loader struct {
	dir string

	mu      sync.RWMutex
	entries map[string]model.RuntimeDescriptor
	order   []string
	stamp   string

	loadedAt time.Time
}

// NewLoader returns a Loader for dir. It does not read anything; call Reload.
func NewLoader(dir string) *Loader {
	return &Loader{
		dir:     dir,
		entries: map[string]model.RuntimeDescriptor{},
	}
}

// Reload re-reads the directory if its fingerprint changed, and reports whether it
// did. A parse error leaves the previous catalog in place: a bad edit to one runtime
// file must not take out the runtimes that were fine.
func (l *Loader) Reload() (bool, error) {
	stamp, err := fingerprint(l.dir)
	if err != nil {
		return false, err
	}
	l.mu.RLock()
	unchanged := stamp == l.stamp && l.stamp != ""
	l.mu.RUnlock()
	if unchanged {
		return false, nil
	}

	entries, order, err := readDir(l.dir)
	if err != nil {
		return false, err
	}

	l.mu.Lock()
	l.entries, l.order, l.stamp, l.loadedAt = entries, order, stamp, time.Now()
	l.mu.Unlock()
	return true, nil
}

// Get returns the descriptor named name.
func (l *Loader) Get(name string) (model.RuntimeDescriptor, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	d, ok := l.entries[name]
	return d, ok
}

// List returns every descriptor in a stable order: the order the files sort in, which for
// the shipped catalog is alphabetical by runtime name.
//
// Deprecated entries are included rather than filtered or moved. Filtering them would strand
// every definition that references one the day a runtime is retired, and the picker labels
// them instead — see ui.runtimeOptions.
func (l *Loader) List() []model.RuntimeDescriptor {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]model.RuntimeDescriptor, 0, len(l.order))
	for _, n := range l.order {
		out = append(out, l.entries[n])
	}
	return out
}

// LoadedAt reports when the cache was last replaced; surfaced on the diagnostics
// page so "I edited the ConfigMap and nothing happened" is answerable.
func (l *Loader) LoadedAt() time.Time {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.loadedAt
}

// Parse decodes and validates one descriptor, exactly as reading a catalog file does.
//
// Exported for the UI's custom-runtime generator, and reusing this code path is the whole point:
// a generator that produced YAML the loader then refuses would be worse than no generator, because
// the refusal arrives at the next restart rather than on the screen where the mistake was made.
// The strictness matters too — an unknown field is a typo in operator-authored data, and silently
// ignoring it is how a runtime ends up missing a deps image nobody noticed they misspelled.
func Parse(body []byte) (model.RuntimeDescriptor, error) {
	var d model.RuntimeDescriptor
	if err := yaml.UnmarshalStrict(body, &d); err != nil {
		return model.RuntimeDescriptor{}, fmt.Errorf("parse: %w", err)
	}
	if err := Validate(d); err != nil {
		return model.RuntimeDescriptor{}, err
	}
	// After validation, never before: the checks read the shorthand form as written, and desugaring
	// first would mean an error message naming a contribution the operator did not type.
	d.Normalise()
	return d, nil
}

func readDir(dir string) (map[string]model.RuntimeDescriptor, []string, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.y*ml"))
	if err != nil {
		return nil, nil, fmt.Errorf("scan catalog dir %s: %w", dir, err)
	}
	slices.Sort(names)

	entries := make(map[string]model.RuntimeDescriptor, len(names))
	order := make([]string, 0, len(names))
	for _, path := range names {
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, fmt.Errorf("read catalog file %s: %w", path, err)
		}
		var d model.RuntimeDescriptor
		// Strict: an unknown field is a typo in operator-authored data, and silently
		// ignoring it is how a runtime ends up missing the deps image nobody noticed
		// they misspelled.
		if err := yaml.UnmarshalStrict(body, &d); err != nil {
			return nil, nil, fmt.Errorf("parse catalog file %s: %w", path, err)
		}
		if err := Validate(d); err != nil {
			return nil, nil, fmt.Errorf("invalid catalog file %s: %w", path, err)
		}
		d.Normalise()
		if _, dup := entries[d.Metadata.Name]; dup {
			return nil, nil, fmt.Errorf("catalog file %s: duplicate runtime name %q", path, d.Metadata.Name)
		}
		entries[d.Metadata.Name] = d
		order = append(order, d.Metadata.Name)
	}
	return entries, order, nil
}

// hexColor is the only colour syntax accepted from a catalog file. Anchored, so a
// value like "#fff; background-image: url(...)" cannot pass.
var hexColor = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// Validate rejects a descriptor the emitter could not render. It checks the
// invariants the emitter relies on, so the emitter itself needs no defensive code
// and no fallbacks that would amount to guessing.
func Validate(d model.RuntimeDescriptor) error {
	if d.APIVersion != APIVersion {
		return fmt.Errorf("apiVersion is %q, want %q", d.APIVersion, APIVersion)
	}
	if d.Kind != Kind {
		return fmt.Errorf("kind is %q, want %q", d.Kind, Kind)
	}
	if d.Metadata.Name == "" {
		return fmt.Errorf("metadata.name is empty")
	}
	if d.Spec.Image.Repository == "" || !strings.HasPrefix(d.Spec.Image.Digest, "sha256:") {
		return fmt.Errorf("spec.image must set repository and a sha256: digest (got %q@%q)",
			d.Spec.Image.Repository, d.Spec.Image.Digest)
	}
	if len(d.Spec.Command) == 0 {
		return fmt.Errorf("spec.command is empty")
	}
	if d.Spec.CodeMountPath == "" {
		return fmt.Errorf("spec.codeMountPath is empty")
	}
	// The badge colour is interpolated into a style attribute in the UI. Catalog
	// files are operator-supplied data, so an unvalidated value here is a CSS
	// injection delivered through a ConfigMap. Strict hex, or nothing.
	if d.Metadata.Color != "" && !hexColor.MatchString(d.Metadata.Color) {
		return fmt.Errorf("metadata.color %q is not a hex colour like #3776ab", d.Metadata.Color)
	}
	if len([]rune(d.Metadata.Icon)) > 3 {
		return fmt.Errorf("metadata.icon %q is longer than three characters", d.Metadata.Icon)
	}
	// Parameter style. The closed set is in the model; what this rejects is the member of it
	// the emitter does not implement.
	//
	// ParameterStyleFile is declared in model.ParameterMapping ("e.g. Ansible extra-vars") and
	// implemented nowhere: the emitter handles env and args, and a descriptor asking for `file`
	// would have its parameters silently vanish — a survey the user fills in that reaches the
	// playbook as nothing. Refusing the catalog file is the honest failure, and it names the two
	// styles that work.
	switch d.Spec.Parameters.Style {
	case model.ParameterStyleEnv, model.ParameterStyleArgs, "":
	case model.ParameterStyleFile:
		return fmt.Errorf(
			"spec.parameters.style is %q, which the emitter does not implement yet: parameters "+
				"would silently never reach the process. Use %q (an immutable ConfigMap consumed "+
				"with envFrom) or %q (one argv element per parameter, via argTemplate)",
			model.ParameterStyleFile, model.ParameterStyleEnv, model.ParameterStyleArgs)
	default:
		return fmt.Errorf("spec.parameters.style %q is not a known style", d.Spec.Parameters.Style)
	}
	if d.Spec.Parameters.Style == model.ParameterStyleArgs && d.Spec.Parameters.ArgTemplate == "" {
		return fmt.Errorf("spec.parameters.style is %q but no argTemplate is set, so parameters "+
			"would be dropped", model.ParameterStyleArgs)
	}

	// inventoryArgs must reference the mounted file, or the flag is decoration: an inventory the
	// user pasted would be mounted, and ansible-playbook would run against its implicit localhost
	// with every host silently skipped — a play that "succeeds" against nothing.
	if len(d.Spec.InventoryArgs) > 0 &&
		!strings.Contains(strings.Join(d.Spec.InventoryArgs, " "), "{{ .InventoryPath }}") {
		return fmt.Errorf("spec.inventoryArgs never references {{ .InventoryPath }}, so the mounted "+
			"inventory would not reach %s", d.Spec.Command[0])
	}
	// An inventory example on a runtime that takes no inventory is a control the form would offer
	// beside a field it does not render. Refused rather than ignored, like every other declaration
	// here that would do nothing.
	if d.Spec.InventoryExample != "" && len(d.Spec.InventoryArgs) == 0 {
		if _, ok := d.Spec.InventoryContribution(); !ok {
			return fmt.Errorf("spec.inventoryExample is set but this runtime takes no inventory, so " +
				"the example would be offered next to a field that is never shown")
		}
	}
	if err := validateContributions(d); err != nil {
		return err
	}
	// The per-host summary patterns, compiled at load so a bad regexp fails here with the file name
	// rather than producing an empty table for ever — the archiver builds one parser per capture and
	// has nowhere useful to report a compile error to.
	if h := d.Spec.Logs.HostResults; h != nil {
		if _, err := model.NewRecapParser(*h); err != nil {
			return fmt.Errorf("spec.logs.%w", err)
		}
	}
	if t := d.Spec.Logs.Tasks; t != nil {
		if _, err := model.NewTaskParser(*t); err != nil {
			return fmt.Errorf("spec.logs.%w", err)
		}
	}

	// A runtime that declares a package manager must declare everything the init
	// container needs, or "dependencies are supported" is a half-truth the emitter
	// would discover at apply time.
	if d.Spec.Dependencies.Manager != model.DependencyManagerNone {
		dep := d.Spec.Dependencies
		if !strings.HasPrefix(dep.Image.Digest, "sha256:") {
			return fmt.Errorf("spec.dependencies.image needs a sha256: digest when a manager is declared")
		}
		if len(dep.InstallCommand) == 0 {
			return fmt.Errorf("spec.dependencies.installCommand is empty")
		}
		if !strings.HasPrefix(dep.TargetDir, "/") {
			return fmt.Errorf("spec.dependencies.targetDir must be absolute, got %q", dep.TargetDir)
		}

		// spec.env and injectEnv are concatenated onto the main container, and Kubernetes
		// merges an env list by name: two entries under one key are not last-wins, they are
		// a rejected apply. The failure surfaces far from its cause — the apiserver names
		// the container, not the catalog file — which is why this is checked here and why
		// the emitter carries no dedupe: choosing between two declared values would be the
		// guessing this function exists to make unnecessary.
		//
		// Both shipped collisions were a variable repeated at the same value, which is the
		// trap: it reads as harmless duplication and is fatal anyway.
		declared := make(map[string]struct{}, len(d.Spec.Env))
		for _, e := range d.Spec.Env {
			declared[e.Name] = struct{}{}
		}
		for _, e := range dep.InjectEnv {
			if _, dup := declared[e.Name]; dup {
				return fmt.Errorf(
					"spec.dependencies.injectEnv and spec.env both declare %s, which emits two "+
						"entries for one key on the main container and the apiserver refuses the "+
						"whole object. Drop it from injectEnv if spec.env already points at "+
						"targetDir, or from spec.env if the variable is only correct once packages "+
						"are installed", e.Name)
			}
		}
	}
	return nil
}

// fingerprint is a cheap change detector: name, size and mtime of every catalog
// file. Cheaper than hashing contents and sufficient, because the failure mode of a
// missed reload is a stale picker, not a wrong manifest — emitted manifests always
// carry the digest that was resolved at save time.
func fingerprint(dir string) (string, error) {
	// Checked before the walk so the failure names the problem. WalkDir's error for a
	// missing root is a bare "The system cannot find the path specified", which sent
	// anyone starting krow outside a container looking for a bug rather than for a flag.
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "", fmt.Errorf(
			"catalog directory %s does not exist. It is a mounted ConfigMap in cluster and a "+
				"bind mount in compose; outside both, point --catalog-dir (or KROW_CATALOG_DIR) "+
				"at the catalog/ directory of the checkout", dir)
	}
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".yaml" && ext != ".yml" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s:%d:%d\n", path, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("fingerprint catalog dir %s: %w", dir, err)
	}
	return b.String(), nil
}
