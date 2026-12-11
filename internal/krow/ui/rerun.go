package ui

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"krow/internal/archive"
)

// replayURL is the launch form, carrying the run whose values it should open with.
//
// Built here so the template cannot get the escaping wrong, and a GET because it changes nothing:
// it renders a form. The mutation is still the POST behind the Run button on that form.
func replayURL(job, executionID string) string {
	return jobURL(job, "launch") + "?from=" + url.QueryEscape(executionID)
}

// Replaying a run: the launch form, pre-filled with what a past occurrence was launched with.
//
// The values are on the archive row already — the emitter stamps them onto the pod template as
// annotations and the watcher reads them back — so this adds no storage. What it adds is the two
// sentences that make a replay honest, and they are the whole reason this is not a one-click
// button that just launches.
//
// **The definition may have changed since.** A parameter that existed then may be gone; a choice's
// allowed values may have moved; an option that was promptable may have been frozen. So the archived
// values are *filtered through what the definition declares today*, and anything that no longer fits
// is dropped and said. Applying it silently would launch something other than what the button
// promises, which is the one thing a replay must not do.
//
// **The code may have changed since.** krow stores the spec hash of the run and of the definition,
// so the two are comparable exactly and for free. When they differ, "run again" is not a repetition:
// the image, the command or the script have moved underneath it, and the person replaying last
// week's failure deserves to be told before they press the button rather than after.

// prefillFrom overlays an archived run's values onto a fresh launch view.
//
// Returns the notice the form shows. Empty when the replay is exact — no notice is better than
// "nothing to report", which is a sentence people learn to skip past.
func (l *LaunchView) prefillFrom(e archive.Execution, currentSpecHash string) string {
	// Indexed once. The row carries them as ordered pairs because that is how they were annotated;
	// what this needs is a lookup.
	params := map[string]string{}
	for _, p := range e.Parameters {
		params[p.Name] = p.Value
	}
	options := map[string]string{}
	for _, o := range e.Options {
		options[o.Name] = o.Value
	}

	var dropped []string
	for i := range l.Params {
		v, ok := params[l.Params[i].Name]
		if !ok {
			// Declared now, absent then. The definition's own default stands — that is a *new*
			// parameter, and leaving it blank because an old run predates it would be worse.
			continue
		}
		delete(params, l.Params[i].Name)
		// A choice whose allowed values have changed. Refused rather than pre-filled, because the
		// form would otherwise submit a value its own picker does not offer.
		if len(l.Params[i].Options) > 0 && !slices.Contains(l.Params[i].Options, v) {
			dropped = append(dropped, fmt.Sprintf("%s=%q is no longer one of its choices", l.Params[i].Name, v))
			continue
		}
		l.Params[i].Value = v
	}
	for name := range params {
		dropped = append(dropped, fmt.Sprintf("%s is no longer a parameter of this job", name))
	}

	for i := range l.Options {
		if v, ok := options[l.Options[i].Name]; ok {
			l.Options[i].Value = v
			delete(options, l.Options[i].Name)
		}
	}
	// What is left is an option the run used and the form cannot offer: the descriptor no longer
	// declares it, or it is no longer promptable and the definition's frozen value wins. Both are
	// the same news to the reader — it will not be applied — and neither is an error.
	for name := range options {
		dropped = append(dropped, fmt.Sprintf(
			"%s cannot be set at launch any more, so this run will use the job's value", name))
	}
	slices.Sort(dropped)

	var notes []string
	if currentSpecHash != "" && e.SpecHash != "" && currentSpecHash != e.SpecHash {
		// The precise statement, because the vague one ("this may have changed") is unusable. Both
		// hashes are stored, so krow knows rather than suspects.
		notes = append(notes, "This job has been edited since that run, so this is not a "+
			"repetition of it: the code, the image or the command may differ. The values below are "+
			"the ones it used.")
	}
	if len(dropped) > 0 {
		notes = append(notes, "Some of that run's values no longer fit this job and were not "+
			"filled in — "+strings.Join(dropped, "; ")+".")
	}
	return strings.Join(notes, " ")
}
