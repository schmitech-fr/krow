package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"krow/internal/krow/watch"
)

// The component registry, and which probe each of its states belongs to.
//
// This is audit OBS-5's test, and the failure it is about had no symptom at all: `runComponent`
// logged one Error line and returned, so a reconciler whose goroutine exited left `/healthz`
// answering ok, `/readyz` listing no problem, and `/metrics` carrying nothing that had moved. Four
// components were in that position by the time it was found.
//
// The split asserted below is the same one `TestLivenessFailsOnlyForAStoppedWatcher` asserts for
// the watcher, and it has to be, because getting it wrong is worse in both directions: liveness
// that fires on a component which is merely slow to start restarts the pod for ever, and liveness
// that never fires leaves a dead component invisible for the life of the pod.

// fixedClock is a clock a test can read back out of a timestamp.
func fixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }

// TestOnlyAComponentThatEndedWithItsOwnErrorFailsLiveness.
//
// The three phases and the three answers. The middle one is the one that would be tempting to fail:
// a clean return is shutdown, and a pod being drained must not spend its last seconds reporting
// itself broken and having its own termination logged as a fault.
func TestOnlyAComponentThatEndedWithItsOwnErrorFailsLiveness(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stop is what the component's Run returned, or nil for one still running.
		stop    error
		running bool
		want    int
		why     string
	}{{
		name:    "still running",
		running: true,
		want:    http.StatusOK,
		why: "a component that has not returned is not a reason to restart the process — an " +
			"informer retrying a forbidden LIST lives here for ever and a restart fixes nothing",
	}, {
		name: "stopped cleanly",
		stop: nil,
		want: http.StatusOK,
		why:  "a nil return is shutdown; failing on it makes every drain look like a fault",
	}, {
		name: "cancelled",
		stop: context.Canceled,
		want: http.StatusOK,
		why:  "a cancelled context is shutdown too, and arrives on every SIGTERM",
	}, {
		name: "stopped early",
		stop: errors.New("register the Project handler: closed"),
		want: http.StatusServiceUnavailable,
		why: "nothing supervises it, so a new process is the only thing that starts a new " +
			"informer — which is exactly what a liveness probe is for",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			comps := newComponents(fixedClock(time.Now()))
			comps.start("project reconciler")
			if !tc.running {
				comps.finish("project reconciler", tc.stop)
			}

			rec := httptest.NewRecorder()
			opsMuxWith(t, nil, comps).ServeHTTP(
				rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if rec.Code != tc.want {
				t.Errorf("/healthz with a component %s = %d, want %d. %s",
					tc.name, rec.Code, tc.want, tc.why)
			}
		})
	}
}

// TestTheLivenessFailureNamesTheStoppedComponentAndWhy.
//
// `kubectl describe pod` shows a probe failure and its body. Whoever reads it has to learn which
// component died and that a restart is the remedy, without attaching to the container — which is
// where the message already was, in a log line, for the month nobody noticed it.
func TestTheLivenessFailureNamesTheStoppedComponentAndWhy(t *testing.T) {
	stamp := time.Date(2026, 9, 8, 3, 14, 0, 0, time.UTC)
	comps := newComponents(fixedClock(stamp))
	comps.start("project reconciler")
	comps.finish("project reconciler", errors.New("install the Project watch error handler: closed"))

	rec := httptest.NewRecorder()
	opsMuxWith(t, nil, comps).ServeHTTP(
		rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/healthz = %d, want 503", rec.Code)
	}
	var body struct {
		Alive     bool   `json:"alive"`
		Component string `json:"component"`
		Problem   string `json:"problem"`
		Stopped   []struct {
			Component string `json:"component"`
			Since     string `json:"since"`
			Problem   string `json:"problem"`
		} `json:"stopped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /healthz body: %v (%s)", err, rec.Body)
	}
	if body.Alive {
		t.Error("/healthz reported alive: true with a 503")
	}
	if body.Component != "project reconciler" {
		t.Errorf("component = %q, want the failing component named", body.Component)
	}
	// The reason Run returned, because it is the only thing that distinguishes a missing CRD from
	// a Role with no list verb, and both arrive here as "a component stopped".
	if !strings.Contains(body.Problem, "watch error handler") {
		t.Errorf("problem = %q, want it to carry what Run returned", body.Problem)
	}
	// And the remedy, which is the half a log line never said.
	if !strings.Contains(body.Problem, "nothing restarts it") {
		t.Errorf("problem = %q, want it to say a new process is the remedy", body.Problem)
	}
	if !strings.Contains(body.Problem, "2026-09-08T03:14:00Z") {
		t.Errorf("problem = %q, want the stop time, so a reader can tell a death four hours ago "+
			"from one during this probe", body.Problem)
	}
	if len(body.Stopped) != 1 || body.Stopped[0].Component != "project reconciler" {
		t.Errorf("stopped = %+v, want the full list beside the singular", body.Stopped)
	}
}

// TestTheOldestFailureIsTheOneTheProbeNames.
//
// With several dead components the singular field has to be the one that died first: it is usually
// the cause and the others the consequence, and a probe body has room for one.
func TestTheOldestFailureIsTheOneTheProbeNames(t *testing.T) {
	comps := newComponents(nil)
	comps.start("runtime reconciler")
	comps.start("project reconciler")

	early := time.Date(2026, 9, 8, 1, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)
	comps.now = fixedClock(early)
	comps.finish("runtime reconciler", errors.New("first to go"))
	comps.now = fixedClock(late)
	comps.finish("project reconciler", errors.New("and then this one"))

	stopped := comps.stoppedEarly()
	if len(stopped) != 2 {
		t.Fatalf("stoppedEarly returned %d, want 2", len(stopped))
	}
	if stopped[0].Name != "runtime reconciler" {
		t.Errorf("oldest failure = %q, want the runtime reconciler", stopped[0].Name)
	}

	rec := httptest.NewRecorder()
	opsMuxWith(t, nil, comps).ServeHTTP(
		rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var body struct {
		Component string           `json:"component"`
		Stopped   []map[string]any `json:"stopped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Component != "runtime reconciler" {
		t.Errorf("component = %q, want the first to die", body.Component)
	}
	if len(body.Stopped) != 2 {
		t.Errorf("stopped lists %d, want both", len(body.Stopped))
	}
}

// TestReadinessReportsEveryComponentAndFailsForNone.
//
// Reported, and deliberately not counted as a problem. A component that stopped early already
// fails liveness, so the pod is being replaced; failing readiness as well would — at `replicas: 1`
// — remove the Service and with it the only screen that could explain what died. That is the same
// trade the archive-write failures are reported under, and it is stated here so a later edit that
// "tidies" this into `problems` has to argue with a test.
func TestReadinessReportsEveryComponentAndFailsForNone(t *testing.T) {
	stamp := time.Date(2026, 9, 8, 3, 14, 0, 0, time.UTC)
	comps := newComponents(fixedClock(stamp))
	comps.start("archiving watcher")
	comps.start("project reconciler")
	comps.finish("project reconciler", errors.New("no space left on device"))

	rec := httptest.NewRecorder()
	opsMuxReady(t, nil, comps).ServeHTTP(
		rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	var body struct {
		Problems   map[string]string `json:"problems"`
		Components map[string]struct {
			State string `json:"state"`
			Since string `json:"since"`
			Error string `json:"error"`
		} `json:"components"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /readyz body: %v (%s)", err, rec.Body)
	}
	if _, named := body.Problems["project reconciler"]; named {
		t.Error("a stopped component was counted as a readiness problem; liveness already answers " +
			"it, and removing the only replica takes away the screen that explains it")
	}
	if got := body.Components["archiving watcher"].State; got != "running" {
		t.Errorf("the running component reads %q, want running", got)
	}
	dead := body.Components["project reconciler"]
	if dead.State != "stopped-early" {
		t.Errorf("the dead component reads %q, want stopped-early", dead.State)
	}
	if dead.Error != "no space left on device" {
		t.Errorf("error = %q, want what Run returned", dead.Error)
	}
	if dead.Since != "2026-09-08T03:14:00Z" {
		t.Errorf("since = %q, want the stop time in UTC RFC3339", dead.Since)
	}
}

// TestTheComponentGaugeReachesMetrics.
//
// What a metric adds over a probe is history: a gauge that went 1 → 0 at 03:14 answers "when did
// this die", which a point-in-time probe cannot, and `krow_component_running == 0` is the only
// alert that fires for a component nothing else reports on.
func TestTheComponentGaugeReachesMetrics(t *testing.T) {
	comps := newComponents(nil)
	comps.start("archiving watcher")
	comps.start("inventory reconciler")
	comps.finish("inventory reconciler", errors.New("closed"))

	rec := httptest.NewRecorder()
	opsMuxWith(t, nil, comps).ServeHTTP(
		rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	out := rec.Body.String()

	for _, want := range []string{
		"# TYPE krow_component_running gauge",
		`krow_component_running{component="archiving watcher"} 1`,
		`krow_component_running{component="inventory reconciler"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("/metrics does not carry %q:\n%s", want, out)
		}
	}
	// The HELP line earns the series: a scraper's operator reads it to know whether 0 means
	// "shut down" or "died", and the answer is in the text.
	if !strings.Contains(out, "# HELP krow_component_running") {
		t.Error("the series has no HELP line")
	}
}

// TestAComponentIsRecordedAroundItsRunAndNotOnlyAfterIt.
//
// Through comps.run, which is the only door, so this asserts the two things a caller cannot see:
// the component is `running` *while* Run is executing — not registered only once it returns, which
// would make a live instance report no components at all — and the phase it lands in is decided by
// what Run returned.
func TestAComponentIsRecordedAroundItsRunAndNotOnlyAfterIt(t *testing.T) {
	comps := newComponents(nil)
	logger := slog.New(slog.DiscardHandler)

	var duringRun []componentStatus
	comps.run(context.Background(), "demo kubelet", logger, func(context.Context) error {
		duringRun = comps.snapshot()
		return nil
	})
	if len(duringRun) != 1 || duringRun[0].Phase != componentRunning {
		t.Errorf("during Run the registry held %+v, want one running component. A registry "+
			"written only on return reports an empty product while everything is up", duringRun)
	}
	if got := comps.snapshot()[0].Phase; got != componentStoppedCleanly {
		t.Errorf("after a nil return the phase is %v, want stopped cleanly", got)
	}

	failing := newComponents(nil)
	failing.run(context.Background(), "project reconciler", logger,
		func(context.Context) error { return errors.New("list Project resources: forbidden") })
	st := failing.snapshot()[0]
	if st.Phase != componentStoppedEarly {
		t.Errorf("after an error the phase is %v, want stopped early", st.Phase)
	}
	if st.Err != "list Project resources: forbidden" {
		t.Errorf("Err = %q, want what Run returned", st.Err)
	}
}

// TestTheRegistryIsSafeUnderTheConcurrencyItActuallySees.
//
// Four goroutines write it and every HTTP handler reads it, so the race detector is the point of
// this test rather than the assertions. Run with -race, which CI does.
func TestTheRegistryIsSafeUnderTheConcurrencyItActuallySees(t *testing.T) {
	comps := newComponents(nil)
	logger := slog.New(slog.DiscardHandler)
	mux := opsMuxReady(t, nil, comps)

	var wg sync.WaitGroup
	for _, name := range []string{
		"demo kubelet", "archiving watcher", "inventory reconciler", "project reconciler",
	} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			comps.run(context.Background(), name, logger, func(context.Context) error { return nil })
		}(name)
	}
	for range 8 {
		wg.Go(func() {
			for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
				mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
			}
		})
	}
	wg.Wait()

	if got := len(comps.snapshot()); got != 4 {
		t.Errorf("the registry holds %d components, want 4", got)
	}
}

// TestTheWatcherIsNotReportedTwice.
//
// The archiving watcher goes through comps.run like everything else, so a watcher that returned an
// error is in the registry *and* in its own Health(). The probe answers from Health() first,
// because watcherProblem distinguishes stopped from still-listing and the registry deliberately
// cannot — and the body must name it once rather than contradict itself.
func TestTheWatcherIsNotReportedTwice(t *testing.T) {
	comps := newComponents(nil)
	comps.start("archiving watcher")
	comps.finish("archiving watcher", errors.New("watch: add pod handler: closed"))

	rec := httptest.NewRecorder()
	opsMuxWith(t, stubArchiver{h: watch.Health{
		State: watch.Stopped, Since: time.Now(), StopErr: "watch: add pod handler: closed",
	}}, comps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/healthz = %d, want 503", rec.Code)
	}
	var body struct {
		Component string           `json:"component"`
		Problem   string           `json:"problem"`
		Stopped   []map[string]any `json:"stopped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Component != "archiving watcher" {
		t.Errorf("component = %q, want the watcher named from its own Health()", body.Component)
	}
	// Health()'s sentence, not the registry's: it is the one that can say "has not finished its
	// initial list" for the state the registry cannot see.
	if !strings.Contains(body.Problem, "no run will be recorded") {
		t.Errorf("problem = %q, want watcherProblem's wording", body.Problem)
	}
	if len(body.Stopped) != 0 {
		t.Errorf("stopped = %+v, want the watcher reported once and not also as a bare component",
			body.Stopped)
	}
}
