// Package cronspec parses schedules exactly as the Kubernetes CronJob controller
// does, and computes upcoming run times for display.
//
// It exists as its own package for one reason: robfig/cron's default parser accepts
// an optional seconds field, and the CronJob controller does not. A UI built on the
// default parser previews schedules the apiserver then rejects, and the user finds
// out at save time — or worse, believes a job runs every 30 seconds when nothing
// accepted that expression. See docs/step0/06-failure-modes.md #11.
//
// Nothing here triggers anything. robfig/cron is used as a parser and an arithmetic
// library; there is no cron.Cron, no scheduler goroutine and no ticker in this
// codebase. Triggering is kube-controller-manager's job, and it keeps working when
// krow is not running.
package cronspec

import (
	"fmt"
	"time"

	"github.com/robfig/cron/v3"
)

// parser accepts precisely the Kubernetes syntax: five fields plus the @-descriptors.
// Constructed explicitly rather than using cron.ParseStandard so the field set is
// visible at the call site and cannot widen by dependency upgrade.
var parser = cron.NewParser(
	cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor,
)

// Schedule is a parsed expression bound to a location.
type Schedule struct {
	inner cron.Schedule
	loc   *time.Location
	expr  string
}

// Parse validates an expression and its time zone together.
//
// The zone matters more than it looks: CronJobSpec.timeZone is the authority, and a
// preview rendered in the product's zone disagrees with the cluster twice a year at
// DST boundaries. An empty zone means the controller-manager's zone, which is
// conventionally UTC — we say UTC rather than guessing the local one, because
// guessing would make the preview wrong on any machine that is not the cluster.
func Parse(expr, timeZone string) (Schedule, error) {
	if expr == "" {
		return Schedule{}, fmt.Errorf("cron expression is empty")
	}
	loc := time.UTC
	if timeZone != "" {
		var err error
		loc, err = time.LoadLocation(timeZone)
		if err != nil {
			return Schedule{}, fmt.Errorf("load time zone %q: %w", timeZone, err)
		}
	}
	inner, err := parser.Parse(expr)
	if err != nil {
		return Schedule{}, fmt.Errorf("parse cron %q: %w", expr, err)
	}
	return Schedule{inner: inner, loc: loc, expr: expr}, nil
}

// ValidateTimeZone checks a zone name on its own, for the form field.
func ValidateTimeZone(timeZone string) error {
	if timeZone == "" {
		return nil
	}
	if _, err := time.LoadLocation(timeZone); err != nil {
		return fmt.Errorf("unknown time zone %q: use an IANA name such as Europe/Paris", timeZone)
	}
	return nil
}

// Next returns the next n run times after t, in the schedule's own location.
func (s Schedule) Next(t time.Time, n int) []time.Time {
	if s.inner == nil || n <= 0 {
		return nil
	}
	out := make([]time.Time, 0, n)
	cursor := t.In(s.loc)
	for range n {
		cursor = s.inner.Next(cursor)
		if cursor.IsZero() {
			break
		}
		out = append(out, cursor)
	}
	return out
}

// Location is the zone the preview must be rendered in.
func (s Schedule) Location() *time.Location { return s.loc }

// Describe renders the interval between the next two runs, which is the one thing
// people actually want confirmed: "did I write every 5 minutes or every 5 hours?"
func (s Schedule) Describe(now time.Time) string {
	runs := s.Next(now, 2)
	if len(runs) < 2 {
		return ""
	}
	gap := runs[1].Sub(runs[0])
	// "about", because the gap between two consecutive runs is not the period for
	// anything irregular: "0 3 * * 1-5" gives 24h on a Tuesday and 72h on a Friday.
	switch {
	case gap < time.Minute:
		return fmt.Sprintf("about every %ds", int(gap.Seconds()))
	case gap < time.Hour:
		return fmt.Sprintf("about every %dm", int(gap.Minutes()))
	case gap < 24*time.Hour:
		return fmt.Sprintf("about every %dh", int(gap.Hours()))
	case gap < 48*time.Hour:
		return "about every day"
	case gap < 32*24*time.Hour:
		return fmt.Sprintf("about every %d days", int(gap.Hours()/24))
	default:
		return "less than monthly"
	}
}
