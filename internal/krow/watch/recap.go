package watch

import (
	"bytes"
	"context"
	"io"

	"krow/internal/archive"
	"krow/internal/krow/emit"
	"krow/internal/krow/model"
)

// The per-host summary, read out of the output while it is being captured.
//
// This is READY_2_PROD §1, and the shape it takes is the whole of why it is cheap. The bytes are
// already streaming through the archiver on their way to the day shard, so a parser that watches them
// go past costs one line scan and no second read — where parsing afterwards would mean either holding
// a 32 MiB capture in memory or decompressing the shard immediately after writing it.
//
// Nothing here knows that Ansible exists. Which runtime summarises per host, what its block starts
// with and how to read one of its lines are all model.HostResultHint, which is a runtime descriptor
// field. That is the catalog's rule applied one layer further out than usual: if the archiver had to
// know which runtime it was reading, a field was missing from the descriptor schema.

// RecapHints answers "how does this runtime summarise its output", or reports that it does not.
//
// A function rather than the catalog itself, so the watcher keeps no dependency on the loader and can
// be given anything in a test. Nil is a supported wiring and means no summary is ever parsed —
// exactly what an instance with no such runtime in its catalog gets, and what KubeCron would get.
type RecapHints func(runtime string) (model.HostResultHint, bool)

// PackageHints answers "how does this runtime's installer report what it installed".
//
// The counterpart to RecapHints, on the other container. Same wiring rule: a function, nil-safe, and
// the archiver learns nothing about ansible-galaxy from it.
type PackageHints func(runtime string) (string, bool)

// packageTee is recapTee on the init container that installs, rather than on the main one.
//
// Only that container, and only by name. Scanning the clone's output for installed packages would be
// looking where nothing can match, and scanning the main container would read a *playbook's* mention
// of a version as an installation — the difference between recording what happened and recording
// something that looked like it.
func packageTee(sections []archive.LogSectionReader, p *model.PackageParser) []archive.LogSectionReader {
	if p == nil {
		return sections
	}
	out := make([]archive.LogSectionReader, len(sections))
	copy(out, sections)
	for i := range out {
		if !out[i].IsInit || out[i].Container != emit.ContainerDeps {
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

// resolvedPackages converts the parser's output into archive rows. Nil when nothing matched, which is
// what a definition with no dependencies produces and what a failed install produces too — and the
// run page says so rather than showing an empty table as though it were a clean one.
func resolvedPackages(p *model.PackageParser) []archive.ResolvedPackage {
	found := p.Packages()
	if len(found) == 0 {
		return nil
	}
	out := make([]archive.ResolvedPackage, 0, len(found))
	for _, r := range found {
		out = append(out, archive.ResolvedPackage{Name: r.Name, Version: r.Version})
	}
	return out
}

// recapTee wraps the main container's sections so the parser sees the same bytes the shard does.
//
// Only the main container. An init container's output is a clone or a package install, and a recap
// cannot come from either — feeding them to the parser would be looking for a summary where the
// runtime never prints one, and the cost of that is a scan over the largest section of a bad day's
// output (a failed dependency install).
//
// The wrapping preserves laziness. The sink decides when to open each section and stops early on the
// size cap, so the reader is only created if the sink asks for it, and a capture that was truncated
// feeds the parser exactly the bytes that were kept. That last part is a real limit rather than an
// oversight: the recap is the *end* of the output, so a truncated capture is precisely the case where
// there may be no table to find. The archive already records LogStateTruncated, and no rows here says
// "nothing was read", which is the honest answer.
func recapTee(sections []archive.LogSectionReader, p *model.RecapParser) []archive.LogSectionReader {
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

// lineTap forwards bytes unchanged and offers each complete line to feed.
//
// Unchanged is the load-bearing word: what reaches the shard has to be byte-identical to what the
// process wrote, because the archive's promise is that a user can diff it against their own local run.
// So this reads, hands the caller exactly what it read, and keeps a private copy of the line being
// assembled.
//
// A line longer than bufio's limit is simply not offered to the parser — a recap line is short, and
// dropping a pathological one is better than buffering it. The bytes still reach the shard.
type lineTap struct {
	inner io.ReadCloser
	feed  func(string)
	// partial holds the tail of the last read that had no newline yet. Bounded, so a stream with no
	// newlines at all cannot grow this without limit.
	partial []byte
}

// maxTappedLine bounds the line buffer. Generous next to a recap line and small next to the 32 MiB
// capture cap: a process printing one 64 KiB line has not printed a summary.
const maxTappedLine = 64 << 10

func (t *lineTap) Read(p []byte) (int, error) {
	n, err := t.inner.Read(p)
	if n > 0 {
		t.scan(p[:n])
	}
	if err == io.EOF && len(t.partial) > 0 {
		// A final line with no trailing newline. Ansible always ends with one, but a truncated
		// capture may not — and the last line is exactly where a recap row would be.
		t.feed(string(t.partial))
		t.partial = nil
	}
	return n, err
}

// scan is hand-rolled rather than a bufio.Scanner for one reason: a Scanner consumes its reader, and
// this one has to hand every byte to the caller untouched.
func (t *lineTap) scan(b []byte) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if len(t.partial)+len(b) <= maxTappedLine {
				t.partial = append(t.partial, b...)
			} else {
				// Overlong: stop accumulating and resynchronise at the next newline.
				t.partial = t.partial[:0]
			}
			return
		}
		line := b[:i]
		if len(t.partial) > 0 {
			t.feed(string(append(t.partial, line...)))
			t.partial = t.partial[:0]
		} else {
			t.feed(string(line))
		}
		b = b[i+1:]
	}
}

func (t *lineTap) Close() error { return t.inner.Close() }

// hostResults converts the parser's output into archive rows.
func hostResults(p *model.RecapParser) []archive.HostResult {
	results := p.Results()
	if len(results) == 0 {
		// Nil and not an empty slice. The distinction is the feature: no rows means the runtime
		// printed no summary — a play killed by activeDeadlineSeconds, or a run that never reached
		// its last task — and the run page renders "—" rather than a table of zeros.
		return nil
	}
	out := make([]archive.HostResult, 0, len(results))
	for _, r := range results {
		out = append(out, archive.HostResult{
			Host: r.Host, OK: r.OK, Changed: r.Changed, Unreachable: r.Unreachable,
			Failed: r.Failed, Skipped: r.Skipped, Rescued: r.Rescued, Ignored: r.Ignored,
		})
	}
	return out
}
