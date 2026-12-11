// Package retain is log retention: one pass, no timer.
//
// It exists as a function rather than as a loop because of the product's own rule. A reaper
// inside krow would be a component that has to be alive for the archive to stay within its
// volume, and the thing that triggers work on a schedule is already installed in every cluster
// this runs in. So this package is the *body* of a retention pass; kube-controller-manager
// owns the "when", through a CronJob the chart installs.
//
// That also decides the failure model. There is no queue, no attempt counter and no state
// carried between passes: every pass reads the truth out of the shard index and does whatever
// is outstanding, so a pass that dies halfway is fixed by the next one rather than resumed.
// The recovery is not incidental — see the note on Run about the window between unlinking a
// file and expiring the rows that pointed at it.
package retain

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"krow/internal/archive"
)

// Store is the archive, narrowed to what a retention pass may do.
//
// Deliberately not archive.ShardStore plus archive.ExecutionStore: those would hand this
// package Put, Get, List and Ensure. A component whose entire job is deleting data should be
// unable to write any, and the way to say that in Go is a smaller interface.
type Store interface {
	ListShards(ctx context.Context) ([]archive.Shard, error)
	Seal(ctx context.Context, day string) error
	Drop(ctx context.Context, day string) error
	ExpireLogs(ctx context.Context, day string) (int64, error)
	// DeleteExecutionsBefore removes execution rows created before the cutoff, together with
	// their children — the parameter and notification rows live in a different schema component
	// with no foreign key (audit INFRA-4), so "together" is this method's promise, not the
	// database's.
	DeleteExecutionsBefore(ctx context.Context, before time.Time) (int64, error)
}

// Policy is how long output is kept.
type Policy struct {
	// Logs is the age past which a day's shard file is deleted. Zero disables dropping
	// entirely — the pass then only seals, which is useful for an operator who wants the
	// bookkeeping without the deletion.
	Logs time.Duration
	// Metadata is the age past which the execution *rows* — the history itself — are deleted,
	// children included. Zero keeps them for ever, which is the default and was the only
	// behaviour before this existed (audit INFRA-3): rows are small, and a year of them is a
	// query away from being a report.
	//
	// It must not be shorter than Logs, and the flag layer refuses that combination: deleting a
	// row whose shard still holds its logs would leave compressed bytes no pass can ever find,
	// because the row was the only pointer to them.
	Metadata time.Duration
}

// Result is what a pass did, for the log line and for the tests.
//
// Days rather than counts, because "dropped 3 shards" is not something anyone can check and
// "dropped 2026-06-01, 2026-06-02, 2026-06-03" is.
type Result struct {
	Sealed  []string
	Dropped []string
	// Expired is the number of execution rows moved to log_state='expired'.
	Expired int64
	// Repaired is the subset of Expired that belonged to shards already marked dropped by an
	// earlier pass — the crash-window recovery. Counted separately because it is not zero on
	// a healthy install by accident: it is zero, and a non-zero value means a previous pass
	// died between the unlink and the update.
	Repaired int64
	// DeletedExecutions is how many history rows the metadata policy removed, children included
	// by construction.
	DeletedExecutions int64
}

// Run performs one pass.
//
// Order within a day is unlink, then expire, and it is the one thing here that must not be
// reversed. The two are not atomic — one is a filesystem operation and the other a SQL
// UPDATE — so one of the two possible half-states has to be chosen:
//
//   - expire first, then unlink: a crash leaves rows saying "expired" while the file is still
//     on disk. The bytes are unreferenced, nothing will ever look at them again, and no later
//     pass can find them because the shard index says the day is still fine. That is a leak
//     that grows until someone reads the disk usage by hand.
//   - unlink first, then expire: a crash leaves rows pointing at a file that is gone. The UI
//     reports "logs could not be read" for those runs, which is wrong but honest, and the
//     shard row already says dropped — so the next pass finds them and fixes them.
//
// The second is recoverable and the first is not, which is why archive.ShardStore documents
// the ordering and why this function re-expires days that are already dropped.
func Run(ctx context.Context, s Store, p Policy, now time.Time, logger *slog.Logger) (Result, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var out Result

	shards, err := s.ListShards(ctx)
	if err != nil {
		return out, fmt.Errorf("retain: read the shard index: %w", err)
	}

	// today is compared as a string because that is what a shard day is. Deriving a
	// time.Time from it and comparing instants would introduce a timezone question that the
	// schema deliberately does not have: a shard day is UTC by definition.
	today := now.UTC().Format(time.DateOnly)
	var cutoff string
	if p.Logs > 0 {
		cutoff = now.UTC().Add(-p.Logs).Format(time.DateOnly)
	}

	for _, sh := range shards {
		switch {
		case sh.State == archive.ShardDropped:
			// The crash window. The file is gone and the shard row says so; if any execution
			// still points at this day, a previous pass died before it could say so. Cheap to
			// check — the UPDATE matches nothing on a healthy install — and it is the only
			// thing that closes the gap.
			n, err := s.ExpireLogs(ctx, sh.Day)
			if err != nil {
				return out, fmt.Errorf("retain: expire rows for the already-dropped shard %s: %w", sh.Day, err)
			}
			if n > 0 {
				out.Expired += n
				out.Repaired += n
				logger.Warn("retention repaired rows left behind by an interrupted pass; "+
					"their logs were already deleted and they are now marked expired",
					"day", sh.Day, "rows", n)
			}

		case cutoff != "" && sh.Day < cutoff:
			if err := s.Drop(ctx, sh.Day); err != nil {
				return out, fmt.Errorf("retain: drop shard %s: %w", sh.Day, err)
			}
			n, err := s.ExpireLogs(ctx, sh.Day)
			if err != nil {
				// The file is already gone. Reporting the error and stopping is right: the
				// next pass will find the day marked dropped and expire the rows then. What
				// must not happen is carrying on quietly, because the rows now claim logs
				// that do not exist.
				return out, fmt.Errorf("retain: shard %s was deleted but its rows could not be "+
					"marked expired; the next pass will finish the job: %w", sh.Day, err)
			}
			out.Dropped = append(out.Dropped, sh.Day)
			out.Expired += n
			logger.Info("retention dropped a day of logs",
				"day", sh.Day, "bytes", sh.Bytes, "rows", n, "olderThan", p.Logs.String())

		case sh.State == archive.ShardOpen && sh.Day < today:
			// Sealing is bookkeeping, not deletion: it marks a past day read-only so a late
			// write is refused rather than silently appended to a day that is already being
			// reported as complete. Nothing called it before this package existed, which is
			// why every shard on an existing install is 'open' regardless of age.
			if err := s.Seal(ctx, sh.Day); err != nil {
				return out, fmt.Errorf("retain: seal shard %s: %w", sh.Day, err)
			}
			out.Sealed = append(out.Sealed, sh.Day)
		}
	}

	// Metadata second, after the shard work: by the flag-level rule Metadata >= Logs, every row
	// old enough to delete has logs that are already expired or dropped, so this can never be
	// the only pointer to live bytes. Idempotent like everything here — the daily schedule is
	// the only retry.
	if p.Metadata > 0 {
		n, err := s.DeleteExecutionsBefore(ctx, now.UTC().Add(-p.Metadata))
		if err != nil {
			return out, fmt.Errorf("retain: delete executions older than %s: %w", p.Metadata, err)
		}
		out.DeletedExecutions = n
		if n > 0 {
			logger.Info("retention deleted old execution history",
				"rows", n, "olderThan", p.Metadata.String())
		}
	}

	logger.Info("retention pass complete",
		"sealed", len(out.Sealed), "dropped", len(out.Dropped),
		"expiredRows", out.Expired, "repairedRows", out.Repaired,
		"deletedExecutions", out.DeletedExecutions,
		"logRetention", p.Logs.String(), "metadataRetention", p.Metadata.String())
	return out, nil
}
