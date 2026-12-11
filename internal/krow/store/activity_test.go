package store

import (
	"testing"
	"time"

	"krow/internal/krow/model"
)

// The stream comes back newest first, filtered by who and by kind, a page at a time with nothing
// skipped or repeated across pages.
func TestTheActivityStreamPagesNewestFirstAndFilters(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	base := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	for i, a := range []model.Activity{
		{Actor: "ana", Action: "POST /jobs", Kind: "template", Object: "one"},
		{Actor: "bob", Action: "POST /credentials", Kind: "credential", Object: "key"},
		{Actor: "ana", Action: "POST /jobs/{name}/launch", Kind: "template", Object: "one"},
	} {
		a.At = base.Add(time.Duration(i) * time.Minute)
		a.Path, a.Status = "/x", 303
		if err := s.RecordActivity(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	all, next, err := s.ListActivity(ctx, model.ActivityQuery{Limit: 2})
	if err != nil || len(all) != 2 || next == "" || all[0].Action != "POST /jobs/{name}/launch" {
		t.Fatalf("first page = %+v, next %q, %v", all, next, err)
	}
	rest, next, err := s.ListActivity(ctx, model.ActivityQuery{Limit: 2, Cursor: next})
	if err != nil || len(rest) != 1 || next != "" || rest[0].Object != "one" || rest[0].Action != "POST /jobs" {
		t.Fatalf("second page = %+v, next %q, %v", rest, next, err)
	}
	if bob, _, _ := s.ListActivity(ctx, model.ActivityQuery{Actor: "bob"}); len(bob) != 1 || bob[0].Kind != "credential" {
		t.Errorf("actor filter = %+v", bob)
	}
	if tpl, _, _ := s.ListActivity(ctx, model.ActivityQuery{Kind: "template"}); len(tpl) != 2 {
		t.Errorf("kind filter = %d entries, want 2", len(tpl))
	}
}

// Labels live on the envelope: set without a new generation, kept across a spec update, read back by
// Get and by List.
func TestLabelsSurviveAnUpdateAndNeverTouchTheSpec(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace = "nightly-report", "krow-jobs"
	created, err := s.Create(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTags(ctx, created.UID, []string{"finance", "nightly"}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx, created.UID, model.AllOrganisations())
	if got.Generation != created.Generation || len(got.Tags) != 2 || got.Tags[0] != "finance" {
		t.Fatalf("after SetTags: generation %d (was %d), tags %v", got.Generation, created.Generation, got.Tags)
	}
	spec := got.Spec
	spec.Description = "edited"
	if _, err := s.Update(ctx, created.UID, spec, got.Generation); err != nil {
		t.Fatal(err)
	}
	list, _ := s.List(ctx, "", model.AllOrganisations())
	if len(list) != 1 || len(list[0].Tags) != 2 {
		t.Errorf("a spec update lost the labels, or List does not read them: %v", list)
	}
}

// Audit PERF-7: the retention pass prunes the Activity Stream by age, and only by age.
func TestPruneActivityDeletesOnlyWhatIsOlderThanTheCutoff(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC()
	for _, age := range []time.Duration{400 * 24 * time.Hour, 366 * 24 * time.Hour, 10 * 24 * time.Hour, 0} {
		if err := s.RecordActivity(ctx, model.Activity{
			At: now.Add(-age), Actor: "ada", Action: "POST /jobs/{name}/launch", Kind: "template",
			Object: "nightly", Path: "/jobs/nightly/launch", Status: 303,
		}); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	n, err := s.PruneActivity(ctx, now.Add(-365*24*time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("pruned %d (%v), want the 2 entries older than a year", n, err)
	}
	left, _, err := s.ListActivity(ctx, model.ActivityQuery{Limit: 10})
	if err != nil || len(left) != 2 {
		t.Fatalf("left %d entries (%v), want 2", len(left), err)
	}
}
