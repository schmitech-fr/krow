package model

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// HostResultCounters are the columns a per-host summary can carry.
//
// A fixed set rather than a map, so a descriptor cannot invent a column the UI has no header for and
// so the table has the same shape whichever runtime produced it. Ansible's PLAY RECAP is exactly
// these seven; a runtime reporting fewer leaves the rest at zero, and Present says which were
// actually read.
type HostResultCounters struct {
	OK          int
	Changed     int
	Unreachable int
	Failed      int
	Skipped     int
	Rescued     int
	Ignored     int
}

// HostResult is one host's line of the summary.
type HostResult struct {
	Host string
	HostResultCounters
}

// hostResultGroups is the closed set of capture-group names a LinePattern may use.
//
// Closed for the same reason TemplateVars is a struct: a typo in a catalog file must fail at load
// with the name in the message, rather than produce a table of zeros nobody can explain.
var hostResultGroups = []string{
	"host", "ok", "changed", "unreachable", "failed", "skipped", "rescued", "ignored",
}

// RecapParser reads a per-host summary out of a runtime's output.
//
// Line-oriented and single-pass, because it runs *while* the log is being captured: the bytes are
// already streaming through the archiver, and a second read to parse them would mean either holding
// the whole output in memory or decompressing the shard again immediately after writing it.
//
// It is deliberately inert until StartPattern matches. A task that prints something table-shaped
// mid-play is common; a line that looks like a recap before the recap has started is not a recap.
type RecapParser struct {
	start   *regexp.Regexp
	line    *regexp.Regexp
	groups  map[string]int
	started bool
	// seen keeps the first line for a host and ignores later ones. Ansible prints each host once,
	// but a run with several plays prints one RECAP per play — and the alternative to first-wins is
	// summing counters across plays, which would make "ok=3" mean something the log does not say.
	seen    map[string]bool
	results []HostResult
}

// NewRecapParser compiles a hint. It returns an error the catalog loader surfaces with the file
// name, so a bad pattern fails at load rather than silently producing no rows for ever.
func NewRecapParser(h HostResultHint) (*RecapParser, error) {
	if h.StartPattern == "" || h.LinePattern == "" {
		return nil, fmt.Errorf("hostResults needs both startPattern and linePattern")
	}
	start, err := regexp.Compile(h.StartPattern)
	if err != nil {
		return nil, fmt.Errorf("hostResults.startPattern: %w", err)
	}
	line, err := regexp.Compile(h.LinePattern)
	if err != nil {
		return nil, fmt.Errorf("hostResults.linePattern: %w", err)
	}

	groups := map[string]int{}
	known := map[string]bool{}
	for _, g := range hostResultGroups {
		known[g] = true
	}
	for i, name := range line.SubexpNames() {
		if name == "" {
			continue
		}
		if !known[name] {
			return nil, fmt.Errorf(
				"hostResults.linePattern has a capture group %q, which is not one of %v",
				name, hostResultGroups)
		}
		groups[name] = i
	}
	if _, ok := groups["host"]; !ok {
		return nil, fmt.Errorf(
			"hostResults.linePattern has no (?P<host>…) group, so there would be nothing to key the " +
				"table on")
	}
	return &RecapParser{start: start, line: line, groups: groups, seen: map[string]bool{}}, nil
}

// Feed offers one line. Cheap enough to call for every line of a 32 MiB capture: before the block
// starts it is one regexp match against a short prefix.
func (p *RecapParser) Feed(text string) {
	if p == nil {
		return
	}
	// Colour codes and a trailing carriage return off first. A play with colour forced — an ansible.cfg
	// with force_color, a template that sets ANSIBLE_FORCE_COLOR — wraps each host and each non-zero
	// count in escape codes, and a pattern written against the text then matches no line at all: the
	// run page said "No play recap" under a recap it was displaying. Only for matching; the archive
	// keeps the bytes as written.
	text = strings.TrimSuffix(StripANSI(text), "\r")
	if !p.started {
		p.started = p.start.MatchString(text)
		return
	}
	m := p.line.FindStringSubmatch(text)
	if m == nil {
		return
	}
	host := m[p.groups["host"]]
	if host == "" || p.seen[host] {
		return
	}
	p.seen[host] = true

	r := HostResult{Host: host}
	num := func(name string) int {
		i, ok := p.groups[name]
		if !ok || i >= len(m) || m[i] == "" {
			return 0
		}
		n, err := strconv.Atoi(m[i])
		if err != nil {
			return 0
		}
		return n
	}
	r.OK, r.Changed = num("ok"), num("changed")
	r.Unreachable, r.Failed = num("unreachable"), num("failed")
	r.Skipped, r.Rescued, r.Ignored = num("skipped"), num("rescued"), num("ignored")
	p.results = append(p.results, r)
}

// ResolvedPackage is one package the installer reported putting on disk.
type ResolvedPackage struct {
	Name    string
	Version string
}

// PackageParser reads "what was actually installed" out of an installer's output.
//
// The same shape as RecapParser and deliberately simpler: there is no block to wait for, because an
// installer's lines are unambiguous on their own — `Installing 'community.general:8.0.0' to …` cannot
// be printed by anything else in that container. The pattern is anchored in the descriptor.
//
// First occurrence wins per name, for the reason RecapParser keeps the first per host: a run that
// installs a collection and then reports it again as a dependency of another has installed it once.
type PackageParser struct {
	line     *regexp.Regexp
	name     int
	version  int
	seen     map[string]bool
	packages []ResolvedPackage
}

// NewPackageParser compiles a descriptor's resolvedPattern.
func NewPackageParser(pattern string) (*PackageParser, error) {
	if pattern == "" {
		return nil, fmt.Errorf("resolvedPattern is empty")
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("dependencies.resolvedPattern: %w", err)
	}
	p := &PackageParser{line: re, name: -1, version: -1, seen: map[string]bool{}}
	for i, group := range re.SubexpNames() {
		switch group {
		case "":
		case "name":
			p.name = i
		case "version":
			p.version = i
		default:
			return nil, fmt.Errorf(
				"dependencies.resolvedPattern has a capture group %q; only name and version are read",
				group)
		}
	}
	if p.name < 0 || p.version < 0 {
		return nil, fmt.Errorf(
			"dependencies.resolvedPattern needs both (?P<name>…) and (?P<version>…): without the " +
				"version there is nothing worth recording, and without the name nothing to key it on")
	}
	return p, nil
}

// Feed offers one line.
func (p *PackageParser) Feed(text string) {
	if p == nil {
		return
	}
	m := p.line.FindStringSubmatch(text)
	if m == nil {
		return
	}
	name, version := m[p.name], m[p.version]
	if name == "" || version == "" || p.seen[name] {
		return
	}
	p.seen[name] = true
	p.packages = append(p.packages, ResolvedPackage{Name: name, Version: version})
}

// Packages returns what was read, in the order the installer printed it. Nil when nothing matched —
// which is what a run with no dependencies produces, and what a failed install produces too.
func (p *PackageParser) Packages() []ResolvedPackage {
	if p == nil {
		return nil
	}
	return p.packages
}

// Results returns what was read, in the order the runtime printed it.
//
// Nil when the block never appeared, and nil is the answer the whole feature turns on: a play killed
// by activeDeadlineSeconds prints no recap, and the run page must then say "—" rather than a table of
// zeros. That is the same rule the overview screen holds to — a figure that cannot be computed is
// never rendered as a number.
func (p *RecapParser) Results() []HostResult {
	if p == nil {
		return nil
	}
	return p.results
}

// ansiEscape matches the CSI sequences a terminal reads as colour or cursor movement.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// StripANSI removes terminal escape sequences from one line of output, for matching it against a
// runtime's patterns. Cheap when there is none, which is every line of a run with colour off.
func StripANSI(line string) string {
	if !strings.Contains(line, "\x1b") {
		return line
	}
	return ansiEscape.ReplaceAllString(line, "")
}
