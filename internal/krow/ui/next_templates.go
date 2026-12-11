package ui

// Helpers for the Templates screens in the modern skin. Presentation only: nothing here reads a
// store or decides a permission beyond choosing which controls to draw — the routes behind them
// run the same guards as ever.

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/a-h/templ"
)

// launchAttrs turns a Launch link into the opener of the launch dialog: htmx fetches the same
// GET /jobs/{name}/launch page, keeps only its form, and puts it in the dialog body, where launch.js
// shows it. Without script (or when the fetch fails) the link is just a link to that page, which
// stays a complete, working launch screen.
func launchAttrs(href string, on bool) templ.Attributes {
	if !on {
		return nil
	}
	return templ.Attributes{
		"data-launch": "true",
		"hx-get":      href,
		"hx-target":   "#launch-body",
		"hx-select":   "#launch-form",
		"hx-swap":     "innerHTML",
		"hx-push-url": "false",
	}
}

// copyURL is the authoring form pre-filled from a template: what the classic Copy button opens.
func copyURL(name string) string { return "/jobs/new?from=" + url.QueryEscape(name) }

// templateActions is a template's ⋯ menu, in the list and on its page: the same routes and the same
// role checks as the classic buttons (operator launches and disables, author copies, edits and
// deletes). Disable and Enable name the state they want, as the Schedules menu does, so a stale list
// cannot invert what its label said.
func templateActions(nav Nav, r DefinitionRow) []rowAction {
	var out []rowAction
	if nav.Can("operator") {
		out = append(out, rowAction{Label: "Launch", Icon: "rocket", Href: jobURL(r.Name, "launch"), Launch: true})
	}
	if nav.Can("author") {
		out = append(out, rowAction{Label: "Copy", Icon: "copy", Href: copyURL(r.Name)})
		out = append(out, rowAction{Label: "Edit", Icon: "pencil", Href: jobURL(r.Name, "edit")})
	}
	if nav.Can("operator") {
		a := rowAction{Icon: "pause", Href: jobURL(r.Name, "suspend"), Post: true,
			Fields: [][2]string{{"suspend", "true"}}}
		a.Label = "Disable"
		if r.Suspended {
			a.Label, a.Icon = "Enable", "play"
			a.Fields = [][2]string{{"suspend", "false"}}
		}
		out = append(out, a)
	}
	if nav.Can("author") {
		out = append(out, rowAction{Label: "Delete", Icon: "trash", Href: jobURL(r.Name, "delete"), Post: true, Danger: true, Divider: true})
	}
	return out
}

// firstLine is the first line of a description, for a table cell that never wraps.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// scheduleWords is "Daily at 03:00" for a row's schedule, "On demand" for none, or the raw
// expression when it has no common shape. The expression is always returned too: the CronJob runs
// the expression, never the sentence.
func scheduleWords(s string) (words, expr string) {
	if s == "" || s == "on demand" {
		return "On demand", ""
	}
	expr, zone := s, ""
	if i := strings.Index(s, " ("); i > 0 {
		expr, zone = s[:i], strings.TrimSuffix(s[i+2:], ")")
	}
	words = cronWords(expr, zone)
	return words, expr
}

// cronWords is the sentence for a bare expression and zone, or "" when it has no common shape.
func cronWords(expr, zone string) string {
	h := cronHuman(expr)
	if h != "" && zone != "" && zone != "UTC" {
		h += " · " + zone
	}
	return h
}

// successPct is the 7-day success rate as 0-100, or -1 when there was no run.
func (r DefinitionRow) successPct() float64 {
	if r.success < 0 {
		return -1
	}
	return r.success * 100
}

// nextJobTabs are the page's tabs as links; each is its own address, as in the classic page.
func nextJobTabs(name string, runs int) []nextTab {
	out := make([]nextTab, 0, len(jobTabs))
	for _, t := range jobTabs {
		nt := nextTab{Key: t.Key, Label: t.Label, Href: jobURL(name) + "?tab=" + t.Key}
		if t.Key == tabExecutions && runs > 0 {
			nt.Count = fmt.Sprintf("%d", runs)
		}
		out = append(out, nt)
	}
	return out
}

// launchHint is the one sentence of what Launch does, kept for the button's tooltip.
func launchHint(l LaunchView) string {
	h := "Creates one Job in " + l.Namespace + ", immediately. krow does not wait for it and does not track it: the archive watcher picks the execution up independently, the same way it picks up a scheduled run."
	if !l.Scheduled {
		h += " This template has no schedule, so this is the only way it ever runs."
	}
	return h
}

func optionChecked(v string) bool { return v != "" && v != "0" && v != "false" }

// inputClass keeps text inputs and selects of the launch form identical in look.
const inputClass = "h-9 w-full rounded-lg border border-line bg-surface px-3 text-[13.5px] text-ink placeholder:text-ink-3 focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"

// postActions keeps the entries of a menu that change the template (they are POST forms).
func postActions(in []rowAction) []rowAction {
	var out []rowAction
	for _, a := range in {
		if a.Post {
			out = append(out, a)
		}
	}
	if len(out) > 0 {
		out[0].Divider = false
	}
	return out
}
