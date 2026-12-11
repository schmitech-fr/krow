package ui

import (
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The trigger on the authoring form, and what the definition page says about it afterwards.

// TestTheTriggerSurvivesTheForm is the round-trip the form has to make: spec in, textareas out,
// submission in, the same spec. A field that decodes but does not render comes back cleared on the
// first edit of any *other* field, which is the silent shape of this bug.
func TestTheTriggerSurvivesTheForm(t *testing.T) {
	spec := model.DefinitionSpec{
		Code: model.CodeSource{
			Kind: model.CodeSourceGit,
			Git: &model.GitSource{
				ProjectRef: "pipelines", URL: "https://github.com/acme/etl.git",
				Revision: "1111111111111111111111111111111111111111", Entrypoint: "run.py",
			},
		},
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
		Trigger: model.TriggerSpec{
			Events:    []string{"push", "pull_request"},
			Refs:      []string{"main", "release/*"},
			FollowRef: true,
		},
	}
	spec.Defaults()

	d := model.Definition{Spec: spec}
	d.Name, d.Namespace, d.UID = "etl", "krow-jobs", "01hq"
	f := FormOf(d, nil, LibraryOptions{})

	// Rendered as one per line, which is what the textarea submits.
	if f.TriggerEvents != "push\npull_request" {
		t.Errorf("TriggerEvents = %q, want the two events one per line", f.TriggerEvents)
	}
	if f.TriggerRefs != "main\nrelease/*" {
		t.Errorf("TriggerRefs = %q", f.TriggerRefs)
	}
	if !f.TriggerFollowRef {
		t.Error("TriggerFollowRef was lost rendering the form, so editing any other field would " +
			"silently turn the pipeline back into a signal")
	}

	// And back. CRLF on purpose: a browser normalises every newline in a textarea to it, which is the
	// bug that reached a real cluster through known_hosts.
	body := url.Values{
		"triggerEvents":    {"push\r\npull_request\r\n"},
		"triggerRefs":      {"main\r\nrelease/*\r\n"},
		"triggerFollowRef": {"on"},
	}
	got, _ := DecodeForm(body, "/jobs", false, nil, LibraryOptions{}).Spec()
	if strings.Join(got.Trigger.Events, ",") != "push,pull_request" {
		t.Errorf("decoded events = %q", got.Trigger.Events)
	}
	if strings.Join(got.Trigger.Refs, ",") != "main,release/*" {
		t.Errorf("decoded refs = %q", got.Trigger.Refs)
	}
	if !got.Trigger.FollowRef {
		t.Error("the checkbox did not decode")
	}
}

// TestAFormWithNoTriggerFieldsMeansNoTrigger — every definition authored before this existed, and
// every one whose author left the boxes alone, has to come out with the zero trigger rather than with
// empty-but-configured lists.
func TestAFormWithNoTriggerFieldsMeansNoTrigger(t *testing.T) {
	got, _ := DecodeForm(url.Values{}, "/jobs", false, nil, LibraryOptions{}).Spec()
	if got.Trigger.Configured() {
		t.Errorf("an empty form produced a configured trigger: %+v", got.Trigger)
	}
	// A textarea somebody typed into and cleared is the same thing: blank lines are dropped.
	got, _ = DecodeForm(url.Values{"triggerRefs": {"\r\n  \r\n"}},
		"/jobs", false, nil, LibraryOptions{}).Spec()
	if got.Trigger.Configured() {
		t.Errorf("a cleared textarea produced a configured trigger: %+v", got.Trigger)
	}
}

// TestTheDefinitionPageSaysWhoChoosesTheCode.
//
// The row exists to answer one question at a glance, and the followRef half is the part that changes
// what the job *is*. "push on main" printed over a job running a stranger's branch would be the
// true-but-misleading failure this product works hardest to avoid.
func TestTheDefinitionPageSaysWhoChoosesTheCode(t *testing.T) {
	pinned := describeTrigger(model.TriggerSpec{Events: []string{"push"}, Refs: []string{"main"}})
	if !strings.Contains(pinned, "pinned revision") {
		t.Errorf("a trigger that does not follow the ref does not say so: %q", pinned)
	}

	following := describeTrigger(model.TriggerSpec{
		Events: []string{"push"}, Refs: []string{"main"}, FollowRef: true,
	})
	if !strings.Contains(following, "whoever can push") {
		t.Errorf("a following trigger does not say who chooses the code: %q", following)
	}

	// An unconstrained trigger says "any", not nothing: an empty list is permissive and a row that
	// rendered blank would read as restrictive.
	open := describeTrigger(model.TriggerSpec{FollowRef: true, Refs: []string{"*"}})
	if !strings.Contains(open, "any event") {
		t.Errorf("an empty event list does not render as any: %q", open)
	}
}

// TestNoTriggerRowForADefinitionThatHasNone. Every definition predating this must read exactly as it
// did, and a row saying "any event on any ref" over a job with no hook configured would be noise
// claiming a capability.
func TestNoTriggerRowForADefinitionThatHasNone(t *testing.T) {
	var sp model.DefinitionSpec
	sp.Defaults()
	for _, row := range policyRows(sp) {
		if row.Key == "Forge trigger" {
			t.Errorf("a definition with no trigger renders a trigger row: %q", row.Value)
		}
	}
}
