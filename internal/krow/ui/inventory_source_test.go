package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/repovars"
)

func postThroughMux(t *testing.T, s *Server, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://example.com")
	r.Host = "example.com"
	w := httptest.NewRecorder()
	s.Guard(s.Routes()).ServeHTTP(w, r)
	return w
}

// #130 through the mux: an inventory saved with a repository source keeps no host list, asks for a
// sync, says "not synced" until one has read its file, then counts the file's hosts and scans them.
func TestAnInventoryTakesItsHostsFromItsRepository(t *testing.T) {
	s, p, _, sync := repoVarsFixture(t, repovars.State{})
	w := postThroughMux(t, s, "/inventories", url.Values{
		"name": {"fleet"}, "sourceProject": {p.Name}, "sourcePath": {"inventory/inventory.ini"},
		"content": {"left-over\n"}, "organisation": {""},
	})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	inv, err := s.Defs.GetInventoryByName(context.Background(), p.Namespace, "fleet", model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if inv.Spec.Source == nil || inv.Spec.Content != "" {
		t.Fatalf("stored source %+v content %q", inv.Spec.Source, inv.Spec.Content)
	}
	if sync.plain != 1 {
		t.Errorf("saving a sourced inventory asked for %d syncs, want one", sync.plain)
	}
	if _, body := getPage(t, s, "/inventories/"+inv.UID+"/edit"); !strings.Contains(body, "not synced") ||
		!strings.Contains(body, p.Name+":inventory/inventory.ini") {
		t.Error("before a sync the page does not say the source is not synced")
	}

	s.RepoVars = stubVars{p.Name: {Synced: true, Meta: repovars.Meta{Project: p.Name, Commit: "0123456789abcdef0123456789abcdef01234567"},
		Snapshot: repovars.Snapshot{Inventories: map[string]repovars.InventoryFile{
			"inventory/inventory.ini": {File: "[bastion]\nbastion ansible_host=192.0.2.173\nvpn-b\n", INI: "[bastion]\nbastion ansible_host=192.0.2.173\nvpn-b\n"},
		}}}}
	_, body := getPage(t, s, "/inventories/"+inv.UID+"/edit")
	if strings.Contains(body, "not synced") || !strings.Contains(body, "2 hosts") {
		t.Errorf("after a sync the page does not count the file's two hosts")
	}

	// A path out of the repository, or a repository the library does not have, is refused on its field.
	for field, form := range map[string]url.Values{
		"source.path":    {"name": {"bad-path"}, "sourceProject": {p.Name}, "sourcePath": {"../etc/hosts"}},
		"source.project": {"name": {"bad-repo"}, "sourceProject": {"nope"}, "sourcePath": {"a.ini"}},
	} {
		if w := postThroughMux(t, s, "/inventories", form); w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422", field, w.Code)
		}
	}
}
