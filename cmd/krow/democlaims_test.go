package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/archive/sqlitearchive"
	"krow/internal/krow/catalog"
	"krow/internal/krow/demo"
	"krow/internal/krow/emit"
	"krow/internal/krow/fakecluster"
	"krow/internal/krow/model"
	"krow/internal/krow/repovars"
	"krow/internal/krow/store"
	"krow/internal/sqlitex"
	"krow/schema"
)

// TestTheDemosCacheClaimsAreProvisionedForItsOrganisation: since SEC-43 a template applies only if its
// cache claim exists and carries its organisation's label, and demo mode re-applies every template at
// every start. Without the claims seeded, the demo logs a refused apply for each template with a cache —
// the first half of this test proves the check is live in the demo wiring, the second that the seed
// satisfies it, through the same newApplier and the same fake cluster main.go uses.
func TestTheDemosCacheClaimsAreProvisionedForItsOrganisation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := sqlitex.Open(ctx, filepath.Join(dir, "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logs, 0o750); err != nil {
		t.Fatal(err)
	}
	defs, arc := store.New(db), sqlitearchive.New(db, logs)
	t.Cleanup(func() { arc.Close() })
	org, err := defs.EnsureDefaultOrganisation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := demo.Seed(ctx, defs, arc, 1, org.UID); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cat := catalog.NewLoader(filepath.Join("..", "..", "catalog"))
	if _, err := cat.Reload(); err != nil {
		t.Fatalf("load the shipped catalog: %v", err)
	}
	const ns = "krow-jobs"
	clients, err := fakecluster.New(ns)
	if err != nil {
		t.Fatal(err)
	}
	applier, _ := newApplier(config{demo: true, jobsNamespace: ns, gitImage: emit.DefaultGitImage}, clients, cat,
		inventoryLookup(defs, repovars.Reader{Namespace: ns}), quiet())

	// Only the templates that name a claim: the others depend on nothing this test seeds, and a fleet
	// inventory would send the applier to DNS.
	var cached []model.Definition
	rows, err := defs.List(ctx, "", model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		d, err := defs.Get(ctx, row.UID, model.AllOrganisations())
		if err != nil {
			t.Fatal(err)
		}
		if d.Spec.Dependencies.CacheClaim != "" {
			cached = append(cached, d)
		}
	}
	if len(cached) == 0 {
		t.Fatal("no demo template names a cache claim; the demo no longer shows the feature")
	}

	for _, d := range cached {
		if _, err := applier.Apply(ctx, d); err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("%s applied with its cache claim missing: %v", d.Name, err)
		}
	}
	if err := seedDemoCacheClaims(ctx, clients, ns, org.UID); err != nil {
		t.Fatalf("seed the claims: %v", err)
	}
	// Twice, because main.go runs it on every start against a fresh fake, and a second call must not fail.
	if err := seedDemoCacheClaims(ctx, clients, ns, org.UID); err != nil {
		t.Fatalf("seed the claims again: %v", err)
	}
	for _, d := range cached {
		if _, err := applier.Apply(ctx, d); err != nil {
			t.Errorf("%s does not apply with the demo's claims seeded: %v", d.Name, err)
		}
	}
}
