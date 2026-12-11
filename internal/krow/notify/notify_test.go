package notify_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/archive"
	"krow/internal/krow/model"
	"krow/internal/krow/notify"
)

// The notifier. Two things here are security properties rather than behaviour, and they are the
// ones with the most tests: a webhook URL is a credential, so it must never reach a log line; and
// the decision to notify has to be a pure function, so the watcher and anything else asking the
// same question cannot disagree.

func execution(phase archive.Phase, exit int32) archive.Execution {
	e := archive.Execution{
		ID: "01EXEC", SourceKind: archive.SourceKindDefinition, SourceKey: "def-1",
		SourceName: "nightly-report", Namespace: "krow-jobs",
		WorkloadName: "krow-nightly-report", PodName: "krow-nightly-report-1-abc",
		Phase: phase, DurationMS: 12_000, Trigger: archive.TriggerScheduled,
		Reason: "Error", Message: "boom",
	}
	if phase != archive.PhaseSucceeded {
		e.ExitCode = &exit
	}
	return e
}

// TestShouldNotifyIsTheWholeDecision covers the policy matrix, including the case the on-change
// setting exists for: a recovery.
func TestShouldNotifyIsTheWholeDecision(t *testing.T) {
	const (
		ok      = archive.PhaseSucceeded
		fail    = archive.PhaseFailed
		unknown = archive.PhaseUnknown
		none    = archive.Phase("")
	)
	for _, tc := range []struct {
		name     string
		when     model.NotifyWhen
		phase    archive.Phase
		previous archive.Phase
		want     bool
		why      string
	}{
		{name: "never says nothing at all", when: model.NotifyNever, phase: fail, want: false},
		{name: "on-failure fires for a failure", when: model.NotifyOnFailure, phase: fail, want: true},
		{name: "on-failure is silent on success", when: model.NotifyOnFailure, phase: ok, want: false},
		{name: "on-failure fires for unknown", when: model.NotifyOnFailure, phase: unknown, want: true,
			why: "unknown means the archive could not tell; staying quiet would report doubt as success"},

		{name: "on-change fires on the first failure", when: model.NotifyOnChange, phase: fail, previous: ok, want: true},
		{name: "on-change is silent on the second failure", when: model.NotifyOnChange, phase: fail, previous: fail, want: false,
			why: "this is the whole point: a job failing for a week sends one message, not seven"},
		{name: "on-change fires on recovery", when: model.NotifyOnChange, phase: ok, previous: fail, want: true,
			why: "the only setting that reports a recovery, which is what on-call wants"},
		{name: "on-change is silent on a repeated success", when: model.NotifyOnChange, phase: ok, previous: ok, want: false},
		{name: "on-change fires for a first-ever run", when: model.NotifyOnChange, phase: ok, previous: none, want: true,
			why: "silence on the run people are most likely watching would be worse"},

		{name: "always fires for success", when: model.NotifyAlways, phase: ok, previous: ok, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := notify.ShouldNotify(model.NotifySpec{When: tc.when}, tc.phase, tc.previous)
			if got != tc.want {
				t.Errorf("ShouldNotify(%q, %q, previous %q) = %v, want %v. %s",
					tc.when, tc.phase, tc.previous, got, tc.want, tc.why)
			}
		})
	}
}

// TestTheWebhookURLNeverAppearsInAnError is the security property.
//
// net/http and net/url both put the full URL into their error messages, which is how a Slack
// webhook — a credential anyone holding can post as the integration — ends up in a log aggregator
// for ever. Every error leaving this package is filtered.
func TestTheWebhookURLNeverAppearsInAnError(t *testing.T) {
	const secret = "https://hooks.slack.example/services/T000/B000/xxxxSECRETxxxx"

	// A target nothing is listening on, so the transport fails and its error carries the URL.
	n := notify.New([]notify.Target{{Name: "default", URL: "http://127.0.0.1:1/" + "services/T000/B000/xxxxSECRETxxxx"}})
	err := n.Send(context.Background(), "default", notify.NewEvent(execution(archive.PhaseFailed, 1), ""))
	if err == nil {
		t.Fatal("expected the post to fail")
	}
	if strings.Contains(err.Error(), "xxxxSECRETxxxx") {
		t.Errorf("the error carries the webhook path, which is the secret part of the URL: %v", err)
	}

	// And a bad status: the message must name the target and the host, never the path.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no such hook", http.StatusNotFound)
	}))
	defer server.Close()
	n2 := notify.New([]notify.Target{{Name: "default", URL: server.URL + "/services/T000/B000/xxxxSECRETxxxx"}})
	err = n2.Send(context.Background(), "default", notify.NewEvent(execution(archive.PhaseFailed, 1), ""))
	if err == nil {
		t.Fatal("expected a 404 to be reported as an error")
	}
	if strings.Contains(err.Error(), "xxxxSECRETxxxx") {
		t.Errorf("the status error carries the secret path: %v", err)
	}
	// It must still be diagnosable: the status has to be in there, or an operator cannot tell a
	// wrong URL from a receiver that is down.
	if !strings.Contains(err.Error(), "404") {
		t.Errorf("the error does not carry the status: %v", err)
	}

	// Redacted() is what a log line or a screen may show.
	target := notify.Target{Name: "default", URL: secret}
	red := target.Redacted()
	if strings.Contains(red, "xxxxSECRETxxxx") || strings.Contains(red, "services") {
		t.Errorf("Redacted() leaks the path: %q", red)
	}
	if !strings.Contains(red, "hooks.slack.example") {
		t.Errorf("Redacted() = %q, want it to name the host so an operator knows which "+
			"integration is configured", red)
	}
}

// TestThePayloadIsUsableByAChatClientAndByAMachine.
//
// Slack and Teams render `text` and ignore everything else, so `text` has to be complete on its
// own. A routing receiver needs the structured fields. Both are present, and this checks the pair
// rather than trusting the struct tags.
func TestThePayloadIsUsableByAChatClientAndByAMachine(t *testing.T) {
	var got notify.Event
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("content-type"); ct != "application/json" {
			t.Errorf("content-type = %q, want application/json", ct)
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("the payload is not valid JSON: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	n := notify.New([]notify.Target{{Name: "default", URL: server.URL}})
	ev := notify.NewEvent(execution(archive.PhaseFailed, 137), archive.PhaseSucceeded)
	if err := n.Send(context.Background(), "", ev); err != nil {
		t.Fatalf("send: %v", err)
	}

	// The human line: front-loaded with the outcome, because a chat client truncates and a
	// message needing to be expanded to find out whether it is bad news gets ignored.
	if !strings.HasPrefix(got.Text, "FAILED: ") {
		t.Errorf("text = %q, want it to lead with the outcome", got.Text)
	}
	for _, want := range []string{"nightly-report", "exit 137"} {
		if !strings.Contains(got.Text, want) {
			t.Errorf("text = %q, want it to contain %q", got.Text, want)
		}
	}
	// The machine fields.
	if got.Outcome != "failed" {
		t.Errorf("outcome = %q, want failed", got.Outcome)
	}
	if !got.Changed || got.Previous != "succeeded" {
		t.Errorf("changed = %v, previous = %q; a receiver must be able to style a first failure "+
			"differently from an ongoing one", got.Changed, got.Previous)
	}
	if got.ExecutionID == "" || got.PodName == "" {
		t.Error("the payload cannot be traced back to a run")
	}
}

// TestARecoveryIsWorded AsOne. The message for a return to success must not read like an ordinary
// success, or the one notification an on-call person is waiting for looks like noise.
func TestARecoveryIsWordedAsOne(t *testing.T) {
	recovered := notify.NewEvent(execution(archive.PhaseSucceeded, 0), archive.PhaseFailed)
	if !strings.HasPrefix(recovered.Text, "Recovered: ") {
		t.Errorf("text = %q, want it to lead with Recovered", recovered.Text)
	}
	plain := notify.NewEvent(execution(archive.PhaseSucceeded, 0), archive.PhaseSucceeded)
	if strings.Contains(plain.Text, "Recovered") {
		t.Errorf("an ordinary success is worded as a recovery: %q", plain.Text)
	}
}

// TestAnUnknownTargetIsAClearError, not a silent no-op: a definition naming a target this instance
// does not have would otherwise notify nobody and report success.
func TestAnUnknownTargetIsAClearError(t *testing.T) {
	n := notify.New(nil)
	if n.Configured() {
		t.Error("an empty notifier reports itself as configured")
	}
	err := n.Send(context.Background(), "platform-alerts", notify.Event{})
	if err == nil {
		t.Fatal("posting to an unconfigured target succeeded")
	}
	if !strings.Contains(err.Error(), "platform-alerts") {
		t.Errorf("the error does not name the missing target: %v", err)
	}
	// Has() is what the handler uses to refuse the definition at the form instead.
	if n.Has("platform-alerts") {
		t.Error("Has reports a target that does not exist")
	}
	withDefault := notify.New([]notify.Target{{Name: model.DefaultNotifyTarget, URL: "http://x"}})
	if !withDefault.Has("") {
		t.Error(`Has("") must resolve to the default target, which is what an unset field means`)
	}
}
