package ui

import (
	"errors"
	"testing"

	"krow/internal/krow/model"
)

// Removing something from a job that is already saved, and the three ways it was impossible.
//
// Reported as "I still cannot delete a secret, and I cannot save even with everything filled in",
// after "whether it is a note or a recipient, I cannot leave a field empty — I want to clean a note
// and it is not possible". Three separate defects produced that, and each one on its own was enough
// to make a definition permanently un-editable in one respect.
//
// The × on a repeatable row is deliberately absent from a row loaded from the saved definition: a ×
// there would delete standing configuration with one press and no confirmation. What that leaves is
// the instruction the screen gives — clear the fields and save — and that instruction did not work.

// TestClearingARowRemovesItInsteadOfRefusingTheSave.
//
// Nothing dropped a blank row, so it reached model.Validate and came back as "name is required": the
// refusal landed on the row the author was trying to be rid of, which reads as "I filled everything
// in and it still will not save" when the row they were looking at was a different one.
func TestClearingARowRemovesItInsteadOfRefusingTheSave(t *testing.T) {
	// One kept row and one cleared row for each of the three tables, in the order a browser sends
	// them. The cleared row is second, because dropping a row must not disturb the one before it.
	v := baseValues()
	v["secret.name"] = []string{"db", ""}
	v["secret.credentialRef"] = []string{"reporting-db", ""}
	v["secret.key"] = []string{"password", ""}
	v["secret.target"] = []string{"env", "env"}
	v["secret.destination"] = []string{"DB_PASSWORD", ""}
	v["env.name"] = []string{"LOG_LEVEL", ""}
	v["env.value"] = []string{"info", ""}
	v["param.name"] = []string{"day", ""}
	v["param.type"] = []string{"string", "string"}
	v["param.required"] = []string{"false", "false"}
	v["param.default"] = []string{"", ""}
	v["param.description"] = []string{"", ""}
	v["param.options"] = []string{"", ""}

	f := DecodeForm(v, "/jobs", false, runtimes(), library())
	if len(f.Secrets) != 1 || f.Secrets[0].Name != "db" {
		t.Errorf("secret rows = %+v, want only the one that was filled in", f.Secrets)
	}
	if len(f.Envs) != 1 || f.Envs[0].Name != "LOG_LEVEL" {
		t.Errorf("env rows = %+v, want only the one that was filled in", f.Envs)
	}
	if len(f.Params) != 1 || f.Params[0].Name != "day" {
		t.Errorf("param rows = %+v, want only the one that was filled in", f.Params)
	}

	// And the save goes through. This is what fails before the fix: three blank rows produced
	// "name is required" three times, on rows nobody had asked to keep.
	spec, verr := f.Spec()
	if verr != nil {
		t.Fatalf("a cleared row refused the save: %v", verr)
	}
	ok := resolved(t, spec)
	if err := ok.Validate(); err != nil {
		t.Fatalf("the resulting spec does not validate: %v", err)
	}
	if len(spec.SecretRefs) != 1 || len(spec.Env) != 1 || len(spec.Parameters) != 1 {
		t.Errorf("spec kept a cleared row: %d secretRefs, %d env, %d parameters",
			len(spec.SecretRefs), len(spec.Env), len(spec.Parameters))
	}
}

// TestClearingTheLastRowEmptiesTheList is the case the report was actually about: a job with one
// secret reference and no way to be rid of it.
func TestClearingTheLastRowEmptiesTheList(t *testing.T) {
	v := baseValues()
	v["secret.name"] = []string{""}
	v["secret.credentialRef"] = []string{""}
	v["secret.key"] = []string{""}
	v["secret.target"] = []string{"env"}
	v["secret.destination"] = []string{""}

	spec, verr := DecodeForm(v, "/jobs", false, runtimes(), library()).Spec()
	if verr != nil {
		t.Fatalf("clearing the last row refused the save: %v", verr)
	}
	if len(spec.SecretRefs) != 0 {
		t.Errorf("secretRefs = %+v, want none", spec.SecretRefs)
	}
}

// TestACompletedRowKeepsItsOwnKey.
//
// The key picker used to render `disabled` while no credential was chosen, and a disabled control is
// absent from the submission. Rows are paired positionally — DecodeForm's own comment warns about
// exactly this for checkboxes — so a row with no credential contributed no `secret.key` at all and
// every later row's key shifted up by one: the second row's key landed on the first, and the row the
// author had just completed came back with "key is required".
//
// Both bodies are asserted. The short one is what the old markup sent and it is *wrong* by
// construction — the assertion is that the value does not silently land on another row. The full one
// is what the fixed markup sends, and it has to resolve and validate.
func TestACompletedRowKeepsItsOwnKey(t *testing.T) {
	v := baseValues()
	v["secret.name"] = []string{"", "reports"}
	v["secret.credentialRef"] = []string{"", "reports-api"}
	v["secret.target"] = []string{"env", "env"}
	v["secret.destination"] = []string{"", "API_TOKEN"}

	// The fixed markup: one value per row, including the empty row's empty key.
	v["secret.key"] = []string{"", "token"}
	spec, verr := DecodeForm(v, "/jobs", false, runtimes(), library()).Spec()
	if verr != nil {
		t.Fatalf("the completed row was refused: %v", verr)
	}
	if len(spec.SecretRefs) != 1 {
		t.Fatalf("secretRefs = %+v, want one — the empty row is dropped", spec.SecretRefs)
	}
	if spec.SecretRefs[0].Key != "token" {
		t.Errorf("key = %q, want the one that was chosen", spec.SecretRefs[0].Key)
	}
	ok := resolved(t, spec)
	if err := ok.Validate(); err != nil {
		t.Fatalf("the resulting spec does not validate: %v", err)
	}

	// And the body the old markup sent, kept as the demonstration of why the select must not be
	// disabled: two rows, one key, because only one of the two selects was enabled.
	//
	// The consequence is worse than a missing value. The key shifts onto the row *above* — which is
	// the empty one — so that row is no longer blank and survives the drop, while the row the author
	// completed is left with no key at all. The save is then refused twice over: a row with a key and
	// no credential, and a row with a credential and no key. Neither message is about anything the
	// author did, which is exactly how "I filled everything in and it still will not save" happens.
	v["secret.key"] = []string{"token"}
	f := DecodeForm(v, "/jobs", false, runtimes(), library())
	if len(f.Secrets) != 2 {
		t.Fatalf("secret rows = %+v, want both — the offset leaves neither row blank", f.Secrets)
	}
	if f.Secrets[0].Key != "token" || f.Secrets[0].CredentialRef != "" {
		t.Errorf("row 0 = %+v, want the key that belonged to row 1", f.Secrets[0])
	}
	if f.Secrets[1].Key != "" {
		t.Errorf("row 1 = %+v, want it stripped of the key it chose", f.Secrets[1])
	}
	// The spec built from that is worse still, and it is why the refusal reads as arbitrary: row 0 has
	// no credential and no label, so Spec drops it silently and the key goes with it — while row 1
	// reaches validation without the key it chose. One row disappears, the other is refused, and
	// neither outcome corresponds to anything the author typed.
	offset, _ := f.Spec()
	if len(offset.SecretRefs) != 1 {
		t.Fatalf("secretRefs = %+v, want one: the row carrying only a stolen key is dropped by Spec",
			offset.SecretRefs)
	}
	if offset.SecretRefs[0].Key != "" {
		t.Errorf("secretRefs[0] = %+v, want the key lost — that loss is the reported refusal",
			offset.SecretRefs[0])
	}
}

// TestTurningNotificationsOffClearsTheTarget, which is the way out of a dead end.
//
// Reported as "I still cannot set the recipient to none". Every piece was individually reasonable:
// model.NotifySpec.Validate refuses a target with the condition `never`, because a target that
// notifies nothing means somebody believes they configured alerting; and the picker offers only the
// configured names, with no empty entry, because a name typed by hand is a dangling reference.
// Together they lock the job — choose a target once and turning notifications *off* is refused, with
// an error naming the condition, while the field to clear to satisfy it has no empty option in it.
func TestTurningNotificationsOffClearsTheTarget(t *testing.T) {
	v := baseValues()
	v["notifyWhen"] = []string{"always"}
	v["notifyTarget"] = []string{"platform-alerts"}
	spec, verr := DecodeForm(v, "/jobs", false, runtimes(), library()).Spec()
	if verr != nil {
		t.Fatalf("setting a target was refused: %v", verr)
	}
	if spec.Notify.Target != "platform-alerts" || spec.Notify.When != model.NotifyAlways {
		t.Fatalf("notify = %+v, want the target and condition as chosen", spec.Notify)
	}

	// Now the condition goes to "never" with the target still selected, which is all the form can
	// express: there is no empty option in the picker.
	v["notifyWhen"] = []string{""}
	spec, verr = DecodeForm(v, "/jobs", false, runtimes(), library()).Spec()
	if verr != nil {
		t.Fatalf("turning notifications off was refused: %v", verr)
	}
	if spec.Notify.Target != "" {
		t.Errorf("notify.target = %q, want it cleared: a job that says nothing has no recipient",
			spec.Notify.Target)
	}
	if spec.Notify.Enabled() {
		t.Errorf("notify = %+v, want notifications off", spec.Notify)
	}

	// And the rule that produced the dead end still holds where a CR or a crafted POST can reach it.
	// The fix removes the way to get stuck behind the guard, not the guard.
	verrs := &model.ValidationError{}
	model.NotifySpec{When: model.NotifyNever, Target: "platform-alerts"}.Validate(verrs)
	if len(verrs.Errors) == 0 {
		t.Error("a target with the condition 'never' is no longer refused anywhere")
	}
}

// TestTheInventoryIsAReferenceAndCarriesNoFile.
//
// This used to assert that a pasted inventory reached the cluster without carriage returns — the
// third textarea to need it, after the private key and the known_hosts. There is no textarea here
// any more: the host list moved to an object with its own form, and ui.normaliseLines does the
// same job at that boundary (TestABrowsersLineEndingsDoNotReachTheInventory). What is left to pin
// is that the definition carries a *name* and nothing else, because a copy would put a fleet list
// in the spec hash and make adding one host re-stamp every job that runs against it.
func TestTheInventoryIsAReferenceAndCarriesNoFile(t *testing.T) {
	v := baseValues()
	v["runtimeRef"] = []string{"ansible-2.21"}
	v["inventoryRef"] = []string{"edge-fleet"}

	spec, verr := DecodeForm(v, "/jobs", false, runtimes(), library()).Spec()
	if verr != nil {
		t.Fatalf("the form was refused: %v", verr)
	}
	if spec.InventoryRef != "edge-fleet" {
		t.Errorf("inventoryRef = %q, want edge-fleet", spec.InventoryRef)
	}
}

// Audit BUG-12: a value typed without a name is refused with the field named, not dropped at save — the
// same rule the secret rows follow. A row with neither half is still a delete.
func TestAnEnvValueWithoutANameIsRefusedNotDropped(t *testing.T) {
	v := baseValues()
	v["env.name"] = []string{"", ""}
	v["env.value"] = []string{"info", ""}

	spec, verr := DecodeForm(v, "/jobs", false, runtimes(), library()).Spec()
	if verr != nil {
		t.Fatalf("decode: %v", verr)
	}
	if len(spec.Env) != 1 {
		t.Fatalf("env = %+v; the half-filled row must reach validation and the blank one must not", spec.Env)
	}
	var ve *model.ValidationError
	if err := spec.Validate(); !errors.As(err, &ve) || ve.For("env[0].name") == "" {
		t.Errorf("validation does not name env[0].name: %v", err)
	}
}
