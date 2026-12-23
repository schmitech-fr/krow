package ui

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/port"
	"krow/internal/krow/watch"
)

// The workflow job of an ARC runner: its steps as the workflow file names them, with where the time went.
// Read from the runner's own output, archived or live (watch.RunnerStepsParser), and never from the forge.

// RunnerJobView is the steps, one row each.
type RunnerJobView struct {
	Steps []RunnerStepRow
	// Done counts the steps that are over; the title shows it while the job is in progress.
	Done    int
	Running bool
	// Name and URL are the workflow run at the forge, when the output says.
	Name, URL string
}

// Count is the title's figure: "11 steps", "4 / 8 steps".
func (j RunnerJobView) Count() string {
	n := strconv.Itoa(len(j.Steps)) + " " + plural(len(j.Steps), "step", "steps")
	if j.Running {
		return strconv.Itoa(j.Done) + " / " + n
	}
	return n
}

// RunnerStepRow is one step. X and Width place its bar on the job's time line, in thousandths.
type RunnerStepRow struct {
	Label    string
	State    string
	Value    string // the duration, or the word that stands for it
	X, Width int
}

// runnerJob reads the steps out of the runner container's output. Nil when it names none.
func runnerJob(output io.Reader, over, failed bool, now time.Time) *RunnerJobView {
	var p watch.RunnerStepsParser
	// A read that fails half way still named the steps before it.
	_ = eachLine(output, func(line []byte) { p.Feed(string(line)) })
	steps := p.Steps(over, failed)
	if len(steps) == 0 {
		return nil
	}
	v := &RunnerJobView{}
	if run, ok := p.Run(); ok {
		v.Name, v.URL = run.Name, run.URL
	}
	first, last := *steps[0].StartedAt, *steps[0].StartedAt
	for _, st := range steps {
		if end := stepEnd(st, now); end.After(last) {
			last = end
		}
	}
	span := max(last.Sub(first), time.Second)
	for _, st := range steps {
		row := RunnerStepRow{Label: st.Name, State: string(st.State)}
		switch st.State {
		case archive.StepSkipped:
			row.Value = "skipped"
			v.Done++
		case archive.StepWaiting:
		default:
			d := max(stepEnd(st, now).Sub(*st.StartedAt), 0)
			row.Value = wholeSeconds(d)
			if st.Reason != "" {
				row.Value = st.Reason
			}
			// Never thinner than can be seen, never past the end.
			row.Width = max(int(d*1000/span), 6)
			row.X = min(max(int(st.StartedAt.Sub(first)*1000/span), 0), 1000-row.Width)
			if st.State == archive.StepRunning {
				v.Running = true
			} else {
				v.Done++
			}
		}
		if st.State == archive.StepWaiting {
			v.Running = true
		}
		v.Steps = append(v.Steps, row)
	}
	return v
}

func stepEnd(st watch.RunnerStep, now time.Time) time.Time {
	switch {
	case st.FinishedAt != nil:
		return *st.FinishedAt
	case st.StartedAt != nil:
		return now
	}
	return time.Time{}
}

// wholeSeconds is a duration at the precision the runner's log has.
func wholeSeconds(d time.Duration) string {
	if d < time.Minute {
		return strconv.Itoa(int(d.Seconds())) + "s"
	}
	return shortDuration(d)
}

// LiveRunnerView is the page of a runner in progress.
type LiveRunnerView struct {
	Pod        string
	ScaleSet   string
	StartedAbs string
	Pipeline   PipelineView
}

// liveRunner reads a runner in progress for a reader allowed to see runners at all — the Runners
// screen's own rule. False when this is not one, or not theirs to know of: the caller then goes on to
// its own not found.
func (s *Server) liveRunner(r *http.Request, pod string) (port.LiveStream, bool) {
	if s.LiveRunners == nil || s.RunnerNamespace == "" || !s.mayReadObservedRuns(r) {
		return port.LiveStream{}, false
	}
	stream, err := s.LiveRunners.Runner(r.Context(), s.RunnerNamespace, pod)
	if err != nil {
		if !errors.Is(err, port.ErrNotFound) {
			s.Logger.Warn("read a runner in progress", "pod", pod, "err", err)
		}
		return port.LiveStream{}, false
	}
	return stream, true
}

// liveRunnerPipeline is the block for a runner in progress. The runner's whole output is read on each
// poll, streamed: the plan is at its head and the current step at its end.
func (s *Server) liveRunnerPipeline(ctx context.Context, stream port.LiveStream) PipelineView {
	now := time.Now()
	p := PipelineView{PollURL: "/executions/" + url.PathEscape(stream.Pod) + "/pipeline?runner"}
	for _, st := range stream.Steps {
		t := stepTile(st, false, now)
		if st.State == archive.StepRunning || st.ExitCode != nil {
			t.LogURL = stepLogURL(stream.Pod, st.Container)
		}
		p.Steps = append(p.Steps, t)
	}
	rc, err := s.LiveRunners.RunnerLog(ctx, s.RunnerNamespace, stream.Pod, watch.RunnerContainer, 0)
	if err != nil {
		if !errors.Is(err, port.ErrNotFound) {
			s.Logger.Warn("read a runner's output", "pod", stream.Pod, "err", err)
		}
		return p
	}
	defer rc.Close()
	failed := false
	for _, st := range stream.Steps {
		failed = failed || st.State == archive.StepFailed
	}
	p.Job = runnerJob(rc, stream.Done, failed, now)
	return p
}

func (s *Server) liveRunnerPage(w http.ResponseWriter, r *http.Request, pod string) bool {
	stream, ok := s.liveRunner(r, pod)
	if !ok {
		return false
	}
	v := LiveRunnerView{
		Pod: stream.Pod, ScaleSet: stream.ScaleSet,
		Pipeline: s.liveRunnerPipeline(r.Context(), stream),
	}
	if !stream.StartedAt.IsZero() {
		v.StartedAbs = stream.StartedAt.Format("2006-01-02 15:04:05 UTC")
	}
	s.render(w, r, NextLiveRunnerPage(s.nav(r, "Job", "activity"), v))
	return true
}

func (s *Server) liveRunnerTiles(w http.ResponseWriter, r *http.Request, pod string) bool {
	stream, ok := s.liveRunner(r, pod)
	if ok {
		s.render(w, r, nextPipelineFragment(s.liveRunnerPipeline(r.Context(), stream)))
	}
	return ok
}

func (s *Server) liveRunnerLog(w http.ResponseWriter, r *http.Request, pod, container string) bool {
	stream, ok := s.liveRunner(r, pod)
	if !ok {
		return false
	}
	v := StepLogView{Label: container, Detail: stream.Pod}
	rc, err := s.LiveRunners.RunnerLog(r.Context(), s.RunnerNamespace, stream.Pod, container, liveStepTail)
	if errors.Is(err, port.ErrNotFound) {
		v.Note = "Not started"
		s.render(w, r, nextStepLog(v))
		return true
	}
	if err != nil {
		s.fail(w, r, err)
		return true
	}
	defer rc.Close()
	body, clipped, err := tailOf(rc, maxRenderedLogBytes)
	if err != nil {
		s.fail(w, r, err)
		return true
	}
	v.HTML, v.Clipped, v.Shown = renderLog(body), clipped, humanBytes(int64(len(body)))
	s.render(w, r, nextStepLog(v))
	return true
}

// stepRowTone marks the row to look at: where the job is, or where it failed.
func stepRowTone(state string) string {
	switch state {
	case tileFailed:
		return "bg-fail/10 font-semibold"
	case tileRunning:
		return "bg-accent/10 font-semibold"
	case tileSkipped, tileWaiting:
		return "text-ink-3"
	}
	return ""
}

func stepBarTone(state string) string {
	switch state {
	case tileFailed:
		return "text-fail"
	case tileRunning:
		return "text-accent"
	}
	return "text-ok"
}
