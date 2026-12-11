package ui

import (
	"strings"
	"testing"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// Replaying a run is only useful if the values are the ones it used, and only *safe* if they are
// filtered through the definition as it is today. A definition can be edited between a run and its
// replay, and applying an old value that no longer fits would launch something other than what the
// button promises.

func replayView(params []model.ParameterSpec) LaunchView {
	d := model.Definition{Spec: model.DefinitionSpec{Parameters: params}}
	return NewLaunchView(d, nil)
}

func TestAReplayFillsTheSurveyWithWhatThatRunUsed(t *testing.T) {
	l := replayView([]model.ParameterSpec{
		{Name: "report_date", Type: model.ParameterTypeString, Default: "yesterday"},
		{Name: "dry_run", Type: model.ParameterTypeBool, Default: "false"},
	})
	note := l.prefillFrom(archive.Execution{
		SpecHash: "sha256:same",
		Parameters: []archive.ExecutionParameter{
			{Name: "report_date", Value: "2026-07-01"},
			{Name: "dry_run", Value: "true"},
		},
	}, "sha256:same")

	if note != "" {
		t.Errorf("an exact replay produced a notice: %q — silence is better than 'nothing to report'", note)
	}
	got := map[string]string{}
	for _, p := range l.Params {
		got[p.Name] = p.Value
	}
	if got["report_date"] != "2026-07-01" || got["dry_run"] != "true" {
		t.Errorf("the survey was not filled from the run: %v", got)
	}
}

// The definition was edited since. "Run again" is then not a repetition, and both hashes are stored
// so krow knows rather than suspects.
func TestAReplayOfAnEditedDefinitionSaysItIsNotARepetition(t *testing.T) {
	l := replayView([]model.ParameterSpec{{Name: "report_date", Type: model.ParameterTypeString}})
	note := l.prefillFrom(archive.Execution{
		SpecHash:   "sha256:then",
		Parameters: []archive.ExecutionParameter{{Name: "report_date", Value: "2026-07-01"}},
	}, "sha256:now")

	if !strings.Contains(note, "not a") {
		t.Errorf("a replay across an edit did not say so: %q", note)
	}
	// The values are still offered — they are what that run used, which is the whole request.
	if l.Params[0].Value != "2026-07-01" {
		t.Errorf("the values were dropped along with the reassurance: %q", l.Params[0].Value)
	}
}

// A choice whose allowed values moved. Pre-filling it would put a value in the form that its own
// picker does not offer, and the submit would then fail on something the person did not type.
func TestAValueThatIsNoLongerAChoiceIsDroppedAndSaidSo(t *testing.T) {
	l := replayView([]model.ParameterSpec{{
		Name: "target_env", Type: model.ParameterTypeChoice,
		Default: "staging", Options: []string{"staging", "production"},
	}})
	note := l.prefillFrom(archive.Execution{
		Parameters: []archive.ExecutionParameter{{Name: "target_env", Value: "sandbox"}},
	}, "")

	if l.Params[0].Value != "staging" {
		t.Errorf("a value the picker does not offer was pre-filled: %q", l.Params[0].Value)
	}
	if !strings.Contains(note, "target_env") || !strings.Contains(note, "choices") {
		t.Errorf("the notice does not name what was dropped: %q", note)
	}
}

// A parameter the definition no longer declares. Silently discarding it would leave somebody
// wondering why the replay behaved differently.
func TestAParameterThatNoLongerExistsIsReported(t *testing.T) {
	l := replayView([]model.ParameterSpec{{Name: "report_date", Type: model.ParameterTypeString}})
	note := l.prefillFrom(archive.Execution{
		Parameters: []archive.ExecutionParameter{
			{Name: "report_date", Value: "2026-07-01"},
			{Name: "removed_since", Value: "x"},
		},
	}, "")

	if !strings.Contains(note, "removed_since") {
		t.Errorf("a dropped parameter was not mentioned: %q", note)
	}
	if l.Params[0].Value != "2026-07-01" {
		t.Error("the surviving parameter was not filled in")
	}
}

// A parameter added to the definition after that run. Its declared default stands: leaving it blank
// because an old run predates it would be worse than filling it with what the job says it wants.
func TestAParameterAddedSinceKeepsItsDefault(t *testing.T) {
	l := replayView([]model.ParameterSpec{
		{Name: "report_date", Type: model.ParameterTypeString},
		{Name: "added_later", Type: model.ParameterTypeString, Default: "sensible"},
	})
	note := l.prefillFrom(archive.Execution{
		Parameters: []archive.ExecutionParameter{{Name: "report_date", Value: "2026-07-01"}},
	}, "")

	if note != "" {
		t.Errorf("a new parameter was reported as a problem: %q", note)
	}
	if l.Params[1].Value != "sensible" {
		t.Errorf("the new parameter lost its default: %q", l.Params[1].Value)
	}
}
