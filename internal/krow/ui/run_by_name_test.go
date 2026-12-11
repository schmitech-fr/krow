package ui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/archive/sqlitearchive"
	"krow/internal/krow/model"
	"krow/internal/sqlitex"
	"krow/schema"
)

// A run's page is addressed by its Job's name — an id redirects there — and a name is resolved through
// List, which is shallow: no parameters, no options, no dependencies, no host results. So the page every
// link leads to showed "No play recap" for a play whose recap was archived, and nothing under Parameters
// used. Through the real store, because the shallow List is the real store's and a fake would hide it.
func TestARunReadByItsJobNameShowsWhatWasArchivedWithIt(t *testing.T) {
	s, st, _ := templateServer(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Spec.Runtime.Ref = "ansible-2.21"
	d.Name, d.Namespace, d.Organisation = "update-fleet", testNamespace, "acme"
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	dir := t.TempDir()
	db, err := sqlitex.Open(context.Background(), filepath.Join(dir, "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := sqlitex.Migrate(context.Background(), db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatal(err)
	}
	arc := sqlitearchive.New(db, dir)
	t.Cleanup(func() { arc.Close() })

	now := time.Date(2026, 11, 24, 2, 0, 0, 0, time.UTC)
	zero := int32(0)
	e := archive.Execution{
		ID: "01RECAP", SourceKind: archive.SourceKindDefinition, SourceKey: created.UID, SourceName: "update-fleet",
		Namespace: testNamespace, WorkloadKind: "CronJob", WorkloadName: "krow-update-fleet",
		JobName: "krow-update-fleet-29924760", PodName: "krow-update-fleet-29924760-lz5c8", PodUID: "pod-1",
		Trigger: archive.TriggerScheduled, CreatedAt: now, Phase: archive.PhaseSucceeded, ExitCode: &zero,
		LogState: archive.LogStateNone, ArchivedAt: now,
		Parameters:  []archive.ExecutionParameter{{Name: "serial", Value: "3"}},
		HostResults: []archive.HostResult{{Host: "worker4.fleet.internal", OK: 17, Changed: 1, Skipped: 16}},
	}
	if err := arc.Put(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	s.Arc, s.Logs = arc, arc
	h := s.Guard(s.Routes())

	w := get(h, "/executions/krow-update-fleet-29924760")
	if w.Code != 200 {
		t.Fatalf("run page: %d", w.Code)
	}
	page := w.Body.String()
	if strings.Contains(page, "No play recap") || !strings.Contains(page, "worker4.fleet.internal") {
		t.Error("the page by Job name lost the archived recap: it says there is none")
	}
	if !strings.Contains(page, "serial") {
		t.Error("the page by Job name lost the parameters the run used")
	}
}
