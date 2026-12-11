package model

// Notifications: telling somebody a run finished.
//
// Three decisions shape this file, and the first two are the interesting ones.
//
// **Who sends it.** The archiving watcher, when it observes a pod terminate — not a container in
// the emitted manifest. The consequence is stated rather than hidden: if krow is switched off, the
// notification does not happen. The job still ran, because Kubernetes ran it; only the telling is
// lost. That is the trade AWX makes too, and the alternative — a notifier container in every Job —
// needs a wrapper script that captures the main container's exit code, because a Kubernetes Job
// cannot order its own containers. This codebase has one generated script and no appetite for a
// second.
//
// **Where the target lives, and why not here.** A Slack or Teams webhook URL is a credential:
// anyone holding it can post as the integration. So it is *not* a field on a definition. Storing
// it would put a live credential in the archive's SQLite file; reading it from a Kubernetes Secret
// at send time would mean krow reading a secret value, which is the one thing the product
// guarantees it never does.
//
// Instead the operator configures named targets in krow's own environment — the same category as
// the bootstrap admin password: krow's configuration, not a job's secret. A definition then
// references a target *by name*, exactly as an Alertmanager rule names a receiver. krow stores the
// name; the URL never touches SQLite and never leaves the process's environment.
//
// **No queue.** A failed notification is not retried by a queue, because a queue would be
// persisted state on the path between a run happening and a run being reported — which the
// product's own rule forbids. It is retried by the informer's next resync, the same mechanism that
// retries a failed log capture, and for the same reason: the state is recorded as *what happened*
// rather than as *what to do next*.

// NotifyWhen is the closed set of triggering conditions.
type NotifyWhen string

const (
	// NotifyNever is the default. Silence unless somebody asked for noise.
	NotifyNever NotifyWhen = ""
	// NotifyOnFailure notifies for a failed or unknown outcome, and says nothing when a run
	// succeeds.
	//
	// `Unknown` is included deliberately: it means the archive could not tell what happened,
	// which is a thing to look at, and a policy that stayed silent for it would be reporting
	// doubt as success.
	NotifyOnFailure NotifyWhen = "on-failure"
	// NotifyOnChange notifies only when the outcome differs from the previous run of the same
	// definition.
	//
	// The most useful setting and the reason this is not a boolean. A nightly job that has been
	// failing for a week produces one message with this, and seven with on-failure — and the
	// seventh is the one nobody reads. It also reports *recovery*, which on-failure cannot: the
	// transition back to success is exactly the message an on-call person wants.
	NotifyOnChange NotifyWhen = "on-change"
	// NotifyAlways notifies for every run. Honest to offer and rarely right: a job on a
	// five-minute schedule makes 288 messages a day.
	NotifyAlways NotifyWhen = "always"
)

// NotifyWhens lists the options in the order the form offers them, quietest first.
func NotifyWhens() []NotifyWhen {
	return []NotifyWhen{NotifyNever, NotifyOnFailure, NotifyOnChange, NotifyAlways}
}

// Valid reports whether w is one of the four.
func (w NotifyWhen) Valid() bool {
	switch w {
	case NotifyNever, NotifyOnFailure, NotifyOnChange, NotifyAlways:
		return true
	default:
		return false
	}
}

// Describe is the sentence the form shows next to each option.
func (w NotifyWhen) Describe() string {
	switch w {
	case NotifyNever:
		return "Never — this job says nothing when it finishes"
	case NotifyOnFailure:
		return "When it fails, or when the outcome could not be determined"
	case NotifyOnChange:
		return "Only when the outcome changes — the first failure, and the recovery"
	case NotifyAlways:
		return "Every single run"
	default:
		return string(w)
	}
}

// Hint is the (i) text: what this choice costs, which is the part a picker cannot show.
func (w NotifyWhen) Hint() string {
	switch w {
	case NotifyOnFailure:
		return "One message per failed run. A job that has been failing for a week sends seven, " +
			"and the seventh is the one nobody reads."
	case NotifyOnChange:
		return "One message when it starts failing and one when it recovers. Usually the right " +
			"choice: it is the only setting that reports a recovery, which is what an on-call " +
			"person actually wants to know."
	case NotifyAlways:
		return "Including successes. On a five-minute schedule that is 288 messages a day."
	default:
		return "The default. Nothing is sent, and no target needs to be configured."
	}
}

// NotifySpec is the per-definition notification policy.
//
// Two fields and no URL. See the file comment: the target is a name the operator configured in
// krow's environment, so a definition can be exported, copied and stored in git without carrying a
// credential with it.
type NotifySpec struct {
	When NotifyWhen `json:"when,omitempty"`
	// Target names a notification target configured on the instance. Empty means the target
	// named "default", which is what a single-webhook install wants and what keeps the common
	// case free of ceremony.
	Target string `json:"target,omitempty"`
}

// Enabled reports whether this definition notifies at all.
func (n NotifySpec) Enabled() bool { return n.When.Valid() && n.When != NotifyNever }

// TargetName resolves the empty default.
func (n NotifySpec) TargetName() string {
	if n.Target == "" {
		return DefaultNotifyTarget
	}
	return n.Target
}

// DefaultNotifyTarget is the name used when a definition names none.
const DefaultNotifyTarget = "default"

// Validate checks the policy. It cannot check that the target exists — that is instance
// configuration, which the model deliberately cannot see — so the handler does, and the form
// offers a picker over the configured names rather than a text field.
func (n NotifySpec) Validate(v *ValidationError) {
	if !n.When.Valid() {
		v.add("notify.when", "unknown value %q: one of on-failure, on-change, always, or empty for none", n.When)
	}
	if n.Target != "" && !dns1123.MatchString(n.Target) {
		// A DNS label because it appears in log lines and in a URL query when filtering; also
		// because an operator configures it through an environment variable name, which cannot
		// carry arbitrary characters either.
		v.add("notify.target", "must be a lowercase DNS label: letters, digits and '-'")
	}
	if n.Target != "" && n.When == NotifyNever {
		// Not an error worth blocking a save over, but worth saying: a target with no condition
		// notifies nothing, and silently accepting it means someone believes they configured
		// alerting.
		v.add("notify.when", "a target is set but the condition is 'never', so nothing would be sent")
	}
}
