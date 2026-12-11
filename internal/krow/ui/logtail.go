package ui

import (
	"bytes"
	"io"
)

// How much of a captured log the run page renders, and why it is not all of it.
//
// Capture is capped at 32 MiB per occurrence (archive.MaxLogBytesPerExecution), which bounds the
// disk. It did not bound this page: every section was read whole into a []byte, converted to a
// string — a second copy — and handed to the template. Three people opening the same large run cost
// a few hundred megabytes of resident memory between them, and the browser at the other end got a
// 32 MiB <pre>, which is a frozen tab rather than a slow one.
//
// So the page shows the tail and says so, and the whole section is one click away as a download.
// The tail rather than the head because that is where a failure is: a job that died printed its
// reason last, and a reader who wants the beginning of a 32 MiB log wants a file and a pager, not a
// scrollbar.
const maxRenderedLogBytes = 2 << 20

// tailOf reads r to the end and returns at most max bytes from the end of it.
//
// Bounded memory, which is the point: the buffer never exceeds 2*max, and the whole stream is read
// only because a zstd shard cannot be seeked backwards — there is nothing to skip to. Reading and
// discarding is cheap; holding is what was expensive.
//
// The returned flag says whether anything was dropped, so the page can state it rather than present
// a partial log as a whole one. A log that is silently missing its first half is worse than no log:
// it is evidence of something that did not happen.
func tailOf(r io.Reader, max int) (body []byte, truncated bool, err error) {
	if max <= 0 {
		return nil, false, nil
	}
	buf := make([]byte, 0, max+1)
	chunk := make([]byte, 32*1024)
	for {
		n, readErr := r.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			// Compact when the buffer has grown to twice the cap: copy the last max bytes to the
			// front and keep going. Amortised one copy per max bytes read, and the allocation never
			// grows past 2*max however long the stream is.
			if len(buf) > 2*max {
				keep := buf[len(buf)-max:]
				copy(buf, keep)
				buf = buf[:max]
				truncated = true
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, false, readErr
		}
	}
	if len(buf) > max {
		buf = buf[len(buf)-max:]
		truncated = true
	}
	if truncated {
		// Start at a line boundary. Beginning mid-line renders a fragment that looks like output the
		// job produced, which is the one thing a log viewer must not invent.
		if nl := bytes.IndexByte(buf, '\n'); nl >= 0 && nl+1 < len(buf) {
			buf = buf[nl+1:]
		}
	}
	return buf, truncated, nil
}
