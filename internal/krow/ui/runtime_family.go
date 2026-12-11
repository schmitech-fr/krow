package ui

import (
	"cmp"
	"slices"
	"strings"
)

// The runtime filter's unit is a *technology*, not one version of one.
//
// Both filter bars used to offer one option per catalog entry, so "which of my jobs are Python?"
// had to be asked once per version and answered once per version — and the answer somebody wanted
// was never on the screen. A version is what a definition pins, because reproducibility demands it;
// a technology is what a reader filters by. Those are different questions and the control was
// answering the wrong one.
//
// The family is `metadata.language`, which every descriptor already carries and which is
// deliberately *not* the id prefix: `node-22` is `javascript` and `bash-5.3` is `shell`, so
// deriving a family from the runtime name would have split neither of those and mislabelled both.

// RuntimeFamilyOption is one choice in a Runtime filter: a technology, and the value that travels
// in the URL for it.
//
// Value is the language rather than a synthetic id so that the URL stays readable and stays the
// screen — `?runtime=python` says what it filtered, which `?runtime=fam-3` would not.
type RuntimeFamilyOption struct {
	Value string
	Label string
}

// runtimeFamilyIndex is the catalog seen as families: the options a filter may offer, and the
// mapping from the runtime a definition pins back to the family that covers it.
//
// One structure rather than two lookups because the pair must agree. The screens already enforce
// "do not filter by something the screen does not show", and that guard compares a URL value
// against the option list; a family that could be selected but never matched, or matched but never
// offered, would defeat it from either side.
type runtimeFamilyIndex struct {
	Options []RuntimeFamilyOption
	// Of maps a catalog runtime name (python-3.14) to its family value (python).
	Of map[string]string
}

// runtimeFamilyIndex groups the catalog by language.
//
// A descriptor with no language — possible only from a Runtime CR, since every shipped catalog file
// sets one — becomes its own family under its own name. That keeps it filterable instead of quietly
// dropping it into an "other" bucket nobody would think to look in.
func (s *Server) runtimeFamilyIndex() runtimeFamilyIndex {
	idx := runtimeFamilyIndex{Of: map[string]string{}}
	if s.Catalog == nil {
		// No catalogue attached: no families, so the control offers nothing and the drop-guard blanks
		// any value a URL carried. That is the same answer an empty catalog directory gives, and it is
		// the honest one — a filter cannot narrow by a technology the screen cannot name.
		return idx
	}
	labels := map[string]string{}
	for _, rt := range s.Catalog.List() {
		value := strings.ToLower(strings.TrimSpace(rt.Metadata.Language))
		if value == "" {
			value = rt.Metadata.Name
		}
		idx.Of[rt.Metadata.Name] = value
		if _, seen := labels[value]; !seen {
			labels[value] = familyLabel(value)
		}
	}
	for value, label := range labels {
		idx.Options = append(idx.Options, RuntimeFamilyOption{Value: value, Label: label})
	}
	// Alphabetical by label, because the reader scans the list by the word they are looking for.
	// Catalog order is file order, which is an accident of the mount.
	slices.SortFunc(idx.Options, func(a, b RuntimeFamilyOption) int {
		return cmp.Or(strings.Compare(a.Label, b.Label), strings.Compare(a.Value, b.Value))
	})
	return idx
}

// familyLabel names a language for a reader.
//
// Taken from the logo table, which is already keyed on `metadata.language` and already carries the
// name the technology is known by — "Node.js" for `javascript`, "Bash" for `shell`. Deriving the
// label from a descriptor's displayName instead would mean stripping a version out of free text
// ("Java 21 (LTS)" does not end in its version), and deriving it from the language alone would put
// "Javascript" over the Node tiles. A language with no mark falls back to itself, capitalised,
// which is what an operator-supplied Runtime CR gets and is honest about how little krow knows
// about it.
func familyLabel(language string) string {
	if logo, ok := LogoFor(language); ok && logo.Title != "" {
		return logo.Title
	}
	if language == "" {
		return language
	}
	return strings.ToUpper(language[:1]) + language[1:]
}
