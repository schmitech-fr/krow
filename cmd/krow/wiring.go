package main

// The small constructors the composition root reaches for, and the decisions inside them.
//
// This file used to be forge.go, and most of it was the authoring form's ref resolver: intention
// in, pinned commit out, across three forge API clients and a registry of connections. All of that
// is gone. `git fetch` resolves a branch on every clone, inside the pod, with the credential the
// repository already has — so the question needed no API, no token and no host allowlist to
// answer, and the machinery that answered it was pure cost.
//
// What is left shares one property worth reading together: each constructor returns an *untyped*
// nil for "this capability is not configured". A typed nil stored in an interface is non-nil at
// the call site, so every one of these would otherwise offer a control whose every use crashed on
// a nil dereference. That trap is why they live in one file rather than inline in main.

import (
	"log/slog"
	"strings"
	"time"

	"krow/internal/krow/demo"
	"krow/internal/krow/keyscan"
	"krow/internal/krow/port"
	"krow/internal/krow/secretwrite"
	"krow/internal/kube"
)

// hostKeyScanner returns the scanner behind Scan hosts on the credential form, or nil.
//
// Nil where credentials cannot be registered at all, because there would be nothing to scan into —
// and nil in demo mode, where inventing a fingerprint under "check these before you save" would be
// the one piece of fake data that mode cannot honestly produce.
//
// No flag of its own, and that is a decision rather than an omission: the capability it adds is
// bounded by the route's own policy (author, the same role the credential write needs) and by the
// port being fixed at 22, so an operator who has enabled credential registration has already made
// the larger decision. What is *not* bounded yet is which addresses krow may reach — the chart opens
// egress on 22 without narrowing it, deliberately, and narrowing it per host is the follow-up.
func hostKeyScanner(cfg config) port.HostKeyScanner {
	if cfg.demo || !cfg.allowSecretCreation {
		return nil
	}
	return keyscan.Scanner{
		// Short, because this runs inside an HTTP request and a host that is not answering is far
		// more likely to be firewalled than slow. Sixty-four hosts at this timeout is the worst
		// case, which is why the scan is meant to be run per batch.
		Timeout: 5 * time.Second,
	}
}

// splitCommaList trims and drops empties. A comma list is how every other multi-value flag in this
// binary is spelled, so this matches rather than introducing a second convention.
func splitCommaList(raw string) []string {
	var out []string
	for p := range strings.SplitSeq(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// jobServiceAccounts is the operator's allow-list, plus the seeded templates' accounts in demo mode.
//
// Demo mode adds to the list rather than switching the check off: the rule is what the demo has to
// show, and an editable seeded template that a save then refuses would be the demo contradicting the
// product. The seeded accounts exist nowhere but in the fake cluster, so widening the list there grants
// nothing.
func jobServiceAccounts(cfg config) []string {
	out := splitCommaList(cfg.jobServiceAccounts)
	if cfg.demo {
		out = append(out, demo.ServiceAccounts()...)
	}
	return out
}

// logWebhookState says out loud which of the two states the webhook routes are in.
//
// Worth a line at startup because both are silent otherwise. Configured, these are the only
// endpoints a machine outside the cluster can reach and they create Jobs — an operator should see
// that in the log they read after every deploy. Unconfigured, every delivery is refused with a 401,
// and the symptom is a red hook in a forge's settings with nothing in krow to explain it.
func logWebhookState(cfg config, logger *slog.Logger) {
	if cfg.webhookSecret == "" {
		logger.Info("the forge webhook routes are disabled: no KROW_WEBHOOK_SECRET (or the older " +
			"KROW_GITHUB_WEBHOOK_SECRET), so every delivery is refused. This is the default and is " +
			"fail-closed by design")
		return
	}
	logger.Warn("the forge webhook routes are ENABLED. POST /hooks/{github,gitlab,bitbucket}/" +
		"{definition} creates a Job for anyone holding that definition's derived secret, with no " +
		"session and no role. Treat those secrets as credentials that can run code in the jobs " +
		"namespace")
}

// liveLogs exposes the cluster's log-following, or nil.
//
// A type assertion rather than a field, because the composition root already decides between *apply.Cluster
// and apply.Unavailable and this is the one capability only the former has. Returning an untyped nil matters:
// a typed nil in the interface would be non-nil at the call site, and the launch flow would redirect to a
// stream that can never fill.
func liveLogs(applier port.Applier) port.LiveLogs {
	if live, ok := applier.(port.LiveLogs); ok {
		return live
	}
	return nil
}

// inspector exposes the cluster's read-back, or nil, by the same untyped-nil rule as liveLogs:
// apply.Unavailable cannot inspect, and a typed nil would render "could not check" as a crash.
func inspector(applier port.Applier) port.WorkloadInspector {
	if i, ok := applier.(port.WorkloadInspector); ok {
		return i
	}
	return nil
}

// activeRuns exposes the cluster's list of runs in progress, or nil — untyped, for the reason inspector
// gives.
func activeRuns(applier port.Applier) port.ActiveRuns {
	if a, ok := applier.(port.ActiveRuns); ok {
		return a
	}
	return nil
}

// liveRunners is the read of one runner in progress, or nil. In demo mode the output comes from logs, the
// generator the archiving watcher reads too: the fake apiserver answers every log request with "fake logs".
func liveRunners(applier port.Applier, logs *demo.LogSource) port.LiveRunners {
	live, ok := applier.(port.LiveRunners)
	if !ok {
		return nil
	}
	if logs != nil {
		return demo.LiveRunners{LiveRunners: live, Logs: logs}
	}
	return live
}

func activeRunners(applier port.Applier) port.ActiveRunners {
	if a, ok := applier.(port.ActiveRunners); ok {
		return a
	}
	return nil
}

// secretInventory picks which Secret lister the drift checks read through.
//
// Production uses the metadata-only client — PartialObjectMetadata has no Data field, so no secret
// value exists in this process even momentarily. The demo cannot: client-go's fake metadata client
// and fake clientset are two separate object stores, so the Secrets the seed writes through one are
// invisible to the other, and every drift screen reported every credential as gone. The typed
// inventory reads the same fake the seed wrote — and in demo the "values" are generated and already
// in-process, because the fake apiserver is this process.
func secretInventory(cfg config, clients *kube.Clients) port.SecretInventory {
	if cfg.demo {
		return &secretwrite.TypedInventory{Client: clients.Typed}
	}
	return &secretwrite.Inventory{Client: clients.Metadata}
}
