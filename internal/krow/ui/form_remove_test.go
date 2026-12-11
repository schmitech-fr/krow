package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// specApplier renders the definition it is given as JSON, so the manifest tab shows exactly the spec
// the store returned.
type specApplier struct{ recordingApplier }

func (*specApplier) Render(_ context.Context, d model.Definition) ([]byte, error) {
	return json.Marshal(d.Spec)
}

// dropRow removes row i from every column of a repeatable section, as the × does in the browser: the
// row's inputs are gone, so none of its columns is posted.
func dropRow(v url.Values, i int, columns ...string) {
	for _, c := range columns {
		v[c] = slices.Delete(slices.Clone(v[c]), i, i+1)
	}
}

// A saved variable and a saved survey question removed on the edit form are gone after Save: from the
// stored template and from the manifest krow emits. Through the real form, the real store and the
// real routes, because "removed on the screen" is only proved by what comes back after a round trip.
func TestARowRemovedOnTheEditFormIsGoneAfterSave(t *testing.T) {
	s, st, h := templateServer(t)
	s.Arc = oneRunArchive{} // the job page lists its runs
	// The manifest tab renders what the store hands the applier. The emitter itself is proved by its
	// goldens; what is at stake here is which definition reaches it after the save.
	s.Applier = &specApplier{}
	fillLibrary(t, st)
	v := renderedFormValues(t, get(h, "/jobs/new?template=docker-maintenance").Body.String())
	v["env.name"] = []string{"KEEP_ME", "DROP_ME"}
	v["env.value"] = []string{"1", "2"}
	v["param.name"] = []string{"KEEP_Q", "DROP_Q"}
	v["param.type"] = []string{"string", "string"}
	v["param.description"] = []string{"", ""}
	v["param.options"] = []string{"", ""}
	v["param.default"] = []string{"a", "b"}
	v["param.required"] = []string{"0", "0"}
	if w := postValues(h, "/jobs", v); w.Code != http.StatusSeeOther {
		t.Fatalf("create = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	name := v.Get("name")
	job := jobURL(name)
	if m := get(h, job+"?tab=manifest").Body.String(); !strings.Contains(m, "DROP_ME") {
		t.Fatal("the manifest does not carry the variable before it is removed, so its absence would prove nothing")
	}

	edit := renderedFormValues(t, get(h, job+"/edit").Body.String())
	i := slices.Index(edit["env.name"], "DROP_ME")
	j := slices.Index(edit["param.name"], "DROP_Q")
	if i < 0 || j < 0 {
		t.Fatalf("the edit form does not show the saved rows: env %v, params %v", edit["env.name"], edit["param.name"])
	}
	dropRow(edit, i, "env.name", "env.value")
	dropRow(edit, j, "param.name", "param.type", "param.description", "param.options", "param.default", "param.required")
	if w := postValues(h, job, edit); w.Code != http.StatusSeeOther {
		t.Fatalf("save = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}

	d, err := st.GetByName(context.Background(), testNamespace, name, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	var envs, params []string
	for _, e := range d.Spec.Env {
		envs = append(envs, e.Name)
	}
	for _, p := range d.Spec.Parameters {
		params = append(params, p.Name)
	}
	if !slices.Contains(envs, "KEEP_ME") || slices.Contains(envs, "DROP_ME") {
		t.Errorf("stored env = %v, want KEEP_ME without DROP_ME", envs)
	}
	if !slices.Contains(params, "KEEP_Q") || slices.Contains(params, "DROP_Q") {
		t.Errorf("stored questions = %v, want KEEP_Q without DROP_Q", params)
	}
	m := get(h, job+"?tab=manifest").Body.String()
	if !strings.Contains(m, "KEEP_ME") || strings.Contains(m, "DROP_ME") {
		t.Error("the manifest still carries the removed variable, or lost the kept one")
	}
}

// Every saved row carries the ×, not only a row added since the page loaded: removing a saved
// variable must not mean clearing its fields.
func TestEverySavedRowCanBeRemoved(t *testing.T) {
	f := Form{Envs: []EnvRow{{Name: "A", Value: "1"}}, Params: []ParamRow{{Name: "Q"}, {Name: "R"}}}
	env := render(t, NextEnvRowTR(f.Envs[0], false))
	if !strings.Contains(env, "xbtn") {
		t.Error("a saved variable has no remove button")
	}
	q := render(t, NextParamRowTR(f.Params[0], false))
	for _, hook := range []string{"xbtn", `data-dir="up"`, `data-dir="down"`} {
		if !strings.Contains(q, hook) {
			t.Errorf("a saved question lacks %s", hook)
		}
	}
	if strings.Contains(q, "Clear it and save") {
		t.Error("the question still says to clear it to delete it")
	}
}

// A refused Ansible variable is named as one in the summary, not by its index among the parameters.
func TestARefusedAnsibleVariableIsNamedInTheSummary(t *testing.T) {
	f := Form{
		Params:      []ParamRow{{Name: "target_env"}, {Name: ""}},
		AnsibleVars: []EnvRow{{Name: "deploy_env"}, {Name: "target_env"}},
	}
	f.Errors = &model.ValidationError{Errors: []model.FieldError{{Field: "parameters[2].name"}, {Field: "parameters[0].default"}}}
	got := errorSummary(f)
	for _, want := range []string{"Ansible variable target_env", "question target_env"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary %q does not name %q", got, want)
		}
	}
}
