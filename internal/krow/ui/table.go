package ui

import (
	"cmp"
	"net/url"
	"slices"
	"strings"

	"krow/internal/archive"
)

// The list screens' sorting, in the URL: ?sort=<column>&order=asc|desc.
//
// In the URL for the reason every filter is — the address is the screen, so a sorted list can be bookmarked
// and sent — and parsed against a fixed set of columns per screen, so a hand-edited ?sort= cannot reach a
// field the screen does not show. An unknown column falls back to the screen's default rather than
// refusing: the list is still the list, and the arrow then shows which order it is actually in.

// SortState is one list's sort.
type SortState struct {
	Key  string
	Desc bool
}

// sortColumns is a screen's sortable columns, each with the direction a first click asks for. A date or a
// count reads newest-or-largest first; a name reads A to Z.
type sortColumns struct {
	def     string
	columns map[string]bool // column → descending on first click
}

func (c sortColumns) parse(q url.Values) SortState {
	key := q.Get("sort")
	firstDesc, ok := c.columns[key]
	if !ok {
		key, firstDesc = c.def, c.columns[c.def]
	}
	desc := firstDesc
	switch q.Get("order") {
	case "asc":
		desc = false
	case "desc":
		desc = true
	}
	return SortState{Key: key, Desc: desc}
}

// Table is what a header needs to draw its links: where the list lives, what the address already
// carries, and the sort it is in.
type Table struct {
	Path    string
	Query   url.Values
	Sort    SortState
	columns sortColumns
}

func newTable(path string, q url.Values, c sortColumns) Table {
	return Table{Path: path, Query: q, Sort: c.parse(q), columns: c}
}

// Href is the address of this list sorted by key: the other direction when it is already sorted that
// way, the column's own first direction otherwise. Everything else in the address — the filter — is
// kept, and the cursor is dropped, because page 3 of one order is not a page of another.
func (t Table) Href(key string) string {
	v := url.Values{}
	for k, vs := range t.Query {
		if k == "sort" || k == "order" || k == "cursor" {
			continue
		}
		v[k] = vs
	}
	desc := t.columns.columns[key]
	if t.Sort.Key == key {
		desc = !t.Sort.Desc
	}
	v.Set("sort", key)
	v.Set("order", map[bool]string{false: "asc", true: "desc"}[desc])
	return t.Path + "?" + v.Encode()
}

// Aria is the aria-sort value for a column header.
func (t Table) Aria(key string) string {
	switch {
	case t.Sort.Key != key:
		return "none"
	case t.Sort.Desc:
		return "descending"
	default:
		return "ascending"
	}
}

// Arrow is the glyph after a sorted column's label, and nothing after the others.
func (t Table) Arrow(key string) string {
	switch {
	case t.Sort.Key != key:
		return ""
	case t.Sort.Desc:
		return "▼"
	default:
		return "▲"
	}
}

// Order is the sort as the two hidden fields a filter form carries, so changing the filter keeps it.
func (t Table) Order() string {
	if t.Sort.Desc {
		return "desc"
	}
	return "asc"
}

// sortRows orders rows by the key one column reads, the name breaking ties so equal values do not
// reshuffle between two loads of the same list.
func sortRows[T any, K cmp.Ordered](rows []T, desc bool, key func(T) K, name func(T) string) {
	slices.SortStableFunc(rows, func(a, b T) int {
		c := cmp.Compare(key(a), key(b))
		if desc {
			c = -c
		}
		if c == 0 {
			c = strings.Compare(name(a), name(b))
		}
		return c
	})
}

// The columns each list sorts by, and the order each one opens in.
var (
	jobColumns = sortColumns{def: "name", columns: map[string]bool{
		"name": false, "runtime": false, "schedule": false,
		"last": true, "success": true, "median": true, "runs": true,
	}}
	executionColumns  = sortColumns{def: "started", columns: map[string]bool{"started": true, "duration": true}}
	repositoryColumns = sortColumns{def: "name", columns: map[string]bool{"name": false, "url": false, "credential": false}}
	credentialColumns = sortColumns{def: "name", columns: map[string]bool{"name": false, "type": false, "used": true}}
	inventoryColumns  = sortColumns{def: "name", columns: map[string]bool{"name": false, "hosts": true, "used": true}}
	runtimeColumns    = sortColumns{def: "name", columns: map[string]bool{"name": false, "language": false}}
)

// sortJobs orders the Jobs list.
func sortJobs(rows []DefinitionRow, s SortState) {
	name := func(r DefinitionRow) string { return r.Name }
	switch s.Key {
	case "runtime":
		sortRows(rows, s.Desc, func(r DefinitionRow) string { return r.Runtime }, name)
	case "schedule":
		sortRows(rows, s.Desc, func(r DefinitionRow) string { return r.Schedule }, name)
	case "last":
		sortRows(rows, s.Desc, func(r DefinitionRow) int64 { return r.lastAt }, name)
	case "success":
		sortRows(rows, s.Desc, func(r DefinitionRow) float64 { return r.success }, name)
	case "median":
		sortRows(rows, s.Desc, func(r DefinitionRow) int64 { return r.median }, name)
	case "runs":
		sortRows(rows, s.Desc, func(r DefinitionRow) int64 { return r.runs }, name)
	default:
		sortRows(rows, s.Desc, name, name)
	}
}

// executionOrder is the archive's order for an Executions sort.
func executionOrder(s SortState) archive.Order {
	switch {
	case s.Key == "duration" && s.Desc:
		return archive.OrderLongest
	case s.Key == "duration":
		return archive.OrderShortest
	case !s.Desc:
		return archive.OrderOldest
	default:
		return archive.OrderNewest
	}
}

func sortRepositories(rows []ProjectRow, s SortState) {
	name := func(r ProjectRow) string { return r.Name }
	switch s.Key {
	case "url":
		sortRows(rows, s.Desc, func(r ProjectRow) string { return r.URL }, name)
	case "credential":
		sortRows(rows, s.Desc, func(r ProjectRow) string { return r.Credential }, name)
	default:
		sortRows(rows, s.Desc, name, name)
	}
}

func sortCredentials(rows []CredentialRow, s SortState) {
	name := func(r CredentialRow) string { return r.Name }
	switch s.Key {
	case "type":
		sortRows(rows, s.Desc, func(r CredentialRow) string { return r.Type }, name)
	case "used":
		sortRows(rows, s.Desc, func(r CredentialRow) int { return len(r.UsedBy) }, name)
	default:
		sortRows(rows, s.Desc, name, name)
	}
}

func sortInventories(rows []InventoryRow, s SortState) {
	name := func(r InventoryRow) string { return r.Name }
	switch s.Key {
	case "hosts":
		sortRows(rows, s.Desc, func(r InventoryRow) int { return len(r.Hosts) }, name)
	case "used":
		sortRows(rows, s.Desc, func(r InventoryRow) int { return r.usedByTotal() }, name)
	default:
		sortRows(rows, s.Desc, name, name)
	}
}

func sortRuntimes(rows []RuntimeTile, s SortState) {
	name := func(r RuntimeTile) string { return r.Name }
	if s.Key == "language" {
		sortRows(rows, s.Desc, func(r RuntimeTile) string { return r.Language }, name)
		return
	}
	sortRows(rows, s.Desc, name, name)
}
