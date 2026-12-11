package cronspec

import (
	"strings"
	"testing"
	"time"
)

// This package existed to fix one bug and had no test proving it stayed fixed.
//
// robfig/cron's default parser accepts an optional seconds field; the Kubernetes CronJob controller
// does not. Built on the default parser, the form previews schedules the apiserver then rejects —
// or worse, tells somebody their job runs every thirty seconds when nothing ever accepted that
// expression. See docs/step0/06-failure-modes.md #11.
//
// The field set is the thing to protect: it is one dependency upgrade away from widening silently,
// and a wider parser fails nothing until a user types six fields.

// The bug, stated as a test. Six fields must be refused however plausible they look.
func TestSixFieldsAreRefusedBecauseKubernetesRefusesThem(t *testing.T) {
	for _, expr := range []string{
		"*/30 * * * * *", // "every 30 seconds", the one people try
		"0 0 3 * * *",
		"15 30 2 * * 1-5",
	} {
		if _, err := Parse(expr, "UTC"); err == nil {
			t.Errorf("Parse(%q) was accepted; the CronJob controller takes five fields, so the "+
				"preview would show run times the apiserver then refuses", expr)
		}
	}
}

func TestTheFiveFieldFormsKubernetesAcceptsAreAccepted(t *testing.T) {
	for _, expr := range []string{
		"* * * * *",
		"0 3 * * *",
		"*/15 * * * *",
		"0 3 * * 1-5",
		"0 4 1 1 *",
		"@daily", "@hourly", "@weekly", "@monthly", "@yearly",
		"@every 1h30m",
	} {
		if _, err := Parse(expr, "UTC"); err != nil {
			t.Errorf("Parse(%q) was refused: %v", expr, err)
		}
	}
}

func TestAnEmptyExpressionIsRefusedByName(t *testing.T) {
	_, err := Parse("", "UTC")
	if err == nil {
		t.Fatal("an empty expression parsed")
	}
	if !strings.Contains(err.Error(), "empty") {
		t.Errorf("the error does not say what is wrong: %v", err)
	}
}

// The zone is the authority, and it is the half of this that is wrong only twice a year.
//
// CronJobSpec.timeZone is what the controller obeys. A preview rendered in the product's own zone
// agrees with the cluster for ten months and disagrees across a DST boundary — which is the kind of
// bug that gets found by a missed run at 2am on a Sunday in March.
func TestThePreviewIsRenderedInTheSchedulesOwnZone(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	s, err := Parse("0 3 * * *", "Europe/Paris")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if s.Location().String() != "Europe/Paris" {
		t.Errorf("Location() = %s, want Europe/Paris", s.Location())
	}
	// Asked from a UTC instant, answered in Paris: 03:00 local, whatever the caller's clock.
	runs := s.Next(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC), 2)
	if len(runs) != 2 {
		t.Fatalf("want 2 upcoming runs, got %d", len(runs))
	}
	for _, at := range runs {
		if got := at.In(paris).Hour(); got != 3 {
			t.Errorf("run at %s is %02dh in Paris, want 03h", at, got)
		}
	}
	if !runs[0].Before(runs[1]) {
		t.Errorf("the two runs are not in order: %s then %s", runs[0], runs[1])
	}
}

// No zone means UTC, and deliberately not the machine's own: guessing the local zone makes the
// preview wrong on every machine that is not the cluster.
func TestAnAbsentZoneMeansUTCAndNotTheLocalOne(t *testing.T) {
	s, err := Parse("0 3 * * *", "")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if s.Location() != time.UTC {
		t.Errorf("Location() = %s, want UTC", s.Location())
	}
}

func TestAnUnknownZoneIsRefusedWithSomethingToTypeInstead(t *testing.T) {
	if _, err := Parse("0 3 * * *", "Mars/Olympus"); err == nil {
		t.Error("an unknown zone parsed")
	}
	err := ValidateTimeZone("Mars/Olympus")
	if err == nil {
		t.Fatal("ValidateTimeZone accepted an unknown zone")
	}
	// A refusal names the field, the reason and the fix — an offset is the wrong answer here and
	// the message has to say what the right shape is.
	if !strings.Contains(err.Error(), "IANA") {
		t.Errorf("the message does not say what a valid zone looks like: %v", err)
	}
	if err := ValidateTimeZone(""); err != nil {
		t.Errorf("an empty zone is the ordinary case and must be accepted: %v", err)
	}
	if err := ValidateTimeZone("Europe/Paris"); err != nil {
		t.Errorf("a real zone was refused: %v", err)
	}
}

// Describe answers the one question people actually have — "did I write every 5 minutes or every 5
// hours?" — so its job is to be unmistakable rather than precise.
func TestDescribeNamesTheIntervalPeopleAreCheckingFor(t *testing.T) {
	now := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ expr, want string }{
		{"*/5 * * * *", "about every 5m"},
		{"0 * * * *", "about every 1h"},
		{"0 */6 * * *", "about every 6h"},
		{"0 3 * * *", "about every day"},
		// 30 and not 31: from 2 August the next two runs are 1 September and 1 October, and
		// September has thirty days. Which is the whole reason the word "about" is there — this
		// figure is the gap between the next two runs, never a period.
		{"0 3 1 * *", "about every 30 days"},
	} {
		s, err := Parse(tc.expr, "UTC")
		if err != nil {
			t.Fatalf("parse %q: %v", tc.expr, err)
		}
		if got := s.Describe(now); got != tc.want {
			t.Errorf("Describe(%q) = %q, want %q", tc.expr, got, tc.want)
		}
	}
}

// "about", because the gap between two consecutive runs is not the period for anything irregular.
// A weekday schedule is 24h on a Tuesday and 72h on a Friday, and the word is what stops the screen
// from stating a falsehood.
func TestDescribeIsHonestlyApproximateForAnIrregularSchedule(t *testing.T) {
	s, err := Parse("0 3 * * 1-5", "UTC")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tuesday := s.Describe(time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC))
	friday := s.Describe(time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC))
	if tuesday == friday {
		t.Skipf("both days describe as %q; the approximation is not observable here", tuesday)
	}
	for _, d := range []string{tuesday, friday} {
		if !strings.HasPrefix(d, "about") {
			t.Errorf("%q does not hedge, but the interval is not constant", d)
		}
	}
}

// The zero Schedule must not panic. It is what a caller holds after Parse returned an error, and a
// handler that renders a preview before checking err is a plausible mistake.
func TestTheZeroScheduleProducesNothingRatherThanPanicking(t *testing.T) {
	var s Schedule
	if got := s.Next(time.Now(), 3); got != nil {
		t.Errorf("Next on a zero Schedule = %v, want nil", got)
	}
	if got := s.Describe(time.Now()); got != "" {
		t.Errorf("Describe on a zero Schedule = %q, want empty", got)
	}
}

func TestNextRefusesToCountBackwardsOrNowhere(t *testing.T) {
	s, err := Parse("* * * * *", "UTC")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := s.Next(time.Now(), 0); got != nil {
		t.Errorf("Next(_, 0) = %v, want nil", got)
	}
	if got := s.Next(time.Now(), -1); got != nil {
		t.Errorf("Next(_, -1) = %v, want nil", got)
	}
}
