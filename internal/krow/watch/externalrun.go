package watch

import (
	"slices"
	"strings"

	"krow/internal/archive"
)

// ExternalRun is where a run krow only observed can be read at the forge that scheduled it.
//
// It exists because of what an observed row is missing rather than what it holds. A pod krow did
// not create has no definition, no parameters and no owner — so the Runners screen can say a runner
// ran, for how long and how it ended, and nothing at all about *what*. The forge knows all of it,
// keeps it under its own retention and renders it better than a second viewer here ever would. So
// the useful thing krow can hold is not a copy of that: it is the way back to it.
//
// Both fields are for a person. URL is followed by a click; Name is what the link says. Neither is
// parsed again anywhere, and the archive treats both as opaque text — see archive.Execution.
type ExternalRun struct {
	URL  string
	Name string
}

// ForgeLinks maps a runner scale set to the repository it serves.
//
// **Configuration, not a cluster read, and that is the whole design decision here.** The obvious
// implementation was a `get` on ARC's EphemeralRunner, which carries the exact workflow run a pod
// served — `status.jobRepositoryName` and `status.workflowRunId` — and would have produced a link
// straight to that run rather than to the repository's Actions list.
//
// It was refused on 2026-09-06 after reading ARC's own source at the vendored version. The same
// object's `status.runnerJITConfig` holds the just-in-time registration config GitHub mints for
// that runner: `ephemeralrunner_controller.go` writes it there, and `resourcebuilder.go` builds the
// runner's Secret *from that field* — so the custom resource is the primary copy and the Secret is
// the derivative. RBAC's unit is the verb on the resource and cannot express "the spec and three
// status fields", and a plain GET returns the whole object. **A `get` on ephemeralrunners is
// therefore worth exactly what a `get` on that Secret is worth**, and krow never stores or reads a
// secret value — the invariant that had just been restored by handing runners to ARC in the first
// place. A precise link is not worth reopening it.
//
// What is left is a link one click coarser and free: the chart already knows each scale set's
// `githubConfigUrl`, so it hands over the pairs and krow reads nothing. Nil means no links at all,
// which is the correct behaviour for an instance observing no namespace and the default.
type ForgeLinks map[string]string

// For answers where an observed run can be read, or false when nothing is configured for it.
//
// Keyed on the scale set name, which is `SourceName` for an ARC pod — the value of the
// `actions.github.com/scale-set-name` label, and therefore the same string an operator wrote as
// `runnerScaleSetName`. Not the source *key*: that carries a namespace prefix and would make the
// configuration depend on where ARC happens to run, which is exactly the coupling the label exists
// to avoid.
//
// Only observed rows are answered. A krow-authored job has a definition, a page and a history of
// its own; there is nothing at a forge to point at, and a link on it would be a claim krow cannot
// support.
func (l ForgeLinks) For(e archive.Execution) (ExternalRun, bool) {
	if len(l) == 0 || e.SourceKind != archive.SourceKindObserved || e.SourceName == "" {
		return ExternalRun{}, false
	}
	base, ok := l[e.SourceName]
	if !ok || base == "" {
		// A scale set nobody configured a repository for. Common and not a fault: ARC may be
		// installed elsewhere, a scale set may have been added without the values, and a pod
		// carrying no scale-set label is grouped by its owner instead. The screen says so in
		// words rather than rendering an anchor to nowhere.
		return ExternalRun{}, false
	}

	base = strings.TrimRight(base, "/")
	repository, ok := repositoryOf(base)
	if !ok {
		// An ORGANISATION-scoped scale set, configured with `https://host/owner`. Its runners
		// serve every repository in the organisation, and there is no organisation-wide Actions
		// page to link to — `https://github.com/acme/actions` is a 404, not a list of runs. So
		// there is no honest destination, and the row says so rather than pointing at one.
		//
		// This is the precision the withdrawn EphemeralRunner read would have bought: the run's
		// own repository is on that object, and only on it. Configuration cannot recover it,
		// because the scale set genuinely does not know which repository any given job came from.
		return ExternalRun{}, false
	}
	return ExternalRun{
		URL: base + "/actions",
		// The repository as a person reads it — `owner/repo` — rather than the URL itself, which is
		// long, mostly identical between rows, and says nothing the reader does not already know.
		// The scale set travels beside it on the row, so the link does not have to repeat it.
		Name: repository,
	}, true
}

// Names returns the configured scale sets, sorted.
//
// Sorted because the only caller is a log line at startup — "these scale sets link to a forge" —
// and a set of names that reorders between restarts is a diff in somebody's log aggregator that
// means nothing.
func (l ForgeLinks) Names() []string {
	out := make([]string, 0, len(l))
	for name := range l {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// repositoryOf answers "does this URL name a repository", and with what to call it.
//
// The whole question is how many path segments follow the host. Two or more is `owner/repo` at
// every forge that has ever hosted an Actions runner — GitHub, GHES, and the same shape at GitLab
// and Bitbucket if either ever grows one. Fewer is an owner, which is an organisation-scoped scale
// set and has no runs page of its own.
//
// Deliberately not a parse into a typed URL. The value comes from a chart the operator wrote and is
// rendered as a link and nothing else; what must not happen is a panic on a string that is not a
// URL, and counting the segments of a path cannot do that.
func repositoryOf(base string) (string, bool) {
	trimmed := base
	if i := strings.Index(trimmed, "://"); i >= 0 {
		trimmed = trimmed[i+len("://"):]
	}
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) < 3 {
		return "", false
	}
	return strings.Join(parts[len(parts)-2:], "/"), true
}

// ParseForgeLinks reads the `name=url` pairs the flag carries.
//
// Tolerant of the shapes an operator's values file produces — surrounding spaces, a trailing
// comma, an empty element — and silent about them, because this is configuration read once at
// startup and a flag that refuses to parse takes the whole process down over a link. A malformed
// pair is skipped and its scale set simply has no link, which is the same outcome as not
// configuring one.
//
// A URL must be http or https and is otherwise the operator linking where they meant to. The scheme
// check is the one that matters (audit SEC-33): the Runners screen renders this as a link, and a
// `javascript:` value would be a script one click away on an administrator's page. Skipped like any
// other malformed pair. The chart refuses a value containing the two separators, which is the failure
// that would silently truncate one.
func ParseForgeLinks(spec string) ForgeLinks {
	links := ForgeLinks{}
	for pair := range strings.SplitSeq(spec, ",") {
		name, url, ok := strings.Cut(strings.TrimSpace(pair), "=")
		name, url = strings.TrimSpace(name), strings.TrimSpace(url)
		if !ok || name == "" || !webURL(url) {
			continue
		}
		links[name] = url
	}
	if len(links) == 0 {
		return nil
	}
	return links
}

// webURL reports an absolute http or https URL. Case-insensitive on the scheme, as browsers are.
func webURL(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
}
