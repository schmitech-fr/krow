package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// listArchive is an archive of a few runs that answers Get by id and List by Job name, newest first:
// the two reads a run's page is resolved through.
type listArchive struct {
	oneRunArchive
	runs []archive.Execution
}

func (a listArchive) Get(_ context.Context, id string) (archive.Execution, error) {
	for _, e := range a.runs {
		if e.ID == id {
			return e, nil
		}
	}
	return archive.Execution{}, archive.ErrNotFound
}

func (a listArchive) List(_ context.Context, q archive.ExecutionQuery) (archive.ExecutionPage, error) {
	var out []archive.Execution
	for _, e := range a.runs {
		if q.JobName == "" || e.JobName == q.JobName {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(x, y archive.Execution) int { return y.CreatedAt.Compare(x.CreatedAt) })
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return archive.ExecutionPage{Items: out}, nil
}

func createJob(t *testing.T, s *Server, name string, schedule *model.ScheduleSpec) model.Definition {
	t.Helper()
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = name, testNamespace, "acme"
	d.Spec.Schedule = schedule
	created, err := s.Defs.Create(context.Background(), d)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return created
}

func location(w *httptest.ResponseRecorder) string { return w.Header().Get("Location") }

// A job is addressed by its name. Its id reaches the same job — it is what the page offers to copy —
// and the page then moves the address bar to the name, keeping the notice a save left in the query.
func TestAJobIsAddressedByNameAndItsIdMovesToIt(t *testing.T) {
	s, _, h := templateServer(t)
	s.Arc = oneRunArchive{}
	d := createJob(t, s, "nightly-report", nil)

	if w := get(h, "/jobs/nightly-report"); w.Code != http.StatusOK {
		t.Fatalf("GET /jobs/nightly-report = %d", w.Code)
	}
	w := get(h, "/jobs/"+d.UID+"?saved=updated")
	if w.Code != http.StatusMovedPermanently || location(w) != "/jobs/nightly-report?saved=updated" {
		t.Errorf("GET /jobs/<id> = %d %q, want a 301 to the name with the query kept", w.Code, location(w))
	}
	// Every other route under /jobs/ takes either and moves nothing: a form must not be bounced.
	for _, ref := range []string{"nightly-report", d.UID} {
		if w := get(h, "/jobs/"+ref+"/edit"); w.Code != http.StatusOK {
			t.Errorf("GET /jobs/%s/edit = %d", ref, w.Code)
		}
	}
	if w := get(h, "/jobs/no-such-job"); w.Code != http.StatusNotFound {
		t.Errorf("an unknown job = %d, want 404", w.Code)
	}
}

// The addresses before names still lead somewhere, by GET. A POST to one is not redirected: a 301
// replays it as a GET, which would turn a stale form's submission into a page view.
func TestTheOldAddressesMoveAndOnlyForAGET(t *testing.T) {
	_, _, h := templateServer(t)
	for from, to := range map[string]string{
		"/definitions":                   "/jobs",
		"/definitions?name=x":            "/jobs?name=x",
		"/definitions/new?template=a":    "/jobs/new?template=a",
		"/definitions/01ABC/edit":        "/jobs/01ABC/edit",
		"/activity?phase=Failed":         "/executions?phase=Failed",
		"/activity/rows?cursor=c":        "/executions/-/rows?cursor=c",
		"/runners?scaleset=x":            "/executions?scaleset=x&source=runners",
		"/definitions/01ABC?saved=moved": "/jobs/01ABC?saved=moved",
	} {
		w := get(h, from)
		if w.Code != http.StatusMovedPermanently || location(w) != to {
			t.Errorf("GET %s = %d %q, want 301 %s", from, w.Code, location(w), to)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/definitions/01ABC/launch", nil))
	if w.Code == http.StatusMovedPermanently || w.Code < 400 {
		t.Errorf("POST to an old address = %d, want a refusal rather than a redirect", w.Code)
	}
}

// "new" is the form's address, so no job may take the name.
func TestAJobCannotBeNamedAfterTheFormsAddress(t *testing.T) {
	s, _, _ := templateServer(t)
	f := Form{Name: "new", Namespace: testNamespace}
	_, verr := s.validate(context.Background(), f, "", model.AllOrganisations())
	if verr == nil || !strings.Contains(verr.For("name"), "new-job form") {
		t.Errorf("a job named new was not refused on its name: %v", verr)
	}
}

// A run is addressed by its Kubernetes Job's name. The newest attempt is the page, ?pod= opens an older
// one, and a Job that ran more than once lists its attempts. An archive id moves to the name — with the
// pod when the id was not the newest attempt, so the bookmark still opens the run it pointed at.
func TestARunIsAddressedByItsJobName(t *testing.T) {
	s, _, h := templateServer(t)
	d := createJob(t, s, "nightly-report", nil)
	at := time.Date(2026, 11, 12, 3, 0, 0, 0, time.UTC)
	run := func(id, pod string, created time.Time, phase archive.Phase) archive.Execution {
		return archive.Execution{ID: id, SourceKind: archive.SourceKindDefinition, SourceKey: d.UID,
			SourceName: d.Name, Namespace: testNamespace, JobName: "nightly-report-29123456", PodName: pod,
			CreatedAt: created, Phase: phase, LogState: archive.LogStateNone}
	}
	first := run("01FIRST", "nightly-report-29123456-aaaaa", at, archive.PhaseFailed)
	second := run("01SECOND", "nightly-report-29123456-bbbbb", at.Add(time.Minute), archive.PhaseSucceeded)
	s.Arc = listArchive{runs: []archive.Execution{first, second}}

	page := get(h, "/executions/nightly-report-29123456")
	if page.Code != http.StatusOK {
		t.Fatalf("GET by Job name = %d", page.Code)
	}
	body := page.Body.String()
	if !strings.Contains(body, "nightly-report-29123456-bbbbb") {
		t.Error("the Job name did not open its newest attempt")
	}
	if !strings.Contains(body, "?pod=nightly-report-29123456-aaaaa") {
		t.Error("a Job that ran twice does not link its other attempt")
	}
	if older := get(h, "/executions/nightly-report-29123456?pod=nightly-report-29123456-aaaaa").Body.String(); !strings.Contains(older, "Failed") {
		t.Error("?pod= did not open the older attempt")
	}

	w := get(h, "/executions/01SECOND")
	if w.Code != http.StatusMovedPermanently || location(w) != "/executions/nightly-report-29123456" {
		t.Errorf("the newest attempt by id = %d %q", w.Code, location(w))
	}
	w = get(h, "/executions/01FIRST")
	if want := "/executions/nightly-report-29123456?pod=" + url.QueryEscape(first.PodName); w.Code != http.StatusMovedPermanently || location(w) != want {
		t.Errorf("an older attempt by id = %d %q, want %s", w.Code, location(w), want)
	}
	for _, missing := range []string{"/executions/no-such-job", "/executions/nightly-report-29123456?pod=nope"} {
		if w := get(h, missing); w.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", missing, w.Code)
		}
	}
}

// A run another organisation's job produced is not found by its name either: the name route applies the
// same per-run check as the id route, and a name is easier to guess than an id.
func TestARunByNameIsScopedLikeARunByID(t *testing.T) {
	f := newRoleFixture(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "elsewhere", testNamespace, "globex"
	other, err := f.s.Defs.Create(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	f.s.Arc = listArchive{runs: []archive.Execution{{ID: "01OTHER", SourceKind: archive.SourceKindDefinition,
		SourceKey: other.UID, SourceName: other.Name, Namespace: testNamespace, JobName: "elsewhere-1",
		PodName: "elsewhere-1-aaaaa", CreatedAt: time.Now(), Phase: archive.PhaseSucceeded}}}

	// The fixture's accounts are viewers of acme only.
	a := f.id.add("reader", model.RoleViewer)
	cookie, _ := f.id.session(a)
	for _, path := range []string{"/executions/elsewhere-1", "/executions/01OTHER"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("GET %s, a run of another organisation's job = %d, want 404", path, w.Code)
		}
	}
}

// A header links to the list sorted by its column, keeps the filter, drops the cursor, and turns the
// direction round when the list is already sorted that way.
func TestASortHeaderKeepsTheFilterAndTurnsRound(t *testing.T) {
	q, _ := url.ParseQuery("name=report&cursor=abc&sort=runs&order=desc")
	tbl := newTable("/jobs", q, jobColumns)
	if tbl.Sort != (SortState{Key: "runs", Desc: true}) {
		t.Fatalf("sort = %+v", tbl.Sort)
	}
	if got := tbl.Href("runs"); got != "/jobs?name=report&order=asc&sort=runs" {
		t.Errorf("the sorted column's link = %q, want it reversed", got)
	}
	if got := tbl.Href("last"); got != "/jobs?name=report&order=desc&sort=last" {
		t.Errorf("a date column's link = %q, want newest first", got)
	}
	if got := tbl.Href("name"); got != "/jobs?name=report&order=asc&sort=name" {
		t.Errorf("a name column's link = %q, want A to Z", got)
	}
	if bogus := newTable("/jobs", url.Values{"sort": {"spec.secret"}}, jobColumns); bogus.Sort.Key != "name" {
		t.Errorf("an unknown column was honoured: %+v", bogus.Sort)
	}
}

// Through the mux: the Jobs list in the order its header asks for.
func TestTheJobsListSortsByItsColumns(t *testing.T) {
	s, _, h := templateServer(t)
	s.Arc = oneRunArchive{}
	for _, n := range []string{"bravo", "alpha", "charlie"} {
		createJob(t, s, n, nil)
	}
	order := func(path string) []string {
		body := get(h, path).Body.String()
		got := []string{"alpha", "bravo", "charlie"}
		slices.SortFunc(got, func(a, b string) int {
			return strings.Index(body, `href="/jobs/`+a+`"`) - strings.Index(body, `href="/jobs/`+b+`"`)
		})
		return got
	}
	if got := order("/jobs"); !slices.Equal(got, []string{"alpha", "bravo", "charlie"}) {
		t.Errorf("default order = %v", got)
	}
	if got := order("/jobs?sort=name&order=desc"); !slices.Equal(got, []string{"charlie", "bravo", "alpha"}) {
		t.Errorf("name descending = %v", got)
	}
}

// The Schedules screen lists the scheduled jobs only, next to fire first, and its button sends the
// state it shows — pressed on a stale page it does nothing rather than the opposite of its label.
func TestSchedulesListsScheduledJobsAndSendsTheStateItShows(t *testing.T) {
	s, _, h := templateServer(t)
	s.Arc = oneRunArchive{}
	s.now = func() time.Time { return time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC) }
	createJob(t, s, "on-demand", nil)
	createJob(t, s, "late", &model.ScheduleSpec{Cron: "0 23 * * *"})
	createJob(t, s, "early", &model.ScheduleSpec{Cron: "0 13 * * *", TimeZone: "UTC"})

	body := get(h, "/schedules").Body.String()
	if strings.Contains(body, `href="/jobs/on-demand"`) {
		t.Error("a job with no schedule is listed")
	}
	early, late := strings.Index(body, `href="/jobs/early"`), strings.Index(body, `href="/jobs/late"`)
	if early < 0 || late < 0 || early > late {
		t.Errorf("not next-to-fire first: early at %d, late at %d", early, late)
	}
	if !strings.Contains(body, `name="suspend" value="true"`) || !strings.Contains(body, `name="back" value="schedules"`) {
		t.Error("the button does not send the state it shows, or where to come back to")
	}

	post := func(state string) *httptest.ResponseRecorder {
		form := url.Values{"suspend": {state}, "back": {"schedules"}}
		r := httptest.NewRequest(http.MethodPost, "/jobs/late/suspend", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for range 2 { // twice: the second press comes from a page that still says Suspend
		if w := post("true"); w.Code != http.StatusSeeOther || !strings.HasPrefix(location(w), "/schedules?saved=suspended") {
			t.Fatalf("suspend from Schedules = %d %q", w.Code, location(w))
		}
		d, err := s.Defs.GetByName(context.Background(), testNamespace, "late", model.AllOrganisations())
		if err != nil || !d.Spec.Suspend {
			t.Fatalf("late is not suspended after a press that asked for it: %v", err)
		}
	}
	if w := post("false"); !strings.HasPrefix(location(w), "/schedules?saved=resumed") {
		t.Errorf("resume = %q", location(w))
	}
}

// The forge webhooks keep their addresses: they are pasted into repositories, and a forge does not
// follow a redirect on a delivery. Each is registered, and signed rather than session-authenticated.
func TestTheHookAddressesAreUnchangedAndSigned(t *testing.T) {
	s, _, _ := templateServer(t)
	mux := s.Routes()
	for _, engine := range []string{"github", "gitlab", "bitbucket"} {
		pattern := "POST /hooks/" + engine + "/{definition}"
		p, ok := policyFor(pattern)
		if !ok || !p.signed {
			t.Errorf("%s has no signed policy", pattern)
		}
		r := httptest.NewRequest(http.MethodPost, "/hooks/"+engine+"/nightly-report", nil)
		if _, got := mux.Handler(r); got != pattern {
			t.Errorf("POST /hooks/%s/nightly-report routes to %q, want %q", engine, got, pattern)
		}
	}
}

// Every list sorts by each of its columns, through the mux, and says which one in aria-sort.
func TestEveryListSortsByEachOfItsColumns(t *testing.T) {
	f := newRoleFixture(t)
	for path, cols := range map[string]sortColumns{
		"/jobs": jobColumns, "/repositories": repositoryColumns, "/credentials": credentialColumns,
		"/inventories": inventoryColumns, "/runtimes": runtimeColumns, "/schedules": scheduleColumns,
		"/executions": executionColumns,
	} {
		for key := range cols.columns {
			for _, order := range []string{"asc", "desc"} {
				page := f.page(t, model.RoleAuthor, path+"?sort="+key+"&order="+order)
				want := map[string]string{"asc": `aria-sort="ascending"`, "desc": `aria-sort="descending"`}[order]
				if !strings.Contains(page, want) {
					t.Errorf("%s sorted by %s %s: no header says %s", path, key, order, want)
				}
			}
		}
	}
}

// Rows that tie on a column keep a fixed order, by name, so two loads of one list agree.
func TestTiesAreBrokenByName(t *testing.T) {
	rows := []DefinitionRow{{Name: "b", runs: 2}, {Name: "a", runs: 2}, {Name: "c", runs: 5}}
	for _, key := range []string{"runs", "last", "success", "median", "runtime", "schedule", "name"} {
		sortJobs(rows, SortState{Key: key, Desc: true})
	}
	sortJobs(rows, SortState{Key: "runs", Desc: true})
	if got := []string{rows[0].Name, rows[1].Name, rows[2].Name}; !slices.Equal(got, []string{"c", "a", "b"}) {
		t.Errorf("runs descending = %v, want c then the tie by name", got)
	}
	for _, o := range []struct {
		s    SortState
		want archive.Order
	}{
		{SortState{"started", true}, archive.OrderNewest}, {SortState{"started", false}, archive.OrderOldest},
		{SortState{"duration", true}, archive.OrderLongest}, {SortState{"duration", false}, archive.OrderShortest},
	} {
		if got := executionOrder(o.s); got != o.want {
			t.Errorf("executionOrder(%+v) = %q, want %q", o.s, got, o.want)
		}
	}
}
