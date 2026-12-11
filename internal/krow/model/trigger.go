package model

import (
	"regexp"
	"slices"
	"strings"
)

// TriggerSpec is which forge deliveries may launch this definition, and whether they choose the code.
//
// The webhook that launches on a push has existed since the forge integration shipped, and two things
// about it were unconfigurable. Every delivery of every subscribed event launched, because the only
// filter was which events the hook was subscribed to in GitHub — where there is no branch filter at
// all, so "run on main" was not expressible anywhere. And the payload's ref was read and deliberately
// ignored, so a push launched the definition's *frozen* revision: a signal saying "go", not a request
// to test the commit that arrived. For an operational job that is right. For a pipeline it is not what
// anybody means.
//
// This type is the definition's half of the answer. It is part of the spec, therefore in the spec
// hash, therefore reviewable as a change to the definition — which is correct, because it changes what
// the definition will do. The delivery's own values never enter the hash; see LaunchRequest.Revision.
//
// # The zero value is today's behaviour
//
// No events, no refs, no following: accept any delivery, run the frozen revision. That is what every
// definition already does, so adding this field changes nothing until somebody fills it in — the
// default that is safe when forgotten.
type TriggerSpec struct {
	// Events accepted, matched against the forge's event name — GitHub's `X-GitHub-Event`. Empty
	// accepts any event the hook is subscribed to.
	Events []string `json:"events,omitempty"`

	// Refs accepted, as glob patterns. Empty accepts any ref.
	//
	// One field for branches and tags rather than two, because a ref is one namespace and two fields
	// would be two mechanisms for one question — the same reasoning that desugared `inventoryArgs`
	// into a contribution. A pattern is matched against both the full ref (`refs/heads/main`) and its
	// short name (`main`), so the common case is the short spelling and the powerful case is still
	// available: `refs/tags/*` selects every tag, `release/*` every release branch.
	Refs []string `json:"refs,omitempty"`

	// Actions accepted, matched against the payload's `action`. Empty accepts any.
	//
	// This exists because most forge events fire several times for one thing happening. A
	// `pull_request` is delivered `opened`, then `synchronize` on every push, then `closed`. A
	// definition subscribed to the event name alone answers all of them — three runs for one pull
	// request — and every one of them looks like a correctly delivered hook in the forge's log.
	//
	// The vocabulary is per event and the forges publish dozens of values, so this is not a closed set
	// the way Events is. What replaces that safety net is a refusal: Validate will not accept an
	// action filter without an event filter, because an action name means nothing on its own.
	Actions []string `json:"actions,omitempty"`

	// FollowRef runs the commit the delivery carried instead of the definition's pinned revision.
	//
	// This is the opt-in that turns the hook from a signal into a pipeline, and it is off by default
	// because of what it hands over: with it on, **whoever can push to that repository chooses the
	// code this definition runs**. That is inherent to continuous integration rather than a flaw, but
	// it is the opposite of what every other part of this product guarantees — an author pins a
	// revision and that is what runs — so it is a decision somebody makes per definition, in the
	// spec, visible on the screen and in the diff.
	//
	// Validate refuses it with no Refs. "Follow whatever arrives, from anywhere" has to be written
	// as `*` rather than obtained by leaving a box empty.
	FollowRef bool `json:"followRef,omitempty"`
}

// Configured reports whether this definition constrains its deliveries at all.
func (t TriggerSpec) Configured() bool {
	return len(t.Events) > 0 || len(t.Refs) > 0 || len(t.Actions) > 0 ||
		t.FollowRef
}

// triggerEvents is the set of forge events a definition may name.
//
// Closed, and the closure is the point rather than caution: a typo'd event name is a trigger that
// silently never fires, which is precisely the failure this codebase refuses to ship — there would be
// nothing on any screen and nothing in any log, only a pipeline that does not run. So an unknown name
// is refused at the form with the list in the message.
//
// GitHub publishes some seventy event types. These are the ones a job in this product plausibly
// answers; the rest are repository administration. Adding one is a line here.
var triggerEvents = []string{
	"push",
	"pull_request",
	"pull_request_review",
	"create", // a branch or tag was created — GitHub has no separate "tag" event
	"delete",
	"release",
	"workflow_dispatch",
	"repository_dispatch",
	"workflow_run",
	"check_run",
	"check_suite",
	"deployment",
	"deployment_status",
	"issue_comment",
	"schedule",
}

// TriggerEvents returns the accepted event names, for the form's picker.
func TriggerEvents() []string { return append([]string{}, triggerEvents...) }

func knownTriggerEvent(name string) bool {
	return slices.Contains(triggerEvents, name)
}

// maxTriggerPatterns bounds each list. Generous for any real configuration and present because these
// are matched one by one against every delivery, and a list somebody pasted a file into would make a
// hook slow for no reason.
const maxTriggerPatterns = 32

// Validate checks the trigger. It cannot know whether the hook is actually configured in the forge —
// that is the forge's side — so it checks only what is decidable here.
//
// It takes the code source because the one cross-field rule needs it: following a ref is meaningless
// without a repository to resolve it in, and a snippet definition that claimed to follow one would be
// a screen saying something untrue.
func (t TriggerSpec) Validate(code CodeSource, v *ValidationError) {
	if len(t.Events) > maxTriggerPatterns {
		v.add("trigger.events", "%d events is more than the %d this accepts", len(t.Events), maxTriggerPatterns)
	}
	if len(t.Refs) > maxTriggerPatterns {
		v.add("trigger.refs", "%d ref patterns is more than the %d this accepts", len(t.Refs), maxTriggerPatterns)
	}
	seen := map[string]bool{}
	for _, e := range t.Events {
		switch {
		case e == "":
			v.add("trigger.events", "an empty event name accepts nothing; remove the row instead")
		case !knownTriggerEvent(e):
			// Named, with the list, because the alternative is a hook that looks configured and
			// fires for nothing.
			v.add("trigger.events", "unknown forge event %q, so this trigger would never fire. "+
				"One of: %s", e, strings.Join(triggerEvents, ", "))
		case seen[e]:
			v.add("trigger.events", "event %q is listed twice", e)
		}
		seen[e] = true
	}
	if len(t.Actions) > maxTriggerPatterns {
		v.add("trigger.actions", "%d actions is more than the %d this accepts",
			len(t.Actions), maxTriggerPatterns)
	}
	// An action filter with no event filter cannot be checked and cannot be meant: `opened` belongs to
	// `pull_request`, `created` to `issue_comment`, and the same word means different things across
	// events. Refused here because there is no closed set to check the name against — this is the
	// substitute for one.
	if len(t.Actions) > 0 && len(t.Events) == 0 {
		v.add("trigger.actions", "an action filter needs an event filter beside it: `created` belongs "+
			"to issue_comment and `opened` to pull_request, and on its own it would refuse every "+
			"delivery that carries no action at all. Name the events this definition answers")
	}
	seenAction := map[string]bool{}
	for _, a := range t.Actions {
		switch {
		case a == "":
			v.add("trigger.actions", "an empty action accepts nothing; remove the row instead")
		case strings.TrimSpace(a) != a:
			// Pasted from a table or a doc. It would compare unequal to every payload and the
			// definition would answer nothing, with nothing anywhere saying why.
			v.add("trigger.actions", "action %q has whitespace around it, so it would match no "+
				"delivery", a)
		case seenAction[a]:
			v.add("trigger.actions", "action %q is listed twice", a)
		}
		seenAction[a] = true
	}
	for _, r := range t.Refs {
		if r == "" {
			v.add("trigger.refs", "an empty ref pattern matches nothing; remove the row instead")
			continue
		}
		// refGlob is the matcher, so a pattern it rejects has to be refused here — otherwise it would
		// silently match nothing, which is the same silent failure as a typo'd event. Validating with
		// a *different* matcher than the one that runs is how the two come to disagree, which is
		// exactly what happened while this called path.Match and the runtime did not.
		if _, err := refGlob(r); err != nil {
			v.add("trigger.refs", "%q is not a valid pattern (%v). `*` matches any run of characters "+
				"and `?` a single one; `main`, `release/*` and `refs/tags/v*` are all valid", r, err)
		}
	}
	if !t.FollowRef {
		return
	}
	if code.Kind != CodeSourceGit {
		v.add("trigger.followRef", "only a job whose code comes from a repository can run the commit "+
			"a delivery carried — there is no ref to follow for a snippet. Clear this, or point the "+
			"job at a repository")
	}
	if len(t.Refs) == 0 {
		// The one place this type refuses something that would work, and it refuses it because it
		// would work *too broadly*: following the ref with no filter runs whatever lands on any
		// branch, including one somebody opened a moment ago. Writing `*` is allowed and is the
		// point — it makes the decision appear in the spec instead of in an empty box.
		v.add("trigger.refs", "running the delivery's own commit requires naming which refs are "+
			"accepted: without that, a push to any branch — including a new one — runs its code. "+
			"Use `main` for the usual case, or `*` to accept every ref deliberately")
	}
}

// Accepts reports whether a delivery of event on ref may launch, and why not when it may not.
//
// A pure function of the delivery and the spec, which is what keeps this on the right side of the
// tripwire: filtering records nothing, counts nothing and remembers no delivery. A refused delivery is
// refused again identically if the forge redelivers it.
//
// The reason is returned rather than logged here because it has two readers with different needs: the
// forge's delivery log, which is where somebody debugging a hook looks, and krow's own log.
func (t TriggerSpec) Accepts(d Delivery) (bool, string) {
	if len(t.Events) > 0 && !containsFold(t.Events, d.Event) {
		return false, "this definition accepts " + strings.Join(t.Events, ", ") +
			" and this delivery was " + describe(d.Event)
	}
	// Before the ref check, because an action mismatch is the ordinary refusal — two deliveries in
	// three for a `pull_request` — and a message naming the ref would send somebody to the wrong field.
	if len(t.Actions) > 0 {
		if d.Action == "" {
			// The same choice the empty ref makes below: a filter that cannot be applied refuses. A
			// `push` carries no action, so subscribing to both `push` and `pull_request` while
			// filtering on `opened` means the pushes stop arriving — which is surprising, and is why
			// it is said rather than silently done.
			return false, "this definition accepts only the actions " + strings.Join(t.Actions, ", ") +
				", and this " + describe(d.Event) + " delivery carried none. Remove the action " +
				"filter to accept an event that has no action"
		}
		if !containsFold(t.Actions, d.Action) {
			return false, "this definition accepts the actions " + strings.Join(t.Actions, ", ") +
				" and this delivery was " + d.Action
		}
	}
	if len(t.Refs) == 0 {
		return true, ""
	}
	ref := d.Ref
	// A delivery with no ref — a `workflow_dispatch` on a repository, an `issue_comment` — cannot be
	// matched against a ref filter. Refused rather than admitted: a filter that silently does not
	// apply is a filter somebody believes is protecting them.
	if ref == "" {
		return false, "this definition accepts only the refs " + strings.Join(t.Refs, ", ") +
			", and this delivery carried none, so there is nothing to match. Remove the ref " +
			"patterns to accept an event that has no ref"
	}
	for _, pattern := range t.Refs {
		if matchesRef(pattern, ref) {
			return true, ""
		}
	}
	return false, "this definition accepts the refs " + strings.Join(t.Refs, ", ") +
		" and this delivery was for " + ref
}

// Delivery is what a forge event carried, reduced to what a trigger filters on.
//
// A struct rather than a parameter list, because the list has now grown twice and each growth
// silently changed the meaning of every existing call. A caller that knows nothing about Action
// passes the zero value, which is "the event carried none" — and Accepts treats an unappliable filter
// as a refusal, so the failure is a message rather than a launch.
type Delivery struct {
	// Event is the forge's event name, normalised into the vocabulary Events accepts.
	Event string
	// Ref is `refs/heads/main` or `refs/tags/v1`, or empty for an event that carries none.
	Ref string
	// Action is the payload's `action`: `opened` on a pull_request, `created` on an
	// issue_comment, empty on a push.
	Action string
}

// matchesRef matches a pattern against a ref in both spellings.
//
// `main` is what people write and `refs/heads/main` is what the payload carries, so both are tried;
// `refs/tags/v*` is written when the distinction matters and matches the full form only.
func matchesRef(pattern, ref string) bool {
	re, err := refGlob(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(strings.ToLower(ref)) || re.MatchString(strings.ToLower(ShortRef(ref)))
}

// refGlob compiles a ref pattern to a regexp in which `*` crosses `/`.
//
// path.Match was the obvious matcher and it is the wrong one here: its `*` stops at a separator,
// because it was written for filesystem paths where that is the point. A ref is not a path — the
// slashes in `refs/heads/release/1.2` are not directories — so `*` matched `refs/heads/main` and not
// `refs/heads/release/1.2`, while Validate *instructs* the author to "use `*` to accept every ref
// deliberately" and the form's hint repeats it. Every push to a `feature/…`, `release/…`,
// `dependabot/…` or `renovate/…` branch then answered 200 with "Nothing was launched" and showed
// green in the forge's delivery log: the pipeline silently never ran, on the one pattern the product
// tells people to write.
//
// The pattern is quoted first and only the two wildcards re-opened, so a pattern containing regexp
// metacharacters cannot become a pattern of its own; anchored at both ends, so it matches a whole ref
// rather than a substring of one.
func refGlob(pattern string) (*regexp.Regexp, error) {
	quoted := regexp.QuoteMeta(strings.ToLower(pattern))
	quoted = strings.ReplaceAll(quoted, `\*`, `.*`)
	quoted = strings.ReplaceAll(quoted, `\?`, `.`)
	return regexp.Compile(`^` + quoted + `$`)
}

// ShortRef strips the `refs/heads/` or `refs/tags/` prefix. Exported because the screens show it: a
// run that says it built `main` is read faster than one that says `refs/heads/main`.
func ShortRef(ref string) string {
	for _, prefix := range []string{"refs/heads/", "refs/tags/", "refs/"} {
		if s, ok := strings.CutPrefix(ref, prefix); ok {
			return s
		}
	}
	return ref
}

func containsFold(list []string, want string) bool {
	for _, s := range list {
		if strings.EqualFold(s, want) {
			return true
		}
	}
	return false
}

// describe names an event for a message, including the case where there was not one.
func describe(event string) string {
	if strings.TrimSpace(event) == "" {
		return "sent without an event name"
	}
	return event
}
