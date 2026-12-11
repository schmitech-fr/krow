package sqlitearchive_test

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/archive/sqlitearchive"
)

// repeating yields its line for ever, so a 32 MiB log exists only as it is read.
type repeating []byte

func (r repeating) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		n += copy(p[n:], r)
	}
	return n, nil
}

// TestACaptureHoldsTheBlobNotTheOutput is PERF-10: a capture buffered the whole output, copied it and
// then compressed the copy, about 96 MiB allocated for a 32 MiB log, four captures at a time. Streamed
// through the encoder it allocates the compressed blob and the encoder's buffers. The bound is loose;
// the old path allocated more than three times it.
func TestACaptureHoldsTheBlobNotTheOutput(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC()
	e := execution("01BIG", "pod-big", now, archive.PhaseFailed)
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("put: %v", err)
	}
	line := repeating("runaway loop, iteration again and again\n")

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	bundle, err := s.Store(ctx, e.ID, now, []archive.LogSectionReader{{
		Container: "main",
		Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(line), nil
		},
	}})
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if !bundle.Truncated || bundle.SizeRaw != archive.MaxLogBytesPerExecution {
		t.Fatalf("raw %d, truncated %v; want the %d-byte cap reached", bundle.SizeRaw, bundle.Truncated,
			archive.MaxLogBytesPerExecution)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > archive.MaxLogBytesPerExecution/2 {
		t.Errorf("capturing a %d MiB log allocated %d MiB", archive.MaxLogBytesPerExecution>>20, allocated>>20)
	}

	if err := s.SetLogState(ctx, e.ID, archive.LogStateStored,
		bundle.SizeRaw, bundle.SizeStored, sqlitearchive.Day(now)); err != nil {
		t.Fatalf("set log state: %v", err)
	}
	rc, err := s.Open(ctx, e.ID, "main")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if int64(len(got)) != bundle.SizeRaw || !bytes.HasPrefix(got, line) || !bytes.HasSuffix(got[:len(got)-len(got)%len(line)], line) {
		t.Errorf("read back %d bytes, want %d of the repeated line", len(got), bundle.SizeRaw)
	}
}
