package ui

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The body a browser sends for the placement tables: every column of every row, a filled row and a
// cleared one in each table. The cleared toleration still carries its two selects — they always
// submit — and must still read as deleted.
func placementValues() url.Values {
	v := baseValues()
	v["placement.selector.key"] = []string{"kubernetes.io/os", ""}
	v["placement.selector.value"] = []string{"linux", ""}
	v["placement.toleration.key"] = []string{"node.kubernetes.io/unreachable", ""}
	v["placement.toleration.operator"] = []string{"Exists", "Equal"}
	v["placement.toleration.value"] = []string{"", ""}
	v["placement.toleration.effect"] = []string{"NoExecute", ""}
	v["placement.toleration.seconds"] = []string{"60", ""}
	v["placement.affinity.key"] = []string{"kubernetes.io/hostname", ""}
	v["placement.affinity.operator"] = []string{"NotIn", "NotIn"}
	v["placement.affinity.values"] = []string{"node-1, node-2", ""}
	return v
}

var wantPlacement = model.PlacementSpec{
	NodeSelector: []model.NodeLabel{{Key: "kubernetes.io/os", Value: "linux"}},
	Tolerations: []model.Toleration{{Key: "node.kubernetes.io/unreachable", Operator: "Exists",
		Effect: "NoExecute", TolerationSeconds: new(int64(60))}},
	NodeAffinity: []model.NodeSelectorRequirement{{Key: "kubernetes.io/hostname", Operator: "NotIn",
		Values: []string{"node-1", "node-2"}}},
}

func TestPlacementRowsBecomeThePodPlacement(t *testing.T) {
	spec, verr := DecodeForm(placementValues(), "/jobs", false, runtimes(), library()).Spec()
	if verr != nil {
		t.Fatalf("decode: %v", verr)
	}
	if !reflect.DeepEqual(spec.Placement, wantPlacement) {
		t.Fatalf("placement = %+v\nwant        %+v", spec.Placement, wantPlacement)
	}
	ok := resolved(t, spec)
	if err := ok.Validate(); err != nil {
		t.Fatalf("does not validate: %v", err)
	}
}

// "Tolerate everything" is a row made of selects alone — Exists, any effect, nothing typed. It must
// reach Validate and be refused by name, not be taken for a blank row and vanish: vanishing would
// look like the save accepted it.
func TestToleratingEverythingIsRefusedOnItsRow(t *testing.T) {
	v := baseValues()
	v["placement.toleration.key"] = []string{""}
	v["placement.toleration.operator"] = []string{"Exists"}
	v["placement.toleration.value"] = []string{""}
	v["placement.toleration.effect"] = []string{""}
	v["placement.toleration.seconds"] = []string{""}

	f := DecodeForm(v, "/jobs", false, runtimes(), library())
	spec, verr := f.Spec()
	if verr != nil {
		t.Fatalf("decode: %v", verr)
	}
	if len(spec.Placement.Tolerations) != 1 {
		t.Fatalf("the row was dropped: %+v", spec.Placement.Tolerations)
	}
	checked := resolved(t, spec)
	err := checked.Validate()
	var ve *model.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("tolerate-everything accepted: %v", err)
	}
	f.Errors = ve
	if msg := f.PlacementRowErr("tolerations", 0); !strings.Contains(msg, "every taint") {
		t.Errorf("the row's own message = %q", msg)
	}
	if !f.AdvancedOpen() {
		t.Error("the section holding the refused row stays closed")
	}
}

func TestANonNumericTolerationTimeIsNamed(t *testing.T) {
	v := placementValues()
	v["placement.toleration.seconds"] = []string{"a minute", ""}
	_, verr := DecodeForm(v, "/jobs", false, runtimes(), library()).Spec()
	if verr == nil || verr.For("placement.tolerations[0].tolerationSeconds") == "" {
		t.Fatalf("a non-numeric time was not refused on its field: %v", verr)
	}
}

// Through the real mux and guard: each Add button's row carries every column a decode pairs by
// position, and the edit page of a saved template posts its placement back unchanged. The second is
// the positional property itself — what the screen renders is what the save reads.
func TestThePlacementFormPostsBackWhatItRenders(t *testing.T) {
	s, st, _ := templateServer(t)
	s.Arc = oneRunArchive{} // the detail page reads the run history
	h := s.Guard(s.Routes())
	get := func(path string) string {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, w.Code)
		}
		return w.Body.String()
	}

	for kind, cols := range map[string][]string{
		"selector":   {"key", "value"},
		"toleration": {"key", "operator", "value", "effect", "seconds"},
		"affinity":   {"key", "operator", "values"},
	} {
		body := get("/form/rows/" + kind)
		for _, c := range cols {
			if !strings.Contains(body, `name="placement.`+kind+`.`+c+`"`) {
				t.Errorf("a new %s row does not post %q", kind, c)
			}
		}
		if strings.Contains(body, "disabled") {
			t.Errorf("a new %s row has a disabled control, which a browser does not submit", kind)
		}
	}

	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "placed", testNamespace, "acme"
	d.Spec.Placement = wantPlacement
	if _, err := st.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	page := get("/jobs/placed/edit")

	v := baseValues()
	for _, m := range placementControl.FindAllStringSubmatch(page, -1) {
		name := m[1] + m[2]
		v.Add(name, html.UnescapeString(controlValue(m[0])))
	}
	spec, verr := DecodeForm(v, "/jobs/placed", false, runtimes(), library()).Spec()
	if verr != nil {
		t.Fatalf("decode the posted-back page: %v", verr)
	}
	if !reflect.DeepEqual(spec.Placement, wantPlacement) {
		t.Errorf("the edit page posts back %+v\nsaved            %+v", spec.Placement, wantPlacement)
	}

	if detail := get("/jobs/placed"); !strings.Contains(detail, "kubernetes.io/hostname NotIn node-1, node-2") {
		t.Error("the detail page does not show the node affinity")
	}
}

// placementControl matches one placement input or select, in document order.
var placementControl = regexp.MustCompile(
	`(?s)<select[^>]*name="(placement\.[a-z]+\.[a-z]+)"[^>]*>.*?</select>|<input[^>]*name="(placement\.[a-z]+\.[a-z]+)"[^>]*>`)

// controlValue is what a browser submits for one control: an input's value, or a select's selected
// option (the first one when none is marked).
func controlValue(tag string) string {
	if strings.HasPrefix(tag, "<select") {
		opts := regexp.MustCompile(`<option value="([^"]*)"( selected)?`).FindAllStringSubmatch(tag, -1)
		for _, o := range opts {
			if o[2] != "" {
				return o[1]
			}
		}
		if len(opts) > 0 {
			return opts[0][1]
		}
		return ""
	}
	if m := regexp.MustCompile(`value="([^"]*)"`).FindStringSubmatch(tag); m != nil {
		return m[1]
	}
	return ""
}
