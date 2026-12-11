package watch

import (
	"context"
	"io"
	"net/url"
	"strings"

	"krow/internal/archive"
)

// Which repository, workflow and run an observed runner served, read out of the runner's own output
// while it is being captured.
//
// ForgeLinks explains why krow does not `get` the EphemeralRunner that holds these: the same object
// carries the runner's just-in-time registration config, which is a credential. That left an
// organisation-scoped scale set with no answer at all — every row read "cairn-ci" and nothing said
// which repository a run was for.
//
// The answer was already in the archive. The Actions runner, as ARC ships it, prints its diagnostic
// log to stdout, and the worker logs the job message it received — the `github` context included —
// before the first step runs. krow captures that output anyway; reading four keys out of it on the
// way to the day shard costs one line scan and no second read, the same as the recap and the
// revision beside it. Nothing is read that krow did not already store, and no object is asked for.
//
// The shape it reads, one key and its value on consecutive lines:
//
//	[WORKER 2026-11-26 10:29:38Z INFO Worker]           "k": "repository",
//	[WORKER 2026-11-26 10:29:38Z INFO Worker]           "v": "cairncloud/cairn-helm-chart"
//
// and the listener's plain line naming the job:
//
//	2026-11-26 10:29:37Z: Running job: helm
//
// A runner that prints neither — a different image, diagnostics turned off — yields nothing, and
// the row keeps whatever ForgeLinks configured. That is the whole fallback.

// forgeRunKeys are the github-context keys read. Anything else in the dump is ignored.
var forgeRunKeys = map[string]bool{
	"repository": true, "workflow": true, "run_id": true, "run_number": true, "server_url": true,
}

// forgeRunParser reads the github context out of the worker's job message, and nothing else.
//
// Anchored, because the runner's stdout is shared with code a workflow chose: a step can write lines
// shaped exactly like the dump. So reading starts at the worker's `Job message:` line, which the worker
// logs before any step runs, narrows to the `"github": {` object inside it, takes keys only at the
// depth of that object's first entry (its direct children — a nested payload's `repository` is deeper),
// and stops for good when the object closes. A line outside that window is never read, and an output
// with no job message names nothing.
//
// The job's display name comes from the listener's plain line, and only one printed before the job
// message: the worker has not started a step by then.
type forgeRunParser struct {
	values map[string]string
	// state: 0 before the job message, 1 inside it before github, 2 inside github, 3 done.
	state   int
	gIndent int
	indent  int
	pending string
	job     string
}

const workerPrefix = "[WORKER "

// Feed takes one line of the runner container's output.
func (p *forgeRunParser) Feed(line string) {
	if p.state == 3 {
		return
	}
	if p.state == 0 && p.job == "" && !strings.HasPrefix(line, "[") {
		if _, rest, ok := strings.Cut(line, "Z: Running job: "); ok {
			p.job = cleanLabel(rest)
		}
	}
	if !strings.HasPrefix(line, workerPrefix) {
		p.pending = ""
		return
	}
	_, body, ok := strings.Cut(line, " Worker]")
	if !ok {
		p.pending = ""
		return
	}
	trimmed := strings.TrimSpace(body)
	indent := len(body) - len(strings.TrimLeft(body, " "))

	switch p.state {
	case 0:
		if trimmed == "Job message:" {
			p.state = 1
		}
		return
	case 1:
		if trimmed == `"github": {` {
			p.state, p.gIndent = 2, indent
		} else if trimmed == "}." {
			p.state = 3 // the job message ended with no github context
		}
		return
	}

	// Inside the github object. It closes on a brace at or left of its own indentation.
	if indent <= p.gIndent && strings.HasPrefix(trimmed, "}") {
		p.state = 3
		return
	}
	if p.pending != "" {
		key := p.pending
		p.pending = ""
		if v, ok := jsonString(trimmed, `"v": `); ok && indent == p.indent {
			if p.values == nil {
				p.values = map[string]string{}
			}
			if _, seen := p.values[key]; !seen {
				p.values[key] = v
			}
		}
		return
	}
	key, ok := jsonString(strings.TrimSuffix(trimmed, ","), `"k": `)
	if !ok {
		return
	}
	// The first key inside the object is one of its direct entries: nothing nested can come before
	// the first entry. Its depth is the only depth read from then on.
	if p.indent == 0 {
		p.indent = indent
	}
	if indent == p.indent && forgeRunKeys[key] {
		p.pending = key
	}
}

// jsonString reads `<prefix>"value"` as a plain JSON string with no escapes. A value with an escape
// is refused rather than decoded: none of the keys above can legitimately carry one.
func jsonString(s, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok || len(rest) < 2 || rest[0] != '"' || rest[len(rest)-1] != '"' {
		return "", false
	}
	v := rest[1 : len(rest)-1]
	if strings.ContainsAny(v, `"\`) {
		return "", false
	}
	return v, true
}

// Run is the way back to the forge run, or false when the output named no repository.
//
// Every value is checked before it becomes a link: the URL ends up as an href on krow's pages, so the
// server must be an https origin and nothing else, the repository an owner/name pair, the run id
// digits. A value that fails is dropped, and a name is still given from what passed.
func (p *forgeRunParser) Run() (ExternalRun, bool) {
	repo := p.values["repository"]
	if !isRepository(repo) {
		return ExternalRun{}, false
	}
	parts := []string{repo}
	if wf := cleanLabel(p.values["workflow"]); wf != "" {
		if n := p.values["run_number"]; isDigits(n) {
			wf += " #" + n
		}
		parts = append(parts, wf)
	}
	if p.job != "" {
		parts = append(parts, p.job)
	}
	run := ExternalRun{Name: strings.Join(parts, " · ")}
	if server, ok := httpsOrigin(p.values["server_url"]); ok {
		run.URL = server + "/" + repo + "/actions"
		if id := p.values["run_id"]; isDigits(id) {
			run.URL += "/runs/" + id
		}
	}
	return run, true
}

func isRepository(s string) bool {
	owner, name, ok := strings.Cut(s, "/")
	return ok && isSlug(owner) && isSlug(name)
}

func isSlug(s string) bool {
	if s == "" || len(s) > 100 || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func isDigits(s string) bool {
	if s == "" || len(s) > 20 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func httpsOrigin(s string) (string, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return "https://" + u.Host, true
}

// cleanLabel keeps a workflow or job name printable and short: it is shown as text, and a row title
// is not the place for a 2 KiB line.
func cleanLabel(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80]) + "…"
	}
	return s
}

// forgeRunTee taps every container of an observed pod. Only observed pods: a krow-authored job is
// named by its definition, and its output is code the author chose, which must not be able to
// rename the row.
func forgeRunTee(sections []archive.LogSectionReader, p *forgeRunParser) []archive.LogSectionReader {
	if p == nil {
		return sections
	}
	out := make([]archive.LogSectionReader, len(sections))
	copy(out, sections)
	for i := range out {
		if out[i].IsInit {
			continue
		}
		open := out[i].Open
		out[i].Open = func(ctx context.Context) (io.ReadCloser, error) {
			rc, err := open(ctx)
			if err != nil {
				return nil, err
			}
			return &lineTap{inner: rc, feed: p.Feed}, nil
		}
	}
	return out
}
