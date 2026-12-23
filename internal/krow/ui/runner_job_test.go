package ui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"krow/internal/archive"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

func runnerOutput(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../watch/testdata/arc-runner-steps.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAnArchivedRunnerIsDrawnAsItsWorkflowSteps(t *testing.T) {
	zero, one := int32(0), int32(1)
	f := newRoleFixture(t)
	run := archive.Execution{
		ID: "r1", JobName: "ci-runner-a", PodName: "ci-runner-a", Namespace: "arc-runners",
		SourceKind: archive.SourceKindObserved, SourceKey: "arc-runners/ci", SourceName: "ci",
		Phase: archive.PhaseFailed, LogState: archive.LogStateStored,
		Steps: []archive.Step{
			{Container: "init-dind-externals", IsInit: true, State: archive.StepSucceeded, ExitCode: &zero},
			{Container: "dind", IsInit: true, State: archive.StepSucceeded, ExitCode: &zero},
			{Container: "runner", State: archive.StepFailed, ExitCode: &one},
		},
	}
	f.s.Arc = pipelineArchive{oneRunArchive{run: run}}
	f.s.Logs = sectionLogs{order: []string{"dind", "runner"}, bodies: map[string]string{"dind": "x\n", "runner": runnerOutput(t)}}

	page := f.page(t, model.RoleAdmin, "/executions/ci-runner-a")
	for _, want := range []string{
		"8 steps", ">Test 1.27<", ">41s<", ">Publish<", ">skipped<", ">Post Run actions/checkout@v4<",
		// The pod's containers stay, each a filter on the output.
		`data-key="step:init-dind-externals"`, `data-filter="dind"`, `data-filter="runner"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q", want)
		}
	}

	// Output that names no step: the containers alone, as for any other pod.
	f.s.Logs = sectionLogs{order: []string{"runner"}, bodies: map[string]string{"runner": "hello\n"}}
	page = f.page(t, model.RoleAdmin, "/executions/ci-runner-a")
	if !strings.Contains(page, `id="pipeline"`) || strings.Contains(page, " steps<") {
		t.Error("a runner whose output names no step is not drawn as its containers")
	}
}

type stubLiveRunners struct {
	pod, output string
	logs        *int
}

func (s stubLiveRunners) Runner(_ context.Context, _, pod string) (port.LiveStream, error) {
	if pod != s.pod {
		return port.LiveStream{}, port.ErrNotFound
	}
	return port.LiveStream{Pod: pod, ScaleSet: "ci", Steps: []archive.Step{{Container: "runner", State: archive.StepRunning}}}, nil
}

func (s stubLiveRunners) RunnerLog(context.Context, string, string, string, int64) (io.ReadCloser, error) {
	*s.logs++
	return io.NopCloser(strings.NewReader(s.output)), nil
}

func TestARunnerInProgressHasItsStepsAndAnAdminOnlyPage(t *testing.T) {
	f := newRoleFixture(t)
	output, _, _ := strings.Cut(runnerOutput(t), "[WORKER 2026-12-01 10:00:56Z")
	reads := 0
	f.s.Arc = pipelineArchive{oneRunArchive{run: archive.Execution{ID: "r1", JobName: "another"}}}
	f.s.LiveRunners = stubLiveRunners{pod: "ci-runner-b", output: output, logs: &reads}
	f.s.RunnerNamespace = "arc-runners"

	page := f.page(t, model.RoleAdmin, "/executions/ci-runner-b")
	for _, want := range []string{"3 / 6 steps", ">Test 1.27<", ">Publish<", `hx-get="/executions/ci-runner-b/pipeline?runner"`} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q", want)
		}
	}
	if tiles := f.page(t, model.RoleAdmin, "/executions/ci-runner-b/pipeline?runner"); !strings.Contains(tiles, "3 / 6 steps") {
		t.Error("the poll does not answer with the steps")
	}

	// An author is told there is no such run, on every route, and nothing is read for them.
	reads = 0
	cookie, _ := f.id.session(f.id.add("author-x", model.RoleAuthor))
	for _, path := range []string{"", "/pipeline?runner", "/steps/runner"} {
		r := httptest.NewRequest(http.MethodGet, "/executions/ci-runner-b"+path, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "Test 1.27") {
			t.Errorf("author on %q: %d", path, w.Code)
		}
	}
	if reads != 0 {
		t.Errorf("a refused reader cost %d log reads", reads)
	}
}

// The page of a runner in progress has no stream: its poll is what tells it the run is archived.
func TestTheLivePollReloadsThePageOnceTheRunnerIsArchived(t *testing.T) {
	f := newRoleFixture(t)
	f.s.Arc = pipelineArchive{oneRunArchive{run: archive.Execution{ID: "r1", JobName: "ci-runner-a", PodName: "ci-runner-a",
		SourceKind: archive.SourceKindObserved, Phase: archive.PhaseSucceeded}}}
	cookie, _ := f.id.session(f.id.add("root-x", model.RoleAdmin))
	r := httptest.NewRequest(http.MethodGet, "/executions/ci-runner-a/pipeline?runner", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Header().Get("HX-Refresh") != "true" {
		t.Errorf("%d, HX-Refresh %q", w.Code, w.Header().Get("HX-Refresh"))
	}
}
