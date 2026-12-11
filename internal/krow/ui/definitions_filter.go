package ui

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

	"krow/internal/krow/model"
)

// The Definitions screen's filters: which job, and which runtime runs it.
//
// Deliberately the same two controls as Activity, with the same semantics and the same code behind
// them — see matchesName and matchesRuntime. The two screens are the pair people move between
// ("this job is failing; what is it?"), so a term that narrows one and not the other, or narrows it
// differently, turns a list into something you have to double-check.
//
// There is no outcome filter here and there should not be one: an outcome belongs to a run, and this
// screen lists definitions. A definition that failed yesterday and succeeded today would have to be
// in both sets or neither, and either answer is wrong. That question is Activity's.
//
// Unlike Activity, this filter needs no scope handling of its own. It narrows the slice the handler
// already read through s.Defs.List with the reader's scope, so it can only ever remove rows the
// reader was entitled to see. The ordering — scoped read first, filter second — is the same rule,
// and it is the handler's to keep.
type DefinitionFilter struct {
	// Name is a case-insensitive substring, matched against both the DNS name and the display name.
	Name string
	// Runtime is a runtime *family* — a technology, not one version of it — or customImageRuntime
	// for a job that pins its own image. See runtime_family.go for why the unit is the technology.
	Runtime string
	// Label is one label, matched exactly: it comes from a select of the labels in use.
	Label string
}

// Active reports whether anything is filtered, so an empty list can say which kind of empty it is.
func (f DefinitionFilter) Active() bool {
	return f.Name != "" || f.Runtime != "" || f.Label != ""
}

// Query is the filter as an escaped query string with no leading "?".
func (f DefinitionFilter) Query() string {
	v := url.Values{}
	if f.Name != "" {
		v.Set("name", f.Name)
	}
	if f.Runtime != "" {
		v.Set("runtime", f.Runtime)
	}
	if f.Label != "" {
		v.Set("label", f.Label)
	}
	return v.Encode()
}

// Matches reports whether a definition survives the filter.
//
// family is the runtime-to-technology mapping the Runtime control offers; it is a parameter for the
// same reason matchesRuntime takes one — this stays a pure function of its inputs, so the pair of
// screens can be tested against each other without a catalog.
func (f DefinitionFilter) Matches(d model.Definition, family map[string]string) bool {
	return matchesName(d, f.Name) && matchesRuntime(d.Spec.Runtime, f.Runtime, family) &&
		(f.Label == "" || slices.Contains(d.Tags, f.Label))
}

// parseDefinitionFilter reads the filter from a query string. Pure, so it can be tested without a
// catalog; the part that needs one is definitionFilter below.
func parseDefinitionFilter(q url.Values) DefinitionFilter {
	return DefinitionFilter{
		Name:    strings.TrimSpace(q.Get("name")),
		Runtime: strings.TrimSpace(q.Get("runtime")),
		Label:   strings.TrimSpace(q.Get("label")),
	}
}

// definitionFilter reads the filter from the request and drops a runtime the controls cannot show.
//
// The same rule as activityFilter, and the same resolution — see displayableRuntime: **the screen
// must not filter by something the screen does not display.** A technology retired since a bookmark
// was made would empty the list while the select, having no option with that value, sat on "Any
// runtime" — a page stating the opposite of what it did, which reads as "my jobs are gone".
func (s *Server) definitionFilter(r *http.Request) DefinitionFilter {
	f := parseDefinitionFilter(r.URL.Query())
	f.Runtime = s.displayableRuntime(f.Runtime)
	return f
}
