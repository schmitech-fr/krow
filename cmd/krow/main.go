// Command krow is the job-execution product, and this file is its composition root: every
// decision about which implementation gets wired to which interface is made here and nowhere
// else, so "what does this binary actually do" is answerable by reading one file.
//
// STATUS: everything wired below is real — the archive, the definition store, the runtime
// catalog, the library, the UI, the emitter, the apply path, the archiving watcher and its
// health reporting, accounts and organisations, the GitHub webhook, the live view, and the
// derived-status read-back. See the design notes' "Current state" for the authoritative list; this
// header once tracked a milestone and went stale, which is why it no longer tries.
//
// Two modes:
//
//	--demo     an in-process fake Kubernetes plus generated data, so the whole product —
//	           including registering credentials, applying manifests and launching — can be
//	           exercised on a laptop with nothing installed. Nothing schedules and no pod
//	           ever runs; every screen says so.
//	default    in-cluster, or a development kubeconfig via KROW_DEV_KUBECONFIG.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"krow/internal/archive/sqlitearchive"
	"krow/internal/krow/apply"
	"krow/internal/krow/auth"
	"krow/internal/krow/catalog"
	"krow/internal/krow/crd"
	"krow/internal/krow/demo"
	"krow/internal/krow/emit"
	"krow/internal/krow/fakecluster"
	"krow/internal/krow/follow"
	"krow/internal/krow/model"
	"krow/internal/krow/notify"
	"krow/internal/krow/store"
	"krow/internal/krow/ui"
	"krow/internal/krow/watch"
	"krow/internal/kube"
	"krow/internal/sqlitex"
	"krow/schema"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	if err := run(logger); err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	var cfg config
	flag.StringVar(&cfg.addr, "addr", env("KROW_ADDR", ":8080"), "listen address")
	flag.StringVar(&cfg.dataDir, "data-dir", env("KROW_DATA_DIR", "/data"), "directory for meta.db and logs/")
	flag.StringVar(&cfg.catalogDir, "catalog-dir", env("KROW_CATALOG_DIR", "/etc/krow/catalog"), "runtime catalog directory")
	flag.StringVar(&cfg.jobsNamespace, "jobs-namespace", env("KROW_JOBS_NAMESPACE", "krow-jobs"), "namespace emitted workloads land in")
	flag.StringVar(&cfg.arcNamespace, "arc-namespace", env("KROW_ARC_NAMESPACE", ""),
		"namespace an Actions Runner Controller runs its runner pods in; krow archives what "+
			"terminates there and launches nothing. Empty disables it")
	flag.StringVar(&cfg.arcRepositories, "arc-repositories", env("KROW_ARC_REPOSITORIES", ""),
		"where each runner scale set's runs can be read, as scaleSetName=https://forge/owner/repo "+
			"pairs separated by commas. Empty means the Runners screen links nowhere")
	flag.BoolVar(&cfg.demo, "demo", envBool("KROW_DEMO"), "run with generated data against an in-process fake cluster")
	flag.BoolVar(&cfg.crd, "crd", envBool("KROW_CRD"),
		"watch Project and Inventory custom resources and store them in the library (needs the CRDs installed)")
	flag.StringVar(&cfg.crdNamespace, "crd-namespace", env("KROW_CRD_NAMESPACE", ""),
		"namespace Project and Inventory resources are read from; empty means krow's own")
	flag.StringVar(&cfg.crdOrganisation, "crd-organisation", env("KROW_CRD_ORGANISATION", model.DefaultOrganisation),
		"organisation, by name, that repositories and inventories from custom resources belong to")
	flag.BoolVar(&cfg.crdAuthoring, "crd-authoring", envBool("KROW_CRD_AUTHORING"),
		"removed: refused at startup with an explanation")
	flag.StringVar(&cfg.oidcIssuer, "oidc-issuer", env("KROW_OIDC_ISSUER", ""),
		"OpenID Connect issuer URL; empty disables single sign-on")
	flag.StringVar(&cfg.oidcClientID, "oidc-client-id", env("KROW_OIDC_CLIENT_ID", ""),
		"OIDC client id")
	flag.StringVar(&cfg.oidcRedirectURL, "oidc-redirect-url", env("KROW_OIDC_REDIRECT_URL", ""),
		"krow's own callback URL, absolute, e.g. https://krow.example.com/login/sso/callback")
	flag.StringVar(&cfg.oidcScopes, "oidc-scopes", env("KROW_OIDC_SCOPES", ""),
		"extra scopes, comma separated; empty means profile,email")
	flag.StringVar(&cfg.oidcUsernameClaim, "oidc-username-claim", env("KROW_OIDC_USERNAME_CLAIM", ""),
		"claim to take the username from; empty tries preferred_username, then email, then sub")
	flag.StringVar(&cfg.oidcGroupsClaim, "oidc-groups-claim", env("KROW_OIDC_GROUPS_CLAIM", "groups"),
		"claim carrying the group list, for role mapping")
	flag.StringVar(&cfg.oidcRoleMap, "oidc-role-map", env("KROW_OIDC_ROLE_MAP", ""),
		"group to role mapping, e.g. admin=platform-sre,author=developers; the strongest match wins")
	flag.StringVar(&cfg.oidcOrganisationMap, "oidc-organisation-map",
		env("KROW_OIDC_ORGANISATION_MAP", ""),
		"group to organisation:role mapping, e.g. platform-sre=infra:admin,developers=apps:author; "+
			"the organisation and the membership are created if absent, and a membership no claim "+
			"justifies is removed at the next sign-in")
	flag.StringVar(&cfg.oidcDefaultRole, "oidc-default-role", env("KROW_OIDC_DEFAULT_ROLE", "viewer"),
		"role for an authenticated user whose groups match nothing")
	flag.StringVar(&cfg.oidcLabel, "oidc-label", env("KROW_OIDC_LABEL", ""),
		"the sign-in button's text, e.g. \"Sign in with Okta\"")
	flag.BoolVar(&cfg.oidcOnly, "oidc-only", envBool("KROW_OIDC_ONLY"),
		"remove the local password form; the provider becomes the only way in")
	flag.StringVar(&cfg.oidcCAFile, "oidc-ca-file", env("KROW_OIDC_CA_FILE", ""),
		"PEM file of CA certificates trusted, beside the system roots, for the OIDC provider")
	flag.IntVar(&cfg.demoDays, "demo-days", envInt("KROW_DEMO_DAYS", 7), "days of generated history in demo mode")
	flag.BoolVar(&cfg.allowSecretCreation, "allow-secret-creation", envBool("KROW_ALLOW_SECRET_CREATION"),
		"let the UI create a Kubernetes Secret from values typed into a form (weakens the secrets guarantee; see the README)")
	flag.StringVar(&cfg.gitImage, "git-image", env("KROW_GIT_IMAGE", emit.DefaultGitImage),
		"digest-pinned image used by the git clone init container")
	flag.BoolVar(&cfg.jobNetworkPolicies, "job-network-policies", envBool("KROW_JOB_NETWORK_POLICIES"),
		"emit a NetworkPolicy beside every job (off by default; needs a CNI that enforces them)")
	healthcheck := flag.Bool("healthcheck", false,
		"probe a running instance's /readyz and exit 0 or 1, instead of starting the server")
	flag.BoolVar(&cfg.auth, "auth", envBool("KROW_AUTH"),
		"enable krow's own accounts, roles and sessions (off means anyone who can reach the UI can run code)")
	flag.BoolVar(&cfg.authSecure, "auth-secure-cookie", envBool("KROW_AUTH_SECURE_COOKIE"),
		"mark the session cookie Secure and __Host- prefixed; set this whenever krow is served over TLS")
	flag.DurationVar(&cfg.sessionIdle, "session-idle", 12*time.Hour,
		"how long a session survives without a request")
	flag.DurationVar(&cfg.sessionMax, "session-max", 7*24*time.Hour,
		"how long a session lives at most, however active, counted from the sign-in")
	flag.StringVar(&cfg.bootstrapUser, "bootstrap-admin", env("KROW_BOOTSTRAP_ADMIN", "admin"),
		"username of the first administrator, created only when no accounts exist")
	flag.Int64Var(&cfg.maxActiveDeadline, "max-active-deadline", envInt64("KROW_MAX_ACTIVE_DEADLINE", 0),
		"ceiling in seconds on how long an emitted job may run. Applied as the default when a job names "+
			"no timeout, because a blank field otherwise means no deadline at all. 0 disables the ceiling")
	flag.StringVar(&cfg.registryMirror, "registry-mirror", env("KROW_REGISTRY_MIRROR", ""),
		"replace the registry host of every emitted image, e.g. 123456.dkr.ecr.eu-west-1.amazonaws.com. "+
			"The repository path and the digest are kept, so a mirror serving different bytes fails the "+
			"pull rather than running something else")
	flag.StringVar(&cfg.imagePullSecrets, "image-pull-secrets", env("KROW_IMAGE_PULL_SECRETS", ""),
		"comma-separated Secret names to put on the job ServiceAccount, for a private registry. Not "+
			"needed on EKS with a node IAM role")
	flag.StringVar(&cfg.trustedProxies, "trusted-proxy-cidrs", env("KROW_TRUSTED_PROXY_CIDRS", ""),
		"comma-separated networks whose X-Forwarded-For may be believed for rate limiting; empty trusts nobody")
	flag.IntVar(&cfg.verifyConcurrency, "verify-concurrency", envInt("KROW_VERIFY_CONCURRENCY", auth.DefaultVerifyConcurrency),
		"how many passwords may be hashed at once; bounds the CPU an unauthenticated caller can spend")
	// Environment only, alongside the bootstrap password and for the same reason: a flag value is
	// visible in `ps`, in the Deployment's own pod spec, and in anything that logs a command line.
	// One secret for all three forges, and the GitHub-shaped name is still honoured because it is
	// what every existing chart value and every existing doc says. The per-definition key is derived
	// from it *and from the engine*, so the routes stay separated whichever variable it arrived in.
	cfg.webhookSecret = env("KROW_WEBHOOK_SECRET", env("KROW_GITHUB_WEBHOOK_SECRET", ""))
	// The OIDC client secret, for the same reason and read the same way. Every other --oidc-* knob
	// is a flag; this one deliberately is not, and the chart injects it from a Secret.
	cfg.oidcClientSecret = env("KROW_OIDC_CLIENT_SECRET", "")
	// Environment only, like every other credential this binary reads. There is no flag: a reset
	// password on a command line is a reset password in `ps` and in the pod spec.
	cfg.resetAdminPassword = env("KROW_RESET_ADMIN_PASSWORD", "")
	flag.StringVar(&cfg.bootstrapPassword, "bootstrap-admin-password", env("KROW_BOOTSTRAP_ADMIN_PASSWORD", ""),
		"password for the first administrator; required with --auth on a fresh install, and must be changed on first sign-in")
	retainPass := flag.Bool("retain", envBool("KROW_RETAIN"),
		"run one log-retention pass against --data-dir and exit, instead of starting the server")
	retainLogDays := flag.Int("retain-log-days", envInt("KROW_RETAIN_LOG_DAYS", 30),
		"with -retain: delete log shards older than this many days. 0 seals past days and deletes nothing")
	retainMetaDays := flag.Int("retain-meta-days", envInt("KROW_RETAIN_META_DAYS", 0),
		"with -retain: delete execution history rows older than this many days, children included. "+
			"0 keeps history for ever (the default) — rows are small, and a year of them is a report. "+
			"Must be at least -retain-log-days: a row whose logs still exist is their only pointer")
	retainActivityDays := flag.Int("retain-activity-days", envInt("KROW_RETAIN_ACTIVITY_DAYS", 365),
		"with -retain: delete Activity Stream entries older than this many days. 0 keeps them for ever")
	flag.StringVar(&cfg.repoSyncImage, "repo-sync-image", env("KROW_REPO_SYNC_IMAGE", ""),
		"krow's own image, for the repository sync Job that reads host_vars and group_vars. "+
			"The chart passes the image it deploys. Empty: repositories are never synced")
	flag.StringVar(&cfg.repoSyncServiceAccount, "repo-sync-service-account",
		env("KROW_REPO_SYNC_SERVICE_ACCOUNT", "krow-repo-sync"),
		"the ServiceAccount the repository sync Job runs as, in the jobs namespace")
	flag.StringVar(&cfg.jobServiceAccounts, "job-service-accounts", env("KROW_JOB_SERVICE_ACCOUNTS", ""),
		"comma-separated ServiceAccounts a job may run under, besides krow-job-default which is always "+
			"allowed. A save naming any other account is refused; krow's own and the repository sync's "+
			"account are refused even when listed")
	var rv repoVarsArgs
	repoVarsPass := flag.Bool("repo-vars", false,
		"run the repository sync Job's collector over a checkout and exit: read host_vars and group_vars "+
			"and write them into the repository's ConfigMap. Emitted by krow, never run by hand")
	flag.StringVar(&rv.dir, "repo-vars-dir", "", "with -repo-vars: the checkout")
	flag.StringVar(&rv.namespace, "repo-vars-namespace", "", "with -repo-vars: the namespace of the ConfigMap")
	flag.StringVar(&rv.project, "repo-vars-project", "", "with -repo-vars: the repository's name in the library")
	flag.StringVar(&rv.url, "repo-vars-url", "", "with -repo-vars: the URL the checkout was cloned from")
	flag.StringVar(&rv.revision, "repo-vars-revision", "", "with -repo-vars: the revision the checkout was cloned at")
	flag.Func("repo-vars-inventory", "with -repo-vars: an inventory file to read, relative to the checkout (repeatable)",
		func(v string) error { rv.inventories = append(rv.inventories, v); return nil })
	flag.Parse()

	// The container's own health probe, and the reason it is a flag on this binary rather
	// than a curl in the Dockerfile: the image is distroless static. It has no shell, no
	// curl and no wget, which is the point — there is nothing in it for a compromised job
	// to use. A HEALTHCHECK still has to run *something* inside the container, so the
	// something is this.
	//
	// It exits before any of the setup below, so probing never opens the database, never
	// touches the catalog and cannot itself be the reason a container is unhealthy.
	if *healthcheck {
		return probe(cfg.addr)
	}

	// Before any setup, so the refusal is the first and only thing the operator reads.
	// --crd-authoring was removed: the screens no longer write custom resources. Refused rather than
	// ignored, because an operator who set it expects saves on the screen to reach git-visible objects,
	// and a flag that silently stopped doing that would lose their edits at the next reconcile.
	if cfg.crdAuthoring {
		return fmt.Errorf("--crd-authoring (KROW_CRD_AUTHORING) was removed: the screens no longer " +
			"write Definition, Runtime, Project or Inventory resources. Drop the flag. Objects it " +
			"published stay in the cluster and are now read-only on the screens: change them in git")
	}

	cfg.applyDevDefaults(logger)

	// The retention pass. Exits after one pass and never starts a server, because the thing
	// that decides *when* it runs is a CronJob in the cluster — see cmd/krow/retain.go for why
	// that is not a timer in here.
	//
	// Placed after applyDevDefaults so `go run ./cmd/krow -retain -demo` finds the same
	// temporary directory the demo wrote to, and before every other setup step so it opens
	// nothing it does not need: no catalog, no cluster client, no informer.
	// The repository sync Job's collector: before every setup step for the same reason as -retain,
	// and before applyDevDefaults too — it has no data directory to default.
	if *repoVarsPass {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return repoVarsOnce(ctx, rv, logger)
	}

	if *retainPass {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return retainOnce(ctx, cfg, *retainLogDays, *retainMetaDays, *retainActivityDays, logger)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Every background component this process starts, and what it is doing. Built here because
	// this is where the long-lived phase begins: everything below that runs in a goroutine goes
	// through comps.run, which is the only way to start one. See cmd/krow/components.go — a
	// component started outside it would be exactly the invisible component audit OBS-5 is about.
	comps := newComponents(time.Now)

	if err := os.MkdirAll(filepath.Join(cfg.dataDir, "logs"), 0o750); err != nil {
		return fmt.Errorf("create data dir %s: %w", cfg.dataDir, err)
	}

	metaPath := filepath.Join(cfg.dataDir, "meta.db")
	db, err := sqlitex.Open(ctx, metaPath, sqlitex.RoleMeta)
	if err != nil {
		return err
	}
	defer db.Close()
	// The product was renamed krun → krow on 2026-07-30, and the migration component is derived
	// from the schema directory's name — so a database from before the rename has its ledger
	// under the old name and would re-apply migration 0001 into tables that already exist.
	// Idempotent, one UPDATE, no-op on a fresh database and on every start after the first.
	if err := sqlitex.RenameComponent(ctx, db, "krun", "krow"); err != nil {
		return fmt.Errorf("adopt the pre-rename migration ledger: %w", err)
	}
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		return err
	}
	components, err := sqlitex.AppliedComponents(ctx, db)
	if err != nil {
		return err
	}
	logger.Info("archive ready", "path", metaPath, "components", components)

	arc := sqlitearchive.New(db, filepath.Join(cfg.dataDir, "logs"))
	defer arc.Close()
	defs := store.New(db)

	// Somewhere for everything to belong, before anything can be created.
	//
	// Unconditionally, and that is the point of doing it here rather than inside wireIdentity: with
	// authentication off nothing can be *chosen*, so the create paths fall back to this row — and a
	// fallback pointing at an organisation that does not exist would write rows no scope admits, which
	// is the bug it exists to prevent. wireIdentity ensures it too and that duplication is wanted: it
	// also joins the administrators to it, which is meaningless when there are no accounts.
	//
	// The id and not the name: organisation_id holds an id, and model.DefaultOrganisation is a name.
	defaultOrg, err := defs.EnsureDefaultOrganisation(ctx)
	if err != nil {
		return fmt.Errorf("ensure the default organisation exists: %w", err)
	}

	cat := catalog.NewLoader(cfg.catalogDir)
	if _, err := cat.Reload(); err != nil {
		return err
	}
	for _, rt := range cat.List() {
		logger.Info("runtime loaded",
			"name", rt.Metadata.Name,
			"image", rt.Spec.Image.Repository+"@"+rt.Spec.Image.Digest)
	}

	// The catalog is data the operator owns: a mounted ConfigMap in cluster, a bind
	// mount in compose. Polled rather than watched — a directory checked once a
	// minute does not justify an fsnotify dependency, and a missed reload only makes
	// the picker stale, never a manifest wrong.
	go watchCatalog(ctx, cat, logger)

	var clients *kube.Clients
	if cfg.demo {
		// Demo mode gets a cluster after all — an in-process fake one. Without it the
		// interesting half of the product is a set of disabled buttons: registering a
		// credential, applying a definition and launching a run are all cluster writes.
		// With it, the real apply, secret-write and mirror paths run against a real object
		// tracker, and the only thing missing is a kubelet. See internal/krow/fakecluster.
		clients, err = fakecluster.New(cfg.jobsNamespace)
		if err != nil {
			return err
		}
		logger.Warn("demo mode: an in-process fake cluster is attached. "+
			"Objects are applied to it and can be inspected, but nothing schedules and nothing runs: "+
			"a CronJob will never fire and a Job will never start a pod. All history is generated.",
			"namespace", cfg.jobsNamespace)
		if err := seedDemo(ctx, defs, arc, cfg, defaultOrg.UID, logger); err != nil {
			return err
		}
	} else {
		clients, err = kube.New(ctx)
		if err != nil {
			return err
		}
		if clients.Source != "in-cluster" {
			logger.Warn("using a development kubeconfig; this must never happen in cluster",
				"source", clients.Source, "host", clients.Config.Host)
		}
		// The version kube.New already proved, not a second call: asking again is a second
		// roll of the dice on the startup window kube.New exists to wait out.
		logger.Info("kubernetes reachable",
			"source", clients.Source, "host", clients.Config.Host, "version", clients.ServerVersion)
	}

	// The cluster write path: resolve images, compile the definition, server-side apply.
	// A refusing implementation is wired when there is no cluster, rather than a nil, so
	// the UI is complete and honest — every authoring screen says what will and will not
	// happen instead of offering a button that lies.
	applier, clusterNote := newApplier(cfg, clients, cat, inventoryLookup(defs, repoVarsReader(clients, cfg.jobsNamespace)), logger)

	// The write-only secret path and the library mirror. Both are always non-nil: a
	// refusing implementation means there is no nil check at any call site and no way
	// to accidentally skip the refusal.
	secrets, mirror := newSecretAndMirror(cfg, clients, logger)

	if cfg.demo {
		// The Secrets the seeded credentials point at. Best-effort: they already exist on
		// a second start with the same data directory, and a library with dangling
		// references is a real state the UI reports rather than a reason to refuse to boot.
		if err := demo.SeedClusterSecrets(ctx, secrets, cfg.jobsNamespace); err != nil {
			logger.Warn("demo: could not seed the Secrets behind the seeded credentials; "+
				"definitions referencing them will report a missing secret", "err", err)
		}
		// The cache claims the seeded templates name, labelled for the organisation that owns them, as
		// an operator would provision them (SEC-43). Before the re-apply below, which refuses a claim
		// that is missing or not its template's.
		if err := seedDemoCacheClaims(ctx, clients, cfg.jobsNamespace, defaultOrg.UID); err != nil {
			logger.Warn("demo: could not provision the cache claims; templates that name one will not apply",
				"err", err)
		}
		// What a sync Job would have written for the fleet repository: the fake cluster runs no pod.
		if err := demo.SeedRepoVars(ctx, clients.Typed, cfg.jobsNamespace, time.Now()); err != nil {
			logger.Warn("demo: could not seed the repository variables", "err", err)
		}
		// Demo mode observes its own fake ARC namespace, so the Runners screen has something in
		// it. Set here rather than left to the operator because the alternative is a screen that
		// is empty in the one mode where every other screen is full — which reads as a feature
		// that does nothing, not as one that was not configured.
		//
		// Overwriting whatever --arc-namespace said is deliberate: in demo mode there is no real
		// ARC and no real cluster, so pointing the watcher at an operator's namespace would watch
		// a namespace that does not exist inside the fake.
		cfg.arcNamespace = demo.ARCNamespace
		// The fake cluster is an object tracker with no controllers, so a Job never becomes a
		// pod and nothing ever terminates. This supplies the one cluster behaviour the watcher
		// needs to have something to observe — and nothing else: it is not a Job controller.
		go comps.run(ctx, "demo kubelet", logger,
			demo.NewKubelet(clients.Typed, cfg.jobsNamespace, logger).Run)

		// Re-apply every definition into the fake, every start — not only after seeding. The fake
		// apiserver lives and dies with the process while the database persists, so a restart is a
		// full cluster wipe under unchanged definitions; without this the derived-status check on
		// every definition page would say, truthfully and uselessly, that no CronJob exists. The
		// demo's claim is "manifests are compiled and applied to an in-process fake Kubernetes",
		// and this is the applying.
		if all, err := defs.List(ctx, "", model.AllOrganisations()); err == nil {
			for _, row := range all {
				// Get, not the listed row: List is shallow and Apply needs the whole spec.
				d, err := defs.Get(ctx, row.UID, model.AllOrganisations())
				if err != nil {
					continue
				}
				if _, err := applier.Apply(ctx, d); err != nil {
					logger.Warn("demo: could not apply a seeded definition to the fake cluster",
						"definition", d.Name, "err", err)
				}
			}
		}
	}

	// The archiving watcher, and the archiver it hands terminal pods to. The same components in
	// both modes, against the same interfaces — which is the point of the fake cluster: demo mode
	// exercises the real watcher rather than standing in for it.
	archiver := watch.NewArchiver(arc, logger)
	// How each runtime summarises its output per host, read from the catalog at capture time rather
	// than captured at startup: the ConfigMap is remounted on edit, and a hint frozen here would go
	// stale exactly when somebody fixed a pattern. The archiver knows nothing else about runtimes.
	archiver.Hints = func(runtime string) (model.HostResultHint, bool) {
		rt, ok := cat.Get(runtime)
		if !ok || rt.Spec.Logs.HostResults == nil {
			return model.HostResultHint{}, false
		}
		return *rt.Spec.Logs.HostResults, true
	}
	// And what its installer says it put on disk. The archive's job is "which code ran on 12 March",
	// and the declaration alone cannot answer it — a pinned collection still pulls in its own
	// requirements at whatever version they allowed.
	archiver.Packages = func(runtime string) (string, bool) {
		rt, ok := cat.Get(runtime)
		if !ok {
			return "", false
		}
		return rt.Spec.Dependencies.ResolvedPattern, rt.Spec.Dependencies.ResolvedPattern != ""
	}
	var demoLogs *demo.LogSource // nil outside demo mode
	watcher := watch.New(clients.Typed, archiver, cfg.jobsNamespace, logger)
	if cfg.arcNamespace != "" {
		// The way back to the forge, wired only where there is a namespace to observe.
		//
		// Read from configuration and never from the cluster. ARC does record the exact workflow
		// run on its EphemeralRunner, and reading it would have produced a link straight to that
		// run — but the same object carries the runner's registration credential and RBAC cannot
		// grant less than all of it, so the coarser link is the one that keeps krow's central
		// invariant intact. watch.ForgeLinks has the argument in full.
		//
		// Nil when nothing is configured, which links nowhere and is the default.
		archiver.Links = watch.ParseForgeLinks(cfg.arcRepositories)
		if cfg.demo {
			// Demo mode has no flag to read, and a Runners screen where every row says "no run
			// recorded" would demonstrate the absence rather than the feature. The repositories
			// are the fictional ones the generated history already names.
			archiver.Links = watch.ForgeLinks(demo.ForgeLinks())
		}
		if names := archiver.Links.Names(); len(names) > 0 {
			logger.Info("runner runs will link to their repository", "scaleSets", names)
		}

		// Observed rather than watched-as-ours: no krow label selector, and every pod that
		// terminates there becomes an archive row under SourceKindObserved. krow emits nothing
		// into this namespace and has no grant to — the chart's Role there is list/watch on pods
		// and get on pods/log, and nothing else.
		//
		// It is deliberately *not* added to ExtraNamespaces, which would apply krow's own label
		// selector and therefore match nothing ARC creates: the screen would be permanently empty
		// with every component reporting healthy.
		watcher.ObservedNamespaces = []string{cfg.arcNamespace}
	}
	if cfg.demo {
		// The fake apiserver answers every log request with the literal string "fake logs", which
		// would make the demo's archive correct and useless to read. This generates output shaped
		// like the runtime that would have produced it — the same principle as demo.Kubelet: fake
		// the cluster, never the product.
		demoLogs = demo.NewLogSource(clients.Typed, cfg.jobsNamespace)
		watcher.Logs = demoLogs
	}
	// The cancel path's capture hook, joined here because neither half can own the other.
	//
	// The applier is the only thing that writes to a cluster; the watcher owns the archive and the
	// log source. Cancelling needs both — capture what the run printed, then delete its Job — and
	// wiring them with a value keeps apply from importing watch, which would put the archive behind
	// the write path. The type assertion is because newApplier returns the interface: a refusing
	// applier has nothing to capture for, and gets nothing.
	if cluster, ok := applier.(*apply.Cluster); ok {
		cluster.Capture = watcher.CaptureNow
	}

	// Notifications. Targets come from the environment because a webhook URL is a credential —
	// see cmd/krow/notify.go. A misconfigured target fails startup rather than surfacing the first
	// time a job fails, which would be the worst possible moment to discover it.
	logWebhookState(cfg, logger)

	targets, err := notifyTargets(logger)
	if err != nil {
		return err
	}
	notifier := notify.New(targets)
	watcher.Report = (&notify.Dispatcher{
		Notifier: notifier,
		Policies: defs,
		Ledger:   defs,
		History:  arc,
		Logger:   logger,
	}).Report

	go comps.run(ctx, "archiving watcher", logger, watcher.Run)

	// Nothing polls a forge from here, in either direction. Ref polling went with ref resolution — a
	// definition that follows a branch fetches the branch tip on every occurrence, so the scheduled
	// tick already runs the newest commit without krow being involved — and asking what is queued
	// went with the runners: ARC answers that question now, on its own side of the cluster.

	web := &ui.Server{
		Defs: defs, Arc: arc, Logs: arc, Catalog: cat, Activity: defs,
		Applier: applier,
		Secrets: secrets,
		// The read side of the same boundary, and its first caller: the metadata-only client has
		// been wired since the cluster package was written and used by nothing. It returns
		// PartialObjectMetadata, a type with no Data field, so the library can be compared with the
		// cluster without a secret value existing in this process.
		SecretsPresent: secretInventory(cfg, clients),
		Materialiser:   mirror,
		RepoVars:       repoVarsReader(clients, cfg.jobsNamespace),
		// The overview qualifies every figure it shows with this, because they are all
		// downstream of it: a success rate is only as true as the component that recorded
		// the runs behind it.
		Watcher: recordingWatcher{w: watcher},
		// The form offers a picker over the configured target names and refuses one that does not
		// exist — at the form, rather than at the first failed run.
		Notifier: notifier,
		// Ref resolution over every forge registered on the Git screen, plus the flag-configured
		// GitHub from before that screen existed. Non-nil always, because a connection can be
		// registered at any moment and a resolver decided at startup would leave the form without a
		// button until the next restart — a repository no connection covers is refused with a
		// sentence naming the screen to fix it on.
		// Whether the variable a connection names is actually mounted. A predicate, never a reader:
		// the screen has to be able to say "that token is not there" without the value entering the
		// process's UI layer at all.
		// Scanning a host for its SSH host keys, so a known_hosts is produced rather than pasted.
		//
		// Gated on nothing new. A credential only exists where krow may write a Secret, so an install
		// that cannot register one has nothing to scan into and gets a nil scanner — which the form
		// already handles by saying to paste. That is one switch instead of two for one capability.
		//
		// Nil in demo mode on purpose, even though secret creation is forced on there. A demo scanner
		// would have to invent fingerprints, and a fabricated fingerprint shown under "check these
		// before you save" is the one kind of fake data this mode must not produce: every other
		// screen says its data is generated, and this is the screen where believing it matters.
		HostKeys: hostKeyScanner(cfg),
		// Following a run in progress. The same *Cluster that applies and launches, because it already holds
		// the client — and nil in the unavailable case, which makes the launch flow fall back to redirecting
		// to the definition instead of to a stream that could never fill.
		Live: liveLogs(applier),
		// Same rule as Live: only the real cluster can read back what it holds.
		Inspector: inspector(applier),
		Active:    activeRuns(applier),
		// The runner pods in progress, from the namespace the watcher observes. Same *Cluster as Active.
		Runners:         activeRunners(applier),
		LiveRunners:     liveRunners(applier, demoLogs),
		RunnerNamespace: cfg.arcNamespace,
		// Empty means the webhook route refuses everything. Guard enforces that, in every
		// authentication mode — including --auth off, where it passes all other routes through.
		WebhookSecret:     cfg.webhookSecret,
		MaxActiveDeadline: cfg.maxActiveDeadline,
		// The accounts a job may run under, and the one it never may whatever that list says. In demo
		// mode the seeded templates' own accounts join the list, so a seeded template can be opened and
		// saved like any other instead of being refused for an account nobody chose on this laptop.
		JobServiceAccounts:     jobServiceAccounts(cfg),
		RepoSyncServiceAccount: cfg.repoSyncServiceAccount,
		// In demo mode this is on regardless of the flag, and that is not a weakening of
		// the guarantee: the values go to an in-process fake apiserver and never leave the
		// process, so "krow forwards a secret value once, at your request" is satisfied by
		// a forward that has nowhere to go. It is what makes the credential form
		// exercisable on a laptop, which is the whole point of the mode.
		AllowSecretCreation: (cfg.allowSecretCreation || cfg.demo) && clients != nil,
		DefaultNamespace:    cfg.jobsNamespace,
		// Who owns what is created when nobody could have chosen — authentication off, where there is
		// no picker and the form posts no organisation at all. Ensured above, so the create paths do
		// not have to check it back.
		DefaultOrganisation: defaultOrg.UID,
		// Told separately from the emitter, because the UI has no emitter and the screens have to
		// be able to say whether an egress mode is enforced or merely recorded.
		JobNetworkPolicies: cfg.jobNetworkPolicies,
		ClusterNote:        clusterNote,
		CatalogDir:         cfg.catalogDir, Demo: cfg.demo, Logger: logger,
	}
	// The repository sync: the screens start it on a save and on the Sync button, the Project
	// reconciler on a CR whose revision moved. Kept as one value so both start the same Job.
	repoSync := newRepoSyncer(cfg, clients, defs, defs)
	if repoSync != nil {
		web.RepoSync = repoSync
		// A repository-sourced inventory's templates follow its file: re-applied when a sync changes it.
		reapply := follow.Inventories{Store: defs, Applier: applier, Logger: logger,
			Sync: sourceSyncer{defs: defs, sync: repoSync, logger: logger}.SyncSource}
		go comps.run(ctx, "inventory source watcher", logger, func(ctx context.Context) error {
			return watchSyncedInventories(ctx, clients.Typed, cfg.jobsNamespace, reapply, logger)
		})
	}
	// Identity. A nil store is the supported "no authentication" mode; see wireIdentity.
	identity, err := wireIdentity(ctx, cfg, defs, logger)
	if err != nil {
		return err
	}
	if identity != nil {
		throttle := auth.NewThrottle()
		trusted, err := parseTrustedProxies(cfg.trustedProxies)
		if err != nil {
			return err
		}
		web.Identity = identity
		web.Throttle = throttle
		// The unkeyed limiter. The throttle stops guessing at one account; only this bounds total
		// CPU, because an attacker chooses the throttle's keys. See internal/krow/auth/gate.go.
		web.Gate = auth.NewGate(cfg.verifyConcurrency)
		web.Auth = ui.AuthConfig{
			Secure: cfg.authSecure, SessionIdle: cfg.sessionIdle, SessionMax: cfg.sessionMax, TrustedProxies: trusted,
		}
		if len(trusted) == 0 {
			logger.Info("no trusted proxies configured, so rate limiting keys on the peer address. " +
				"Behind an Ingress every request arrives from the controller, which puts every user " +
				"in one bucket: set --trusted-proxy-cidrs (chart: auth.trustedProxyCIDRs) to the controller's network so a lockout " +
				"cannot be aimed at somebody else.")
		}
		if !cfg.authSecure {
			logger.Warn("the session cookie is not marked Secure. Over plain HTTP a session can " +
				"be read off the wire; set --auth-secure-cookie whenever krow is served over TLS.")
		}
		go sweepSessions(ctx, defs, throttle, logger)

		// Single sign-on, inside the identity block because it is meaningless without it: an SSO
		// login has to end in a session, and sessions only exist when accounts do.
		if cfg.oidcIssuer != "" {
			provider, mapping, err := wireSSO(ctx, cfg, logger)
			if err != nil {
				// Startup fails. An instance that came up with SSO configured and a provider it could
				// not reach would show a button that leads nowhere, and the operator would find out
				// from a user rather than from a log line.
				return err
			}
			web.SSO = provider
			web.SSOMapping = mapping
			web.SSOLabel = cfg.oidcLabel
			logger.Info("single sign-on is enabled",
				"issuer", provider.Issuer(), "default-role", mapping.DefaultRole,
				"local-passwords", !mapping.Only)
		} else if cfg.oidcOnly {
			return fmt.Errorf("--oidc-only was given without --oidc-issuer, which would leave no way " +
				"to sign in at all")
		}
	} else if cfg.oidcIssuer != "" {
		// SSO with no accounts is a contradiction rather than a partial configuration: there would be
		// nowhere to put the identity the provider asserted, and nothing to attach a role to.
		return fmt.Errorf("--oidc-issuer needs --auth: single sign-on ends in a krow session, and " +
			"sessions exist only when accounts do")
	}
	// The GitOps door for the library: Project and Inventory custom resources, stored by the same
	// rules the screen uses.
	//
	// Off by default and switched on with --crd, because it is the one component that needs CRDs
	// installed and RBAC on a group nothing else touches. It runs beside the server rather than
	// instead of it: an instance with both takes repositories and inventories from git *and* from the
	// form, and the screen renders a CR-declared one read-only.
	//
	// Job templates are not read from the cluster. They were, through a Definition CRD and its
	// reconciler, until 2026-11-17: they are authored on the screen only since, and migration
	// schema/krow/0033_adopt_definitions.sql handed every row the reconciler had created to the
	// screen. The Runtime CRD went at the same time; the catalogue is the files in --catalog-dir.
	// The templates that follow a repository (package follow), moved by a repository saved on the
	// screen, by a Project CR, and once here at startup.
	follower := follow.Follower{Store: defs, Applier: applier, Activity: defs, Logger: logger}

	if cfg.crd && clients != nil && clients.Dynamic != nil {
		crdNamespace := crdWatchNamespace(cfg, logger)

		// Who owns a repository or an inventory that arrived from git. Resolved here rather than in a
		// reconciler, because a name that does not exist is a configuration mistake and startup is the
		// only moment an operator is looking.
		crdOrg, err := crdOwner(ctx, cfg, defs, defaultOrg)
		if err != nil {
			return err
		}

		// Primed with one LIST before the screens serve, so the first page after a restart lists
		// what git declares rather than an empty library that fills ten minutes later.
		inventories := crd.NewInventory(clients.Dynamic, defs, cfg.jobsNamespace, crdNamespace, crdOrg, logger)
		// The screens read this reconciler's refusals, so an Inventory CR that was applied and
		// refused is visible in the product rather than only in a log line and in `kubectl get`.
		// Set before Run: the first pass happens immediately.
		web.InventoryRefusals = inventories
		if repoSync != nil {
			inventories.Sources = sourceSyncer{defs: defs, sync: repoSync, logger: logger}
		}
		if err := inventories.Prime(ctx); err != nil {
			// Not fatal: `crds/` is installed on first install and never upgraded by helm, so a
			// cluster without this CRD is an ordinary half-upgraded state, and inventories registered
			// on the screen are untouched.
			logPrimeFailure(logger, "Inventory", "krow.dev_inventories.yaml",
				"inventories declared in git may be missing until the next resync", err)
		}
		go comps.run(ctx, "inventory reconciler", logger, inventories.Run)

		// The mirror is passed in so a CR-declared repository gets the same ConfigMap a
		// screen-declared one gets. Best effort in both places: the row is the source of truth.
		projects := crd.NewProject(clients.Dynamic, defs, mirror,
			cfg.jobsNamespace, crdNamespace, crdOrg, logger)
		web.ProjectRefusals = projects
		projects.Followers = follow.ForReconciler{Follower: follower}
		if repoSync != nil && cfg.repoSyncImage != "" {
			projects.Syncer = repoSync
		}
		if err := projects.Prime(ctx); err != nil {
			// Not fatal, for the reason the inventory prime is not; repositories registered on the
			// screen are untouched.
			logPrimeFailure(logger, "Project", "krow.dev_projects.yaml",
				"repositories declared in git may be missing until the next resync", err)
		}
		go comps.run(ctx, "project reconciler", logger, projects.Run)
	} else if cfg.crd {
		// Asked for and impossible. Said once, loudly, rather than left as a reconciler that watches
		// nothing: --crd with no cluster is a flag that silently did nothing.
		logger.Error("--crd was given but there is no cluster to watch Project and Inventory " +
			"resources in; the reconcilers are not running")
	}

	// Once at startup, after the Project CRs are stored: every template follows its repository as it
	// stands now. This is what moves the templates migration 0035 switched to following (SQL cannot
	// recompute their spec hash), and whatever changed in a repository while krow was down. Not
	// fatal: a template that cannot follow is named in the log and keeps the revision it had.
	// Bounded: it runs before the listener opens, and an apiserver slow to answer each apply must
	// not hold startup past the probe. Whatever is left moves at the next repository save or start.
	followCtx, cancelFollow := context.WithTimeout(ctx, 45*time.Second)
	res, err := follower.All(followCtx, cfg.jobsNamespace)
	cancelFollow()
	if err != nil {
		logger.Error("templates following their repository at startup", "moved", res.Updated, "err", err)
	} else if len(res.Updated) > 0 {
		logger.Info("templates moved to their repository's revision at startup", "templates", res.Updated)
	}

	// /debug/info is served through the guard so it can require admin (audit SEC-5), which means
	// the composition root supplies the body and the ui package owns the route.
	web.Diagnostics = diagnostics(cfg, db, cat, clients, watcher, logger)

	// Two muxes, and the split is a security decision rather than tidiness.
	//
	// The product's routes go behind Guard, which fails closed: a route with no policy is
	// refused. That is exactly the behaviour wanted for a forgotten handler and exactly the
	// wrong behaviour for a liveness probe — a probe that has to authenticate reports the pod
	// unhealthy the moment identity breaks, turning an authentication bug into an outage and
	// burying the cause behind a crash loop. So /healthz and /readyz are registered out here,
	// where the guard never sees them.
	product := web.Routes()
	root := http.NewServeMux()
	registerOps(root, cfg, db, cat, clients, watcher, comps)
	root.Handle("/", web.Guard(product))

	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           root,
		ReadHeaderTimeout: 10 * time.Second,
		// A slow-body request holds a connection for at most this long. Distinct from the header
		// timeout: MaxBytesReader bounds the *size* of a write, this bounds its *time*.
		ReadTimeout: 2 * time.Minute,
		// Idle keep-alive connections are shed; without this each one is a file descriptor held
		// for as long as a client feels like (audit BUG-1).
		IdleTimeout: 2 * time.Minute,
		// WriteTimeout stays zero, and that is a decision rather than an omission: it is measured
		// from the start of the request, and the live view is a Server-Sent-Events stream that
		// legitimately writes for as long as a job runs. A cap here would cut every live stream
		// at the same age regardless of activity; the stream's own heartbeat and the client's
		// reconnect handle a genuinely dead peer.
		WriteTimeout: 0,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.addr, "demo", cfg.demo, "jobsNamespace", cfg.jobsNamespace)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("serve on %s: %w", cfg.addr, err)
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown http server: %w", err)
		}
		return <-errCh
	}
}
