package ui

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/archive"
	"krow/internal/krow/catalog"
	"krow/internal/krow/model"
)

// Tests for the Activity filters.
//
// The interesting property is not that the filter works — it is that it cannot *widen* what a reader sees.
// Two of the three filters are answered by resolving definition ids out of krow's own store and handing them
// to the archive as its source-key set, which is the same field access control uses. So a filter and a scope
// meet in one place, and a mistake there does not look like a bug: it looks like more rows.

// TestAFilterNarrowsAMemberSetAndNeverWidensIt.
//
// The member is entitled to one of the two definitions. Filtering by a name that matches *the other one*
// must return nothing — the tempting implementation, resolving the name to ids and setting them as the
// query's source keys, returns the other organisation's run instead, because that field is also the access
// control.
func TestAFilterNarrowsAMemberSetAndNeverWidensIt(t *testing.T) {
	st := scopedStore(t)
	mine := model.Definition{Spec: minimalSpec()}
	mine.Name, mine.Namespace, mine.Organisation = "nightly-mine", "krow-jobs", "org-a"
	created, err := st.Create(t.Context(), mine)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	theirs := model.Definition{Spec: minimalSpec()}
	theirs.Name, theirs.Namespace, theirs.Organisation = "nightly-theirs", "krow-jobs", "org-b"
	if _, err := st.Create(t.Context(), theirs); err != nil {
		t.Fatalf("create: %v", err)
	}

	s, r := requestAs(t, member("org-a"))
	s.Defs = st

	// Their job, by name. Visible to its own organisation and to nobody else, filter or no filter.
	q, err := s.filterExecutions(r, archive.ExecutionQuery{Limit: 50}, ActivityFilter{Name: "theirs"})
	if err != nil {
		t.Fatalf("filterExecutions: %v", err)
	}
	if !q.RestrictToSourceKeys {
		t.Fatal("a filtered query for a member was not restricted at all")
	}
	if len(q.SourceKeys) != 0 {
		t.Errorf("source keys = %v, want none: the name matches a definition this member cannot see",
			q.SourceKeys)
	}

	// Their own job, by a substring of its name.
	q, err = s.filterExecutions(r, archive.ExecutionQuery{Limit: 50}, ActivityFilter{Name: "MINE"})
	if err != nil {
		t.Fatalf("filterExecutions: %v", err)
	}
	if len(q.SourceKeys) != 1 || q.SourceKeys[0] != created.UID {
		t.Errorf("source keys = %v, want the member's own definition; the match is case-insensitive",
			q.SourceKeys)
	}
}

// TestAFilterRestrictsAnAdministratorWhoWasOtherwiseUnrestricted.
//
// An admin's unfiltered query carries no restriction at all, so the filter has to *introduce* one. Getting
// this wrong is silent in the other direction: the filter appears to do nothing and every run is listed
// under a heading that says otherwise.
func TestAFilterRestrictsAnAdministratorWhoWasOtherwiseUnrestricted(t *testing.T) {
	st := scopedStore(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "backfill", "krow-jobs", "org-a"
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	other := model.Definition{Spec: minimalSpec()}
	other.Name, other.Namespace, other.Organisation = "cleanup", "krow-jobs", "org-a"
	if _, err := st.Create(t.Context(), other); err != nil {
		t.Fatalf("create: %v", err)
	}

	s, r := requestAs(t, administrator())
	s.Defs = st

	unfiltered, err := s.filterExecutions(r, archive.ExecutionQuery{Limit: 50}, ActivityFilter{})
	if err != nil {
		t.Fatalf("filterExecutions: %v", err)
	}
	if unfiltered.RestrictToSourceKeys {
		t.Error("an administrator's unfiltered query was restricted, which hides every run of a deleted job")
	}

	q, err := s.filterExecutions(r, archive.ExecutionQuery{Limit: 50}, ActivityFilter{Name: "backfill"})
	if err != nil {
		t.Fatalf("filterExecutions: %v", err)
	}
	if !q.RestrictToSourceKeys || len(q.SourceKeys) != 1 || q.SourceKeys[0] != created.UID {
		t.Errorf("restricted=%v keys=%v, want just the matching definition",
			q.RestrictToSourceKeys, q.SourceKeys)
	}
}

// TestANameThatMatchesNothingReturnsNoRuns rather than all of them.
//
// "Matched nothing" and "no filter" are both an empty list of ids, and treating them alike answers a search
// for a job that does not exist with the entire archive.
func TestANameThatMatchesNothingReturnsNoRuns(t *testing.T) {
	s, r := requestAs(t, administrator())
	s.Defs = scopedStore(t)

	q, err := s.filterExecutions(r, archive.ExecutionQuery{Limit: 50}, ActivityFilter{Name: "no-such-job"})
	if err != nil {
		t.Fatalf("filterExecutions: %v", err)
	}
	if !q.RestrictToSourceKeys {
		t.Fatal("a filter that matched nothing left the query unrestricted, which returns every run")
	}
	if len(q.SourceKeys) != 0 {
		t.Errorf("source keys = %v, want none", q.SourceKeys)
	}
}

// TestTheRuntimeFilterSeparatesCatalogEntriesFromPinnedImages.
//
// The catalog value and the pinned-image value are different kinds of question, and a job that names its own
// image matches no catalog name at all — which is why the pinned case is offered as its own choice instead of
// being unreachable.
func TestTheRuntimeFilterSeparatesCatalogEntriesFromPinnedImages(t *testing.T) {
	catalog := model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"}
	newer := model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.14"}
	retired := model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.9"}
	pinned := model.RuntimeSelector{Kind: model.RuntimeCustomImage, Image: "reg/x@sha256:abc"}

	// The family mapping the catalog would supply. node-22 is `javascript` on purpose: it is the
	// entry that proves the family is the descriptor's language and not the runtime name's prefix.
	family := map[string]string{
		"python-3.12": "python",
		"python-3.14": "python",
		"node-22":     "javascript",
	}

	for _, c := range []struct {
		sel  model.RuntimeSelector
		want string
		hit  bool
	}{
		// One choice covers every version of the technology, which is the point of the change.
		{catalog, "python", true},
		{newer, "python", true},
		{catalog, "javascript", false},
		// The versioned name is no longer a filter value: the control does not offer it, so it must
		// not match either — see displayableRuntime, which folds such a value up before it gets here.
		{catalog, "python-3.12", false},
		{catalog, customImageRuntime, false},
		{pinned, customImageRuntime, true},
		{pinned, "python", false},
		{pinned, "", true},
		{catalog, "", true},
		// A runtime the catalog no longer has belongs to no family. Guessing one from its name would
		// put "Python" over a job krow cannot launch.
		{retired, "python", false},
	} {
		if got := matchesRuntime(c.sel, c.want, family); got != c.hit {
			t.Errorf("matchesRuntime(%+v, %q) = %v, want %v", c.sel, c.want, got, c.hit)
		}
	}
}

// TestThePhaseFilterReachesTheArchiveAndAnInventedOneDoesNot.
//
// Phase is the one filter the archive answers itself. An unrecognised value is dropped rather than passed
// through, because passing it through means an empty table with no explanation, and refusing it means an
// error page for a URL somebody hand-edited.
func TestThePhaseFilterReachesTheArchiveAndAnInventedOneDoesNot(t *testing.T) {
	s, r := requestAs(t, administrator())

	q, err := s.filterExecutions(r, archive.ExecutionQuery{}, parseActivityFilter(query("phase=Failed")))
	if err != nil {
		t.Fatalf("filterExecutions: %v", err)
	}
	if len(q.Phases) != 1 || q.Phases[0] != archive.PhaseFailed {
		t.Errorf("phases = %v, want [Failed]", q.Phases)
	}

	if f := parseActivityFilter(query("phase=Banana")); f.Phase != "" {
		t.Errorf("an invented phase survived parsing as %q", f.Phase)
	}
	if f := parseActivityFilter(query("phase=Unknown")); f.Phase != string(archive.PhaseUnknown) {
		t.Error("Unknown is not accepted as a phase; it is its own outcome and not a kind of failure")
	}
}

// TestTheFilterSurvivesPaging, which is the failure that looks like data.
//
// The rows are paged by a second request to /executions/-/rows. If that URL loses the filter — or the
// sort — page two arrives full of rows that do not match the heading above them, and nothing about it
// looks like a bug.
func TestTheFilterSurvivesPaging(t *testing.T) {
	q := query("name=nightly+report&phase=Failed&runtime=python-3.12&sort=duration&order=desc")
	endpoint := activityRowsEndpoint(parseActivityFilter(q), executionColumns.parse(q))
	for _, want := range []string{"name=nightly+report", "phase=Failed", "runtime=python-3.12", "sort=duration", "order=desc"} {
		if !strings.Contains(endpoint, want) {
			t.Errorf("endpoint %q lost %q", endpoint, want)
		}
	}

	// And the cursor joins a query that already exists, rather than starting a second one.
	paged := withCursor(endpoint, "01HZY|abc")
	if strings.Count(paged, "?") != 1 {
		t.Errorf("paged URL has more than one query string: %q", paged)
	}
	if !strings.Contains(paged, "&cursor=01HZY%7Cabc") {
		t.Errorf("the cursor is not appended, or not escaped: %q", paged)
	}
	// Unfiltered, the cursor opens the query.
	if got := withCursor(activityRowsEndpoint(ActivityFilter{}, executionColumns.parse(nil)), "c"); got != "/executions/-/rows?cursor=c" {
		t.Errorf("unfiltered paging URL = %q", got)
	}
}

// TestARuntimeTheCatalogDoesNotHaveIsDropped, so the controls always describe what was applied.
//
// Found by using the filter: a URL naming a retired version filtered the table to nothing while the select,
// having no option with that value, displayed "Any runtime". An empty table under a filter bar claiming no
// filter reads as an archive that lost the runs, and it is the same defect the overview screen forbids —
// a figure that cannot be shown must not be one the page acted on.
func TestARuntimeTheCatalogDoesNotHaveIsDropped(t *testing.T) {
	// An empty catalog directory: nothing loads, so *every* runtime name is unknown — which is the
	// strongest form of the case, and it must still leave the name filter alone.
	s := &Server{Logger: slog.New(slog.DiscardHandler), Catalog: catalog.NewLoader(t.TempDir())}

	if got := s.activityFilter(withQuery("runtime=python-9.99")).Runtime; got != "" {
		t.Errorf("runtime = %q, want it dropped: no option in the select can display it", got)
	}
	// The pinned-image case is not a catalog entry and must survive that check.
	if got := s.activityFilter(withQuery("runtime=%40custom-image")).Runtime; got != customImageRuntime {
		t.Errorf("runtime = %q, want the pinned-image choice to survive", got)
	}
	// And a name is never touched by it.
	if got := s.activityFilter(withQuery("name=whatever&runtime=nope")).Name; got != "whatever" {
		t.Errorf("name = %q, want it kept when only the runtime is invalid", got)
	}
}

// TestABlankFilterIsNotAFilter, so the Clear button and the empty-table sentence agree with the query.
func TestABlankFilterIsNotAFilter(t *testing.T) {
	if parseActivityFilter(query("name=+++&phase=&runtime=")).Active() {
		t.Error("whitespace counted as a filter, which shows a Clear button that clears nothing")
	}
	if !parseActivityFilter(query("name=x")).Active() {
		t.Error("a name did not count as a filter")
	}
}

func query(raw string) map[string][]string {
	return withQuery(raw).URL.Query()
}

func withQuery(raw string) *http.Request {
	return httptest.NewRequest(http.MethodGet, "/executions?"+raw, nil)
}
