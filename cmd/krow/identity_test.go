package main

import (
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/ui"
)

// The organisation map is configuration, so every mistake in it is a mistake made by an operator
// editing a values file — and the whole point of parsing it at startup is that they find out then
// rather than at somebody's first sign-in. These assert the *message*, not merely that an error came
// back: a refusal that does not name the offending entry sends the reader to grep their own YAML.

// TestAWellFormedOrganisationMapParses.
//
// Keyed by the lowercased group, holding a slice, because a group may grant into two organisations —
// and matching is case-insensitive because directory group names are not consistently cased across
// providers.
func TestAWellFormedOrganisationMapParses(t *testing.T) {
	got, err := parseOrganisationMap(
		" Platform-SRE=infra:admin , developers=apps:author,developers=infra:viewer ")
	if err != nil {
		t.Fatalf("a well-formed map was refused: %v", err)
	}
	want := map[string][]ui.OrgGrant{
		"platform-sre": {{Organisation: "infra", Role: model.RoleAdmin, Group: "Platform-SRE"}},
		"developers": {
			{Organisation: "apps", Role: model.RoleAuthor, Group: "developers"},
			{Organisation: "infra", Role: model.RoleViewer, Group: "developers"},
		},
	}
	if len(got) != len(want) {
		t.Fatalf("parsed %d groups, want %d: %+v", len(got), len(want), got)
	}
	for group, grants := range want {
		if len(got[group]) != len(grants) {
			t.Fatalf("group %q parsed to %+v, want %+v", group, got[group], grants)
		}
		for i, g := range grants {
			if got[group][i] != g {
				t.Errorf("group %q grant %d = %+v, want %+v", group, i, got[group][i], g)
			}
		}
	}
}

// TestAnEmptyOrganisationMapIsNotAnError: no mapping is a legitimate install — memberships assigned by
// hand on the organisations screen — and it is the default. An empty string must therefore parse to an
// empty map rather than to a refusal or to a nil the caller has to special-case.
func TestAnEmptyOrganisationMapIsNotAnError(t *testing.T) {
	for _, raw := range []string{"", "   ", ",,"} {
		got, err := parseOrganisationMap(raw)
		if err != nil {
			t.Fatalf("parseOrganisationMap(%q) errored: %v", raw, err)
		}
		if len(got) != 0 {
			t.Errorf("parseOrganisationMap(%q) = %+v, want an empty map", raw, got)
		}
	}
}

// TestABadOrganisationMapEntryIsRefusedByName.
//
// Refused and never skipped, for parseRoleMap's reason: a typo that silently dropped the admin
// mapping is an install where nobody can administer anything and nothing says why. Each case asserts
// the entry is quoted back and that the message says what to write instead.
func TestABadOrganisationMapEntryIsRefusedByName(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		// want are fragments that must all appear. The entry itself is always one of them.
		want []string
	}{
		{
			name: "no role at all",
			raw:  "developers=apps",
			want: []string{`"developers=apps"`, "names no role", "group=organisation:role"},
		},
		{
			name: "an empty role after the colon",
			raw:  "developers=apps:",
			want: []string{`"developers=apps:"`, "names no role"},
		},
		{
			name: "no organisation before the colon",
			raw:  "developers=:author",
			want: []string{`"developers=:author"`, "names no role"},
		},
		{
			name: "not a mapping at all",
			raw:  "developers",
			want: []string{`"developers"`, "is not group=organisation:role"},
		},
		{
			name: "no group",
			raw:  "=apps:author",
			want: []string{`"=apps:author"`, "is not group=organisation:role"},
		},
		{
			name: "a role that is not a role",
			raw:  "developers=apps:superuser",
			want: []string{`"developers=apps:superuser"`, `"superuser"`, "which is not a role",
				"viewer, operator, author, admin"},
		},
		{
			// The one an IdP makes easy to get wrong: a directory group is "Platform SRE" and an
			// organisation name is a DNS label. Refused rather than slugified, so the values and the
			// screens cannot disagree.
			name: "an organisation name that is not a DNS label",
			raw:  "platform-sre=Platform SRE:admin",
			want: []string{`"Platform SRE"`, "not a valid organisation name", "lowercase DNS label",
				"not slugified"},
		},
		{
			name: "an organisation name over the length budget",
			raw:  "g=" + strings.Repeat("a", 41) + ":admin",
			want: []string{"not a valid organisation name", "40 characters"},
		},
		{
			// A group granting two roles in one organisation is a typo. Two *groups* granting into one
			// organisation is a real configuration and the stronger wins at sign-in, so only this shape
			// is refused.
			name: "one group into one organisation twice",
			raw:  "developers=apps:author,developers=apps:viewer",
			want: []string{`"developers"`, `"apps"`, "twice", "author", "viewer", "remove one entry"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOrganisationMap(tc.raw)
			if err == nil {
				t.Fatalf("parseOrganisationMap(%q) was accepted as %+v", tc.raw, got)
			}
			for _, fragment := range tc.want {
				if !strings.Contains(err.Error(), fragment) {
					t.Errorf("the refusal does not mention %q.\ngot: %s", fragment, err)
				}
			}
			if !strings.Contains(err.Error(), "--oidc-organisation-map") {
				t.Errorf("the refusal does not name the flag to fix.\ngot: %s", err)
			}
		})
	}
}

// TestTheParserAcceptsExactlyWhatTheModelWillAccept.
//
// The startup check exists so a name krow would refuse never reaches CreateOrganisation at somebody's
// first sign-in. That guarantee is only real if the two rules are the same rule, which is why the
// parser probes model.Organisation.Validate rather than carrying its own regexp — this pins that a
// second copy has not appeared.
func TestTheParserAcceptsExactlyWhatTheModelWillAccept(t *testing.T) {
	for _, name := range []string{"infra", "a", "platform-sre", strings.Repeat("a", 40),
		"Infra", "platform sre", "platform_sre", strings.Repeat("a", 41), "-infra"} {
		probe := model.Organisation{}
		probe.Name = name
		modelOK := probe.Validate() == nil
		_, err := parseOrganisationMap("g=" + name + ":admin")
		if parserOK := err == nil; parserOK != modelOK {
			t.Errorf("organisation name %q: parser accepts %v, model accepts %v", name, parserOK, modelOK)
		}
	}
}
