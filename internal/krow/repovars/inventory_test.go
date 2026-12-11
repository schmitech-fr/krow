package repovars

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, body := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// The two files fleet-playbooks carried before its inventories moved to krow's values: an INI
// with ansible_host, and a YAML one whose host has list variables. Both are read; the YAML one keeps
// its file whole for the job, and its INI view gives the hosts the NetworkPolicy needs.
func TestInventoriesAreReadFromTheCheckout(t *testing.T) {
	root := writeTree(t, map[string]string{
		"inventory/inventory.ini": "[bastion]\nbastion.example.test ansible_host=192.0.2.173\n\n[kubernetes:children]\nworker\n[worker]\nworker1 ansible_host=192.0.2.24\n",
		"inventory/docker.yml": `---
all:
  children:
    docker_hosts:
      hosts:
        dl.example.com:
          ansible_user: root
          compose_projects:
            - /root
`,
		"inventory/web.yaml": "all:\n  hosts:\n    web-01:\n      ansible_host: 10.0.0.5\n      ansible_port: 2222\n",
	})
	got := ReadInventories(root, []string{"inventory/inventory.ini", "inventory/docker.yml", "inventory/web.yaml"})

	ini := got["inventory/inventory.ini"]
	if ini.Error != "" || ini.YAML || ini.INI != ini.File || !strings.Contains(ini.File, "192.0.2.173") {
		t.Errorf("ini = %+v", ini)
	}
	docker := got["inventory/docker.yml"]
	if docker.Error != "" || !docker.YAML || !strings.Contains(docker.File, "compose_projects") {
		t.Fatalf("docker = %+v", docker)
	}
	if hosts, err := model.InventoryHosts(docker.INI); err != nil || len(hosts) != 1 || hosts[0] != "dl.example.com" {
		t.Errorf("docker hosts = %v, %v (INI view %q)", hosts, err, docker.INI)
	}
	if groups := ParseInventory(docker.INI).GroupsOf("dl.example.com"); len(groups) != 1 || groups[0] != "docker_hosts" {
		t.Errorf("docker groups = %v", groups)
	}
	web := got["inventory/web.yaml"]
	if hosts, _ := model.InventoryHosts(web.INI); len(hosts) != 1 || hosts[0] != "10.0.0.5" {
		t.Errorf("web hosts = %v: ansible_host is what the policy must admit (INI %q)", hosts, web.INI)
	}
	if !strings.Contains(web.INI, "ansible_port=2222") {
		t.Errorf("web INI lost its port: %q", web.INI)
	}
}

// What cannot be used is named, never turned into an empty fleet, and nothing outside the checkout is
// read — not by a path, not by a link the repository carries.
func TestAnUnusableInventoryFileIsNamed(t *testing.T) {
	outside := writeTree(t, map[string]string{"secret": "[x]\nleak\n"})
	root := writeTree(t, map[string]string{
		"inventory/pattern.ini": "web[01:50].example.com\n",
		"inventory/broken.yml":  "all: [\n",
		"inventory/big.ini":     strings.Repeat("h\n", 40*1024),
	})
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "inventory", "link.ini")); err != nil {
		t.Fatal(err)
	}
	got := ReadInventories(root, []string{"inventory/missing.ini", "inventory/pattern.ini", "inventory/broken.yml",
		"inventory/big.ini", "inventory/link.ini", "../secret", "inventory"})
	for p, f := range got {
		if f.Error == "" || f.File != "" || f.INI != "" {
			t.Errorf("%s: %+v, want an error and no content", p, f)
		}
	}
}

// An inventory's sync state turns into the spec a job is built from: the synced file, its INI view,
// and nothing at all before a first sync.
func TestResolveFillsASourcedInventoryFromItsSync(t *testing.T) {
	spec := model.InventorySpec{Source: &model.InventorySource{Project: "p", Path: "inventory/docker.yml"}}
	if got := Resolve(spec, State{}); got.Synced != nil || got.Content != "" {
		t.Errorf("not synced: %+v", got)
	}
	st := State{Synced: true, Meta: Meta{Commit: "abc"}, Snapshot: Snapshot{Inventories: map[string]InventoryFile{
		"inventory/docker.yml": {File: "all: {}\n", YAML: true, INI: "[g]\nh\n"},
	}}}
	got := Resolve(spec, st)
	if got.Synced == nil || got.Synced.Commit != "abc" || got.HostFile() != "all: {}\n" || got.Content != "[g]\nh\n" ||
		got.InventoryFileName() != "hosts.yml" {
		t.Errorf("synced: %+v", got)
	}
	if !st.HasInventories([]string{"inventory/docker.yml"}) || st.HasInventories([]string{"other.ini"}) {
		t.Error("HasInventories")
	}
}
