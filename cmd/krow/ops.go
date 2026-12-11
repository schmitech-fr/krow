// The endpoints about the process rather than the product: health, readiness,
// metrics and diagnostics.

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"krow/internal/krow/catalog"
	"krow/internal/krow/fakecluster"
	"krow/internal/krow/keyscan"
	"krow/internal/krow/watch"
	"krow/internal/kube"
	"krow/internal/sqlitex"
	"log/slog"
	"net/http"
	"time"
)

// recordingWatcher adapts the watcher to what the overview screen shows: a word and two
// counts.
//
// The projection lives here rather than as a method on watch.Watcher because it is a wiring
// decision, and this file is where those live. It keeps the UI from importing the informer
// machinery to render a badge, and the watcher from knowing a screen exists.
type recordingWatcher struct{ w *watch.Watcher }

func (r recordingWatcher) Recording() (string, int64, int64) {
	h := r.w.Health()
	return h.State.String(), h.Archived, h.Failures
}

// archiver is the archiving watcher as the health endpoints need it: one method, so a test
// can supply a state without an informer, a cluster or a goroutine.
type archiver interface {
	Health() watch.Health
}

// watcherProblem turns the watcher's state into the sentence /readyz reports, or "" when
// there is nothing to say.
//
// Readiness rather than a log line because of what the UI does with an empty history: it
// shows a definition as never having run. Until the initial LIST completes that is not an
// answer, it is an absence of one, and an instance serving it is worse than an instance
// saying it is not ready yet. The state that produces this is also the one a missing `list
// pods` in the Role produces, so this is what turns a silently non-archiving deployment into
// a pod that never goes ready.
func watcherProblem(h watch.Health) string {
	switch h.State {
	case watch.Running:
		return ""
	case watch.Stopped:
		msg := "the archiving watcher has stopped; no run will be recorded until this process " +
			"restarts (stopped " + h.Since.Format(time.RFC3339) + ")"
		if h.StopErr != "" {
			msg += ": " + h.StopErr
		}
		return msg
	default:
		return "the archiving watcher has not finished its initial list (since " +
			h.Since.Format(time.RFC3339) + "); until it does, the absence of a run means " +
			"\"not looked yet\" rather than \"did not happen\". A Role without `list pods` " +
			"on the jobs namespace stays here for ever."
	}
}

// registerOps adds the endpoints that are about the process rather than the product.
func registerOps(mux *http.ServeMux, cfg config, db *sql.DB, cat *catalog.Loader, clients *kube.Clients,
	arch archiver, comps *components) {
	// Liveness: the process is up, and the components that cannot restart themselves are
	// still running.
	//
	// Deliberately not dependency-aware: restarting cannot fix an unreachable apiserver, and
	// a liveness probe wired to someone else's outage turns it into a crash loop. A stopped
	// watcher is the opposite case and belongs here — nothing supervises it, the only remedy
	// is a new process, and that is precisely what a liveness probe is for. The distinction
	// is "can a restart fix this", not "is something wrong".
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if arch != nil && arch.Health().State == watch.Stopped {
			// Named as a component rather than as a generic failure, because the operator
			// reading `kubectl describe` needs to know which half of the product died.
			//
			// Checked before the registry, and not because it is more important: the watcher goes
			// through comps.run like everything else, so a watcher that returned an error is in
			// *both*. Its own Health() carries the richer sentence — watcherProblem distinguishes
			// stopped from still-listing, which the registry deliberately cannot — so this answers
			// first and the registry is what covers everything else.
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"alive":     false,
				"component": "archiving watcher",
				"problem":   watcherProblem(arch.Health()),
			})
			return
		}
		// Every other component whose goroutine has returned with an error of its own. Four
		// reconcilers reach this and none of them did before audit OBS-5: one exiting left the
		// process serving a product that had silently stopped compiling its own input.
		//
		// A crash loop is the honest cost here and is the better of the two failures. If the
		// condition is permanent the pod will restart repeatedly, which is visible in
		// `kubectl get pods` and names the component in the probe body; the alternative — the
		// state this replaces — is a component dead for the life of the pod with every signal
		// green. Note the startupProbe the chart carries exists so liveness cannot reap the
		// container part-way through a slow start, which is what keeps this from firing on a
		// component that has not finished coming up.
		if stopped := comps.stoppedEarly(); len(stopped) > 0 {
			failures := make([]map[string]any, 0, len(stopped))
			for _, st := range stopped {
				failures = append(failures, map[string]any{
					"component": st.Name,
					"since":     st.Since.UTC().Format(time.RFC3339),
					"problem":   componentProblem(st),
				})
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"alive": false,
				// Singular and plural both, because the singular is what a probe failure has room
				// to show and the plural is what a reader needs when one component took another
				// down with it. The oldest failure is the singular one: with several, the one that
				// has been dead longest is usually the cause rather than a consequence.
				"component": stopped[0].Name,
				"problem":   componentProblem(stopped[0]),
				"stopped":   failures,
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ok")
	})

	// Readiness: can this instance serve? Database reachable, schema applied, at
	// least one runtime loaded, and — outside demo mode — the API server answering.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		problems := map[string]string{}
		if err := db.PingContext(ctx); err != nil {
			problems["archive"] = err.Error()
		}
		components, err := sqlitex.AppliedComponents(ctx, db)
		switch {
		case err != nil:
			problems["schema"] = err.Error()
		case components["archive"] < 1 || components["krow"] < 1:
			problems["schema"] = fmt.Sprintf("migrations incomplete: %v", components)
		}
		if len(cat.List()) == 0 {
			problems["catalog"] = "no runtimes loaded from " + cfg.catalogDir
		}
		if clients != nil {
			if _, err := clients.Typed.Discovery().ServerVersion(); err != nil {
				problems["kubernetes"] = err.Error()
			}
		}
		if arch != nil {
			if msg := watcherProblem(arch.Health()); msg != "" {
				problems["watcher"] = msg
			}
		}

		status := http.StatusOK
		if len(problems) > 0 {
			status = http.StatusServiceUnavailable
		}
		body := map[string]any{
			"ready":    len(problems) == 0,
			"demo":     cfg.demo,
			"problems": problems,
		}
		// Reported even when ready, and deliberately not a problem: writes failing while the
		// watcher runs leaves the UI worth serving — the definitions are readable and the
		// cluster is still executing them — but it must not be silent. Removing the only
		// replica from the Service over a full disk would take away the screen that explains
		// it. See audit finding OBS-1.
		if arch != nil {
			h := arch.Health()
			archiving := map[string]any{
				"state":    h.State.String(),
				"since":    h.Since.UTC().Format(time.RFC3339),
				"archived": h.Archived,
				"failures": h.Failures,
			}
			if h.LastFailure != "" {
				archiving["lastFailure"] = h.LastFailure
			}
			// The observed namespaces, reported here and never counted as a problem.
			//
			// They belong to another controller — ARC's runners — and a Role missing `list pods`
			// there is an ordinary first-install mistake. Failing readiness on it would, at
			// `replicas: 1`, remove the Service and with it the Runners screen that would have
			// named the namespace to grant: the same trap as failing readiness over a full disk,
			// one line up. But an informer refused a LIST retries in silence for ever, so the
			// alternative to reporting it is a screen that stays empty and reads as "no runner
			// has ever run". This is the one place that says otherwise.
			if len(h.UnsyncedObserved) > 0 {
				archiving["observedNotListed"] = h.UnsyncedObserved
				archiving["observedHint"] = "krow has not completed its initial list of these " +
					"namespaces. If this persists, grant its ServiceAccount `list` and `watch` " +
					"on pods and `get` on pods/log there; runs are not being archived from them, " +
					"and the Runners screen shows nothing rather than showing an error."
			}
			body["archiving"] = archiving
		}
		// Every background component and what it is doing — reported, and deliberately **not**
		// counted among the problems.
		//
		// The same reasoning as the archive-write failures one block up, and it lands the same
		// way. A component that stopped early already fails liveness, so the pod is being
		// replaced; failing readiness as well would, at `replicas: 1`, remove the Service and with
		// it the only screen that could explain what died. And a component that is merely still
		// starting is not a fault at all. So this is a statement of fact for whoever runs
		// `curl /readyz`, which is where the answer to "what is this pod actually doing" belongs.
		if list := comps.snapshot(); len(list) > 0 {
			running := map[string]any{}
			for _, st := range list {
				entry := map[string]any{
					"state": st.Phase.String(),
					"since": st.Since.UTC().Format(time.RFC3339),
				}
				if st.Err != "" {
					entry["error"] = st.Err
				}
				running[st.Name] = entry
			}
			body["components"] = running
		}
		writeJSON(w, status, body)
	})

	// Metrics, in the Prometheus exposition format, written by hand.
	//
	// By hand because the surface is four series and the client library is a dependency with a
	// registry, a goroutine and its own HTTP handler — machinery earning nothing at this size
	// (audit OBS-2). The numbers come from the same Health() snapshot /readyz reports, so the
	// two cannot disagree about what the watcher is doing; what metrics add is *history*: a
	// failure counter that climbed and stopped tells you when the disk filled, which no
	// point-in-time probe can.
	//
	// Registered here, outside the guard, like the probes and for the same reason: a scraper
	// that has to authenticate stops scraping the moment identity breaks, which is exactly
	// when the graphs are needed. What it discloses is operational counters, no names and no
	// data.
	startedAt := time.Now()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "# HELP krow_up 1 while the process is serving.\n# TYPE krow_up gauge\nkrow_up 1\n")
		fmt.Fprintf(w, "# HELP krow_uptime_seconds Seconds since the process started.\n# TYPE krow_uptime_seconds counter\nkrow_uptime_seconds %d\n",
			int64(time.Since(startedAt).Seconds()))
		// One series per background component, and it earns its place on the same argument the
		// four above do: what a metric adds over a probe is *history*. A liveness probe tells a
		// kubelet to act now and leaves no trace once the pod is replaced; a gauge that went 1 → 0
		// at 03:14 says which component died and when, which is the question asked the morning
		// after. `krow_component_running == 0` is also the only alert that fires for a component
		// nothing else reports on.
		//
		// A clean stop reads 0 too, and that is not a false alarm in practice: it happens only at
		// shutdown, when the process is going away and nothing is scraping it.
		if list := comps.snapshot(); len(list) > 0 {
			fmt.Fprintf(w, "# HELP krow_component_running 1 while a background component is running, 0 once its goroutine has returned.\n# TYPE krow_component_running gauge\n")
			for _, st := range list {
				v := 0
				if st.Phase == componentRunning {
					v = 1
				}
				fmt.Fprintf(w, "krow_component_running{component=%q} %d\n", st.Name, v)
			}
		}
		if arch == nil {
			return
		}
		h := arch.Health()
		fmt.Fprintf(w, "# HELP krow_archive_writes_total Executions archived since the process started.\n# TYPE krow_archive_writes_total counter\nkrow_archive_writes_total %d\n", h.Archived)
		fmt.Fprintf(w, "# HELP krow_archive_write_failures_total Archive writes that failed. Climbing while writes do not is a full or unwritable volume.\n# TYPE krow_archive_write_failures_total counter\nkrow_archive_write_failures_total %d\n", h.Failures)
		fmt.Fprintf(w, "# HELP krow_watcher_state The archiving watcher's state; exactly one series is 1.\n# TYPE krow_watcher_state gauge\n")
		for _, s := range []watch.State{watch.Starting, watch.Running, watch.Stopped} {
			v := 0
			if h.State == s {
				v = 1
			}
			fmt.Fprintf(w, "krow_watcher_state{state=%q} %d\n", s.String(), v)
		}
	})
}

// diagnostics answers "I edited the catalog and nothing happened" and "which config is this
// instance actually using". The kubeconfig source is reported because a development config in
// production must be visible, not silent.
//
// Returned as a handler rather than registered here, because the route lives on the guarded mux:
// it discloses the data directory, the catalog directory, the jobs namespace and the apiserver
// host, so it requires the admin role (audit SEC-5). The ui package owns the route so that its
// authorisation table stays a complete description of the mux; this supplies the body.
func diagnostics(cfg config, db *sql.DB, cat *catalog.Loader, clients *kube.Clients, arch archiver,
	logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		runtimes := make([]map[string]string, 0)
		for _, rt := range cat.List() {
			runtimes = append(runtimes, map[string]string{
				"name":  rt.Metadata.Name,
				"image": rt.Spec.Image.Repository + "@" + rt.Spec.Image.Digest,
			})
		}
		components, _ := sqlitex.AppliedComponents(r.Context(), db)
		body := map[string]any{
			"demo":          cfg.demo,
			"jobsNamespace": cfg.jobsNamespace,
			// Empty means krow observes no ARC namespace and the Runners screen is empty by
			// configuration rather than by accident. Reported for exactly that reason: an empty
			// screen and a misconfigured one look identical from a browser, and this is the only
			// place that tells them apart.
			"arcNamespace":    cfg.arcNamespace,
			"dataDir":         cfg.dataDir,
			"catalogDir":      cfg.catalogDir,
			"catalogLoadedAt": cat.LoadedAt().UTC().Format(time.RFC3339),
			"runtimes":        runtimes,
			"schema":          components,
			"kubeSource":      "none (demo)",
			// Whether emitted jobs carry a NetworkPolicy. Reported because it is off by default and
			// because its absence is invisible from inside a cluster: a job with no policy behaves
			// exactly like a job whose policy the CNI ignores, and this is the only place that says
			// which of the two it is.
			"jobNetworkPolicies": cfg.jobNetworkPolicies,
			// The two subsystems an operator most often has to confirm are *on*, because both are
			// off by default and both fail by being silently absent rather than loudly broken:
			// repositories applied from git that never appear, and a sign-in button that is not there.
			"crd": map[string]any{
				"enabled":   cfg.crd,
				"namespace": crdWatchNamespace(cfg, logger),
				// Which organisation a repository or inventory from git belongs to. Reported by *name*,
				// which is what the flag takes, and reported at all because it decides who can see
				// them — a question with no screen: the library shows what the reader may see, so an
				// instance stamping the wrong organisation looks exactly like one storing nothing.
				"organisation": cfg.crdOrganisation,
			},
			// Whether the credential form can scan a host for its SSH host keys.
			//
			// Reported because it is the one capability in this product that makes krow open an
			// outbound connection to an address out of a request, so "is this instance doing that"
			// deserves an answer that is not a packet capture. And because its absence is silent by
			// design: the form simply says to paste the output of ssh-keyscan, so an operator
			// wondering where the button went has nowhere else to look. It has no flag of its own —
			// no credential can be registered without allowSecretCreation, so there is nothing to
			// scan into — which is exactly why the derived answer is worth printing.
			"hostKeyScan": map[string]any{
				"enabled":         hostKeyScanner(cfg) != nil,
				"port":            keyscan.Port,
				"maxHostsPerScan": keyscan.MaxHosts,
			},
			"sso": map[string]any{
				"enabled": cfg.oidcIssuer != "",
				"issuer":  cfg.oidcIssuer,
				// The client id is not a secret and is exactly what a provider-side misconfiguration
				// turns on. The client secret is never reported, here or anywhere.
				"clientID":    cfg.oidcClientID,
				"redirectURL": cfg.oidcRedirectURL,
				"defaultRole": cfg.oidcDefaultRole,
				"roleMap":     cfg.oidcRoleMap,
				// Reported beside the role map because the two are read together when somebody asks why
				// a federated user sees what they see, and because this one names the organisations
				// whose memberships the directory owns.
				"organisationMap": cfg.oidcOrganisationMap,
				"localPasswords":  !cfg.oidcOnly,
				// The path, which is what "unknown authority" sends somebody to check. A CA is public.
				"caFile": cfg.oidcCAFile,
			},
		}
		if clients != nil {
			body["kubeSource"] = clients.Source
			body["kubeHost"] = clients.Config.Host
		}
		if arch != nil {
			h := arch.Health()
			body["archiving"] = map[string]any{
				"state":       h.State.String(),
				"since":       h.Since.UTC().Format(time.RFC3339),
				"archived":    h.Archived,
				"failures":    h.Failures,
				"lastFailure": h.LastFailure,
				"stopError":   h.StopErr,
			}
		}
		// In demo mode, what is actually in the fake cluster. It answers "did the apply
		// really land" from the object tracker rather than from the code path that reported
		// success — which is the only version of that answer worth having.
		//
		// Secrets are deliberately not counted: doing so needs a typed List, and typed Secret
		// handling is confined to one package on purpose. See fakecluster.Objects.
		if fakecluster.IsFake(clients) {
			if counts, err := fakecluster.Objects(r.Context(), clients, cfg.jobsNamespace); err == nil {
				body["fakeClusterObjects"] = counts
			}
		}
		writeJSON(w, http.StatusOK, body)
	}
}

func writeJSON(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(body); err != nil {
		slog.Error("encode response", "err", err)
	}
}
