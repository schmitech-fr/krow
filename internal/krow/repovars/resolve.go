package repovars

import (
	"sort"
	"strings"
)

// Effective is one variable as a play on a host sees it from the repository: the winning value and
// the file it came from, after Ansible's precedence between group_vars/all, the host's groups and its
// host_vars.
type Effective struct {
	Name  string
	Value string
	Vault bool
	// File is the repository path the winning value comes from.
	File string
	// Shadowed lists the files that also define it, lower in precedence, in load order.
	Shadowed []string
}

// For resolves what the repository directory dir defines for host, a member of groups (lowest
// precedence first, without "all" — see Inventory.GroupsOf). The result is sorted by name.
//
// Ansible's order for these sources, lowest first: group_vars/all, then each group by depth and name,
// then host_vars/<host>. Within one host or group, files load in path order and a later one wins.
func (s Snapshot) For(dir, host string, groups []string) []Effective {
	var d *Dir
	for i := range s.Dirs {
		if s.Dirs[i].Path == dir {
			d = &s.Dirs[i]
		}
	}
	if d == nil {
		return nil
	}
	var layers [][]File
	layers = append(layers, d.Groups["all"])
	for _, g := range groups {
		if g != "all" {
			layers = append(layers, d.Groups[g])
		}
	}
	layers = append(layers, d.Hosts[host])

	byName := map[string]*Effective{}
	for _, files := range layers {
		for _, f := range files {
			for _, v := range f.Vars {
				e := byName[v.Name]
				if e == nil {
					byName[v.Name] = &Effective{Name: v.Name, Value: v.Value, Vault: v.Vault, File: f.Path}
					continue
				}
				e.Shadowed = append(e.Shadowed, e.File)
				e.Value, e.Vault, e.File = v.Value, v.Vault, f.Path
			}
		}
	}
	out := make([]Effective, 0, len(byName))
	for _, e := range byName {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Files lists the vars files that apply to host in dir — vault-encrypted and unreadable ones too, so a
// screen can say a file exists whose variables it cannot name.
func (s Snapshot) Files(dir, host string, groups []string) []File {
	for _, d := range s.Dirs {
		if d.Path != dir {
			continue
		}
		var out []File
		out = append(out, d.Groups["all"]...)
		for _, g := range groups {
			if g != "all" {
				out = append(out, d.Groups[g]...)
			}
		}
		return append(out, d.Hosts[host]...)
	}
	return nil
}

// Inventory is the group structure of an INI inventory: which groups each host is in, and which groups
// are children of which. Only what group_vars needs; connection targets stay model.InventoryHosts'.
type Inventory struct {
	// Hosts in file order, by inventory name — the name host_vars files are keyed on, which is the
	// first token of a line and not its ansible_host.
	Hosts    []string
	direct   map[string][]string
	children map[string][]string // group -> its child groups
}

// ParseInventory reads the host and group structure of an INI inventory. It accepts what
// model.InventoryHosts accepts and is as forgiving of the rest: a line it cannot place is skipped.
func ParseInventory(content string) Inventory {
	inv := Inventory{direct: map[string][]string{}, children: map[string][]string{}}
	seen := map[string]bool{}
	group, mode := "ungrouped", "hosts"
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			name := strings.TrimSpace(line[1 : len(line)-1])
			mode = "hosts"
			if g, ok := strings.CutSuffix(name, ":children"); ok {
				name, mode = g, "children"
			} else if g, ok := strings.CutSuffix(name, ":vars"); ok {
				name, mode = g, "vars"
			}
			group = name
			continue
		}
		token := strings.Fields(line)[0]
		switch mode {
		case "hosts":
			if !seen[token] {
				seen[token] = true
				inv.Hosts = append(inv.Hosts, token)
			}
			if group != "ungrouped" || !contains(inv.direct[token], "ungrouped") {
				inv.direct[token] = appendUnique(inv.direct[token], group)
			}
		case "children":
			inv.children[group] = appendUnique(inv.children[group], token)
		}
	}
	return inv
}

// GroupsOf is every group host is in, its parents included, in Ansible's precedence order lowest
// first: by depth below "all", then by name. "all" itself is left out — For always applies it first.
// A host listed under no group is in "ungrouped", as in Ansible.
func (inv Inventory) GroupsOf(host string) []string {
	parents := map[string][]string{}
	for parent, kids := range inv.children {
		for _, k := range kids {
			parents[k] = appendUnique(parents[k], parent)
		}
	}
	direct := inv.direct[host]
	if len(direct) == 0 {
		direct = []string{"ungrouped"}
	}
	member := map[string]bool{}
	var walk func(g string, guard int)
	walk = func(g string, guard int) {
		if member[g] || guard > 64 {
			return
		}
		member[g] = true
		for _, p := range parents[g] {
			walk(p, guard+1)
		}
	}
	for _, g := range direct {
		walk(g, 0)
	}
	depth := func(g string) int {
		d, cur, seen := 1, g, map[string]bool{}
		for {
			ps := parents[cur]
			if len(ps) == 0 || seen[cur] {
				return d
			}
			seen[cur] = true
			sort.Strings(ps)
			cur = ps[0]
			d++
		}
	}
	var out []string
	for g := range member {
		if g != "all" {
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		di, dj := depth(out[i]), depth(out[j])
		if di != dj {
			return di < dj
		}
		return out[i] < out[j]
	})
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func appendUnique(list []string, s string) []string {
	if contains(list, s) {
		return list
	}
	return append(list, s)
}
