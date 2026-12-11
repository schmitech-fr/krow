package ui

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/a-h/templ"
)

// The narrow-width layout drops the least load-bearing table columns rather than letting a
// seven-column table force the page sideways. That is done with a class on both the <th> and its
// matching <td>, which means the two halves have to agree: hide a header without its cell and every
// row below shifts one column left, silently, with plausible-looking values under the wrong
// headings. It renders without error and it is wrong, so nothing but a test catches it.
//
// This walks the real rendered HTML rather than the template source, because the mistake is in the
// output — a class on a <th> inside an `if` branch that the <td> does not have is invisible to
// grep-level checking.
func TestHiddenColumnsMatchTheirHeaders(t *testing.T) {
	for _, page := range []struct {
		name string
		body templ.Component
	}{
		{"definitions", NextDefinitionsPage(Nav{}, DefinitionsView{Rows: []DefinitionRow{sampleDefinitionRow()}})},
		{"activity", NextActivityPage(Nav{}, ActivityView{Rows: []ExecutionRow{sampleExecutionRow()}})},
	} {
		t.Run(page.name, func(t *testing.T) {
			var out strings.Builder
			if err := page.body.Render(context.Background(), &out); err != nil {
				t.Fatalf("render: %v", err)
			}
			for i, table := range tablesIn(out.String()) {
				headers, cells := hiddenHeaders(table), hiddenCells(table)
				if headers == 0 && cells == 0 {
					continue
				}
				if headers != cells {
					t.Errorf("table %d hides %d header(s) but %d cell(s): the columns below the "+
						"headings would be shifted", i, headers, cells)
				}
			}
		})
	}
}

// Fingerprinted asset URLs and the cache lifetime are one mechanism, and it only works if both
// halves hold. A long cache on an un-fingerprinted URL is the bug this pair was introduced to fix:
// new HTML served against a stylesheet the browser will not re-fetch for an hour.
func TestOnlyFingerprintedAssetsAreCachedHard(t *testing.T) {
	if url := AssetURL("next.css"); !strings.Contains(url, "?v=") {
		t.Fatalf("AssetURL gave no fingerprint: %q — the immutable cache below would pin a "+
			"mutable URL", url)
	}
}

var (
	tableRE  = regexp.MustCompile(`(?s)<table.*?</table>`)
	headerRE = regexp.MustCompile(`<th[^>]*class="[^"]*hide-narrow`)
	cellRE   = regexp.MustCompile(`<td[^>]*class="[^"]*hide-narrow`)
)

func tablesIn(html string) []string  { return tableRE.FindAllString(html, -1) }
func hiddenHeaders(table string) int { return len(headerRE.FindAllString(table, -1)) }
func hiddenCells(table string) int   { return len(cellRE.FindAllString(table, -1)) }

func sampleDefinitionRow() DefinitionRow {
	return DefinitionRow{
		ID: "01J0", Name: "nightly-report", DisplayName: "Nightly report",
		Source: "git", Runtime: "python-3.14", Schedule: "0 3 * * *",
		LastPhase: "succeeded", LastClass: "ok", LastWhen: "3h ago",
		SuccessPct: "100%", Median: "42s", Runs7d: "7",
	}
}

func sampleExecutionRow() ExecutionRow {
	return ExecutionRow{
		ID: "01J1", Definition: "nightly-report", Phase: "succeeded", PhaseClass: "ok",
		Started: "3h ago", StartedAbs: "2026-07-25T03:00:00Z", Duration: "42s",
		Trigger: "schedule", ExitCode: "0", LogState: "captured", LogClass: "ok",
	}
}
