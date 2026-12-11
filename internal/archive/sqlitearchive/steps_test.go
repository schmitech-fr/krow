package sqlitearchive_test

import (
	"reflect"
	"testing"
	"time"

	"krow/internal/archive"
)

// The pipeline view reads each step's state, exit code and times back from the archive. A column
// dropped on the way in reads back as a tile with no duration — or, for the exit code, as a failed
// step with nothing saying how — so the round trip is pinned field by field.
func TestStepsSurviveARoundTripThroughTheStore(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	zero, failed := int32(0), int32(128)
	e := execution("01STEPS", "pod-steps", now, archive.PhaseFailed)
	e.Steps = []archive.Step{
		{Container: "git-clone", IsInit: true, State: archive.StepFailed, ExitCode: &failed, Reason: "Error",
			StartedAt: at(time.Second), FinishedAt: at(3 * time.Second)},
		{Container: "deps", IsInit: true, State: archive.StepSkipped},
		{Container: "main", State: archive.StepSkipped},
	}
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, err := s.Get(ctx, e.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !reflect.DeepEqual(got.Steps, e.Steps) {
		t.Fatalf("steps read back as\n%+v\nwant\n%+v", got.Steps, e.Steps)
	}

	// A redelivery rewrites the same rows rather than adding to them — a blocked pod's provisional
	// row is overwritten by its real outcome — and one that carries no steps leaves them standing.
	e.Steps[0] = archive.Step{Container: "git-clone", IsInit: true, State: archive.StepSucceeded, ExitCode: &zero}
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("redeliver: %v", err)
	}
	again := e
	again.Steps = nil
	if err := s.Put(ctx, again); err != nil {
		t.Fatalf("redeliver without steps: %v", err)
	}
	got, err = s.Get(ctx, e.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Steps) != 3 || got.Steps[0].State != archive.StepSucceeded {
		t.Fatalf("after redelivery: %+v, want three steps, the clone succeeded", got.Steps)
	}

	// Retention deletes the steps with the row: an orphan keyed on a deleted id is unreachable.
	if _, err := s.DeleteExecutionsBefore(ctx, now.Add(time.Hour)); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.Get(ctx, e.ID); err == nil {
		t.Fatal("the execution survived retention")
	}
}
