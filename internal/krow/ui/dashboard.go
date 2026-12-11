package ui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// The overview screen: what the fleet did, and whether the product can be trusted to have
// recorded it.
//
// Two rules shape every number on this page, and both come from the same place — a dashboard
// is the screen people stop reading carefully, so it must not be the screen that flatters.
//
//  1. **Every figure carries its window.** "94%" is meaningless and "94% over 7 days, 312
//     runs" is actionable. A rate computed from four runs is displayed with the four.
//  2. **Doubt is never rendered as a fact.** `Unknown` executions are shown as their own
//     colour rather than folded into failures, an unarchived window says so instead of
//     showing zero, and a success rate over an empty window is "—" and not 100%.
//
// The charts are plain elements sized in percent by an inline style, computed here. No client
// library and no SVG: the product has to work in an air-gapped cluster, a chart that silently
// fails to draw is worse than a table, and percentage heights inside a flex row are responsive
// for free — an SVG viewBox would need a second set of breakpoints to stay legible.

// DashboardWindow is one of the offered ranges. A closed set, because each one implies a
// bucket width and a label format, and an arbitrary range would mean a chart with 4000
// columns.
type DashboardWindow struct {
	// Key is the query value (`?window=`), and the only thing read off the request.
	Key string
	// Label is what the switcher shows.
	Label string
	// Span is how far back the window reaches.
	Span time.Duration
	// Step is the bucket width. Chosen so a window is 24 to 30 columns: enough for a shape,
	// few enough that every bar is wider than its gap on a phone.
	Step time.Duration
	// TimeFormat labels the axis.
	TimeFormat string
}

// dashboardWindows is the offered set, first entry the default.
var dashboardWindows = []DashboardWindow{
	{Key: "24h", Label: "24 hours", Span: 24 * time.Hour, Step: time.Hour, TimeFormat: "15:04"},
	{Key: "7d", Label: "7 days", Span: 7 * 24 * time.Hour, Step: 6 * time.Hour, TimeFormat: "Jan 2 15:04"},
	{Key: "30d", Label: "30 days", Span: 30 * 24 * time.Hour, Step: 24 * time.Hour, TimeFormat: "Jan 2"},
}

// windowFor resolves the query value, falling back to the default rather than erroring: a
// dashboard reached from a stale bookmark should draw, not 400.
func windowFor(key string) DashboardWindow {
	for _, w := range dashboardWindows {
		if w.Key == key {
			return w
		}
	}
	return dashboardWindows[0]
}

// DashboardView is everything the overview renders.
type DashboardView struct {
	Window  DashboardWindow
	Windows []DashboardWindow

	// Tiles are the headline figures, in reading order.
	Tiles []Tile
	// Chart is the runs-over-time column chart.
	Chart Chart
	// Attention lists definitions with something wrong, worst first. Empty is the good case
	// and is rendered as such rather than as a blank panel.
	Attention []AttentionRow
	// Slowest ranks by p95 within the window.
	Slowest []DurationRow
	// Capture is the archive reporting on its own gaps.
	Capture []CaptureRow
	// Failures is the most recent handful, because "what broke" is the question this page is
	// usually opened to answer.
	Failures []ExecutionRow

	// Recording describes the archiving watcher. Every other number on this page is only as
	// true as this one, which is why it is stated rather than assumed.
	Recording Recording
	// Storage is the archive's footprint.
	Storage Storage

	// DefinitionCount is the denominator for "N of M definitions need attention".
	DefinitionCount int
}

// Tile is one headline figure.
type Tile struct {
	Label string
	Value string
	// Sub is the context that makes Value mean something: the denominator, the window, the
	// comparison. A tile without one is a number without a unit.
	Sub string
	// Class tints the tile: "ok", "fail", "warn", or empty for neutral.
	Class string
	// Href makes the tile a link to the screen that explains it. Empty for tiles with no
	// natural drill-down.
	Href string
}

// Chart is a stacked column chart, pre-measured so the template contains no arithmetic.
//
// Geometry is computed in Go rather than in the template on purpose: a templ file doing
// coordinate maths is a file where an off-by-one is invisible, and this way the shape is
// testable without rendering HTML.
type Chart struct {
	// Columns in chronological order.
	Columns []Column
	// Max is the tallest column, the value the y-axis is scaled to.
	Max int64
	// Empty is true when nothing ran in the window. The chart then renders a sentence
	// instead of an axis with no bars, because an empty chart reads as a broken chart.
	Empty bool
	// Ticks label the x-axis: a handful of columns, not all of them.
	Ticks []Tick
}

// Column is one bucket, already expressed as percentages of Max so the SVG needs no scaling.
type Column struct {
	// OKPct, FailPct and UnknownPct are heights in percent of the chart area, summing to at
	// most 100.
	OKPct      float64
	FailPct    float64
	UnknownPct float64
	// Title is the hover text: the bucket's own numbers, so a bar is readable without a
	// legend or a tooltip library.
	Title string
	// Label is the bucket start, for the axis.
	Label string
}

// Tick is one x-axis label and the column it sits under.
type Tick struct {
	Index int
	Label string
}

// AttentionRow is a definition with something wrong. One row per problem cause, so a
// definition failing *and* suspended appears once with both reasons.
type AttentionRow struct {
	ID          string
	DisplayName string
	Name        string
	// Reason is the sentence, not a code: "3 of 8 runs failed" beats "FAILING".
	Reason string
	// Short is the badge the modern skin draws, with Reason as its tooltip: "3/8 failed", "no run".
	Short string
	Class string
	// SuccessPct is the bar width, 0-100. Negative means "no runs in the window", which is
	// drawn as an absent bar rather than as an empty one.
	SuccessPct float64
	Runs       string
	LastWhen   string
}

// DurationRow is one bar in the slowest-jobs panel.
type DurationRow struct {
	ID          string
	Name        string
	DisplayName string
	P95         string
	Median      string
	// WidthPct is relative to the slowest in the list, so the panel is a comparison and not
	// an absolute scale nobody can read.
	WidthPct float64
}

// CaptureRow is one log-capture outcome.
type CaptureRow struct {
	State string
	Class string
	Count string
	// Note explains what the state costs, because "missing" and "failed" are the two that
	// mean output nobody can recover and neither is self-explanatory.
	Note string
}

// Recording is the archiving watcher, as the dashboard states it.
type Recording struct {
	// OK is true when the watcher is observing. Everything else on the page is qualified by
	// this: an empty chart means "nothing ran" only if this is true.
	OK bool
	// State is the word: recording, starting, stopped, unknown.
	State string
	Class string
	// Note is the consequence in a sentence, shown whenever OK is false.
	Note string
	// Archived and Failures are counts since this process started — not since the window,
	// which is why they are labelled that way on screen.
	Archived string
	Failures string
}

// Storage is the archive's footprint on disk.
type Storage struct {
	Bytes string
	Days  string
	// Oldest is the earliest day still retained, which is the only honest answer to "how far
	// back can I read logs".
	Oldest string
	// Note says whether anything is pruning, and it is *inferred from the shard index* rather
	// than read from configuration — because the configuration is not here. Retention runs as
	// a CronJob with its own window, so krow cannot report what that window is; what it can
	// see is whether days have ever been dropped and how far back the retained ones go. That
	// is evidence, and it stays true if someone disables the CronJob.
	Note string
	// NoteClass tints it: "warn" when the evidence says nothing is pruning.
	NoteClass string
}

// ---------------------------------------------------------------------------

// NewChart measures the buckets into an SVG-ready shape.
func NewChart(buckets []archive.TimeBucket, format string) Chart {
	c := Chart{Empty: true}
	for _, b := range buckets {
		if t := b.Total(); t > c.Max {
			c.Max = t
		}
	}
	if c.Max > 0 {
		c.Empty = false
	}

	for _, b := range buckets {
		col := Column{Label: b.Start.Format(format)}
		if c.Max > 0 {
			// Scaled against Max, so the tallest column is full height and the rest are
			// legible next to it. A fixed scale would flatten every chart on a quiet install
			// into a row of invisible slivers.
			col.OKPct = visible(b.Succeeded, c.Max)
			col.FailPct = visible(b.Failed, c.Max)
			col.UnknownPct = visible(b.Unknown, c.Max)
		}
		col.Title = bucketTitle(b, format)
		c.Columns = append(c.Columns, col)
	}

	// About six labels, whatever the column count: one per column is unreadable on a phone
	// and unreadable on a monitor for different reasons.
	if n := len(c.Columns); n > 0 {
		every := max(n/6, 1)
		for i := range c.Columns {
			if i%every == 0 || i == n-1 {
				c.Ticks = append(c.Ticks, Tick{Index: i, Label: c.Columns[i].Label})
			}
		}
	}
	return c
}

// visible scales a count against the chart's peak, with a floor.
//
// The floor is the point. One failure in a bucket of six hundred successes is 0.17% of the
// column — which rounds to nothing and disappears, and it is precisely the thing the reader
// needed to see. So a non-zero count is never drawn as zero height; the exact numbers are on
// the column's title, so the distortion costs nothing and the omission would cost the page its
// purpose.
const minVisiblePct = 2.0

func visible(n, max int64) float64 {
	if n <= 0 || max <= 0 {
		return 0
	}
	pct := 100 * float64(n) / float64(max)
	if pct < minVisiblePct {
		return minVisiblePct
	}
	return pct
}

// segHeight and segWidth are the inline geometry the stylesheet cannot express, because the
// value is data. Both are formatted with an explicit precision rather than %v: templ
// sanitises style attributes, and a float printed in exponent notation would be dropped.
func segHeight(pct float64) string { return fmt.Sprintf("height:%.2f%%", clampPct(pct)) }

func segWidth(pct float64) string { return fmt.Sprintf("width:%.2f%%", clampPct(pct)) }

func clampPct(pct float64) float64 {
	switch {
	case pct < 0:
		return 0
	case pct > 100:
		return 100
	default:
		return pct
	}
}

func bucketTitle(b archive.TimeBucket, format string) string {
	if b.Total() == 0 {
		return b.Start.Format(format) + " — nothing ran"
	}
	parts := []string{fmt.Sprintf("%d run", b.Total())}
	if b.Total() != 1 {
		parts[0] += "s"
	}
	if b.Succeeded > 0 {
		parts = append(parts, fmt.Sprintf("%d succeeded", b.Succeeded))
	}
	if b.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", b.Failed))
	}
	if b.Unknown > 0 {
		parts = append(parts, fmt.Sprintf("%d unknown", b.Unknown))
	}
	return b.Start.Format(format) + " — " + strings.Join(parts, ", ")
}

// NewTiles builds the headline figures from the window's totals.
func NewTiles(w DashboardWindow, t archive.ExecutionStats, defs []model.Definition) []Tile {
	var scheduled, suspended int
	for _, d := range defs {
		if d.Spec.Schedule != nil {
			scheduled++
		}
		if d.Spec.Suspend {
			suspended++
		}
	}

	success := Tile{Label: "Success rate", Value: "—", Sub: "no runs in this window"}
	if t.Total > 0 {
		pct := 100 * float64(t.Succeeded) / float64(t.Total)
		success.Value = fmt.Sprintf("%.0f%%", pct)
		// The denominator, always. A rate is a claim about a sample and the sample size is
		// what tells the reader whether to act on it.
		success.Sub = fmt.Sprintf("%d of %d runs succeeded", t.Succeeded, t.Total)
		switch {
		case pct >= 99:
			success.Class = "ok"
		case pct >= 90:
			success.Class = "warn"
		default:
			success.Class = "fail"
		}
	}

	failed := Tile{Label: "Failed", Value: fmt.Sprintf("%d", t.Failed), Sub: "in " + w.Label}
	if t.Failed > 0 {
		failed.Class = "fail"
		failed.Href = "/executions"
		failed.Sub = "in " + w.Label + " — see Jobs"
	}

	unknown := Tile{Label: "Unknown outcome", Value: fmt.Sprintf("%d", t.Unknown),
		// Spelled out because it is the archive admitting a gap, and a reader who assumes it
		// means "failed" will chase a bug that is not there.
		Sub: "the archive could not tell whether these ran"}
	if t.Unknown > 0 {
		unknown.Class = "warn"
	}

	runs := Tile{Label: "Runs", Value: fmt.Sprintf("%d", t.Total), Sub: "in " + w.Label}
	if t.Total > 0 {
		perDay := float64(t.Total) / (float64(w.Span) / float64(24*time.Hour))
		runs.Sub = fmt.Sprintf("in %s — about %.0f a day", w.Label, perDay)
	}

	duration := Tile{Label: "Median duration", Value: shortDuration(t.MedianDuration),
		Sub: "p95 " + shortDuration(t.P95Duration)}

	jobs := Tile{Label: "Templates", Value: fmt.Sprintf("%d", len(defs)), Href: "/jobs",
		Sub: fmt.Sprintf("%d scheduled, %d disabled", scheduled, suspended)}
	if suspended > 0 {
		jobs.Class = "warn"
	}

	return []Tile{success, failed, unknown, runs, duration, jobs}
}

// NewAttention ranks definitions by what is wrong with them.
//
// Ordering is by severity of cause and then by failure count, not by success rate: a
// definition with one run and one failure is 0% and is less urgent than one that has failed
// nine times out of forty. Sorting by rate alone puts noise at the top of the page.
func NewAttention(defs []model.Definition, stats map[string]archive.ExecutionStats,
	latest map[string]archive.Execution, warnings map[string][]string, window string) []AttentionRow {

	var out []AttentionRow
	for _, d := range defs {
		st := stats[d.UID]
		row := AttentionRow{
			ID: d.UID, Name: d.Name,
			DisplayName: firstNonEmpty(d.Spec.DisplayName, d.Name),
			SuccessPct:  -1,
			Runs:        fmt.Sprintf("%d", st.Total),
			LastWhen:    "never",
		}
		if last, ok := latest[d.UID]; ok {
			row.LastWhen = relative(last.CreatedAt)
		}
		if st.Total > 0 {
			row.SuccessPct = 100 * float64(st.Succeeded) / float64(st.Total)
		}

		// One row per definition, cause chosen by severity. A definition that is both
		// misconfigured and failing is reported as misconfigured, because that is the thing
		// to fix first and two rows for one job is how a list becomes noise.
		switch {
		case len(warnings[d.UID]) > 0:
			row.Reason = strings.Join(warnings[d.UID], "; ")
			row.Short = row.Reason
			row.Class = "fail"
		case st.Failed > 0:
			row.Reason = fmt.Sprintf("%d of %d runs failed in %s", st.Failed, st.Total, window)
			row.Short = fmt.Sprintf("%d/%d failed", st.Failed, st.Total)
			row.Class = "fail"
		case st.Unknown > 0:
			row.Reason = fmt.Sprintf("%d runs with an unknown outcome in %s", st.Unknown, window)
			row.Short = fmt.Sprintf("%d unknown", st.Unknown)
			row.Class = "warn"
		case d.Spec.Suspend:
			row.Reason = "disabled — the CronJob exists and will not fire"
			row.Short = "disabled"
			row.Class = "warn"
		case st.Total == 0 && d.Spec.Schedule != nil:
			// The quiet failure this panel exists for: a scheduled job that has produced
			// nothing looks identical to a healthy one on the definitions list.
			row.Reason = "scheduled but nothing ran in " + window
			row.Short = "no run"
			row.Class = "warn"
		default:
			continue
		}
		out = append(out, row)
	}

	slices.SortStableFunc(out, func(a, b AttentionRow) int {
		// fail before warn, then more failures first, then alphabetical so the order is
		// stable across refreshes — a list that reshuffles on reload cannot be scanned.
		if (a.Class == "fail") != (b.Class == "fail") {
			if a.Class == "fail" {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.SuccessPct, b.SuccessPct), strings.Compare(a.DisplayName, b.DisplayName))
	})
	return out
}

// NewSlowest ranks by p95 within the window, widest bar to the slowest.
func NewSlowest(defs []model.Definition, stats map[string]archive.ExecutionStats, limit int) []DurationRow {
	var out []DurationRow
	var slowest time.Duration
	for _, d := range defs {
		st := stats[d.UID]
		if st.P95Duration <= 0 {
			continue
		}
		if st.P95Duration > slowest {
			slowest = st.P95Duration
		}
		out = append(out, DurationRow{
			ID: d.UID, Name: d.Name, DisplayName: firstNonEmpty(d.Spec.DisplayName, d.Name),
			P95: shortDuration(st.P95Duration), Median: shortDuration(st.MedianDuration),
			WidthPct: float64(st.P95Duration),
		})
	}
	slices.SortStableFunc(out, func(a, b DurationRow) int { return cmp.Compare(b.WidthPct, a.WidthPct) })
	if len(out) > limit {
		out = out[:limit]
	}
	// Relative to the slowest, so the panel compares jobs to each other. An absolute scale
	// makes every bar tiny as soon as one nightly batch takes an hour.
	for i := range out {
		out[i].WidthPct = 100 * out[i].WidthPct / float64(slowest)
	}
	return out
}

// captureNotes explains each log state in the terms that matter: recoverable or not.
var captureNotes = map[archive.LogState]string{
	archive.LogStateStored:    "captured and readable",
	archive.LogStateTruncated: "over the 32 MiB cap — head and tail kept",
	archive.LogStateExpired:   "retention dropped the shard; the run is still recorded",
	archive.LogStateMissing:   "the pod was collected before its output could be read — unrecoverable",
	archive.LogStateFailed:    "the capture itself broke; the reason is on the run",
	archive.LogStateNone:      "no container ever started, so there was nothing to capture",
}

// NewCapture orders the states worst first: this panel is read to find losses, and the
// interesting rows are the ones that mean output is gone.
func NewCapture(counts map[archive.LogState]int64) []CaptureRow {
	order := []archive.LogState{
		archive.LogStateFailed, archive.LogStateMissing, archive.LogStateExpired,
		archive.LogStateTruncated, archive.LogStateStored, archive.LogStateNone,
	}
	var out []CaptureRow
	for _, st := range order {
		n, present := counts[st]
		if !present {
			continue
		}
		out = append(out, CaptureRow{
			State: string(st), Class: logClass(st),
			Count: fmt.Sprintf("%d", n), Note: captureNotes[st],
		})
	}
	return out
}

// unprunedDaysBeforeWarning is how much history may accumulate with nothing ever dropped
// before the screen says so.
//
// Deliberately well past any plausible retention window. The chart's default is 30 days, so
// 45 leaves room for a longer one, for an install younger than its own window, and for the
// gap between a shard ageing out and the next nightly pass — while still catching the case
// this exists for: a CronJob that was never installed, or was disabled and forgotten.
const unprunedDaysBeforeWarning = 45

// NewStorage summarises the shard index.
func NewStorage(shards []archive.Shard) Storage {
	s := Storage{Bytes: "0 B", Days: "0", Oldest: "—"}
	var bytes int64
	var days, dropped int
	oldest, newest := "", ""
	for _, sh := range shards {
		if sh.State == archive.ShardDropped {
			// Counted, not skipped: a dropped shard is the only evidence krow has that
			// something is pruning. Its bytes are gone and must not be added, or the figure
			// would never fall when retention runs.
			dropped++
			continue
		}
		bytes += sh.Bytes
		days++
		if oldest == "" || sh.Day < oldest {
			oldest = sh.Day
		}
		if sh.Day > newest {
			newest = sh.Day
		}
	}
	s.Bytes = humanBytes(bytes)
	s.Days = fmt.Sprintf("%d", days)
	if oldest != "" {
		s.Oldest = oldest
	}

	switch {
	case dropped > 0:
		// Something is pruning. Phrased as the observation rather than as a claim about the
		// configuration, which krow cannot see: retention runs as a CronJob with its own
		// window, and this process is never told what it is.
		s.Note = fmt.Sprintf("Retention is running: %d earlier day(s) have been dropped. "+
			"Their runs are still in the history and report their logs as expired.", dropped)
	case days > unprunedDaysBeforeWarning && spanDays(oldest, newest) > unprunedDaysBeforeWarning:
		// The case worth a warning: a long history with nothing ever dropped, which is what a
		// missing or disabled retention CronJob looks like from in here. Said before the
		// volume fills, because the first symptom otherwise is capture failing with no reason
		// attached.
		s.NoteClass = "warn"
		s.Note = fmt.Sprintf("%d days of logs and nothing has ever been pruned. Retention is a "+
			"CronJob the chart installs (retention.enabled); if it is not running, this volume "+
			"grows until it is full and log capture starts failing.", days)
	}
	return s
}

// spanDays is the distance between two shard days, parsed rather than counted: the index may
// have gaps, and "45 rows" is not the same claim as "45 days of history".
func spanDays(oldest, newest string) int {
	from, err := time.Parse(time.DateOnly, oldest)
	if err != nil {
		return 0
	}
	to, err := time.Parse(time.DateOnly, newest)
	if err != nil {
		return 0
	}
	return int(to.Sub(from).Hours() / 24)
}
