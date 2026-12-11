package ui

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Tests for the live stream's one hard property: **a line is delivered once.**
//
// The pod's log can only be read from the beginning — GetLogs with Follow starts at byte zero — and
// the handler re-follows in the ordinary course of a run: the kubelet closes the stream when the
// container exits, a beat before the pod object turns terminal, so a short job hits the re-follow on
// almost every run. Without a resume mark each re-follow replayed the whole log, and a ten-line job
// showed its output twice. That is the bug these tests exist to keep dead.

// Body carries the stream's content so each Follow call can mint a fresh reader.
type scripted struct {
	Stream port.LiveStream
	Body   string
}

func liveServer(t *testing.T, live port.LiveLogs) (*Server, string) {
	t.Helper()
	st := scopedStore(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace = "streamed", "krow-jobs"
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// The Job's owner label, which is what the stream and the page decide access by.
	if seq, ok := live.(*scriptedLiveSeq); ok && seq.owner == "" {
		seq.owner = created.UID
	}
	return &Server{
		Logger:           slog.New(slog.DiscardHandler),
		Defs:             st,
		Live:             live,
		DefaultNamespace: "krow-jobs",
	}, created.UID
}

func streamRequest(t *testing.T, s *Server, id, lastEventID string) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/executions/the-job/stream", nil)
	r.SetPathValue("ref", "the-job")
	if lastEventID != "" {
		r.Header.Set("Last-Event-ID", lastEventID)
	}
	w := httptest.NewRecorder()
	s.liveRun(w, r)
	return w.Body.String()
}

func dataLines(body string) []string {
	var out []string
	var event string
	for l := range strings.SplitSeq(body, "\n") {
		if after, ok := strings.CutPrefix(l, "event: "); ok {
			event = after
		}
		if strings.HasPrefix(l, "data: ") && event == "line" {
			out = append(out, strings.TrimPrefix(l, "data: "))
		}
	}
	return out
}

// TestAReFollowResumesInsteadOfReplaying is the user-visible bug, replayed exactly.
//
// Follow #1 streams the whole log and ends; Follow #2 says the pod is not terminal yet (the beat
// between the kubelet closing the stream and the pod object turning Succeeded); Follow #3 streams
// the same log from byte zero — because that is the only place a pod log can be read from — plus one
// line that arrived in between; Follow #4 is terminal. The viewer must read four lines, once each.
func TestAReFollowResumesInsteadOfReplaying(t *testing.T) {
	first := "one\ntwo\nthree\n"
	again := "one\ntwo\nthree\nfour\n"
	live := &scriptedLiveSeq{seq: []scripted{
		{Stream: port.LiveStream{Pod: "p-1"}, Body: first},
		{Stream: port.LiveStream{Pod: "p-1", Done: false}},
		{Stream: port.LiveStream{Pod: "p-1"}, Body: again},
		{Stream: port.LiveStream{Pod: "p-1", Done: true}},
	}}
	s, id := liveServer(t, live)

	body := streamRequest(t, s, id, "")
	got := dataLines(body)
	want := []string{"one", "two", "three", "four"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("lines delivered = %v, want %v exactly once each — a re-follow replayed the log", got, want)
	}
	if !strings.Contains(body, "event: done") {
		t.Error("the stream did not tell the client it finished, so the browser would reconnect for ever")
	}
	// The resume mark went out with the lines, so a dropped connection can come back and skip them.
	if !strings.Contains(body, "id: 4@p-1") {
		t.Errorf("the last line does not carry its resume id; body:\n%s", body)
	}
}

// TestAReconnectWithALastEventIDSkipsWhatItAlreadySaw: the browser half of the same property.
// EventSource reconnects by itself and presents the last id — the server must treat it as a mark,
// not start over.
func TestAReconnectWithALastEventIDSkipsWhatItAlreadySaw(t *testing.T) {
	live := &scriptedLiveSeq{seq: []scripted{
		{Stream: port.LiveStream{Pod: "p-1"}, Body: "one\ntwo\nthree\nfour\n"},
		{Stream: port.LiveStream{Pod: "p-1", Done: true}},
	}}
	s, id := liveServer(t, live)

	got := dataLines(streamRequest(t, s, id, "2@p-1"))
	want := []string{"three", "four"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("after Last-Event-ID 2@p-1, lines = %v, want %v", got, want)
	}
}

// TestAMarkFromAnotherPodIsDiscarded: a retry is a new pod with fresh output, and a mark carried
// across attempts would silently swallow the new attempt's first lines — which is worse than a
// duplicate, because nothing shows that anything is missing.
func TestAMarkFromAnotherPodIsDiscarded(t *testing.T) {
	live := &scriptedLiveSeq{seq: []scripted{
		{Stream: port.LiveStream{Pod: "p-2"}, Body: "fresh-one\nfresh-two\n"},
		{Stream: port.LiveStream{Pod: "p-2", Done: true}},
	}}
	s, id := liveServer(t, live)

	got := dataLines(streamRequest(t, s, id, "2@p-1"))
	want := []string{"fresh-one", "fresh-two"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("a mark from pod p-1 was applied to pod p-2's output: %v, want %v", got, want)
	}
}

// TestTheStopButtonIsNotOfferedOverAFinishedRun.
//
// The live URL is bookmarkable and a reload of a completed run is an ordinary thing to do, so the
// role gate alone is not enough: it would render Stop over a run that ended an hour ago, and the
// button would then disappear a second later when the stream sends `done`. A control that flickers
// is one people stop trusting, and one that stays is a click that does nothing.
//
// The client half — removing it when the run ends *while* somebody watches — is in live.js, on the
// `done` event and deliberately not on a transport drop, where the run is still going.
func TestTheStopButtonIsNotOfferedOverAFinishedRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		done bool
		want bool
	}{
		{name: "still running", done: false, want: true},
		{name: "already finished", done: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := &scriptedLiveSeq{seq: []scripted{
				{Stream: port.LiveStream{Pod: "p-1", Done: tc.done}},
			}}
			s, id := liveServer(t, live)

			_ = id
			w := httptest.NewRecorder()
			s.liveExecution(w, httptest.NewRequest(http.MethodGet, "/executions/the-job", nil), "the-job")
			body := w.Body.String()

			if got := strings.Contains(body, `id="live-cancel"`); got != tc.want {
				t.Errorf("stop button rendered = %v, want %v for a run with Done=%v",
					got, tc.want, tc.done)
			}
		})
	}
}

// A run whose Job cannot be read is not shown. It used to fail open — render the page and offer Stop —
// when the page took the definition from the URL. The Job is the address now and its label is the only
// thing that says whose output this is, so a Job that cannot be read has no owner to check the reader
// against, and showing it would be showing a run to somebody who may not see it.
func TestARunWhoseJobCannotBeReadIsNotShown(t *testing.T) {
	s, _ := liveServer(t, refusingLive{})
	w := httptest.NewRecorder()
	s.liveExecution(w, httptest.NewRequest(http.MethodGet, "/executions/the-job", nil), "the-job")
	if w.Code == http.StatusOK || strings.Contains(w.Body.String(), `id="live-cancel"`) {
		t.Errorf("a run with no readable owner rendered (%d)", w.Code)
	}
}

// The owner is the Job's label, and only that: a Job of a definition the reader cannot see, or one krow
// did not emit, streams nothing and has no page — whatever name the request uses.
func TestALiveRunIsReadableOnlyThroughItsJobsOwner(t *testing.T) {
	for _, owner := range []string{"", "someone-elses-definition"} {
		live := &scriptedLiveSeq{owner: owner, seq: []scripted{
			{Stream: port.LiveStream{Pod: "p-1", DefinitionID: owner}, Body: "secret output\n"},
			{Stream: port.LiveStream{Pod: "p-1", Done: true, DefinitionID: owner}},
		}}
		live.fixed = true
		s, _ := liveServer(t, live)
		if body := streamRequest(t, s, "", ""); strings.Contains(body, "secret output") {
			t.Errorf("owner %q: the stream sent another definition's output", owner)
		}
		w := httptest.NewRecorder()
		s.liveExecution(w, httptest.NewRequest(http.MethodGet, "/executions/the-job", nil), "the-job")
		if w.Code != http.StatusNotFound {
			t.Errorf("owner %q: the page = %d, want 404", owner, w.Code)
		}
	}
}

type refusingLive struct{}

func (refusingLive) Follow(context.Context, string, string) (port.LiveStream, error) {
	return port.LiveStream{}, errors.New("no pod yet")
}

// scriptedLiveSeq plays each result once, minting a fresh reader per call.
type scriptedLiveSeq struct {
	calls int
	seq   []scripted
	// owner is the definition the Job's label names, stamped on every result; fixed keeps the owner the
	// script set, empty included, rather than defaulting it to the test's definition.
	owner string
	fixed bool
}

func (l *scriptedLiveSeq) Follow(context.Context, string, string) (port.LiveStream, error) {
	r := l.seq[min(l.calls, len(l.seq)-1)]
	l.calls++
	out := r.Stream
	if !l.fixed {
		out.DefinitionID = l.owner
	}
	if r.Body != "" {
		out.Output = io.NopCloser(strings.NewReader(r.Body))
	}
	return out, nil
}

// A line longer than the reader's buffer must be split, never retried.
//
// This is the shape of a real hang. bufio.Scanner returns ErrTooLong past its maximum token, the
// loop could not tell that from a dropped connection, and so it did what it does for a drop: waited,
// re-followed the pod from byte zero, skipped the lines already sent, reached the same oversized
// line and failed again — for ever, re-reading the whole log from the apiserver every two seconds
// and holding one of the eight stream slots until somebody closed the tab. One `kubectl get -o json`
// in a job's output is enough.
//
// The scripted fake plays each Follow once and then runs out, so a retry loop shows up here as a
// stream that never reaches "done" rather than as a hanging test.
func TestAnOverlongLineIsSplitRatherThanRetriedForEver(t *testing.T) {
	huge := strings.Repeat("x", maxLiveLine+4096)
	live := &scriptedLiveSeq{seq: []scripted{
		{Stream: port.LiveStream{Pod: "p-1"}, Body: "before\n" + huge + "\nafter\n"},
		{Stream: port.LiveStream{Pod: "p-1", Done: true}},
	}}
	s, id := liveServer(t, live)

	body := streamRequest(t, s, id, "")
	if !strings.Contains(body, "event: done") {
		t.Fatalf("the stream never finished: an overlong line put the handler back in the retry "+
			"path instead of being split. body starts:\n%.400s", body)
	}
	if strings.Contains(body, "reconnecting") {
		t.Error("an overlong line was reported as a dropped connection; it is not retryable and a " +
			"retry re-reads the whole log from byte zero every two seconds")
	}
	got := dataLines(body)
	// before, the line in two pieces, after — and nothing lost on either side of the long one.
	if len(got) != 4 {
		t.Fatalf("want 4 events (before, two pieces, after), got %d: %v", len(got), summarise(got))
	}
	if got[0] != "before" || got[3] != "after" {
		t.Errorf("the lines around the long one were lost: %v", summarise(got))
	}
	if len(got[1]) != maxLiveLine || len(got[2]) != 4096 {
		t.Errorf("the split is not at the cap: pieces are %d and %d bytes, want %d and %d",
			len(got[1]), len(got[2]), maxLiveLine, 4096)
	}
}

// The split has to be deterministic, or the resume mark stops meaning anything: a re-follow re-reads
// from byte zero and skips N events, so if the same bytes split into a different number of pieces
// the viewer silently loses output or sees it twice.
func TestTheSplitIsStableAcrossAReFollow(t *testing.T) {
	huge := strings.Repeat("y", maxLiveLine+10)
	body := "one\n" + huge + "\n"
	live := &scriptedLiveSeq{seq: []scripted{
		{Stream: port.LiveStream{Pod: "p-1"}, Body: body},
		{Stream: port.LiveStream{Pod: "p-1", Done: false}},
		{Stream: port.LiveStream{Pod: "p-1"}, Body: body + "last\n"},
		{Stream: port.LiveStream{Pod: "p-1", Done: true}},
	}}
	s, id := liveServer(t, live)

	got := dataLines(streamRequest(t, s, id, ""))
	if len(got) != 4 {
		t.Fatalf("want one, two pieces, last — got %d events: %v", len(got), summarise(got))
	}
	if got[3] != "last" {
		t.Errorf("the re-follow did not resume where it stopped: last event is %q", summarise(got)[3])
	}
}

// summarise keeps a failure message readable when the events are megabytes long.
func summarise(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		if len(l) > 24 {
			out[i] = l[:12] + "…(" + strconv.Itoa(len(l)) + " bytes)"
			continue
		}
		out[i] = l
	}
	return out
}
