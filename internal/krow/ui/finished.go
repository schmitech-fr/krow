package ui

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Removing the Job a finished run left behind, from the run's page. Kubernetes does it by itself at
// ttlSecondsAfterFinished; this is for the person who does not want to look at it until then. One
// run, on a click, and the archived run stays.

// finishedJobTimeout bounds the read behind the button: the page is the archive's, and an apiserver
// that does not answer must cost it the button and not the page.
const finishedJobTimeout = 2 * time.Second

// removeFinished deletes the finished Job named in the query, if its output is archived.
func (s *Server) removeFinished(w http.ResponseWriter, r *http.Request) {
	job := strings.TrimSpace(r.URL.Query().Get("job"))
	if job == "" {
		s.badRequest(w, r, errNoJobNamed)
		return
	}
	// Scoped as cancel is: the template in the path must be the reader's, and the applier requires the
	// Job to be one of its runs.
	id := r.PathValue("id")
	if !s.mayReadDefinition(r, id) {
		http.Error(w, "No such job.", http.StatusNotFound)
		return
	}
	d, err := s.Defs.Get(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	runs, ok := s.Applier.(port.FinishedRuns)
	if !ok {
		http.Error(w, "This instance cannot delete a run's Job: no cluster is attached.", http.StatusNotImplemented)
		return
	}
	archived, err := s.archivedPods(r.Context(), d, job)
	if err != nil {
		s.fail(w, r, err)
		return
	}

	kind, notice := "ok", "The Kubernetes Job was deleted. This run and its output stay in the archive."
	err = runs.RemoveFinished(r.Context(), d, job, archived)
	switch {
	case err == nil:
		s.Logger.Info("deleted a finished job", "definition", id, "namespace", d.Namespace, "job", job)
	case errors.Is(err, port.ErrNotFound):
		if len(archived) == 0 {
			// No run of this template by that name, here or in the cluster.
			http.Error(w, "No such job.", http.StatusNotFound)
			return
		}
		notice = "The Kubernetes Job was already gone."
	case errors.Is(err, port.ErrNotFinished):
		kind, notice = "warn", "Nothing was deleted: the run has not finished. Stop it from its live page."
	case errors.Is(err, port.ErrNotArchived):
		kind, notice = "warn", "Nothing was deleted: the output of at least one attempt is not in the archive, "+
			"and its pod is the only copy. Kubernetes removes the Job when its retention ends."
	default:
		s.Logger.Error("delete a finished job", "definition", id, "job", job, "err", err)
		kind, notice = "error", "The Kubernetes Job could not be deleted: "+err.Error()
	}
	s.redirectTo(w, r, "/executions/"+url.PathEscape(job), kind, notice)
}

// archivedPods is the UID of every pod of the run whose output the archive has. Expired counts: the
// output was captured, and retention has since dropped it on purpose.
func (s *Server) archivedPods(ctx context.Context, d model.Definition, job string) (map[string]bool, error) {
	out := map[string]bool{}
	q := archive.ExecutionQuery{SourceKind: archive.SourceKindDefinition, SourceKey: d.UID, JobName: job, Limit: maxAttemptsListed}
	for {
		page, err := s.Arc.List(ctx, q)
		if err != nil {
			return nil, err
		}
		for _, e := range page.Items {
			switch e.LogState {
			case archive.LogStateStored, archive.LogStateTruncated, archive.LogStateExpired:
				out[e.PodUID] = true
			}
		}
		if page.NextCursor == "" {
			return out, nil
		}
		q.Cursor = page.NextCursor
	}
}

// jobRemains reports whether the run's page should offer the delete.
func (s *Server) jobRemains(r *http.Request, e archive.Execution) bool {
	runs, ok := s.Applier.(port.FinishedRuns)
	if !ok || e.SourceKind != archive.SourceKindDefinition || e.JobName == "" {
		return false
	}
	d, err := s.Defs.Get(r.Context(), e.SourceKey, s.scope(r))
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), finishedJobTimeout)
	defer cancel()
	ended, err := runs.Finished(ctx, d, e.JobName)
	if err != nil {
		s.Logger.Warn("could not tell whether a run's job is still in the cluster", "job", e.JobName, "err", err)
	}
	return ended
}

// removeFinishedURL is the form target of the run page's delete.
func removeFinishedURL(definition, job string) string {
	return jobURL(definition, "delete-run") + "?job=" + url.QueryEscape(job)
}
