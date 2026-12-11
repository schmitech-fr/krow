package model

import (
	"strings"
	"testing"
)

// Trigger filtering, which is a pure function of the delivery — no counter, no record, no memory of
// a delivery having arrived. A refused delivery is refused identically when the forge redelivers it.

// TestTheZeroTriggerAcceptsWhatItAlwaysDid is the compatibility guard. Every definition in every
// existing install has a zero trigger, and the webhook launched all of them.
func TestTheZeroTriggerAcceptsWhatItAlwaysDid(t *testing.T) {
	var zero TriggerSpec
	if zero.Configured() {
		t.Error("the zero trigger reports itself configured")
	}
	for _, tc := range []struct{ event, ref string }{
		{"push", "refs/heads/main"},
		{"pull_request", ""},
		{"release", "refs/tags/v1.2.3"},
		{"", ""},
	} {
		if ok, why := zero.Accepts(Delivery{Event: tc.event, Ref: tc.ref}); !ok {
			t.Errorf("the zero trigger refused %q on %q: %s", tc.event, tc.ref, why)
		}
	}
}

func TestAnEventFilterRefusesTheOtherEvents(t *testing.T) {
	tr := TriggerSpec{Events: []string{"push"}}

	if ok, _ := tr.Accepts(Delivery{Event: "push", Ref: "refs/heads/main"}); !ok {
		t.Error("a push was refused by a push filter")
	}
	ok, why := tr.Accepts(Delivery{Event: "pull_request", Ref: "refs/heads/main"})
	if ok {
		t.Fatal("a pull_request passed a push-only filter")
	}
	// The reason goes back to GitHub's delivery log, which is where somebody debugging a hook is
	// looking. "Refused" on its own sends them to read krow's logs instead.
	for _, want := range []string{"push", "pull_request"} {
		if !strings.Contains(why, want) {
			t.Errorf("the reason does not mention %q: %s", want, why)
		}
	}
}

// TestARefPatternIsMatchedInBothSpellings — `main` is what a person writes, `refs/heads/main` is what
// the payload carries, and requiring the long form would make the common case the awkward one.
func TestARefPatternIsMatchedInBothSpellings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pattern string
		ref     string
		want    bool
	}{
		{"the short name people write", "main", "refs/heads/main", true},
		{"the full ref", "refs/heads/main", "refs/heads/main", true},
		{"a branch glob", "release/*", "refs/heads/release/2026-08", true},
		{"tags only, by full ref", "refs/tags/*", "refs/tags/v1.2.3", true},
		{"a tag glob on the short name", "v*", "refs/tags/v1.2.3", true},
		{"everything, deliberately", "*", "refs/heads/anything", true},
		{"a branch that is not the one named", "main", "refs/heads/develop", false},
		// The trap worth pinning: a tags-only filter must not admit a branch that happens to be
		// named the same, or "release only on a tag" would fire on every push to a release branch.
		{"a tag filter does not admit a branch", "refs/tags/*", "refs/heads/v1.2.3", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := TriggerSpec{Refs: []string{tc.pattern}}
			if ok, _ := tr.Accepts(Delivery{Event: "push", Ref: tc.ref}); ok != tc.want {
				t.Errorf("pattern %q against %q = %v, want %v", tc.pattern, tc.ref, ok, tc.want)
			}
		})
	}
}

// TestADeliveryWithNoRefIsRefusedByARefFilter. A filter that silently does not apply is a filter
// somebody believes is protecting them.
func TestADeliveryWithNoRefIsRefusedByARefFilter(t *testing.T) {
	tr := TriggerSpec{Refs: []string{"main"}}
	ok, why := tr.Accepts(Delivery{Event: "workflow_dispatch", Ref: ""})
	if ok {
		t.Fatal("a delivery with no ref passed a ref filter, so the filter did not apply")
	}
	if !strings.Contains(why, "carried none") {
		t.Errorf("the reason does not explain that there was no ref to match: %s", why)
	}
}

// TestAnUnknownEventIsRefusedAtAuthoring. A typo'd event name is a trigger that fires for nothing,
// with nothing on any screen and nothing in any log — the silent failure this codebase refuses.
func TestAnUnknownEventIsRefusedAtAuthoring(t *testing.T) {
	v := &ValidationError{}
	TriggerSpec{Events: []string{"pushh"}}.Validate(gitCode(), v)

	err := v.orNil()
	if err == nil {
		t.Fatal("accepted an event GitHub never sends; the hook would look configured and fire for nothing")
	}
	// The list is in the message because the fix is picking the right name and nobody remembers them.
	if !strings.Contains(err.Error(), "push") {
		t.Errorf("the refusal does not offer the valid names: %v", err)
	}
}

// TestFollowingARefRequiresSayingWhichRefs is the safety rule, and it refuses something that would
// have worked — too broadly. Following with no filter runs whatever lands on any branch, including
// one somebody opened a moment ago.
func TestFollowingARefRequiresSayingWhichRefs(t *testing.T) {
	v := &ValidationError{}
	TriggerSpec{FollowRef: true}.Validate(gitCode(), v)
	if v.orNil() == nil {
		t.Fatal("accepted follow-the-ref with no ref filter: a push to any new branch would run its code")
	}

	// And `*` is accepted, because the point is to make the decision appear in the spec rather than
	// to forbid it.
	v = &ValidationError{}
	TriggerSpec{FollowRef: true, Refs: []string{"*"}}.Validate(gitCode(), v)
	if err := v.orNil(); err != nil {
		t.Errorf("refused an explicit `*`, which is how somebody says they meant it: %v", err)
	}
}

// TestASnippetCannotFollowARef — there is no ref to follow, so the screen would be saying something
// untrue about what runs.
func TestASnippetCannotFollowARef(t *testing.T) {
	v := &ValidationError{}
	code := CodeSource{Kind: CodeSourceSnippet, Snippet: &SnippetSource{Filename: "x.py", Content: "1"}}
	TriggerSpec{FollowRef: true, Refs: []string{"main"}}.Validate(code, v)

	err := v.orNil()
	if err == nil {
		t.Fatal("a snippet definition was allowed to follow a delivery's ref")
	}
	if !strings.Contains(err.Error(), "repository") {
		t.Errorf("the refusal does not name the fix: %v", err)
	}
}

func TestShortRefIsWhatAScreenShows(t *testing.T) {
	for ref, want := range map[string]string{
		"refs/heads/main":            "main",
		"refs/tags/v1.2.3":           "v1.2.3",
		"refs/heads/release/2026-08": "release/2026-08",
		"main":                       "main",
	} {
		if got := ShortRef(ref); got != want {
			t.Errorf("ShortRef(%q) = %q, want %q", ref, got, want)
		}
	}
}

func gitCode() CodeSource {
	return CodeSource{
		Kind: CodeSourceGit,
		Git:  &GitSource{URL: "https://github.com/example/pipelines.git", Revision: "main"},
	}
}

// TestAStarPatternMatchesABranchWithSlashes is the pattern the product itself instructs authors to
// write, and it silently matched nothing.
//
// Validate refuses followRef with no refs and says to "use `*` to accept every ref deliberately";
// the form's hint repeats it. matchesRef used path.Match, whose `*` stops at a separator because it
// was written for filesystem paths — so every push to a feature/…, release/…, dependabot/… or
// renovate/… branch answered 200 with "Nothing was launched" and showed green in the forge.
func TestAStarPatternMatchesABranchWithSlashes(t *testing.T) {
	tr := TriggerSpec{Refs: []string{"*"}}
	for _, ref := range []string{
		"refs/heads/main",
		"refs/heads/release/1.2",
		"refs/heads/dependabot/go_modules/golang.org/x/crypto-0.54.0",
		"refs/tags/v1.0",
	} {
		if ok, why := tr.Accepts(Delivery{Event: "push", Ref: ref}); !ok {
			t.Errorf("`*` did not match %q: %s", ref, why)
		}
	}
}

// TestAPrefixPatternStillStopsWhereItShould — `*` crossing slashes must not turn every pattern into
// a prefix match, or "only release branches" would accept anything beginning with the same letters.
func TestAPrefixPatternStillStopsWhereItShould(t *testing.T) {
	tr := TriggerSpec{Refs: []string{"release/*"}}
	if ok, _ := tr.Accepts(Delivery{Event: "push", Ref: "refs/heads/release/1.2"}); !ok {
		t.Error("release/* did not match release/1.2")
	}
	if ok, _ := tr.Accepts(Delivery{Event: "push", Ref: "refs/heads/release-candidate"}); ok {
		t.Error("release/* matched release-candidate, so the slash stopped meaning anything")
	}
	// And a ref carrying regexp metacharacters is matched literally, not compiled.
	if ok, _ := tr.Accepts(Delivery{Event: "push", Ref: "refs/heads/release/.*"}); !ok {
		t.Error("a ref containing regexp metacharacters was not matched literally")
	}
	exact := TriggerSpec{Refs: []string{"main"}}
	if ok, _ := exact.Accepts(Delivery{Event: "push", Ref: "refs/heads/mainX"}); ok {
		t.Error("the pattern is not anchored: `main` matched mainX")
	}
}
