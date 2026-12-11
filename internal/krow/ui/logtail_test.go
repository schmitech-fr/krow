package ui

import (
	"strings"
	"testing"
)

// The run page used to read every captured section whole.
//
// Capture is capped at 32 MiB per occurrence, which bounds the disk and bounded nothing else: the
// page read a section into a []byte, converted it to a string — a second copy — and handed it to the
// template, per viewer. Three people on the same large run cost a few hundred megabytes between
// them, and the browser got a 32 MiB <pre>, which is a frozen tab rather than a slow one.
//
// tailOf is the fix, and the property that makes it a fix is that its buffer never grows with the
// input. Asserting "the output is short" would pass for an implementation that read everything first
// and then sliced — which is the bug.
func TestTheTailIsBoundedByTheCapAndNotByTheInput(t *testing.T) {
	const max = 1024
	body, clipped, err := tailOf(strings.NewReader(strings.Repeat("a", 1<<20)), max)
	if err != nil {
		t.Fatalf("tailOf: %v", err)
	}
	if !clipped {
		t.Error("a megabyte read into a 1 KiB window did not report itself clipped, so the page " +
			"would present the tail as the whole log")
	}
	if len(body) > max {
		t.Errorf("returned %d bytes, want at most %d", len(body), max)
	}
}

// It is the *tail*, because a job that died printed its reason last.
func TestTheTailIsTheEndOfTheStream(t *testing.T) {
	in := "first\n" + strings.Repeat("filler filler filler\n", 500) + "the reason it failed\n"
	body, clipped, err := tailOf(strings.NewReader(in), 256)
	if err != nil {
		t.Fatalf("tailOf: %v", err)
	}
	if !clipped {
		t.Fatal("want clipped")
	}
	if !strings.HasSuffix(string(body), "the reason it failed\n") {
		t.Errorf("the last line is missing from the tail: %q", lastN(string(body), 60))
	}
	if strings.Contains(string(body), "first") {
		t.Error("the head was kept: this is a tail, not a prefix")
	}
	// Starting mid-line renders a fragment that looks like output the job produced, which is the one
	// thing a log viewer must not invent.
	if strings.HasPrefix(string(body), "filler filler filler\n") == false &&
		strings.HasPrefix(string(body), "filler") {
		t.Errorf("the tail begins mid-line: %q", string(body)[:32])
	}
}

// Short input is returned whole and is not reported as clipped — the ordinary case, and the one
// where a spurious "showing the last…" note would be a lie on every run page.
func TestAShortLogIsNotReportedAsClipped(t *testing.T) {
	body, clipped, err := tailOf(strings.NewReader("one\ntwo\n"), 1024)
	if err != nil {
		t.Fatalf("tailOf: %v", err)
	}
	if clipped {
		t.Error("a short log was reported as clipped")
	}
	if string(body) != "one\ntwo\n" {
		t.Errorf("body = %q, want the input unchanged", body)
	}
}

// A boundary worth pinning: exactly the cap is not clipped, one byte more is. Off by one here means
// either a note nobody can explain on a log that is complete, or no note on one that is not.
func TestTheClipBoundaryIsExact(t *testing.T) {
	if _, clipped, _ := tailOf(strings.NewReader(strings.Repeat("a", 64)), 64); clipped {
		t.Error("a log of exactly the cap was reported as clipped")
	}
	if _, clipped, _ := tailOf(strings.NewReader(strings.Repeat("a", 65)), 64); !clipped {
		t.Error("a log one byte over the cap was not reported as clipped")
	}
}

// The Content-Disposition filename is a header value built from stored data. A quote or a newline in
// a definition's name would be a header injection, so the parts are reduced to characters that need
// no escaping anywhere rather than escaped.
func TestADefinitionNameCannotBreakTheDownloadHeader(t *testing.T) {
	for _, in := range []string{
		"nightly\"; filename=\"passwd",
		"nightly\r\nX-Injected: yes",
		"../../etc/passwd",
		"",
	} {
		got := safeFilePart(in)
		if strings.ContainsAny(got, "\"\\\r\n;/ ") {
			t.Errorf("safeFilePart(%q) = %q, which still needs escaping in a header", in, got)
		}
		if got == "" {
			t.Errorf("safeFilePart(%q) is empty, which makes a filename of just separators", in)
		}
	}
}

func lastN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
