package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/archive"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// finishedApplier is a cluster that still holds the run's Job, and records what it was asked.
type finishedApplier struct {
	recordingApplier
	ended    bool
	err      error
	removed  []string
	archived map[string]bool
}

func (a *finishedApplier) Finished(context.Context, model.Definition, string) (bool, error) {
	return a.ended, a.err
}

func (a *finishedApplier) RemoveFinished(_ context.Context, _ model.Definition, job string, archived map[string]bool) error {
	a.removed, a.archived = append(a.removed, job), archived
	return a.err
}

func TestTheRunPageOffersTheDeleteOnlyWhileTheJobRemains(t *testing.T) {
	const button = "/jobs/converge/delete-run?job=krow-converge-1"
	for name, tc := range map[string]struct {
		applier port.Applier
		want    bool
	}{
		"in the cluster":     {&finishedApplier{ended: true}, true},
		"already gone":       {&finishedApplier{}, false},
		"cluster unreadable": {&finishedApplier{err: context.DeadlineExceeded}, false},
		"no cluster":         {&recordingApplier{}, false},
	} {
		s, h, id := pipelineServer(t, "ansible-2.21", playbookRun(), sectionLogs{})
		s.Applier = tc.applier
		w := get(h, "/executions/krow-converge-1")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d", name, w.Code)
		}
		page := w.Body.String()
		if got := strings.Contains(page, button) || strings.Contains(page, strings.Replace(button, "converge/", id+"/", 1)); got != tc.want {
			t.Errorf("%s: button shown %v, want %v", name, got, tc.want)
		}
	}
}

func TestDeletingARunsJobSaysWhatHappened(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"deleted":      {nil, "stay in the archive"},
		"gone":         {port.ErrNotFound, "already gone"},
		"running":      {port.ErrNotFinished, "has not finished"},
		"not archived": {port.ErrNotArchived, "not in the archive"},
	} {
		run := playbookRun()
		run.PodUID = "uid-a"
		s, _, id := pipelineServer(t, "ansible-2.21", run, sectionLogs{})
		a := &finishedApplier{err: tc.err}
		s.Applier = a
		w := deleteRun(s, id, "krow-converge-1")
		loc, _ := url.QueryUnescape(w.Header().Get("Location"))
		if w.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/executions/krow-converge-1?") || !strings.Contains(loc, tc.want) {
			t.Errorf("%s: %d to %q, want a notice with %q", name, w.Code, loc, tc.want)
		}
		if len(a.removed) != 1 || !a.archived["uid-a"] {
			t.Errorf("%s: asked for %v with archived pods %v", name, a.removed, a.archived)
		}
	}
}

// Only output the archive really has lets the Job go.
func TestAPodWithoutStoredOutputIsNotArchived(t *testing.T) {
	for state, want := range map[archive.LogState]bool{
		archive.LogStateStored: true, archive.LogStateTruncated: true, archive.LogStateExpired: true,
		archive.LogStateNone: false, archive.LogStateMissing: false, archive.LogStateFailed: false,
	} {
		run := playbookRun()
		run.PodUID, run.LogState = "uid-a", state
		s, _, id := pipelineServer(t, "ansible-2.21", run, sectionLogs{})
		a := &finishedApplier{}
		s.Applier = a
		deleteRun(s, id, "krow-converge-1")
		if a.archived["uid-a"] != want {
			t.Errorf("%s counts as archived: %v, want %v", state, a.archived["uid-a"], want)
		}
	}
}

func deleteRun(s *Server, id, job string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/jobs/converge/delete-run?job="+url.QueryEscape(job), nil)
	r.SetPathValue("name", "converge")
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	s.removeFinished(w, r)
	return w
}
