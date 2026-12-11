package ui

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Scanning host keys from the inventory form, and the boundary checks around what it produces.
//
// This file replaced keyscan_form_test.go on 2026-08-10, when the control moved off the credential
// form. Most of it carried over unchanged, because most of it was never about credentials: the
// keyscan package proves the handshake (keyed on the host asked for, no authentication), and these
// are about the screen. Three of them are regression tests for bugs that shipped, and they are the
// reason this file is worth reading before touching the form:
//
//   - a scan control inside a form posts the whole form unless an allowlist stops it;
//   - an allowlist that stops too much strips the CSRF token, and the button then does nothing at
//     all — on exactly the installs that authenticate, and nowhere it was tried;
//   - a bare <button> inside a form submits it.
//
// What is new is the fourth, and it is the point of the move: **the scan takes no host list**. It
// reads the inventory in the form, through the same parser that decides what ansible connects to,
// so an entry cannot be keyed on a name nothing looks up.

// stubScanner answers with whatever the test set up, so a form test needs no sshd.
type stubScanner struct {
	results []port.HostKeys
	err     error
	asked   [][]string
}

func (s *stubScanner) Scan(_ context.Context, hosts []string) ([]port.HostKeys, error) {
	s.asked = append(s.asked, hosts)
	return s.results, s.err
}

func scanServer(t *testing.T, sc port.HostKeyScanner) *Server {
	t.Helper()
	return &Server{
		Logger:           slog.New(slog.DiscardHandler),
		HostKeys:         sc,
		DefaultNamespace: "krow-jobs",
	}
}

func postScan(t *testing.T, s *Server, form url.Values) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/inventories/keyscan", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.inventoryKeyscan(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

// TestTheScanReadsTheInventoryRatherThanAskingForHosts is the whole reason the control moved.
//
// On the credential form the scan had a host list of its own, which meant typing the addresses a
// second time — and typing them a second time is exactly how a file ends up keyed on `edge-01` when
// the play connects to `10.42.7.11`. Reported twice from a real cluster, with the documentation
// followed exactly, and unfixable from inside the product because the file was in a Secret.
//
// Here the targets come from model.InventorySpec.ScanTargets, which is the parser the NetworkPolicy
// and ansible both stand on. The alias is not what is scanned; the address is.
func TestTheScanReadsTheInventoryRatherThanAskingForHosts(t *testing.T) {
	sc := &stubScanner{results: []port.HostKeys{{
		Host: "10.42.7.11",
		Keys: []port.HostKey{{
			Algorithm:   "ssh-ed25519",
			Line:        "10.42.7.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample01",
			Fingerprint: "SHA256:abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG",
		}},
	}}}
	body := postScan(t, scanServer(t, sc), url.Values{
		"content": {"[edge]\nedge-01 ansible_host=10.42.7.11\n"},
	})

	if len(sc.asked) != 1 {
		t.Fatalf("the scanner was called %d times, want once", len(sc.asked))
	}
	if got := strings.Join(sc.asked[0], ","); got != "10.42.7.11" {
		t.Errorf("scanned %q, want 10.42.7.11 — ssh looks up ansible_host, not the alias in front "+
			"of it, so an entry keyed on the alias is read by nobody", got)
	}
	// The line lands in the box, and the fingerprint is shown so it can be checked before saving.
	if !strings.Contains(body, "10.42.7.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample01") {
		t.Error("the scanned line is not in the textarea")
	}
	if !strings.Contains(body, "SHA256:abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG") {
		t.Error("the fingerprint is not shown; confirming it is the step that makes this a decision")
	}
}

// TestAScanWithNothingToScanSaysSoRatherThanDialingNothing.
func TestAScanWithNothingToScanSaysSoRatherThanDialingNothing(t *testing.T) {
	sc := &stubScanner{}
	body := postScan(t, scanServer(t, sc), url.Values{"content": {"  \n# only a comment\n"}})
	if len(sc.asked) != 0 {
		t.Errorf("the scanner was called for an inventory naming no host: %v", sc.asked)
	}
	if !strings.Contains(body, "names no host to scan") {
		t.Errorf("the refusal does not explain itself:\n%s", body)
	}
}

// TestAnUnreadableInventoryIsNotScanned: the parser refuses numeric patterns, and a scan of a file
// it cannot read would dial whatever the naive split produced.
func TestAnUnreadableInventoryIsNotScanned(t *testing.T) {
	sc := &stubScanner{}
	body := postScan(t, scanServer(t, sc), url.Values{"content": {"web[01:50].example.com\n"}})
	if len(sc.asked) != 0 {
		t.Errorf("the scanner was called for an inventory that does not parse: %v", sc.asked)
	}
	if !strings.Contains(body, "cannot be read") {
		t.Errorf("the refusal does not say the inventory could not be read:\n%s", body)
	}
}

// TestASecondScanKeepsWhatTheFirstOneFound.
//
// A scan replaces the whole block, so without sending the current contents back the second of two
// scans would discard the first — and an operator adding one host to a fleet of forty would lose
// the other thirty-nine. It also preserves a line pasted by hand for a host krow cannot reach.
func TestASecondScanKeepsWhatTheFirstOneFound(t *testing.T) {
	sc := &stubScanner{results: []port.HostKeys{{
		Host: "10.42.7.12",
		Keys: []port.HostKey{{
			Algorithm: "ssh-ed25519",
			Line:      "10.42.7.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample02",
		}},
	}}}
	body := postScan(t, scanServer(t, sc), url.Values{
		"content":    {"10.42.7.12\n"},
		"knownHosts": {"10.42.7.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample01\n"},
	})
	for _, want := range []string{"AAAAIExample01", "AAAAIExample02"} {
		if !strings.Contains(body, want) {
			t.Errorf("the merged box lost %s:\n%s", want, body)
		}
	}
}

// TestAHostThatAnsweredNothingIsSaidOutLoud.
//
// A scan of ten hosts where three were unreachable produces seven entries and no complaint unless
// something says so — and the play then fails against exactly those three, at 3am. The panel names
// them per host, and the sentence explaining why it matters renders only when there is a failure.
func TestAHostThatAnsweredNothingIsSaidOutLoud(t *testing.T) {
	sc := &stubScanner{results: []port.HostKeys{
		{Host: "10.42.7.11", Keys: []port.HostKey{{Algorithm: "ssh-ed25519", Line: "10.42.7.11 ssh-ed25519 AAAA01"}}},
		{Host: "10.42.7.12", Err: "did not answer before the timeout"},
	}}
	body := postScan(t, scanServer(t, sc), url.Values{"content": {"10.42.7.11\n10.42.7.12\n"}})
	if !strings.Contains(body, "did not answer before the timeout") {
		t.Errorf("a host that produced nothing is not mentioned:\n%s", body)
	}
	if !strings.Contains(body, "has no key here") {
		t.Errorf("nothing explains what an unanswered host costs:\n%s", body)
	}
}

// TestAScanWithNoScannerWiredIsRefusedRatherThanCrashing — reachable only by a hand-made request,
// since the control is not rendered without a scanner, and a nil dereference is not an answer.
func TestAScanWithNoScannerWiredIsRefusedRatherThanCrashing(t *testing.T) {
	body := postScan(t, scanServer(t, nil), url.Values{"content": {"10.42.7.11\n"}})
	if !strings.Contains(body, "no host key scanner") {
		t.Errorf("the refusal does not say why:\n%s", body)
	}
}

// TestTheScanControlIsAbsentWhereItCannotWork: an install with no scanner shows the textarea and no
// button, rather than a button every press refuses.
func TestTheScanControlIsAbsentWhereItCannotWork(t *testing.T) {
	with := render(t, NextInventoryScan(InventoryScanView{CanScan: true}))
	if !strings.Contains(with, "Scan hosts") {
		t.Error("the scan control is missing where a scanner is wired")
	}
	without := render(t, NextInventoryScan(InventoryScanView{CanScan: false}))
	if strings.Contains(without, "Scan hosts") {
		t.Error("the scan control is offered on an install that has no scanner")
	}
	if !strings.Contains(without, "knownHosts") {
		t.Error("the known_hosts box disappeared with the button; it must still be pasteable")
	}
}

// TestTheScanSendsTheInventoryAndTheBoxAndTheToken pins the hx-params allowlist, in both directions.
//
// It is the one attribute doing two jobs, and both have been got wrong in production:
//
//   - too wide, and the scan posts the enclosing form. On the credential form that meant the private
//     key travelling to a route that has no business seeing one.
//   - too narrow, and it strips `csrf_token`. Guard requires it on every POST, the refusal is a 403
//     htmx swaps nowhere, and the button is inert with no error anywhere on the page — working
//     perfectly with --auth off, broken on every install that authenticates.
//
// Asserted against the rendered attribute rather than a constant, so shortening the list fails here.
func TestTheScanSendsTheInventoryAndTheBoxAndTheToken(t *testing.T) {
	html := render(t, NextInventoryScan(InventoryScanView{CanScan: true}))
	params := hxParamsOf(t, html)

	for _, want := range []string{"content", "knownHosts", "csrf_token"} {
		if !strings.Contains(params, want) {
			t.Errorf("hx-params = %q, missing %q. content is what the scan reads to know its "+
				"targets, knownHosts is what it merges with, and csrf_token is what authorises "+
				"the request at all.", params, want)
		}
	}
	// And nothing else. A field added to this form must not start travelling here by default.
	// inventoryId is the one addition: a repository-sourced inventory scans the hosts its sync read,
	// looked up from the stored row by this id and never from the body.
	for field := range strings.SplitSeq(params, ",") {
		switch strings.TrimSpace(field) {
		case "content", "knownHosts", "inventoryId", "csrf_token":
		default:
			t.Errorf("hx-params carries %q, which the scan has no use for", field)
		}
	}
}

// TestTheScanButtonDoesNotSubmitTheForm. A bare <button> inside a form submits it — here that would
// write the inventory before anybody had looked at a fingerprint.
func TestTheScanButtonDoesNotSubmitTheForm(t *testing.T) {
	html := render(t, NextInventoryScan(InventoryScanView{CanScan: true}))
	i := strings.Index(html, "Scan hosts")
	if i < 0 {
		t.Fatal("no scan control rendered")
	}
	button := html[max(0, i-1500):i]
	if !strings.Contains(button, `type="button"`) {
		t.Errorf("the scan control is not type=button, so pressing it submits the form:\n%s", button)
	}
}

// TestAScannedFileIsMarkedAsScanned: the hidden marker is what lets a save stamp the time, and what
// keeps "scanned last Tuesday" off a file somebody typed by hand.
func TestAScannedFileIsMarkedAsScanned(t *testing.T) {
	sc := &stubScanner{results: []port.HostKeys{{
		Host: "10.42.7.11",
		Keys: []port.HostKey{{Algorithm: "ssh-ed25519", Line: "10.42.7.11 ssh-ed25519 AAAA01"}},
	}}}
	scanned := postScan(t, scanServer(t, sc), url.Values{"content": {"10.42.7.11\n"}})
	if !strings.Contains(scanned, `name="scanned" value="1"`) {
		t.Error("a scan does not mark itself as one, so the save cannot record when it happened")
	}
	fresh := render(t, NextInventoryScan(InventoryScanView{CanScan: true}))
	if strings.Contains(fresh, `name="scanned"`) {
		t.Error("an unscanned form claims to be scanned")
	}
}

// TestABrowsersLineEndingsDoNotReachTheInventory.
//
// The HTML form-submission algorithm normalises every newline in a textarea to CRLF. That cost this
// product two shipped bugs: a `\r` inside a known_hosts line lands in the base64 blob so the entry
// matches no host, and `ansible_connection=local\r` is not the `local` plugin — the same play took
// 40s attempting SSH with the CR against 8s without it. Both files cross the boundary here.
func TestABrowsersLineEndingsDoNotReachTheInventory(t *testing.T) {
	for _, in := range []string{
		"[local]\r\nlocalhost ansible_connection=local\r\n",
		"10.42.7.11 ssh-ed25519 AAAA01\r\n10.42.7.12 ssh-ed25519 AAAA02\r\n",
	} {
		got := normaliseLines(in)
		if strings.Contains(got, "\r") {
			t.Errorf("normaliseLines(%q) = %q: a carriage return survived", in, got)
		}
		if !strings.HasSuffix(got, "\n") {
			t.Errorf("normaliseLines(%q) = %q: OpenSSH wants a final newline", in, got)
		}
	}
	if got := normaliseLines("  \r\n \r\n"); got != "" {
		t.Errorf("normaliseLines of whitespace = %q, want empty: a blank box is no file", got)
	}
}

// TestAnInventoryIsValidatedOnBothHalves — the host list and the host keys, at the one boundary the
// bytes cross. A known_hosts with nothing readable in it verifies nothing, and BatchMode means the
// pod cannot ask anybody about it.
func TestAnInventoryIsValidatedOnBothHalves(t *testing.T) {
	// A public key pasted where a known_hosts belongs: no host field, so every line is unusable.
	spec := model.InventorySpec{
		Content:    "10.42.7.11\n",
		KnownHosts: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample01 someone@laptop\n",
	}
	err := spec.Validate()
	if err == nil {
		t.Fatal("a public key pasted as known_hosts was accepted; it names no host and verifies nothing")
	}
	if !strings.Contains(err.Error(), "knownHosts") {
		t.Errorf("the refusal does not name the field: %v", err)
	}
}

func hxParamsOf(t *testing.T, html string) string {
	t.Helper()
	const marker = `hx-params="`
	_, rest, ok := strings.Cut(html, marker)
	if !ok {
		t.Fatalf("no hx-params in the rendered control; the scan would post the whole form:\n%s", html)
	}
	j := strings.Index(rest, `"`)
	if j < 0 {
		t.Fatal("unterminated hx-params attribute")
	}
	return rest[:j]
}
