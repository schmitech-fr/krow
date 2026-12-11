package ui

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// A job's ServiceAccount is the operator's choice and never the author's (audit SEC-56). The form
// carries the account in a hidden input, which a hand-made POST sets to anything, so the rule is
// proved through the mux with exactly that POST: the default always saves, a listed account saves,
// anything else is refused naming the setting, and the repository sync's own account is refused even
// when an operator lists it.
func TestAJobRunsOnlyUnderAnAccountTheOperatorAllowed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listed  []string
		account string // what the hidden input posts; "" posts nothing, as a new job does
		saved   string // the stored account, or "" when the save must be refused
		refusal string // a fragment of the refusal, when refused
	}{
		{name: "nothing posted gets the default", account: "", saved: defaultServiceAccount},
		{name: "the default with no list", account: defaultServiceAccount, saved: defaultServiceAccount},
		{name: "the default is not displaced by a list", listed: []string{"krow-job-reports"},
			account: defaultServiceAccount, saved: defaultServiceAccount},
		{name: "a listed account", listed: []string{"krow-job-reports"},
			account: "krow-job-reports", saved: "krow-job-reports"},
		{name: "an account nobody listed", listed: []string{"krow-job-reports"},
			account: "krow-job-anything", refusal: "--job-service-accounts"},
		{name: "the repository sync's account", account: "krow-repo-sync",
			refusal: "repository sync"},
		{name: "the repository sync's account, listed anyway", listed: []string{"krow-repo-sync"},
			account: "krow-repo-sync", refusal: "repository sync"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, h := templateServer(t)
			s.JobServiceAccounts = tc.listed
			s.RepoSyncServiceAccount = "krow-repo-sync"
			fillLibrary(t, st)
			v := renderedFormValues(t, get(h, "/jobs/new?template=docker-maintenance").Body.String())
			v.Set("serviceAccount", tc.account)

			w := postValues(h, "/jobs", v)
			d, err := st.GetByName(context.Background(), testNamespace, v.Get("name"), model.AllOrganisations())
			if tc.refusal != "" {
				if w.Code == http.StatusSeeOther || err == nil {
					t.Fatalf("saved under %q (status %d), want a refusal", tc.account, w.Code)
				}
				if got := refusalsIn(w.Body.String()); !strings.Contains(got, tc.refusal) {
					t.Errorf("refusal = %q, want it to mention %q", got, tc.refusal)
				}
				return
			}
			if w.Code != http.StatusSeeOther {
				t.Fatalf("save = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
			}
			if err != nil {
				t.Fatal(err)
			}
			if d.Spec.ServiceAccountName != tc.saved {
				t.Errorf("stored account = %q, want %q", d.Spec.ServiceAccountName, tc.saved)
			}
		})
	}
}

// A template stored under an account the list no longer holds keeps it until somebody saves it: the edit
// form posts the stored value back, and that save is refused with the setting named, rather than the
// account being swapped for the default behind the author's back. Nothing outside a save looks at it, so
// what is already scheduled keeps running as it was applied.
func TestATemplateUnderAnAccountNoLongerAllowedIsRefusedOnlyWhenSaved(t *testing.T) {
	s, st, h := templateServer(t)
	s.JobServiceAccounts = []string{"krow-job-reports"}
	fillLibrary(t, st)
	v := renderedFormValues(t, get(h, "/jobs/new?template=docker-maintenance").Body.String())
	v.Set("serviceAccount", "krow-job-reports")
	if w := postValues(h, "/jobs", v); w.Code != http.StatusSeeOther {
		t.Fatalf("create = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	name := v.Get("name")

	s.JobServiceAccounts = nil // the operator narrows the list
	edit := get(h, "/jobs/"+name+"/edit")
	if edit.Code != http.StatusOK {
		t.Fatalf("the edit form = %d", edit.Code)
	}
	ev := renderedFormValues(t, edit.Body.String())
	if got := ev.Get("serviceAccount"); got != "krow-job-reports" {
		t.Fatalf("the edit form posts %q, want the stored account", got)
	}
	w := postValues(h, "/jobs/"+name, ev)
	if w.Code == http.StatusSeeOther {
		t.Fatal("the save went through under an account no longer allowed")
	}
	if got := refusalsIn(w.Body.String()); !strings.Contains(got, "--job-service-accounts") {
		t.Errorf("refusal = %q, want it to name the setting", got)
	}
	d, err := st.GetByName(context.Background(), testNamespace, name, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if d.Spec.ServiceAccountName != "krow-job-reports" {
		t.Errorf("stored account = %q, want it untouched by the refused save", d.Spec.ServiceAccountName)
	}
}
