package ui

import (
	"net/http"
	"net/url"
	"strings"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// The Activity screen's filters: which job, what came of it, and which runtime ran it.
//
// **Two of the three are not archive queries at all, and that is the interesting part.** The archive is
// shared with KubeCron and knows nothing about krow's model: it stores a source key — a definition id — and
// no name, no runtime, no organisation. So a filter on a job's name or its runtime is answered here, by
// asking krow's own store which definitions match and passing their ids as the archive's source-key set.
//
// That set is the same mechanism the access-control scope uses, which makes the composition of the two the
// thing to get right. It composes safely for one reason worth stating plainly: the ids can only come from a
// **scoped** read of the definition store, so a filter can only ever narrow what the reader could already
// see. There is no code path here that widens a set, and there must not be one — a filter that reached past
// the scope would be an access-control bypass wearing a search box.
//
// The visible consequence is that a name or runtime filter hides *observed* executions — pods that carry no
// krow definition. That is correct rather than a gap: they have no definition, so they have no name to match
// and no runtime to be. The phase filter, which the archive answers itself, keeps showing them.
type ActivityFilter struct {
	// Name is a case-insensitive substring, matched against both the DNS name and the display name.
	//
	// A substring rather than a select of every definition: the list is unbounded, and the reason to reach
	// for this filter is usually a name half-remembered.
	Name string
	// Phase is one of archive's three terminal outcomes, or empty for all of them.
	Phase string
	// Runtime is a catalog runtime name — "the techno" — matched exactly, because it comes from a select.
	Runtime string
}

// Active reports whether anything is filtered, so the screen can say so.
func (f ActivityFilter) Active() bool {
	return f.Name != "" || f.Phase != "" || f.Runtime != ""
}

// Query is the filter as a query string, without a leading "?" and already escaped.
//
// It exists because the row list pages by cursor through a second request, and a page 2 that dropped the
// filter would silently mix unfiltered rows into a filtered table — the worst of the failure modes here,
// because it looks like data rather than like a bug.
func (f ActivityFilter) Query() string {
	v := url.Values{}
	if f.Name != "" {
		v.Set("name", f.Name)
	}
	if f.Phase != "" {
		v.Set("phase", f.Phase)
	}
	if f.Runtime != "" {
		v.Set("runtime", f.Runtime)
	}
	return v.Encode()
}

// parseActivityFilter reads the filter from a query string.
//
// An unrecognised phase is dropped rather than refused. It can only arrive from a hand-edited URL — the
// control is a select — and dropping it leaves the screen honest, because the select then shows "Any
// outcome", which is what the reader is being given.
func parseActivityFilter(q url.Values) ActivityFilter {
	f := ActivityFilter{
		Name:    strings.TrimSpace(q.Get("name")),
		Runtime: strings.TrimSpace(q.Get("runtime")),
	}
	switch archive.Phase(strings.TrimSpace(q.Get("phase"))) {
	case archive.PhaseSucceeded:
		f.Phase = string(archive.PhaseSucceeded)
	case archive.PhaseFailed:
		f.Phase = string(archive.PhaseFailed)
	case archive.PhaseUnknown:
		f.Phase = string(archive.PhaseUnknown)
	}
	return f
}

// activityFilter reads the filter from the request and drops anything the controls cannot display.
//
// That last part is the point, and it is the dashboard rule applied to a filter: **the screen must not filter
// by something the screen does not show.** A runtime that is not in the catalog — a stale bookmark from before
// a version was retired, a hand-edited URL — filtered the table to nothing while the select, having no option
// with that value, sat on "Any runtime". Nothing was wrong except that the page said the opposite of what it
// had done, which is the failure mode that gets read as "the archive lost my runs".
//
// Parsing stays a pure function of the query string; only this needs the catalog.
func (s *Server) activityFilter(r *http.Request) ActivityFilter {
	f := parseActivityFilter(r.URL.Query())
	f.Runtime = s.displayableRuntime(f.Runtime)
	return f
}

// displayableRuntime resolves a filter's runtime value to something the control can show.
//
// Three outcomes, and the middle one is why this is not a plain membership test. A value naming a
// family survives. A value naming a *versioned* runtime — every bookmark made while the filter was
// per-version, and every link anybody has already shared — is folded up to that runtime's family
// rather than dropped, so those URLs keep answering the question they were saved to answer.
// Anything else is dropped, which is the pre-existing rule.
func (s *Server) displayableRuntime(want string) string {
	if want == "" || want == customImageRuntime {
		return want
	}
	idx := s.runtimeFamilyIndex()
	for _, opt := range idx.Options {
		if opt.Value == want {
			return want
		}
	}
	if family, ok := idx.Of[want]; ok {
		return family
	}
	return ""
}

// filterExecutions builds the archive query for a filtered Activity read.
//
// The order is the rule: visibleSources first, always, so that every later step is working inside the set
// the reader is entitled to. Inverting it — filtering first and scoping the result — would produce the same
// rows today and would be one careless edit away from not doing.
func (s *Server) filterExecutions(r *http.Request, q archive.ExecutionQuery, f ActivityFilter) (archive.ExecutionQuery, error) {
	q, err := s.visibleSources(r, q)
	if err != nil {
		return q, err
	}
	if f.Phase != "" {
		q.Phases = []archive.Phase{archive.Phase(f.Phase)}
	}
	if f.Name == "" && f.Runtime == "" {
		return q, nil
	}

	// Scoped, and this is the read that makes the whole file safe: List cannot return a definition outside
	// the caller's scope, so the ids below are a subset of what visibleSources would have allowed even when
	// it allowed everything.
	defs, err := s.Defs.List(r.Context(), "", s.scope(r))
	if err != nil {
		return q, err
	}
	family := s.runtimeFamilyIndex().Of
	keys := make([]string, 0, len(defs))
	for _, d := range defs {
		if !matchesRuntime(d.Spec.Runtime, f.Runtime, family) || !matchesName(d, f.Name) {
			continue
		}
		keys = append(keys, d.UID)
	}
	// Restricted even when nothing matched, for the same reason visibleSources is: an empty set must mean
	// no rows. Treating "matched nothing" as "no filter" would answer a search for a job that does not
	// exist with every run in the archive.
	q.SourceKeys = keys
	q.RestrictToSourceKeys = true
	return q, nil
}

// customImageRuntime is the filter value for a job that names its own image instead of a catalog entry.
//
// Offered as a choice because without it those jobs are unreachable from this filter: every catalog name
// excludes them, so "which of my jobs run a pinned image of their own" would have no answer. It cannot
// collide with a catalog name — a runtime is a DNS-ish name and this is not one.
const customImageRuntime = "@custom-image"

// matchesName is the "Job" filter, shared by Activity and Definitions.
//
// Shared rather than written twice because the two screens are read against each other: the same
// term typed on both is expected to describe the same set of jobs, and a substring rule that drifted
// on one side would make the pair quietly disagree — the sort of difference nobody reports as a bug
// and everybody works around.
//
// Both names are searched. The DNS name is what the cluster shows and what an operator recognises;
// the display name is what the person who wrote the job called it. Matching only one of them makes a
// job unfindable by the name its reader actually knows.
func matchesName(d model.Definition, want string) bool {
	needle := strings.ToLower(strings.TrimSpace(want))
	if needle == "" {
		return true
	}
	return strings.Contains(strings.ToLower(d.Name), needle) ||
		strings.Contains(strings.ToLower(d.Spec.DisplayName), needle)
}

// matchesRuntime is the "Runtime" filter, shared by Activity and Definitions.
//
// family maps the runtime a definition pins to the technology the control offers, and it is a
// parameter rather than a catalog lookup because this file must stay callable without one — the
// same reason parseActivityFilter is a pure function of the query string.
//
// A definition pinning a runtime the catalog no longer has matches no family, and that is the
// deliberate answer rather than an oversight: the filter shows what the catalog can name, and such
// a definition is already reported as unlaunchable on its own page. Matching it under a family
// guessed from its name would put "python" over a job whose runtime krow cannot resolve.
func matchesRuntime(sel model.RuntimeSelector, want string, family map[string]string) bool {
	switch want {
	case "":
		return true
	case customImageRuntime:
		return sel.Kind == model.RuntimeCustomImage
	default:
		return sel.Kind == model.RuntimeCatalog && family[sel.Ref] == want
	}
}
