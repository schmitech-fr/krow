package ui

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// renderingApplier is an applier that can render, the way the cluster one can.
type renderingApplier struct {
	recordingApplier
	out []byte
	err error
}

func (a *renderingApplier) Render(context.Context, model.Definition) ([]byte, error) {
	return a.out, a.err
}

// Each tab is its own address, and renders its own part of the job: the schedule on Schedule, the
// history on Executions, the parameters on Survey. An unknown tab is Details rather than an error.
func TestEachTabOfTheJobPageIsAnAddress(t *testing.T) {
	s, _, h := templateServer(t)
	s.Arc = oneRunArchive{}
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "nightly", testNamespace, "acme"
	d.Spec.Schedule = &model.ScheduleSpec{Cron: "0 3 * * *"}
	d.Spec.Parameters = []model.ParameterSpec{{Name: "REGION", Type: model.ParameterTypeString, Default: "eu"}}
	if _, err := s.Defs.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	for tab, want := range map[string]string{
		"":              `>Code</h2>`,
		"details":       `>Code</h2>`,
		"bogus":         `>Code</h2>`,
		"survey":        `REGION`,
		"schedule":      `0 3 * * *`,
		"executions":    `No archived executions`,
		"notifications": `>Notifications</h2>`,
		"manifest":      `No cluster is attached`,
	} {
		w := get(h, "/jobs/nightly?tab="+tab)
		if w.Code != http.StatusOK {
			t.Fatalf("?tab=%s = %d", tab, w.Code)
		}
		body := w.Body.String()
		if !strings.Contains(body, want) {
			t.Errorf("?tab=%s does not show %q", tab, want)
		}
		if tab != "survey" && strings.Contains(body, "REGION") {
			t.Errorf("?tab=%s renders the Survey tab's content too", tab)
		}
	}
	if body := get(h, "/jobs/nightly?tab=survey").Body.String(); !strings.Contains(body, `href="/jobs/nightly?tab=survey" aria-current="page"`) {
		t.Error("the open tab is not marked as the current one")
	}
}

// The Manifest tab shows what the applier renders, and says why when it cannot.
func TestTheManifestTabShowsWhatAnApplyWouldSend(t *testing.T) {
	s, _, h := templateServer(t)
	s.Arc = oneRunArchive{}
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "nightly", testNamespace, "acme"
	if _, err := s.Defs.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	s.Applier = &renderingApplier{out: []byte("apiVersion: batch/v1\nkind: Job\n")}
	if body := get(h, "/jobs/nightly?tab=manifest").Body.String(); !strings.Contains(body, "kind: Job") || !strings.Contains(body, `data-copy="apiVersion: batch/v1`) {
		t.Error("the manifest is not shown, or cannot be copied")
	}
	s.Applier = &renderingApplier{err: errors.New("runtime python-9 is not in the catalog")}
	if body := get(h, "/jobs/nightly?tab=manifest").Body.String(); !strings.Contains(body, "python-9 is not in the catalog") {
		t.Error("a render failure is not explained")
	}
}
