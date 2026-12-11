package ui

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The Notifications tab saves the same two fields the edit form does, under the same rules: only a
// target the instance has, the default stored the way the form stores it, and "never" clearing the
// target. Through the real mux.
func TestTheNotificationsTabSavesWhenAndTarget(t *testing.T) {
	s, st, h := templateServer(t)
	s.Arc = oneRunArchive{}
	s.Notifier = stubNotifier{names: []string{"default", "platform-alerts"}}
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "nightly", testNamespace, "acme"
	created, err := st.Create(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	notify := func() model.NotifySpec {
		got, err := st.Get(context.Background(), created.UID, model.AllOrganisations())
		if err != nil {
			t.Fatal(err)
		}
		return got.Spec.Notify
	}

	if page := get(h, "/jobs/nightly?tab=notifications").Body.String(); !strings.Contains(page, `action="/jobs/nightly/notify"`) ||
		!strings.Contains(page, `value="platform-alerts"`) {
		t.Fatal("the tab offers no form, or not the configured targets")
	}

	w := postValues(h, "/jobs/nightly/notify", url.Values{"notifyWhen": {"on-failure"}, "notifyTarget": {"platform-alerts"}})
	if w.Code != http.StatusSeeOther || !strings.Contains(location(w), "saved=notify") {
		t.Fatalf("save = %d %q", w.Code, location(w))
	}
	if got := notify(); got != (model.NotifySpec{When: model.NotifyOnFailure, Target: "platform-alerts"}) {
		t.Errorf("notify = %+v", got)
	}

	postValues(h, "/jobs/nightly/notify", url.Values{"notifyWhen": {"always"}, "notifyTarget": {"default"}})
	if got := notify(); got.Target != "" || got.When != model.NotifyAlways {
		t.Errorf("the default target was stored as %+v; the edit form stores it as empty", got)
	}

	w = postValues(h, "/jobs/nightly/notify", url.Values{"notifyWhen": {"always"}, "notifyTarget": {"https://hooks.example.invalid/x"}})
	if got := notify(); got.When != model.NotifyAlways || got.Target != "" || !strings.Contains(location(w), "problem=") {
		t.Errorf("a target the instance does not have was accepted: %+v, %q", got, location(w))
	}

	postValues(h, "/jobs/nightly/notify", url.Values{"notifyWhen": {""}, "notifyTarget": {"platform-alerts"}})
	if got := notify(); got != (model.NotifySpec{}) {
		t.Errorf("never kept %+v", got)
	}
}
