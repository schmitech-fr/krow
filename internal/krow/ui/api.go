package ui

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"krow/internal/archive"
)

// The read-only JSON API: /api/v1/{jobs,executions,repositories,credentials,inventories,runtimes} and an
// execution's logs, streamed.
//
// **Read-only, and that is the design rather than a first step.** Writing is the screens and git: the
// custom resources are the declarative write path, and a second, JSON one would be a third place the
// validation rules have to hold. Scripts, dashboards and a future CLI need to *read*.
//
// **The same guard and the same scope as the screens.** These are ordinary routes in routePolicies,
// behind the same session, and every read goes through s.scope(r) exactly as the page showing the same
// rows does — so the zero scope admits nothing here too, and an object the screens hide is absent here.
// No secret value is in any response: krow holds none, and the credential endpoint returns what the
// Credentials screen shows — names, types, key names.
//
// **No read holds memory proportional to a log.** The logs endpoint copies each section from the archive
// to the response as it decompresses; nothing is buffered whole.

// apiError is every error body.
type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// apiFail is s.fail for a JSON caller: the same status for the same error, and a body a script can read.
func (s *Server) apiFail(w http.ResponseWriter, r *http.Request, err error) {
	rec := &statusRecorder{header: http.Header{}}
	s.fail(rec, r, err)
	writeJSON(w, rec.status, apiError{Error: http.StatusText(rec.status)})
}

// statusRecorder captures the status s.fail chooses, so the API answers with the same one.
type statusRecorder struct {
	header http.Header
	status int
}

func (s *statusRecorder) Header() http.Header         { return s.header }
func (s *statusRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (s *statusRecorder) WriteHeader(code int)        { s.status = code }

// APIJob is one job.
type APIJob struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	DisplayName  string `json:"displayName,omitempty"`
	Namespace    string `json:"namespace"`
	Organisation string `json:"organisation,omitempty"`
	Runtime      string `json:"runtime"`
	Schedule     string `json:"schedule,omitempty"`
	TimeZone     string `json:"timeZone,omitempty"`
	Disabled     bool   `json:"disabled"`
	// ManagedBy is always empty since job templates stopped being custom resources (2026-11-17).
	// Kept through v0.3.x because API v1 shipped with it in v0.3.0; removed in v0.4.
	ManagedBy string     `json:"managedBy,omitempty"`
	Labels    []string   `json:"labels,omitempty"`
	LastRun   *APIRunRef `json:"lastRun,omitempty"`
	URL       string     `json:"url"`
}

// APIRunRef is the newest execution of a job, by reference.
type APIRunRef struct {
	ID      string    `json:"id"`
	JobName string    `json:"jobName"`
	Phase   string    `json:"phase"`
	Created time.Time `json:"createdAt"`
}

func (s *Server) apiJobs(w http.ResponseWriter, r *http.Request) {
	defs, err := s.Defs.List(r.Context(), "", s.scope(r))
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	keys := make([]string, 0, len(defs))
	for _, d := range defs {
		keys = append(keys, d.UID)
	}
	latest, err := s.Arc.LatestBySource(r.Context(), archive.SourceKindDefinition, keys)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := make([]APIJob, 0, len(defs))
	for _, d := range defs {
		j := APIJob{
			ID: d.UID, Name: d.Name, DisplayName: d.Spec.DisplayName, Namespace: d.Namespace,
			Organisation: d.Organisation, Runtime: describeRuntime(d.Spec.Runtime),
			Disabled: d.Spec.Suspend, Labels: d.Tags, URL: jobURL(d.Name),
		}
		if sc := d.Spec.Schedule; sc != nil {
			j.Schedule, j.TimeZone = sc.Cron, firstNonEmpty(sc.TimeZone, "UTC")
		}
		if e, ok := latest[d.UID]; ok {
			j.LastRun = &APIRunRef{ID: e.ID, JobName: e.JobName, Phase: string(e.Phase), Created: e.CreatedAt}
		}
		out = append(out, j)
	}
	slices.SortFunc(out, func(a, b APIJob) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// APIExecution is one execution, as the archive recorded it.
type APIExecution struct {
	ID         string     `json:"id"`
	Job        string     `json:"job,omitempty"`
	JobID      string     `json:"jobId,omitempty"`
	JobName    string     `json:"jobName"`
	Namespace  string     `json:"namespace"`
	Pod        string     `json:"pod"`
	Phase      string     `json:"phase"`
	Trigger    string     `json:"trigger"`
	LaunchedBy string     `json:"launchedBy,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	DurationMS int64      `json:"durationMs"`
	ExitCode   *int32     `json:"exitCode,omitempty"`
	LogState   string     `json:"logState"`
	URL        string     `json:"url"`
	LogsURL    string     `json:"logsUrl"`
}

func apiExecution(e archive.Execution) APIExecution {
	out := APIExecution{
		ID: e.ID, JobName: e.JobName, Namespace: e.Namespace, Pod: e.PodName,
		Phase: string(e.Phase), Trigger: string(e.Trigger), LaunchedBy: e.LaunchedBy, CreatedAt: e.CreatedAt,
		StartedAt: e.StartedAt, FinishedAt: e.FinishedAt, DurationMS: e.DurationMS,
		ExitCode: e.ExitCode, LogState: string(e.LogState),
		URL: executionURL(e.JobName, e.ID), LogsURL: "/api/v1/executions/" + e.ID + "/logs",
	}
	if e.SourceKind == archive.SourceKindDefinition {
		out.Job, out.JobID = e.SourceName, e.SourceKey
	}
	return out
}

// apiExecutions pages the archive exactly as the Executions screen does — the same filter (?name=,
// ?phase=, ?runtime=), the same sort (?sort=started|duration&order=), the same keyset cursor, and the
// same scope — so a script and the screen cannot disagree about what a reader may see.
func (s *Server) apiExecutions(w http.ResponseWriter, r *http.Request) {
	f := s.activityFilter(r)
	sort := executionColumns.parse(r.URL.Query())
	q, err := s.filterExecutions(r, archive.ExecutionQuery{
		Limit: 50, Cursor: r.URL.Query().Get("cursor"), Order: executionOrder(sort),
	}, f)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	page, err := s.Arc.List(r.Context(), q)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	items := make([]APIExecution, 0, len(page.Items))
	for _, e := range page.Items {
		items = append(items, apiExecution(e))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": page.NextCursor})
}

// apiExecutionLogs streams an execution's stored output: every container in run order, each under a
// header line, copied from the archive as it decompresses. The ref is an archive id or a Job's name,
// resolved — and scope-checked run by run — exactly as the execution's page does.
func (s *Server) apiExecutionLogs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	e, _, _, err := s.executionByRef(r, r.PathValue("ref"))
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	switch e.LogState {
	case archive.LogStateStored, archive.LogStateTruncated:
	default:
		writeJSON(w, http.StatusNotFound, apiError{Error: "this execution has no stored output (" + string(e.LogState) + ")"})
		return
	}
	bundle, err := s.Logs.Bundle(ctx, e.ID)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	// text/plain and never sniffed, for the reason the download gives: this is whatever a job printed.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	for _, sec := range bundle.Sections {
		if len(bundle.Sections) > 1 {
			_, _ = io.WriteString(w, "==> "+sec.Container+" <==\n")
		}
		rc, err := s.Logs.Open(ctx, e.ID, sec.Container)
		if err != nil {
			s.Logger.Warn("api logs: open section", "execution", e.ID, "container", sec.Container, "err", err)
			_, _ = io.WriteString(w, "[krow: this section could not be read]\n")
			continue
		}
		_, err = io.Copy(w, rc)
		rc.Close()
		if err != nil {
			s.Logger.Warn("api logs: stream ended early", "execution", e.ID, "err", err)
			return
		}
	}
}

// APIRepository is one repository in the library.
type APIRepository struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	DisplayName  string `json:"displayName,omitempty"`
	URL          string `json:"url"`
	RefKind      string `json:"refKind,omitempty"`
	Revision     string `json:"revision,omitempty"`
	Credential   string `json:"credential,omitempty"`
	Organisation string `json:"organisation,omitempty"`
	ManagedBy    string `json:"managedBy,omitempty"`
}

func (s *Server) apiRepositories(w http.ResponseWriter, r *http.Request) {
	ps, err := s.Defs.ListProjects(r.Context(), s.DefaultNamespace, s.scope(r))
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := make([]APIRepository, 0, len(ps))
	for _, p := range ps {
		out = append(out, APIRepository{
			ID: p.UID, Name: p.Name, DisplayName: p.Spec.DisplayName, URL: p.Spec.URL,
			RefKind: string(p.Spec.DefaultRefKind), Revision: p.Spec.DefaultRevision,
			Credential: p.Spec.CredentialRef, Organisation: p.Organisation, ManagedBy: p.ManagedBy,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// APICredential is a credential's metadata — what the Credentials screen shows, and nothing it does not:
// krow holds no secret value, so there is none to leave out.
type APICredential struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	DisplayName  string   `json:"displayName,omitempty"`
	Type         string   `json:"type"`
	Keys         []string `json:"keys"`
	Secret       string   `json:"secretName"` // the Secret's name, read back for display; never written to a job
	Organisation string   `json:"organisation,omitempty"`
}

func (s *Server) apiCredentials(w http.ResponseWriter, r *http.Request) {
	cs, err := s.Defs.ListCredentials(r.Context(), s.DefaultNamespace, s.scope(r))
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := make([]APICredential, 0, len(cs))
	for _, c := range cs {
		out = append(out, APICredential{
			ID: c.UID, Name: c.Name, DisplayName: c.Spec.DisplayName, Type: string(c.Spec.Type),
			Keys: append([]string{}, c.Spec.Keys...), Secret: c.Spec.SecretName, Organisation: c.Organisation,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// APIInventory is one inventory: its hosts, and which of them have no host key.
type APIInventory struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	DisplayName  string   `json:"displayName,omitempty"`
	Hosts        []string `json:"hosts"`
	MissingKeys  []string `json:"hostsWithoutKey,omitempty"`
	Organisation string   `json:"organisation,omitempty"`
	ManagedBy    string   `json:"managedBy,omitempty"`
}

func (s *Server) apiInventories(w http.ResponseWriter, r *http.Request) {
	items, err := s.Defs.ListInventories(r.Context(), s.DefaultNamespace, s.scope(r))
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := make([]APIInventory, 0, len(items))
	for _, inv := range items {
		row := s.inventoryRow(r, inv)
		out = append(out, APIInventory{
			ID: inv.UID, Name: inv.Name, DisplayName: inv.Spec.DisplayName,
			Hosts: append([]string{}, row.Hosts...), MissingKeys: row.Missing,
			Organisation: inv.Organisation, ManagedBy: inv.ManagedBy,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// APIRuntime is one catalog entry.
type APIRuntime struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	Language    string `json:"language"`
	Version     string `json:"version"`
	Image       string `json:"image"`
	Deprecated  bool   `json:"deprecated,omitempty"`
}

func (s *Server) apiRuntimes(w http.ResponseWriter, r *http.Request) {
	entries := s.Catalog.List()
	out := make([]APIRuntime, 0, len(entries))
	for _, rt := range entries {
		img := rt.Spec.Image
		out = append(out, APIRuntime{
			Name: rt.Metadata.Name, DisplayName: rt.Metadata.DisplayName, Language: rt.Metadata.Language,
			Version: rt.Metadata.Version, Image: img.Repository + "@" + img.Digest, Deprecated: rt.Metadata.Deprecated,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}
