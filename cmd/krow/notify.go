package main

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"

	"krow/internal/krow/notify"
)

// Notification targets, read from the environment.
//
// The environment and not a flag, and not a value in the definition, because a webhook URL is a
// credential: anyone holding a Slack or Teams hook can post as that integration. An argument would
// put it in the pod spec, where `kubectl get pod -o yaml` and every audit log that records object
// contents would keep it — the same reasoning that keeps the bootstrap admin password out of the
// args. An environment variable comes from a Secret through envFrom and stays in the process.
//
// The naming convention is the mechanism:
//
//	KROW_NOTIFY_URL                  the target named "default"
//	KROW_NOTIFY_PLATFORM_ALERTS_URL  the target named "platform-alerts"
//
// Underscores become dashes, because a target name is a DNS label (it appears in log lines and in
// URLs) and an environment variable name cannot contain a dash. That mapping is stated on the
// screen too, so nobody has to guess it from a comment.

const (
	notifyPrefix = "KROW_NOTIFY_"
	notifySuffix = "_URL"
	// notifyDefaultVar is the single-webhook case, which is what most installs want and which
	// should not require inventing a name.
	notifyDefaultVar = "KROW_NOTIFY_URL"
)

// notifyTargets reads every configured target.
//
// Refuses a URL it cannot parse or that is not http(s), rather than accepting it and failing at the
// first notification. A misconfigured target that only surfaces the first time a job fails is a
// target that surfaces at the worst possible moment.
func notifyTargets(logger *slog.Logger) ([]notify.Target, error) {
	var targets []notify.Target
	var problems []string

	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" {
			continue
		}
		targetName, ok := targetNameFor(name)
		if !ok {
			continue
		}
		if err := checkWebhookURL(value); err != nil {
			// The URL is deliberately absent from the message: it is a credential, and a startup
			// error ends up in a log aggregator like any other line.
			problems = append(problems, fmt.Sprintf("%s (target %q): %v", name, targetName, err))
			continue
		}
		targets = append(targets, notify.Target{Name: targetName, URL: value})
	}

	if len(problems) > 0 {
		return nil, fmt.Errorf("notification targets are misconfigured: %s",
			strings.Join(problems, "; "))
	}
	slices.SortFunc(targets, func(a, b notify.Target) int { return strings.Compare(a.Name, b.Name) })

	switch {
	case len(targets) == 0:
		logger.Info("no notification targets configured; definitions asking for one will record " +
			"'no-target' rather than notifying. Set KROW_NOTIFY_URL, or " +
			"KROW_NOTIFY_<NAME>_URL for a named target.")
	default:
		// Names and redacted hosts only. Enough for an operator to confirm the right integration
		// is wired, and not enough for a reader of the logs to post to it.
		var described []string
		for _, t := range targets {
			described = append(described, t.Name+" → "+t.Redacted())
		}
		logger.Info("notification targets configured", "targets", strings.Join(described, ", "))
	}
	return targets, nil
}

// targetNameFor maps an environment variable name to a target name.
func targetNameFor(env string) (string, bool) {
	if env == notifyDefaultVar {
		return "default", true
	}
	if !strings.HasPrefix(env, notifyPrefix) || !strings.HasSuffix(env, notifySuffix) {
		return "", false
	}
	middle := strings.TrimSuffix(strings.TrimPrefix(env, notifyPrefix), notifySuffix)
	if middle == "" {
		return "", false
	}
	// Underscores to dashes, lowercased: an environment variable cannot carry a dash and a target
	// name has to be a DNS label.
	return strings.ToLower(strings.ReplaceAll(middle, "_", "-")), true
}

// checkWebhookURL refuses what would fail later.
func checkWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("not a URL")
	}
	switch u.Scheme {
	case "http", "https":
	case "":
		return fmt.Errorf("no scheme: a webhook URL must start with https://")
	default:
		// Named without echoing the whole URL. A scheme is not the secret part, so saying which
		// one was given is safe and is what makes the error actionable.
		return fmt.Errorf("scheme %q is not supported; only http and https are", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("no host")
	}
	return nil
}
