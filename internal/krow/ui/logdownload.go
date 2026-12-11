package ui

import (
	"io"
	"net/http"
	"strings"

	"krow/internal/archive"
)

// rawLog streams one container's captured output, whole, as a file.
//
// It exists because the run page shows only the tail — see maxRenderedLogBytes — and a page that
// hides part of the evidence has to say where the rest is. Without this route the answer would be
// "connect to the volume", which is not an answer.
//
// Streamed rather than read: io.Copy moves the section through a 32 KiB buffer, so a 32 MiB log
// costs 32 KiB of krow's memory however many people are downloading it. That is the whole reason
// this is a separate route instead of a bigger cap on the page.
func (s *Server) rawLog(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	e, err := s.Arc.Get(ctx, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The same check the run page makes, and it is not optional here: a job can print its own
	// mounted credential, krow archives what a job prints, and this hands the bytes over verbatim.
	// Not found rather than forbidden, like every other out-of-scope read.
	if !s.mayReadExecution(r, e) {
		http.Error(w, "No such run.", http.StatusNotFound)
		return
	}
	switch e.LogState {
	case archive.LogStateStored, archive.LogStateTruncated:
	default:
		http.Error(w, "This run has no stored output.", http.StatusNotFound)
		return
	}

	container := r.PathValue("container")
	bundle, err := s.Logs.Bundle(ctx, e.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Checked against the bundle rather than passed straight through, so the container name is one
	// of the names this run actually has. The archive keys on it, and a path parameter that reaches
	// storage unvalidated is the shape of mistake worth never making.
	known := false
	for _, sec := range bundle.Sections {
		if sec.Container == container {
			known = true
			break
		}
	}
	if !known {
		http.Error(w, "No such container in this run.", http.StatusNotFound)
		return
	}

	rc, err := s.Logs.Open(ctx, e.ID, container)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer rc.Close()

	// text/plain and not the browser's guess. The content is whatever a job printed, so it must
	// never be interpreted: nosniff stops a log that happens to begin with "<html" from being
	// rendered, and the attachment disposition means a click downloads rather than navigates.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+logFilename(e, container)+"\"")
	// No Content-Length: the stored length is the compressed shard's slice, not the uncompressed
	// stream, and a wrong one is worse than none — the client would truncate or hang waiting.
	if _, err := io.Copy(w, rc); err != nil {
		// The response is long gone by now; there is nothing to report to the client and the only
		// useful record is here.
		s.Logger.Warn("raw log download ended early", "execution", e.ID, "container", container, "err", err)
	}
}

// logFilename names the download after the run rather than after the container alone, because three
// downloads from three runs otherwise land in a downloads folder as "main.log", "main (1).log" and
// "main (2).log" with nothing to tell them apart.
func logFilename(e archive.Execution, container string) string {
	name := e.SourceName
	if name == "" {
		name = e.WorkloadName
	}
	return safeFilePart(name) + "-" + safeFilePart(e.ID) + "-" + safeFilePart(container) + ".log"
}

// safeFilePart keeps the header to characters that need no quoting or escaping anywhere.
//
// A Content-Disposition filename is a header value built from stored data, and a quote or a newline
// in it is a header injection. Rather than escape, this drops: a definition named oddly gets a
// slightly duller filename, which is the right trade for a header nobody can break.
func safeFilePart(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "log"
	}
	if len(out) > 60 {
		out = out[:60]
	}
	return out
}
