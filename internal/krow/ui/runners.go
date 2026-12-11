package ui

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"krow/internal/archive"
)

// The Runners screen: what ARC's ephemeral runner pods did, read out of krow's archive.
//
// This screen exists because of one property of the thing it reports on. krow does not run
// GitHub Actions runners any more — ARC does — and **ARC keeps no history**: a runner pod is
// created for one job, it is deleted when that job ends, and with it go its logs, its exit code
// and the fact that it existed at all. The archiving watcher observes those pods on their way
// out and writes a row under archive.SourceKindObserved; this page is the only place that row
// is ever readable. Nothing here is a second copy of something GitHub has.
//
// Three consequences shape every decision below, and each is the opposite of how the Activity
// screen works.
//
//  1. **An observed row has no definition.** No spec hash, no parameters, no options, no
//     runtime, and no owning organisation. Everything the archive knows about the workload is
//     the pod's own labels, which the watcher flattens into SourceKey/SourceName — the ARC
//     scale set. So the summary groups by scale set, and there is no name filter, no runtime
//     filter and no link to a definition page, because there is no definition to link to.
//
//  2. **It has no owner, so it cannot be scoped — see mayReadObservedRuns.**
//
//  3. **Its logs are expected to be missing sometimes.** ARC deletes the pod the moment the job
//     finishes, which is a race the watcher can lose. LogStateMissing is therefore an ordinary
//     outcome here rather than an incident, and the one thing it must never do is render as a
//     run with an empty log — see runnerLogNotes.
//
// The overview's rule governs the numbers, unchanged: a figure that cannot be computed is never
// rendered as a number. No runs is "—" and not 0%, an Unknown phase is its own colour and is
// never folded into failures, and the whole page is qualified by the archiving watcher's state,
// because every figure on it is downstream of that component.

// runnerScanLimit bounds the *discovery* read: how far back through the window krow looks to
// find out which scale sets exist.
//
// The archive has no "distinct source keys" query and deliberately should not grow one for a
// screen — the whole read side is keyset pagination plus grouped aggregates, and a DISTINCT over
// an unbounded window is the shape that turns a status page into the outage. So discovery is a
// bounded page of rows, and the *figures* are then computed by StatsBySource over the keys it
// found: exact counts for every scale set discovered, rather than partial counts for all of them.
// Partial counts would be the worse trade, because they are a number that looks like an answer.
//
// 500 because an observed row is small — no parameters, no options, no dependencies, no host
// results, since an ARC pod carries none of krow's annotations — and because a scale set busy
// enough to matter appears in the newest 500 runs of any window. When the scan is capped the
// screen says so rather than implying the list is complete; see RunnersView.Partial.
const runnerScanLimit = 500

// runnerPageLimit is one page of the table, matching the Activity screen so the two feel alike.
const runnerPageLimit = 50

// RunnersView is everything the Runners screen renders.
type RunnersView struct {
	Window  DashboardWindow
	Windows []DashboardWindow

	// Recording describes the archiving watcher. First on the page and stated rather than
	// assumed, for the reason the overview states it: every figure below is only as true as
	// this one, and it matters *more* here — a watcher that missed a runner pod has not
	// delayed a row, it has lost the only record that will ever exist.
	Recording Recording

	// Partial says the discovery scan hit runnerScanLimit, so a scale set that ran only early in
	// the window may be missing from the filter's choices. Said out loud, because a picker that
	// silently omits an option reads as "that scale set never ran".
	Partial bool

	Rows       []RunnerRow
	NextCursor string
	// Endpoint is the paging URL with the window and the filter already in it, assembled in Go
	// so the template never concatenates a query string — see runnerRowsEndpoint.
	Endpoint string

	Filter RunnerFilter
	// ScaleSetOptions is the choice list for the scale-set filter, built from what the
	// discovery scan actually found. The screen must not offer to filter by something it
	// cannot show, which is the rule the Activity runtime filter was fixed to obey.
	ScaleSetOptions []ScaleSetOption
	// Filtered says the rows are a filtered set, so an empty table can say *which* kind of
	// empty it is. "No runner has run" and "no runner matches" are different facts and only
	// one of them is about the cluster.
	Filtered bool
}

// ScaleSetOption is one entry in the scale-set picker: the archive's source key, labelled with
// the name a person recognises.
type ScaleSetOption struct {
	Value string
	Label string
}

// RunnerRow is one archived runner pod.
//
// It embeds ExecutionRow rather than restating it, so the timestamp, duration and phase
// formatting is the one used by every other table in the product — two tables that format a
// duration differently are two tables a reader compares wrongly.
type RunnerRow struct {
	ExecutionRow
	// ScaleSet is the display name, resolved separately from ExecutionRow.Definition: that
	// field falls back to "(unowned)", which is true of every row on this screen and therefore
	// says nothing on it.
	ScaleSet  string
	Namespace string
	// LogNote is the sentence explaining a log state that is not "readable", empty otherwise.
	//
	// It is the reason this type exists. A row whose LogState is `missing` has no output and
	// never will, and rendering it as an ordinary row with an empty log area would be a lie
	// told by omission — the reader would take it for a runner that printed nothing.
	LogNote string

	// RunURL is where this run can be read at the forge, absolute, or empty when nothing is
	// configured for its scale set.
	//
	// The one link on the screen that leaves krow, and the answer to the question an observed row
	// cannot answer for itself. A runner pod carries no definition, no parameters and no owner:
	// krow can say a runner ran, for how long and how it ended, and nothing at all about *what*.
	// The forge knows all of it, keeps it under its own retention and renders it better than a
	// second viewer here ever would — so the useful thing to hold is the way back, not a copy.
	//
	// The repository's Actions list rather than the individual run, and watch.ForgeLinks says why:
	// the object carrying the exact run also carries the runner's registration credential.
	//
	// Empty is common and is not a fault — a scale set nobody configured, a pod with no scale-set
	// label, every krow-authored occurrence. The screen renders the absence as plain text, never
	// as a dead link.
	RunURL string
	// RunName is what the link says: the repository, as `owner/repo`. Falls back to the URL, so a
	// link is never rendered with no text at all.
	RunName string
}

// runnerLogNotes explains a capture outcome in the terms this screen's reader needs: whether
// there is anything to open, and whether waiting would help.
//
// Deliberately not captureNotes, which describes the same states for a krow-authored job. The
// wording differs because the *cause* differs: a krow job's pod is deleted by a TTL krow chose,
// while an ARC runner pod is deleted by ARC the instant its job ends. "The pod was collected"
// is accurate for the first and mystifying for the second.
var runnerLogNotes = map[archive.LogState]string{
	archive.LogStateMissing: "ARC deleted the pod before its output could be read — this output " +
		"is gone, and no retry will recover it",
	archive.LogStateFailed:    "the capture itself broke; the run is recorded and its output is not",
	archive.LogStateExpired:   "retention dropped the shard holding it; the run is still recorded",
	archive.LogStateNone:      "no container ever started, so there was nothing to capture",
	archive.LogStateStored:    "",
	archive.LogStateTruncated: "over the 32 MiB cap — the head and the tail were kept",
}

// RunnerFilter is what this screen offers to narrow by: which scale set, and what came of it.
//
// Two filters and not three, and the missing one is the interesting one. Activity offers a job
// name and a runtime, both answered by asking krow's own store which definitions match. An
// observed row has no definition, so neither question has an answer here — which is why both
// controls are absent rather than present and empty.
//
// Both of these are answered by the archive itself: SourceKey and Phase are columns.
type RunnerFilter struct {
	// ScaleSet is an archive source key, matched exactly, because it comes from a select
	// populated with the keys the discovery scan found.
	ScaleSet string
	// Phase is one of the archive's three terminal outcomes, or empty for all of them.
	Phase string
}

// Active reports whether anything is filtered, so the screen can say so.
func (f RunnerFilter) Active() bool { return f.ScaleSet != "" || f.Phase != "" }

// parseRunnerFilter reads the filter from a query string.
//
// A pure function of the values, like parseActivityFilter: an unrecognised phase is dropped
// rather than refused, because it can only arrive from a hand-edited URL and dropping it leaves
// the select showing "Any outcome", which is then what the reader is actually being given.
func parseRunnerFilter(q url.Values) RunnerFilter {
	f := RunnerFilter{ScaleSet: strings.TrimSpace(q.Get("scaleset"))}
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

// displayableScaleSet drops a scale set the picker cannot display.
//
// The same rule the Activity runtime filter had to learn: **the screen must not filter by
// something the screen does not show.** A stale bookmark naming a scale set that has not run in
// this window would otherwise filter the table to nothing while the select, having no option
// with that value, sat on "Any scale set" — a page saying the opposite of what it had done,
// which is read as "the archive lost my runs".
func displayableScaleSet(want string, found []ScaleSetOption) string {
	if want == "" {
		return ""
	}
	for _, o := range found {
		if o.Value == want {
			return want
		}
	}
	return ""
}

// runnersHref is the page URL for one window, carrying the filter.
//
// The window switcher is a set of links, and a link that dropped the filter would silently widen
// what is on screen while the controls still claimed it was narrowed.
func runnersHref(f RunnerFilter, window string) string {
	v := url.Values{"source": {activitySourceRunners}}
	if window != "" {
		v.Set("window", window)
	}
	if f.ScaleSet != "" {
		v.Set("scaleset", f.ScaleSet)
	}
	if f.Phase != "" {
		v.Set("phase", f.Phase)
	}
	return "/executions?" + v.Encode()
}

// runnerRowsEndpoint is the paging URL, with the window and the filter already in it.
//
// Assembled here rather than in the template for the reason activityRowsEndpoint gives: the
// cursor is appended to this string by RunnerRows, and a template deciding between "?" and "&"
// gets it wrong on the day a second parameter is added — which is the day the bug is invisible,
// because a page 2 that dropped the window still returns rows.
func runnerRowsEndpoint(f RunnerFilter, window string) string {
	v := url.Values{"source": {activitySourceRunners}}
	if window != "" {
		v.Set("window", window)
	}
	if f.ScaleSet != "" {
		v.Set("scaleset", f.ScaleSet)
	}
	if f.Phase != "" {
		v.Set("phase", f.Phase)
	}
	return "/executions/-/rows?" + v.Encode()
}

// activitySourceRunners is the Activity screen's view of ARC's runner pods. It used to be a screen of
// its own at /runners; it is one source of the run history now, because a run is a run whoever
// created the pod, and a second list of runs with its own nav entry was a second place to look.
const activitySourceRunners = "runners"

// runnersMoved answers the old /runners and /runners/rows with the same view under Activity, keeping
// the window and the filter: a bookmark or a link pasted into a ticket still lands on what it showed.
func runnersMoved(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		q.Set("source", activitySourceRunners)
		http.Redirect(w, r, target+"?"+q.Encode(), http.StatusMovedPermanently)
	}
}

// runnerQuery is the archive query behind both the page and its paging fragment.
//
// One function so the two cannot drift: a fragment that forgot SourceKind would page a filtered
// table straight into krow's own job history, and every row it added would look plausible.
//
// **It deliberately never sets SourceKeys/RestrictToSourceKeys.** That field is the access
// control mechanism, and it cannot express this screen's rule — an observed row has no owning
// organisation, so there is no key set that means "yours". The rule is all-or-nothing and is
// applied before this is ever called; see mayReadObservedRuns.
func runnerQuery(f RunnerFilter, since time.Time, limit int, cursor string) archive.ExecutionQuery {
	q := archive.ExecutionQuery{
		SourceKind: archive.SourceKindObserved,
		SourceKey:  f.ScaleSet,
		Since:      &since,
		Limit:      limit,
		Cursor:     cursor,
	}
	if f.Phase != "" {
		q.Phases = []archive.Phase{archive.Phase(f.Phase)}
	}
	return q
}

// mayReadObservedRuns is the whole access-control decision for this screen, and it is a design
// decision rather than a shortcut.
//
// Every scoped read in krow takes a model.Scope, and the zero scope admits nothing. A scope is
// built from organisations. **An observed row belongs to no organisation** — nobody in this
// product created the pod, there is no definition behind it and no owner label on it — so there
// is no scope that can express "your runners", and no honest way to invent one. Showing the rows
// to every signed-in account would hand one tenant's CI activity (repository-shaped scale set
// names, timings, failure patterns) to another.
//
// So the screen is admin-only, which is exactly the rule mayReadExecution already applies to a
// single observed run: "an observed execution belongs to no organisation, so only an
// administrator may read it. Nobody else can claim it, and guessing which organisation it
// *should* belong to would be inventing an owner." This asks the same question of the whole
// screen, through the same mechanism, so the two cannot disagree.
//
// The route policy in guard.go is the primary control and this is a belt: a handler reached
// without its table entry, or with the wrong one, refuses rather than renders. Unrestricted is
// the right question rather than a role comparison because it is what the archive read would
// have been filtered by — with authentication off it is true, which is correct, since Guard
// passes everything through in that mode and the rest of the product is visible too.
func (s *Server) mayReadObservedRuns(r *http.Request) bool {
	return s.scope(r).Unrestricted()
}

// refuseObservedRuns is the belt's refusal.
//
// Plain text and not renderForbidden, because this path is only reached when the authorisation
// table is wrong: Guard renders the readable 403 for the ordinary case. An error naming the role
// and the reason is what a reviewer hitting this needs.
func (s *Server) refuseObservedRuns(w http.ResponseWriter, r *http.Request) {
	s.Logger.Warn("refused an observed-execution read outside an unrestricted scope",
		"path", r.URL.Path)
	http.Error(w, "This screen needs the admin role. A runner pod belongs to no krow "+
		"organisation, so there is no scope that can show you only your own.",
		http.StatusForbidden)
}

// runners renders the screen.
//
// A GET and read-only, like every screen here. There is nothing to press: krow neither creates
// these pods nor deletes them, and a cancel button over somebody else's controller would be a
// button that lies about who is in charge.
func (s *Server) runners(w http.ResponseWriter, r *http.Request) {
	if !s.mayReadObservedRuns(r) {
		s.refuseObservedRuns(w, r)
		return
	}
	ctx := r.Context()
	win := windowFor(r.URL.Query().Get("window"))
	since := s.Now().Add(-win.Span)

	v := RunnersView{Window: win, Windows: dashboardWindows}
	// First, and above the numbers, for the reason the overview puts it there: a reader who
	// sees "no runner failed" without knowing the watcher stopped yesterday has been misled by
	// a true sentence.
	v.Recording = s.recording()

	// Discovery feeds the filter's choices and nothing else now. It degrades rather than 500s:
	// the table below is a separate query and may well succeed, and a history with an
	// unpopulated filter beats an error page that answers nothing. The failure is logged rather
	// than shown, because "the filter offers fewer choices" is not a claim about the cluster —
	// which is exactly why the *scan cap* still is shown, and is a different thing.
	found, partial, err := s.observedScaleSets(ctx, since)
	if err != nil {
		s.Logger.Error("runners: discover scale sets", "err", err)
	}
	v.Partial = partial
	v.ScaleSetOptions = found

	f := parseRunnerFilter(r.URL.Query())
	f.ScaleSet = displayableScaleSet(f.ScaleSet, found)
	v.Filter = f
	v.Filtered = f.Active()
	v.Endpoint = runnerRowsEndpoint(f, win.Key)

	page, err := s.Arc.List(ctx, runnerQuery(f, since, runnerPageLimit, ""))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v.Rows = toRunnerRows(page.Items)
	v.NextCursor = page.NextCursor

	s.render(w, r, NextRunnersPage(s.nav(r, "Runner pods", "activity"), v))
}

// runnerRows is the paging fragment.
//
// The filter and the window are re-read from this request rather than remembered between them,
// like the Activity fragment: paging state on the server goes stale the moment two tabs are
// open, and page 2 of one filter arriving in the table of another is a bug that looks like data.
func (s *Server) runnerRows(w http.ResponseWriter, r *http.Request) {
	if !s.mayReadObservedRuns(r) {
		s.refuseObservedRuns(w, r)
		return
	}
	win := windowFor(r.URL.Query().Get("window"))
	since := s.Now().Add(-win.Span)
	// Not re-validated against the discovered set, and deliberately: this URL is built by the
	// page from a filter it already validated, revalidating would cost a second discovery scan
	// per page of rows, and the value can only ever *narrow* an exact source-key match on a
	// screen whose reader is unrestricted by construction.
	f := parseRunnerFilter(r.URL.Query())

	page, err := s.Arc.List(r.Context(),
		runnerQuery(f, since, runnerPageLimit, r.URL.Query().Get("cursor")))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, NextRunnerRows(toRunnerRows(page.Items), page.NextCursor, runnerRowsEndpoint(f, win.Key)))
}

// observedScaleSets discovers which scale sets ran in the window, newest first.
//
// The second return says the scan was capped — see runnerScanLimit for why discovery is bounded
// and why the figures built on top of it are not.
func (s *Server) observedScaleSets(ctx context.Context, since time.Time) ([]ScaleSetOption, bool, error) {
	page, err := s.Arc.List(ctx, archive.ExecutionQuery{
		SourceKind: archive.SourceKindObserved,
		Since:      &since,
		Limit:      runnerScanLimit,
	})
	if err != nil {
		return nil, false, err
	}
	seen := make(map[string]bool, 8)
	var out []ScaleSetOption
	for _, e := range page.Items {
		key := scaleSetKey(e)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ScaleSetOption{Value: key, Label: scaleSetName(e)})
	}
	// Alphabetical, because this list is a *picker*: the order rows arrived in makes a select
	// reshuffle between page loads, and a control whose options move cannot be used twice.
	slices.SortFunc(out, func(a, b ScaleSetOption) int { return strings.Compare(a.Label, b.Label) })
	return out, len(page.Items) >= runnerScanLimit && page.NextCursor != "", nil
}

// toRunnerRows flattens a page of observed executions into table lines.
func toRunnerRows(items []archive.Execution) []RunnerRow {
	out := make([]RunnerRow, 0, len(items))
	for _, e := range items {
		out = append(out, NewRunnerRow(e))
	}
	return out
}

// NewRunnerRow flattens one observed execution.
func NewRunnerRow(e archive.Execution) RunnerRow {
	return RunnerRow{
		ExecutionRow: NewExecutionRow(e),
		ScaleSet:     scaleSetName(e),
		Namespace:    e.Namespace,
		LogNote:      runnerLogNotes[e.LogState],
		RunURL:       e.ExternalRunURL,
		RunName:      firstNonEmpty(e.ExternalRunName, e.ExternalRunURL),
	}
}

// scaleSetKey is the archive key a runner pod is grouped under.
//
// SourceKey and not SourceName: the name is a label and two scale sets in two namespaces may
// share one, while the key is what the aggregates and the filter are keyed on. Falling back to
// the name keeps a row from a watcher that recorded only one of the two out of an "everything
// else" bucket it does not belong in.
func scaleSetKey(e archive.Execution) string {
	return firstNonEmpty(e.SourceKey, e.SourceName)
}

// scaleSetName is what a person reads.
//
// The last fallback is the namespace and not "(unowned)", which is what ExecutionRow uses:
// every row on this screen is unowned, so that word distinguishes nothing here — while the
// namespace at least names where to go and look.
func scaleSetName(e archive.Execution) string {
	return firstNonEmpty(e.SourceName, e.SourceKey, e.Namespace, "unlabelled")
}
