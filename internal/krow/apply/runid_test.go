package apply

import (
	"strings"
	"testing"
	"time"

	"krow/internal/krow/model"
)

// TestRunIDFitsTheJobNameBudget is the other half of the arithmetic in
// model.MaxDefinitionNameLength, and it lives here because this package chooses the suffix.
//
// An on-demand Job is named "krow-<definition>-<run id>" and the whole thing has to fit in 63
// characters, because the pods it creates carry it in their job-name label. Ten characters
// were taken before, which for a maximum-length definition name overflowed by exactly one —
// so launching a job whose name happened to be long enough failed on the name, and on nothing
// the author had done wrong.
func TestRunIDFitsTheJobNameBudget(t *testing.T) {
	id := NewRunID(time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC))
	if len(id) != RunIDLength {
		t.Fatalf("run id %q is %d characters, want %d", id, len(id), RunIDLength)
	}
	if id != strings.ToLower(id) {
		t.Errorf("run id %q must be lowercase: it becomes part of a DNS label", id)
	}

	// 63 because the Job name becomes the value of the job-name label on the pod it creates,
	// and a label value is capped there. The pod's own name is a DNS subdomain with a
	// 253-character budget, so it is not what binds.
	name := model.EmittedNamePrefix + strings.Repeat("a", model.MaxDefinitionNameLength) + "-" + id
	if len(name) > 63 {
		t.Errorf("Job name %q is %d characters, over the 63-character label limit", name, len(name))
	}
}

// TestRunIDsDifferWithinTheSameMillisecond: the suffix exists to separate two launches, so
// taking it from the ULID's timestamp half would defeat it exactly in the case it is for.
func TestRunIDsDifferWithinTheSameMillisecond(t *testing.T) {
	at := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	seen := map[string]bool{}
	for range 100 {
		id := NewRunID(at)
		if seen[id] {
			t.Fatalf("run id %q repeated for the same instant; the suffix is not the random half", id)
		}
		seen[id] = true
	}
}
