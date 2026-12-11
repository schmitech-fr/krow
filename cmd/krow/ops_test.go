package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"krow/internal/krow/catalog"
	"krow/internal/krow/watch"
	"krow/internal/sqlitex"
	"krow/schema"
)

// The health endpoints, and specifically which probe each watcher state belongs to.
//
// Getting that split wrong is worse than not checking at all, in both directions: a liveness
// probe that fails while the informer is still doing its initial LIST restarts the pod
// mid-sync, for ever, and a readiness probe that passes while the watcher is dead serves a
// history the UI will describe as complete. See audit finding OBS-1.

// stubArchiver is a watcher state with no informer behind it.
type stubArchiver struct{ h watch.Health }

func (s stubArchiver) Health() watch.Health { return s.h }

// opsMux registers the endpoints with only the archiver wired.
//
// The nil database and catalog are safe because nothing is touched at registration time and
// these tests request /healthz only; /readyz reads both and is covered by watcherProblem
// below, which is where the readiness decision actually lives.
//
// The nil component registry is safe for the same class of reason and is asserted rather than
// assumed: every method on *components handles a nil receiver, so an instance that started no
// background component — or a wiring mistake that passed none — answers the probes instead of
// panicking them. A probe that 500s because of its own bookkeeping is worse than no probe.
func opsMux(t *testing.T, h watch.Health) *http.ServeMux {
	t.Helper()
	return opsMuxWith(t, stubArchiver{h: h}, nil)
}

// opsMuxWith is the same, with the component registry a test wants to assert on.
func opsMuxWith(t *testing.T, arch archiver, comps *components) *http.ServeMux {
	t.Helper()
	mux := http.NewServeMux()
	registerOps(mux, config{}, nil, nil, nil, arch, comps)
	return mux
}

// opsMuxReady is the mux with enough wired for /readyz to run.
//
// /readyz pings the database and lists the catalog, so unlike /healthz it cannot be given nil for
// either — a nil *sql.DB panics inside PingContext, which is what the comment on opsMux is warning
// about. The catalog is deliberately left empty: that makes the endpoint answer 503, which is
// correct and irrelevant to the component assertions, and it keeps this helper from needing a
// fixture directory to say something about goroutines.
func opsMuxReady(t *testing.T, arch archiver, comps *components) *http.ServeMux {
	t.Helper()
	ctx := context.Background()
	db, err := sqlitex.Open(ctx, filepath.Join(t.TempDir(), "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	mux := http.NewServeMux()
	registerOps(mux, config{}, db, catalog.NewLoader(t.TempDir()), nil, arch, comps)
	return mux
}

func TestLivenessFailsOnlyForAStoppedWatcher(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state watch.State
		want  int
		why   string
	}{{
		name:  "running",
		state: watch.Running,
		want:  http.StatusOK,
	}, {
		// The one that would be tempting to fail and must not be. A forbidden LIST leaves the
		// informer retrying in this state indefinitely, and a liveness probe wired to it would
		// restart the pod every 45 seconds without ever getting further — turning a readable
		// RBAC problem into a crash loop that hides it. Readiness is what reports this.
		name:  "still listing",
		state: watch.Starting,
		want:  http.StatusOK,
		why:   "a watcher that has not synced yet is not a reason to restart the process",
	}, {
		// The one a restart genuinely fixes: nothing supervises the watcher, so a new process
		// is the only thing that starts a new informer.
		name:  "stopped",
		state: watch.Stopped,
		want:  http.StatusServiceUnavailable,
		why:   "a stopped watcher archives nothing and cannot recover without a new process",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			opsMux(t, watch.Health{State: tc.state, Since: time.Now()}).ServeHTTP(
				rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if rec.Code != tc.want {
				t.Errorf("/healthz with a %s watcher = %d, want %d. %s",
					tc.state, rec.Code, tc.want, tc.why)
			}
		})
	}
}

// TestTheLivenessFailureNamesTheComponent: `kubectl describe pod` shows a probe failure and
// its status code. Whoever reads it needs to know which half of the product died without
// having to attach to the container.
func TestTheLivenessFailureNamesTheComponent(t *testing.T) {
	rec := httptest.NewRecorder()
	opsMux(t, watch.Health{
		State: watch.Stopped, Since: time.Now(), StopErr: "watch: add pod handler: closed",
	}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	var body struct {
		Alive     bool   `json:"alive"`
		Component string `json:"component"`
		Problem   string `json:"problem"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /healthz body: %v (%s)", err, rec.Body)
	}
	if body.Alive {
		t.Error(`/healthz reported alive: true with a 503`)
	}
	if body.Component != "archiving watcher" {
		t.Errorf("component = %q, want the failing component named", body.Component)
	}
	if !strings.Contains(body.Problem, "add pod handler") {
		t.Errorf("problem = %q, want it to carry the reason Run returned", body.Problem)
	}
}

// TestReadinessReportsAWatcherThatHasNotLooked is the other side of the split.
//
// Both non-running states are readiness problems, and for the same reason: the UI renders a
// definition with no rows as one that has never run. Until the initial LIST finishes that is
// not an answer, and after the watcher stops it is a wrong one. Serving either is worse than
// answering "not ready".
func TestReadinessReportsAWatcherThatHasNotLooked(t *testing.T) {
	stamp := time.Date(2026, 7, 26, 9, 30, 0, 0, time.UTC)

	if msg := watcherProblem(watch.Health{State: watch.Running, Since: stamp}); msg != "" {
		t.Errorf("a running watcher is a readiness problem: %q", msg)
	}

	starting := watcherProblem(watch.Health{State: watch.Starting, Since: stamp})
	if starting == "" {
		t.Fatal("a watcher that has never synced is not reported; a deployment whose Role is " +
			"missing `list pods` would go ready and show every definition as never having run")
	}
	// The message has to name the likely cause, because the state itself is normal for the
	// first second of every start and abnormal only when it persists.
	if !strings.Contains(starting, "list pods") {
		t.Errorf("the not-synced message should name the RBAC cause, got: %q", starting)
	}
	if !strings.Contains(starting, "2026-07-26T09:30:00Z") {
		t.Errorf("the message should carry Since, so a reader can tell starting from stuck: %q",
			starting)
	}

	stopped := watcherProblem(watch.Health{
		State: watch.Stopped, Since: stamp, StopErr: "no space left on device",
	})
	if !strings.Contains(stopped, "no space left on device") {
		t.Errorf("the stopped message should carry StopErr, got: %q", stopped)
	}
}
