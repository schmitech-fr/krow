package ui

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"krow/internal/krow/auth"
	"krow/internal/krow/port"
)

// The live view of a run in progress, as server-sent events.
//
// **Why SSE and not a websocket.** The traffic is one-directional — the server has output, the browser has
// nothing to say — and SSE is that shape in plain HTTP: no upgrade, no framing, no library, and it survives
// a proxy that only speaks HTTP/1.1. A websocket would buy bidirectionality nobody needs and cost a
// dependency this product does not have.
//
// **Why it does not put the product on the critical path.** Nothing here writes, nothing is remembered, and
// no goroutine outlives the request. Close the tab and the stream ends; kill krow and the pod finishes
// anyway. A live view is a window, and the rule it must not break is that the window is not load-bearing.
//
// **Why it is bounded.** Each viewer holds an open request *and* an open log stream to the apiserver for as
// long as they watch. That is a resource an authenticated author can multiply by opening tabs, so the number
// of concurrent streams is capped and the refusal is explicit — the same reasoning as the unkeyed gate in
// front of password hashing, and for the same reason a keyed limit would not do: the cost is total, not
// per-caller.

// maxLiveStreams is how many runs may be followed at once across the whole instance.
//
// Small on purpose. Following a run is something a person does for a minute after pressing Run, not a
// dashboard left open on a wall — and a low ceiling that refuses clearly beats a high one that degrades the
// apiserver for everybody. A refused viewer is told to reload, which is a working answer.
const maxLiveStreams = 8

// liveHeartbeat keeps the connection alive through anything that times out an idle one.
//
// A job can print nothing for minutes and still be working. Proxies and browsers close a silent connection,
// so a comment frame goes out on this interval — it is not data, and an SSE client ignores it by definition.
const liveHeartbeat = 20 * time.Second

// livePoll is how often a not-yet-started pod is re-checked.
//
// This is a poll and it is worth being honest about that: there is no watch here, because a watch would mean
// an informer and a cache for a screen one person is looking at. The poll lives and dies with the request.
const livePoll = 2 * time.Second

// maxLiveLine is the longest single line the pane will render before splitting one.
//
// A limit is needed because the reader has to put the line somewhere, and the value is a display
// decision rather than a safety one: nobody reads a megabyte on one line, and the archive keeps the
// output whole. What matters is that exceeding it splits rather than fails — see the reader below
// for the loop that cost.
const maxLiveLine = 1 << 20

// liveRun streams the output of the run a launch just created.
//
// The job name comes from the query string because at launch time there is no archive row to key on: the
// watcher writes that when the pod terminates, which is precisely when this view stops being needed. So the
// identity of a run-in-progress is the Job's name, which is what Applier.Launch returns.
func (s *Server) liveRun(w http.ResponseWriter, r *http.Request) {
	job := r.PathValue("ref")
	if s.Live == nil {
		http.Error(w, "This instance cannot follow a run: no cluster is attached.", http.StatusNotImplemented)
		return
	}
	// Who may read this run is decided by the definition the Job's own label names, and nothing the
	// request says — checked on every follow in the loop below, before a line is sent. The same check the
	// log viewer makes, for the same reason: a job can print its own mounted credential and this streams
	// whatever it prints.
	//
	// It used to be the definition in the URL, with the Job named in the query — and nothing tied the two
	// together, so a reader of one job could follow any other Job in the namespace by naming it. The Job is
	// the address now, and its label is the owner.
	if !s.liveGate().Enter() {
		// Explicit, with the number, because "try again" without a reason reads as a bug. 503 rather than
		// 429: it is capacity and not the caller's rate.
		http.Error(w, fmt.Sprintf("Too many runs are being followed at once (%d). Close another live view "+
			"or reload in a moment — the run itself is unaffected.", maxLiveStreams),
			http.StatusServiceUnavailable)
		return
	}
	defer s.liveGate().Leave()

	flusher, ok := w.(http.Flusher)
	if !ok {
		// Without flushing, SSE is a response that arrives all at once at the end — which is worse than
		// not offering it, because it looks like it is working.
		http.Error(w, "This server cannot stream.", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	// Named for the one proxy behaviour that silently breaks SSE by buffering it.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx := r.Context()
	send := func(event, data, eventID string) bool {
		// One data: line per line of output. A payload containing a newline would otherwise be read as
		// two events, and a log line is exactly the kind of thing that contains one.
		var b strings.Builder
		if event != "" {
			b.WriteString("event: " + event + "\n")
		}
		if eventID != "" {
			b.WriteString("id: " + eventID + "\n")
		}
		for line := range strings.SplitSeq(data, "\n") {
			b.WriteString("data: " + line + "\n")
		}
		b.WriteString("\n")
		if _, err := w.Write([]byte(b.String())); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// Where this viewer already is in the output, because **the pod's log can only be read from the
	// beginning**: GetLogs with Follow starts at byte zero every time, and this handler re-follows —
	// after the kubelet closes the stream at container exit but before the pod object turns terminal
	// (a beat that a short job hits almost every run), and after a dropped apiserver connection. Every
	// one of those re-follows used to replay the whole log into the pane, so a ten-line job showed
	// twenty lines. The count is what turns a replay into a resume: lines below the mark are skipped,
	// lines above it are new.
	//
	// The same mark rides out to the browser as the SSE event id, in the form "N@pod". An EventSource
	// reconnects by itself after a transport drop and presents the last id it saw as Last-Event-ID —
	// so a reconnect resumes exactly where the old connection stopped, with no client code at all.
	// The pod name is in the id because the count is only meaningful against the same pod: a retry is
	// a new pod with fresh output, and a mark carried across attempts would swallow its first lines.
	sent := 0
	pod := ""
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		if at := strings.LastIndex(last, "@"); at > 0 {
			if n, err := strconv.Atoi(last[:at]); err == nil && n > 0 {
				sent, pod = n, last[at+1:]
			}
		}
	}

	// A comment frame on an interval, so a job that prints nothing for minutes does not have its
	// connection closed by a proxy that thinks it is idle. Not data: an SSE client ignores a line starting
	// with a colon by definition.
	heartbeat := time.NewTicker(liveHeartbeat)
	defer heartbeat.Stop()
	beat := func() bool {
		if _, err := fmt.Fprint(w, ":keep-alive\n\n"); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	for {
		if ctx.Err() != nil {
			return
		}
		stream, err := s.Live.Follow(ctx, s.DefaultNamespace, job)
		if err != nil {
			s.Logger.Warn("live follow failed", "job", job, "err", err)
			send("error", err.Error(), "")
			return
		}
		// Every follow, not only the first: the stream re-follows for as long as the run lasts, and a
		// Job deleted and recreated under the same name by somebody else is a different owner.
		if stream.DefinitionID == "" || !s.mayReadDefinition(r, stream.DefinitionID) {
			if stream.Output != nil {
				stream.Output.Close()
			}
			send("error", "No such run.", "")
			return
		}
		if stream.Pod != "" && stream.Pod != pod {
			// A different pod is a different output — a retry attempt, or a resume mark from a pod that
			// is gone. The mark belongs to the old one and skipping fresh lines by it would silently eat
			// the start of the new attempt, so it resets.
			if pod != "" {
				sent = 0
			}
			pod = stream.Pod
		}
		if stream.Output == nil {
			// Not started. Report the status and look again — a poll rather than a watch, because a watch
			// for one browser is an informer nobody asked for.
			if !send("status", statusOrDefault(stream), "") {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(livePoll):
			}
			continue
		}

		if stream.Pod != "" {
			send("status", "following "+stream.Pod, "")
		}
		// Read to the end of the pod's output.
		//
		// The scan runs in a goroutine and the lines come back on a channel, so that **every write to the
		// ResponseWriter happens in this one loop**. A heartbeat written from a second goroutine would be a
		// data race on the writer, and the reason it needs one at all is that Scan blocks: a job printing
		// nothing for two minutes would otherwise have no way to keep the connection open.
		//
		// Line by line rather than in chunks, because the client appends whole lines and a chunk boundary
		// in the middle of one renders half a line and then corrects itself.
		lines := make(chan string, 64)
		errs := make(chan error, 1)
		go func() {
			defer close(lines)
			// bufio.Reader.ReadLine rather than bufio.Scanner, and the difference is a bug rather than
			// a preference.
			//
			// A Scanner has a maximum token length and returns bufio.ErrTooLong past it. This loop
			// could not tell that apart from a dropped connection, so it did what it does for a drop:
			// waited two seconds, re-followed the pod from byte zero, skipped the lines already sent,
			// reached the same oversized line and failed again — for ever, re-reading the whole log
			// from the apiserver every two seconds and holding one of the eight stream slots until
			// somebody closed the tab. One `kubectl get -o json` piped into a job's output is enough
			// to trigger it.
			//
			// ReadLine has no such limit: it reports a line longer than its buffer by returning
			// isPrefix, and the caller decides. Here the decision is to emit it in pieces of at most
			// maxLiveLine — the pane is not the place to read a two-megabyte line anyway, and the
			// archive has it whole.
			rd := bufio.NewReaderSize(stream.Output, 64*1024)
			var acc []byte
			emit := func() bool {
				select {
				case lines <- string(acc):
					acc = acc[:0]
					return true
				case <-ctx.Done():
					return false
				}
			}
			for {
				chunk, isPrefix, err := rd.ReadLine()
				// Copied, never retained: ReadLine's slice is only valid until the next read. The
				// append past maxLiveLine is dropped rather than buffered, so one enormous line cannot
				// cost more than one piece of memory at a time.
				if room := maxLiveLine - len(acc); room > 0 && len(chunk) > 0 {
					acc = append(acc, chunk[:min(room, len(chunk))]...)
				}
				switch {
				case err != nil:
					if len(acc) > 0 && !emit() {
						return
					}
					// io.EOF is the ordinary end of a pod's output and not a fault. Anything else is a
					// transport problem, which the caller retries.
					if err != io.EOF {
						errs <- err
					}
					return
				case isPrefix && len(acc) < maxLiveLine:
					// More of this line is coming and there is still room for it.
				default:
					// A complete line, or a piece at the cap. Both go out as one event, which keeps the
					// resume mark meaningful: the split is at a fixed byte count, so a re-follow that
					// re-reads from zero splits at exactly the same places and skips exactly as many.
					if !emit() {
						return
					}
				}
			}
		}()

		// This stream starts at the beginning of the pod's log whatever has already been shown, so the
		// first `sent` lines of it are ones the viewer has: skipped, not re-sent.
		skip := sent

		var readErr error
		open := true
		for open {
			select {
			case <-ctx.Done():
				stream.Output.Close()
				return
			case <-heartbeat.C:
				if !beat() {
					stream.Output.Close()
					return
				}
			case line, ok := <-lines:
				if !ok {
					open = false
					// Drain the error the reader may have left, without blocking if it did not.
					select {
					case readErr = <-errs:
					default:
					}
					break
				}
				if skip > 0 {
					skip--
					continue
				}
				sent++
				if !send("line", line, fmt.Sprintf("%d@%s", sent, pod)) {
					stream.Output.Close()
					return
				}
			}
		}
		stream.Output.Close()

		if readErr != nil && ctx.Err() == nil {
			// The stream ended before the pod did — a restart, or the apiserver dropping a long
			// connection. Reported and retried, because the run is still going.
			send("status", "reconnecting to the pod's output", "")
			select {
			case <-ctx.Done():
				return
			case <-time.After(livePoll):
			}
			continue
		}

		// Output ended. Whether that is the end of the run is the pod's phase, asked once more rather than
		// assumed: a log stream also ends when a container restarts.
		final, err := s.Live.Follow(ctx, s.DefaultNamespace, job)
		if err == nil && !final.Done {
			select {
			case <-ctx.Done():
				return
			case <-time.After(livePoll):
			}
			continue
		}
		// Done. The archive takes over from here, and the client is told so it stops rather than
		// reconnecting to a pod the TTL controller is about to delete.
		send("done", "the run has finished; its record and logs are in the archive", "")
		return
	}
}

// statusOrDefault never sends an empty status: a blank line in a live pane reads as a hang.
func statusOrDefault(s port.LiveStream) string {
	if s.Status != "" {
		return s.Status
	}
	if s.Pod != "" {
		return "waiting for " + s.Pod + " to produce output"
	}
	return "waiting"
}

// liveGate is the instance-wide cap, built on first use.
//
// Lazily rather than in a constructor because ui.Server is a struct literal the composition root fills in
// field by field, and a limiter that only exists when somebody remembered to call New is a limiter that will
// one day be nil. sync.Once rather than a plain nil check: two simultaneous first viewers would otherwise
// build two gates and each get the full quota.
func (s *Server) liveGate() *auth.Gate {
	s.liveOnce.Do(func() {
		if s.liveStreams == nil {
			s.liveStreams = auth.NewGate(maxLiveStreams)
		}
	})
	return s.liveStreams
}

// livePage renders the shell the stream fills in.
//
// A separate route from the stream so that a reload re-enters the page rather than the stream, and so the
// URL is something a person can bookmark while a job runs. The page carries no output of its own: with
// JavaScript blocked it shows a link to the definition, which is where the archived run appears once the
// watcher has seen the pod terminate. That is the honest fallback — a live view is the one feature here that
// cannot degrade to working, so it degrades to *saying so*.
// liveOwner resolves the definition a running Job belongs to and checks the reader may read it. A Job
// krow did not emit, or one of a definition the reader cannot see, is not found — the same answer an
// out-of-scope archived run gets, and for the same reason: "forbidden" confirms that it exists.
func (s *Server) liveOwner(w http.ResponseWriter, r *http.Request, job string) (port.LiveStream, bool) {
	stream, err := s.Live.Follow(r.Context(), s.DefaultNamespace, job)
	if stream.Output != nil {
		stream.Output.Close()
	}
	if err != nil {
		s.fail(w, r, err)
		return port.LiveStream{}, false
	}
	if stream.DefinitionID == "" || !s.mayReadDefinition(r, stream.DefinitionID) {
		http.Error(w, "No such run.", http.StatusNotFound)
		return port.LiveStream{}, false
	}
	return stream, true
}

// liveExecution is a run's page while it has no archive row yet: from launch until the watcher records
// its end. Rendered from the Kubernetes Job and nothing stored — the archive row does not exist, and
// nothing about a running Job is worth a row of its own.
func (s *Server) liveExecution(w http.ResponseWriter, r *http.Request, job string) {
	stream, ok := s.liveOwner(w, r, job)
	if !ok {
		return
	}
	d, err := s.Defs.Get(r.Context(), stream.DefinitionID, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The role, and the run still being in flight. The role gate alone renders Stop over a run that
	// finished a minute ago — the URL is bookmarkable, so a reload of a completed run is ordinary — and the
	// button would appear and vanish when the stream sends `done`. Follow already answered the second.
	canCancel := s.nav(r, "", "").Can("operator") && !stream.Done
	// The tiles' first state, read once here so the page does not open on an empty block. Without the
	// optional reader the page is what it was before tiles existed.
	var pipeline PipelineView
	if ls := s.liveSteps(); ls != nil {
		if st, err := ls.Steps(r.Context(), s.DefaultNamespace, job); err == nil {
			pipeline = livePipeline(job, st)
		}
	}
	lv := LiveView{
		Pipeline:     pipeline,
		DefinitionID: d.UID,
		Name:         d.Name,
		DisplayName:  firstNonEmpty(d.Spec.DisplayName, d.Name),
		JobName:      job,
		Namespace:    d.Namespace,
		CanCancel:    canCancel,
		Reloaded:     r.URL.Query().Get("after") != "",
	}
	s.render(w, r, NextLivePage(s.nav(r, "Job", "activity"), lv))
}

// LiveView is the live screen.
type LiveView struct {
	// Reloaded is set on the reload that follows the end of the stream: once the run is done the page
	// reloads by itself so the archived record replaces it, and only once — if the watcher has not
	// written the row yet, the page says so rather than reloading in a loop.
	Reloaded     bool
	DefinitionID string
	Name         string
	DisplayName  string
	JobName      string
	Namespace    string
	// CanCancel gates the stop button on the viewer's role *and* on the run still being in flight, so
	// a viewer is not shown a control that would refuse them — the same rule the launch form follows,
	// and the reason the launch *form* is gated with the launch itself rather than being open to
	// anyone who can read. The live view removes the button again when the stream reports `done`,
	// because a run that ends while somebody watches must not leave a Stop behind either.
	CanCancel bool
	// Pipeline is the step tiles, polled while the run lasts. Empty when the wiring cannot read steps.
	Pipeline PipelineView
}

// reloadFlag tells live.js whether to reload when the run ends. Once: the reload is how the archived
// record replaces this page, and a second one would only loop while the watcher catches up.
func reloadFlag(reloaded bool) string {
	if reloaded {
		return "no"
	}
	return "yes"
}
