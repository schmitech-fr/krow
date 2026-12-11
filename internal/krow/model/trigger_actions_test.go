package model

import (
	"strings"
	"testing"
)

// Filtering on the payload's action.
//
// It exists because a forge event is not one delivery. The tests below are mostly about what is
// *refused*, because every failure in this area is silent in the same way: the forge's log shows a
// green delivery, the definition either ran too often or not at all, and nothing says which filter
// decided.

// One pull request, three deliveries. Without an action filter all three launch — three runs for one
// unit of work, each of them a correctly delivered hook as far as the forge is concerned.
func TestOnePullRequestLaunchesOnceAndNotThreeTimes(t *testing.T) {
	tr := TriggerSpec{Events: []string{"pull_request"}, Actions: []string{"opened"}}

	for _, action := range []string{"opened", "synchronize", "closed"} {
		ok, why := tr.Accepts(Delivery{Event: "pull_request", Action: action})
		if want := action == "opened"; ok != want {
			t.Errorf("action %q accepted = %v, want %v (%s)", action, ok, want, why)
		}
	}
}

// The filter is matched case-insensitively, like the event names beside it: a forge that capitalised
// an action would otherwise silently stop a pipeline that had been working.
func TestAnActionMatchesRegardlessOfCase(t *testing.T) {
	tr := TriggerSpec{Events: []string{"pull_request"}, Actions: []string{"opened"}}
	if ok, why := tr.Accepts(Delivery{Event: "pull_request", Action: "Opened"}); !ok {
		t.Errorf("refused: %s", why)
	}
}

// A delivery with no action cannot be matched against an action filter, so it is refused rather than
// admitted — the same choice the ref filter makes, for the same reason: a filter that silently does
// not apply is one somebody believes is protecting them. The message has to name the way out.
func TestAnEventWithNoActionIsRefusedAndSaysHow(t *testing.T) {
	tr := TriggerSpec{Events: []string{"push", "pull_request"}, Actions: []string{"opened"}}

	ok, why := tr.Accepts(Delivery{Event: "push", Ref: "refs/heads/main"})
	if ok {
		t.Fatal("a push was admitted by an action filter it cannot satisfy")
	}
	if !strings.Contains(why, "action filter") {
		t.Errorf("the refusal does not name the field to change: %q", why)
	}
}

// An action name means nothing without an event: `opened` belongs to pull_request, `created` to
// issue_comment, and the same word means different things across events. This refusal is what stands
// in for the closed set that Events has and Actions cannot.
func TestAnActionFilterWithNoEventFilterIsRefused(t *testing.T) {
	v := &ValidationError{}
	TriggerSpec{Actions: []string{"opened"}}.Validate(CodeSource{Kind: CodeSourceGit}, v)
	if !hasField(v, "trigger.actions") {
		t.Fatalf("accepted an action filter with no events: %v", v)
	}
}

// Pasted from a table or a wiki page. It would compare unequal to every payload, and the definition
// would answer nothing with nothing anywhere saying why — the same silent failure a typo'd event name
// used to be before the set was closed.
func TestWhitespaceAroundAnActionIsRefused(t *testing.T) {
	v := &ValidationError{}
	TriggerSpec{Events: []string{"pull_request"}, Actions: []string{" opened"}}.
		Validate(CodeSource{Kind: CodeSourceGit}, v)
	if len(v.Errors) == 0 {
		t.Error("accepted")
	}
}

// Configured has to see the action list too, or a definition filtering only on actions would be
// reported as having no trigger at all — and the screens read that to decide whether to show the
// section.
func TestATriggerWithOnlyAnActionFilterCountsAsConfigured(t *testing.T) {
	if !(TriggerSpec{Actions: []string{"opened"}}).Configured() {
		t.Error("reported as unconfigured")
	}
}

func hasField(v *ValidationError, field string) bool {
	for _, f := range v.Errors {
		if f.Field == field {
			return true
		}
	}
	return false
}
