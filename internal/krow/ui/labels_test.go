package ui

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// Labels are typed on the form, stored normalised on the envelope, shown as links, and filter the list —
// and one that is not a label is refused at the field.
func TestLabelsAreSavedFromTheFormAndFilterTheList(t *testing.T) {
	s, st, h := templateServer(t)
	s.Arc = oneRunArchive{}
	fillLibrary(t, st)
	v := renderedFormValues(t, get(h, "/jobs/new?template=docker-maintenance").Body.String())
	v.Set("labels", "Finance, nightly")
	if w := postValues(h, "/jobs", v); w.Code != http.StatusSeeOther {
		t.Fatalf("create = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	d, err := st.GetByName(context.Background(), testNamespace, v.Get("name"), model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(d.Tags, ",") != "finance,nightly" {
		t.Errorf("stored labels = %v", d.Tags)
	}
	other := model.Definition{Spec: minimalSpec()}
	other.Name, other.Namespace, other.Organisation = "unlabelled", testNamespace, "acme"
	if _, err := st.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}

	list := get(h, "/jobs?label=finance").Body.String()
	if !strings.Contains(list, `href="/jobs/`+d.Name+`"`) || strings.Contains(list, `href="/jobs/unlabelled"`) {
		t.Error("?label=finance does not keep exactly the labelled template")
	}
	if !strings.Contains(get(h, "/jobs").Body.String(), `href="/jobs?label=finance"`) {
		t.Error("the list does not show the label as a link")
	}

	v.Set("name", d.Name+"-2")
	v.Set("labels", "ok, Not_A_Label")
	if w := postValues(h, "/jobs", v); w.Code == http.StatusSeeOther || !strings.Contains(w.Body.String(), "not_a_label") {
		t.Errorf("an invalid label was accepted: %d", w.Code)
	}
}
