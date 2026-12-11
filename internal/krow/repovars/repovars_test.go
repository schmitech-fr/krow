package repovars

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The repository the feature exists for, in its shape: playbooks/ with host_vars beside them, an
// inventory directory, roles that must not be read.
func playbookRepo(t *testing.T) string {
	root := t.TempDir()
	write(t, root, "playbooks/wireguard.yml", "- hosts: all\n")
	write(t, root, "playbooks/host_vars/vpn-b.example.test.yml", `---
# WireGuard server on site b.
wg_subnet: "203.0.113"
wg_endpoint: "vpn.site-b.example.com:51820"
wg_server_pubkey: "JTqutZqxg7yzTnhjQ0oJG7Xw6WAbSCnuAk8bdRLHNyE="
`)
	write(t, root, "playbooks/host_vars/bastion.example.test.yml", "wg_endpoint: wg.example.com:49314\n")
	write(t, root, "playbooks/group_vars/all.yml", "wg_endpoint: default.example:1\nntp: pool.ntp.org\n")
	write(t, root, "playbooks/group_vars/wireguard/main.yml", "wg_port: 51820\npeers: [a, b]\n")
	write(t, root, "playbooks/group_vars/wireguard/secret.yml", `wg_private_key: !vault |
  $ANSIBLE_VAULT;1.1;AES256
  6231356438
nested:
  password: !vault |
    $ANSIBLE_VAULT;1.1;AES256
    3833
`)
	write(t, root, "playbooks/group_vars/sites.yaml", "site: b\nwg_port: 1\n")
	write(t, root, "playbooks/group_vars/vaulted.yml", "$ANSIBLE_VAULT;1.1;AES256\n3132\n")
	write(t, root, "playbooks/group_vars/broken.yml", "a: [unclosed\n")
	write(t, root, "playbooks/group_vars/.hidden.yml", "x: 1\n")
	write(t, root, "playbooks/group_vars/README.md", "not vars\n")
	write(t, root, "roles/wg/host_vars/vpn-b.example.test.yml", "from_role: 1\n")
	write(t, root, ".git/host_vars/x.yml", "y: 1\n")
	return root
}

const inventory = `[wireguard]
vpn-b.example.test ansible_host=198.51.100.11
bastion.example.test

[sites:children]
wireguard

[sites:vars]
ignored=1

[other]
lonely
`

func TestTheHostSeesItsHostVarsOverItsGroupsAndAll(t *testing.T) {
	snap, err := Collect(playbookRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Dirs) != 1 || snap.Dirs[0].Path != "playbooks" {
		t.Fatalf("dirs = %+v, want playbooks only (roles/ and .git/ skipped)", snap.Dirs)
	}
	inv := ParseInventory(inventory)
	groups := inv.GroupsOf("vpn-b.example.test")
	if strings.Join(groups, ",") != "sites,wireguard" {
		t.Fatalf("groups = %v, want sites (depth 1) before wireguard (depth 2)", groups)
	}
	got := map[string]Effective{}
	for _, e := range snap.For("playbooks", "vpn-b.example.test", groups) {
		got[e.Name] = e
	}
	if e := got["wg_endpoint"]; e.Value != "vpn.site-b.example.com:51820" ||
		e.File != "playbooks/host_vars/vpn-b.example.test.yml" || len(e.Shadowed) != 1 {
		t.Errorf("wg_endpoint = %+v, want the host_vars value over group_vars/all", e)
	}
	if e := got["wg_server_pubkey"]; e.Value != "JTqutZqxg7yzTnhjQ0oJG7Xw6WAbSCnuAk8bdRLHNyE=" {
		t.Errorf("wg_server_pubkey = %+v", e)
	}
	// wireguard is deeper than sites, so it wins.
	if e := got["wg_port"]; e.Value != "51820" || e.File != "playbooks/group_vars/wireguard/main.yml" {
		t.Errorf("wg_port = %+v, want the child group over its parent", e)
	}
	if e := got["peers"]; e.Value != `["a","b"]` {
		t.Errorf("a list is shown as JSON: %+v", e)
	}
	if e := got["wg_private_key"]; !e.Vault || e.Value != "" {
		t.Errorf("a !vault value leaked: %+v", e)
	}
	if e := got["nested"]; !e.Vault || strings.Contains(e.Value, "ANSIBLE") {
		t.Errorf("a structure holding a !vault value leaked: %+v", e)
	}
	if _, ok := got["from_role"]; ok {
		t.Error("a role's directory was read as host_vars")
	}
	if _, ok := got["ignored"]; ok {
		t.Error("an inventory [group:vars] value was read as a repository variable")
	}

	other := map[string]Effective{}
	for _, e := range snap.For("playbooks", "lonely", inv.GroupsOf("lonely")) {
		other[e.Name] = e
	}
	if other["wg_endpoint"].Value != "default.example:1" || other["ntp"].Value != "pool.ntp.org" {
		t.Errorf("a host with only group_vars/all: %+v", other)
	}
}

func TestVaultedAndBrokenFilesAreKeptAndNamed(t *testing.T) {
	snap, _ := Collect(playbookRepo(t))
	groups := snap.Dirs[0].Groups
	if f := groups["vaulted"]; len(f) != 1 || !f[0].Vault || len(f[0].Vars) != 0 || strings.Contains(f[0].Path, "$") {
		t.Errorf("vaulted = %+v, want one file marked vault with no variables", f)
	}
	if f := groups["broken"]; len(f) != 1 || f[0].Error == "" {
		t.Errorf("broken = %+v, want the parse error kept", f)
	}
	if _, ok := groups[".hidden"]; ok {
		t.Error("a hidden file was read")
	}
	if _, ok := groups["README"]; ok {
		t.Error("a .md file was read as vars")
	}
	if f := groups["wireguard"]; len(f) != 2 || f[0].Path != "playbooks/group_vars/wireguard/main.yml" {
		t.Errorf("a group directory loads its files in path order: %+v", f)
	}
}

func TestAHostInNoGroupIsUngrouped(t *testing.T) {
	inv := ParseInventory("plain-host\n")
	if g := inv.GroupsOf("plain-host"); len(g) != 1 || g[0] != "ungrouped" {
		t.Errorf("groups = %v", g)
	}
	if len(inv.Hosts) != 1 {
		t.Errorf("hosts = %v", inv.Hosts)
	}
}

func TestPlaybookDir(t *testing.T) {
	for _, c := range [][3]string{
		{"", "playbooks/wireguard.yml", "playbooks"},
		{"ops/", "site.yml", "ops"},
		{"", "site.yml", ""},
		{"/", "/site.yml", ""},
	} {
		if got := PlaybookDir(c[0], c[1]); got != c[2] {
			t.Errorf("PlaybookDir(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestPublishThenReadRoundTripsAndATooLargeSnapshotSaysSo(t *testing.T) {
	ctx := context.Background()
	client := fake.NewClientset()
	r := Reader{Client: client, Namespace: "krow-jobs"}
	st, err := r.Read(ctx, "", "fleet-playbooks")
	if err != nil || st.Synced {
		t.Fatalf("before any sync: %+v, %v", st, err)
	}

	snap, _ := Collect(playbookRepo(t))
	m := Meta{Project: "fleet-playbooks", URL: "https://git.example/p.git", Revision: "main",
		Commit: strings.Repeat("a", 40)}
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	if err := Publish(ctx, client, "krow-jobs", m, snap, now); err != nil {
		t.Fatal(err)
	}
	st, err = r.Read(ctx, "", "fleet-playbooks")
	if err != nil || !st.Synced || st.Meta != m || !st.SyncedAt.Equal(now) || len(st.Snapshot.Dirs) != 1 {
		t.Fatalf("read back %+v, %v", st, err)
	}
	if st.Stale(m.URL, "main") || !st.Stale(m.URL, "v2") {
		t.Error("Stale does not follow the revision")
	}

	big := Snapshot{Dirs: []Dir{{Path: "", Hosts: map[string][]File{"h": {{Path: "host_vars/h.yml",
		Vars: []Var{{Name: "blob", Value: strings.Repeat("x", MaxBytes)}}}}}}}}
	if err := Publish(ctx, client, "krow-jobs", m, big, now); err != nil {
		t.Fatal(err)
	}
	st, _ = r.Read(ctx, "", "fleet-playbooks")
	if st.TooLarge <= MaxBytes || len(st.Snapshot.Dirs) != 0 {
		t.Errorf("too large: %+v", st.TooLarge)
	}

	// Fitting again drops the size marker rather than leaving both keys.
	if err := Publish(ctx, client, "krow-jobs", m, snap, now); err != nil {
		t.Fatal(err)
	}
	st, _ = r.Read(ctx, "", "fleet-playbooks")
	if st.TooLarge != 0 || len(st.Snapshot.Dirs) != 1 {
		t.Errorf("after fitting again: tooLarge=%d dirs=%d", st.TooLarge, len(st.Snapshot.Dirs))
	}
}

func TestCommitReadsADetachedHead(t *testing.T) {
	sha := strings.Repeat("b", 40)
	if Commit([]byte(sha+"\n")) != sha || Commit([]byte("ref: refs/heads/main\n")) != "" {
		t.Error("Commit")
	}
}
