package ui

import (
	"net/http"
	"strconv"
	"time"
)

// RunningRow is one run in progress, as the screens show it: the archive only learns of a run once
// its pod has terminated, so without this a running job is invisible as soon as its page is left.
// It is read from the cluster on each render (Server.activeRuns, scoped) and never stored.
type RunningRow struct {
	Definition string // the template's technical name
	JobName    string
	Href       string // the live output
	For        string // elapsed, "2m 10s"
	StartedAbs string
	LaunchedBy string
	// Runner marks an ARC runner pod rather than a krow Job.
	Runner bool
}

// running reads the runs in progress for one render. A cluster that cannot be read is no running
// list rather than a failed page: the screen around it is still true, and the error is logged.
func (s *Server) running(r *http.Request) []RunningRow {
	runs, err := s.activeRuns(r)
	if err != nil {
		s.Logger.Warn("running: list active jobs", "err", err)
		return nil
	}
	out := make([]RunningRow, 0, len(runs))
	for _, a := range runs {
		out = append(out, RunningRow{
			Definition: a.Definition,
			JobName:    a.JobName,
			Href:       "/executions/" + pathEscape(a.JobName),
			For:        shortDuration(time.Since(a.StartedAt).Truncate(time.Second)),
			StartedAbs: a.StartedAt.UTC().Format("2006-01-02 15:04:05 UTC"),
			LaunchedBy: a.LaunchedBy,
		})
	}
	return append(out, s.runningRunners(r)...)
}

// runningRunners is ARC's runner pods in progress, for a reader allowed to see runners at all — the
// Runners screen's own rule, so the two can never disagree about who sees a runner.
func (s *Server) runningRunners(r *http.Request) []RunningRow {
	if s.Runners == nil || s.RunnerNamespace == "" || !s.mayReadObservedRuns(r) {
		return nil
	}
	pods, err := s.Runners.ActiveRunners(r.Context(), s.RunnerNamespace)
	if err != nil {
		s.Logger.Warn("running: list runner pods", "err", err)
		return nil
	}
	out := make([]RunningRow, 0, len(pods))
	for _, p := range pods {
		row := RunningRow{
			Definition: firstNonEmpty(p.ScaleSet, p.Namespace),
			JobName:    p.PodName,
			Href:       "/executions?source=runners",
			Runner:     true,
			For:        "starting",
		}
		if s.LiveRunners != nil {
			row.Href = "/executions/" + pathEscape(p.PodName)
		}
		if !p.StartedAt.IsZero() {
			row.For = shortDuration(time.Since(p.StartedAt).Truncate(time.Second))
			row.StartedAbs = p.StartedAt.UTC().Format("2006-01-02 15:04:05 UTC")
		}
		out = append(out, row)
	}
	return out
}

// runningBadge is the sidebar's count of runs in progress, krow's Jobs and (for an admin) the runner
// pods together. Every page polls it.
//
// The client sends the count it last showed. When the answer differs, the response raises
// krow-running, which the Running blocks listen for: an empty block carries no poll of its own, so
// without the event a run started elsewhere would only appear on the next visit.
func (s *Server) runningBadge(w http.ResponseWriter, r *http.Request) {
	n := len(s.running(r))
	// -1 is the slot's first load: the page around it was rendered with these runs already, so there is
	// nothing to refresh, and raising the event would re-render every Running block on every page load.
	if prev, err := strconv.Atoi(r.URL.Query().Get("n")); err == nil && prev >= 0 && prev != n {
		w.Header().Set("HX-Trigger", "krow-running")
	}
	w.Header().Set("cache-control", "no-store")
	s.render(w, r, nextRunningBadge(n))
}

// navRunning is s.nav plus the runs in progress, for the four screens that show them.
func (s *Server) navRunning(r *http.Request, title, active string) Nav {
	n := s.nav(r, title, active)
	n.Running = s.running(r)
	return n
}

// RunningFor is the runs in progress of one template.
func (n Nav) RunningFor(definition string) []RunningRow {
	var out []RunningRow
	for _, run := range n.Running {
		// A runner row's Definition is a scale set's name, which a template may share.
		if !run.Runner && run.Definition == definition {
			out = append(out, run)
		}
	}
	return out
}
