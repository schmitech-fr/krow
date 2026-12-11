// Package archive is the execution archive: the record of what ran, when, how it
// ended and what it printed.
//
// It is shared with KubeCron and therefore knows nothing about krow definitions.
// The link back to whatever created a workload is a pair of opaque strings
// (SourceKind, SourceKey) written by whoever owns that workload; krow sets
// SourceKindDefinition and its definition ID, KubeCron sets SourceKindObserved for
// workloads it merely watches. That seam is what keeps the archive usable by a
// read-only multi-cluster observer and by a writer, without either importing the
// other's model.
//
// Nothing in this package is on the critical path of an execution. It records the
// past; if the whole archive were lost, every scheduled job would still run.
package archive

import "time"

// SourceKind identifies who is claiming an execution.
type SourceKind string

const (
	// SourceKindDefinition means the workload was emitted by krow from a Definition;
	// SourceKey is the definition ID.
	SourceKindDefinition SourceKind = "krow.definition"
	// SourceKindObserved means nobody in this product created it — it was found by
	// watching the cluster. KubeCron writes these; so does krow for pods carrying no
	// ownership label.
	SourceKindObserved SourceKind = "observed"
)

// Trigger records why an execution happened.
type Trigger string

const (
	// TriggerScheduled means kube-controller-manager created the Job from a CronJob.
	TriggerScheduled Trigger = "scheduled"
	// TriggerManual means a user asked for it and krow applied a standalone Job.
	TriggerManual Trigger = "manual"
	// TriggerUnknown means the archiving watcher could not tell. Kept as a distinct
	// value rather than defaulting to scheduled: a wrong attribution is worse than
	// an admitted gap.
	TriggerUnknown Trigger = "unknown"
)

// Phase is the terminal outcome of one pod. It is deliberately not corev1.PodPhase:
// the archive only ever stores terminal states.
type Phase string

const (
	PhaseSucceeded Phase = "Succeeded"
	PhaseFailed    Phase = "Failed"
	// PhaseUnknown covers pods that were deleted or evicted before a terminal
	// container state could be read.
	PhaseUnknown Phase = "Unknown"
)

// LogState says what happened to the logs, separately from what happened to the run.
// A successful run with missing logs is a real and common outcome (the TTL race),
// and conflating the two would make the archive lie.
type LogState string

const (
	// LogStateNone means no attempt has been made yet.
	LogStateNone LogState = "none"
	// LogStateStored means the full stream was captured.
	LogStateStored LogState = "stored"
	// LogStateTruncated means the stream exceeded the per-execution cap.
	LogStateTruncated LogState = "truncated"
	// LogStateMissing means the pod was gone before we could read it.
	LogStateMissing LogState = "missing"
	// LogStateFailed means the read or the write to the sink errored; Message says why.
	LogStateFailed LogState = "failed"
	// LogStateExpired means retention dropped the shard holding this blob.
	LogStateExpired LogState = "expired"
)

// Execution is one occurrence: exactly one pod, one row, written once.
//
// The unit is the pod and not the Job because a Job with backoffLimit > 0 produces
// several pods, each with its own logs and exit code. Recording the Job would
// silently discard every attempt but the last.
type Execution struct {
	// ID is a ULID: k-sortable, so it is also a stable tiebreaker for equal timestamps.
	ID string `json:"id"`

	SourceKind       SourceKind `json:"sourceKind"`
	SourceKey        string     `json:"sourceKey,omitempty"`
	SourceName       string     `json:"sourceName,omitempty"`
	SourceGeneration int64      `json:"sourceGeneration,omitempty"`

	// Cluster is empty for krow, which is always in-cluster. KubeCron fills it.
	Cluster   string `json:"cluster,omitempty"`
	Namespace string `json:"namespace"`

	// WorkloadKind/WorkloadName point at the CronJob for scheduled runs and at the
	// Job itself for one-off runs. This is what groups occurrences in the UI.
	WorkloadKind string `json:"workloadKind"`
	WorkloadName string `json:"workloadName"`

	JobName string `json:"jobName"`
	JobUID  string `json:"jobUID"`
	PodName string `json:"podName"`
	// PodUID is the idempotency key. The watcher may see the same pod several times;
	// the store upserts on this.
	PodUID   string `json:"podUID"`
	NodeName string `json:"nodeName,omitempty"`

	Trigger Trigger `json:"trigger"`
	// ScheduledFor is the nominal schedule slot, read from the Job's
	// batch.kubernetes.io/cronjob-scheduled-timestamp annotation when present.
	ScheduledFor *time.Time `json:"scheduledFor,omitempty"`

	// CreatedAt is pod creation. It is the timeline column: unlike StartedAt it is
	// always known, including for pods that never got to run.
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	// DurationMS is redundant with the two above and stored anyway, so "slowest runs"
	// does not need an expression index or a full scan.
	DurationMS int64 `json:"durationMs"`

	Phase Phase `json:"phase"`
	// Reason and Message come from the container's terminated state or, for pods
	// that never started, from the pod condition (e.g. CreateContainerConfigError
	// when a referenced Secret was deleted).
	//
	// One exception, stated because the UI depends on it: when LogState is
	// LogStateFailed the run itself may have succeeded and Message carries why the
	// capture failed instead. Reason stays empty in that case, which is what lets a
	// reader tell "the job died" from "we could not write its output".
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// ExitCode is nil when no container ever terminated.
	ExitCode        *int32 `json:"exitCode,omitempty"`
	FailedContainer string `json:"failedContainer,omitempty"`
	RestartCount    int32  `json:"restartCount"`

	// ImageRequested is what the manifest asked for; ImageDigest is what the kubelet
	// actually pulled, read from containerStatuses[].imageID. They differ whenever a
	// tag moved, which is precisely the case worth recording.
	ImageRequested string `json:"imageRequested,omitempty"`
	ImageDigest    string `json:"imageDigest,omitempty"`

	// SpecHash is copied from the pod annotation, so an archived run can be matched
	// against the definition revision that produced it even after the definition
	// changed or was deleted.
	SpecHash string `json:"specHash,omitempty"`

	// GitRevision is the commit this occurrence actually checked out, read back from the clone
	// container's own output rather than from what krow intended.
	//
	// The distinction is the point. A definition may pin a commit, in which case this repeats
	// what the spec already said and is merely a confirmation — or it may follow a branch, in
	// which case nothing knowable before the pod ran could have answered "which code was this".
	// Recording ground truth covers both, and it is the reason following a branch does not cost
	// the archive its honesty.
	//
	// Empty for a run with no git source, for one whose output was never captured, and for
	// anything archived before this existed.
	GitRevision string `json:"gitRevision,omitempty"`

	// ExternalRunURL and ExternalRunName are the way back to the run outside this product that
	// this pod served: an absolute URL, and a display name such as "owner/repo · build".
	//
	// The archive stores them and does nothing else with them. It does not construct either one,
	// does not parse them back apart, and does not validate the URL — that work belongs to
	// whatever read the object they came from, which for krow is the watcher reading ARC's
	// EphemeralRunner. The names say External rather than anything about workflows or forges for
	// the reason this whole package is written the way it is: it is shared with KubeCron, which
	// observes clusters krow never sees and must not inherit one product's integration vocabulary.
	//
	// Empty is the normal value, not a gap. It means "this run has no external counterpart krow
	// knows of", which is true of every krow-authored job — a CronJob krow emitted has no forge
	// run behind it — and of every row archived before these fields existed.
	//
	// The asymmetry worth knowing before touching the write path: these two are read from an
	// object that outlives the pod by nothing at all. ARC deletes the EphemeralRunner with the
	// runner pod, so the first delivery may resolve them and a later one — a resync, a restart —
	// will find nothing. The store therefore refuses to let an empty value overwrite a stored one;
	// see sqlitearchive.Store.Put, which is where that exception is written down.
	ExternalRunURL  string `json:"externalRunUrl,omitempty"`
	ExternalRunName string `json:"externalRunName,omitempty"`

	// LaunchedBy is who launched the run — an account, or "github webhook" — read from the pod's
	// krow.dev/launched-by annotation. Empty for a scheduled occurrence and for a pod krow did not emit.
	LaunchedBy string `json:"launchedBy,omitempty"`

	// Parameters are the values this occurrence ran with, recovered from the pod
	// annotation rather than from krow's own memory — the watcher must work for
	// occurrences of a CronJob applied long ago by a process that no longer exists.
	Parameters []ExecutionParameter `json:"parameters,omitempty"`

	// Options are the runtime options this occurrence ran with, from the same annotation
	// mechanism and kept apart from the parameters for the same reason the emitter keeps
	// them apart: a parameter is an input to the code, an option changes what the runtime
	// did with it. "Why did this run touch three hosts" is a question about the second.
	Options []ExecutionParameter `json:"options,omitempty"`

	// Dependencies is what the installer actually put on disk for this occurrence, read from the
	// init container's own output.
	//
	// It is the answer to "which code ran on 12 March", which is the entire reason an execution
	// archive exists. The definition records what was *asked for*; this records what arrived,
	// including the transitive set a pinned collection still pulls in at whatever version its own
	// requirements allowed. Nil when the runtime's installer prints nothing readable, or when the
	// definition declares no dependencies at all.
	Dependencies []ResolvedPackage `json:"dependencies,omitempty"`

	// HostResults is the per-host summary the runtime printed, when it printed one.
	//
	// Nil is a first-class answer and the one the UI must render honestly: a play killed by
	// activeDeadlineSeconds prints no recap, and a table of zeros would be a statement the
	// log does not support. It is derived from the captured output and never from the exit
	// code — the recap informs, the kernel decides.
	HostResults []HostResult `json:"hostResults,omitempty"`

	// Steps is one entry per container of the pod, in the order they ran: init containers first, as
	// the pod spec lists them, then the main container. What each one did, read from the pod's own
	// container statuses when it was archived.
	//
	// It is the pipeline view's source, and it lives here rather than being re-derived from the log
	// sections because the sections cannot say it: a section exists only for a container that wrote
	// something, so a clone that never started and a clone that started and printed nothing look the
	// same, and neither carries a duration or an exit code. The pod status has all three.
	//
	// Nil for a row archived before this existed, and the screens fall back to the log sections for
	// those — less detail, still true.
	Steps []Step `json:"steps,omitempty"`

	// LogDay names the shard holding the blob, format "2006-01-02" in UTC.
	LogDay         string   `json:"logDay,omitempty"`
	LogState       LogState `json:"logState"`
	LogBytesRaw    int64    `json:"logBytesRaw"`
	LogBytesStored int64    `json:"logBytesStored"`

	ArchivedAt time.Time `json:"archivedAt"`
}

// ExecutionParameter is one parameter value as it was actually used.
//
// Values are stored in clear. They are also visible in the pod spec to anyone with
// read access to the namespace, so this adds no exposure — but it does mean the UI
// must say, at the point of declaring a parameter, that parameters are not secrets.
type ExecutionParameter struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ResolvedPackage is one dependency as it was actually installed.
//
// Name and version as the installer printed them, unnormalised. This is a reading of what happened
// rather than a claim about what should have: `community.general` and `8.0.0` are whatever
// ansible-galaxy said, and rewriting either would be inventing a fact the log does not carry.
type ResolvedPackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// HostResult is one line of a per-host summary — Ansible's PLAY RECAP, generalised.
//
// It lives in the archive rather than in krow because it is history: it is recovered from the
// captured output, it is written once when the pod is archived, and losing all of it would not stop
// a single job. How to *read* it is a runtime descriptor's business (model.HostResultHint); what was
// read is this.
//
// The counters are plain integers with no "absent" state, and that is a deliberate limit rather than
// an oversight: a runtime that does not report `rescued` leaves it at zero, and the UI shows a column
// only when some host has a non-zero value in it. The distinction worth preserving is between "no
// summary at all" and "a summary with zeros", and that one is carried by the slice being nil.
type HostResult struct {
	Host        string `json:"host"`
	OK          int    `json:"ok"`
	Changed     int    `json:"changed"`
	Unreachable int    `json:"unreachable"`
	Failed      int    `json:"failed"`
	Skipped     int    `json:"skipped"`
	Rescued     int    `json:"rescued"`
	Ignored     int    `json:"ignored"`
}

// StepState is what one container of an occurrence did.
type StepState string

const (
	// StepSucceeded: the container terminated with exit code 0.
	StepSucceeded StepState = "succeeded"
	// StepFailed: the container terminated non-zero, or the kubelet could not start it at all — a
	// missing Secret, an image that will not pull. Reason says which.
	StepFailed StepState = "failed"
	// StepRunning: started and not terminated. Only a live pod has one; an archived row has one only
	// when it was archived blocked or cancelled mid-run, which is what it was at that moment.
	StepRunning StepState = "running"
	// StepWaiting: not started yet, on a pod that is still going.
	StepWaiting StepState = "waiting"
	// StepSkipped: never started, on a pod that is over — an earlier step failed, or the run was
	// stopped. Kept apart from StepWaiting because "not yet" and "never" are different answers.
	StepSkipped StepState = "skipped"
)

// Step is one container of an occurrence: the unit the pipeline view draws as a tile.
//
// A container is the step, and not something finer, because a container is what Kubernetes
// sequences: init containers run one after another and each must succeed before the next starts.
// krow draws that order; it does not impose it.
type Step struct {
	Container string    `json:"container"`
	IsInit    bool      `json:"isInit"`
	State     StepState `json:"state"`
	// ExitCode is nil for a container that never terminated.
	ExitCode *int32 `json:"exitCode,omitempty"`
	// Reason is the kubelet's word for it: Completed, Error, OOMKilled, CreateContainerConfigError.
	Reason     string     `json:"reason,omitempty"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// LogBundle is the single compressed blob for one execution, plus the offsets
// needed to split it back into containers.
//
// One blob per occurrence, not one row per line: a job printing 200k lines would
// otherwise cost 200k rows and an index that dwarfs the data. The cost of the
// choice is that reading any part means decompressing the whole; at the sizes a
// batch job produces, that is the right trade.
type LogBundle struct {
	ExecutionID string `json:"executionId"`
	// Codec is "zstd". Recorded per row so the codec can change without a migration.
	Codec string `json:"codec"`
	// Sections describe the uncompressed stream: one entry per container, in the
	// order they ran (init containers first).
	Sections []LogSection `json:"sections"`
	SizeRaw  int64        `json:"sizeRaw"`
	// SizeStored is the compressed length, i.e. len(Blob).
	SizeStored int64     `json:"sizeStored"`
	Truncated  bool      `json:"truncated"`
	CapturedAt time.Time `json:"capturedAt"`
	Blob       []byte    `json:"-"`
}

// LogSection locates one container's output inside the uncompressed stream.
type LogSection struct {
	Container string `json:"container"`
	IsInit    bool   `json:"isInit"`
	Offset    int64  `json:"offset"`
	Length    int64  `json:"length"`
}

// MaxLogBytesPerExecution caps the uncompressed stream a single occurrence may
// contribute. Beyond it the sink keeps the head, drops the middle and keeps the
// tail, and marks the bundle Truncated — a runaway loop must not be able to fill
// the archive volume and take down the product with it.
const MaxLogBytesPerExecution = 32 << 20

// Shard is one day's log file. Retention deletes the file; there is no DELETE and
// no VACUUM, because a multi-gigabyte blob table cannot be pruned in place without
// either a long write lock or permanent fragmentation.
type Shard struct {
	// Day is "2006-01-02" in UTC. UTC and not local time so that a timezone change
	// or a DST boundary cannot make two shards claim the same hour.
	Day       string     `json:"day"`
	Path      string     `json:"path"`
	State     ShardState `json:"state"`
	Bytes     int64      `json:"bytes"`
	Entries   int64      `json:"entries"`
	CreatedAt time.Time  `json:"createdAt"`
	SealedAt  *time.Time `json:"sealedAt,omitempty"`
	DroppedAt *time.Time `json:"droppedAt,omitempty"`
}

// ShardState is the lifecycle of a day file.
type ShardState string

const (
	// ShardOpen is today's shard, accepting writes.
	ShardOpen ShardState = "open"
	// ShardSealed is a past shard: read-only, still within retention.
	ShardSealed ShardState = "sealed"
	// ShardDropped means the file is gone. The row is kept so the UI can say
	// "expired" instead of "missing", which are different failures.
	ShardDropped ShardState = "dropped"
)
