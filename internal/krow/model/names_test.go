package model

import (
	"strings"
	"testing"
)

// The name budget, tested because it is arithmetic that used to be wrong by one and the
// consequence landed a step away from the cause.
//
// A definition name becomes three Kubernetes names, each with its own limit. The tightest is
// the CronJob's: the apiserver caps it at 52 characters rather than the usual 63, because the
// CronJob controller appends "-<unix-minutes>" to produce each occurrence's Job name and that
// result must still fit in a 63-character label.
//
// MaxDefinitionNameLength was 48, which makes "krow-" + 48 = 53. Such a definition validated,
// saved, and then failed at apply time with a message about a limit the author had never
// heard of — the error arriving after the form that caused it, from a component that did not
// know which field to blame.

// TestMaxDefinitionNameFitsEveryEmittedName is the arithmetic, asserted rather than trusted.
func TestMaxDefinitionNameFitsEveryEmittedName(t *testing.T) {
	longest := strings.Repeat("a", MaxDefinitionNameLength)

	if err := ValidateName(longest, "krow-jobs"); err != nil {
		t.Fatalf("a name of exactly the maximum length must be accepted: %v", err)
	}

	cronJob := EmittedNamePrefix + longest
	if len(cronJob) > MaxCronJobNameLength {
		t.Errorf("CronJob name %q is %d characters, over the apiserver's %d-character limit",
			cronJob, len(cronJob), MaxCronJobNameLength)
	}

	// The occurrence Job the CronJob controller derives from it. The suffix is the schedule
	// time in Unix minutes: ten digits until well past any date this will run on, so ten
	// plus the separator.
	//
	// 63 rather than 253 because a Job name becomes the value of the job-name label on every
	// pod it creates, and a label value is capped at 63. The pods themselves are named as DNS
	// subdomains and have the 253-character budget, so they are not the binding constraint —
	// which is exactly why the CronJob's own 52 is.
	occurrence := cronJob + "-" + strings.Repeat("9", 10)
	if len(occurrence) > 63 {
		t.Errorf("occurrence Job name %q is %d characters, over the 63-character label limit",
			occurrence, len(occurrence))
	}
}

// TestOneCharacterOverIsRefusedWithAnActionableMessage: the refusal has to explain itself,
// because "at most 47 characters" invites the reasonable question "why 47".
func TestOneCharacterOverIsRefusedWithAnActionableMessage(t *testing.T) {
	tooLong := strings.Repeat("a", MaxDefinitionNameLength+1)

	err := ValidateName(tooLong, "krow-jobs")
	if err == nil {
		t.Fatalf("a name of %d characters must be refused", len(tooLong))
	}
	var ve *ValidationError
	if !asValidationError(err, &ve) {
		t.Fatalf("expected a ValidationError, got %T", err)
	}
	msg := ve.For("name")
	if msg == "" {
		t.Fatalf("the error must be reported against the name field: %v", ve.Errors)
	}
	// It must name the object and the real limit, so the reader can act without reading
	// Kubernetes source.
	for _, want := range []string{"CronJob", "52"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q should mention %q", msg, want)
		}
	}
}

func asValidationError(err error, target **ValidationError) bool {
	ve, ok := err.(*ValidationError)
	if ok {
		*target = ve
	}
	return ok
}
