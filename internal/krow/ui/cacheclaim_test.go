package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	metadatafake "k8s.io/client-go/metadata/fake"

	"krow/internal/krow/apply"
	"krow/internal/krow/model"
)

// claimCheckingApplier is the recording applier with the real cache-claim check (SEC-43) behind it.
//
// The check is apply.Cluster's own, against a fake metadata client: a stub answering "refused" would prove
// the form renders an error, not that the save asks the question the applier answers.
type claimCheckingApplier struct {
	recordingApplier
	claims *apply.Cluster
}

func (a *claimCheckingApplier) CheckCacheClaim(ctx context.Context, d model.Definition) error {
	return a.claims.CheckCacheClaim(ctx, d)
}

// TestASaveWithAnotherOrganisationsCacheClaimIsRefusedOnTheField goes through the mux, so the middleware a
// real save crosses is crossed here. The refusal must be on the field, before anything is stored: a
// template saved over a claim it can never mount would read "saved" and fail at every apply in a log.
func TestASaveWithAnotherOrganisationsCacheClaimIsRefusedOnTheField(t *testing.T) {
	s, st, h := templateServer(t)

	scheme := metadatafake.NewTestScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"},
		&metav1.PartialObjectMetadata{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaimList"},
		&metav1.PartialObjectMetadataList{})
	claim := &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{Name: "pip-cache", Namespace: testNamespace,
			Labels: map[string]string{model.LabelOrganisation: "someone-else"}},
	}
	meta := metadatafake.NewSimpleMetadataClient(scheme, claim)
	s.Applier = &claimCheckingApplier{claims: &apply.Cluster{Metadata: meta}}

	post := func() *httptest.ResponseRecorder {
		v := baseValues()
		v.Set("requirements", "requests==2.32.3")
		v.Set("cacheClaim", "pip-cache")
		r := httptest.NewRequest(http.MethodPost, "/jobs", strings.NewReader(v.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	w := post()
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST with another organisation's claim = %d, want 422:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	// On the field: the input carries the failure class and the message sits under it.
	page := w.Body.String()
	_, field, _ := strings.Cut(page, `name="cacheClaim"`)
	field, _, _ = strings.Cut(field, "</label>")
	if !strings.Contains(field, "for another organisation") || !strings.Contains(field, model.LabelOrganisation+"=acme") {
		t.Errorf("the cache claim field does not carry the refusal and the label to set:\n%s", field)
	}
	if strings.Contains(w.Body.String(), "someone-else") {
		t.Error("the refusal shows the other organisation's id")
	}
	if rows, err := st.List(context.Background(), "", model.AllOrganisations()); err != nil || len(rows) != 0 {
		t.Fatalf("a refused save stored %d rows (%v)", len(rows), err)
	}

	// Labelled for the template's organisation — the default one, with authentication off — it saves.
	claim.Labels[model.LabelOrganisation] = "acme"
	if err := meta.Tracker().Update(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"},
		claim, testNamespace); err != nil {
		t.Fatal(err)
	}
	if w := post(); w.Code != http.StatusSeeOther {
		t.Fatalf("POST with the organisation's own claim = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
}
