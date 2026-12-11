package ui

import (
	"net/url"
	"testing"
	"time"

	"krow/internal/krow/model"
)

func runtimes() []RuntimeOption {
	return []RuntimeOption{
		{Name: "python-3.12", Label: "Python 3.12", Manager: "pip"},
		{Name: "bash-5.2", Label: "Bash 5.2"},
	}
}

func baseValues() url.Values {
	return url.Values{
		"name":            {"nightly-report"},
		"namespace":       {"krow-jobs"},
		"codeKind":        {"snippet"},
		"snippetFilename": {"main.py"},
		"snippetContent":  {"print('hi')\n"},
		"runtimeKind":     {"catalog"},
		"runtimeRef":      {"python-3.12"},
		"scheduleMode":    {"on-demand"},
		"cpuRequest":      {"100m"},
		"cpuLimit":        {"1"},
		"memoryRequest":   {"128Mi"},
		"memoryLimit":     {"512Mi"},
		"ttl":             {"86400"},
		"backoffLimit":    {"0"},
		"serviceAccount":  {"krow-job-default"},
		"egressMode":      {"deny-all"},
	}
}

func TestDecodeProducesAValidOnDemandSpec(t *testing.T) {
	f := DecodeForm(baseValues(), "/jobs", true, runtimes(), library())
	spec, perr := f.Spec()
	if perr != nil {
		t.Fatalf("unexpected parse errors: %v", perr.Errors)
	}
	spec = resolved(t, spec)
	if err := spec.Validate(); err != nil {
		t.Fatalf("decoded spec must validate: %v", err)
	}
	// The default is the on-demand regime, which is what "Schedule is nil" means.
	if spec.Schedule != nil {
		t.Errorf("on-demand form must produce a nil schedule, got %+v", spec.Schedule)
	}
}

// TestScheduleIsANullableFieldNotAMode is the property that makes the one-click
// conversion possible: the same form, switched, produces the same spec plus a
// schedule — nothing else changes, so converting cannot lose anything.
func TestScheduleIsANullableFieldNotAMode(t *testing.T) {
	onDemand, _ := DecodeForm(baseValues(), "/d", true, runtimes(), library()).Spec()

	v := baseValues()
	v.Set("scheduleMode", "cron")
	v.Set("cron", "0 3 * * *")
	v.Set("timeZone", "Europe/Paris")
	scheduled, perr := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if perr != nil {
		t.Fatalf("unexpected parse errors: %v", perr.Errors)
	}
	if err := scheduled.Validate(); err != nil {
		t.Fatalf("scheduled spec must validate: %v", err)
	}
	if scheduled.Schedule == nil {
		t.Fatal("expected a schedule")
	}
	if got := scheduled.Schedule.Cron; got != "0 3 * * *" {
		t.Errorf("cron = %q", got)
	}
	if got := scheduled.Schedule.TimeZone; got != "Europe/Paris" {
		t.Errorf("timeZone = %q", got)
	}
	// Forbid rather than Allow: the common case is a report, where two copies racing
	// is worse than one run being skipped.
	if got := scheduled.Schedule.ConcurrencyPolicy; got != model.ForbidConcurrent {
		t.Errorf("concurrencyPolicy = %q, want Forbid", got)
	}

	stripped := scheduled
	stripped.Schedule = nil
	if !specsEqual(t, stripped, onDemand) {
		t.Error("adding a schedule changed something other than the schedule")
	}
}

// TestUTCIsNotWrittenIntoTheSpec keeps the spec hash stable: the form always shows a
// zone, but an empty timeZone and "UTC" must not produce two different hashes for
// what is the same schedule.
func TestUTCIsNotWrittenIntoTheSpec(t *testing.T) {
	v := baseValues()
	v.Set("scheduleMode", "cron")
	v.Set("cron", "0 3 * * *")
	v.Set("timeZone", "UTC")
	spec, _ := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if spec.Schedule.TimeZone != "" {
		t.Errorf("timeZone = %q, want empty (the controller's zone)", spec.Schedule.TimeZone)
	}
}

// TestRepeatedRowsPairPositionally is the reason every row column is a text input or
// a select and never a checkbox: an unchecked checkbox is simply absent from the POST
// body, which would shift every later row's values into the wrong row.
func TestRepeatedRowsPairPositionally(t *testing.T) {
	v := baseValues()
	v["param.name"] = []string{"REPORT_DATE", "", "MODE"}
	v["param.type"] = []string{"string", "string", "choice"}
	v["param.default"] = []string{"", "", "fast"}
	v["param.required"] = []string{"1", "0", "0"}
	v["param.description"] = []string{"which day", "", "how hard to try"}
	v["param.options"] = []string{"", "", "fast, slow"}

	spec, perr := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if perr != nil {
		t.Fatalf("unexpected parse errors: %v", perr.Errors)
	}
	if len(spec.Parameters) != 2 {
		t.Fatalf("blank rows must be dropped: got %d parameters", len(spec.Parameters))
	}
	// The blank middle row must not have shifted MODE's values onto it.
	if spec.Parameters[0].Name != "REPORT_DATE" || !spec.Parameters[0].Required {
		t.Errorf("first parameter = %+v", spec.Parameters[0])
	}
	mode := spec.Parameters[1]
	if mode.Name != "MODE" || mode.Type != model.ParameterTypeChoice || mode.Default != "fast" {
		t.Errorf("second parameter = %+v", mode)
	}
	if len(mode.Options) != 2 || mode.Options[0] != "fast" || mode.Options[1] != "slow" {
		t.Errorf("choice options = %v", mode.Options)
	}
	// The options column must not have consumed the description. They shared one column until the
	// survey rewrite, and the consequence was that a choice — the one question whose meaning is
	// least guessable from its name — could never carry an explanation.
	if mode.Description != "how hard to try" {
		t.Errorf("choice description = %q, want it kept alongside the options", mode.Description)
	}
	if err := spec.Validate(); err != nil {
		t.Fatalf("spec must validate: %v", err)
	}
}

func TestSecretRowsCarryNoValue(t *testing.T) {
	v := baseValues()
	v["secret.name"] = []string{"db", "token"}
	v["secret.credentialRef"] = []string{"reporting-db", "reports-api"}
	v["secret.key"] = []string{"password", "token"}
	v["secret.target"] = []string{"env", "file"}
	v["secret.destination"] = []string{"DB_PASSWORD", "/krow/secrets/api-token"}

	spec, perr := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if perr != nil {
		t.Fatalf("unexpected parse errors: %v", perr.Errors)
	}
	// Unresolved, the reference carries a credential name and no Secret name: that is the
	// point of the rule, so it is asserted before resolution rather than assumed away.
	if spec.SecretRefs[0].SecretName != "" {
		t.Errorf("a decoded form must not carry a Secret name: %+v", spec.SecretRefs[0])
	}
	spec = resolved(t, spec)
	if err := spec.Validate(); err != nil {
		t.Fatalf("spec must validate: %v", err)
	}
	if spec.SecretRefs[0].SecretName != "reporting-db" {
		t.Errorf("resolution must fill the Secret name from the credential: %+v", spec.SecretRefs[0])
	}
	if len(spec.SecretRefs) != 2 {
		t.Fatalf("got %d refs", len(spec.SecretRefs))
	}
	if spec.SecretRefs[0].EnvName != "DB_PASSWORD" || spec.SecretRefs[0].MountPath != "" {
		t.Errorf("env target = %+v", spec.SecretRefs[0])
	}
	if spec.SecretRefs[1].MountPath != "/krow/secrets/api-token" || spec.SecretRefs[1].EnvName != "" {
		t.Errorf("file target = %+v", spec.SecretRefs[1])
	}
}

// TestDependencyManagerComesFromTheRuntime covers the one non-orthogonal pair among
// the six code x runtime combinations. Asking the user to restate the manager is how
// you get a definition claiming pip on a Node image.
func TestDependencyManagerComesFromTheRuntime(t *testing.T) {
	v := baseValues()
	v.Set("requirements", "requests==2.32.3\nhttpx\n")
	spec, _ := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if spec.Dependencies.Manager != model.DependencyManagerPip {
		t.Errorf("manager = %q, want pip (from python-3.12)", spec.Dependencies.Manager)
	}
	if len(spec.Dependencies.Requirements) != 2 {
		t.Errorf("requirements = %v", spec.Dependencies.Requirements)
	}

	// A runtime with no package manager must not silently claim one.
	v.Set("runtimeRef", "bash-5.2")
	spec, _ = DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if spec.Dependencies.Manager != model.DependencyManagerNone {
		t.Errorf("manager = %q, want none (bash-5.2 declares no manager)", spec.Dependencies.Manager)
	}

	// With no requirements at all there is no manager to infer, whatever the runtime.
	v.Set("runtimeRef", "python-3.12")
	v.Set("requirements", "")
	spec, _ = DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if spec.Dependencies.Manager != model.DependencyManagerNone {
		t.Errorf("manager = %q, want none", spec.Dependencies.Manager)
	}
}

func TestUnparseableNumbersAreFieldErrorsNotZeroes(t *testing.T) {
	v := baseValues()
	v.Set("ttl", "one day")
	_, perr := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if perr == nil {
		t.Fatal("expected a field error")
	}
	if msg := perr.For("execution.ttlSecondsAfterFinished"); msg == "" {
		t.Fatalf("expected an error on the TTL field, got %v", perr.Errors)
	}
}

// TestPreviewRejectsWhatKubernetesRejects: the preview must use the same restricted
// parser as the save path. A preview computed by a laxer parser is worse than none,
// because it shows run times for an expression the apiserver will refuse.
func TestPreviewRejectsWhatKubernetesRejects(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC) }

	f := Form{ScheduleMode: scheduleCron, Cron: "0 3 * * *", TimeZone: "UTC"}
	f.WithPreview(now)
	if len(f.SchedulePreview) != 3 {
		t.Fatalf("expected 3 upcoming runs, got %v", f.SchedulePreview)
	}
	if f.ScheduleGap != "about every day" {
		t.Errorf("gap = %q", f.ScheduleGap)
	}

	sixFields := Form{ScheduleMode: scheduleCron, Cron: "*/30 * * * * *", TimeZone: "UTC"}
	sixFields.WithPreview(now)
	if len(sixFields.SchedulePreview) != 0 {
		t.Errorf("a six-field expression must not preview: %v", sixFields.SchedulePreview)
	}
}

// TestFormOfRoundTrips: editing a definition and saving it unchanged must produce the
// same spec. If it does not, opening the edit screen silently mutates the job.
func TestFormOfRoundTrips(t *testing.T) {
	original, _ := DecodeForm(withEverything(), "/d", true, runtimes(), library()).Spec()
	original = resolved(t, original)
	if err := original.Validate(); err != nil {
		t.Fatalf("fixture must be valid: %v", err)
	}

	d := model.Definition{Spec: original}
	d.Name, d.Namespace, d.UID = "nightly-report", "krow-jobs", "01ABC"
	f := FormOf(d, runtimes(), library())

	// FormOf appends a blank row to each table, exactly as the browser would submit
	// them; they must be dropped again rather than becoming empty entries.
	again, perr := f.Spec()
	if perr != nil {
		t.Fatalf("re-encoding produced errors: %v", perr.Errors)
	}
	// Resolved on the way back out too, because that is what a save does. A round trip that
	// skipped it would compare a spec with Secret names against one without and always fail.
	again = resolved(t, again)
	if !specsEqual(t, original, again) {
		t.Error("editing and saving unchanged must not alter the spec")
	}
}

func withEverything() url.Values {
	v := baseValues()
	v.Set("displayName", "Nightly report")
	v.Set("description", "Aggregates yesterday")
	v.Set("scheduleMode", "cron")
	v.Set("cron", "0 3 * * *")
	v.Set("timeZone", "Europe/Paris")
	v.Set("concurrencyPolicy", "Forbid")
	v.Set("startingDeadline", "600")
	v.Set("activeDeadline", "3600")
	v.Set("requirements", "requests==2.32.3")
	v.Set("cacheClaim", "pip-cache")
	v.Set("allowCIDRs", "10.0.0.0/8")
	// Two parameters, and the second is a choice *with* a description on purpose: the round trip
	// only exercised a string parameter, which is how the description-eaten-by-options bug survived
	// a passing suite.
	v["param.name"] = []string{"REPORT_DATE", "MODE"}
	v["param.type"] = []string{"string", "choice"}
	v["param.default"] = []string{"", "fast"}
	v["param.required"] = []string{"1", "0"}
	v["param.description"] = []string{"which day", "how hard to try"}
	v["param.options"] = []string{"", "fast, slow"}
	v["env.name"] = []string{"LOG_LEVEL"}
	v["env.value"] = []string{"info"}
	v["secret.name"] = []string{"db"}
	v["secret.credentialRef"] = []string{"reporting-db"}
	v["secret.key"] = []string{"password"}
	v["secret.target"] = []string{"env"}
	v["secret.destination"] = []string{"DB_PASSWORD"}
	return v
}

// specsEqual compares by spec hash, which is the comparison that matters: two specs
// are the same exactly when they would emit the same manifests.
func specsEqual(t *testing.T, a, b model.DefinitionSpec) bool {
	t.Helper()
	ha, err := model.SpecHash(a)
	if err != nil {
		t.Fatalf("hash a: %v", err)
	}
	hb, err := model.SpecHash(b)
	if err != nil {
		t.Fatalf("hash b: %v", err)
	}
	if ha != hb {
		t.Logf("a = %+v", a)
		t.Logf("b = %+v", b)
	}
	return ha == hb
}

// TestAChoiceKeepsBothItsDescriptionAndItsOptions pins the fix for a data loss that a passing suite
// hid, because it only showed up on the *second* edit.
//
// The form used to carry a choice's options in the description column and split them back out on
// save. Reading a saved definition therefore overwrote the description with the joined options, and
// saving that form wrote the options into the description and re-derived the options from it — so
// the author's text was gone after one open-and-save, and there was no field in which to put it
// back. The two fields are separate now; this asserts they stay that way through a full
// spec -> form -> spec cycle rather than through the decoder alone.
func TestAChoiceKeepsBothItsDescriptionAndItsOptions(t *testing.T) {
	v := baseValues()
	v["param.name"] = []string{"MODE"}
	v["param.type"] = []string{"choice"}
	v["param.default"] = []string{"fast"}
	v["param.required"] = []string{"0"}
	v["param.description"] = []string{"how hard to try"}
	v["param.options"] = []string{"fast, slow"}

	spec, perr := DecodeForm(v, "/d", true, runtimes(), library()).Spec()
	if perr != nil {
		t.Fatalf("unexpected parse errors: %v", perr.Errors)
	}

	// Open it for editing, then save it unchanged. This is the cycle that destroyed the text.
	d := model.Definition{Spec: resolved(t, spec)}
	d.Name, d.Namespace, d.UID = "nightly-report", "krow-jobs", "01ABC"
	f := FormOf(d, runtimes(), library())

	if len(f.Params) == 0 {
		t.Fatal("the form must render the parameter it was given")
	}
	// Checked on the form as well as on the spec: the failure was in the mapping, so a test that
	// only compared specs could pass while the screen showed the options in the question field.
	if f.Params[0].Description != "how hard to try" {
		t.Errorf("form description = %q", f.Params[0].Description)
	}
	if f.Params[0].Options != "fast, slow" {
		t.Errorf("form options = %q", f.Params[0].Options)
	}

	again, perr := f.Spec()
	if perr != nil {
		t.Fatalf("re-encoding produced errors: %v", perr.Errors)
	}
	got := again.Parameters[0]
	if got.Description != "how hard to try" {
		t.Errorf("description after a save = %q, want it intact", got.Description)
	}
	if len(got.Options) != 2 || got.Options[0] != "fast" || got.Options[1] != "slow" {
		t.Errorf("options after a save = %v", got.Options)
	}
}

// TestOptionsAreKeptWhenTheTypeIsNotChoice is the other half of the (i) on that field.
//
// The Choices box says the list is stored and ignored for a non-choice type, so that switching a
// question to "choice" later does not lose it. Only the *spec* drops it — a non-choice parameter
// with options would be a spec whose meaning depends on a field its type does not use — but the
// form must not, or the promise in the hint is false the moment the type picker moves.
func TestOptionsAreKeptWhenTheTypeIsNotChoice(t *testing.T) {
	v := baseValues()
	v["param.name"] = []string{"MODE"}
	v["param.type"] = []string{"string"}
	v["param.default"] = []string{"fast"}
	v["param.required"] = []string{"0"}
	v["param.description"] = []string{"how hard to try"}
	v["param.options"] = []string{"fast, slow"}

	f := DecodeForm(v, "/d", true, runtimes(), library())
	if f.Params[0].Options != "fast, slow" {
		t.Errorf("the form must keep a typed-in list: got %q", f.Params[0].Options)
	}
	spec, perr := f.Spec()
	if perr != nil {
		t.Fatalf("unexpected parse errors: %v", perr.Errors)
	}
	if len(spec.Parameters[0].Options) != 0 {
		t.Errorf("a non-choice parameter must carry no options: %v", spec.Parameters[0].Options)
	}
}
