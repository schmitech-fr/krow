package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/repovars"
)

type stubVars map[string]repovars.State

func (v stubVars) Read(_ context.Context, _, project string) (repovars.State, error) {
	return v[project], nil
}

type stubSync struct{ forced, plain int }

func (s *stubSync) Sync(_ context.Context, _ model.Project, force bool) (bool, error) {
	if force {
		s.forced++
	} else {
		s.plain++
	}
	return true, nil
}
func (s *stubSync) Running(context.Context, model.Project) (bool, error)    { return false, nil }
func (s *stubSync) LastFailed(context.Context, model.Project) (bool, error) { return false, nil }

// The variables the sync Job would write for fleet-playbooks, collected from a checkout of its
// shape by the same code the Job runs.
func awxSnapshot(t *testing.T) repovars.Snapshot {
	t.Helper()
	root := t.TempDir()
	for rel, body := range map[string]string{
		"playbooks/wireguard.yml": "- hosts: all\n",
		"playbooks/host_vars/vpn-b.example.test.yml": "wg_subnet: \"203.0.113\"\n" +
			"wg_endpoint: \"vpn.site-b.example.com:51820\"\n" +
			"wg_server_pubkey: \"JTqutZqxg7yzTnhjQ0oJG7Xw6WAbSCnuAk8bdRLHNyE=\"\n",
		"playbooks/group_vars/all.yml":       "wg_endpoint: default:1\nwg_admin_password: !vault |\n  $ANSIBLE_VAULT;1.1;AES256\n  3131\n",
		"playbooks/group_vars/wireguard.yml": "$ANSIBLE_VAULT;1.1;AES256\n3131\n",
	} {
		p := filepath.Join(root, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := repovars.Collect(root)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func repoVarsFixture(t *testing.T, state repovars.State) (*Server, model.Project, model.Inventory, *stubSync) {
	t.Helper()
	s, p := editableProject(t)
	ctx := context.Background()
	inv, err := s.Defs.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "sites", Namespace: p.Namespace},
		Spec: model.InventorySpec{Content: "[wireguard]\nvpn-b.example.test ansible_host=198.51.100.11\n" +
			"bastion.example.test\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := model.Definition{Spec: model.DefinitionSpec{
		Code: model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
			ProjectRef: p.Name, URL: p.Spec.URL, RefKind: model.GitRefBranch, Revision: "main",
			Entrypoint: "playbooks/wireguard.yml",
		}},
		Runtime:      model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "ansible-2.21"},
		InventoryRef: inv.Name,
		Parameters:   []model.ParameterSpec{{Name: "wg_subnet", Type: model.ParameterTypeString, Default: "10.9.9", Hidden: true}},
	}}
	d.Name, d.Namespace = "wireguard", p.Namespace
	if _, err := s.Defs.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	sync := &stubSync{}
	s.RepoVars = stubVars{p.Name: state}
	s.RepoSync = sync
	return s, p, inv, sync
}

func getPage(t *testing.T, s *Server, path string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	s.Guard(s.Routes()).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w.Code, w.Body.String()
}

// The case the feature exists for: vpn-b's page shows what the repository's host_vars define for it,
// the vault value masked, the template's own Ansible variable marked as overriding, the file in the
// tooltip.
func TestAMachineShowsWhatItsRepositoryDefines(t *testing.T) {
	s, p, inv, _ := repoVarsFixture(t, repovars.State{Synced: true, Snapshot: awxSnapshot(t),
		Meta: repovars.Meta{Project: "infra", URL: "https://github.com/acme/infra.git", Revision: "master",
			Commit: "6f47226a0e1d2c3b4a5968778695a4b3c2d1e0f9"}})

	code, body := getPage(t, s, hostURL(inv.UID, "vpn-b.example.test"))
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	for _, want := range []string{
		"vpn.site-b.example.com:51820", "JTqutZqxg7yzTnhjQ0oJG7Xw6WAbSCnuAk8bdRLHNyE=",
		`title="playbooks/host_vars/vpn-b.example.test.yml (over playbooks/group_vars/all.yml)"`,
		"wg_admin_password", "vault file", "6f47226", p.Name + " · playbooks",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the host page lacks %q", want)
		}
	}
	if strings.Contains(body, "ANSIBLE_VAULT") || strings.Contains(body, "3131") {
		t.Error("vault ciphertext reached the page")
	}
	if !strings.Contains(body, `title="-e: wireguard"`) {
		t.Error("wg_subnet, set by the template, is not marked as overridden")
	}

	code, body = getPage(t, s, "/inventories/"+inv.UID+"/edit")
	if code != http.StatusOK || !strings.Contains(body, hostURL(inv.UID, "vpn-b.example.test")) ||
		!strings.Contains(body, hostURL(inv.UID, "bastion.example.test")) {
		t.Errorf("the inventory page does not link each host (%d)", code)
	}

	if code, _ := getPage(t, s, hostURL(inv.UID, "not-in-the-inventory")); code != http.StatusNotFound {
		t.Errorf("a host the inventory does not name: %d", code)
	}
}

func TestTheSyncStateIsABadge(t *testing.T) {
	for _, tc := range []struct {
		state repovars.State
		want  string
	}{
		{repovars.State{}, "not synced"},
		{repovars.State{Synced: true, TooLarge: 2 << 20, Meta: repovars.Meta{URL: "https://github.com/acme/infra.git", Revision: "master"}}, "too large"},
		{repovars.State{Synced: true, Meta: repovars.Meta{URL: "https://github.com/acme/infra.git", Revision: "v1"}}, "out of date"},
	} {
		s, p, _, _ := repoVarsFixture(t, tc.state)
		_, body := getPage(t, s, "/repositories/"+p.UID)
		if !strings.Contains(body, tc.want) {
			t.Errorf("state %+v: the repository page does not show %q", tc.state, tc.want)
		}
	}
}

// The button forces a sync; saving the repository asks for one that only starts when needed.
func TestTheSyncButtonForcesASyncAndASaveAsksForOne(t *testing.T) {
	s, p, _, sync := repoVarsFixture(t, repovars.State{})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/repositories/"+p.UID+"/sync", nil)
	r.Header.Set("Origin", "http://example.com")
	r.Host = "example.com"
	s.Guard(s.Routes()).ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || sync.forced != 1 {
		t.Errorf("POST sync: %d, forced %d", w.Code, sync.forced)
	}
	if w := submitProjectEdit(t, s, p.UID, map[string][]string{"url": {p.Spec.URL},
		"defaultRevision": {"main"}, "credentialRef": {p.Spec.CredentialRef}}); w.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if sync.plain != 1 {
		t.Errorf("a save asked for %d syncs, want one unforced", sync.plain)
	}
}
