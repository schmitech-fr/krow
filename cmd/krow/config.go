// The process configuration: flags, environment and the demo defaults.

package main

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

type config struct {
	addr          string
	dataDir       string
	catalogDir    string
	jobsNamespace string
	// arcNamespace is the namespace an Actions Runner Controller puts its ephemeral runner
	// pods in. Empty — the default — means krow observes nothing and the Runners screen has
	// nothing to show, which is the right reading of "not configured": ARC is a separate
	// product that may well not be installed.
	//
	// One namespace and not a list, deliberately. Every extra namespace is a Role somebody has
	// to grant in a namespace krow does not own, and the failure of a missing grant is silent
	// on ARC's side; a single value keeps the answer to "which namespace do I grant" singular.
	arcNamespace string
	// arcRepositories maps a runner scale set to the forge URL of the repository it serves, as
	// `name=url` pairs, so an archived runner row can link to where its run is readable.
	//
	// Configuration and not something krow reads from the cluster, and the reason is written out
	// at watch.ForgeLinks: the object that would give a precise per-run link also carries the
	// runner's registration credential, and RBAC cannot grant less than the whole object. The
	// chart derives these pairs from the scale-set values it already holds, so an operator
	// usually sets nothing.
	arcRepositories string
	demo            bool
	demoDays        int
	// allowSecretCreation is gray area 1, resolved as option B. Off by default: it
	// weakens the secrets guarantee from "krow never stores, reads or transmits a
	// secret value" to "krow never stores or reads one; at your explicit request it
	// forwards one, once". See internal/krow/port.SecretWriter.
	allowSecretCreation bool
	gitImage            string
	// jobNetworkPolicies decides whether a NetworkPolicy is emitted beside every job.
	//
	// Off by default. A NetworkPolicy does nothing at all unless the cluster's CNI implements one,
	// so emitting them everywhere shipped an object that looked like an egress control and, on a
	// large number of clusters, was decoration — and a control that is sometimes theatre is the one
	// people stop checking. It is the operator's call, made once. See emit.Builder.NetworkPolicies
	// for what turning it on restores, and ui.egressLabel for how the screens tell the truth while
	// it is off.
	jobNetworkPolicies bool
	// auth turns on krow's own accounts. Off by default, and that default is a deliberate
	// compatibility choice rather than a security opinion: an existing install upgrading to this
	// version must not become unreachable because nobody had a password yet. The startup log
	// says loudly what running without it means.
	auth bool
	// authSecure marks the session cookie Secure and switches it to the __Host- prefix. Not
	// inferred per request: a cookie that is sometimes Secure gets replaced by one that is not.
	authSecure bool
	// sessionIdle is how long a session survives without a request.
	sessionIdle time.Duration
	// sessionMax bounds a session from its sign-in, however active (audit SEC-41).
	sessionMax time.Duration
	// bootstrapUser and bootstrapPassword create the first administrator on an install that has
	// no accounts. The password is never generated and never logged.
	bootstrapUser     string
	bootstrapPassword string
	// resetAdminPassword re-applies a password to the existing administrator at startup.
	//
	// Empty is the normal state and does nothing. Deliberately *not* the same key as
	// bootstrapPassword: see resetAdminPassword in identity.go for why making that one
	// authoritative on every boot would revert a chosen password on every pod restart.
	resetAdminPassword string
	// maxActiveDeadline is the ceiling, in seconds, on how long an emitted job may run. Zero means no
	// ceiling, which is the default and what every install had before this existed.
	//
	// It has to *default* the value as well as cap it, and that is the whole point: ActiveDeadlineSeconds is
	// a pointer and nil means "no deadline", so a ceiling that only refused larger explicit values would
	// leave the unbounded case — the easiest one to reach, since it is what happens when the field is left
	// blank — completely unbounded.
	maxActiveDeadline int64
	// registryMirror replaces the registry host of every emitted image reference. Empty is the default
	// and rewrites nothing.
	//
	// It exists because of a quota rather than a preference: an unauthenticated Docker Hub pull is
	// rate-limited per IP, so jobs eventually fail to start for a reason unrelated to the jobs. The
	// digest is never rewritten, which is what keeps a mirror from being a way to substitute code.
	registryMirror string

	// repoSyncImage is the image the repository sync Job's collector runs in: krow's own, which the
	// chart passes. Empty switches syncing off. repoSyncServiceAccount is the account that Job runs
	// as, the only one allowed to write a repository's variables ConfigMap.
	repoSyncImage          string
	repoSyncServiceAccount string
	// jobServiceAccounts is a comma list of the ServiceAccounts a job may run under besides the default
	// one, which is always allowed. An operator's list and never an author's choice: a pod inherits its
	// account's imagePullSecrets and whatever admission policy or workload identity is keyed on that
	// name, so the name is a privilege and the author is the party it must not be handed to (SEC-56).
	jobServiceAccounts string
	// imagePullSecrets is a comma list of Secret names put on the job ServiceAccount. Not needed on EKS
	// with a node IAM role, where the kubelet reaches ECR without a Secret at all — the arrangement to
	// prefer, because it leaves nothing in the cluster to rotate.
	imagePullSecrets string
	// webhookSecret authenticates a forge delivery, as an HMAC over the request body. Empty
	// refuses every delivery — the route creates Jobs, so "no secret configured" must mean
	// unreachable and never "no signature expected".
	webhookSecret string
	// trustedProxies are the networks whose X-Forwarded-For may be believed for rate limiting.
	// Empty means believe nobody — see ui.AuthConfig.TrustedProxies and audit finding SEC-9.
	trustedProxies string
	// verifyConcurrency bounds how many passwords are hashed at once. Zero uses the default.
	verifyConcurrency int
	// crd turns on the Project and Inventory custom resources: repositories and fleets as Kubernetes
	// objects, applied by a GitOps controller and stored by krow. Job templates are authored on the
	// screen only (the Definition CRD was removed on 2026-11-17).
	//
	// Off by default and deliberately so. It needs a CRD installed and RBAC on a group nothing else
	// touches, and an instance that does not want GitOps must not fail to start because a resource
	// it never asked for is absent.
	crd bool
	// oidcIssuer turns on single sign-on. Empty — the default — leaves the login screen as it was.
	//
	// SSO is not a razor question: every organisation large enough to run this has an identity
	// provider and a policy against local accounts, so it is an entry condition. What *is* a
	// decision is that local accounts stay enabled alongside it unless oidcOnly is set — the
	// bootstrap administrator is the way back in when the provider is unreachable, and being locked
	// out of a job runner by an outage in a different system is the worse failure.
	oidcIssuer string
	// oidcClientID and oidcClientSecret register krow as a confidential client. The secret is read
	// from the environment only: a secret on a command line is a secret in every `ps` and in the
	// pod spec.
	oidcClientID     string
	oidcClientSecret string
	// oidcRedirectURL is krow's own callback, absolute. Configured and never derived from the Host
	// header, which is the whole control: a redirect_uri built from a header is one an attacker can
	// aim, and the provider would send the code wherever it was told.
	oidcRedirectURL string
	// oidcScopes are requested beyond `openid`. Empty means profile and email.
	oidcScopes string
	// oidcUsernameClaim and oidcGroupsClaim are where the handle and the group list come from.
	// Providers disagree, and a role that silently did not apply because the claim was called
	// something else is a failure nobody thinks to look for.
	oidcUsernameClaim string
	oidcGroupsClaim   string
	// oidcRoleMap maps groups to krow roles, as "admin=platform-sre,author=developers". The
	// strongest match wins.
	oidcRoleMap string
	// oidcOrganisationMap maps groups to a role *inside an organisation*, as
	// "platform-sre=infra:admin,developers=apps:author". The organisation and the membership are
	// created just-in-time at the first sign-in that needs them.
	//
	// Stateless in the sense the product means it: the directory and this string are the source of
	// truth, and every row it writes is re-derived from them at the next sign-in — including the
	// removals, so a membership cannot outlive the group claim that justified it. It owns exactly the
	// organisations it names; anything not named here is managed by hand and left alone.
	oidcOrganisationMap string
	// oidcDefaultRole is what an authenticated user with no matching group gets. Viewer by default:
	// authenticating says who somebody is, never what they may do.
	oidcDefaultRole string
	// oidcLabel is the sign-in button's text. The operator's own word for their provider.
	oidcLabel string
	// oidcOnly removes the password form. For an install whose policy forbids local passwords and
	// which has accepted that an unreachable provider means nobody can sign in.
	oidcOnly bool
	// oidcCAFile is a PEM bundle trusted beside the system roots when talking to the provider, for an
	// issuer behind an internal CA. Added, never substituted, and there is no flag to skip
	// verification: the TLS connection is what authenticates the token (see package oidc).
	oidcCAFile string

	// crdNamespace is where Project and Inventory resources are read from. krow's own namespace by
	// default, so that declaring one means write access *there* rather than to the namespace jobs run
	// in — which is the separation the whole product is arranged around.
	crdNamespace string
	// crdOrganisation is which organisation repositories and inventories arriving from git belong to,
	// by *name*.
	//
	// A name and not an id, because an operator writing a values file has the name in front of them and
	// a ULID nowhere; it is resolved to an id at startup, and an unknown name fails the start rather
	// than silently owning nothing. Defaults to model.DefaultOrganisation.
	//
	// It is configuration rather than a field of the CRs, and that is the security half: a CR that
	// named its own organisation would make write access to one namespace of custom resources into
	// write access to every organisation's library.
	crdOrganisation string
	// crdAuthoring is the removed --crd-authoring, still parsed so that setting it is refused with an
	// explanation rather than with "flag provided but not defined".
	crdAuthoring bool
}

// devCatalogDir is where the catalog lives in a checkout.
const devCatalogDir = "./catalog"

// devDataDir is the demo archive's location outside a container.
//
// The OS temporary directory rather than the working tree, and the reason is a crash rather
// than a preference. meta.db is opened WAL, and WAL coordinates readers and writers through a
// shared-memory index that SQLite implements by mmapping a -shm file. A network filesystem —
// an SMB share, a mapped Windows drive, NFS — cannot provide that mapping, and the failure is
// not an error the process can report: it is a fault inside the SQLite library, which on
// Windows surfaces as "unexpected fault address" and takes the process down before anything
// has been logged.
//
// A checkout on a mapped drive is an ordinary way to work, so defaulting the demo's database
// into the working tree meant `go run ./cmd/krow --demo` crashing for anyone who does. The
// temporary directory is local storage on every platform this runs on.
//
// The same constraint applies in production and is worth stating there too: --data-dir must be
// backed by a local or block volume, never an NFS or SMB PersistentVolume. See docs.
func devDataDir() string { return filepath.Join(os.TempDir(), "krow-demo") }

// applyDevDefaults makes `go run ./cmd/krow --demo` work in a checkout.
//
// The defaults for --data-dir and --catalog-dir are /data and /etc/krow/catalog, which are
// the right answers in a container and exist on no developer's laptop. Before this, the
// binary's first act in demo mode was to fail on MkdirAll("/data") or on a catalog directory
// that is not there — so the documented one-line way to try the product only worked through
// Docker, and the plain `go run` that any contributor reaches for first did not.
//
// Three constraints on the fallback, which is why it is this narrow:
//
//   - Only in demo mode. A production container that has lost its volume mount must fail
//     loudly, not quietly write its archive into the working directory.
//   - Only when the configured path does not exist, so an explicit flag always wins and a
//     real /data is never bypassed.
//   - Logged when it happens. A path chosen by the program rather than by the operator has
//     to be visible, and it is also printed by /debug/info.
func (c *config) applyDevDefaults(logger *slog.Logger) {
	if !c.demo {
		return
	}
	if c.dataDir == "/data" && !dirExists("/data") {
		c.dataDir = devDataDir()
		logger.Info("demo mode: /data does not exist, keeping the archive in the temporary directory "+
			"(local storage: SQLite's WAL index cannot live on a network share)",
			"dataDir", c.dataDir)
	}
	if c.catalogDir == "/etc/krow/catalog" && !dirExists(c.catalogDir) && dirExists(devCatalogDir) {
		c.catalogDir = devCatalogDir
		logger.Info("demo mode: using the catalog from the checkout",
			"catalogDir", c.catalogDir)
	}
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// probe requests /readyz from an instance listening on addr and reports whether it is ready.
//
// It reads readiness rather than liveness deliberately. A container that is up but cannot
// serve — no runtimes loaded, migrations incomplete, an unreachable API server — is a
// container `docker compose up --wait` should keep waiting on, and a `depends_on:
// service_healthy` should not release. /healthz would answer "the process exists", which
// nothing needs a health check to discover.
//
// addr is a listen address, so ":8080" and "0.0.0.0:8080" both mean "this container's 8080".
// Neither is dialable as written, hence the rewrite to loopback: the probe runs inside the
// container's own network namespace.
func probe(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("healthcheck: %q is not a listen address: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	url := "http://" + net.JoinHostPort(host, port) + "/readyz"

	// Short and non-retrying: Docker supplies the interval, the timeout and the retry count,
	// and a probe that retried internally would multiply them into something nobody
	// configured.
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("healthcheck: %s: %w", url, err)
	}
	defer resp.Body.Close()
	// The body is drained rather than read: /readyz names the failing component, but this
	// runs where nobody reads stdout. `docker inspect` shows the exit status, and the
	// detail is one `curl /readyz` away from outside.
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: %s returned %s", url, resp.Status)
	}
	return nil
}
