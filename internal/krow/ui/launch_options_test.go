package ui

import (
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// Launching without the prompt runs the job as the definition has it.
//
// A job frozen with `--check --limit local -v --forks 5` launched from Run now carried none of them —
// two argvs from one definition on a real cluster. Two causes: LaunchOptions wrote an empty override
// for every option, and the shortcut skipped the prompt whenever there were no *parameters*.

// promptableRuntime is a runtime with one promptable flag and one promptable value.
func promptableRuntime() model.RuntimeSpec {
	return model.RuntimeSpec{
		Contributions: []model.Contribution{
			{
				Name: "check", When: model.ContributionOption, Type: model.ParameterTypeBool,
				PromptOnLaunch: true, Args: []string{"--check"},
			},
			{
				Name: "limit", When: model.ContributionOption, Type: model.ParameterTypeString,
				PromptOnLaunch: true, Args: []string{"--limit={{ .Value }}"},
			},
		},
	}
}

func frozenJob() model.Definition {
	return model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "converge-fleet", Namespace: "krow-jobs"},
		Spec: model.DefinitionSpec{
			Options: []model.OptionValue{{Name: "check", Value: "1"}, {Name: "limit", Value: "local"}},
		},
	}
}

func TestALaunchThatSkippedThePromptKeepsTheFrozenOptions(t *testing.T) {
	d := frozenJob()
	rt := promptableRuntime()
	l := NewLaunchView(d, rt.Contributions)

	// The body Run now sends: a CSRF token and nothing else.
	overrides, ok := l.LaunchOptions(url.Values{"csrf_token": {"x"}})
	if !ok {
		t.Fatal("a launch with no prompt was reported invalid")
	}
	if len(overrides) != 0 {
		t.Errorf("overrides = %v, want none: a body that never carried the form overrides nothing",
			overrides)
	}
	got := model.EffectiveOptions(d.Spec, rt, overrides)
	if got["check"] != "1" || got["limit"] != "local" {
		t.Errorf("effective options = %v, want the definition's frozen values — a job frozen in "+
			"check mode must not run for real because nobody opened the launch screen", got)
	}
}

// TestClearingAFieldOnThePromptStillClearsTheOption is the other half, and it must keep working:
// the marker distinguishes "no form" from "a form with the box unticked", and the second one means
// what it says.
func TestClearingAFieldOnThePromptStillClearsTheOption(t *testing.T) {
	d := frozenJob()
	rt := promptableRuntime()
	l := NewLaunchView(d, rt.Contributions)

	// What the form sends when somebody unticks `check` and empties `limit`: the marker, and no value
	// for either field.
	overrides, ok := l.LaunchOptions(url.Values{LaunchOptionsPrompted: {"1"}})
	if !ok {
		t.Fatal("the prompt was reported invalid")
	}
	got := model.EffectiveOptions(d.Spec, rt, overrides)
	if _, still := got["check"]; still {
		t.Errorf("effective options = %v, want check cleared: unticking a box on the prompt is a "+
			"decision about this run", got)
	}
	if _, still := got["limit"]; still {
		t.Errorf("effective options = %v, want limit cleared", got)
	}

	// And a value typed into the prompt overrides the frozen one.
	overrides, _ = l.LaunchOptions(url.Values{
		LaunchOptionsPrompted: {"1"}, "o.limit": {"edge-01"}, "o.check": {"1"},
	})
	got = model.EffectiveOptions(d.Spec, rt, overrides)
	if got["limit"] != "edge-01" || got["check"] != "1" {
		t.Errorf("effective options = %v, want the prompt's own values", got)
	}
}

// TestTheLaunchFormCarriesTheMarker: the two ends have to agree, and the marker is invisible in the
// rendered page unless something looks for it. Without it every prompt submission silently becomes a
// "no overrides" launch — the opposite failure, and just as quiet.
func TestTheLaunchFormCarriesTheMarker(t *testing.T) {
	d := frozenJob()
	l := NewLaunchView(d, promptableRuntime().Contributions)
	html := render(t, NextLaunchPage(Nav{Title: "x"}, l))
	if !strings.Contains(html, `name="`+LaunchOptionsPrompted+`"`) {
		t.Errorf("the launch form does not carry the %q marker, so a submission through it is "+
			"indistinguishable from Run now:\n%s", LaunchOptionsPrompted, html)
	}
}

// TestRunNowGoesThroughThePromptWhenThereIsSomethingToAsk.
//
// The shortcut's condition was "no parameters", which is not the question it meant to ask: an
// Ansible job with no parameters and seven promptable options was skipping a screen with plenty to
// show. The flag is computed where the catalog is in hand, so this asserts the view's contract.
func TestRunNowGoesThroughThePromptWhenThereIsSomethingToAsk(t *testing.T) {
	rt := promptableRuntime()

	// No parameters, but promptable options: the prompt is worth showing.
	l := NewLaunchView(frozenJob(), rt.Contributions)
	if len(l.Params) != 0 {
		t.Fatalf("fixture has %d parameters, want none", len(l.Params))
	}
	if len(l.Options) == 0 {
		t.Fatal("fixture has no promptable options, so this test asserts nothing")
	}

	// And a job whose runtime offers nothing promptable has nothing to ask, so the shortcut stands.
	plain := NewLaunchView(model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "nightly", Namespace: "krow-jobs"},
	}, nil)
	if len(plain.Params) != 0 || len(plain.Options) != 0 {
		t.Errorf("a job with no parameters and no promptable options should ask nothing: %+v", plain)
	}
}
