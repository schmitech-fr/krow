// Package repovars reads what a repository defines for Ansible's hosts and groups — host_vars and
// group_vars — so the inventory screens can show it next to the machines it applies to.
//
// Two halves that never run in the same process. Collect runs inside the repository sync Job, in the
// pod, against the checkout its clone container made; it walks the tree, parses every vars file and
// writes the result into one ConfigMap (Publish). krow reads that ConfigMap (Read) and resolves it for
// a host (Snapshot.For). krow itself therefore never clones, never asks a forge anything and never
// reads the clone credential: the pod does all three, as it does for every job, and what krow gets
// back is a ConfigMap of public values.
//
// Vault stays vault. A value tagged `!vault`, or a whole file encrypted with ansible-vault, is
// recorded as such and its ciphertext is dropped in the pod: there is no key here to decrypt it, and
// the ciphertext tells a reader nothing but costs ConfigMap bytes.
//
// It passes the gate: switched off, no job reads any of this. It is authoring information only.
package repovars

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// Snapshot is everything a repository defines in host_vars and group_vars, by directory.
type Snapshot struct {
	Dirs []Dir `json:"dirs"`
	// Inventories are the inventory files krow asked for, by path (ReadInventories).
	Inventories map[string]InventoryFile `json:"inventories,omitempty"`
}

// Dir is one directory holding host_vars, group_vars or both: Ansible reads them beside the playbook
// and beside the inventory, so a repository may have several. Path is relative to the repository
// root, "" for the root itself.
type Dir struct {
	Path   string            `json:"path"`
	Hosts  map[string][]File `json:"hosts,omitempty"`
	Groups map[string][]File `json:"groups,omitempty"`
}

// File is one vars file, in the order Ansible loads it for its host or group: a later file wins.
type File struct {
	// Path is relative to the repository root.
	Path string `json:"path"`
	// Vault is a file encrypted whole with ansible-vault: its variables cannot be named without the key.
	Vault bool `json:"vault,omitempty"`
	// Error is why the file could not be read as variables. Kept, rather than failing the snapshot,
	// because one malformed file must not hide what every other file defines.
	Error string `json:"error,omitempty"`
	Vars  []Var  `json:"vars,omitempty"`
}

// Var is one top-level variable of a file, in the order the file declares it.
type Var struct {
	Name string `json:"name"`
	// Value is a scalar as written, or a mapping or a list as compact JSON. Empty when Vault.
	Value string `json:"value,omitempty"`
	// Vault is a value tagged !vault, or a structure holding one.
	Vault bool `json:"vault,omitempty"`
}

// The extensions Ansible's host_group_vars plugin loads, the bare name included.
var varsExtensions = []string{"", ".yml", ".yaml", ".json"}

// maxFileBytes skips a vars file larger than any hand-written one; the ConfigMap holds a megabyte for
// the whole repository, so a single file this size could never be shown anyway.
const maxFileBytes = 256 * 1024

// Collect walks the checkout at root and reads every host_vars and group_vars directory in it.
//
// Every directory of either name is taken, wherever it is: which of them apply to a given run depends
// on where that run's playbook and inventory are, and that is the template's business, decided at read
// time (Snapshot.For with the playbook's directory). Hidden directories — .git first — are skipped,
// and so is roles/: a role's vars are its own files, not host_vars or group_vars.
func Collect(root string) (Snapshot, error) {
	byDir := map[string]*Dir{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if p != root && (strings.HasPrefix(name, ".") || name == "roles") {
			return filepath.SkipDir
		}
		if name != "host_vars" && name != "group_vars" {
			return nil
		}
		rel, err := filepath.Rel(root, filepath.Dir(p))
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			rel = ""
		}
		dir := byDir[rel]
		if dir == nil {
			dir = &Dir{Path: rel}
			byDir[rel] = dir
		}
		entities, err := readVarsDir(root, p)
		if err != nil {
			return err
		}
		if len(entities) > 0 {
			if name == "host_vars" {
				dir.Hosts = entities
			} else {
				dir.Groups = entities
			}
		}
		return filepath.SkipDir
	})
	if err != nil {
		return Snapshot{}, fmt.Errorf("read host_vars and group_vars under %s: %w", root, err)
	}
	var snap Snapshot
	for _, d := range byDir {
		if len(d.Hosts) > 0 || len(d.Groups) > 0 {
			snap.Dirs = append(snap.Dirs, *d)
		}
	}
	sort.Slice(snap.Dirs, func(i, j int) bool { return snap.Dirs[i].Path < snap.Dirs[j].Path })
	return snap, nil
}

// readVarsDir reads one host_vars or group_vars directory into entity name -> files.
//
// Ansible's rule, from the host_group_vars plugin: for an entity `x` it loads `x`, `x.yml`, `x.yaml`
// and `x.json`, and, when `x` is a directory, every file under it with one of those extensions, in
// sorted order, recursively. Hidden files are ignored.
func readVarsDir(root, dir string) (map[string][]File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string][]File{}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(dir, name)
		if e.IsDir() {
			var files []string
			err := filepath.WalkDir(full, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if strings.HasPrefix(d.Name(), ".") && p != full {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if !d.IsDir() && knownExtension(d.Name()) {
					files = append(files, p)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			sort.Strings(files)
			for _, f := range files {
				out[name] = append(out[name], readFile(root, f))
			}
			continue
		}
		if !e.Type().IsRegular() || !knownExtension(name) {
			continue
		}
		entity := strings.TrimSuffix(name, filepath.Ext(name))
		if filepath.Ext(name) == "" {
			entity = name
		}
		out[entity] = append(out[entity], readFile(root, full))
	}
	// A file `x.yml` and a directory `x/` both apply to x; sorting by path gives one stable order.
	for k := range out {
		sort.SliceStable(out[k], func(i, j int) bool { return out[k][i].Path < out[k][j].Path })
	}
	return out, nil
}

func knownExtension(name string) bool {
	ext := filepath.Ext(name)
	for _, e := range varsExtensions {
		if ext == e {
			return true
		}
	}
	return false
}

func readFile(root, p string) File {
	rel, _ := filepath.Rel(root, p)
	f := File{Path: filepath.ToSlash(rel)}
	info, err := os.Stat(p)
	if err != nil {
		f.Error = err.Error()
		return f
	}
	if info.Size() > maxFileBytes {
		f.Error = fmt.Sprintf("over %d KiB", maxFileBytes/1024)
		return f
	}
	body, err := os.ReadFile(p)
	if err != nil {
		f.Error = err.Error()
		return f
	}
	vars, vault, err := ParseVars(body)
	f.Vars, f.Vault = vars, vault
	if err != nil {
		f.Error = err.Error()
	}
	return f
}

// ParseVars reads one vars file: its top-level variables in order, with !vault values masked. A file
// encrypted whole reports vault and no variables.
func ParseVars(body []byte) ([]Var, bool, error) {
	if bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("$ANSIBLE_VAULT;")) {
		return nil, true, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return nil, false, fmt.Errorf("not YAML: %s", firstLine(err.Error()))
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return nil, false, nil // an empty file, or only comments: nothing defined
	}
	top := doc.Content[0]
	if top.Kind == yaml.ScalarNode && top.Tag == "!!null" {
		return nil, false, nil
	}
	if top.Kind != yaml.MappingNode {
		return nil, false, fmt.Errorf("not a mapping of variables")
	}
	var vars []Var
	for i := 0; i+1 < len(top.Content); i += 2 {
		k, v := top.Content[i], top.Content[i+1]
		if hasVault(v) {
			vars = append(vars, Var{Name: k.Value, Vault: true})
			continue
		}
		vars = append(vars, Var{Name: k.Value, Value: display(v)})
	}
	return vars, false, nil
}

func hasVault(n *yaml.Node) bool {
	if n.Tag == "!vault" {
		return true
	}
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		return hasVault(n.Alias)
	}
	for _, c := range n.Content {
		if hasVault(c) {
			return true
		}
	}
	return false
}

// display renders a value for a table cell: a scalar as written, anything else as compact JSON.
func display(n *yaml.Node) string {
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	if n.Kind == yaml.ScalarNode {
		return n.Value
	}
	var v any
	if err := n.Decode(&v); err != nil {
		return ""
	}
	b, err := json.Marshal(jsonable(v))
	if err != nil {
		return ""
	}
	return string(b)
}

// jsonable turns the map[string]any yaml.v3 decodes into something encoding/json accepts — a YAML
// mapping may have non-string keys, which JSON cannot.
func jsonable(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = jsonable(x)
		}
		return t
	case map[any]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			m[fmt.Sprint(k)] = jsonable(x)
		}
		return m
	case []any:
		for i, x := range t {
			t[i] = jsonable(x)
		}
		return t
	}
	return v
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// PlaybookDir is the repository directory a play's playbook sits in: where Ansible looks for the
// host_vars and group_vars beside it.
func PlaybookDir(repoPath, entrypoint string) string {
	d := path.Dir(path.Join(strings.Trim(repoPath, "/"), strings.TrimPrefix(entrypoint, "/")))
	if d == "." || d == "/" {
		return ""
	}
	return d
}
