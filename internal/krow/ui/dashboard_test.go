package ui

import (
	"context"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// The overview's judgement calls, tested as data rather than as HTML.
//
// Every case here is a way a dashboard can be *true and misleading*, which is the failure mode
// this screen has and a table does not: a rate with no denominator, a doubt rendered as a
// fact, a bar too small to see, an empty chart that reads as a broken one. None of them would
// fail a render test.

func bucket(start time.Time, ok, fail, unknown int64) archive.TimeBucket {
	return archive.TimeBucket{Start: start, Succeeded: ok, Failed: fail, Unknown: unknown}
}

// TestASingleFailureIsNeverDrawnAsNothing is the case that motivated the floor.
//
// One failure among six hundred successes is 0.17% of its column. Rounded honestly it is zero
// height, invisible, and it is the single most important pixel on the page.
func TestASingleFailureIsNeverDrawnAsNothing(t *testing.T) {
	at := time.Date(2026, 7, 26, 9, 0, 0, 0, time.UTC)
	c := NewChart([]archive.TimeBucket{bucket(at, 599, 1, 0)}, "15:04")

	if c.Empty {
		t.Fatal("a chart with 600 runs reported itself empty")
	}
	col := c.Columns[0]
	if col.FailPct <= 0 {
		t.Error("a bucket with one failure drew no failure segment at all")
	}
	if col.FailPct < minVisiblePct {
		t.Errorf("the failure segment is %.3f%% high, below the %.1f%% floor — it would be "+
			"invisible, and it is the reason someone opened this page", col.FailPct, minVisiblePct)
	}
	// The exact numbers still have to be reachable, or the floor becomes a lie about the ratio
	// with nothing to correct it.
	if !strings.Contains(col.Title, "1 failed") || !strings.Contains(col.Title, "599 succeeded") {
		t.Errorf("the column title does not carry the real counts: %q", col.Title)
	}
}

// TestAQuietBucketIsAColumnAndSaysSo: the zero-filled buckets exist so an outage does not read
// as ordinary spacing between bars. That only works if the empty column is distinguishable,
// which means it needs its own hover text.
func TestAQuietBucketIsAColumnAndSaysSo(t *testing.T) {
	at := time.Date(2026, 7, 26, 9, 0, 0, 0, time.UTC)
	c := NewChart([]archive.TimeBucket{
		bucket(at, 4, 0, 0),
		bucket(at.Add(time.Hour), 0, 0, 0),
		bucket(at.Add(2*time.Hour), 2, 0, 0),
	}, "15:04")

	if len(c.Columns) != 3 {
		t.Fatalf("got %d columns for 3 buckets", len(c.Columns))
	}
	quiet := c.Columns[1]
	if quiet.OKPct != 0 || quiet.FailPct != 0 || quiet.UnknownPct != 0 {
		t.Errorf("an empty bucket drew segments: %+v", quiet)
	}
	if !strings.Contains(quiet.Title, "nothing ran") {
		t.Errorf("an empty bucket's title is %q; it must say nothing ran, or it is "+
			"indistinguishable from the gap between two columns", quiet.Title)
	}
	// Scaled against the peak, so the tallest column is full height rather than a sliver.
	if c.Max != 4 || c.Columns[0].OKPct != 100 {
		t.Errorf("Max = %d and the peak column is %.1f%%, want 4 and 100", c.Max, c.Columns[0].OKPct)
	}
}

// TestAnEmptyWindowIsNotSuccess: with no runs, a success rate computed as succeeded/total is a
// division by zero, and the tempting fix — treating it as 100% — reports a broken scheduler as
// perfect health.
func TestAnEmptyWindowIsNotSuccess(t *testing.T) {
	win := windowFor("7d")
	tiles := NewTiles(win, archive.ExecutionStats{}, nil)

	success := tiles[0]
	if success.Label != "Success rate" {
		t.Fatalf("tile order changed; first tile is %q", success.Label)
	}
	if success.Value == "100%" || success.Value == "0%" {
		t.Errorf("an empty window reported a success rate of %q; it must report that there is "+
			"no answer", success.Value)
	}
	if success.Class != "" {
		t.Errorf("an empty window was tinted %q, which colours a non-answer as a verdict",
			success.Class)
	}
	if !strings.Contains(success.Sub, "no runs") {
		t.Errorf("the empty case does not say why there is no rate: %q", success.Sub)
	}
}

// TestEveryRateCarriesItsDenominator. "0%" from one run and "0%" from four hundred call for
// different actions, and a tile showing only the percentage cannot tell them apart.
func TestEveryRateCarriesItsDenominator(t *testing.T) {
	tiles := NewTiles(windowFor("24h"), archive.ExecutionStats{
		Total: 4, Succeeded: 3, Failed: 1,
	}, nil)

	success := tiles[0]
	if success.Value != "75%" {
		t.Errorf("success rate = %q, want 75%%", success.Value)
	}
	if !strings.Contains(success.Sub, "3 of 4") {
		t.Errorf("the rate does not carry its sample: %q", success.Sub)
	}
}

// TestUnknownIsNeverCountedAsFailed. An Unknown execution is the archive saying it could not
// tell. Folding it into the failure count invents failures, and a reader who trusts the number
// goes looking for a bug that is not there.
func TestUnknownIsNeverCountedAsFailed(t *testing.T) {
	tiles := NewTiles(windowFor("24h"), archive.ExecutionStats{
		Total: 10, Succeeded: 7, Failed: 0, Unknown: 3,
	}, nil)

	var failed, unknown Tile
	for _, t := range tiles {
		switch t.Label {
		case "Failed":
			failed = t
		case "Unknown outcome":
			unknown = t
		}
	}
	if failed.Value != "0" {
		t.Errorf("Failed = %q with three unknowns and no failures, want 0", failed.Value)
	}
	if unknown.Value != "3" {
		t.Errorf("Unknown outcome = %q, want 3", unknown.Value)
	}
	if unknown.Class == "fail" {
		t.Error("doubt was tinted as failure")
	}
	// And the chart keeps them apart too, or the two widgets contradict each other.
	c := NewChart([]archive.TimeBucket{
		bucket(time.Date(2026, 7, 26, 9, 0, 0, 0, time.UTC), 7, 0, 3),
	}, "15:04")
	if c.Columns[0].FailPct != 0 || c.Columns[0].UnknownPct <= 0 {
		t.Errorf("the chart folded unknown into failed: %+v", c.Columns[0])
	}
}

// TestAScheduledJobThatNeverRanIsSurfaced is the quiet failure the attention panel exists for:
// on the definitions list, a scheduled job that has produced nothing looks exactly like a
// healthy one, because both show no recent failures.
func TestAScheduledJobThatNeverRanIsSurfaced(t *testing.T) {
	scheduled := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "nightly-report"},
		Spec: model.DefinitionSpec{
			DisplayName: "Nightly report",
			Schedule:    &model.ScheduleSpec{Cron: "0 2 * * *"},
		},
	}
	scheduled.UID = "def-silent"
	onDemand := model.Definition{ObjectMeta: model.ObjectMeta{Name: "adhoc"}}
	onDemand.UID = "def-adhoc"

	rows := NewAttention([]model.Definition{scheduled, onDemand},
		map[string]archive.ExecutionStats{}, map[string]archive.Execution{}, nil, "7 days")

	if len(rows) != 1 {
		t.Fatalf("got %d attention rows, want exactly 1 (the scheduled one): %+v", len(rows), rows)
	}
	if rows[0].ID != "def-silent" {
		t.Errorf("flagged %q; an on-demand job with no runs is not a problem, a scheduled one is",
			rows[0].ID)
	}
	if !strings.Contains(rows[0].Reason, "nothing ran") {
		t.Errorf("reason = %q, want it to say nothing ran", rows[0].Reason)
	}
	if rows[0].SuccessPct >= 0 {
		t.Errorf("SuccessPct = %.1f for a definition with no runs; it must be negative so the "+
			"view draws no bar rather than an empty one that reads as 0%%", rows[0].SuccessPct)
	}
}

// TestAttentionRanksBySeverityNotByRate. Sorting by success rate alone puts a definition with
// one run and one failure — 0% — above one that failed nine times out of forty, which is the
// opposite of useful.
func TestAttentionRanksBySeverityNotByRate(t *testing.T) {
	defs := []model.Definition{
		{ObjectMeta: model.ObjectMeta{Name: "misconfigured", UID: "def-warn"}},
		{ObjectMeta: model.ObjectMeta{Name: "failing", UID: "def-fail"}},
		{ObjectMeta: model.ObjectMeta{Name: "suspended", UID: "def-susp"}, Spec: model.DefinitionSpec{Suspend: true}},
	}
	stats := map[string]archive.ExecutionStats{
		"def-fail": {Total: 40, Succeeded: 31, Failed: 9},
		"def-warn": {Total: 10, Succeeded: 10},
	}
	warnings := map[string][]string{"def-warn": {"cache claim on a runtime with no cache dir"}}

	rows := NewAttention(defs, stats, map[string]archive.Execution{}, warnings, "7 days")
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3: %+v", len(rows), rows)
	}
	// Both fail-class rows come before the warn-class one, whatever their rates.
	if rows[0].Class != "fail" || rows[1].Class != "fail" {
		t.Errorf("the first two rows are %q and %q, want both fail-class",
			rows[0].Class, rows[1].Class)
	}
	if rows[2].ID != "def-susp" {
		t.Errorf("last row is %q, want the suspended definition", rows[2].ID)
	}
	// One row per definition: a job with a config warning *and* a failure is still one row,
	// reporting the thing to fix first.
	seen := map[string]int{}
	for _, r := range rows {
		seen[r.ID]++
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("definition %s appears %d times", id, n)
		}
	}
}

// TestSlowestComparesJobsToEachOther: an absolute duration scale makes every bar a sliver as
// soon as one nightly batch takes an hour, so the panel stops being readable exactly when it
// has something to say.
func TestSlowestComparesJobsToEachOther(t *testing.T) {
	defs := []model.Definition{
		{ObjectMeta: model.ObjectMeta{Name: "slow", UID: "def-slow"}},
		{ObjectMeta: model.ObjectMeta{Name: "quick", UID: "def-quick"}},
		{ObjectMeta: model.ObjectMeta{Name: "never", UID: "def-never"}},
	}
	rows := NewSlowest(defs, map[string]archive.ExecutionStats{
		"def-slow":  {P95Duration: time.Hour, MedianDuration: 50 * time.Minute},
		"def-quick": {P95Duration: 30 * time.Minute, MedianDuration: 20 * time.Minute},
	}, 6)

	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2 — a definition with no measured duration has no bar", len(rows))
	}
	if rows[0].ID != "def-slow" {
		t.Errorf("first row is %q, want the slowest", rows[0].ID)
	}
	if rows[0].WidthPct != 100 {
		t.Errorf("the slowest bar is %.1f%%, want 100 — the scale is relative to it", rows[0].WidthPct)
	}
	if rows[1].WidthPct != 50 {
		t.Errorf("a job half as slow drew %.1f%%, want 50", rows[1].WidthPct)
	}
}

// TestCaptureOrdersLossesFirst. This panel is read to find losses; `stored` is the boring row
// and must not be at the top pushing `missing` off the visible area.
func TestCaptureOrdersLossesFirst(t *testing.T) {
	rows := NewCapture(map[archive.LogState]int64{
		archive.LogStateStored:  400,
		archive.LogStateMissing: 2,
		archive.LogStateFailed:  1,
	})
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	if rows[0].State != string(archive.LogStateFailed) || rows[1].State != string(archive.LogStateMissing) {
		t.Errorf("order is %q, %q, %q — the unrecoverable states must come first",
			rows[0].State, rows[1].State, rows[2].State)
	}
	// Each row explains what the state costs, because "missing" and "failed" both mean output
	// nobody can recover and neither says so on its own.
	for _, r := range rows {
		if r.Note == "" {
			t.Errorf("log state %q has no explanation", r.State)
		}
	}
	// A state with no rows is not listed: a screen full of zeroes trains people to skim it.
	if len(NewCapture(map[archive.LogState]int64{})) != 0 {
		t.Error("an empty window produced capture rows")
	}
}

// TestStorageCountsOnlyWhatIsOnDisk. A dropped shard's bytes are gone; counting them would
// mean the figure never falls when retention runs, which is the one thing an operator watches
// it for.
func TestStorageCountsOnlyWhatIsOnDisk(t *testing.T) {
	s := NewStorage([]archive.Shard{
		{Day: "2026-07-20", State: archive.ShardSealed, Bytes: 1024 * 1024},
		{Day: "2026-07-26", State: archive.ShardOpen, Bytes: 512 * 1024},
		{Day: "2026-06-01", State: archive.ShardDropped, Bytes: 9 * 1024 * 1024},
	})
	if s.Days != "2" {
		t.Errorf("Days = %q, want 2 — a dropped shard is not on disk", s.Days)
	}
	if s.Oldest != "2026-07-20" {
		t.Errorf("Oldest = %q, want the oldest retained day, not the oldest row", s.Oldest)
	}
	if !strings.Contains(s.Bytes, "1.5") {
		t.Errorf("Bytes = %q, want 1.5 MB — the dropped shard's 9 MB must not be counted", s.Bytes)
	}
}

// TestTheRetentionNoteIsInferredNotAsserted.
//
// This note used to be a hardcoded sentence saying retention had no operator, which was true
// when it was written and became false the moment the CronJob shipped — a screen stating a fact
// about the codebase rather than about the archive in front of it. krow cannot read the
// retention window (it belongs to a CronJob, in another pod), but it can see whether days have
// ever been dropped, and that is evidence rather than a claim.
func TestTheRetentionNoteIsInferredNotAsserted(t *testing.T) {
	// Evidence that something prunes: at least one dropped shard.
	running := NewStorage([]archive.Shard{
		{Day: "2026-07-26", State: archive.ShardOpen, Bytes: 1024},
		{Day: "2026-06-01", State: archive.ShardDropped},
	})
	if running.NoteClass == "warn" {
		t.Errorf("an archive with dropped days was warned about: %q", running.Note)
	}
	if !strings.Contains(running.Note, "Retention is running") {
		t.Errorf("note = %q, want it to report the observed pruning", running.Note)
	}

	// A young install with nothing dropped yet is not a problem and must not be warned about,
	// or the warning is noise on every fresh deployment.
	young := NewStorage([]archive.Shard{
		{Day: "2026-07-20", State: archive.ShardSealed, Bytes: 1024},
		{Day: "2026-07-26", State: archive.ShardOpen, Bytes: 1024},
	})
	if young.NoteClass == "warn" {
		t.Errorf("a 6-day-old archive was warned about: %q", young.Note)
	}

	// A long history with nothing ever dropped is what a missing or disabled CronJob looks
	// like from in here, and it is said before the volume fills rather than after.
	var long []archive.Shard
	day := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	for i := range 90 {
		long = append(long, archive.Shard{
			Day:   day.AddDate(0, 0, i).Format(time.DateOnly),
			State: archive.ShardSealed, Bytes: 1024 * 1024,
		})
	}
	stale := NewStorage(long)
	if stale.NoteClass != "warn" {
		t.Errorf("90 days with nothing pruned was not warned about: note = %q, class = %q",
			stale.Note, stale.NoteClass)
	}
	if !strings.Contains(stale.Note, "retention.enabled") {
		t.Errorf("the warning does not name the setting to check: %q", stale.Note)
	}
}

// TestAnUnknownWindowFallsBackRatherThanFailing: a stale bookmark should draw the default
// window, not a 400.
func TestAnUnknownWindowFallsBackRatherThanFailing(t *testing.T) {
	if got := windowFor("nonsense"); got.Key != dashboardWindows[0].Key {
		t.Errorf("windowFor(%q) = %q, want the default", "nonsense", got.Key)
	}
	if got := windowFor("30d"); got.Key != "30d" {
		t.Errorf("windowFor(%q) = %q", "30d", got.Key)
	}
	// Every offered window must bucket into a chart someone can read: too few columns is not a
	// shape, too many is a picket fence.
	for _, w := range dashboardWindows {
		n := int(w.Span / w.Step)
		if n < 8 || n > 40 {
			t.Errorf("window %q has %d columns (span %s, step %s); keep it between 8 and 40",
				w.Key, n, w.Span, w.Step)
		}
	}
}

// TestTheRecordingBarSaysWhenNothingIsRecording. The nil case is a build with no watcher
// attached, and it must not render as healthy — "no data" and "all clear" are the two readings
// this screen must never confuse.
func TestTheRecordingBarSaysWhenNothingIsRecording(t *testing.T) {
	s := &Server{}
	rec := s.recording()
	if rec.OK {
		t.Error("a server with no watcher reported itself as recording")
	}
	if rec.Note == "" {
		t.Error("the no-watcher case renders no explanation")
	}

	for _, tc := range []struct {
		state    string
		wantOK   bool
		wantNote bool
	}{
		{state: "running", wantOK: true, wantNote: false},
		{state: "starting", wantOK: false, wantNote: true},
		{state: "stopped", wantOK: false, wantNote: true},
	} {
		s := &Server{Watcher: stubRecorder{state: tc.state}}
		got := s.recording()
		if got.OK != tc.wantOK {
			t.Errorf("state %q: OK = %v, want %v", tc.state, got.OK, tc.wantOK)
		}
		if (got.Note != "") != tc.wantNote {
			t.Errorf("state %q: note = %q, wantNote = %v", tc.state, got.Note, tc.wantNote)
		}
	}

	// Write failures while running: the state is fine and the archive is not, and the bar has
	// to say the second thing rather than the first.
	s = &Server{Watcher: stubRecorder{state: "running", failures: 12}}
	if got := s.recording(); got.Class != "fail" || got.Note == "" {
		t.Errorf("a running watcher failing every write rendered as %+v", got)
	}
}

type stubRecorder struct {
	state              string
	archived, failures int64
}

func (s stubRecorder) Recording() (string, int64, int64) {
	return s.state, s.archived, s.failures
}

// TestTheDashboardRenders is the smoke test: every panel populated, so a nil map or a bad
// SafeURL shows up here rather than as a 500 on the landing page.
func TestTheDashboardRenders(t *testing.T) {
	at := time.Date(2026, 7, 26, 9, 0, 0, 0, time.UTC)
	v := DashboardView{
		Window: windowFor("7d"), Windows: dashboardWindows, DefinitionCount: 3,
		Tiles: NewTiles(windowFor("7d"), archive.ExecutionStats{
			Total: 120, Succeeded: 112, Failed: 6, Unknown: 2,
			MedianDuration: 4 * time.Second, P95Duration: 40 * time.Second,
		}, nil),
		Chart: NewChart([]archive.TimeBucket{
			bucket(at, 10, 1, 0), bucket(at.Add(6*time.Hour), 0, 0, 0),
			bucket(at.Add(12*time.Hour), 8, 0, 2),
		}, "Jan 2 15:04"),
		Attention: []AttentionRow{{
			ID: "def-1", Name: "nightly-report", DisplayName: "Nightly report", Reason: "2 of 9 runs failed in 7 days",
			Class: "fail", SuccessPct: 77.7, Runs: "9", LastWhen: "3h ago",
		}, {
			ID: "def-2", DisplayName: "Never ran", Reason: "scheduled but nothing ran in 7 days",
			Class: "warn", SuccessPct: -1, Runs: "0", LastWhen: "never",
		}},
		Slowest:  []DurationRow{{ID: "def-1", Name: "nightly-report", DisplayName: "Nightly report", P95: "40s", Median: "4s", WidthPct: 100}},
		Capture:  NewCapture(map[archive.LogState]int64{archive.LogStateStored: 100, archive.LogStateMissing: 1}),
		Failures: []ExecutionRow{sampleExecutionRow()},
		Storage:  NewStorage([]archive.Shard{{Day: "2026-07-20", State: archive.ShardSealed, Bytes: 2048}}),
	}
	v.Recording = (&Server{Watcher: stubRecorder{state: "running", archived: 120}}).recording()

	var out strings.Builder
	if err := NextDashboardPage(Nav{Title: "Overview", Active: "overview"}, v).Render(context.Background(), &out); err != nil {
		t.Fatalf("render: %v", err)
	}
	html := out.String()

	// The style attributes are what templ sanitises, and a rejected declaration is dropped
	// silently — leaving a chart of zero-height bars that renders without error.
	if !strings.Contains(html, "height:") {
		t.Error("no height declaration survived into the chart: templ dropped the inline style, " +
			"so every bar would be invisible")
	}
	if !strings.Contains(html, "width:") {
		t.Error("no width declaration survived into the meters")
	}
	for _, want := range []string{
		"Archiving: recording", // the bar, above the numbers
		"Success rate",
		"93%",             // 112 of 120
		"112 of 120 runs", // the denominator travels with the rate
		"nothing ran",     // the quiet bucket's title
		"Needs attention",
		"nothing ran in 7 days", // the never-ran row draws no bar, and says so
		"/jobs/nightly-report",  // rows link to the definition
		"/executions",           // and out to the feed
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the rendered overview is missing %q", want)
		}
	}
}
