package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"krow/internal/krow/model"
)

func render(t *testing.T, c templ.Component) string {
	t.Helper()
	var out strings.Builder
	if err := c.Render(context.Background(), &out); err != nil {
		t.Fatalf("render: %v", err)
	}
	return out.String()
}

// liveFilterScreens are the two screens carrying the live filter. They are asserted together
// because they are meant to be the same control: a reader moves between them with the same term in
// mind, and a difference in how one of them triggers, swaps or preserves is a difference nobody
// would look for.
func liveFilterScreens(t *testing.T) []struct {
	name   string
	panel  string
	input  string
	action string
	html   string
} {
	t.Helper()
	return []struct {
		name   string
		panel  string
		input  string
		action string
		html   string
	}{
		{
			name:   "activity",
			panel:  "activity-panel",
			input:  "activity-name",
			action: "/executions",
			html:   render(t, NextActivityPage(Nav{}, ActivityView{Rows: []ExecutionRow{sampleExecutionRow()}})),
		},
		{
			name:   "definitions",
			panel:  "definitions-panel",
			input:  "definitions-name",
			action: "/jobs",
			html:   render(t, NextDefinitionsPage(Nav{}, DefinitionsView{Rows: []DefinitionRow{sampleDefinitionRow()}})),
		},
	}
}

// The filter applies without a button being pressed.
//
// Asserted on rendered HTML rather than in a browser, so what this pins is the wiring that makes the
// behaviour possible: a trigger for each control, and a swap whose two halves agree. It cannot prove
// the screen updates — only a browser can — but every way this has of breaking is visible here.
func TestTheFiltersApplyWithoutAButton(t *testing.T) {
	for _, s := range liveFilterScreens(t) {
		t.Run(s.name, func(t *testing.T) {
			// Selects apply on change; the text box after a pause in typing rather than per keystroke.
			// Without the `from:` clause the delay would apply to the whole form, so choosing a runtime
			// would sit for 400ms before anything happened.
			for _, want := range []string{
				`hx-get="` + s.action + `"`,
				"change",
				"keyup changed delay:400ms from:input[name='name']",
				// A `search` trigger too: clearing a type=search box with its native × fires neither
				// keyup nor change in every browser, which would leave the list filtered by a term no
				// longer on screen — the one state a filter must never be in.
				"search from:input[name='name']",
			} {
				if !strings.Contains(s.html, want) {
					t.Errorf("missing %q, so the filter still needs a button", want)
				}
			}
		})
	}
}

// The swap's two halves must name the same element, and that element must exist.
//
// This is the failure with no symptom: hx-select naming an id the response does not contain makes
// htmx swap in nothing, so the screen stops responding — no error, no console message, and a filter
// that looks broken rather than misconfigured.
func TestEachFilterSwapTargetsAPanelThatExists(t *testing.T) {
	for _, s := range liveFilterScreens(t) {
		t.Run(s.name, func(t *testing.T) {
			for _, want := range []string{
				`id="` + s.panel + `"`,
				`hx-target="#` + s.panel + `"`,
				`hx-select="#` + s.panel + `"`,
			} {
				if !strings.Contains(s.html, want) {
					t.Errorf("missing %q: the filter would swap in nothing and appear dead", want)
				}
			}
		})
	}
}

// The panel must contain the form as well as the rows.
//
// "Clear" and the empty-state note are statements about the *filter*, so a panel holding only the
// table would refresh the rows and leave those behind — one filter's rows under the previous
// filter's explanation. That is the confusion the empty states exist to prevent, so getting this
// wrong would undo a decision made deliberately elsewhere.
func TestEachPanelHoldsItsOwnForm(t *testing.T) {
	for _, s := range liveFilterScreens(t) {
		t.Run(s.name, func(t *testing.T) {
			panel := strings.Index(s.html, `id="`+s.panel+`"`)
			if panel < 0 {
				t.Fatalf("no element with id=%q", s.panel)
			}
			if form := strings.Index(s.html[panel:], "<form"); form < 0 {
				t.Error("the form sits outside the swapped panel, so Clear and the empty-state note " +
					"would survive a filter change and describe the previous one")
			}
		})
	}
}

// Typing must survive the swap.
//
// The input triggers the replacement of a panel it is itself inside, so without hx-preserve every
// keystroke after the first destroys the element mid-word and takes the caret with it. hx-preserve
// matches on id, so the two go together and neither is optional.
func TestEachSearchBoxSurvivesItsOwnSwap(t *testing.T) {
	for _, s := range liveFilterScreens(t) {
		t.Run(s.name, func(t *testing.T) {
			if !strings.Contains(s.html, `hx-preserve="true"`) {
				t.Error("the search box is not preserved: typing would be interrupted at every trigger")
			}
			if !strings.Contains(s.html, `id="`+s.input+`"`) {
				t.Error("hx-preserve has no id to match on, so it cannot preserve anything")
			}
		})
	}
}

// The URL keeps being the screen.
//
// A filtered view is something to bookmark, reload and send to a colleague, and on Activity it is
// also what lets paging carry the filter with no state at all. Filtering without touching the
// address bar would quietly retire that: the screen would be right and its URL would describe a
// different one.
func TestFilteringStillWritesTheURL(t *testing.T) {
	for _, s := range liveFilterScreens(t) {
		t.Run(s.name, func(t *testing.T) {
			if !strings.Contains(s.html, `hx-push-url="true"`) {
				t.Error("a filter change would leave the address bar on the previous filter")
			}
			if !strings.Contains(s.html, `method="get"`) {
				t.Error("the plain GET form is gone, so the screen cannot be filtered without JavaScript")
			}
		})
	}
}

// The submit button exists only for the case that needs it.
//
// It is redundant with JavaScript running — the filter has already applied by the time it could be
// pressed — and a control whose only effect is to re-run what is already on screen is one people
// click to find out what it does. Without JavaScript it is the only way to filter, so it must still
// be in the markup, inside <noscript> where the browser decides.
func TestTheFilterButtonExistsOnlyWithoutJavaScript(t *testing.T) {
	for _, s := range liveFilterScreens(t) {
		t.Run(s.name, func(t *testing.T) {
			submit := strings.Index(s.html, `type="submit"`)
			if submit < 0 {
				t.Fatal("no submit button at all: the form cannot be used without JavaScript")
			}
			open := strings.LastIndex(s.html[:submit], "<noscript>")
			if open < 0 {
				t.Fatal("the submit button is not inside <noscript>, so it renders redundantly")
			}
			if close := strings.Index(s.html[open:submit], "</noscript>"); close >= 0 {
				t.Error("the <noscript> closes before the submit button, so the button always renders")
			}
		})
	}
}

// Paging fires from an IntersectionObserver, never from scroll events.
//
// This was `revealed` and it never fired once in a browser. htmx watches scroll events on the
// element's scrolling ancestor, and .gridwrap sets `overflow-x: auto` — which per CSS computes
// `overflow-y` to `auto` too, making the wrapper a scroll container that never actually scrolls,
// because the page is what moves. The events htmx waited for did not exist.
//
// Nothing looked broken: the request was always correct, and firing the trigger by hand paged
// perfectly. The archive simply appeared to hold exactly 50 runs. That is the shape of the bug this
// pins — a feature that is absent rather than wrong, and so has no error to notice.
//
// A Go test cannot prove the observer fires; that was checked in a browser. What it can do is keep
// the attribute from drifting back to the trigger that could not work here.
func TestPagingDoesNotDependOnWhichElementScrolls(t *testing.T) {
	html := render(t, NextExecutionRows(Nav{}, []ExecutionRow{sampleExecutionRow()}, "cursor-1", "/executions/-/rows"))

	if strings.Contains(html, `hx-trigger="revealed"`) {
		t.Error("paging is back on `revealed`, which cannot fire inside .gridwrap: its " +
			"overflow-x:auto computes overflow-y to auto, so htmx waits on scroll events that " +
			"never happen and the list silently stops at one page")
	}
	if !strings.Contains(html, "intersect") {
		t.Error("the last row carries no intersect trigger, so nothing requests the next page")
	}
	// `once`, because this row survives the swap: rows are inserted after it, so a second
	// intersection would re-request the cursor it has already spent.
	if !strings.Contains(html, "intersect once") {
		t.Error("the intersect trigger is not `once`, so scrolling back to it re-requests the same page")
	}
	// And the cursor has to be on the request, or the trigger fires forever against page one.
	if !strings.Contains(html, "cursor=cursor-1") {
		t.Error("the paging request carries no cursor")
	}
}

// A last page must not offer to load another.
//
// An empty cursor means the archive is exhausted. Rendering a trigger anyway would leave an observer
// watching for a page that does not exist — harmless-looking, and a request every time the reader
// scrolls back to the bottom.
func TestTheLastPageCarriesNoTrigger(t *testing.T) {
	html := render(t, NextExecutionRows(Nav{}, []ExecutionRow{sampleExecutionRow()}, "", "/executions/-/rows"))

	if strings.Contains(html, "hx-get") {
		t.Error("the final page still asks for another one")
	}
}

// A filtered list that matches nothing must not be reported as an empty account.
//
// "Nothing here yet" plus "Create the first template" is a statement about what someone has. Shown to a
// reader with fifty jobs who mistyped a search, it answers a question they did not ask and hides the
// one they did — and the way out of it is to edit the URL, because the message replaced the control
// that caused it.
func TestAFilteredDefinitionsListSaysWhichKindOfEmptyItIs(t *testing.T) {
	filtered := render(t, NextDefinitionsPage(Nav{}, DefinitionsView{Filtered: true}))

	if strings.Contains(filtered, "Create the first template") {
		t.Error("a search matching nothing offers to create the first job, describing the account " +
			"rather than the search")
	}
	if !strings.Contains(filtered, "No template matches this filter") {
		t.Error("a search matching nothing does not say so")
	}
	if !strings.Contains(filtered, `href="/jobs"`) {
		t.Error("no way to clear the filter from the screen the filter emptied")
	}

	// And the genuinely empty case still makes its offer, or this test would pass by deleting it.
	empty := render(t, NextDefinitionsPage(Nav{}, DefinitionsView{}))
	if !strings.Contains(empty, "No templates yet") || !strings.Contains(empty, `href="/jobs/new"`) {
		t.Error("an account with no definitions is no longer offered a way to make one")
	}
}

// The two screens filter by the same rules, because they are read against each other.
func TestBothScreensAgreeOnWhatAJobNameMatches(t *testing.T) {
	d := model.Definition{}
	d.Name = "etl-customers"
	d.Spec.DisplayName = "Nightly customer ETL"

	for _, tc := range []struct {
		term string
		want bool
	}{
		{"", true},                 // no filter admits everything
		{"etl", true},              // the DNS name
		{"ETL", true},              // case-insensitively
		{"customer", true},         // and the display name
		{"  etl  ", true},          // surrounding space is not part of the term
		{"nightly customer", true}, // a substring spanning words
		{"payroll", false},
	} {
		if got := matchesName(d, tc.term); got != tc.want {
			t.Errorf("matchesName(%q) = %v, want %v", tc.term, got, tc.want)
		}
		// DefinitionFilter must not add rules of its own on top of the shared matcher.
		if got := (DefinitionFilter{Name: tc.term}).Matches(d, nil); got != tc.want {
			t.Errorf("DefinitionFilter{Name:%q}.Matches = %v, want %v", tc.term, got, tc.want)
		}
	}
}

// A definitions filter round-trips through its query string, so paging and links keep it.
func TestTheDefinitionsFilterRoundTrips(t *testing.T) {
	f := DefinitionFilter{Name: "etl customers", Runtime: "go-1.26"}
	back := parseDefinitionFilter(mustParseQuery(t, f.Query()))
	if back != f {
		t.Errorf("round trip changed the filter: %+v -> %+v", f, back)
	}
	if !f.Active() {
		t.Error("a filter with both fields set reports itself inactive")
	}
	if (DefinitionFilter{}).Active() {
		t.Error("the empty filter reports itself active, so an unfiltered list would claim it is filtered")
	}
	// Blank-but-present values are not a filter: "?name=" arrives from clearing the box and
	// submitting, and treating it as active would say "no definition matches" over a full list.
	if parseDefinitionFilter(mustParseQuery(t, "name=+&runtime=")).Active() {
		t.Error("a blank search term counts as a filter")
	}
}

// A runtime the select cannot display is dropped rather than applied.
//
// The screen must not filter by something the screen does not show. A runtime retired since a
// bookmark was made, or typed into the URL, would empty the list while the select — having no
// option with that value — sat on "Any runtime": a page stating the opposite of what it did, which
// is read as "my jobs are gone" rather than as a stale link.
//
// Dropped, not refused: the reader gets the unfiltered list they can see the controls for, which is
// the honest answer to a filter that cannot be expressed.
func TestADefinitionsFilterDropsARuntimeTheSelectCannotShow(t *testing.T) {
	s := serverWithCatalog(t) // go-1.26 and python-3.12

	for _, tc := range []struct {
		query string
		want  string
		why   string
	}{
		{"runtime=go-1.26", "go-1.26", "a catalog runtime survives"},
		{"runtime=" + customImageRuntime, customImageRuntime, "the pinned-image choice is not a catalog name and must survive anyway"},
		{"runtime=cobol-85", "", "a runtime not in the catalog is dropped"},
		{"runtime=", "", "no runtime is not a filter"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/jobs?"+tc.query, nil)
		if got := s.definitionFilter(r).Runtime; got != tc.want {
			t.Errorf("%s: runtime = %q, want %q", tc.why, got, tc.want)
		}
	}

	// The name is not subject to the same rule and must not be dropped with it: any substring is
	// displayable, because the control that holds it is a text box.
	r := httptest.NewRequest(http.MethodGet, "/jobs?name=etl&runtime=cobol-85", nil)
	if f := s.definitionFilter(r); f.Name != "etl" || f.Runtime != "" {
		t.Errorf("dropping the runtime took the name with it: %+v", f)
	}
}

func mustParseQuery(t *testing.T, q string) url.Values {
	t.Helper()
	v, err := url.ParseQuery(q)
	if err != nil {
		t.Fatalf("parse %q: %v", q, err)
	}
	return v
}
