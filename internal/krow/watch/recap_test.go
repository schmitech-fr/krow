package watch

import (
	"context"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// READY_2_PROD §1: the per-host summary.
//
// The property that matters most here is the one that is easiest to get wrong in the pleasant
// direction: a run with no recap must produce *no rows*, not a table of zeros. Zeros would be a
// statement the log does not support, and it is the same rule the overview screen holds to — a figure
// that cannot be computed is never rendered as a number.

// ansibleHint mirrors catalog/ansible-2.21.yaml. Written out rather than loaded, for the reason the
// emitter's Ansible fixture is: the catalog is data an operator can change, and a test reading it
// would fail for edits rather than for regressions.
func ansibleHint() model.HostResultHint {
	return model.HostResultHint{
		StartPattern: `^PLAY RECAP`,
		LinePattern: `^(?P<host>[^\s:]+)\s*:\s+ok=(?P<ok>\d+)\s+changed=(?P<changed>\d+)` +
			`\s+unreachable=(?P<unreachable>\d+)\s+failed=(?P<failed>\d+)` +
			`(?:\s+skipped=(?P<skipped>\d+))?(?:\s+rescued=(?P<rescued>\d+))?(?:\s+ignored=(?P<ignored>\d+))?`,
	}
}

func ansibleHints(runtime string) (model.HostResultHint, bool) {
	if runtime == "ansible-2.21" {
		return ansibleHint(), true
	}
	return model.HostResultHint{}, false
}

const recapOutput = `PLAY [Converge] ************************

TASK [Gathering Facts] *****************
ok: [edge-01]
ok: [edge-02]

TASK [common : packages] ***************
changed: [edge-01]
fatal: [edge-03]: UNREACHABLE! => {"msg": "Connection timed out"}

PLAY RECAP *****************************
edge-01                    : ok=7    changed=2    unreachable=0    failed=0    skipped=1
edge-02                    : ok=7    changed=0    unreachable=0    failed=1
edge-03                    : ok=0    changed=0    unreachable=1    failed=0
`

func TestARecapBecomesOneRowPerHost(t *testing.T) {
	p, err := model.NewRecapParser(ansibleHint())
	if err != nil {
		t.Fatalf("compile the shipped hint: %v", err)
	}
	for line := range strings.SplitSeq(recapOutput, "\n") {
		p.Feed(line)
	}

	got := hostResults(p)
	if len(got) != 3 {
		t.Fatalf("read %d hosts, want 3: %+v", len(got), got)
	}
	// Order is the play's, not the alphabet's: the order hosts were acted on is information.
	if got[0].Host != "edge-01" || got[2].Host != "edge-03" {
		t.Errorf("hosts came back as %s, %s, %s; want the printed order",
			got[0].Host, got[1].Host, got[2].Host)
	}
	if got[0].OK != 7 || got[0].Changed != 2 || got[0].Skipped != 1 {
		t.Errorf("edge-01 = %+v, want ok=7 changed=2 skipped=1", got[0])
	}
	// The two failure kinds stay apart. They have different fixes, and a schema that folded them
	// together would make "3 failed" mean two different things.
	if got[1].Failed != 1 || got[1].Unreachable != 0 {
		t.Errorf("edge-02 = %+v, want failed=1 unreachable=0", got[1])
	}
	if got[2].Unreachable != 1 || got[2].Failed != 0 {
		t.Errorf("edge-03 = %+v, want unreachable=1 failed=0", got[2])
	}
	// The optional trailing groups are absent on two of the three lines and must read as zero rather
	// than as a parse failure that drops the row.
	if got[1].Skipped != 0 || got[1].Rescued != 0 {
		t.Errorf("edge-02 = %+v, want the absent counters at zero", got[1])
	}
}

// TestARecapThatDidNotPrintLeavesNoRow is the test READY_2_PROD names.
//
// A playbook killed by activeDeadlineSeconds stops mid-task and prints nothing at the bottom. No
// rows is the honest record of that, and the run page renders "—". Zeros would say "seven hosts,
// nothing changed, nothing failed", which is a claim about a run whose ending nobody saw.
func TestARecapThatDidNotPrintLeavesNoRow(t *testing.T) {
	p, err := model.NewRecapParser(ansibleHint())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	killed := "PLAY [Converge] ****\n\nTASK [Gathering Facts] ****\nok: [edge-01]\nok: [edge-02]\n"
	for line := range strings.SplitSeq(killed, "\n") {
		p.Feed(line)
	}
	if got := hostResults(p); got != nil {
		t.Errorf("a run with no recap produced %+v; it must produce nothing at all", got)
	}
}

// TestNothingIsReadBeforeTheBlockStarts: a task can print anything, including something that looks
// like a summary line. Only what follows the header counts.
func TestNothingIsReadBeforeTheBlockStarts(t *testing.T) {
	p, err := model.NewRecapParser(ansibleHint())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, line := range []string{
		`ok: [edge-01] => {"msg": "decoy                    : ok=99   changed=99   unreachable=0    failed=0"}`,
		`decoy                      : ok=99   changed=99   unreachable=0    failed=0`,
	} {
		p.Feed(line)
	}
	if got := hostResults(p); got != nil {
		t.Errorf("a line before PLAY RECAP was read as a summary: %+v", got)
	}
}

// TestTheOutputReachesTheShardUnchanged is the property the tee must not break.
//
// The archive's promise is that a user can diff a captured log against their own local run, so the
// bytes that reach the shard have to be exactly the bytes the process wrote — no line endings
// normalised, no trailing newline added, nothing dropped. The parser watches; it does not edit.
func TestTheOutputReachesTheShardUnchanged(t *testing.T) {
	p, err := model.NewRecapParser(ansibleHint())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	// Deliberately awkward: a very short final line with no newline, and a chunk boundary that will
	// split a recap line in half. The tap has to reassemble across reads.
	body := recapOutput + "no trailing newline"
	src := &chunkedReader{data: []byte(body), chunk: 7}
	sections := recapTee([]archive.LogSectionReader{{
		Container: "main",
		Open:      func(context.Context) (io.ReadCloser, error) { return src, nil },
	}}, p)

	rc, err := sections[0].Open(t.Context())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	read, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(read) != body {
		t.Errorf("the tee altered the stream.\n got %q\nwant %q", read, body)
	}
	if got := hostResults(p); len(got) != 3 {
		t.Errorf("reading in 7-byte chunks produced %d hosts, want 3 — the tap does not reassemble "+
			"lines across reads", len(got))
	}
}

// TestAnInitContainerIsNotScannedForASummary: a clone or a package install cannot contain a recap,
// and on a bad day the failed install is the largest section of the capture.
func TestAnInitContainerIsNotScannedForASummary(t *testing.T) {
	p, err := model.NewRecapParser(ansibleHint())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	sections := recapTee([]archive.LogSectionReader{
		{Container: "deps", IsInit: true, Open: openString(recapOutput)},
		{Container: "main", Open: openString("nothing here\n")},
	}, p)
	for _, s := range sections {
		rc, err := s.Open(t.Context())
		if err != nil {
			t.Fatalf("open %s: %v", s.Container, err)
		}
		if _, err := io.ReadAll(rc); err != nil {
			t.Fatalf("read %s: %v", s.Container, err)
		}
	}
	if got := hostResults(p); got != nil {
		t.Errorf("an init container's output was read as a summary: %+v", got)
	}
}

// TestTheSummaryIsArchivedAndDoesNotDecideTheOutcome ties the two ends together.
//
// The second half is the one worth holding: a play can fail on one host out of two hundred and exit
// non-zero, and it can print a clean recap and then fail in a handler. The phase is the pod's exit
// code, always.
func TestTheSummaryIsArchivedAndDoesNotDecideTheOutcome(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)
	a.Hints = ansibleHints

	pod := terminatedPod(func(p *corev1.Pod) {
		p.Annotations["krow.dev/runtime"] = "ansible-2.21"
	})
	ev := eventFor(t, pod, staticLogs{body: recapOutput})
	ev.Runtime = "ansible-2.21"

	if err := a.OnTerminated(t.Context(), ev); err != nil {
		t.Fatalf("archive: %v", err)
	}
	stored := arc.only(t)
	if len(stored.HostResults) != 3 {
		t.Fatalf("the archived row carries %d host results, want 3", len(stored.HostResults))
	}
	if stored.Phase != archive.PhaseSucceeded {
		t.Errorf("phase = %s; the recap must not change it — it comes from the exit code",
			stored.Phase)
	}
}

// TestARedeliveredRecapProducesTheSameTable.
//
// Delivery is at-least-once, and the archiver's whole retry mechanism is "do it again and let the
// upsert sort it out". The host rows key on (execution_id, host) for exactly this, and the guard here
// is against the shape of bug that would double the table rather than replace it.
func TestARedeliveredRecapProducesTheSameTable(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)
	a.Hints = ansibleHints

	pod := terminatedPod(func(p *corev1.Pod) {
		p.Annotations["krow.dev/runtime"] = "ansible-2.21"
	})
	deliver := func() {
		ev := eventFor(t, pod, staticLogs{body: recapOutput})
		ev.Runtime = "ansible-2.21"
		if err := a.OnTerminated(t.Context(), ev); err != nil {
			t.Fatalf("archive: %v", err)
		}
	}
	deliver()
	first := arc.only(t)
	// What the real store would answer on the second delivery: the row exists and its output is
	// accounted for. That is what makes the archiver skip capture — and therefore skip re-parsing.
	arc.existing[first.PodUID] = archive.Execution{LogState: archive.LogStateStored}
	deliver()

	if got := len(arc.only(t).HostResults); got != 3 {
		t.Errorf("after a redelivery the table has %d rows, want 3", got)
	}
	if arc.storeCount() != 1 {
		t.Errorf("the output was captured %d times; a redelivery must not re-stream it",
			arc.storeCount())
	}
}

// TestARuntimeWithNoHintIsArchivedExactlyAsBefore: most runtimes print no summary, and the parser
// must cost them nothing and change nothing.
func TestARuntimeWithNoHintIsArchivedExactlyAsBefore(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)
	a.Hints = ansibleHints

	pod := terminatedPod(func(p *corev1.Pod) {
		p.Annotations["krow.dev/runtime"] = "python-3.12"
	})
	ev := eventFor(t, pod, staticLogs{body: recapOutput})
	ev.Runtime = "python-3.12"
	if err := a.OnTerminated(t.Context(), ev); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if got := arc.only(t).HostResults; got != nil {
		t.Errorf("a runtime that declares no summary produced %+v", got)
	}
}

// ---------------------------------------------------------------------------

// only returns the single archived row, and fails if there is not exactly one. Named for the
// assertion it makes: every test here archives one pod, and two rows would mean the upsert key
// stopped being the pod UID.
func (f *fakeArchive) only(t *testing.T) archive.Execution {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.rows) != 1 {
		t.Fatalf("the archive holds %d rows, want exactly one", len(f.rows))
	}
	for _, e := range f.rows {
		return e
	}
	return archive.Execution{}
}

func openString(s string) func(context.Context) (io.ReadCloser, error) {
	return func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(s)), nil
	}
}

// chunkedReader hands out a few bytes at a time, so the tap is tested across read boundaries rather
// than against one convenient buffer.
type chunkedReader struct {
	data  []byte
	chunk int
	at    int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.at >= len(r.data) {
		return 0, io.EOF
	}
	n := min(min(r.chunk, len(p)), len(r.data)-r.at)
	copy(p, r.data[r.at:r.at+n])
	r.at += n
	return n, nil
}

func (r *chunkedReader) Close() error { return nil }
