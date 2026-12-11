package watch

import (
	"context"
	"io"
	"strings"

	"krow/internal/archive"
	"krow/internal/krow/emit"
)

// The commit an occurrence actually checked out, read out of the clone container's output while
// it is being captured.
//
// Same shape and same reasoning as the recap and package parsers beside it: the bytes are already
// streaming through the archiver on their way to the day shard, so watching them go past costs one
// line scan and no second read.
//
// Why it is read from the output at all, rather than written by krow before the pod starts: for a
// source that follows a branch there is nothing to write. The commit is not known until git has
// resolved the ref, which happens inside the pod — and for a scheduled occurrence krow is not even
// running, because kube-controller-manager creates the Job from a template baked days earlier. The
// pod is the only component present at every occurrence, and an emitted job has no ServiceAccount
// token with which to annotate itself, so its output is the one channel out.

// revisionParser keeps the last commit the clone container reported.
//
// Last and not first, deliberately. Nothing prints this line twice today, but if something ever
// did — a retried init container, a script that clones twice — the honest answer is the state the
// working tree was left in, which is the last one.
type revisionParser struct {
	sha string
}

// Feed takes one line of the clone container's output.
func (p *revisionParser) Feed(line string) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), emit.MarkerRevision)
	if !ok {
		return
	}
	rest = strings.TrimSpace(rest)
	// Checked rather than trusted. This value is printed by a container running code the
	// definition's author chose, so it is not krow's own word — and a row in the archive that
	// says "the commit was <whatever a job echoed>" would be a claim the archive cannot stand
	// behind. Forty hex characters is what git prints and the only thing accepted.
	if len(rest) != 40 {
		return
	}
	for _, r := range rest {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return
		}
	}
	p.sha = strings.ToLower(rest)
}

// Revision is the commit, or "" when the clone printed nothing readable — which is the ordinary
// answer for a definition with no git source, and for one whose clone failed before it checked
// anything out.
func (p *revisionParser) Revision() string { return p.sha }

// revisionTee wraps the clone container's section so the parser sees the same bytes the shard does.
//
// Only that container, and only by name — the same discipline packageTee applies. Scanning the
// main container would read a job that happens to print a SHA as though it were the checkout, which
// is the difference between recording what happened and recording something that looked like it.
func revisionTee(sections []archive.LogSectionReader, p *revisionParser) []archive.LogSectionReader {
	if p == nil {
		return sections
	}
	out := make([]archive.LogSectionReader, len(sections))
	copy(out, sections)
	for i := range out {
		if !out[i].IsInit || out[i].Container != emit.ContainerClone {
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
