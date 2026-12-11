package ui

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"krow/internal/archive"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// URLs name things the way a reader does: /jobs/<name>, /executions/<Kubernetes Job name>.
//
// They used to carry ULIDs, which are stable and unreadable — a link pasted in a chat said nothing about
// what it pointed at, and nobody could type one. A name is what a reader already knows, and a job's name
// is unique in the one namespace this instance emits into, so it is an address.
//
// **An id still works.** /jobs/<id> resolves exactly like the name — the id is what the page offers to
// copy, and an address that refused it would make the Copy button a trap. The detail page then redirects
// to the name, so the address bar always ends up readable; every other route under /jobs/ accepts
// either and redirects nothing, because a form POST or an event stream must not be bounced.

// jobURL is the address of a job, or of something under it.
func jobURL(name string, rest ...string) string {
	u := "/jobs/" + url.PathEscape(name)
	for _, r := range rest {
		u += "/" + r
	}
	return u
}

// executionURL is the address of a run: the Job it was an attempt of. An empty job name — a row
// recorded before the archive carried one — falls back to the id, which the page still resolves.
func executionURL(jobName, id string) string {
	if jobName == "" {
		return "/executions/" + url.PathEscape(id)
	}
	return "/executions/" + url.PathEscape(jobName)
}

// jobByRef resolves a job's name, or its id, within the reader's scope.
//
// The name first: it is the address every link carries. Both reads are scoped, so neither can reveal a
// job the other would hide, and a miss on both is the ordinary not-found an invisible job reads as.
func (s *Server) jobByRef(ctx context.Context, ref string, scope model.Scope) (model.Definition, error) {
	d, err := s.Defs.GetByName(ctx, s.DefaultNamespace, ref, scope)
	if err == nil || !errors.Is(err, port.ErrNotFound) {
		return d, err
	}
	return s.Defs.Get(ctx, ref, scope)
}

// byJob adapts a handler written against a definition id to a route addressed by name.
//
// The handlers under /jobs/ all read PathValue("id") and Get the definition themselves, scoped. Setting
// the id here keeps them as they were — one resolution in one place — rather than teaching a dozen
// handlers a second way to find the same row.
func (s *Server) byJob(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d, err := s.jobByRef(r.Context(), r.PathValue("name"), s.scope(r))
		if err != nil {
			s.fail(w, r, err)
			return
		}
		r.SetPathValue("id", d.UID)
		// The canonical name, whichever of the two the address carried: a handler that redirects back to
		// the job builds the address from this, and an address built from an id would cost a second hop.
		r.SetPathValue("name", d.Name)
		next(w, r)
	}
}

// job is the detail page, at its canonical address. Reached by id it answers with a redirect to the
// name, carrying the query along: a post-save notice arrives as ?saved=, and dropping it would lose the
// one sentence saying the save worked.
func (s *Server) job(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("name")
	d, err := s.jobByRef(r.Context(), ref, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Not for a reserved name, which only git can have produced: its address is the form, so the
	// redirect would land somewhere else entirely. The id keeps working as its address.
	if ref != d.Name && !isReservedJobName(d.Name) {
		http.Redirect(w, r, pathWithQuery(jobURL(d.Name), r.URL.RawQuery), http.StatusMovedPermanently)
		return
	}
	r.SetPathValue("id", d.UID)
	s.definition(w, r)
}

// jobHere is the address of the job a /jobs/ route was reached for, or of something under it. Only for
// a handler behind byJob, which is what binds the name.
func jobHere(r *http.Request, rest ...string) string {
	return jobURL(r.PathValue("name"), rest...)
}

// pathWithQuery appends a raw query to a path, if there is one.
func pathWithQuery(path, rawQuery string) string {
	if rawQuery == "" {
		return path
	}
	return path + "?" + rawQuery
}

// moved answers an old address with the new one, query kept. A GET only: a 301 turns a POST into a
// GET in every browser, so a stale form posting to an old address would be replayed as a page view —
// it gets the 404 that says the address is gone rather than a redirect that loses the body.
func moved(to func(r *http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, pathWithQuery(to(r), r.URL.RawQuery), http.StatusMovedPermanently)
	}
}

// liveMoved sends the live view's old address, /jobs/<name>/live?job=<Job>, to the run's page.
func liveMoved(w http.ResponseWriter, r *http.Request) {
	job := r.URL.Query().Get("job")
	if job == "" {
		http.Redirect(w, r, jobURL(r.PathValue("name")), http.StatusMovedPermanently)
		return
	}
	http.Redirect(w, r, "/executions/"+url.PathEscape(job), http.StatusMovedPermanently)
}

// definitionsMoved maps /definitions/<id>[/<rest>] onto /jobs/<id>[/<rest>]. No lookup: /jobs/ accepts
// the id, and the detail page then moves it to the name — two hops for a bookmark, and no second
// resolver to keep in step with the first.
func definitionsMoved(r *http.Request) string {
	if rest := r.PathValue("rest"); rest != "" {
		return "/jobs/" + rest
	}
	return "/jobs"
}

// executionByRef finds the run a page is about.
//
// The ref is a Kubernetes Job name, or an archive id from an address written before names. An id is
// tried first only because it is one indexed read and names cannot collide with it: an id is upper-case
// Crockford base32 and a Job name is a lower-case DNS label.
//
// A Job retries in fresh pods, so one name can carry several runs. The newest the reader may see is the
// page; ?pod= names another attempt, and the page lists them all. The reader's scope is applied run by
// run, through the same check the id route uses, so a name shared by two namespaces can never show the
// one the reader may not read.
func (s *Server) executionByRef(r *http.Request, ref string) (e archive.Execution, attempts []archive.Execution, byID bool, err error) {
	ctx := r.Context()
	if e, err := s.Arc.Get(ctx, ref); err == nil {
		if !s.mayReadExecution(r, e) {
			return archive.Execution{}, nil, true, port.ErrNotFound
		}
		return e, nil, true, nil
	}
	page, err := s.Arc.List(ctx, archive.ExecutionQuery{JobName: ref, Limit: maxAttemptsListed})
	if err != nil {
		return archive.Execution{}, nil, false, err
	}
	for _, a := range page.Items {
		if s.mayReadExecution(r, a) {
			attempts = append(attempts, a)
		}
	}
	if len(attempts) == 0 {
		return archive.Execution{}, nil, false, port.ErrNotFound
	}
	e = attempts[0]
	if pod := r.URL.Query().Get("pod"); pod != "" {
		found := false
		for _, a := range attempts {
			if a.PodName == pod {
				e, found = a, true
				break
			}
		}
		if !found {
			return archive.Execution{}, nil, false, port.ErrNotFound
		}
	}
	// List is shallow: it reads the execution rows and none of their children. The run page is
	// addressed by name — an id redirects here — so without this read every link led to a page with no
	// parameters, no options, no dependencies and "No play recap" over a recap the archive held. The
	// attempt is already chosen and already checked; Get only fills it in.
	full, err := s.Arc.Get(ctx, e.ID)
	if err != nil {
		return archive.Execution{}, nil, false, err
	}
	return full, attempts, false, nil
}

// maxAttemptsListed bounds the attempts read for one Job name. A Job's retries are its backoffLimit
// plus one, and a limit in the tens is already a job somebody should look at rather than scroll.
const maxAttemptsListed = 20

// executionCanonical is where a run read by id belongs: its Job's name, plus the pod when the Job ran
// more than once and this was not its newest attempt — the one case where the name alone would open a
// different run than the bookmark did.
func (s *Server) executionCanonical(r *http.Request, e archive.Execution) string {
	if e.JobName == "" {
		return ""
	}
	u := executionURL(e.JobName, e.ID)
	page, err := s.Arc.List(r.Context(), archive.ExecutionQuery{JobName: e.JobName, Limit: 1})
	if err == nil && len(page.Items) == 1 && page.Items[0].ID != e.ID {
		u += "?pod=" + url.QueryEscape(e.PodName)
	}
	return u
}

// reservedJobNames are the path segments under /jobs/ that are routes rather than jobs. A job by one of
// these names would be unreachable by name — the literal route wins — so the save refuses it.
var reservedJobNames = map[string]bool{"new": true}

// isReservedJobName reports a name the URL scheme cannot address.
func isReservedJobName(name string) bool {
	return reservedJobNames[strings.ToLower(name)]
}
