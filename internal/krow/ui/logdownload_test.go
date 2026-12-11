package ui

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// The download route hands over a job's output verbatim, so it is the highest-risk read in the
// product: a job can print its own mounted credential, and krow archives what a job prints.
//
// Everything here is about who may do that. The page it complements is already covered by
// TestMayReadExecutionResolvesThroughTheScopedRead; this asserts the *route* asks the same question,
// because a new handler that forgot to is exactly how a scoped product stops being one.

type oneRunArchive struct{ run archive.Execution }

func (a oneRunArchive) Get(context.Context, string) (archive.Execution, error) { return a.run, nil }

func (oneRunArchive) List(context.Context, archive.ExecutionQuery) (archive.ExecutionPage, error) {
	return archive.ExecutionPage{}, nil
}

func (oneRunArchive) Stats(context.Context, archive.SourceKind, string, time.Time) (archive.ExecutionStats, error) {
	return archive.ExecutionStats{}, nil
}

func (oneRunArchive) StatsBySource(context.Context, archive.SourceKind, []string, time.Time) (map[string]archive.ExecutionStats, error) {
	return nil, nil
}

func (oneRunArchive) LatestBySource(context.Context, archive.SourceKind, []string) (map[string]archive.Execution, error) {
	return nil, nil
}

type oneSectionLogs struct{ body string }

func (l oneSectionLogs) Bundle(context.Context, string) (archive.LogBundle, error) {
	return archive.LogBundle{Sections: []archive.LogSection{
		{Container: "main", Length: int64(len(l.body))},
	}}, nil
}

func (l oneSectionLogs) Open(_ context.Context, _, container string) (io.ReadCloser, error) {
	if container != "main" {
		return nil, archive.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(l.body)), nil
}

func downloadAs(t *testing.T, org, container string) *httptest.ResponseRecorder {
	t.Helper()
	st := scopedStore(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "theirs", "krow-jobs", "org-b"
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	s, r := requestAs(t, member(org))
	s.Defs = st
	s.Logger = slog.New(slog.DiscardHandler)
	s.Arc = oneRunArchive{run: archive.Execution{
		ID: "e1", SourceKind: archive.SourceKindDefinition, SourceKey: created.UID,
		SourceName: "theirs", LogState: archive.LogStateStored,
	}}
	s.Logs = oneSectionLogs{body: "the token is hunter2\n"}

	req := httptest.NewRequestWithContext(r.Context(), http.MethodGet,
		"/executions/e1/logs/"+container, nil)
	req.SetPathValue("id", "e1")
	req.SetPathValue("container", container)
	w := httptest.NewRecorder()
	s.rawLog(w, req)
	return w
}

// The refusal. Not found rather than forbidden, like every other out-of-scope read: "forbidden"
// confirms the run exists.
func TestTheRawLogRouteRefusesAnotherOrganisationsRun(t *testing.T) {
	w := downloadAs(t, "org-a", "main")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 — a member downloaded another organisation's job output, "+
			"which can contain a credential that job mounted", w.Code)
	}
	if strings.Contains(w.Body.String(), "hunter2") {
		t.Fatal("the body carried the log anyway")
	}
}

func TestTheRawLogRouteServesTheOwnersRunWholeAndAsText(t *testing.T) {
	w := downloadAs(t, "org-b", "main")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w.Body.String() != "the token is hunter2\n" {
		t.Errorf("body = %q, want the section verbatim", w.Body.String())
	}
	// The content is whatever a job printed, so it must never be interpreted: a log beginning with
	// "<html" that the browser renders is stored XSS delivered through a job's stdout.
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("no nosniff: the browser may sniff a log into HTML and render it")
	}
	cd := w.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment;") {
		t.Errorf("Content-Disposition = %q, want an attachment", cd)
	}
	// Named after the run, not just the container: three downloads from three runs otherwise land in
	// a downloads folder as main.log, main (1).log and main (2).log with nothing to tell them apart.
	if !strings.Contains(cd, "theirs-e1-main.log") {
		t.Errorf("Content-Disposition = %q, want the run in the filename", cd)
	}
}

// A path parameter that reaches storage unvalidated is the shape of mistake worth never making, so
// the container is checked against the bundle rather than passed through.
func TestTheRawLogRouteRefusesAContainerThisRunDoesNotHave(t *testing.T) {
	if w := downloadAs(t, "org-b", "../../etc/passwd"); w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 for a container name this run does not have", w.Code)
	}
}
