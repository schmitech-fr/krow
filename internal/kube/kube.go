// Package kube bootstraps the Kubernetes clients, shared by krow and KubeCron.
//
// Two clients, and the split is a security property rather than a convenience:
//
//   - Typed is the normal clientset, used for batch, core (pods, configmaps,
//     serviceaccounts) and networking.
//   - Metadata is a metadata-only client. Every Secret access in the product goes
//     through it, and it returns *metav1.PartialObjectMetadata — a type with no Data
//     field. `corev1.Secret` appears nowhere in the codebase, which is what makes the
//     "krow never reads a secret value" claim checkable by grep rather than by trust.
package kube

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Clients is the bundle handed to everything that talks to the API server.
type Clients struct {
	Typed    kubernetes.Interface
	Metadata metadata.Interface
	// Dynamic reads and writes custom resources — today, the Definition CRD and nothing else.
	//
	// A third client rather than a typed one, because krow does not own the Definition Go types at
	// runtime: they are model.DefinitionSpec, which is stdlib-only by rule and cannot import
	// apimachinery. The dynamic client decodes to unstructured and internal/krow/crd converts through
	// the model's own JSON tags — which is the whole payoff of that rule.
	Dynamic dynamic.Interface
	// Config is kept so an informer factory can be built from the same settings.
	Config *rest.Config
	// Source records how the config was obtained, for the startup log line and the
	// UI's diagnostics page. "in-cluster" in production; anything else is dev.
	Source string
	// ServerVersion is what the reachability probe read, kept so the caller logs the
	// version it actually proved rather than asking a second time. The second ask was
	// a second chance to hit the startup window described at APIServerProbeTimeout —
	// a race that had been waited out and was then re-run without the waiting.
	ServerVersion string
}

// DevKubeconfigEnv names the escape hatch for local development.
//
// Production is in-cluster only and stores no kubeconfig — that is a stated
// constraint of the product. But the compose stack runs krow as a plain container
// against a k3s container, which is not in-cluster by any definition, so there has to
// be a door. It is a single environment variable, it is logged loudly at startup, and
// the readiness endpoint reports the source so a dev config in production is visible
// rather than silent.
const DevKubeconfigEnv = "KROW_DEV_KUBECONFIG"

// New builds the clients, preferring in-cluster config.
func New(ctx context.Context) (*Clients, error) {
	cfg, source, err := loadConfig()
	if err != nil {
		return nil, err
	}

	// Batch workloads are bursty at the top of the hour; the client-go defaults
	// (5 QPS / 10 burst) would throttle the archive watcher exactly when a hundred
	// CronJobs fire together.
	cfg.QPS = 50
	cfg.Burst = 100
	cfg.UserAgent = "krow"

	typed, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build typed client (%s): %w", source, err)
	}
	meta, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build metadata client (%s): %w", source, err)
	}

	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build dynamic client (%s): %w", source, err)
	}

	// The probe gets its own config, because it is the one call that must not hang for
	// ever and cfg must not carry a Timeout: cfg also builds the informers, and a
	// rest.Config timeout applies to watches, which are long-lived by design. Copying
	// it is how the deadline stays local to the probe.
	probeCfg := rest.CopyConfig(cfg)
	probeCfg.Timeout = probeAttemptTimeout
	probe, err := discovery.NewDiscoveryClientForConfig(probeCfg)
	if err != nil {
		return nil, fmt.Errorf("build discovery client (%s): %w", source, err)
	}

	version, err := waitForAPIServer(ctx, probe, cfg.Host, source, APIServerProbeTimeout, probeInterval)
	if err != nil {
		return nil, err
	}

	return &Clients{
		Typed: typed, Metadata: meta, Dynamic: dyn,
		Config: cfg, Source: source, ServerVersion: version,
	}, nil
}

// APIServerProbeTimeout bounds how long New waits for the API server to answer.
//
// There is a wait at all because the first seconds of a pod's life are exactly when the
// answer can be wrong, and the wrong answer looks like a configuration error nobody made.
// A projected service account token is a JWT carrying `iat`/`nbf`, and the apiserver
// validating it allows one minute of clock leeway. On a control plane where one node's
// clock is further behind than that, every token younger than (skew - leeway) is refused
// by that node as *not valid yet* — a 401, which client-go renders as "the server has
// asked for the client to provide credentials". That sentence reads like a missing
// ServiceAccount or a broken RBAC binding, and it is neither.
//
// Diagnosed on a real cluster 2026-08-09 and worth writing down because none of it is
// guessable from krow's own logs: three apiservers behind 10.96.0.1, one of them 79
// seconds slow, so a token was refused for its first ~19 seconds by whichever share of
// requests balanced onto that node. krow's first container asked at one second old and
// exited, the second at six and exited, the third at twenty and has been running since.
// The remedy is NTP on that node; krow's job is not to be the thing that converts
// somebody's clock skew into CrashLoopBackOff. The same window covers the other shapes of
// this — an apiserver restarting under a rollout, a CNI still programming the new pod.
//
// Exiting on the first refusal is the shape this codebase refuses everywhere else: the
// question is "can a new process fix this", and here it cannot — only waiting can, and a
// crash loop is a way of not waiting while burying the reason behind a restart count.
//
// Bounded, because krow genuinely cannot work without an apiserver: after the window the
// last error is returned unchanged and the process still fails, loudly and with the same
// message it always had. Bounded also means a skew of more than about two minutes still
// crash-loops, which is correct — that cluster is broken in ways no client should paper
// over. The value is set against the chart's startupProbe, which is what stops the
// liveness probe cutting the wait short: change one and read the other.
const APIServerProbeTimeout = 60 * time.Second

const (
	// One attempt must not outlive the window, or a hung apiserver would produce one
	// attempt and no retry.
	probeAttemptTimeout = 10 * time.Second
	probeInterval       = 2 * time.Second
)

// waitForAPIServer asks for the server version until it gets one or the window closes.
//
// Every failure is retried rather than a chosen few. The distinction between a transient
// refusal and a permanent one is not available here — a 401 is the transient case this
// exists for, and a 403 or a TLS failure is a misconfiguration that will fail the same way
// a minute later, having cost a minute of a pod that was going to crash-loop regardless.
func waitForAPIServer(ctx context.Context, d discovery.DiscoveryInterface,
	host, source string, window, interval time.Duration) (string, error) {

	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()

	for attempt := 1; ; attempt++ {
		v, err := d.ServerVersion()
		if err == nil {
			if attempt > 1 {
				slog.Warn("api server answered after retrying; the first attempts were refused",
					"host", host, "source", source, "attempts", attempt)
			}
			return v.GitVersion, nil
		}
		// Wrapped now, so what is returned after the window is the reason the last
		// attempt failed and not "context deadline exceeded", which names nothing.
		last := fmt.Errorf("reach api server via %s (%s): %w", host, source, err)
		select {
		case <-ctx.Done():
			return "", last
		default:
		}
		slog.Warn("api server did not answer; retrying rather than exiting",
			"host", host, "source", source, "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return "", last
		case <-time.After(interval):
		}
	}
}

func loadConfig() (*rest.Config, string, error) {
	cfg, inClusterErr := rest.InClusterConfig()
	if inClusterErr == nil {
		return cfg, "in-cluster", nil
	}

	path := os.Getenv(DevKubeconfigEnv)
	if path == "" {
		return nil, "", fmt.Errorf(
			"no in-cluster config and %s is unset: %w", DevKubeconfigEnv, inClusterErr)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, "", fmt.Errorf("load dev kubeconfig %s: %w", path, err)
	}
	return cfg, "dev-kubeconfig:" + path, nil
}
