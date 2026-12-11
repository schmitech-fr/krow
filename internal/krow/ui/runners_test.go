package ui

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// The Runners screen, tested where it can be wrong in ways nobody would report as a bug.
//
// Both of its risks come from observing somebody else's pods rather than krow's own. A run whose
// output ARC deleted must not look like a run that printed nothing; and a run krow could not
// identify must not render as a link to nowhere. Neither would fail a render test that only
// checked the page came back.
//
// It used to carry a third set, about a summary card above the table — a rate with no sample, a
// doubt rendered as a fact, an absence rendered as a zero. The card is gone: it restated the rows
// below it, and its empty state fired at the same moment as theirs.

// observedArchive is an ArchiveReader over a fixed set of observed executions.
//
// It filters on the fields this screen actually sets — kind, key, phase — rather than returning
// everything, because the assertions below are about what reaches the screen and a stub that
// ignored the query would make every one of them pass vacuously.
type observedArchive struct {
	runs []archive.Execution
}

func (a observedArchive) Get(context.Context, string) (archive.Execution, error) {
	return archive.Execution{}, archive.ErrNotFound
}

func (a observedArchive) List(_ context.Context, q archive.ExecutionQuery) (archive.ExecutionPage, error) {
	var out []archive.Execution
	for _, e := range a.runs {
		if q.SourceKind != "" && e.SourceKind != q.SourceKind {
			continue
		}
		if q.SourceKey != "" && e.SourceKey != q.SourceKey {
			continue
		}
		if len(q.Phases) > 0 {
			match := false
			for _, p := range q.Phases {
				if e.Phase == p {
					match = true
				}
			}
			if !match {
				continue
			}
		}
		out = append(out, e)
	}
	return archive.ExecutionPage{Items: out}, nil
}

func (a observedArchive) Stats(context.Context, archive.SourceKind, string, time.Time) (archive.ExecutionStats, error) {
	return archive.ExecutionStats{}, nil
}

func (a observedArchive) StatsBySource(_ context.Context, kind archive.SourceKind, keys []string,
	_ time.Time,
) (map[string]archive.ExecutionStats, error) {
	out := map[string]archive.ExecutionStats{}
	for _, k := range keys {
		st := out[k]
		for _, e := range a.runs {
			if e.SourceKind != kind || e.SourceKey != k {
				continue
			}
			st.Total++
			switch e.Phase {
			case archive.PhaseSucceeded:
				st.Succeeded++
			case archive.PhaseFailed:
				st.Failed++
			default:
				st.Unknown++
			}
		}
		out[k] = st
	}
	return out, nil
}

func (a observedArchive) LatestBySource(_ context.Context, kind archive.SourceKind, keys []string,
) (map[string]archive.Execution, error) {
	out := map[string]archive.Execution{}
	for _, k := range keys {
		for _, e := range a.runs {
			if e.SourceKind == kind && e.SourceKey == k {
				out[k] = e
				break
			}
		}
	}
	return out, nil
}

// runnersStubIdentity makes Server.scope take the authenticated path. The embedded interface is
// nil and nothing here calls a method on it: the refusal happens before any store is touched,
// which is itself worth having asserted.
type runnersStubIdentity struct{ IdentityStore }

func observedRun(key, name string, phase archive.Phase, logs archive.LogState) archive.Execution {
	return archive.Execution{
		ID:         "01J" + key + string(phase),
		SourceKind: archive.SourceKindObserved,
		SourceKey:  key,
		SourceName: name,
		Namespace:  "arc-runners",
		PodName:    name + "-abc12",
		Phase:      phase,
		LogState:   logs,
		CreatedAt:  time.Now().Add(-time.Hour),
		DurationMS: 42_000,
	}
}

func runnersServer(runs ...archive.Execution) *Server {
	return &Server{
		Logger: slog.New(slog.DiscardHandler),
		Arc:    observedArchive{runs: runs},
	}
}

// getRunners drives the real handler, so the middleware-free assertions below are still about a
// response and not about a view model somebody built by hand.
func getRunners(t *testing.T, s *Server, query string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/runners"+query, nil)
	w := httptest.NewRecorder()
	s.runners(w, r)
	return w
}

// TestARunnerWhoseOutputARCDeletedSaysSoRatherThanLookingEmpty.
//
// The failure this screen is most exposed to. ARC deletes the pod the instant its job ends, so
// LogStateMissing is ordinary here rather than exceptional — and a row rendered without a word
// about it is read as a runner that ran and printed nothing, which is a different and much
// less alarming fact than "this output no longer exists anywhere".
func TestARunnerWhoseOutputARCDeletedSaysSoRatherThanLookingEmpty(t *testing.T) {
	row := NewRunnerRow(observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateMissing))

	if row.LogNote == "" {
		t.Fatal("a row whose logs are missing carries no note; it renders as a run with an " +
			"empty log, which is a different claim from the one the archive is making")
	}
	if !strings.Contains(row.LogNote, "ARC") || !strings.Contains(row.LogNote, "gone") {
		t.Errorf("the note is %q; it has to name the cause and say the output is unrecoverable, "+
			"or it reads as something a reload might fix", row.LogNote)
	}
	if row.LogClass != "fail" {
		t.Errorf("log class = %q for a missing capture, want fail", row.LogClass)
	}

	// And it has to survive into the HTML, because a note on a struct nobody renders is a note.
	html := render(t, NextRunnerRows([]RunnerRow{row}, "", "/runners/rows"))
	if !strings.Contains(html, "ARC deleted the pod") {
		t.Errorf("the rendered row does not say the output is gone:\n%s", html)
	}

	// A stored capture says nothing, because there is nothing to say and a note on every row is
	// a note nobody reads.
	if note := NewRunnerRow(observedRun("k1", "arc", archive.PhaseSucceeded, archive.LogStateStored)).LogNote; note != "" {
		t.Errorf("a readable capture carries the note %q", note)
	}
}

// TestTheRunnersPageIsQualifiedByTheArchivingState.
//
// Every figure on this page is downstream of the archiving watcher, and here that dependence is
// total: a runner pod the watcher missed leaves no trace anywhere, because ARC keeps nothing.
// So a stopped watcher has to be stated above the numbers rather than inferable from them.
func TestTheRunnersPageIsQualifiedByTheArchivingState(t *testing.T) {
	body := getRunners(t, runnersServer(), "").Body.String()

	if !strings.Contains(body, "Archiving:") {
		t.Errorf("the page does not state the archiving state at all:\n%s", body)
	}
	// With no watcher wired the honest answer is "not wired", which is not the same as fine —
	// and the counts must not be rendered as zeros beside it.
	if !strings.Contains(body, "not wired") {
		t.Errorf("a build with no watcher does not say so:\n%s", body)
	}
	if strings.Contains(body, "0 archived") {
		t.Error("a build with no watcher reported 0 archived, which is a count from a component " +
			"that is not counting")
	}
}

// TestAnEmptyRunnersScreenSaysWhichKindOfEmptyItIs.
//
// "No runner has run" and "no runner matches this filter" are different facts and only one of
// them is about the cluster. Leaving the reader to work out which is how a filter set an hour
// ago is read as an outage.
func TestAnEmptyRunnersScreenSaysWhichKindOfEmptyItIs(t *testing.T) {
	unfiltered := getRunners(t, runnersServer(), "").Body.String()
	if !strings.Contains(unfiltered, "No runner pod archived") {
		t.Errorf("an empty window does not say it is empty:\n%s", unfiltered)
	}
	// Once, and only once. There used to be a summary card above the table with an empty state
	// of its own, so an empty window printed two sentences saying the same thing, stacked. The
	// card is gone, and this is what keeps a second one from coming back.
	if n := strings.Count(unfiltered, "No runner pod archived"); n != 1 {
		t.Errorf("an empty window renders %d notes; a screen with nothing on it needs one "+
			"sentence:\n%s", n, unfiltered)
	}

	s := runnersServer(observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateStored))
	filtered := getRunners(t, s, "?scaleset=k1&phase=Failed").Body.String()
	if !strings.Contains(filtered, "matches this filter") {
		t.Errorf("a filtered empty table does not say the filter is why:\n%s", filtered)
	}
	// The scale set stays among the filter's options even when nothing matches: a picker that
	// drops the choice you just made cannot be used to undo it.
	if !strings.Contains(filtered, "arc-linux-x64") {
		t.Errorf("the summary was filtered away with the rows; it describes the window, not the "+
			"filter:\n%s", filtered)
	}
}

// TestAReaderWhoIsNotAnAdministratorIsRefusedTheRunnersScreen.
//
// The design decision behind this screen. An observed row has no owning organisation, so there
// is no model.Scope that can express "your runners" — and every scoped read in krow takes one.
// Showing the rows to any signed-in account would hand one tenant the shape of another tenant's
// CI: which repositories build, how often, and when they break.
//
// The route policy in guard.go is the primary control; this asserts the belt inside the handler,
// which is what refuses if that table entry is ever wrong.
func TestAReaderWhoIsNotAnAdministratorIsRefusedTheRunnersScreen(t *testing.T) {
	s := runnersServer(observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateStored))
	s.Identity = runnersStubIdentity{}

	viewer := &model.Principal{
		Account:  model.Account{ObjectMeta: model.ObjectMeta{UID: "1"}, Role: model.RoleViewer},
		OrgRoles: map[string]model.Role{"org-a": model.RoleViewer},
	}
	for _, route := range []struct {
		name string
		call func(http.ResponseWriter, *http.Request)
		path string
	}{
		{"page", s.runners, "/runners"},
		{"rows", s.runnerRows, "/runners/rows"},
	} {
		t.Run(route.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, route.path, nil)
			r = r.WithContext(withPrincipal(r.Context(), viewer))
			w := httptest.NewRecorder()
			route.call(w, r)

			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body: %s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "arc-linux-x64") {
				t.Error("the refusal leaked a scale set name, which is the tenant-shaped part " +
					"of what this screen holds")
			}
			if !strings.Contains(w.Body.String(), "admin") {
				t.Errorf("the refusal does not name the role that would work: %q", w.Body.String())
			}
		})
	}

	// An administrator reads everything, because an admin's scope is unrestricted — the same
	// answer mayReadExecution gives for one observed run.
	admin := &model.Principal{Account: model.Account{ObjectMeta: model.ObjectMeta{UID: "2"}, Role: model.RoleAdmin}}
	r := httptest.NewRequest(http.MethodGet, "/runners", nil)
	r = r.WithContext(withPrincipal(r.Context(), admin))
	w := httptest.NewRecorder()
	s.runners(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "arc-linux-x64") {
		t.Errorf("an administrator was not shown the runners: status %d", w.Code)
	}
}

// TestWithAuthenticationDisabledTheRunnersScreenStillRenders.
//
// The case that fails *closed* and would therefore be blamed on something else. Guard passes
// every request through when there is no identity store — the default — so there is no principal
// to derive a scope from, and a screen that asked for a role instead of asking the scope would be
// blank in the configuration most installs run.
func TestWithAuthenticationDisabledTheRunnersScreenStillRenders(t *testing.T) {
	s := runnersServer(observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateStored))
	if w := getRunners(t, s, ""); w.Code != http.StatusOK {
		t.Fatalf("status = %d with authentication off; body: %s", w.Code, w.Body.String())
	}
}

// TestTheRunnersQueryAsksOnlyForObservedRowsAndNeverRestrictsBySourceKey.
//
// Two halves of one rule. Dropping SourceKind would page krow's own job history into a table
// headed "Scale set", and every row would look plausible. Setting the access-control field would
// be worse: it would look like the screen was scoped when there is nothing to scope it by, and
// the next reader would trust it.
func TestTheRunnersQueryAsksOnlyForObservedRowsAndNeverRestrictsBySourceKey(t *testing.T) {
	q := runnerQuery(RunnerFilter{ScaleSet: "k1", Phase: "Failed"}, time.Now().Add(-time.Hour), 50, "cur")

	if q.SourceKind != archive.SourceKindObserved {
		t.Errorf("source kind = %q, want %q", q.SourceKind, archive.SourceKindObserved)
	}
	if q.RestrictToSourceKeys || q.SourceKeys != nil {
		t.Error("the runners query set the access-control fields. They cannot express this " +
			"screen's rule — an observed row has no organisation — and setting them makes the " +
			"read look scoped when the real control is the admin-only route policy")
	}
	if q.SourceKey != "k1" || len(q.Phases) != 1 || q.Phases[0] != archive.PhaseFailed {
		t.Errorf("the filter did not reach the query: %+v", q)
	}
	if q.Since == nil {
		t.Error("the query carries no window, so the page would answer for all time while the " +
			"switcher above it named a window")
	}
}

// TestPagingCarriesTheWindowAndTheFilter.
//
// A page 2 that dropped either would silently mix unfiltered rows into a filtered table — the
// worst failure mode here, because it looks like data rather than like a bug.
func TestPagingCarriesTheWindowAndTheFilter(t *testing.T) {
	endpoint := runnerRowsEndpoint(RunnerFilter{ScaleSet: "k1", Phase: "Failed"}, "7d")
	next := withCursor(endpoint, "cursor-1")

	u, err := url.Parse(next)
	if err != nil {
		t.Fatalf("the paging endpoint is not a URL: %v", err)
	}
	q := u.Query()
	for field, want := range map[string]string{
		"scaleset": "k1", "phase": "Failed", "window": "7d", "cursor": "cursor-1",
	} {
		if got := q.Get(field); got != want {
			t.Errorf("paging URL %q lost %s: got %q, want %q", next, field, got, want)
		}
	}

	// And the window switcher's own links carry the filter, or changing the window would widen
	// what is on screen while the controls still claimed it was narrowed.
	href := runnersHref(RunnerFilter{ScaleSet: "k1"}, "30d")
	if !strings.Contains(href, "scaleset=k1") || !strings.Contains(href, "window=30d") {
		t.Errorf("the window link is %q; it must carry both", href)
	}
}

// TestAScaleSetTheScreenCannotShowIsNotFilteredBy.
//
// The rule the Activity runtime filter had to learn. A stale bookmark naming a scale set that
// has not run in this window would filter the table to nothing while the select, having no
// option with that value, sat on "Any scale set" — a page saying the opposite of what it did,
// which gets reported as "the archive lost my runs".
func TestAScaleSetTheScreenCannotShowIsNotFilteredBy(t *testing.T) {
	found := []ScaleSetOption{{Value: "k1", Label: "arc-linux-x64"}}

	if got := displayableScaleSet("k1", found); got != "k1" {
		t.Errorf("a scale set the picker offers was dropped: %q", got)
	}
	if got := displayableScaleSet("k-retired", found); got != "" {
		t.Errorf("a scale set the picker cannot show survived as %q", got)
	}

	// End to end: the filter is gone from the rendered controls and from the paging endpoint,
	// so nothing downstream keeps applying it.
	s := runnersServer(observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateStored))
	body := getRunners(t, s, "?scaleset=k-retired").Body.String()
	if strings.Contains(body, "k-retired") {
		t.Errorf("the dropped filter is still on the page:\n%s", body)
	}
	if !strings.Contains(body, "arc-linux-x64") {
		t.Errorf("the row list was filtered by a value the screen does not show:\n%s", body)
	}
}

// TestAnUnparseableOutcomeLeavesTheScreenHonest. An unrecognised phase can only come from a
// hand-edited URL; dropping it leaves the select on "Any outcome", which is then what the reader
// is actually being given.
func TestAnUnparseableOutcomeLeavesTheScreenHonest(t *testing.T) {
	f := parseRunnerFilter(url.Values{"phase": {"Pending"}, "scaleset": {" k1 "}})
	if f.Phase != "" {
		t.Errorf("phase = %q for a value the control cannot display", f.Phase)
	}
	if f.ScaleSet != "k1" {
		t.Errorf("scale set = %q; surrounding space came from a URL and is not part of a key", f.ScaleSet)
	}
	// Active decides whether an empty table blames the filter or the cluster, so a filter that
	// survived parsing has to report itself as one.
	if !f.Active() {
		t.Error("a filter naming a scale set reports itself inactive; an empty table would then " +
			"tell the reader nothing ran, when what happened is that nothing matched")
	}
	if parseRunnerFilter(url.Values{}).Active() {
		t.Error("an empty query string produced an active filter")
	}
}

// TestHiddenColumnsMatchTheirHeadersOnTheRunnersTables.
//
// The narrow layout drops columns with a class on both the <th> and its <td>. Hide a header
// without its cell and every row shifts one column left, silently, with plausible values under
// the wrong headings. It renders without error and it is wrong, so nothing but a test catches it.
func TestHiddenColumnsMatchTheirHeadersOnTheRunnersTables(t *testing.T) {
	v := RunnersView{
		Window:  windowFor("24h"),
		Windows: dashboardWindows,
		Rows:    []RunnerRow{NewRunnerRow(observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateStored))},
	}
	html := render(t, NextRunnersPage(Nav{}, v))

	for i, table := range tablesIn(html) {
		headers, cells := hiddenHeaders(table), hiddenCells(table)
		if headers == 0 && cells == 0 {
			continue
		}
		if headers != cells {
			t.Errorf("table %d hides %d header(s) but %d cell(s): the columns below the headings "+
				"would be shifted", i, headers, cells)
		}
	}
}

// TestARunnerRowLinksToTheExistingExecutionPage.
//
// There is deliberately no second log viewer here. The execution page already renders the tail,
// the sections and the download with the log-state wording this screen depends on, and a copy of
// it is a second place for that wording to drift from the archive's meaning.
func TestARunnerRowLinksToTheExistingExecutionPage(t *testing.T) {
	row := NewRunnerRow(observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateStored))
	html := render(t, NextRunnerRows([]RunnerRow{row}, "", "/runners/rows"))

	if !strings.Contains(html, `href="/executions/`+row.ID+`"`) {
		t.Errorf("the row does not link to the execution page:\n%s", html)
	}
}

// TestTheRunnersRoutePolicyIsAdminIfItExists.
//
// The table in guard.go is the primary control and is not this file's to write — the route is
// registered and policed by the composition of handlers.go and guard.go, and
// TestEveryRouteHasAnExplicitPolicy already fails the build if a route is registered without an
// entry. What this adds is the *level*: if the entry is ever softened to viewer or operator, one
// tenant starts reading another tenant's CI activity, and nothing else in the suite would notice.
func TestTheRunnersRoutePolicyIsAdminIfItExists(t *testing.T) {
	for _, pattern := range []string{"GET /runners", "GET /runners/rows"} {
		p, ok := policyFor(pattern)
		if !ok {
			continue // not wired into the mux yet; the mux-driven test owns that direction
		}
		if p.public || p.signed || p.need != model.RoleAdmin {
			t.Errorf("%q requires %q (public=%v signed=%v). It has to be admin: an observed row "+
				"has no owning organisation, so no scope can narrow this screen to the caller's "+
				"own runners, and any lower level shows every tenant's CI to every other tenant.",
				pattern, p.need, p.public, p.signed)
		}
	}
}

// TestARunnerRowLeadsWithTheRunAtTheForge.
//
// The link out is the answer to the question an observed row cannot answer for itself. A runner pod
// has no definition, no parameters and no owner, so this screen can say a runner ran, how long it
// took and how it ended — and nothing at all about *what*. The forge has the rest, keeps it under
// its own retention and renders it better than a second viewer here would.
//
// Three assertions and the third is the one worth having. It links; it says what it links to; and a
// row with no link renders text rather than an anchor, because ARC deletes the object carrying the
// run's identity at the same moment as the pod — so "no link" is an ordinary outcome and a dead
// link would move a failure this screen can explain into a browser tab that cannot.
func TestARunnerRowLeadsWithTheRunAtTheForge(t *testing.T) {
	e := observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateStored)
	e.ExternalRunURL = "https://github.com/acme/widgets/actions"
	e.ExternalRunName = "acme/widgets"

	html := render(t, NextRunnerRows([]RunnerRow{NewRunnerRow(e)}, "", "/runners/rows"))
	if !strings.Contains(html, `href="`+e.ExternalRunURL+`"`) {
		t.Errorf("the row does not link to the run at the forge:\n%s", html)
	}
	if !strings.Contains(html, "acme/widgets") {
		t.Errorf("the link does not say which run it leads to:\n%s", html)
	}
	// It leaves the product, so it leaves the tab — and it must not carry the path of an
	// admin-only screen to the forge as a referrer.
	if !strings.Contains(html, `rel="noopener noreferrer"`) {
		t.Errorf("the outbound link carries no rel:\n%s", html)
	}

	without := render(t, NextRunnerRows(
		[]RunnerRow{NewRunnerRow(observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateStored))},
		"", "/runners/rows"))
	if strings.Contains(without, "/actions") {
		t.Errorf("a row with no recorded run rendered a link anyway:\n%s", without)
	}
	if !strings.Contains(without, "no repository linked") {
		t.Errorf("a row with no recorded run does not say so; an empty cell reads as a run "+
			"nobody named rather than one krow never learned:\n%s", without)
	}
}

// TestARunLinkWithNoNameStillHasSomethingToClick.
//
// ExternalRunName is a display string and ExternalRunURL is the thing that works. A row holding the
// second and not the first is what a future writer of either field can produce, and an anchor with
// no text is a link nobody can see — so the URL is the fallback.
func TestARunLinkWithNoNameStillHasSomethingToClick(t *testing.T) {
	e := observedRun("k1", "arc-linux-x64", archive.PhaseSucceeded, archive.LogStateStored)
	e.ExternalRunURL = "https://github.com/acme/widgets/actions"

	html := render(t, NextRunnerRows([]RunnerRow{NewRunnerRow(e)}, "", "/runners/rows"))
	if !strings.Contains(html, ">"+e.ExternalRunURL+"<") {
		t.Errorf("a run with no display name rendered an anchor with no text:\n%s", html)
	}
}
