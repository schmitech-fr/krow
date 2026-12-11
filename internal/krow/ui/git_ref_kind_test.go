package ui

import (
	"log/slog"
	"net/http/httptest"
	"net/url"
	"testing"

	"krow/internal/krow/model"
)

// The way this was reported: a job following a branch could be run, but "Turn into a scheduled job"
// answered that its revision looked like a branch and should be pinned.
func TestABranchFollowingJobCanBeGivenASchedule(t *testing.T) {
	st := scopedStore(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace = "follows-main", "krow-jobs"
	d.Spec.Code = model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
		URL: "https://github.com/acme/infra.git", RefKind: model.GitRefBranch,
		Revision: "main", Entrypoint: "site.yml",
	}}
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	s := &Server{Logger: slog.New(slog.DiscardHandler), Defs: st, Applier: &recordingApplier{}}

	r := postForm("/jobs/"+created.UID+"/schedule", url.Values{"cron": {"0 3 * * *"}, "timeZone": {"UTC"}})
	r.SetPathValue("id", created.UID)
	s.setSchedule(httptest.NewRecorder(), r)

	got, err := st.Get(t.Context(), created.UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Schedule == nil || got.Spec.Schedule.Cron != "0 3 * * *" {
		t.Errorf("the schedule was not saved: %+v", got.Spec.Schedule)
	}
}
