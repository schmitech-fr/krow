package repovars

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"

	yaml "go.yaml.in/yaml/v3"

	"krow/internal/krow/model"
)

// An inventory read from the repository, for an Inventory whose hosts are its repository's
// (model.InventorySource). The sync Job reads the files krow names (-repo-vars-inventory), at the
// revision it checked out, and they travel in the same ConfigMap as the variables: one sync, one
// commit, one object to read.

// InventoryFile is one inventory file as the sync read it.
type InventoryFile struct {
	// File is the file as written in the repository: what a job mounts.
	File string `json:"file,omitempty"`
	// YAML is a YAML inventory (.yml, .yaml), which a job mounts under a .yml name.
	YAML bool `json:"yaml,omitempty"`
	// INI is the host list in INI form: File itself for an INI inventory, and for a YAML one its hosts,
	// groups and connection variables. Every parser krow has reads this (model.InventoryHosts for the
	// NetworkPolicy and the host keys, ParseInventory for the variables).
	INI string `json:"ini,omitempty"`
	// Error is why the file cannot be used: missing, too large, or not an inventory.
	Error string `json:"error,omitempty"`
}

// maxInventoryFileBytes is the bound a pasted inventory has (model's maxInventoryBytes): a repository
// file is held to the same size as the list it replaces.
const maxInventoryFileBytes = 64 * 1024

// ReadInventories reads each path under root. A path that cannot be read is kept with its Error, so
// the inventory's page says what is wrong with its file instead of showing the last good one as current.
//
// os.Root confines every open to the checkout, symbolic links included: the paths are an author's
// text, and a link in the repository must not make the sync read a file of the pod.
func ReadInventories(root string, paths []string) map[string]InventoryFile {
	if len(paths) == 0 {
		return nil
	}
	out := map[string]InventoryFile{}
	r, err := os.OpenRoot(root)
	if err != nil {
		for _, p := range paths {
			out[p] = InventoryFile{Error: "the checkout cannot be opened: " + err.Error()}
		}
		return out
	}
	defer r.Close()
	for _, p := range paths {
		out[p] = readInventory(r, p)
	}
	return out
}

func readInventory(r *os.Root, p string) InventoryFile {
	if problem := model.CheckInventoryPath(p); problem != "" {
		return InventoryFile{Error: problem}
	}
	info, err := r.Stat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return InventoryFile{Error: p + " is not in the repository at this revision"}
	case err != nil:
		return InventoryFile{Error: err.Error()}
	case info.IsDir():
		return InventoryFile{Error: p + " is a directory: name the inventory file in it"}
	case info.Size() > maxInventoryFileBytes:
		return InventoryFile{Error: fmt.Sprintf("%s is %d KiB, over the %d KiB an inventory may take",
			p, info.Size()/1024, maxInventoryFileBytes/1024)}
	}
	body, err := r.ReadFile(p)
	if err != nil {
		return InventoryFile{Error: err.Error()}
	}
	f := InventoryFile{File: string(body)}
	switch strings.ToLower(path.Ext(p)) {
	case ".yml", ".yaml":
		f.YAML = true
		ini, err := YAMLInventoryINI(body)
		if err != nil {
			return InventoryFile{Error: p + ": " + err.Error()}
		}
		f.INI = ini
	default:
		f.INI = f.File
	}
	// The same check a pasted list goes through, so a file the NetworkPolicy could not be built from is
	// refused here and named on the page, rather than at the next apply of every job using it.
	if _, err := model.InventoryHosts(f.INI); err != nil {
		return InventoryFile{Error: p + ": " + err.Error()}
	}
	return f
}

// YAMLInventoryINI turns a YAML inventory (Ansible's yaml plugin: groups with hosts, children and vars)
// into the INI krow's parsers read: one section per group with its hosts and their connection
// variables, and a :children section per parent. Only ansible_host and ansible_port are carried: they
// are what the NetworkPolicy and the host keys need, and every other variable stays in the file the
// job is given.
func YAMLInventoryINI(body []byte) (string, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return "", fmt.Errorf("not a YAML inventory: %w", err)
	}
	hosts := map[string]map[string]string{} // group -> host -> connection variables
	children := map[string][]string{}
	var walk func(name string, g any, depth int) error
	walk = func(name string, g any, depth int) error {
		if depth > 32 {
			return fmt.Errorf("group %s: nested deeper than 32 groups", name)
		}
		if _, ok := hosts[name]; !ok {
			hosts[name] = map[string]string{}
		}
		m, ok := g.(map[string]any)
		if g != nil && !ok {
			return fmt.Errorf("group %s: expected hosts, children or vars", name)
		}
		if hs, ok := m["hosts"].(map[string]any); ok {
			for h, v := range hs {
				hosts[name][h] = connectionVars(v)
			}
		}
		if cs, ok := m["children"].(map[string]any); ok {
			for c, cv := range cs {
				children[name] = append(children[name], c)
				if err := walk(c, cv, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	groups := make([]string, 0, len(doc))
	for g := range doc {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		if err := walk(g, doc[g], 0); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	names := make([]string, 0, len(hosts))
	for g := range hosts {
		names = append(names, g)
	}
	sort.Strings(names)
	for _, g := range names {
		if len(hosts[g]) > 0 {
			hs := make([]string, 0, len(hosts[g]))
			for h := range hosts[g] {
				hs = append(hs, h)
			}
			sort.Strings(hs)
			fmt.Fprintf(&b, "[%s]\n", g)
			for _, h := range hs {
				b.WriteString(strings.TrimSpace(h + " " + hosts[g][h]))
				b.WriteString("\n")
			}
		}
		if cs := children[g]; len(cs) > 0 && g != "all" {
			sort.Strings(cs)
			fmt.Fprintf(&b, "[%s:children]\n%s\n", g, strings.Join(slicesCompact(cs), "\n"))
		}
	}
	return b.String(), nil
}

// connectionVars is the INI form of a host's ansible_host and ansible_port, "" when it has neither.
func connectionVars(v any) string {
	m, _ := v.(map[string]any)
	var parts []string
	for _, k := range []string{"ansible_host", "ansible_port"} {
		if x, ok := m[k]; ok && x != nil {
			s := strings.TrimSpace(fmt.Sprint(x))
			if s != "" && !strings.ContainsAny(s, " \t\n") {
				parts = append(parts, k+"="+s)
			}
		}
	}
	return strings.Join(parts, " ")
}

func slicesCompact(s []string) []string {
	out := s[:0]
	for i, x := range s {
		if i == 0 || x != s[i-1] {
			out = append(out, x)
		}
	}
	return out
}
