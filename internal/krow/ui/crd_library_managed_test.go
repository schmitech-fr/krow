package ui

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// A repository or an inventory a custom resource declares is read-only on its screen, whatever the
// namespace of that resource, and the reason names the resource: git owns the object, and a save here
// would be reverted by the next reconcile with nothing saying why.
func TestALibraryRowGitDeclaresIsReadOnlyHere(t *testing.T) {
	s := &Server{Logger: slog.New(slog.DiscardHandler)}
	if editable, _ := s.editableManagedProject(model.Project{ObjectMeta: model.ObjectMeta{Name: "infra"}}); !editable {
		t.Error("a repository registered on the screen was made read-only")
	}
	if editable, _ := s.editableManagedInventory(model.Inventory{ObjectMeta: model.ObjectMeta{Name: "edge"}}); !editable {
		t.Error("an inventory registered on the screen was made read-only")
	}
	for _, marker := range []string{"krow/infra", "other-krow/infra"} {
		editable, why := s.editableManagedProject(model.Project{
			ObjectMeta: model.ObjectMeta{Name: "infra", ManagedBy: marker},
		})
		if editable || !strings.Contains(why, marker) || !strings.Contains(why, "Project") {
			t.Errorf("repository declared by %s: editable=%v, reason %q", marker, editable, why)
		}
		editable, why = s.editableManagedInventory(model.Inventory{
			ObjectMeta: model.ObjectMeta{Name: "infra", ManagedBy: marker},
		})
		if editable || !strings.Contains(why, marker) || !strings.Contains(why, "Inventory") {
			t.Errorf("inventory declared by %s: editable=%v, reason %q", marker, editable, why)
		}
	}
}

func postForm(path string, form url.Values) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}
