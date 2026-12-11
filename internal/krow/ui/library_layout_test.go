package ui

import (
	"regexp"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The library screens' layout, asserted on the markup rather than looked at.
//
// A rendering test cannot see pixels, and most of what makes a table look wrong is CSS. What it *can*
// pin is the structural half — and that half is where real misalignment comes from: a header with five
// columns over rows with four shifts every cell after the gap, and no amount of CSS repairs it. Both
// credentials tables here were edited by hand across several commits, which is exactly the way column
// counts drift apart.

var (
	reTable = regexp.MustCompile(`(?s)<table[^>]*>.*?</table>`)
	reHead  = regexp.MustCompile(`(?s)<thead>.*?</thead>`)
	reBody  = regexp.MustCompile(`(?s)<tbody>.*?</tbody>`)
	reRow   = regexp.MustCompile(`(?s)<tr[^>]*>.*?</tr>`)
	// `<th(\s…)?>` and not `<th[^>]*>`, which also matches `<thead>` — `th` followed by `ead` then
	// `>`. That counted one extra column in every table and reported a systematic off-by-one as
	// misalignment. Requiring whitespace or the closing bracket immediately after the tag name is
	// what distinguishes an element from one whose name merely starts the same way.
	reTH = regexp.MustCompile(`<th(\s[^>]*)?>`)
	reTD = regexp.MustCompile(`<td(\s[^>]*)?>`)
)

// TestEveryLibraryTableRowHasAsManyCellsAsItsHeader is the alignment invariant.
//
// It is the one thing that cannot be fixed downstream: a row with fewer cells than its header does not
// render narrow, it renders *shifted* — every value after the missing cell sits under the wrong
// column heading, and the page looks plausible while saying something false about each row.
func TestEveryLibraryTableRowHasAsManyCellsAsItsHeader(t *testing.T) {
	html := render(t, NextRepositoriesPage(Nav{}, libraryViewForLayout()))
	html += render(t, NextCredentialsPage(Nav{}, libraryViewForLayout()))

	tables := reTable.FindAllString(html, -1)
	if len(tables) == 0 {
		t.Fatal("no table rendered; this test is looking at the wrong markup")
	}
	for i, table := range tables {
		head := reHead.FindString(table)
		if head == "" {
			continue // a table with no header has no columns to disagree with
		}
		want := len(reTH.FindAllString(head, -1))
		body := reBody.FindString(table)
		for j, row := range reRow.FindAllString(body, -1) {
			if got := len(reTD.FindAllString(row, -1)); got != want {
				t.Errorf("table %d row %d has %d cells and its header has %d columns — every value "+
					"after the missing one sits under the wrong heading", i, j, got, want)
			}
		}
	}
}

// TestTheEditFormDoesNotRepeatItselfUnderEveryField.
//
// Reported as "when I edit I see nothing". The page was right and unreadable: the same twenty-word
// sentence sat under every value field, four or five times down one form, so the two things that
// actually differ per credential — which keys hold material, and what the stored known_hosts covers —
// were buried in identical boilerplate. The explanation belongs once, above the fields, where it
// already was.
func TestTheEditFormDoesNotRepeatItselfUnderEveryField(t *testing.T) {
	v := (&Server{}).fieldsForRotation(rotating("username", "ssh-privatekey", model.KnownHostsKey))
	html := render(t, NextCredentialFields(v))

	// The per-field marker is short, and both states still say themselves: the negative is how
	// somebody learns that an optional key they believed they filled in was never written.
	if !strings.Contains(html, "On record") || !strings.Contains(html, "Not set") {
		t.Fatalf("the form no longer distinguishes a key with material from one without:\n%s", html)
	}
	if n := strings.Count(html, "krow never reads back what it wrote"); n > 1 {
		t.Errorf("the full explanation appears %d times; it belongs once, above the fields", n)
	}
}

// TestTheCredentialFormNamesNoScanControl.
//
// The known_hosts hint used to read "or use Scan hosts above" while the scanner was nil on any
// instance that cannot write Secrets and in demo mode — a hint naming a missing button, which reads
// as a broken page rather than an absent feature. The lesson outlived the field: since 2026-08-10
// there is no known_hosts on a credential at all, and nothing on this form scans anything. The
// equivalent check for the control that *does* exist is in inventory_scan_test.go.
func TestTheCredentialFormNamesNoScanControl(t *testing.T) {
	for _, ct := range model.CredentialTypes() {
		html := render(t, NextCredentialFields((&Server{HostKeys: &stubScanner{}}).fieldsFor(ct)))
		for _, absent := range []string{"keyscan", "Scan hosts", "known_hosts"} {
			if strings.Contains(html, absent) {
				t.Errorf("the %s form mentions %q. Host keys belong to the inventory — a "+
					"credential's value cannot be read back, which is what made a wrongly keyed "+
					"file invisible twice.", ct, absent)
			}
		}
	}
}

// libraryViewForLayout is a library with one row in each table, which is all a structural check needs.
func libraryViewForLayout() LibraryView {
	return LibraryView{
		Namespace: testNamespace,
		Credentials: []CredentialRow{
			{
				ID: "01A", Name: "fleet-ssh", DisplayName: "Fleet machine login",
				Description: "The SSH identity the fleet playbooks log in with.",
				Type:        string(model.CredentialSSH), SecretName: "krow-cred-fleet-ssh",
				Keys: "username, ssh-privatekey", Managed: true, UsedBy: []string{"configure-fleet"},
			},
			// A second row in the other states, so a branch that renders a different number of cells
			// is caught rather than hidden by the happy path.
			{
				ID: "01B", Name: "unused", DisplayName: "Unused", Type: string(model.CredentialGeneric),
				SecretName: "krow-cred-unused", Keys: "password", Managed: false, SecretMissing: true,
			},
		},
		Projects: []ProjectRow{
			{ID: "01C", Name: "pipelines", DisplayName: "Pipelines",
				URL: "https://github.com/acme/pipelines.git", Credential: "fleet-ssh"},
		},
	}
}
