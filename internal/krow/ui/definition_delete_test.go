package ui

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// removingApplier records Remove and can fail it. Only Remove is exercised here.
type removingApplier struct {
	port.Applier
	removed []string
	err     error
}

func (a *removingApplier) Remove(_ context.Context, d model.Definition) error {
	if a.err != nil {
		return a.err
	}
	a.removed = append(a.removed, d.Name)
	return nil
}

func deletableDefinition(t *testing.T, applier port.Applier) (*Server, model.Definition) {
	t.Helper()
	st := scopedStore(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace = "nightly", "krow-jobs"
	d.Spec.Schedule = &model.ScheduleSpec{Cron: "0 3 * * *"}
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return &Server{Logger: slog.New(slog.DiscardHandler), Defs: st, Applier: applier, DefaultNamespace: "krow-jobs"}, created
}

func deleteDefinitionNamed(t *testing.T, s *Server, d model.Definition) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{confirmNameField: {d.Name}}
	r := httptest.NewRequest(http.MethodPost, "/jobs/"+d.Name+"/delete", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", d.UID)
	r.SetPathValue("name", d.Name)
	w := httptest.NewRecorder()
	s.deleteDefinition(w, r)
	return w
}

// Decided 2026-11-17: deleting a template removes its CronJob, as removing its schedule does. A
// confirmed delete reaches the cluster before the row goes.
func TestDeletingATemplateRemovesItsScheduledWork(t *testing.T) {
	applier := &removingApplier{}
	s, d := deletableDefinition(t, applier)

	if w := deleteDefinitionNamed(t, s, d); w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	if len(applier.removed) != 1 || applier.removed[0] != d.Name {
		t.Fatalf("Remove calls = %v, want the template's", applier.removed)
	}
	if _, err := s.Defs.Get(t.Context(), d.UID, model.AllOrganisations()); err == nil {
		t.Error("the row survived a confirmed delete")
	}
}

// A CronJob that could not be removed must not leave work firing with no template to stop it from:
// nothing is deleted, and the page says why.
func TestATemplateWhoseCronJobCannotBeRemovedIsNotDeleted(t *testing.T) {
	s, d := deletableDefinition(t, &removingApplier{err: errors.New("cronjobs.batch is forbidden")})

	deleteDefinitionNamed(t, s, d)
	if _, err := s.Defs.Get(t.Context(), d.UID, model.AllOrganisations()); err != nil {
		t.Errorf("the row was deleted although its CronJob is still in the cluster: %v", err)
	}
}

// No cluster attached: there is nothing to remove, and the delete goes ahead.
func TestWithNoClusterATemplateIsStillDeleted(t *testing.T) {
	s, d := deletableDefinition(t, &removingApplier{err: port.ErrClusterUnavailable})

	deleteDefinitionNamed(t, s, d)
	if _, err := s.Defs.Get(t.Context(), d.UID, model.AllOrganisations()); err == nil {
		t.Error("with no cluster the delete must still happen")
	}
}
