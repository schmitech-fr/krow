package sqlitearchive_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
)

func section(container string, r func() io.Reader) archive.LogSectionReader {
	return archive.LogSectionReader{Container: container, Open: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(r()), nil
	}}
}

func storeAndRead(t *testing.T, container string, sections ...archive.LogSectionReader) (archive.LogBundle, []byte) {
	t.Helper()
	s, now := newStore(t), time.Now().UTC()
	e := execution("01CUT", "pod-cut", now, archive.PhaseFailed)
	if err := s.Put(t.Context(), e); err != nil {
		t.Fatalf("put: %v", err)
	}
	b, err := s.Store(t.Context(), e.ID, now, sections)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if b.SizeRaw > archive.MaxLogBytesPerExecution {
		t.Errorf("stored %d bytes, over the cap", b.SizeRaw)
	}
	if err := s.SetLogState(t.Context(), e.ID, archive.LogStateTruncated, b.SizeRaw, b.SizeStored,
		now.Format("2006-01-02")); err != nil {
		t.Fatalf("set log state: %v", err)
	}
	rc, err := s.Open(t.Context(), e.ID, container)
	if err != nil {
		t.Fatalf("open %s: %v", container, err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %s: %v", container, err)
	}
	return b, got
}

// A failure is explained by its last lines, and only the head used to be kept.
func TestAnOversizedLogKeepsItsLastLines(t *testing.T) {
	b, got := storeAndRead(t, "main", section("main", func() io.Reader {
		return io.MultiReader(strings.NewReader("first line\n"),
			repeating("again and again\n").first(2*archive.MaxLogBytesPerExecution),
			strings.NewReader("\nfatal: the reason\n"))
	}))
	if !b.Truncated {
		t.Error("not marked truncated")
	}
	if !bytes.HasPrefix(got, []byte("first line\n")) || !bytes.HasSuffix(got, []byte("\nfatal: the reason\n")) {
		t.Errorf("head or tail lost: %q … %q", got[:20], got[len(got)-20:])
	}
	if n := bytes.Count(got, []byte("\n[krow: ")); n != 1 {
		t.Errorf("the cut is marked %d times, want once on a line of its own", n)
	}
}

// A runaway clone or install used to spend the whole cap, and the main container had no section.
func TestANoisyInitContainerLeavesTheMainOneItsOutput(t *testing.T) {
	noisy := section("install", func() io.Reader {
		return repeating("downloading\n").first(2 * archive.MaxLogBytesPerExecution)
	})
	b, got := storeAndRead(t, "main", noisy, section("main", func() io.Reader {
		return strings.NewReader("the job itself\n")
	}))
	if !b.Truncated || string(got) != "the job itself\n" {
		t.Errorf("truncated %v, main container read back as %q", b.Truncated, got)
	}
}

// Past the head and still under the cap, nothing is dropped and nothing is added.
func TestALogUnderTheCapIsStoredByteForByte(t *testing.T) {
	const size = archive.MaxLogBytesPerExecution - 1024
	read := func() io.Reader { return repeating("a line of output\n").first(size) }
	want, _ := io.ReadAll(read())
	b, got := storeAndRead(t, "main", section("main", read))
	if b.Truncated || !bytes.Equal(got, want) {
		t.Errorf("truncated %v, %d bytes read back, want the %d written", b.Truncated, len(got), len(want))
	}
}
