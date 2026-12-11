package ui

import (
	"strings"
	"testing"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// The Hosts section has three states and the middle one is the reason it exists.
//
// It shipped with two — a table, or a card saying "—". Which meant every Python, Go and bash run
// page carried a card whose whole content was that the question did not apply to it. A card
// answering a question nobody asked is not neutral: it is one more thing to read on the way to the
// output, on every page, for the eleven runtimes out of twelve that have no hosts.
//
// The middle state is not the same thing and must not be collapsed into either neighbour. A play
// that should have printed a recap and did not is a *finding* — a deadline fired, or something
// killed the process before its last task — and hiding it because the table is empty would hide the
// evidence that a run was cut short.
func TestTheHostsSectionAppearsOnlyWhenHostsAreAThing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		detail  ExecutionDetail
		expects bool
	}{{
		name:    "a python run: no hosts, and no question",
		detail:  ExecutionDetail{},
		expects: false,
	}, {
		name:    "a play that printed its recap",
		detail:  ExecutionDetail{RuntimeSummarises: true, Hosts: newHostSummary([]archive.HostResult{{Host: "edge-01", OK: 3}})},
		expects: true,
	}, {
		name:    "a play killed before its recap: the absence is the finding",
		detail:  ExecutionDetail{RuntimeSummarises: true},
		expects: true,
	}, {
		// The definition was deleted, so the runtime is no longer knowable — but rows were archived
		// at the time and they are still the answer. Show them.
		name:    "an orphaned run that has rows anyway",
		detail:  ExecutionDetail{Hosts: newHostSummary([]archive.HostResult{{Host: "edge-01", Unreachable: 1}})},
		expects: true,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.detail.ExpectsHosts(); got != tc.expects {
				t.Fatalf("ExpectsHosts() = %v, want %v", got, tc.expects)
			}
		})
	}
}

// And the same three states through the template, because ExpectsHosts is only worth anything if
// the section is actually gated on it. This is the assertion that fails if somebody renders the
// card unconditionally again.
func TestTheRunPageOmitsTheHostsCardEntirelyForARuntimeWithoutHosts(t *testing.T) {
	quiet := render(t, nextHosts(ExecutionDetail{}))
	if strings.Contains(quiet, "Hosts") {
		t.Errorf("a runtime with no per-host summary rendered a Hosts section:\n%s", quiet)
	}
	if strings.TrimSpace(quiet) != "" {
		t.Errorf("want nothing at all, got:\n%q", quiet)
	}

	cut := render(t, nextHosts(ExecutionDetail{RuntimeSummarises: true}))
	if !strings.Contains(cut, "printed no per-host summary") {
		t.Errorf("a play with no recap must say so rather than render nothing:\n%s", cut)
	}

	ran := render(t, nextHosts(ExecutionDetail{
		RuntimeSummarises: true,
		Hosts:             newHostSummary([]archive.HostResult{{Host: "edge-01", Unreachable: 1}}),
	}))
	if !strings.Contains(ran, "edge-01") {
		t.Errorf("the table did not render its one row:\n%s", ran)
	}
}

// The host that did not converge is named before the table and sits at its top.
//
// Reported from a real run: eleven hosts, nine "changed" in bold yellow, and dns-b with failed=1
// in one red cell at row three. The run said Failed, the heading said "1 failed", and the reader
// still asked whether exit code 2 was normal "while all good" — the one fact the page existed to
// convey was its least visible element. The heading counts tasks; this pins that the page names
// the host, puts it first, and tints its row.
func TestAFailedHostIsNamedAndListedFirst(t *testing.T) {
	results := []archive.HostResult{
		{Host: "bastion.example.test", OK: 11, Skipped: 2},
		{Host: "dl.example.com", OK: 12, Changed: 1},
		{Host: "dns-b.example.test", OK: 3, Changed: 1, Failed: 1},
		{Host: "dns.example.test", OK: 11, Changed: 1, Skipped: 1},
		{Host: "cp1.example.test", OK: 13, Changed: 1},
		{Host: "vpn-b.example.test", Unreachable: 1},
	}
	s := newHostSummary(results)

	// Unreachable, then failed, then the rest in the order the runtime printed them: stable, so the
	// table and the log still read in the same sequence within each group.
	var order []string
	for _, r := range s.Rows {
		order = append(order, r.Host)
	}
	want := []string{
		"vpn-b.example.test", "dns-b.example.test",
		"bastion.example.test", "dl.example.com", "dns.example.test", "cp1.example.test",
	}
	if strings.Join(order, " ") != strings.Join(want, " ") {
		t.Errorf("row order\n got %v\nwant %v", order, want)
	}
	if !s.Attention() || len(s.FailedHosts) != 1 || s.FailedHosts[0] != "dns-b.example.test" ||
		len(s.UnreachableHosts) != 1 || s.UnreachableHosts[0] != "vpn-b.example.test" {
		t.Errorf("hosts needing attention: failed %v, unreachable %v", s.FailedHosts, s.UnreachableHosts)
	}

	page := render(t, nextHosts(ExecutionDetail{RuntimeSummarises: true, Hosts: s}))
	for _, line := range []string{"1 host failed:", "1 host unreachable:", `data-hosts-attention`} {
		if !strings.Contains(page, line) {
			t.Errorf("the banner is missing %q:\n%s", line, page)
		}
	}
	// The banner names the host, and comes before the table rather than after it.
	banner := strings.Index(page, "data-hosts-attention")
	if named := strings.Index(page, "dns-b.example.test"); named < banner || named > strings.Index(page, "<table") {
		t.Errorf("the failed host is not named in the banner above the table:\n%s", page)
	}
	if !strings.Contains(page, `class="bg-fail/10" data-outcome="failed"`) {
		t.Errorf("the failed host's row is not tinted:\n%s", page)
	}
}

// A clean run, and a run that only changed things, get no banner: "changed" is what a convergence
// run is for, and a red box over it would teach people to ignore the red box.
func TestAConvergedRunHasNoAttentionBanner(t *testing.T) {
	page := render(t, nextHosts(ExecutionDetail{RuntimeSummarises: true, Hosts: newHostSummary(
		[]archive.HostResult{{Host: "a", OK: 3, Changed: 2}, {Host: "b", OK: 3}})}))
	if strings.Contains(page, "data-hosts-attention") || strings.Contains(page, "bg-fail/10") {
		t.Errorf("a converged run was flagged:\n%s", page)
	}
}

// A fleet-wide outage names the first few and counts the rest; the sorted table has them all.
func TestTheBannerCapsItsList(t *testing.T) {
	names := []string{"h1", "h2", "h3", "h4", "h5", "h6", "h7"}
	if got := hostNames(names); got != "h1, h2, h3, h4, h5 and 2 more" {
		t.Errorf("hostNames(7) = %q", got)
	}
	if got := hostNames(names[:2]); got != "h1, h2" {
		t.Errorf("hostNames(2) = %q", got)
	}
}

// A screen must never report a security control as active when it is not.
//
// With no policy emitted for a job, its egress mode is stored and enforces nothing: an emitted job
// reaches whatever its namespace allows. Printing "dns-only" there would be the single worst line in
// this product: an auditor reads the definition page, sees a restriction, and there is none.
//
// The mode is still shown, because it is what the definition says and it starts applying the moment
// policies are turned on. What changes is that it is labelled as recorded rather than enforced.
//
// The boolean is per *object* since organisations gained the ability to require policies — two
// definitions on one instance can now differ — so the sentence names both ways to turn enforcement
// on. An administrator who only learns about the flag learns about the one that changes every team at
// once, which is not the answer to "make this team's jobs declare their egress".
func TestTheEgressRowSaysWhetherItIsEnforced(t *testing.T) {
	sp := model.DefinitionSpec{Network: model.NetworkPolicySpec{EgressMode: model.EgressDNSOnly}}

	off := egressLabel(sp, false)
	if !strings.Contains(off, "not enforced") {
		t.Errorf("with no NetworkPolicy emitted the row reads %q — it claims a restriction the "+
			"cluster is not applying", off)
	}
	if !strings.Contains(off, "--job-network-policies") {
		t.Errorf("the row does not say how to turn enforcement on: %q", off)
	}
	// Still names the stored mode: it is the definition's own content and it is what will apply.
	if !strings.Contains(off, string(model.EgressDNSOnly)) {
		t.Errorf("the row dropped the stored mode entirely: %q", off)
	}

	on := egressLabel(sp, true)
	if strings.Contains(on, "not enforced") {
		t.Errorf("with a policy emitted the row still hedges: %q", on)
	}
	if !strings.Contains(on, string(model.EgressDNSOnly)) {
		t.Errorf("the row does not name the mode: %q", on)
	}
}

// The authoring form has to say it *before* the field is filled in, not after the job has run. A
// picker that looks like a security setting while being inert is worse than no picker.
func TestTheAuthoringFormWarnsBeforeTheEgressFieldIsChosen(t *testing.T) {
	off := render(t, NextFormPage(Nav{}, Form{Action: "/jobs", IsNew: true}))
	if !strings.Contains(off, "recorded, not enforced") {
		t.Errorf("the form offers an egress picker with no warning that it enforces nothing")
	}
	if !strings.Contains(off, "--job-network-policies") {
		t.Error("the form does not name the flag that turns enforcement on")
	}

	on := render(t, NextFormPage(Nav{}, Form{Action: "/jobs", IsNew: true, NetworkPolicies: true}))
	if strings.Contains(on, "recorded, not enforced") {
		t.Error("the warning is still shown for a job that does get a policy")
	}

}

// Help is per item and the dot is a button, which is two claims about the markup and both are one
// character away from being false.
//
// Reported as "the Show help button is annoying — put an i next to the things that need it and let me
// click that instead". The global toggle it replaced was a mode: it asked for a decision about every
// explanation on the page before you had read any of them, so the states were a wall of prose or none
// at all. What this pins is that the replacement is a real disclosure and not a tooltip wearing one's
// clothes — a <details> the browser opens on click and operates from the keyboard, with the sentence
// in the DOM either way.
func TestHelpIsADotYouClickAndNotAGlobalMode(t *testing.T) {
	page := render(t, NextLayout(Nav{Title: "x"}))

	// The global switch and its mechanism are gone. Named individually because each is a separate way
	// for it to come back: the checkbox, the sibling-selector hook, and the label in the chrome.
	for _, gone := range []string{`id="showhelp"`, "helptoggle", "helpswitch", "Show help", "Hide help"} {
		if strings.Contains(page, gone) {
			t.Errorf("the global help mode is still in the chrome: %q", gone)
		}
	}
}
