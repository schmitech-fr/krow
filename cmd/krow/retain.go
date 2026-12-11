package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"krow/internal/archive/retain"
	"krow/internal/archive/sqlitearchive"
	"krow/internal/krow/store"
	"krow/internal/sqlitex"
)

// The retention pass, as a mode of this binary rather than a loop inside the server.
//
// This is the product's own rule applied to itself. Deleting old logs on a schedule is exactly
// the shape of work krow exists to compile into a CronJob, so implementing it as an in-process
// timer would have meant shipping the one component the README says the product does not have
// — and the chart would have had to explain why the reaper rule has an exception in it. Instead
// the chart installs a CronJob (see deploy/helm/krow/templates/retention-cronjob.yaml),
// kube-controller-manager triggers it, and if krow is switched off retention stops happening to
// an archive that is also not growing.
//
// It runs in the same image because it needs the same zstd codec and the same schema
// expectations, and a second image would be a second thing to keep digest-pinned.

// retainOnce opens the archive read-write, runs one pass and returns.
//
// Deliberately does NOT migrate. A retention pod runs beside a krow that owns the schema, and
// two processes racing migrations on one SQLite file is a way to corrupt it for no benefit —
// so this verifies the schema is there and refuses if it is not, naming the fix.
func retainOnce(ctx context.Context, cfg config, logDays, metaDays, activityDays int, logger *slog.Logger) error {
	if logDays < 0 {
		return fmt.Errorf("-retain-log-days must not be negative, got %d", logDays)
	}
	if activityDays < 0 {
		return fmt.Errorf("-retain-activity-days must not be negative, got %d", activityDays)
	}
	if metaDays < 0 {
		return fmt.Errorf("-retain-meta-days must not be negative, got %d", metaDays)
	}
	// The ordering rule, refused rather than silently reordered: a history row whose logs still
	// exist is the only pointer to them, and deleting it strands compressed bytes no later pass
	// can find — the exact leak the unlink-then-expire ordering exists to prevent, reintroduced
	// through configuration.
	if metaDays > 0 && (logDays == 0 || metaDays < logDays) {
		return fmt.Errorf("-retain-meta-days=%d must be at least -retain-log-days=%d: deleting a "+
			"history row before its logs strands the log bytes with no pointer left to find them",
			metaDays, logDays)
	}

	// No MkdirAll: a retention pass that has to create the data directory is a retention pass
	// pointed at the wrong volume, and silently making an empty archive there would report
	// success for having deleted nothing.
	metaPath := filepath.Join(cfg.dataDir, "meta.db")
	if _, err := os.Stat(metaPath); err != nil {
		return fmt.Errorf("retention found no archive at %s: check --data-dir points at the "+
			"volume krow writes to. Retention never creates an archive, because an empty one "+
			"would look like a successful pass with nothing to delete: %w", metaPath, err)
	}

	db, err := sqlitex.Open(ctx, metaPath, sqlitex.RoleMeta)
	if err != nil {
		return err
	}
	defer db.Close()

	components, err := sqlitex.AppliedComponents(ctx, db)
	if err != nil {
		return fmt.Errorf("read the schema version of %s: %w", metaPath, err)
	}
	if components["archive"] < 1 {
		return fmt.Errorf("the archive at %s has no schema applied (components: %v). Start krow "+
			"first: it owns the migrations, and running them from here would mean two processes "+
			"racing them on one SQLite file", metaPath, components)
	}

	arc := sqlitearchive.New(db, filepath.Join(cfg.dataDir, "logs"))
	defer arc.Close()

	policy := retain.Policy{
		Logs:     time.Duration(logDays) * 24 * time.Hour,
		Metadata: time.Duration(metaDays) * 24 * time.Hour,
	}
	if logDays == 0 {
		logger.Warn("retention is running with -retain-log-days=0: past days will be sealed and " +
			"no logs will be deleted. If the volume is filling, this is why.")
	}

	now := time.Now().UTC()
	res, err := retain.Run(ctx, arc, policy, now, logger)
	if err != nil {
		return err
	}
	// The Activity Stream lives in the same file, and every launch adds to it (audit PERF-7). Its own
	// horizon rather than metaDays: the stream is the audit trail — who changed what — and an operator
	// who keeps run history for a month may well want a year of it. Skipped on an install older than
	// the table, for the reason this pass never migrates.
	var prunedActivity int64
	if activityDays > 0 && components["krow"] >= 30 {
		prunedActivity, err = store.New(db).PruneActivity(ctx, now.Add(-time.Duration(activityDays)*24*time.Hour))
		if err != nil {
			return err
		}
	}
	// Logged as one line naming the days, because a CronJob's whole output is what `kubectl
	// logs` shows and "dropped 3 shards" is not something anyone can check against the disk.
	logger.Info("retention finished",
		"sealedDays", res.Sealed, "droppedDays", res.Dropped,
		"expiredRows", res.Expired, "repairedRows", res.Repaired,
		"deletedExecutions", res.DeletedExecutions, "prunedActivity", prunedActivity,
		"dataDir", cfg.dataDir, "logDays", logDays, "metaDays", metaDays, "activityDays", activityDays)
	return nil
}
