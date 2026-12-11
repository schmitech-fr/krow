package ui

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"krow/internal/krow/port"
)

// errNoJobNamed is the one bad request this handler can produce.
var errNoJobNamed = errors.New("no run was named: a cancellation needs the job it is cancelling")

// cancel stops one run that is already going.
//
// The job name comes from the query string for the same reason the live stream's does: a run in
// progress has no archive row yet — the watcher writes that when the pod terminates — so the
// identity of a running occurrence is the Job's name, which is what Launch returned and what the
// live page is already holding.
//
// **It deletes the Job and never the CronJob.** The applier cannot express the second, which is
// what keeps "stop this run" from ever becoming "stop all future runs" by way of a mistyped route.
//
// It passes the product's gate rather than bending it. Cancelling is a person's one-off
// instruction: it does not have to keep working while krow is down, because `kubectl delete job` is
// the same act and anybody can perform it. Nothing is queued, nothing is remembered, no attempt is
// counted, and it needs no RBAC verb krow did not already hold.
func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job := strings.TrimSpace(r.URL.Query().Get("job"))
	if job == "" {
		s.badRequest(w, r, errNoJobNamed)
		return
	}
	// The template in the path must be visible. Cancelling somebody else's run is a write, so it is
	// judged before anything happens rather than after — and it is not found rather than forbidden,
	// like every other out-of-scope answer, because "forbidden" confirms the run exists. The job in
	// the query is checked by the applier, which reads the Job and requires it to be this
	// template's run (audit SEC-38).
	if !s.mayReadDefinition(r, id) {
		http.Error(w, "No such job.", http.StatusNotFound)
		return
	}
	d, err := s.Defs.Get(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}

	out, err := s.Applier.Cancel(r.Context(), d, job)
	if errors.Is(err, port.ErrNotFound) {
		s.Logger.Warn("cancel refused: the job is not a run of this template", "definition", id, "job", job)
		http.Error(w, "No such job.", http.StatusNotFound)
		return
	}
	if err != nil {
		s.Logger.Error("cancel a run", "definition", id, "job", job, "err", err)
		s.redirectTo(w, r, jobHere(r), "error", "The run could not be stopped: "+err.Error())
		return
	}

	s.Logger.Info("cancelled a run", "definition", id, "namespace", d.Namespace, "job", job,
		"deleted", out.Deleted, "captured", out.Captured, "alreadyGone", out.AlreadyGone)
	s.redirectTo(w, r, jobHere(r), noticeKindFor(out), cancelNotice(out))
}

// cancelNotice says what actually happened, and the three outcomes are genuinely different news.
//
// A single "Cancelled." would collapse them, and each collapse costs somebody something: a person
// who is told the run stopped when it had already finished goes looking for a cancellation that
// never occurred, and a person who is not told the output was lost goes looking for logs that were
// never captured.
func cancelNotice(out port.Cancelled) string {
	switch {
	case out.AlreadyGone:
		return "That run had already finished — nothing was stopped, and its record is in the history below."
	case out.CaptureError != "":
		return "The run was stopped. Its output could not be archived first, so the record may have " +
			"no logs: " + out.CaptureError
	case out.Captured == 0:
		return "The run was stopped. Nothing had been printed yet, so its record has no output — " +
			"which is what a job cancelled before its container started looks like."
	default:
		return "The run was stopped, and what it had printed is archived."
	}
}

func noticeKindFor(out port.Cancelled) string {
	if out.CaptureError != "" {
		// A warning and not an error: the run *did* stop, which is what was asked. Reporting it as
		// a failure would tell somebody to press the button again on a job that is already gone.
		return "warn"
	}
	return "ok"
}

// cancelURL is the form target, built here so the template cannot get the escaping wrong.
func cancelURL(definition, job string) string {
	return jobURL(definition, "cancel") + "?job=" + url.QueryEscape(job)
}

// refusedRows is the mapper the two library screens share.
//
// One function because the rendering is identical — the row is `namespace/name`, the validator's own
// sentence, and an age. A copy per screen would drift on the first change to either, and the one
// that drifts silently is the name: anything but `namespace/name` is not what somebody types into
// kubectl to go and fix it.
func (s *Server) refusedRows(reporter RefusalReporter) []RefusedRow {
	if reporter == nil {
		return nil
	}
	refused := reporter.Refused()
	out := make([]RefusedRow, 0, len(refused))
	for _, r := range refused {
		out = append(out, RefusedRow{
			// namespace/name, because that is what somebody types into kubectl to go and fix it.
			Name:   r.Namespace + "/" + r.Name,
			Reason: r.Reason,
			Since:  humanSince(s.Now(), r.Since),
		})
	}
	return out
}
