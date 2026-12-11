package demo

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"krow/internal/archive"
	"krow/internal/archive/sqlitearchive"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
	"krow/internal/sqlitex"
	"krow/schema"
)

// The demo data is the only thing exercising most UI branches, so "it covers
// everything" has to be an assertion rather than a claim in a comment. Every test
// below runs the real seeder against a real database — same schema, same inserts,
// same zstd blobs — and then interrogates what came out.

func seeded(t *testing.T) (*store.Store, *sqlitearchive.Store) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()

	db, err := sqlitex.Open(ctx, filepath.Join(dir, "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// The shard directory is the caller's to create — main.go does the same
	// MkdirAll at startup, so the test sets the archive up the way the binary does.
	logsDir := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logsDir, 0o750); err != nil {
		t.Fatalf("create log dir: %v", err)
	}
	arc := sqlitearchive.New(db, logsDir)
	t.Cleanup(func() { arc.Close() })
	defs := store.New(db)

	// Through the same call the composition root makes, so the id under test is the real one rather
	// than a literal that would keep matching after the seed stopped using it.
	org, err := defs.EnsureDefaultOrganisation(ctx)
	if err != nil {
		t.Fatalf("default organisation: %v", err)
	}
	if err := Seed(ctx, defs, arc, 7, org.UID); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return defs, arc
}

// TestEverythingSeededBelongsToAnOrganisation.
//
// The failure, from outside: `--demo` with authentication on, sign in as anything but an administrator,
// and the product is empty. Every seeded row carried no organisation and no scope admits "" — so the
// demo demonstrated a state the real forms have refused to create since migration 0007, and the Library
// screens warned about unassigned entries that were the seeder's own doing.
//
// Asserted through a *scoped* read rather than by comparing the column, because the column is not the
// property that matters: what matters is that a member of that organisation can see it.
func TestEverythingSeededBelongsToAnOrganisation(t *testing.T) {
	defs, _ := seeded(t)
	org, err := defs.EnsureDefaultOrganisation(t.Context())
	if err != nil {
		t.Fatalf("default organisation: %v", err)
	}
	scope := model.ScopeOf(org.UID)

	list, err := defs.List(t.Context(), "", scope)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != len(blueprints()) {
		t.Errorf("a member of the default organisation sees %d of %d seeded definitions",
			len(list), len(blueprints()))
	}
	creds, err := defs.ListCredentials(t.Context(), "", scope)
	if err != nil {
		t.Fatalf("list credentials: %v", err)
	}
	if len(creds) != len(seededCredentials()) {
		t.Errorf("a member sees %d of %d seeded credentials", len(creds), len(seededCredentials()))
	}
	projects, err := defs.ListProjects(t.Context(), "", scope)
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if len(projects) != len(seededProjects()) {
		t.Errorf("a member sees %d of %d seeded repositories", len(projects), len(seededProjects()))
	}
}

// TestEveryDefinitionIsValid is the one that matters most: the demo must not be
// able to create a definition the form would refuse. If it can, the seeded data
// stops being a fair sample of what users can author, and a UI bug hides behind a
// shape nobody can actually make.
func TestEveryDefinitionIsValid(t *testing.T) {
	defs, _ := seeded(t)
	list, err := defs.List(t.Context(), "", model.AllOrganisations())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != len(blueprints()) {
		t.Fatalf("seeded %d definitions, expected %d", len(list), len(blueprints()))
	}
	for _, row := range list {
		// Get, not the listed row: List is shallow (audit PERF-1), and validating a spec with
		// its children stripped refuses things that are actually fine — a pip manager whose
		// requirements live in a child table reads as a manager with nothing to install.
		d, err := defs.Get(t.Context(), row.UID, model.AllOrganisations())
		if err != nil {
			t.Fatalf("get %s: %v", row.Name, err)
		}
		if err := model.ValidateName(d.Name, d.Namespace); err != nil {
			t.Errorf("%s: %v", d.Name, err)
		}
		if err := d.Spec.Validate(); err != nil {
			t.Errorf("%s: %v", d.Name, err)
		}
	}
}

// TestRoundTripsThroughTheStore: the seeder writes through the real store, so a
// field the store cannot persist is a field the demo silently loses. Comparing spec
// hashes catches that — two specs hash equal exactly when they would emit the same
// manifests.
func TestRoundTripsThroughTheStore(t *testing.T) {
	defs, _ := seeded(t)
	for _, bp := range blueprints() {
		got, err := defs.GetByName(t.Context(), bp.definition.Namespace, bp.definition.Name, model.AllOrganisations())
		if err != nil {
			t.Fatalf("get %s: %v", bp.definition.Name, err)
		}
		// The store normalises on write (Defaults), so compare against the
		// normalised spec: the assertion is that normalisation is the ONLY thing
		// storage changes, not that it changes nothing.
		expected := bp.definition.Spec
		expected.Defaults()
		want, err := model.SpecHash(expected)
		if err != nil {
			t.Fatalf("hash %s: %v", bp.definition.Name, err)
		}
		have, err := model.SpecHash(got.Spec)
		if err != nil {
			t.Fatalf("hash stored %s: %v", bp.definition.Name, err)
		}
		if want != have {
			t.Errorf("%s did not survive the store round-trip\n  before: %+v\n   after: %+v",
				bp.definition.Name, bp.definition.Spec, got.Spec)
		}
	}
}

// TestCoversEveryShape walks the seeded definitions and asserts that each closed
// set in the model is fully represented. A missing entry means a screen nobody is
// looking at.
func TestCoversEveryShape(t *testing.T) {
	defs, _ := seeded(t)
	// List is shallow since audit PERF-1 — no parameters, secret refs or argv — and this test is
	// exactly the caller shape that needs the whole spec, so it reads each definition with Get.
	shallow, err := defs.List(t.Context(), "", model.AllOrganisations())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var list []model.Definition
	for _, row := range shallow {
		d, err := defs.Get(t.Context(), row.UID, model.AllOrganisations())
		if err != nil {
			t.Fatalf("get %s: %v", row.Name, err)
		}
		list = append(list, d)
	}

	combos := map[string]bool{}
	managers := map[model.DependencyManager]bool{}
	paramTypes := map[model.ParameterType]bool{}
	egress := map[model.EgressMode]bool{}
	concurrency := map[model.ConcurrencyPolicy]bool{}
	secretTargets := map[model.SecretTargetKind]bool{}
	var suspended, unscheduled, nonUTC, withCache, withCIDRs, withArgs, minimal bool

	for _, d := range list {
		s := d.Spec
		combos[string(s.Code.Kind)+"+"+string(s.Runtime.Kind)] = true
		managers[s.Dependencies.Manager] = true
		egress[s.Network.EgressMode] = true
		for _, p := range s.Parameters {
			paramTypes[p.Type] = true
		}
		for _, r := range s.SecretRefs {
			secretTargets[r.Target] = true
		}
		if s.Schedule != nil {
			concurrency[s.Schedule.ConcurrencyPolicy] = true
			if s.Schedule.TimeZone != "" && s.Schedule.TimeZone != "UTC" {
				nonUTC = true
			}
		} else {
			unscheduled = true
		}
		suspended = suspended || s.Suspend
		withCache = withCache || s.Dependencies.CacheClaim != ""
		withCIDRs = withCIDRs || len(s.Network.AllowCIDRs) > 0
		withArgs = withArgs || len(s.Args) > 0
		// The empty shape: the detail page has to render it without leaving panels
		// that look broken rather than empty.
		if len(s.Parameters) == 0 && len(s.SecretRefs) == 0 && len(s.Env) == 0 &&
			s.Dependencies.Manager == model.DependencyManagerNone {
			minimal = true
		}
	}

	// All six code x runtime combinations. The two axes are orthogonal, so nothing
	// but this assertion forces them to be tried together.
	for _, code := range []model.CodeSourceKind{
		model.CodeSourceSnippet, model.CodeSourceGit, model.CodeSourceInImage,
	} {
		for _, rt := range []model.RuntimeSelectorKind{model.RuntimeCatalog, model.RuntimeCustomImage} {
			key := string(code) + "+" + string(rt)
			if !combos[key] {
				t.Errorf("no seeded definition covers %s", key)
			}
		}
	}
	for _, m := range []model.DependencyManager{
		model.DependencyManagerNone, model.DependencyManagerPip,
		model.DependencyManagerNpm, model.DependencyManagerGo,
	} {
		if !managers[m] {
			t.Errorf("no seeded definition uses package manager %q", m)
		}
	}
	for _, p := range []model.ParameterType{
		model.ParameterTypeString, model.ParameterTypeInt,
		model.ParameterTypeBool, model.ParameterTypeChoice,
	} {
		if !paramTypes[p] {
			t.Errorf("no seeded definition declares a %s parameter", p)
		}
	}
	// No deny-all here, and its absence is the point: Defaults rewrites the legacy value to
	// dns-only on every write, so a seeded deny-all cannot exist — a blueprint claiming one would
	// be describing data the store refuses to hold.
	for _, e := range []model.EgressMode{model.EgressDNSOnly, model.EgressHTTPS, model.EgressAllow} {
		if !egress[e] {
			t.Errorf("no seeded definition uses egress mode %q", e)
		}
	}
	for _, c := range []model.ConcurrencyPolicy{
		model.ForbidConcurrent, model.ReplaceConcurrent, model.AllowConcurrent,
	} {
		if !concurrency[c] {
			t.Errorf("no seeded definition uses concurrency policy %q", c)
		}
	}
	for _, s := range []model.SecretTargetKind{model.SecretTargetEnv, model.SecretTargetFile} {
		if !secretTargets[s] {
			t.Errorf("no seeded definition projects a secret as %q", s)
		}
	}
	for name, present := range map[string]bool{
		"a suspended definition":             suspended,
		"an on-demand definition":            unscheduled,
		"a non-UTC schedule":                 nonUTC,
		"a dependency cache claim":           withCache,
		"explicit egress CIDRs":              withCIDRs,
		"container args":                     withArgs,
		"a definition with no inputs at all": minimal,
	} {
		if !present {
			t.Errorf("the seeded set contains no %s", name)
		}
	}
}

// TestCoversEveryExecutionOutcome: succeeded/failed is a small fraction of what the
// archive records, and every other state renders differently. Each one has to be
// present or the screen that shows it is never looked at.
func TestCoversEveryExecutionOutcome(t *testing.T) {
	_, arc := seeded(t)

	phases := map[archive.Phase]int{}
	logStates := map[archive.LogState]int{}
	triggers := map[archive.Trigger]int{}
	reasons := map[string]int{}
	var noExitCode, retried, neverStarted int

	cursor := ""
	total := 0
	for {
		page, err := arc.List(t.Context(), archive.ExecutionQuery{Limit: 200, Cursor: cursor})
		if err != nil {
			t.Fatalf("list executions: %v", err)
		}
		for _, e := range page.Items {
			total++
			phases[e.Phase]++
			logStates[e.LogState]++
			triggers[e.Trigger]++
			if e.Reason != "" {
				reasons[e.Reason]++
			}
			if e.ExitCode == nil {
				noExitCode++
			}
			if e.RestartCount > 0 {
				retried++
			}
			if e.StartedAt == nil {
				neverStarted++
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	if total < 200 {
		t.Fatalf("only %d executions seeded; the special cases need history to land in", total)
	}
	for _, p := range []archive.Phase{
		archive.PhaseSucceeded, archive.PhaseFailed, archive.PhaseUnknown,
	} {
		if phases[p] == 0 {
			t.Errorf("no execution has phase %q", p)
		}
	}
	// Every log state, because a successful run with unreadable output is a real
	// outcome and conflating it with failure would make the archive lie.
	for _, s := range []archive.LogState{
		archive.LogStateStored, archive.LogStateTruncated, archive.LogStateMissing,
		archive.LogStateFailed, archive.LogStateExpired, archive.LogStateNone,
	} {
		if logStates[s] == 0 {
			t.Errorf("no execution has log state %q", s)
		}
	}
	for _, tr := range []archive.Trigger{archive.TriggerScheduled, archive.TriggerManual} {
		if triggers[tr] == 0 {
			t.Errorf("no execution has trigger %q", tr)
		}
	}
	for _, r := range []string{"DeadlineExceeded", "CreateContainerConfigError", "NodeLost", "Error"} {
		if reasons[r] == 0 {
			t.Errorf("no execution has termination reason %q", r)
		}
	}
	if noExitCode == 0 {
		t.Error("no execution is missing an exit code; a pod that never ran has none, and 0 would be a lie")
	}
	if retried == 0 {
		t.Error("no execution has a restart count; backoffLimit retries must appear as separate rows")
	}
	if neverStarted == 0 {
		t.Error("no execution has a nil StartedAt")
	}
}

// TestRetriesShareAJobAndDifferByPod is the property the archive's key rests on: a
// failed occurrence with backoffLimit 3 is four pods, four rows, one Job.
func TestRetriesShareAJobAndDifferByPod(t *testing.T) {
	_, arc := seeded(t)

	byJob := map[string][]archive.Execution{}
	cursor := ""
	for {
		page, err := arc.List(t.Context(), archive.ExecutionQuery{Limit: 200, Cursor: cursor})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for _, e := range page.Items {
			byJob[e.JobUID] = append(byJob[e.JobUID], e)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	multi := 0
	for jobUID, rows := range byJob {
		if len(rows) < 2 {
			continue
		}
		multi++
		pods := map[string]bool{}
		for _, e := range rows {
			if pods[e.PodUID] {
				t.Errorf("job %s has two rows with the same pod UID %s", jobUID, e.PodUID)
			}
			pods[e.PodUID] = true
		}
		// All but the last attempt must have failed, or there would have been no
		// retry.
		failed := 0
		for _, e := range rows {
			if e.Phase == archive.PhaseFailed {
				failed++
			}
		}
		if failed < len(rows)-1 {
			t.Errorf("job %s has %d rows but only %d failures; a retry implies a failure",
				jobUID, len(rows), failed)
		}
	}
	if multi == 0 {
		t.Error("no job produced more than one attempt")
	}
}

// TestStoredLogsDecompress walks every execution claiming stored output and reads it
// back. It is the end-to-end check on the zstd round-trip and the section split:
// the demo is the only producer of log blobs today, so if this passes the archive's
// write path works.
func TestStoredLogsDecompress(t *testing.T) {
	_, arc := seeded(t)
	ctx := t.Context()

	checked, withInit := 0, 0
	cursor := ""
	for {
		page, err := arc.List(ctx, archive.ExecutionQuery{Limit: 200, Cursor: cursor})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for _, e := range page.Items {
			if e.LogState != archive.LogStateStored && e.LogState != archive.LogStateTruncated {
				// Nothing to read, and asking must fail cleanly rather than return
				// an empty body that looks like a job which printed nothing.
				if _, err := arc.Bundle(ctx, e.ID); err == nil {
					t.Errorf("execution %s has log state %q but a bundle was returned",
						e.ID, e.LogState)
				}
				continue
			}
			bundle, err := arc.Bundle(ctx, e.ID)
			if err != nil {
				t.Fatalf("bundle %s: %v", e.ID, err)
			}
			if len(bundle.Sections) == 0 {
				t.Errorf("execution %s stored logs but has no sections", e.ID)
			}
			for _, sec := range bundle.Sections {
				rc, err := arc.Open(ctx, e.ID, sec.Container)
				if err != nil {
					t.Fatalf("open %s/%s: %v", e.ID, sec.Container, err)
				}
				body, err := io.ReadAll(rc)
				rc.Close()
				if err != nil {
					t.Fatalf("read %s/%s: %v", e.ID, sec.Container, err)
				}
				if len(body) == 0 {
					t.Errorf("execution %s section %s decompressed to nothing", e.ID, sec.Container)
				}
				if sec.IsInit {
					withInit++
				}
			}
			checked++
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if checked == 0 {
		t.Fatal("no execution had stored logs")
	}
	if withInit == 0 {
		t.Error("no execution has an init-container section; deps and git-clone should produce them")
	}
}

// TestSeedRefusesANonEmptyArchive: pointing --demo at real data must be a no-op
// rather than a disaster.
func TestSeedRefusesANonEmptyArchive(t *testing.T) {
	defs, arc := seeded(t)
	err := Seed(t.Context(), defs, arc, 7, "org-anything")
	if !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("second seed returned %v, want ErrNotEmpty", err)
	}
}

// TestSeedIsDeterministic: a demo whose numbers move on every restart is one nobody
// can screenshot, write an e2e assertion against, or compare before and after a
// change.
func TestSeedIsDeterministic(t *testing.T) {
	fingerprint := func() string {
		_, arc := seeded(t)
		page, err := arc.List(t.Context(), archive.ExecutionQuery{Limit: 50})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		out := ""
		for _, e := range page.Items {
			out += fmt.Sprintf("%s|%s|%s|%d;", e.SourceName, e.Phase, e.LogState, e.DurationMS)
		}
		return out
	}
	if a, b := fingerprint(), fingerprint(); a != b {
		t.Error("two seeds produced different histories")
	}
}
