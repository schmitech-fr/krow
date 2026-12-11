package ui

import (
	"context"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

type stubActive []port.ActiveRun

func (s stubActive) Active(context.Context, string) ([]port.ActiveRun, error) { return s, nil }

// The cluster knows no organisations: a run is shown to a reader only when its template is one they may
// see — the key the archive is scoped by too.
func TestActiveRunsAreScopedByTheTemplateTheReaderMaySee(t *testing.T) {
	st := scopedStore(t)
	var mine model.Definition
	for name, org := range map[string]string{"mine": "org-a", "theirs": "org-b"} {
		d := model.Definition{Spec: minimalSpec()}
		d.Name, d.Namespace, d.Organisation = name, "krow-jobs", org
		created, err := st.Create(t.Context(), d)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if name == "mine" {
			mine = created
		}
	}
	s, r := requestAs(t, member("org-a"))
	s.Defs, s.DefaultNamespace = st, "krow-jobs"
	s.Active = stubActive{
		{DefinitionID: mine.UID, JobName: "krow-mine-1"},
		{DefinitionID: "somebody-elses", JobName: "krow-theirs-1"},
	}
	runs, err := s.activeRuns(r)
	if err != nil {
		t.Fatalf("activeRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].JobName != "krow-mine-1" {
		t.Errorf("runs = %+v; want only the reader's own", runs)
	}

	s.Active = nil
	if runs, err := s.activeRuns(r); err != nil || runs != nil {
		t.Errorf("no cluster: runs=%v err=%v, want none and no error", runs, err)
	}
}
