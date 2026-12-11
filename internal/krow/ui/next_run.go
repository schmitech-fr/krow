package ui

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Helpers for a Job's page in the modern skin (live and archived). Presentation only.

// lineGutter is the column of line numbers beside a log. A second <pre> rather than a CSS counter
// per line: the log stays one text node a person can select and copy without the numbers, which a
// grid of per-line elements would not allow, and the page is not made of thousands of elements.
func lineGutter(body string) string {
	n := strings.Count(strings.TrimRight(body, "\n"), "\n") + 1
	if strings.TrimSpace(body) == "" {
		return ""
	}
	var b strings.Builder
	for i := 1; i <= n; i++ {
		b.WriteString(strconv.Itoa(i))
		if i < n {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// shortDigest keeps the algorithm and the first twelve hex digits: enough to compare two runs by eye,
// the full value being one click away in the archive details.
func shortDigest(d string) string {
	if i := strings.LastIndex(d, "@"); i >= 0 {
		d = d[i+1:]
	}
	if i := strings.Index(d, ":"); i >= 0 && len(d) > i+13 {
		return d[:i+13]
	}
	return d
}

// dash shows "—" for a fact that is not known, so a gap reads as a gap and not as an empty cell.
func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

// hostTone colours a recap count only when it is non-zero: a column of red zeros is noise.
func countClass(n int, t string) string {
	if n == 0 {
		return "text-ink-3"
	}
	switch t {
	case "fail":
		return "font-semibold text-fail"
	case "warn":
		return "font-semibold text-warn"
	case "ok":
		return "text-ok"
	}
	return "text-ink"
}

// pathEscape is url.PathEscape, reachable from a template without importing net/url there.
func pathEscape(s string) string { return url.PathEscape(s) }

// hostsAside is the recap in one line: the count, then either the all-clear or what went wrong.
func hostsAside(h *HostSummary) string {
	if h.Clean() {
		return fmt.Sprintf("%d hosts · all reached, nothing changed", h.Hosts())
	}
	return fmt.Sprintf("%d hosts · %d unreachable · %d failed · %d changed", h.Hosts(), h.Unreachable, h.Failed, h.Changed)
}

// maxNamedHosts caps the banner's list. Enough to name every failure of an ordinary run in full; on
// a fleet-wide outage the banner says how many more and the table, sorted, holds the rest.
const maxNamedHosts = 5

// hostNames is a banner's list of hosts: the first few by name, then how many are left.
func hostNames(names []string) string {
	if len(names) <= maxNamedHosts {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:maxNamedHosts], ", "), len(names)-maxNamedHosts)
}

// hostsLabel is "1 host" or "3 hosts", the banner's subject.
func hostsLabel(n int) string { return fmt.Sprintf("%d %s", n, plural(n, "host", "hosts")) }

// hostRowClass tints a whole row when its host did not converge. The red count cell alone was not
// enough: with nine "changed" cells in bold yellow around it, the one failure was the least visible
// thing in the table. Written out in full for the Tailwind scanner.
func hostRowClass(outcome string) string {
	switch outcome {
	case "unreachable", "failed":
		return "bg-fail/10"
	}
	return ""
}

// hostNameClass is the host cell of that row: the name is what the reader acts on.
func hostNameClass(outcome string) string {
	switch outcome {
	case "unreachable", "failed":
		return "font-semibold text-fail"
	}
	return ""
}

// triggerIcon is the icon beside a run's trigger in the Jobs list.
func triggerIcon(t string) string {
	switch t {
	case "scheduled":
		return "clock"
	case "manual":
		return "play"
	}
	return "info"
}

// executionActions is a run's row menu: its output, its template, and a relaunch with its values.
func executionActions(nav Nav, r ExecutionRow) []rowAction {
	out := []rowAction{{Label: "Open output", Icon: "terminal", Href: r.Href}}
	if !r.Observed && r.Definition != "" && r.Definition != "(unowned)" {
		out = append(out, rowAction{Label: "Open template", Icon: "templates", Href: jobURL(r.Definition)})
		if nav.Can("operator") {
			out = append(out, rowAction{Label: "Relaunch with these values", Icon: "rotate", Href: replayURL(r.Definition, r.ID)})
		}
	}
	return out
}
