// Package notify posts a finished run to a webhook.
//
// One transport, and that is a deliberate stopping point rather than a first instalment. A webhook
// reaches Slack, Teams, Mattermost, Discord, Alertmanager, n8n and anything anyone has ever put
// behind an HTTP endpoint. SMTP would mean a server address, a port, TLS options, credentials, a
// from-address and a queue for greylisting — six new configuration fields and a retry story, to
// deliver the message a webhook already delivers.
//
// What this package deliberately does NOT have:
//
//   - **A queue.** A failed post is not stored for later. Storing it would be persisted state on
//     the path between a run happening and a run being reported, which the product's own rule
//     forbids. The retry is the informer's next resync, exactly as it is for a failed log capture.
//   - **A template engine.** The payload is one JSON shape, documented, with the fields a receiver
//     needs. Templating means someone's Go template runs in the product's process on data from a
//     cluster, and the failure mode is a panic inside a notification.
//   - **Any secret in the definition.** Targets are configured on the instance; a definition names
//     one. See model/notify.go for why a webhook URL is a credential and cannot live in SQLite.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// Target is one configured destination.
type Target struct {
	// Name is what a definition references. Lowercase DNS label.
	Name string
	// URL is the webhook endpoint. Never logged, never rendered, never persisted — it is
	// treated as a credential because it is one: anyone holding a Slack webhook URL can post as
	// that integration.
	URL string
}

// Redacted is how a target may be described in a log line or on a screen.
//
// Scheme and host only, never the path — the path is where the secret lives in a Slack or Teams
// URL. So "https://hooks.slack.com/…" tells an operator which integration is configured without
// handing the credential to whoever can read the logs.
func (t Target) Redacted() string {
	u, err := url.Parse(t.URL)
	if err != nil || u.Host == "" {
		return "(unparseable URL)"
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// Notifier posts to configured targets.
type Notifier struct {
	targets map[string]Target
	client  *http.Client
}

// New returns a Notifier over the given targets.
//
// The timeout is on the client and is short. A notification is a courtesy: it must never be the
// reason the watcher stops archiving, and a receiver that accepts a connection and never answers
// would otherwise hold the informer's goroutine indefinitely.
func New(targets []Target) *Notifier {
	byName := make(map[string]Target, len(targets))
	for _, t := range targets {
		byName[t.Name] = t
	}
	return &Notifier{
		targets: byName,
		client: &http.Client{
			Timeout: 10 * time.Second,
			// No redirect following beyond the default: a webhook that redirects is a webhook
			// pointing somewhere its operator did not configure, and following it would send the
			// payload to a host nobody approved.
		},
	}
}

// Configured reports whether any target exists, so the UI can say "no target is configured" rather
// than offering a policy that silently does nothing.
func (n *Notifier) Configured() bool { return len(n.targets) > 0 }

// Names lists the configured target names, for the form's picker.
func (n *Notifier) Names() []string {
	out := make([]string, 0, len(n.targets))
	for name := range n.targets {
		out = append(out, name)
	}
	return out
}

// Has reports whether a name resolves, so the handler can refuse a definition naming a target that
// does not exist — at the form, rather than at the first failed run.
func (n *Notifier) Has(name string) bool {
	if name == "" {
		name = model.DefaultNotifyTarget
	}
	_, ok := n.targets[name]
	return ok
}

// ErrNoTarget means the definition names a target this instance has not configured.
type ErrNoTarget struct {
	Name string
}

func (e ErrNoTarget) Error() string {
	return fmt.Sprintf("no notification target named %q is configured on this instance", e.Name)
}

// Event is the JSON body posted to a webhook.
//
// A flat, documented shape rather than a template. Field names are chosen so a receiver can route
// on them without parsing prose: `outcome` is the machine-readable one, `text` is the human line a
// chat client shows, and both are present because a Slack incoming webhook needs `text` and an
// Alertmanager-style receiver needs the rest.
type Event struct {
	// Text is the one-line summary. Slack and Teams render this and ignore everything else,
	// which is why it is first and why it is complete on its own.
	Text string `json:"text"`

	Definition   string `json:"definition"`
	DefinitionID string `json:"definitionId,omitempty"`
	Namespace    string `json:"namespace"`
	// Outcome is "succeeded", "failed" or "unknown" — the archive's phase, lowercased for a
	// receiver that routes on it.
	Outcome string `json:"outcome"`
	// Changed reports whether this differs from the previous run, so a receiver can style a
	// recovery differently from a first failure.
	Changed bool `json:"changed"`
	// Previous is the outcome before this one, or empty when there was none.
	Previous string `json:"previous,omitempty"`

	ExecutionID string `json:"executionId"`
	PodName     string `json:"podName"`
	ExitCode    *int32 `json:"exitCode,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Message     string `json:"message,omitempty"`
	DurationMS  int64  `json:"durationMs"`
	FinishedAt  string `json:"finishedAt,omitempty"`
	Trigger     string `json:"trigger"`
}

// NewEvent builds the payload from an archived execution.
func NewEvent(e archive.Execution, previous archive.Phase) Event {
	outcome := strings.ToLower(string(e.Phase))
	ev := Event{
		Definition:   firstNonEmpty(e.SourceName, e.WorkloadName),
		DefinitionID: e.SourceKey,
		Namespace:    e.Namespace,
		Outcome:      outcome,
		Previous:     strings.ToLower(string(previous)),
		Changed:      previous != "" && previous != e.Phase,
		ExecutionID:  e.ID,
		PodName:      e.PodName,
		ExitCode:     e.ExitCode,
		Reason:       e.Reason,
		Message:      truncate(e.Message, 500),
		DurationMS:   e.DurationMS,
		Trigger:      string(e.Trigger),
	}
	if e.FinishedAt != nil {
		ev.FinishedAt = e.FinishedAt.UTC().Format(time.RFC3339)
	}
	ev.Text = summarise(ev)
	return ev
}

// summarise writes the human line.
//
// Front-loaded with the outcome and the name, because a chat client truncates and a notification
// that needs to be expanded to find out whether it is bad news is a notification people stop
// reading.
func summarise(ev Event) string {
	var b strings.Builder
	switch ev.Outcome {
	case "succeeded":
		if ev.Changed {
			b.WriteString("Recovered: ")
		} else {
			b.WriteString("Succeeded: ")
		}
	case "failed":
		b.WriteString("FAILED: ")
	default:
		b.WriteString("Unknown outcome: ")
	}
	b.WriteString(ev.Definition)

	if ev.ExitCode != nil && *ev.ExitCode != 0 {
		fmt.Fprintf(&b, " (exit %d)", *ev.ExitCode)
	}
	if ev.Reason != "" {
		fmt.Fprintf(&b, " — %s", ev.Reason)
	}
	if ev.DurationMS > 0 {
		fmt.Fprintf(&b, ", after %s", (time.Duration(ev.DurationMS) * time.Millisecond).Round(time.Second))
	}
	if ev.Previous != "" && ev.Changed {
		fmt.Fprintf(&b, ". Previous run: %s", ev.Previous)
	}
	return b.String()
}

// ShouldNotify decides whether a policy fires for this outcome.
//
// A pure function of the policy, the outcome and the previous outcome, so the decision is testable
// without a webhook and cannot differ between the watcher and anything else that asks.
func ShouldNotify(policy model.NotifySpec, phase, previous archive.Phase) bool {
	if !policy.Enabled() {
		return false
	}
	switch policy.When {
	case model.NotifyAlways:
		return true
	case model.NotifyOnFailure:
		// Unknown counts as a failure to report. It means the archive could not tell what
		// happened, which is a thing to look at — and a policy that stayed quiet for it would be
		// reporting doubt as success.
		return phase != archive.PhaseSucceeded
	case model.NotifyOnChange:
		// No previous run: the first run of a definition is a change from nothing. Reported,
		// because the alternative is silence on the run people are most likely watching.
		if previous == "" {
			return true
		}
		return phase != previous
	default:
		return false
	}
}

// Send posts one event to a named target.
//
// Returns an error the caller logs and drops. There is nowhere to retry to and deliberately no
// queue: the watcher's next resync re-delivers the pod, and the notification state recorded against
// the execution is what stops a successful notification being sent twice.
func (n *Notifier) Send(ctx context.Context, targetName string, ev Event) error {
	if targetName == "" {
		targetName = model.DefaultNotifyTarget
	}
	target, ok := n.targets[targetName]
	if !ok {
		return ErrNoTarget{Name: targetName}
	}

	body, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("notify: encode event: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, bytes.NewReader(body))
	if err != nil {
		// The URL is not in the message: an unparseable webhook URL would otherwise put the
		// credential into a log line.
		return fmt.Errorf("notify: build request for target %q: %w", targetName, redactURLError(err, target.URL))
	}
	req.Header.Set("content-type", "application/json")
	// Identifies the sender to a receiver that logs it, and gives an operator something to grep
	// for on the far side.
	req.Header.Set("user-agent", "krow-notifier")

	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("notify: post to target %q (%s): %w",
			targetName, target.Redacted(), redactURLError(err, target.URL))
	}
	defer resp.Body.Close()
	// Drained and bounded. Slack answers "ok", Teams answers "1"; nothing here needs the body,
	// and an unbounded read from an endpoint an operator configured is an unbounded allocation
	// driven by someone else's server.
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))

	if resp.StatusCode >= 300 {
		return fmt.Errorf("notify: target %q (%s) answered %s: %s",
			targetName, target.Redacted(), resp.Status, strings.TrimSpace(string(snippet)))
	}
	return nil
}

// redactURLError strips the URL out of an error message.
//
// net/http and net/url both put the full URL in their errors, which is how a webhook credential
// ends up in a log aggregator. Every error leaving this package goes through here.
func redactURLError(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	msg := strings.ReplaceAll(err.Error(), secret, "<redacted webhook URL>")
	return fmt.Errorf("%s", msg)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
