package watch

import (
	"reflect"
	"testing"

	"krow/internal/archive"
)

// TestOnlyAnObservedRunFromAConfiguredScaleSetGetsALink.
//
// Three ways to have no link, and all three are ordinary rather than faults: a krow-authored job
// has no run at a forge to point at; a scale set nobody configured a repository for is what an
// install with ARC elsewhere looks like; and a pod with no scale-set label is grouped by its owner,
// which is a name no configuration would match.
//
// The first is the one worth a test of its own. Linking a krow job to a forge would be a claim krow
// cannot support — its pod came from a definition, not from a workflow — and the field would then
// mean two different things depending on the row.
func TestOnlyAnObservedRunFromAConfiguredScaleSetGetsALink(t *testing.T) {
	links := ForgeLinks{"krow-runners": "https://github.com/acme/krow"}

	for _, tc := range []struct {
		name string
		e    archive.Execution
		want ExternalRun
	}{{
		name: "an observed run from a configured scale set",
		e:    archive.Execution{SourceKind: archive.SourceKindObserved, SourceName: "krow-runners"},
		want: ExternalRun{URL: "https://github.com/acme/krow/actions", Name: "acme/krow"},
	}, {
		name: "a krow job, which has no forge run behind it",
		e:    archive.Execution{SourceKind: archive.SourceKindDefinition, SourceName: "krow-runners"},
	}, {
		name: "an observed run from a scale set nobody configured",
		e:    archive.Execution{SourceKind: archive.SourceKindObserved, SourceName: "other-runners"},
	}, {
		name: "an observed pod with no scale set at all",
		e:    archive.Execution{SourceKind: archive.SourceKindObserved},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := links.For(tc.e)
			if ok != (tc.want != ExternalRun{}) {
				t.Fatalf("ok = %v, got %+v, want %+v", ok, got, tc.want)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("\n got: %+v\nwant: %+v", got, tc.want)
			}
		})
	}

	// And nil links answer nothing at all, which is the default and what an install with no ARC
	// namespace runs with.
	if _, ok := ForgeLinks(nil).For(archive.Execution{
		SourceKind: archive.SourceKindObserved, SourceName: "krow-runners",
	}); ok {
		t.Error("nil links produced a link")
	}
}

// TestTheLinkIsBuiltFromTheConfiguredURLAndNothingElse.
//
// The URL comes from the operator's own values, so the only work here is not corrupting it: a
// trailing slash must not produce `//actions`, and a host krow has never heard of must be left
// alone. GitHub Enterprise Server is the reason for the second — a constant github.com would be
// confidently wrong on exactly the installs hardest to debug.
func TestTheLinkIsBuiltFromTheConfiguredURLAndNothingElse(t *testing.T) {
	for _, tc := range []struct{ configured, wantURL, wantName string }{
		{"https://github.com/acme/widgets", "https://github.com/acme/widgets/actions", "acme/widgets"},
		{"https://github.com/acme/widgets/", "https://github.com/acme/widgets/actions", "acme/widgets"},
		{"https://ghe.internal.example.com/platform/tools",
			"https://ghe.internal.example.com/platform/tools/actions", "platform/tools"},
	} {
		t.Run(tc.configured, func(t *testing.T) {
			got, ok := ForgeLinks{"set": tc.configured}.For(archive.Execution{
				SourceKind: archive.SourceKindObserved, SourceName: "set",
			})
			if !ok {
				t.Fatal("no link produced")
			}
			if got.URL != tc.wantURL {
				t.Errorf("url\n got: %s\nwant: %s", got.URL, tc.wantURL)
			}
			if got.Name != tc.wantName {
				t.Errorf("name\n got: %s\nwant: %s", got.Name, tc.wantName)
			}
		})
	}
}

// TestAnOrganisationScopedScaleSetGetsNoLinkAtAll.
//
// `https://github.com/acme` configures runners for every repository in the organisation, and there
// is no organisation-wide Actions page: `github.com/acme/actions` is a 404 rather than a list of
// runs. So there is no honest destination and the row says so, which is the same rule as everywhere
// else on this screen — a link that leads nowhere moves a failure krow could explain into a browser
// tab that cannot.
//
// This is the precision the withdrawn EphemeralRunner read would have bought: the repository a given
// job ran for is on that object and only there, and configuration cannot recover it because the
// scale set genuinely does not know. Worth a test of its own rather than a case in a table, because
// somebody will read the missing link as a bug and this is where the answer is.
func TestAnOrganisationScopedScaleSetGetsNoLinkAtAll(t *testing.T) {
	for _, configured := range []string{
		"https://github.com/acme",
		"https://github.com/acme/",
		// Not a URL at all, which is an operator's typo and must not become a link either.
		"github.com",
		"acme",
	} {
		t.Run(configured, func(t *testing.T) {
			got, ok := ForgeLinks{"set": configured}.For(archive.Execution{
				SourceKind: archive.SourceKindObserved, SourceName: "set",
			})
			if ok {
				t.Errorf("linked to %q, which is not a page of workflow runs", got.URL)
			}
		})
	}
}

// TestParsingTheFlagSkipsWhatItCannotUseRatherThanRefusingToStart.
//
// This is read once, at startup, from a value an operator wrote in a chart. A parser that returned
// an error would put the whole process into a crash loop over a *link* — the feature with the
// smallest consequence in the product — so a pair it cannot use is skipped and that scale set
// simply has no link, which is indistinguishable from not configuring one.
func TestParsingTheFlagSkipsWhatItCannotUseRatherThanRefusingToStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want ForgeLinks
	}{{
		name: "two pairs",
		in:   "a=https://github.com/acme/a,b=https://github.com/acme/b",
		want: ForgeLinks{"a": "https://github.com/acme/a", "b": "https://github.com/acme/b"},
	}, {
		// What a Helm template that joins a list produces when one entry is conditional.
		name: "spaces, an empty element and a trailing comma",
		in:   " a = https://github.com/acme/a , , b=https://github.com/acme/b,",
		want: ForgeLinks{"a": "https://github.com/acme/a", "b": "https://github.com/acme/b"},
	}, {
		name: "a pair with no url",
		in:   "a=,b=https://github.com/acme/b",
		want: ForgeLinks{"b": "https://github.com/acme/b"},
	}, {
		name: "a bare name with no separator",
		in:   "a,b=https://github.com/acme/b",
		want: ForgeLinks{"b": "https://github.com/acme/b"},
	}, {
		// A URL may legitimately contain an `=`; only the first one separates.
		name: "an equals inside the url",
		in:   "a=https://ghe.example.com/x?y=z",
		want: ForgeLinks{"a": "https://ghe.example.com/x?y=z"},
	}, {
		// Audit SEC-33: the Runners screen renders this as a link, so only a web URL is one.
		name: "a non-web scheme is skipped",
		in:   "a=javascript:alert(1)//x/y/z,b=data:text/html,x,c=HTTPS://github.com/acme/c",
		want: ForgeLinks{"c": "HTTPS://github.com/acme/c"},
	}, {
		name: "empty is nil, not an empty map",
		in:   "",
	}, {
		name: "nothing usable is nil too",
		in:   " , = , ",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseForgeLinks(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("\n got: %+v\nwant: %+v", got, tc.want)
			}
			// nil and an empty map behave identically at For, and both must, because the flag
			// being present but empty is a shape the chart can produce.
			if len(tc.want) == 0 && got != nil {
				t.Error("nothing usable produced a non-nil map; the caller's `Links == nil` " +
					"check would then take the wrong branch")
			}
		})
	}
}
