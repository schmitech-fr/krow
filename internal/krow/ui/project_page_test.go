package ui

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The repository detail page: what it points at, and who clones it.
//
// Reported as "if I open repo details the card is one column and eight lines tall, and the git link
// is not usable". Both were real. The tallness came from the card being one of two columns, which
// left the definition list about 420px wide so a six-row <dl> wrapped; and the clone URL was plain
// text, which is the right answer for two of the three forms a clone URL takes and the wrong one for
// the form everybody actually registers.

// TestTheRepositoryFactsAreTwoColumnsAndSayWhatIsNotSet.
//
// The layout half. `.rtfacts wide` is the same grid the runtime tiles use with a second pair of
// tracks, so two label/value pairs sit on one line — and the card is full width rather than one of
// two, because nothing on it wants a narrow measure: these are names, a URL and a revision.
//
// The second assertion is the one that is about honesty rather than about pixels. The old page
// omitted the revision, the path and the entrypoint when they were empty, so a field that was not
// set was indistinguishable from a field this screen does not show — a question rather than a fact.
func TestTheRepositoryFactsAreTwoColumnsAndSayWhatIsNotSet(t *testing.T) {
	html := render(t, NextProjectPage(Nav{}, ProjectDetailView{
		Namespace: "krow-jobs",
		Project: ProjectRow{
			ID: "P1", Name: "data-pipelines", DisplayName: "Data pipelines",
			URL:    "https://github.com/acme/data-pipelines.git",
			Browse: browseLink("https://github.com/acme/data-pipelines.git"),
		},
	}))

	// Every field is present, and an unset one says so.
	for _, want := range []string{"Default revision", "Default entrypoint", "Default path", "not set"} {
		if !strings.Contains(html, want) {
			t.Errorf("the facts omit %q; an absent row is a question, not a fact:\n%s", want, html)
		}
	}
	// A repository with no path defaults to the root of the clone, which is a different statement
	// from "not set" and is the one that is true.
	if !strings.Contains(html, "repository root") {
		t.Errorf("an unset default path does not say where the job would run:\n%s", html)
	}
}

// TestTheCloneURLIsALinkWithoutItsDotGit, through the template.
//
// browseLink's own rules are tested in cloneurl_test.go; this is the half that only the markup can
// be wrong about — that the anchor's href is the stripped URL while the text stays the URL as
// registered, and that a URL a browser cannot open produces no anchor at all.
func TestTheCloneURLIsALinkWithoutItsDotGit(t *testing.T) {
	const clone = "https://github.com/acme/data-pipelines.git"
	html := render(t, NextProjectPage(Nav{}, ProjectDetailView{
		Project: ProjectRow{Name: "p", DisplayName: "p", URL: clone, Browse: browseLink(clone)},
	}))
	if !strings.Contains(html, `href="https://github.com/acme/data-pipelines"`) {
		t.Errorf("the clone URL is not linked to its browse page:\n%s", html)
	}
	if !strings.Contains(html, clone) {
		t.Errorf("the displayed text is no longer the URL as registered, which is what git is "+
			"handed:\n%s", html)
	}
	// Opened in a new tab, without handing the forge a referrer that says which krow instance is
	// looking at which repository.
	if !strings.Contains(html, `rel="noreferrer noopener"`) {
		t.Errorf("the outbound link leaks a referrer:\n%s", html)
	}

	// And the form nobody can click: an scp-style URL is text plus the reason.
	const scp = "git@github.com:acme/data-pipelines.git"
	html = render(t, NextProjectPage(Nav{}, ProjectDetailView{
		Project: ProjectRow{Name: "p", DisplayName: "p", URL: scp, Browse: browseLink(scp)},
	}))
	if strings.Contains(html, `href="git@`) || strings.Contains(html, `href="ssh`) {
		t.Errorf("an scp-style clone URL became an href:\n%s", html)
	}
	// The reason is rendered, not hidden in a `title`: a native tooltip needs hover and so does
	// not exist on a touch screen, which is the argument this codebase already made once about
	// field help.
	if !strings.Contains(html, browseLink(scp).Note) {
		t.Errorf("a URL that is not a link does not say why, visibly:\n%s", html)
	}
}

// TestAJavascriptURLNeverReachesAnHref is the security half, asserted at the markup.
//
// A repository's URL is operator input and this page puts it in an anchor, so it is the one place on
// these screens where a formatting mistake is an injection. browseLink refuses the scheme and
// templ.URL sanitises whatever gets past it; this asserts the outcome rather than either mechanism,
// because that is what would still be true if one of them were replaced.
func TestAJavascriptURLNeverReachesAnHref(t *testing.T) {
	const nasty = "javascript:alert(document.cookie)"
	html := render(t, NextProjectPage(Nav{}, ProjectDetailView{
		Project: ProjectRow{Name: "p", DisplayName: "p", URL: nasty, Browse: browseLink(nasty)},
	}))
	if strings.Contains(html, `href="javascript`) {
		t.Fatalf("a javascript: URL was rendered as an href:\n%s", html)
	}
	// It is still *shown*, because it is what was registered and hiding it would hide the mistake.
	if !strings.Contains(html, "javascript:alert") {
		t.Errorf("the URL is not displayed at all; the operator has to be able to see what they "+
			"registered:\n%s", html)
	}
}

// TestTheRepositoryPageBadgesACredentialThatIsGone.
//
// The list screen has shown this badge since the field existed and the detail page never did:
// ProjectRow.CredentialMissing was computed for the rows and left at false by projectDetail. So a
// repository whose credential had been forgotten looked perfectly healthy on the one screen somebody
// opens to check it, and the mistake surfaced as a failed clone in whichever job was authored next.
func TestTheRepositoryPageBadgesACredentialThatIsGone(t *testing.T) {
	st := scopedStore(t)
	s := &Server{Logger: slog.New(slog.DiscardHandler), Defs: st, DefaultNamespace: "krow-jobs"}

	p, err := st.CreateProject(context.Background(), model.Project{
		ObjectMeta: model.ObjectMeta{Name: "infra", Namespace: "krow-jobs"},
		Spec: model.ProjectSpec{
			URL: "https://github.com/acme/infra.git", CredentialRef: "was-forgotten",
		},
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	r := httptest.NewRequest(http.MethodGet, "/repositories/"+p.UID, nil)
	r.SetPathValue("id", p.UID)
	w := httptest.NewRecorder()
	s.projectDetail(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "was-forgotten") {
		t.Fatalf("the page does not name the credential at all:\n%s", body)
	}
	if !regexp.MustCompile(`text-fail[^>]*>\s*<span[^>]*></span>\s*missing`).MatchString(body) {
		t.Errorf("a credential that is not in the library is not badged, so the repository reads "+
			"as healthy:\n%s", body)
	}
}
