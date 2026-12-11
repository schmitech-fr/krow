package ui

import (
	"context"
	"net/http"
	"time"

	"krow/internal/archive"
)

// InsightReader is the aggregate read side the overview needs, named locally so the UI depends
// on three methods rather than on the whole archive.
//
// Optional: an ArchiveReader that does not implement it leaves the overview's fleet figures
// unavailable rather than breaking the page. That is not defensive padding — the archive
// interfaces are shared with KubeCron, and a screen that panics on a store which implements
// everything except the newest interface is a bad way to find that out.
type InsightReader interface {
	Totals(ctx context.Context, since time.Time, scope archive.InsightScope) (archive.ExecutionStats, error)
	Timeline(ctx context.Context, since time.Time, step time.Duration, scope archive.InsightScope) ([]archive.TimeBucket, error)
	LogStates(ctx context.Context, since time.Time, scope archive.InsightScope) (map[archive.LogState]int64, error)
}

// ShardLister is the storage half, likewise optional.
type ShardLister interface {
	ListShards(ctx context.Context) ([]archive.Shard, error)
}

// TargetSource is the configured notification targets, as the authoring form needs them.
//
// Two methods and no send path: the UI offers names and validates a choice, and must not be able to
// post a notification. A form that could reach the notifier is a form that could be talked into
// using krow as an outbound HTTP proxy.
type TargetSource interface {
	Names() []string
	Has(name string) bool
}

// RecordingReporter is the archiving watcher, as the dashboard needs it.
//
// One method, and deliberately not watch.Watcher: the UI must not import the informer
// machinery to render a badge. Nil means "this build has no watcher wired", which demo mode
// and the tests both produce.
type RecordingReporter interface {
	// Recording reports the component's state as a lowercase word ("running", "starting",
	// "stopped"), plus the counts since the process started.
	Recording() (state string, archived, failures int64)
}

// dashboard renders the overview.
//
// Read-only and a GET, like every other screen here; the window switcher is a link because
// changing which 24 hours you are looking at changes nothing in the cluster.
func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	win := windowFor(r.URL.Query().Get("window"))
	since := s.Now().Add(-win.Span)

	// Every namespace, because a run that failed in a namespace the reader forgot about is
	// exactly the one worth surfacing — but within the reader's scope like every other read: an
	// overview is an aggregate, and an aggregate over rows a reader cannot open still leaks them.
	defs, err := s.Defs.List(ctx, "", s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}

	v := DashboardView{Window: win, Windows: dashboardWindows, DefinitionCount: len(defs)}

	// The fleet aggregates, one query each. Failures here degrade the page rather than
	// replace it with a 500: an overview that cannot draw its chart is still the fastest way
	// to see which definitions exist and whether the watcher is alive.
	// The keys the caller may see, hoisted above the aggregates because they now restrict them too.
	//
	// This closes the gap the comment on recentFailures named: the list of failures was scoped and the
	// figures above it were not, so a member of one organisation read counts over the whole archive. A count
	// leaks less than a name, and less is not none — a success rate that moves when another team deploys is
	// telling you about their work.
	//
	// One consequence worth stating: for a scoped reader, runs of a *deleted* definition drop out of the
	// totals, because the restriction is built from the definitions that exist and are visible. The archive
	// outlives its definitions on purpose, so an administrator — whose scope is unrestricted — still sees
	// them. That is the right side of the trade: the alternative is showing somebody figures they cannot
	// drill into.
	keys := make([]string, 0, len(defs))
	for _, d := range defs {
		keys = append(keys, d.UID)
	}
	insightScope := archive.UnscopedInsights()
	if !s.scope(r).Unrestricted() {
		insightScope = archive.InsightScope{Restrict: true, Keys: keys}
	}

	var totals archive.ExecutionStats
	if ins, ok := s.Arc.(InsightReader); ok {
		if t, err := ins.Totals(ctx, since, insightScope); err != nil {
			s.Logger.Error("dashboard totals", "err", err)
		} else {
			totals = t
		}
		if buckets, err := ins.Timeline(ctx, since, win.Step, insightScope); err != nil {
			s.Logger.Error("dashboard timeline", "err", err)
		} else {
			v.Chart = NewChart(buckets, win.TimeFormat)
		}
		if states, err := ins.LogStates(ctx, since, insightScope); err != nil {
			s.Logger.Error("dashboard log states", "err", err)
		} else {
			v.Capture = NewCapture(states)
		}
	}

	// Per-definition, batched: two queries for the whole panel rather than two per row. The
	// definitions list learned this the expensive way — see s.definitions.
	perDef := map[string]archive.ExecutionStats{}
	latest := map[string]archive.Execution{}
	if len(keys) > 0 {
		if st, err := s.Arc.StatsBySource(ctx, archive.SourceKindDefinition, keys, since); err != nil {
			s.Logger.Error("dashboard per-definition stats", "err", err)
		} else {
			perDef = st
		}
		if l, err := s.Arc.LatestBySource(ctx, archive.SourceKindDefinition, keys); err != nil {
			s.Logger.Error("dashboard latest by source", "err", err)
		} else {
			latest = l
		}
	}

	warnings := make(map[string][]string, len(defs))
	for _, d := range defs {
		if wr := s.warnings(d); len(wr) > 0 {
			warnings[d.UID] = wr
		}
	}

	v.Tiles = NewTiles(win, totals, defs)
	v.Attention = NewAttention(defs, perDef, latest, warnings, win.Label)
	v.Slowest = NewSlowest(defs, perDef, 6)
	v.Recording = s.recording()
	v.Failures = s.recentFailures(r, since)
	if sl, ok := s.Arc.(ShardLister); ok {
		if shards, err := sl.ListShards(ctx); err != nil {
			s.Logger.Error("dashboard shards", "err", err)
		} else {
			v.Storage = NewStorage(shards)
		}
	}

	s.render(w, r, NextDashboardPage(s.navRunning(r, "Overview", "overview"), v))
}

// recentFailures is the "what broke" list: the newest not-succeeded runs.
//
// Phases explicitly includes Unknown as well as Failed. The partial index behind this query
// is `WHERE phase <> 'Succeeded'` for exactly this reason — the archive's own admitted gaps
// must not be able to hide from the operator by not being called failures.
func (s *Server) recentFailures(r *http.Request, since time.Time) []ExecutionRow {
	// Scoped, like the aggregates above it now are. This list names definitions and links to their runs, so
	// it was the more urgent of the two — but leaving the figures unscoped meant a success rate that moved
	// when another team deployed, which is telling you about their work in a quieter way.
	q, err := s.visibleSources(r, archive.ExecutionQuery{
		Phases: []archive.Phase{archive.PhaseFailed, archive.PhaseUnknown},
		Since:  &since,
		Limit:  8,
	})
	if err != nil {
		s.Logger.Error("dashboard recent failures scope", "err", err)
		return nil
	}
	page, err := s.Arc.List(r.Context(), q)
	if err != nil {
		s.Logger.Error("dashboard recent failures", "err", err)
		return nil
	}
	rows := make([]ExecutionRow, 0, len(page.Items))
	for _, e := range page.Items {
		rows = append(rows, NewExecutionRow(e))
	}
	return rows
}

// recording asks the watcher how it is doing, and says so plainly when there is no watcher to
// ask — which is the honest answer in a build without one, and not the same as "fine".
func (s *Server) recording() Recording {
	if s.Watcher == nil {
		return Recording{
			State: "not wired", Class: "muted", Archived: "—", Failures: "—",
			Note: "This build has no archiving watcher attached, so nothing is being recorded.",
		}
	}
	state, archived, failures := s.Watcher.Recording()
	rec := Recording{
		State:    state,
		Archived: itoa64(archived),
		Failures: itoa64(failures),
	}
	switch state {
	case "running":
		rec.OK, rec.State, rec.Class = true, "recording", "ok"
	case "starting":
		rec.Class = "warn"
		rec.Note = "The watcher has not finished its first pass over the cluster. Until it " +
			"does, a job with no runs here may simply not have been looked at yet."
	default:
		rec.Class = "fail"
		rec.Note = "The watcher has stopped. Jobs still run — Kubernetes triggers them — but " +
			"nothing new will appear in this history until krow restarts."
	}
	if failures > 0 {
		rec.Class = "fail"
		rec.Note = "Some runs could not be written to the archive. The next resync retries " +
			"them; a count that keeps climbing means the archive volume is unwritable."
	}
	return rec
}
