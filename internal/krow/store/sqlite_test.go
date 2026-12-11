// Package store had no tests, and the bug that hid there is the reason this file exists.
//
// The store is a projection of model.DefinitionSpec onto tables. A projection that loses a
// field is not caught by anything else in the repository: the emitter has golden tests but
// is handed a spec in memory, the UI has form tests but round-trips through Form rather than
// through SQLite, and both pass while a column is missing. What fails instead is drift
// detection, silently and in production, because the hash written at save time comes from
// the spec as submitted and the hash compared against it comes from the spec as read back.
//
// So the central test here is not "can I read back what I wrote" but "does the spec hash
// survive storage", which is the property the rest of the product actually depends on.
package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/sqlitex"
	"krow/schema"
)

func newTestStore(t *testing.T) *Store {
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
	return New(db)
}

// fullSpec exercises every column and every child table, including the two provenance
// fields, because a spec that leaves fields unset cannot detect a column that drops them.
func fullSpec() model.DefinitionSpec {
	sp := model.DefinitionSpec{
		DisplayName: "Nightly report",
		Description: "Aggregates yesterday's orders.",
		// Present so TestSpecHashSurvivesStorage covers the column: a spec field that does not
		// round-trip is the phantom-drift bug 0002 fixed once already.
		InventoryRef: "edge-fleet",
		Code: model.CodeSource{
			Kind: model.CodeSourceGit,
			Git: &model.GitSource{
				// Every field the git source has, deliberately: TestSpecHashSurvivesStorage is the
				// test that catches a spec field with no column, and it can only catch one the
				// fixture sets. It passed vacuously over `knownHosts` for exactly that reason —
				// see schema/krow/0019_git_known_hosts.sql.
				KnownHosts:        "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample01\n",
				RefKind:           model.GitRefCommit,
				Pinned:            true,
				ProjectRef:        "data-pipelines",
				URL:               "https://github.com/example/data-pipelines.git",
				Revision:          "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13",
				Path:              "etl/customers",
				Entrypoint:        "run.py",
				CredentialRef:     "git-data-pipelines",
				CredentialsSecret: "git-data-pipelines",
				Depth:             1,
			},
		},
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
		Command: []string{"python", "-u"},
		Args:    []string{"--verbose"},
		Parameters: []model.ParameterSpec{
			{Name: "REPORT_DATE", Type: model.ParameterTypeString, Required: true, Description: "which day"},
			{Name: "MODE", Type: model.ParameterTypeChoice, Default: "delta",
				Options: []string{"delta", "full"}},
		},
		Env: []model.EnvVar{{Name: "LOG_LEVEL", Value: "info"}},
		SecretRefs: []model.SecretRef{
			{Name: "db", CredentialRef: "reporting-db", SecretName: "reporting-db", Key: "password",
				Target: model.SecretTargetEnv, EnvName: "DB_PASSWORD"},
			{Name: "api", CredentialRef: "reports-api", SecretName: "reports-api", Key: "token",
				Target: model.SecretTargetFile, MountPath: "/krow/secrets/api-token"},
		},
		Dependencies: model.DependencySpec{
			Manager:      model.DependencyManagerPip,
			Requirements: []string{"requests==2.32.3", "httpx==0.28.1"},
			CacheClaim:   "krow-pip-cache",
		},
		Schedule: &model.ScheduleSpec{
			Cron: "17 2 * * *", TimeZone: "Europe/Paris",
			ConcurrencyPolicy:       model.ForbidConcurrent,
			StartingDeadlineSeconds: new(int64(300)),
		},
		// All three lists non-empty and of three different lengths. The lengths
		// differ on purpose: the three share one table with a `kind` column, so equal-length lists
		// would not catch a loader that ordered by ordinal alone and interleaved them. Every field is
		// set, which is what makes a field added without a column fail this test rather than pass it.
		Trigger: model.TriggerSpec{
			Events:    []string{"push", "pull_request"},
			Refs:      []string{"main", "release/*", "refs/tags/v*"},
			Actions:   []string{"opened"},
			FollowRef: true,
		},
		Execution: model.ExecutionPolicy{
			BackoffLimit:            new(int32(2)),
			ActiveDeadlineSeconds:   new(int64(3600)),
			TTLSecondsAfterFinished: new(int32(21600)),
		},
		Resources: model.ResourceRequirements{
			CPURequest: "250m", CPULimit: "2", MemoryRequest: "256Mi", MemoryLimit: "1Gi",
		},
		ServiceAccountName: "krow-job-default",
		Network: model.NetworkPolicySpec{
			EgressMode: model.EgressAllow,
			AllowCIDRs: []string{"10.0.0.0/8", "192.168.1.0/24"},
			AllowPorts: []model.PortRange{
				{Protocol: "TCP", Port: 443},
				{Protocol: "TCP", Port: 5432, EndPort: new(int32(5439))},
			},
		},
		// Every placement column, each list with more than one entry so the ordinals are exercised:
		// a toleration with seconds and one without (NULL), an affinity with several values, one
		// with none (Exists) — the newline join must read back nil there, not [""].
		Placement: model.PlacementSpec{
			NodeSelector: []model.NodeLabel{{Key: "kubernetes.io/os", Value: "linux"}, {Key: "pool", Value: "batch"}},
			Tolerations: []model.Toleration{
				{Key: "dedicated", Operator: model.TolerationEqual, Value: "batch", Effect: model.TaintNoSchedule},
				{Key: "node.kubernetes.io/unreachable", Operator: model.TolerationExists,
					Effect: model.TaintNoExecute, TolerationSeconds: new(int64(30))},
			},
			NodeAffinity: []model.NodeSelectorRequirement{
				{Key: "kubernetes.io/hostname", Operator: model.NodeNotIn, Values: []string{"node-1", "node-2"}},
				{Key: "gpu", Operator: model.NodeExists},
			},
		},
	}
	sp.Defaults()
	return sp
}

// TestSpecHashSurvivesStorage is the one that matters.
//
// The stored spec_hash is stamped onto every emitted object; the hash recomputed from a
// read-back definition is what drift detection compares against it. If storage loses a field
// the two disagree for a definition nobody has touched, and a drift signal that fires on
// unchanged definitions is one people learn to ignore.
//
// This failed before schema/krow/0002_provenance.sql: GitSource.ProjectRef,
// GitSource.CredentialRef and SecretRef.CredentialRef were part of the spec and of its hash,
// and had no columns.
func TestSpecHashSurvivesStorage(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	spec := fullSpec()
	want, err := model.SpecHash(spec)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}

	d := model.Definition{Spec: spec}
	d.Name, d.Namespace = "nightly-report", "krow-jobs"
	created, err := s.Create(ctx, d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := model.SpecHash(created.Spec)
	if err != nil {
		t.Fatalf("hash of stored spec: %v", err)
	}
	if got != want {
		t.Errorf("spec hash changed across storage:\n  submitted %s\n  read back %s", want, got)
	}

	// And the column the store recorded must agree with both, since that is the value the
	// emitter stamps on the objects.
	stored, err := s.SpecHashOf(ctx, created.UID)
	if err != nil {
		t.Fatalf("read stored hash: %v", err)
	}
	if stored != want {
		t.Errorf("stored spec_hash = %s, want %s", stored, want)
	}
}

// TestProvenanceRoundTrips asserts the fields by name as well as by hash, so a failure says
// which one was lost rather than only that something was.
func TestProvenanceRoundTrips(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace = "etl-customers", "krow-jobs"
	created, err := s.Create(ctx, d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	g := created.Spec.Code.Git
	if g == nil {
		t.Fatal("git source was lost entirely")
	}
	if g.ProjectRef != "data-pipelines" {
		t.Errorf("git projectRef = %q, want data-pipelines", g.ProjectRef)
	}
	if g.CredentialRef != "git-data-pipelines" {
		t.Errorf("git credentialRef = %q, want git-data-pipelines", g.CredentialRef)
	}
	if g.CredentialsSecret != "git-data-pipelines" {
		t.Errorf("git credentialsSecret = %q", g.CredentialsSecret)
	}
	if len(created.Spec.SecretRefs) != 2 {
		t.Fatalf("got %d secret refs", len(created.Spec.SecretRefs))
	}
	for _, ref := range created.Spec.SecretRefs {
		if ref.CredentialRef == "" {
			t.Errorf("secret ref %q lost its credential reference", ref.Name)
		}
	}
}

// Every test in this package builds on fullSpec, so a fixture the product would refuse is a
// fixture that quietly tests persistence of an impossible row — and the next person to add
// validation to a store test debugs the fixture instead of their change.
func TestTheFullFixtureIsAValidDefinition(t *testing.T) {
	spec := fullSpec()
	spec.Defaults()
	if err := spec.Validate(); err != nil {
		t.Errorf("fullSpec is not a definition krow would accept: %v", err)
	}
}

// TestTheTriggerRoundTripsInOrder asserts the trigger by name as well as by hash.
//
// The hash test above would catch a lost field but not say which, and this one exists for the specific
// failure the shared table invites: events and refs live in one `definition_trigger` with a `kind`
// column, so a loader ordering by ordinal alone interleaves them into each other's lists. The order
// within each list is what the author wrote and is what the forge's deliveries are matched against.
func TestTheTriggerRoundTripsInOrder(t *testing.T) {
	s := newTestStore(t)

	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace = "nightly-report", "krow-jobs"
	created, err := s.Create(context.Background(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	tr := created.Spec.Trigger
	if got := strings.Join(tr.Events, ","); got != "push,pull_request" {
		t.Errorf("trigger events = %q, want %q in that order", got, "push,pull_request")
	}
	if got := strings.Join(tr.Actions, ","); got != "opened" {
		t.Errorf("trigger actions = %q; without it a pull request launches three times", got)
	}
	if got := strings.Join(tr.Refs, ","); got != "main,release/*,refs/tags/v*" {
		t.Errorf("trigger refs = %q, want %q in that order", got, "main,release/*,refs/tags/v*")
	}
	if !tr.FollowRef {
		t.Error("followRef was lost, so a pipeline would silently run the pinned revision instead " +
			"of the commit that was pushed")
	}
}

// TestACredentialBoundToARuntimeCountsAsUsed is a regression test for the wrong answer in the worst
// direction.
//
// A credential is referenced from three places: a secret ref, the git source's column, and — since
// migration 0011 — a runtime credential binding. This function read the first two, so a job bound to a
// machine credential through a contribution did not count as using it. Its caller used the answer to
// refuse deleting a credential in use, so forgetting the SSH identity an entire playbook authenticates
// with was permitted silently, while forgetting a credential merely mounted as a file was refused.
func TestACredentialBoundToARuntimeCountsAsUsed(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	spec := fullSpec()
	// Only a runtime binding, and no secret ref naming it: the case that was invisible.
	spec.SecretRefs = nil
	spec.Credentials = []model.CredentialBinding{{
		Contribution: "machine-identity", CredentialRef: "fleet-ssh",
		SecretName: "krow-cred-fleet-ssh", Keys: []string{"username", "ssh-privatekey"},
	}}
	d := model.Definition{Spec: spec}
	d.Name, d.Namespace = "converge-edge", "krow-jobs"
	if _, err := s.Create(ctx, d); err != nil {
		t.Fatalf("create: %v", err)
	}

	used, err := s.DefinitionsUsingCredential(ctx, "krow-jobs", "fleet-ssh")
	if err != nil {
		t.Fatalf("DefinitionsUsingCredential: %v", err)
	}
	if len(used) != 1 || used[0] != "converge-edge" {
		t.Errorf("used = %v, want [converge-edge]: a runtime credential binding is a reference, and "+
			"missing it means the screen offers to delete the credential a playbook logs in with "+
			"without saying anything would break", used)
	}

	// And a credential nothing names still comes back empty, or every row would warn about everything.
	if used, err := s.DefinitionsUsingCredential(ctx, "krow-jobs", "not-referenced"); err != nil || len(used) != 0 {
		t.Errorf("used = %v (err %v), want none", used, err)
	}
}

// TestUpdateBumpsGenerationAndGuardsConcurrency covers the optimistic lock, which is what
// keeps two editors from silently overwriting each other.
func TestUpdateBumpsGenerationAndGuardsConcurrency(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace = "nightly-report", "krow-jobs"
	created, err := s.Create(ctx, d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Generation != 1 {
		t.Errorf("generation after create = %d, want 1", created.Generation)
	}

	spec := created.Spec
	spec.DisplayName = "Renamed"
	updated, err := s.Update(ctx, created.UID, spec, created.Generation)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Generation != 2 {
		t.Errorf("generation after update = %d, want 2", updated.Generation)
	}
	if updated.CreationTimestamp != created.CreationTimestamp {
		t.Errorf("update must not move the creation timestamp: %v -> %v",
			created.CreationTimestamp, updated.CreationTimestamp)
	}

	// A second writer holding the stale generation must be refused, not merged.
	if _, err := s.Update(ctx, created.UID, spec, created.Generation); !errors.Is(err, port.ErrConflict) {
		t.Errorf("stale update error = %v, want ErrConflict", err)
	}
}

// TestUpdateReplacesChildrenRatherThanAccumulating: Update deletes and reinserts the row, so
// a child table that is not cascaded would leave the old parameters behind and the definition
// would grow a duplicate on every save.
func TestUpdateReplacesChildrenRatherThanAccumulating(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace = "nightly-report", "krow-jobs"
	created, err := s.Create(ctx, d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	spec := created.Spec
	updated, err := s.Update(ctx, created.UID, spec, created.Generation)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(updated.Spec.Parameters) != len(created.Spec.Parameters) {
		t.Errorf("parameters after an unchanged save = %d, want %d",
			len(updated.Spec.Parameters), len(created.Spec.Parameters))
	}
	if len(updated.Spec.SecretRefs) != len(created.Spec.SecretRefs) {
		t.Errorf("secret refs after an unchanged save = %d, want %d",
			len(updated.Spec.SecretRefs), len(created.Spec.SecretRefs))
	}
	if len(updated.Spec.Network.AllowPorts) != len(created.Spec.Network.AllowPorts) {
		t.Errorf("egress ports after an unchanged save = %d, want %d",
			len(updated.Spec.Network.AllowPorts), len(created.Spec.Network.AllowPorts))
	}
}

// TestDefinitionsUsingCredential backs the refusal on the Credentials screen. Both reference
// paths must be found: a secret reference and a git credential.
func TestDefinitionsUsingCredential(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace = "etl-customers", "krow-jobs"
	if _, err := s.Create(ctx, d); err != nil {
		t.Fatalf("create: %v", err)
	}

	for _, tc := range []struct {
		credential string
		want       bool
	}{
		{"reporting-db", true},       // via a secret reference
		{"git-data-pipelines", true}, // via the git source
		{"finance-signing", false},   // referenced by nothing
	} {
		used, err := s.DefinitionsUsingCredential(ctx, "krow-jobs", tc.credential)
		if err != nil {
			t.Fatalf("lookup %s: %v", tc.credential, err)
		}
		if got := len(used) > 0; got != tc.want {
			t.Errorf("credential %s used = %v (%v), want %v", tc.credential, got, used, tc.want)
		}
	}
}

// TestMigrationsAreSafeToRerun: the process re-runs Migrate on every start, and migration 2
// contains ALTER TABLE ADD COLUMN, which SQLite cannot express idempotently. Without the
// version check in sqlitex.Migrate this is a crash loop on the second boot.
func TestMigrationsAreSafeToRerun(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := sqlitex.Open(ctx, path, sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	for i := range 3 {
		if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
			t.Fatalf("migrate pass %d: %v", i+1, err)
		}
	}
	components, err := sqlitex.AppliedComponents(ctx, db)
	if err != nil {
		t.Fatalf("applied components: %v", err)
	}
	if components["krow"] < 2 {
		t.Errorf("krow schema version = %d, want at least 2", components["krow"])
	}
	if components["archive"] < 1 {
		t.Errorf("archive schema version = %d, want at least 1", components["archive"])
	}

	// And the store must still work afterwards, which is the thing a migration test is
	// really asserting.
	s := New(db)
	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace = "after-migration", "krow-jobs"
	if _, err := s.Create(ctx, d); err != nil {
		t.Fatalf("create after re-running migrations: %v", err)
	}
}

// owned creates a definition belonging to an organisation.
func owned(t *testing.T, s *Store, name, org string) model.Definition {
	t.Helper()
	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace, d.Organisation = name, "krow-jobs", org
	got, err := s.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return got
}

// TestOwnershipIsStoredAndSurvivesAnUpdate is the bug this closes, and it was worse than reported.
//
// Migration 0004 declared organisation_id on definition, credential and project. Nothing ever wrote
// it: the column defaulted to ” and every definition was unowned for ever, so the organisation
// screens managed memberships that governed nothing. The audit recorded this as "Update clears the
// column", which was the wrong diagnosis — there was never anything in it to clear.
//
// Update rebuilds the row with DELETE+INSERT, so the second half of this test is the part that would
// silently regress: ownership lives on the envelope and Update copies the envelope, and if that ever
// stops being true a definition changes hands on the next save.
func TestOwnershipIsStoredAndSurvivesAnUpdate(t *testing.T) {
	s := newTestStore(t)
	d := owned(t, s, "in-org-a", "org-a")
	if d.Organisation != "org-a" {
		t.Fatalf("Organisation = %q after create", d.Organisation)
	}

	spec := d.Spec
	spec.Description = "edited"
	updated, err := s.Update(t.Context(), d.UID, spec, d.Generation)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Organisation != "org-a" {
		t.Errorf("Organisation = %q after an update; the DELETE+INSERT dropped it", updated.Organisation)
	}
}

// TestAnEditAndAMoveInTheSameSaveKeepBoth, which is what the edit form now does in two statements.
//
// Update takes a spec and a generation and never an owner, so a save that also changes the organisation is
// necessarily two writes. The order is Update then SetOrganisation, and the reason is the *other* order:
// Update rebuilds the row from the envelope it read, so a move applied first would be read back and rewritten
// — the move would land, then quietly revert, and the screen would say the job had been saved.
//
// The generation must move exactly once. Ownership is not part of the spec, so a move is not a new generation
// of the thing that reaches the cluster; two bumps for one save would present as drift against a CronJob that
// nothing has changed.
func TestAnEditAndAMoveInTheSameSaveKeepBoth(t *testing.T) {
	s := newTestStore(t)
	d := owned(t, s, "moving-job", "org-a")

	spec := d.Spec
	spec.Description = "edited in the same save that moved it"
	updated, err := s.Update(t.Context(), d.UID, spec, d.Generation)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := s.SetOrganisation(t.Context(), d.UID, "org-b"); err != nil {
		t.Fatalf("set organisation: %v", err)
	}

	got, err := s.Get(t.Context(), d.UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Organisation != "org-b" {
		t.Errorf("Organisation = %q, want org-b: the move did not stick", got.Organisation)
	}
	if got.Spec.Description != spec.Description {
		t.Errorf("Description = %q, want the edited text: the move overwrote the save",
			got.Spec.Description)
	}
	if got.Generation != d.Generation+1 {
		t.Errorf("Generation = %d, want %d — one save is one generation, and a move is not one at all",
			got.Generation, updated.Generation)
	}
}

// TestOwnershipIsNotPartOfTheSpecHash is the reason Organisation lives on ObjectMeta.
//
// In Spec it would be covered by SpecHash, so moving a definition between organisations would change
// its hash, re-emit its manifests and register as drift — an administrative act rewriting what reaches
// the cluster. Ownership decides who may see the object, not what it does.
func TestOwnershipIsNotPartOfTheSpecHash(t *testing.T) {
	s := newTestStore(t)
	a := owned(t, s, "job-a", "org-a")
	b := owned(t, s, "job-b", "org-b")

	ha, err := model.SpecHash(a.Spec)
	if err != nil {
		t.Fatal(err)
	}
	hb, err := model.SpecHash(b.Spec)
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Error("two definitions differing only in ownership produced different spec hashes; " +
			"moving one between organisations would re-emit its manifests")
	}
}

// TestAScopedListReturnsOnlyWhatItAdmits: the filter is in SQL, so a row outside the scope is never in
// memory in this process — one fewer place for it to reach a log line or an error message from.
func TestAScopedListReturnsOnlyWhatItAdmits(t *testing.T) {
	s := newTestStore(t)
	owned(t, s, "job-a", "org-a")
	owned(t, s, "job-b", "org-b")
	owned(t, s, "job-none", "")

	names := func(scope model.Scope) []string {
		list, err := s.List(t.Context(), "", scope)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		var out []string
		for _, d := range list {
			out = append(out, d.Name)
		}
		slices.Sort(out)
		return out
	}

	if got := names(model.AllOrganisations()); len(got) != 3 {
		t.Errorf("unrestricted list = %v, want all three", got)
	}
	// Only its own. This asserted "plus the unowned one" until migration 0007 gave every row an
	// organisation and model.ScopeOf stopped admitting "" — see both for why the leniency was needed and
	// why it no longer is.
	got := names(model.ScopeOf("org-a"))
	if len(got) != 1 || got[0] != "job-a" {
		t.Errorf("org-a list = %v, want job-a alone", got)
	}
}

// TestTheZeroScopeListsNothing is the fail-closed half, and it guards a specific SQL trap: `IN ()` is a
// syntax error in SQLite, so the tempting shortcut is to build no clause at all — which returns
// *everything*. That inversion is the one mistake this whole mechanism exists to prevent.
func TestTheZeroScopeListsNothing(t *testing.T) {
	s := newTestStore(t)
	owned(t, s, "job-a", "org-a")
	owned(t, s, "job-none", "")

	var zero model.Scope
	list, err := s.List(t.Context(), "", zero)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("the zero Scope returned %d rows; a careless call site must show nothing, not "+
			"everything", len(list))
	}
}

// TestAnInvisibleDefinitionReadsAsNotFound: never as forbidden.
//
// "Forbidden" confirms that something exists, which hands an enumeration oracle to exactly the person
// the scope is keeping out — and for the caller the two are the same fact: there is nothing there for
// them. Asserted on both read paths, because Get and GetByName are reached from different screens.
func TestAnInvisibleDefinitionReadsAsNotFound(t *testing.T) {
	s := newTestStore(t)
	d := owned(t, s, "secret-job", "org-b")
	scope := model.ScopeOf("org-a")

	if _, err := s.Get(t.Context(), d.UID, scope); !errors.Is(err, port.ErrNotFound) {
		t.Errorf("Get err = %v, want ErrNotFound", err)
	}
	if _, err := s.GetByName(t.Context(), d.Namespace, d.Name, scope); !errors.Is(err, port.ErrNotFound) {
		t.Errorf("GetByName err = %v, want ErrNotFound", err)
	}
	// And it is genuinely there for somebody who may see it, or the test above would pass on an
	// empty database.
	if _, err := s.Get(t.Context(), d.UID, model.ScopeOf("org-b")); err != nil {
		t.Errorf("a member of org-b could not read it: %v", err)
	}
}

// TestTheAdoptionMigrationKeepsEverythingButTheMarker is migration 0033, through the real store.
//
// Job templates stopped being custom resources on 2026-11-17. The migration hands every row the
// Definition reconciler had created to the screen, and what it must NOT move is what the history and
// the cluster are keyed on: the id (archive.execution.source_key), the generation (the edit form's
// optimistic concurrency), the spec hash (the CronJob's annotation) and updated_at (nobody changed the
// job). A delete-and-recreate would have passed a "the row is editable" test and orphaned every run.
func TestTheAdoptionMigrationKeepsEverythingButTheMarker(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace = "gitops-owned", "krow-jobs"
	created, err := s.Create(ctx, d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// The row as v0.3.0's reconciler left it.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE definition SET managed_by = 'krow-system/gitops-owned' WHERE id = ?`, created.UID); err != nil {
		t.Fatal(err)
	}
	type envelope struct {
		id, managedBy string
		generation    int64
		updatedAt     int64
	}
	read := func() envelope {
		var e envelope
		if err := s.db.QueryRowContext(ctx,
			`SELECT id, managed_by, generation, updated_at FROM definition WHERE name = ?`, d.Name).
			Scan(&e.id, &e.managedBy, &e.generation, &e.updatedAt); err != nil {
			t.Fatalf("read the row: %v", err)
		}
		return e
	}
	before := read()
	hashBefore, err := model.SpecHash(created.Spec)
	if err != nil {
		t.Fatal(err)
	}

	body, err := schema.Meta.ReadFile("krow/0033_adopt_definitions.sql")
	if err != nil {
		t.Fatalf("read the migration: %v", err)
	}
	stmt := string(body)
	stmt = stmt[strings.Index(stmt, "UPDATE definition"):]
	stmt = stmt[:strings.Index(stmt, ";")]
	if _, err := s.db.ExecContext(ctx, stmt); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	after := read()
	if after.managedBy != "" {
		t.Errorf("managed_by = %q after the migration, want empty", after.managedBy)
	}
	if after.id != before.id || after.generation != before.generation || after.updatedAt != before.updatedAt {
		t.Errorf("the migration moved the envelope: before %+v, after %+v", before, after)
	}
	got, err := s.Get(ctx, created.UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if hash, _ := model.SpecHash(got.Spec); hash != hashBefore {
		t.Errorf("spec hash moved: %s, want %s — the CronJob would read as drifted", hash, hashBefore)
	}

	// The first save after the upgrade: the form posts back the generation it read.
	if _, err := s.Update(ctx, got.UID, got.Spec, got.Generation); err != nil {
		t.Errorf("the first save after adoption was refused: %v", err)
	}

	// And nothing writes the marker any more, even when a caller sets it.
	again := model.Definition{Spec: fullSpec()}
	again.Name, again.Namespace, again.ManagedBy = "set-by-mistake", "krow-jobs", "krow/whatever"
	if _, err := s.Create(ctx, again); err != nil {
		t.Fatalf("create: %v", err)
	}
	var marker string
	if err := s.db.QueryRowContext(ctx,
		`SELECT managed_by FROM definition WHERE name = 'set-by-mistake'`).Scan(&marker); err != nil {
		t.Fatal(err)
	}
	if marker != "" {
		t.Errorf("Create stored managed_by %q; no definition is declared by a custom resource any more", marker)
	}
}

// TestUpdateProjectRewritesTheSpecAndNothingElse.
//
// The three fields it must not touch are excluded by the SQL rather than by a caller's discipline,
// and each has a different consequence if it moves. The **name** is what every definition authored
// from the repository recorded as its provenance — `git_project_ref`, which DefinitionsUsingProject
// reads and the repository page lists — so a rename empties that list instead of following it, and
// the mirrored ConfigMap is called after it too. The **organisation** is who may see the row: since
// migration 0007 no scope admits `""`, so a repository moved by a submission is a repository the
// person who moved it can no longer open. The **namespace** is where the emitted objects go.
//
// Asserted through the store because that is where the guarantee lives: ui.updateProject reads the
// stored row and overwrites only Spec, but a handler is a caller and callers are replaceable.
func TestUpdateProjectRewritesTheSpecAndNothingElse(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	p, err := s.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{
			Name: "infra", Namespace: "krow-jobs", Organisation: "platform",
		},
		Spec: model.ProjectSpec{
			URL: "https://github.com/acme/infra.git", DefaultRevision: "master",
			Description: "before", CredentialRef: "git-infra",
		},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// A caller that has changed everything it could reach, including the three it must not.
	edited := p
	edited.Name = "renamed"
	edited.Namespace = "elsewhere"
	edited.Organisation = "another-org"
	edited.Spec.URL = "https://github.com/acme/infrastructure.git"
	edited.Spec.DefaultRevision = "main"
	edited.Spec.Description = "after"
	edited.Spec.DisplayName = "Infrastructure"
	edited.Spec.DefaultPath = "terraform"
	edited.Spec.DefaultEntrypoint = "main.tf"
	edited.Spec.CredentialRef = ""
	if err := s.UpdateProject(ctx, edited); err != nil {
		t.Fatalf("update: %v", err)
	}

	got, err := s.GetProject(ctx, p.UID, model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "infra" || got.Namespace != "krow-jobs" || got.Organisation != "platform" {
		t.Errorf("identity moved: name=%q namespace=%q organisation=%q",
			got.Name, got.Namespace, got.Organisation)
	}
	if got.Spec.URL != edited.Spec.URL || got.Spec.DefaultRevision != "main" ||
		got.Spec.Description != "after" || got.Spec.DisplayName != "Infrastructure" ||
		got.Spec.DefaultPath != "terraform" || got.Spec.DefaultEntrypoint != "main.tf" {
		t.Errorf("the spec was not rewritten: %+v", got.Spec)
	}
	// Cleared and not left behind: dropping the credential is how a repository becomes public
	// again, and a merge-shaped update would make that impossible to express.
	if got.Spec.CredentialRef != "" {
		t.Errorf("credential_ref = %q, want it cleared", got.Spec.CredentialRef)
	}
}

// TestUpdatingAProjectThatIsGoneIsNotFound, rather than a silent success.
//
// `UPDATE … WHERE id = ?` affects no rows for an id that does not exist, which SQLite reports as
// success. A handler that redirected on that would tell somebody their correction was saved after
// another session had forgotten the repository.
func TestUpdatingAProjectThatIsGoneIsNotFound(t *testing.T) {
	s := newTestStore(t)
	err := s.UpdateProject(context.Background(), model.Project{
		ObjectMeta: model.ObjectMeta{UID: "01JZZZZZZZZZZZZZZZZZZZZZZZ", Name: "gone"},
		Spec:       model.ProjectSpec{URL: "https://example.com/x.git"},
	})
	if !errors.Is(err, port.ErrNotFound) {
		t.Errorf("err = %v, want port.ErrNotFound", err)
	}
}
