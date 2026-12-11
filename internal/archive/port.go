package archive

import (
	"context"
	"errors"
	"io"
	"time"
)

// Errors returned across the archive boundary. Callers match with errors.Is; every
// implementation wraps these with context rather than returning them bare.
var (
	// ErrNotFound is returned for a missing execution or bundle.
	ErrNotFound = errors.New("archive: not found")
	// ErrShardDropped means the execution exists but retention removed its logs.
	// Distinct from ErrNotFound so the UI can say "expired on <date>".
	ErrShardDropped = errors.New("archive: log shard dropped by retention")
	// ErrShardSealed is returned on a write to a past day.
	ErrShardSealed = errors.New("archive: log shard is sealed")
)

// ExecutionStore is the metadata half of the archive. Shared with KubeCron.
type ExecutionStore interface {
	// Put writes or replaces the execution identified by PodUID. It is idempotent:
	// the watcher may deliver the same terminal pod several times (resync, restart,
	// two replicas), and the archive must not grow a row each time.
	//
	// "Replaces" holds for everything the informer still has on every delivery. The one
	// documented exception is ExternalRunURL/ExternalRunName: an empty value in e leaves
	// a stored non-empty one alone, because the object they are read from is deleted with
	// the pod and a redelivery would otherwise erase the link. A caller therefore cannot
	// clear a run link through Put, only correct it — deliberately, since nothing has a
	// reason to clear one and the alternative loses it on the next resync.
	Put(ctx context.Context, e Execution) error

	// Get returns one execution by ID, or ErrNotFound.
	Get(ctx context.Context, id string) (Execution, error)

	// GetByPodUID resolves the idempotency key, or ErrNotFound. Used by the watcher
	// to skip work it has already done.
	GetByPodUID(ctx context.Context, podUID string) (Execution, error)

	// List returns executions newest first. The cursor is opaque and derived from
	// (CreatedAt, ID); offsets are deliberately not offered, because paging a feed
	// that grows while you read it with OFFSET skips rows.
	List(ctx context.Context, q ExecutionQuery) (ExecutionPage, error)

	// SetLogState records the outcome of the capture attempt. Separate from Put
	// because the metadata row is written the moment the pod terminates, while the
	// blob lands afterwards and may fail on its own.
	SetLogState(ctx context.Context, id string, state LogState, raw, stored int64, day string) error

	// ExpireLogs marks every execution pointing at a dropped shard. Called once per
	// retention cycle, after the file is unlinked.
	ExpireLogs(ctx context.Context, day string) (int64, error)

	// Stats powers the per-definition success-rate widget over a bounded window.
	// It exists as a method rather than as a caller-side loop so the aggregation
	// stays in SQL and does not stream a day of rows into the UI process.
	Stats(ctx context.Context, sourceKind SourceKind, sourceKey string, since time.Time) (ExecutionStats, error)
}

// InsightScope restricts an aggregate to the sources the reader may see.
//
// A separate type from ExecutionQuery because the three insight queries take no filter of their own — they
// are `WHERE created_at >= ?` and an index built for exactly that. Threading two more parameters through each
// would have spelled the same restriction three times, which is three places for the empty case to be got
// wrong.
//
// **Restricted with an empty Keys must match nothing**, for the reason ExecutionQuery.RestrictToSourceKeys
// spells out: `nil` and `[]string{}` are both length zero in Go, so a reader entitled to nothing must not be
// distinguished from a reader with no restriction by which of the two a caller happened to build.
type InsightScope struct {
	Restrict bool
	Keys     []string
}

// UnscopedInsights is the value that filters nothing, said out loud so that "no restriction" cannot be
// written by accident.
func UnscopedInsights() InsightScope { return InsightScope{} }

// ExecutionQuery is the closed set of filters the UI actually offers. It is a
// struct and not a builder or a map: every field here corresponds to a control on
// a screen, and adding one is a deliberate act that must be matched by an index.
type ExecutionQuery struct {
	SourceKind SourceKind
	SourceKey  string
	// SourceKeys restricts the result to these sources. Nil means no restriction.
	//
	// It exists for access control rather than for filtering, which is why it is a *set* while SourceKey
	// is one value: the caller is not asking about a definition, it is saying which definitions the
	// reader is allowed to see. krow passes the ids its own scope admits.
	//
	// **An empty-but-not-nil slice must match nothing.** That distinction is the whole safety of it: a
	// reader entitled to no definitions must see no runs, and the tempting shortcut — treat empty like
	// nil and build no clause — returns every row in the archive to exactly the person entitled to none.
	// The implementation carries a separate flag rather than relying on `len(...) == 0`, because the two
	// meanings cannot share a representation.
	SourceKeys []string
	// RestrictToSourceKeys says SourceKeys is authoritative even when it is empty.
	//
	// Ugly, and the alternative is uglier. `[]string{}` and `nil` are both length zero in Go, and
	// distinguishing "no restriction" from "restricted to nothing" by which of the two the caller
	// happened to construct is the kind of subtlety that becomes a leak the first time somebody
	// normalises a slice.
	RestrictToSourceKeys bool
	Namespace            string
	// Phases is an OR filter. Empty means all.
	Phases []Phase
	Since  *time.Time
	Until  *time.Time
	// JobName is the Kubernetes Job a run was an attempt of — the name a reader addresses a run by.
	// Matched exactly, and with the namespace left open: the index is (namespace, job_name), and a
	// reader who knows only the name is the case it exists for.
	JobName string
	// Order is the sort. The zero value is newest first, which is what every caller wanted before
	// there was a choice.
	Order Order
	// Cursor is the value returned as ExecutionPage.NextCursor; empty starts at the
	// first row of the order.
	Cursor string
	Limit  int
}

// Order is how a list of executions is sorted. Each order is a total one — the id breaks every tie —
// because a keyset cursor over a partial order skips or repeats the rows that compare equal.
type Order string

const (
	OrderNewest   Order = ""
	OrderOldest   Order = "oldest"
	OrderLongest  Order = "longest"
	OrderShortest Order = "shortest"
)

// ExecutionPage is one page of results plus the cursor for the next one.
type ExecutionPage struct {
	Items      []Execution
	NextCursor string
}

// ExecutionStats is the aggregate behind the sparkline and the success badge.
type ExecutionStats struct {
	Total          int64
	Succeeded      int64
	Failed         int64
	Unknown        int64
	MedianDuration time.Duration
	P95Duration    time.Duration
	LastFinishedAt *time.Time
}

// Insights is the fleet-wide aggregate read side, and it is a separate interface for the
// same reason ShardStore is: it answers questions about *everything* rather than about one
// source, so a caller holding it can size a dashboard but cannot read or write a single
// execution.
//
// Every method is one bounded window and one SQL aggregation. That is not a style
// preference — the alternative is a dashboard that streams a month of rows into the product's
// heap to count them, which is how a status page becomes the outage. See
// ExecutionStore.Stats, which exists for the same reason at the per-definition scale.
//
// Not on ExecutionStore, because that interface is shared with KubeCron and adding three
// methods to it would oblige a second product to implement a screen it may not want.
type Insights interface {
	// Totals aggregates every execution in the window, whatever produced it —
	// SourceKindObserved included, because a pod krow did not create still succeeded or
	// failed in the cluster the operator is looking at.
	Totals(ctx context.Context, since time.Time) (ExecutionStats, error)

	// Timeline returns contiguous buckets of width step covering [since, now], aligned to
	// epoch multiples of step so a daily bucket is a UTC day rather than an offset from
	// whenever the page was loaded.
	//
	// Empty buckets are present and zeroed. That is the whole contract: SQL returns only
	// buckets that have rows, and a chart drawn from those alone silently removes the quiet
	// periods — compressing time so that an outage reads as normal spacing.
	Timeline(ctx context.Context, since time.Time, step time.Duration) ([]TimeBucket, error)

	// LogStates counts capture outcomes in the window, keyed by state. It is the archive
	// reporting on its own gaps: `missing` and `failed` mean output nobody can recover, and
	// they are invisible on any per-execution screen because you have to already be looking
	// at the run that lost them.
	LogStates(ctx context.Context, since time.Time) (map[LogState]int64, error)
}

// TimeBucket is one column of the activity chart.
type TimeBucket struct {
	// Start is the bucket's inclusive lower bound, UTC.
	Start time.Time
	// Succeeded, Failed and Unknown partition the bucket. Unknown is kept separate rather
	// than folded into Failed: it is the archive admitting it could not tell, and a
	// dashboard that renders doubt as failure teaches people to distrust the failures.
	Succeeded int64
	Failed    int64
	Unknown   int64
}

// Total is the bucket's height.
func (b TimeBucket) Total() int64 { return b.Succeeded + b.Failed + b.Unknown }

// LogSink is the write half of the log store.
//
// It takes a reader rather than a []byte so a large stream is compressed as it
// arrives and never fully materialises in the product's heap. The implementation
// enforces MaxLogBytesPerExecution and reports truncation in the returned bundle.
type LogSink interface {
	// Store compresses sections in order into one blob for the day derived from
	// executionCreatedAt, and returns the bundle metadata actually written.
	Store(ctx context.Context, executionID string, createdAt time.Time, sections []LogSectionReader) (LogBundle, error)
}

// LogSectionReader is one container's stream, supplied lazily so the sink controls
// when each is read and can stop early on the size cap.
type LogSectionReader struct {
	Container string
	IsInit    bool
	// Open is called at most once. The sink closes the returned reader.
	Open func(ctx context.Context) (io.ReadCloser, error)
}

// LogSource is the read half. Split from LogSink because KubeCron's UI needs reads
// with no ability to write, and because the retention job needs neither.
type LogSource interface {
	// Bundle returns the metadata without the blob.
	Bundle(ctx context.Context, executionID string) (LogBundle, error)
	// Open streams the decompressed output. Passing an empty container returns the
	// whole stream, sections concatenated in order.
	Open(ctx context.Context, executionID, container string) (io.ReadCloser, error)
}

// ShardStore manages the day files. Retention is a file unlink, so it is a separate
// interface from the two above: it is the only thing allowed to destroy data.
type ShardStore interface {
	// Ensure returns the open shard for the given day, creating it if needed.
	Ensure(ctx context.Context, day string) (Shard, error)
	// ListShards is named for its subject rather than as a bare List so one type can
	// implement both this interface and ExecutionStore, whose List means something
	// entirely different.
	ListShards(ctx context.Context) ([]Shard, error)
	// Seal marks a past day read-only.
	Seal(ctx context.Context, day string) error
	// Drop unlinks the file and marks the row dropped. The caller is expected to
	// call ExecutionStore.ExpireLogs for the same day afterwards; the ordering
	// matters, because a crash between the two must leave rows claiming logs that
	// are gone rather than logs that exist but are unreferenced.
	Drop(ctx context.Context, day string) error
}

// Watcher is the capture side: informers watching pods and Jobs, archiving on
// terminal events.
//
// It is deliberately not a callback from the apply path. An occurrence of a CronJob
// applied once, months ago, by a process that has since restarted, must still be
// archived — so the watcher discovers work by observing the cluster and never by
// being told. That is also why it archives pods carrying no krow label at all,
// under SourceKindObserved.
type Watcher interface {
	// Run blocks until ctx is cancelled. It returns the first unrecoverable error;
	// transient API errors are retried internally by the informer machinery.
	Run(ctx context.Context) error
	// HasSynced reports whether the initial LIST has completed. Until it does, the
	// UI must not claim an execution is absent, only unknown.
	HasSynced() bool
}

// TerminationHandler receives one terminal pod. Implemented by the archiver;
// separated from Watcher so the informer plumbing can be tested against a handler
// that only counts calls, and so KubeCron can attach a different handler.
type TerminationHandler interface {
	// OnTerminated is called at most once per (pod UID, observed generation) but is
	// not guaranteed to be called exactly once: it must be idempotent.
	OnTerminated(ctx context.Context, ev TerminationEvent) error
}

// TerminationEvent is the fully-resolved input to archiving: everything the handler
// needs, already read out of the informer caches, so the handler makes no API calls
// of its own except to stream logs.
type TerminationEvent struct {
	Execution Execution
	// Sections lists the containers whose logs should be captured, in run order.
	Sections []LogSectionReader
	// PodDeleted is true when the event came from a DELETE rather than a status
	// update — the case where logs are already unreachable and the row must be
	// written with LogStateMissing rather than being dropped.
	PodDeleted bool

	// Runtime is the pod's krow.dev/runtime annotation, or empty.
	//
	// It is here and not on Execution because it is not history: nothing displays it and nothing
	// stores it. It exists so the handler can look up *how to read this output* — which runtime
	// prints a per-host summary, and in what shape — without the archive learning that Ansible is a
	// thing. See model.HostResultHint.
	//
	// Empty is ordinary: a custom-image job carries no runtime krow can name, and every pod KubeCron
	// merely observes carries none at all.
	Runtime string
}
