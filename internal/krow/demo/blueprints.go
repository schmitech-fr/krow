package demo

import (
	"fmt"
	"slices"
	"strings"

	"krow/internal/krow/model"
)

// The fake catalogue.
//
// Ten definitions, chosen so that every shape the model can express appears at
// least once. The point is not volume — it is that exercising the UI exercises each
// branch, and that a screen which cannot render some combination fails here rather
// than the first time someone authors one.
//
// All six code x runtime combinations, which is the coverage that matters most
// because the two axes are orthogonal and nothing else forces them to be tried
// together:
//
//	                 catalog              custom-image
//	snippet          nightly-report       docs-site
//	git              etl-customers        warehouse-vacuum
//	in-image         log-rotate           image-scan
//
// And across the ten: every package manager (pip, npm, go, none), every parameter
// type (string, int, bool, choice), every egress mode, every concurrency policy,
// both secret targets, a suspended definition, one that has never run, and one with
// no schedule at all.
const jobsNamespace = "krow-jobs"

// Images. Digests are the real ones the catalog points at, so what the archive
// records matches what the runtimes page shows — a demo where those disagree
// teaches people to distrust the digest column.
const (
	pythonImage  = "docker.io/library/python"
	pythonDigest = "sha256:57cd7c3a7a273101a6485ba99423ee568157882804b1124b4dd04266317710de"

	nodeImage  = "docker.io/library/node"
	nodeDigest = "sha256:6c74791e557ce11fc957704f6d4fe134a7bc8d6f5ca4403205b2966bd488f6b3"

	bashImage  = "docker.io/library/bash"
	bashDigest = "sha256:3bee76a96d86d5d2d5efc7c1c570e5a7c95db22348a26944e0e546fa174e3324"

	goImage  = "docker.io/library/golang"
	goDigest = "sha256:1ecb7edf62a0408027bd5729dfd6b1b8766e578e8df93995b225dfd0944eb651"

	ansibleImage  = "docker.io/alpine/ansible"
	ansibleDigest = "sha256:525f84561e3bfbe87c455ee4f43067229b9b77324e46305380226b43a79bb852"
)

func blueprints() []blueprint {
	return []blueprint{
		nightlyReport(),
		etlCustomers(),
		adhocBackfill(),
		imageScan(),
		flakySync(),
		docsSite(),
		warehouseVacuum(),
		logRotate(),
		frontendBuild(),
		quarterlyClose(),
		configureFleet(),
	}
}

func baseResources() model.ResourceRequirements {
	return model.ResourceRequirements{
		CPURequest: "250m", CPULimit: "2",
		MemoryRequest: "256Mi", MemoryLimit: "1Gi",
	}
}

// --- 1. snippet + catalog -------------------------------------------------
// Scheduled, non-UTC time zone, both secret targets, pip dependencies.

func nightlyReport() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "nightly-report", Namespace: jobsNamespace, Tags: []string{"finance", "nightly"}},
		Spec: model.DefinitionSpec{
			DisplayName: "Nightly revenue report",
			Description: "Aggregates yesterday's orders and posts the report to the internal API.",
			Code: model.CodeSource{
				Kind: model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{
					Filename: "main.py",
					Content: `import os
import sys

report_date = os.environ["KROW_PARAM_REPORT_DATE"]
dry_run = os.environ["KROW_PARAM_DRY_RUN"] == "true"

import requests

print(f"building report for {report_date} (dry_run={dry_run})", flush=True)
if dry_run:
    sys.exit(0)

token = open("/krow/secrets/reports-api-token").read().strip()
resp = requests.post(
    "https://reports.internal.example/v1/nightly",
    json={"date": report_date},
    headers={"authorization": f"Bearer {token}"},
    timeout=30,
)
resp.raise_for_status()
print(f"submitted: {resp.status_code}", flush=True)
`,
				},
			},
			Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
			Parameters: []model.ParameterSpec{
				{Name: "report_date", Type: model.ParameterTypeString, Required: true,
					Description: "Date to report on, or 'yesterday'."},
				{Name: "dry_run", Type: model.ParameterTypeBool, Default: "false",
					Description: "Build the report but do not submit it."},
			},
			Env: []model.EnvVar{{Name: "REPORT_TZ", Value: "Europe/Paris"}},
			SecretRefs: []model.SecretRef{
				{Name: "db-password", CredentialRef: "reporting-db", SecretName: model.CredentialSecretName("reporting-db"), Key: "password",
					Target: model.SecretTargetEnv, EnvName: "REPORTS_DB_PASSWORD"},
				{Name: "api-token", CredentialRef: "reports-api", SecretName: model.CredentialSecretName("reports-api"), Key: "token",
					Target: model.SecretTargetFile, MountPath: "/krow/secrets/reports-api-token"},
			},
			Dependencies: model.DependencySpec{
				Manager:      model.DependencyManagerPip,
				Requirements: []string{"requests==2.32.3", "python-dateutil==2.9.0.post0"},
			},
			Schedule: &model.ScheduleSpec{
				Cron: "17 2 * * *", TimeZone: "Europe/Paris",
				ConcurrencyPolicy:       model.ForbidConcurrent,
				StartingDeadlineSeconds: new(int64(300)),
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(0)),
				ActiveDeadlineSeconds:   new(int64(1800)),
				TTLSecondsAfterFinished: new(int32(86400)),
			},
			Resources:          baseResources(),
			ServiceAccountName: "krow-job-nightly-report",
			// Declares packages, so it carries the mode made for installs: DNS plus 443 and no more.
			Network: model.NetworkPolicySpec{EgressMode: model.EgressHTTPS},
		},
	}
	return blueprint{
		definition: d, everyHours: 24, failureRate: 0.08,
		image: pythonImage, digest: pythonDigest,
		logLines: func(seq int, failed bool) []string {
			lines := []string{
				"building report for yesterday (dry_run=False)",
				fmt.Sprintf("scanned %d orders across %d regions", 12000+seq*137, 4),
				fmt.Sprintf("gross revenue: %d.%02d EUR", 480000+seq*911, seq%100),
			}
			if failed {
				return append(lines,
					"Traceback (most recent call last):",
					`  File "/krow/code/main.py", line 21, in <module>`,
					"    resp.raise_for_status()",
					"requests.exceptions.HTTPError: 502 Server Error: Bad Gateway for url: https://reports.internal.example/v1/nightly")
			}
			return append(lines, "submitted: 201")
		},
	}
}

// --- 2. git + catalog -----------------------------------------------------
// Pinned revision, git credentials by reference, dependency cache, retries.

func etlCustomers() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "etl-customers", Namespace: jobsNamespace, Tags: []string{"data", "nightly"}},
		Spec: model.DefinitionSpec{
			DisplayName: "Customer ETL",
			Description: "Pulls the customer delta from the warehouse and reloads the search index.",
			Code: model.CodeSource{
				Kind: model.CodeSourceGit,
				Git: &model.GitSource{
					// Authored from the seeded "data-pipelines" repository, with the
					// credential that repository points at. ProjectRef and CredentialRef are
					// provenance; URL and CredentialsSecret are what the emitter uses.
					ProjectRef:        "data-pipelines",
					URL:               "https://github.com/example/data-pipelines.git",
					Revision:          "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13",
					Path:              "etl/customers",
					Entrypoint:        "run.py",
					CredentialRef:     "git-data-pipelines",
					CredentialsSecret: model.CredentialSecretName("git-data-pipelines"),
					Depth:             1,
				},
			},
			Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
			Parameters: []model.ParameterSpec{
				{Name: "batch_size", Type: model.ParameterTypeInt, Default: "5000"},
				{Name: "mode", Type: model.ParameterTypeChoice, Default: "delta",
					Options: []string{"delta", "full"}},
			},
			SecretRefs: []model.SecretRef{
				{Name: "warehouse", CredentialRef: "warehouse-dsn", SecretName: model.CredentialSecretName("warehouse-dsn"), Key: "dsn",
					Target: model.SecretTargetEnv, EnvName: "WAREHOUSE_DSN"},
			},
			Dependencies: model.DependencySpec{
				Manager:      model.DependencyManagerPip,
				Requirements: []string{"psycopg[binary]==3.2.3", "pyarrow==18.1.0"},
				CacheClaim:   "krow-pip-cache",
			},
			Schedule: &model.ScheduleSpec{
				Cron: "*/30 * * * *", TimeZone: "UTC",
				ConcurrencyPolicy: model.ForbidConcurrent,
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(2)),
				ActiveDeadlineSeconds:   new(int64(900)),
				TTLSecondsAfterFinished: new(int32(43200)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "500m", CPULimit: "2", MemoryRequest: "512Mi", MemoryLimit: "2Gi",
			},
			ServiceAccountName: "krow-job-etl-customers",
			Network:            model.NetworkPolicySpec{EgressMode: model.EgressHTTPS},
		},
	}
	return blueprint{
		definition: d, everyHours: 1, failureRate: 0.05,
		image: pythonImage, digest: pythonDigest,
		logLines: func(seq int, failed bool) []string {
			// GitHub's ::group:: markers, which the pipeline view folds: a script marks its own
			// sections, and the run page shows each one collapsed under its title.
			rows := 400 + seq*7%3000
			lines := []string{
				"::group::Extract",
				"cloned data-pipelines at 9f1c0a7 (depth 1)",
				fmt.Sprintf("delta window: %d rows", rows),
				"::endgroup::",
				"::group::Transform",
				fmt.Sprintf("normalised %d addresses, %d duplicates dropped", rows-seq%40, seq%40),
				"::endgroup::",
				"::group::Load",
				"writing to search index...",
			}
			if failed {
				return append(lines, "psycopg.OperationalError: connection timed out", "::endgroup::")
			}
			return append(lines, "index reload complete", "::endgroup::")
		},
	}
}

// --- 3. snippet + catalog, no schedule ------------------------------------
// The on-demand regime: nothing is installed in the cluster until someone runs it.

func adhocBackfill() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "adhoc-backfill", Namespace: jobsNamespace},
		Spec: model.DefinitionSpec{
			DisplayName: "Ad-hoc backfill",
			Description: "Run by hand when a day needs reprocessing. No schedule on purpose.",
			Code: model.CodeSource{
				Kind: model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{
					Filename: "backfill.py",
					Content: `import os
day = os.environ["KROW_PARAM_DAY"]
print(f"reprocessing {day}", flush=True)
`,
				},
			},
			Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
			Parameters: []model.ParameterSpec{
				{Name: "day", Type: model.ParameterTypeString, Required: true,
					Description: "UTC day to reprocess (YYYY-MM-DD)."},
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(0)),
				TTLSecondsAfterFinished: new(int32(3600)),
			},
			Resources:          baseResources(),
			ServiceAccountName: "krow-job-adhoc-backfill",
			Network:            model.NetworkPolicySpec{EgressMode: model.EgressDNSOnly},
		},
	}
	return blueprint{
		definition: d, everyHours: 72, failureRate: 0.15,
		image: pythonImage, digest: pythonDigest,
		logLines: func(seq int, failed bool) []string {
			if failed {
				return []string{"reprocessing 2026-07-01", "KeyError: 'orders'"}
			}
			return []string{"reprocessing 2026-07-01", fmt.Sprintf("rewrote %d partitions", 3+seq%5), "done"}
		},
	}
}

// --- 4. in-image + custom-image -------------------------------------------
// No code is mounted at all, so the command is mandatory. Args too.

func imageScan() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "image-scan", Namespace: jobsNamespace},
		Spec: model.DefinitionSpec{
			DisplayName: "Registry image scan",
			Description: "Runs a scanner already baked into an operator-supplied image.",
			Code:        model.CodeSource{Kind: model.CodeSourceInImage},
			Runtime: model.RuntimeSelector{
				Kind:  model.RuntimeCustomImage,
				Image: "registry.internal.example/security/scanner@sha256:1c9a5f0d2e7b48a3c6d1f905b7e2a48d0c3f6b91e5d7a204c8f1b3e6d9a0c2f4",
			},
			// in-image has no code file to point at, so the command is mandatory. The
			// UI enforces that on the form rather than at save time.
			Command: []string{"/usr/bin/scanner"},
			Args:    []string{"--registry", "registry.internal.example", "--severity", "HIGH,CRITICAL"},
			Schedule: &model.ScheduleSpec{
				Cron: "0 4 * * 1", TimeZone: "UTC", ConcurrencyPolicy: model.ForbidConcurrent,
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(1)),
				ActiveDeadlineSeconds:   new(int64(3600)),
				TTLSecondsAfterFinished: new(int32(86400)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "1", CPULimit: "4", MemoryRequest: "1Gi", MemoryLimit: "4Gi",
			},
			ServiceAccountName: "krow-job-image-scan",
			Network:            model.NetworkPolicySpec{EgressMode: model.EgressDNSOnly},
		},
	}
	return blueprint{
		definition: d, everyHours: 168, failureRate: 0.10,
		image:  "registry.internal.example/security/scanner",
		digest: "sha256:1c9a5f0d2e7b48a3c6d1f905b7e2a48d0c3f6b91e5d7a204c8f1b3e6d9a0c2f4",
		logLines: func(seq int, failed bool) []string {
			lines := []string{
				"scanning registry.internal.example",
				fmt.Sprintf("%d images, %d layers", 140+seq, 2100+seq*11),
			}
			if failed {
				return append(lines, fmt.Sprintf("FAIL: %d HIGH, %d CRITICAL findings", 7+seq%4, 1+seq%2))
			}
			return append(lines, "no HIGH or CRITICAL findings")
		},
	}
}

// --- 5. the red rows ------------------------------------------------------
// Fails often, retries three times, ReplaceConcurrent.

func flakySync() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "flaky-sync", Namespace: jobsNamespace},
		Spec: model.DefinitionSpec{
			DisplayName: "Partner sync (flaky)",
			Description: "Talks to a third party that is often down. Here to give the UI red rows.",
			Code: model.CodeSource{
				Kind: model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{
					Filename: "sync.py",
					Content: `import requests
requests.get("https://partner.example/api/sync", timeout=10).raise_for_status()
print("synced", flush=True)
`,
				},
			},
			Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
			Dependencies: model.DependencySpec{
				Manager:      model.DependencyManagerPip,
				Requirements: []string{"requests==2.32.3"},
			},
			Schedule: &model.ScheduleSpec{
				Cron: "*/15 * * * *", TimeZone: "UTC", ConcurrencyPolicy: model.ReplaceConcurrent,
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(3)),
				ActiveDeadlineSeconds:   new(int64(300)),
				TTLSecondsAfterFinished: new(int32(7200)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "100m", CPULimit: "500m", MemoryRequest: "128Mi", MemoryLimit: "256Mi",
			},
			// dns-only *with* a declared package, deliberately kept: the emitter opens 443 for the
			// install on its own, so this job is the proof that declaring a dependency is enough —
			// no network field to remember, no badge to explain.
			ServiceAccountName: "krow-job-flaky-sync",
			Network:            model.NetworkPolicySpec{EgressMode: model.EgressDNSOnly},
		},
	}
	return blueprint{
		definition: d, everyHours: 2, failureRate: 0.42,
		image: pythonImage, digest: pythonDigest,
		logLines: func(seq int, failed bool) []string {
			if failed {
				return []string{
					"connecting to partner.example",
					"requests.exceptions.ConnectTimeout: HTTPSConnectionPool(host='partner.example', port=443): Read timed out.",
				}
			}
			return []string{"connecting to partner.example", fmt.Sprintf("synced %d records", 40+seq%90), "synced"}
		},
	}
}

// --- 6. snippet + custom-image --------------------------------------------
// A pasted script on an image the catalog knows nothing about. Because the runtime
// is not a catalog entry it declares no package manager, so this definition cannot
// have dependencies — the one coupling between the two otherwise orthogonal axes.
// Also the only allow-all egress in the set.

func docsSite() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "docs-site", Namespace: jobsNamespace},
		Spec: model.DefinitionSpec{
			DisplayName: "Docs site publish",
			Description: "Renders the handbook with a toolchain image the platform team maintains, and pushes it to the CDN.",
			Code: model.CodeSource{
				Kind: model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{
					Filename: "publish.sh",
					Content: `#!/usr/bin/env bash
# Everything this needs is already in the image, which is why there is no
# dependency list: a custom image declares no package manager.
mkdocs build --strict --site-dir /tmp/site
aws s3 sync /tmp/site "s3://${KROW_PARAM_BUCKET}" --delete
echo "published to ${KROW_PARAM_BUCKET}"
`,
				},
			},
			Runtime: model.RuntimeSelector{
				Kind:  model.RuntimeCustomImage,
				Image: "registry.internal.example/platform/docs-toolchain@sha256:4e8b1a06c3d75f92b0e4a7c8d1f36a92c5b7e08d4f13a6c9e2b5d80f7a4c1e63",
			},
			Parameters: []model.ParameterSpec{
				{Name: "bucket", Type: model.ParameterTypeChoice, Default: "docs-staging",
					Options:     []string{"docs-staging", "docs-production"},
					Description: "Which bucket to publish to."},
			},
			SecretRefs: []model.SecretRef{
				{Name: "cdn", CredentialRef: "cdn-credentials", SecretName: model.CredentialSecretName("cdn-credentials"), Key: "aws-secret-access-key",
					Target: model.SecretTargetEnv, EnvName: "AWS_SECRET_ACCESS_KEY"},
			},
			Schedule: &model.ScheduleSpec{
				Cron: "0 7 * * 1-5", TimeZone: "Europe/Paris",
				ConcurrencyPolicy: model.ForbidConcurrent,
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(1)),
				ActiveDeadlineSeconds:   new(int64(1200)),
				TTLSecondsAfterFinished: new(int32(21600)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "500m", CPULimit: "2", MemoryRequest: "512Mi", MemoryLimit: "1Gi",
			},
			ServiceAccountName: "krow-job-docs-site",
			// The only allow-all in the set: pushing to a CDN needs egress that
			// NetworkPolicy cannot express as a hostname, and the form makes you pick
			// this deliberately rather than arriving at it by accident.
			Network: model.NetworkPolicySpec{EgressMode: model.EgressAllow},
		},
	}
	return blueprint{
		definition: d, everyHours: 24, failureRate: 0.06,
		image:  "registry.internal.example/platform/docs-toolchain",
		digest: "sha256:4e8b1a06c3d75f92b0e4a7c8d1f36a92c5b7e08d4f13a6c9e2b5d80f7a4c1e63",
		logLines: func(seq int, failed bool) []string {
			lines := []string{
				"INFO    -  Building documentation to directory: /tmp/site",
				fmt.Sprintf("INFO    -  Documentation built in %d.%02d seconds", 7+seq%5, seq%100),
			}
			if failed {
				return append(lines,
					"WARNING -  Doc file 'runbooks/index.md' contains a link 'oncall.md', but the target is not found",
					"Aborted with 1 warnings in strict mode!")
			}
			return append(lines,
				fmt.Sprintf("upload: 214 files, %d KiB", 3800+seq*13),
				"published to docs-staging")
		},
	}
}

// --- 7. git + custom-image ------------------------------------------------
// The last combination. No parameters, no secrets, no dependencies: the minimal
// shape, which the detail page has to render without leaving empty panels.
// Carries the only explicit egress CIDR list.

func warehouseVacuum() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "warehouse-vacuum", Namespace: jobsNamespace, Tags: []string{"data"}},
		Spec: model.DefinitionSpec{
			DisplayName: "Warehouse vacuum",
			Description: "Weekly maintenance from the platform repo, on the DBA team's own image.",
			Code: model.CodeSource{
				Kind: model.CodeSourceGit,
				Git: &model.GitSource{
					URL:        "https://github.com/example/platform-ops.git",
					Revision:   "c4b8e2f70d19a53c6e8b1f04a7d2c95e83b6f10a",
					Path:       "warehouse",
					Entrypoint: "vacuum.sql",
					Depth:      1,
				},
			},
			Runtime: model.RuntimeSelector{
				Kind:  model.RuntimeCustomImage,
				Image: "registry.internal.example/dba/psql-runner@sha256:9d2f18b47e0a6c35f81b2d09e47a6c13f80b5d2e97a4c610f3b8d5027e1a94c6",
			},
			Command: []string{"/usr/local/bin/run-sql"},
			Schedule: &model.ScheduleSpec{
				Cron: "0 3 * * 0", TimeZone: "UTC",
				ConcurrencyPolicy: model.ForbidConcurrent,
				// A weekly job that misses its slot should not fire six days later.
				StartingDeadlineSeconds: new(int64(3600)),
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(0)),
				ActiveDeadlineSeconds:   new(int64(7200)),
				TTLSecondsAfterFinished: new(int32(172800)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "200m", CPULimit: "1", MemoryRequest: "256Mi", MemoryLimit: "512Mi",
			},
			ServiceAccountName: "krow-job-warehouse-vacuum",
			Network: model.NetworkPolicySpec{
				EgressMode: model.EgressDNSOnly,
				// NetworkPolicy cannot express a hostname, so reaching the warehouse
				// means naming its range. This is the honest form of "allow the
				// database" — and the reason the form says so next to the field.
				AllowCIDRs: []string{"10.42.7.0/24"},
				AllowPorts: []model.PortRange{{Protocol: "TCP", Port: 5432}},
			},
		},
	}
	return blueprint{
		definition: d, everyHours: 168, failureRate: 0.12,
		image:  "registry.internal.example/dba/psql-runner",
		digest: "sha256:9d2f18b47e0a6c35f81b2d09e47a6c13f80b5d2e97a4c610f3b8d5027e1a94c6",
		logLines: func(seq int, failed bool) []string {
			lines := []string{
				"cloned platform-ops at c4b8e2f (depth 1)",
				"VACUUM (ANALYZE, VERBOSE) public.orders",
				fmt.Sprintf(`INFO:  "orders": removed %d row versions in %d pages`, 91000+seq*311, 3100+seq*7),
			}
			if failed {
				return append(lines,
					"ERROR:  canceling statement due to lock timeout",
					"CONTEXT:  while vacuuming relation \"public.order_items\"")
			}
			return append(lines, "VACUUM", fmt.Sprintf("reclaimed %d MB", 740+seq*29))
		},
	}
}

// --- 8. in-image + catalog ------------------------------------------------
// The sixth combination, and the smallest definition in the set: no parameters, no
// env, no secrets, no dependencies. A catalog runtime that declares no package
// manager at all (bash), which is the case DependencySupport exists to represent.

func logRotate() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "log-rotate", Namespace: jobsNamespace, Tags: []string{"fleet", "housekeeping"}},
		Spec: model.DefinitionSpec{
			DisplayName: "Log rotation",
			Description: "Trims the shared audit volume. Nothing to configure, on purpose.",
			Code:        model.CodeSource{Kind: model.CodeSourceInImage},
			Runtime:     model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "bash-5.2"},
			Command:     []string{"bash", "-c"},
			// A single argv element, not a string krow assembled: whatever ends up in
			// argv[2] is passed to execve as one argument and never re-parsed.
			Args: []string{`find /audit -name '*.log' -mtime +30 -print -delete | wc -l`},
			Schedule: &model.ScheduleSpec{
				Cron: "30 1 * * *", TimeZone: "UTC", ConcurrencyPolicy: model.ForbidConcurrent,
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(0)),
				TTLSecondsAfterFinished: new(int32(600)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "50m", CPULimit: "200m", MemoryRequest: "64Mi", MemoryLimit: "128Mi",
			},
			ServiceAccountName: "krow-job-log-rotate",
			Network:            model.NetworkPolicySpec{EgressMode: model.EgressDNSOnly},
		},
	}
	return blueprint{
		definition: d, everyHours: 24, failureRate: 0.02,
		image: bashImage, digest: bashDigest,
		logLines: func(seq int, failed bool) []string {
			if failed {
				return []string{"find: '/audit': Permission denied"}
			}
			return []string{fmt.Sprintf("%d", 40+seq%25)}
		},
	}
}

// --- 9. npm dependencies + the cache/concurrency hazard -------------------
// Deliberately misconfigured: a shared dependency cache with concurrencyPolicy
// Allow. pip and npm caches are not safe for concurrent writers, so this is a
// corruption path — and the definitions list has to show the warning badge for it.

func frontendBuild() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "frontend-build", Namespace: jobsNamespace},
		Spec: model.DefinitionSpec{
			DisplayName: "Frontend bundle check",
			Description: "Builds the marketing bundle and reports its size. Left with a shared cache AND concurrent runs, so the warning badge has something to warn about.",
			Code: model.CodeSource{
				Kind: model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{
					Filename: "check.js",
					Content: `import { build } from "esbuild";

const budgetKb = Number(process.env.KROW_PARAM_BUDGET_KB);

const result = await build({
  entryPoints: ["/krow/code/check.js"],
  bundle: true,
  minify: true,
  write: false,
  logLevel: "info",
});

const bytes = result.outputFiles[0].contents.byteLength;
console.log(` + "`bundle: ${(bytes / 1024).toFixed(1)} KiB (budget ${budgetKb} KiB)`" + `);
if (bytes / 1024 > budgetKb) {
  console.error("over budget");
  process.exit(1);
}
`,
				},
			},
			Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "node-22"},
			Parameters: []model.ParameterSpec{
				{Name: "budget_kb", Type: model.ParameterTypeInt, Default: "250",
					Description: "Fail if the bundle exceeds this many KiB."},
			},
			Env: []model.EnvVar{{Name: "CI", Value: "true"}},
			Dependencies: model.DependencySpec{
				Manager:      model.DependencyManagerNpm,
				Requirements: []string{"esbuild@0.24.2"},
				CacheClaim:   "krow-npm-cache",
			},
			Schedule: &model.ScheduleSpec{
				Cron: "*/20 * * * *", TimeZone: "UTC",
				// Allow + a shared cache is the hazard. Kept as-is so the UI has a real
				// misconfiguration to flag rather than a synthetic one.
				ConcurrencyPolicy: model.AllowConcurrent,
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(1)),
				ActiveDeadlineSeconds:   new(int64(600)),
				TTLSecondsAfterFinished: new(int32(10800)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "500m", CPULimit: "2", MemoryRequest: "512Mi", MemoryLimit: "1Gi",
			},
			ServiceAccountName: "krow-job-frontend-build",
			Network:            model.NetworkPolicySpec{EgressMode: model.EgressHTTPS},
		},
	}
	return blueprint{
		definition: d, everyHours: 3, failureRate: 0.18,
		image: nodeImage, digest: nodeDigest,
		logLines: func(seq int, failed bool) []string {
			size := 210 + seq*3%90
			if failed {
				size = 260 + seq%40
			}
			lines := []string{
				fmt.Sprintf("  dist/bundle.js  %d.%dkb", size, seq%10),
				fmt.Sprintf("⚡ Done in %dms", 300+seq*17%900),
				fmt.Sprintf("bundle: %d.0 KiB (budget 250 KiB)", size),
			}
			if failed {
				return append(lines, "over budget")
			}
			return lines
		},
	}
}

// --- 10. suspended, never run ---------------------------------------------
// Two states nothing else in the set covers: suspend, and a definition with no
// history at all. Also the only one with all four parameter types, and the only go
// runtime.

func quarterlyClose() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "quarterly-close", Namespace: jobsNamespace, Tags: []string{"finance"}},
		Spec: model.DefinitionSpec{
			DisplayName: "Quarterly close",
			Description: "Suspended until finance signs off on the new ledger mapping. Never run yet.",
			// Suspend is a Kubernetes field, so this stays suspended even if krow is
			// down — which is the whole reason it is the only stop button.
			Suspend: true,
			Code: model.CodeSource{
				Kind: model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{
					Filename: "close.go",
					Content: `package main

import (
	"fmt"
	"os"
	"strconv"
)

func main() {
	quarter := os.Getenv("KROW_PARAM_QUARTER")
	year, err := strconv.Atoi(os.Getenv("KROW_PARAM_YEAR"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "bad year:", err)
		os.Exit(2)
	}
	dryRun := os.Getenv("KROW_PARAM_DRY_RUN") == "true"

	fmt.Printf("closing %s %d (dry_run=%v)\n", quarter, year, dryRun)
}
`,
				},
			},
			Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "go-1.26"},
			// All four parameter types on one definition, so the launch prompt renders
			// each widget: text, number, boolean select, choice select.
			Parameters: []model.ParameterSpec{
				{Name: "quarter", Type: model.ParameterTypeChoice, Default: "Q1",
					Options: []string{"Q1", "Q2", "Q3", "Q4"}, Description: "Which quarter to close."},
				{Name: "year", Type: model.ParameterTypeInt, Default: "2026"},
				{Name: "ledger", Type: model.ParameterTypeString, Required: true,
					Description: "Ledger code, e.g. FR-01. No default: this must be stated every run."},
				{Name: "dry_run", Type: model.ParameterTypeBool, Default: "true",
					Description: "Kept true until finance signs off."},
			},
			SecretRefs: []model.SecretRef{
				{Name: "ledger-db", CredentialRef: "finance-ledger", SecretName: model.CredentialSecretName("finance-ledger"), Key: "dsn",
					Target: model.SecretTargetEnv, EnvName: "LEDGER_DSN"},
				{Name: "signing-key", CredentialRef: "finance-signing", SecretName: model.CredentialSecretName("finance-signing"), Key: "ed25519.key",
					Target: model.SecretTargetFile, MountPath: "/krow/secrets/ledger-signing.key"},
			},
			Dependencies: model.DependencySpec{
				Manager:      model.DependencyManagerGo,
				Requirements: []string{"github.com/shopspring/decimal@v1.4.0"},
			},
			Schedule: &model.ScheduleSpec{
				Cron: "0 6 1 1,4,7,10 *", TimeZone: "Europe/Paris",
				ConcurrencyPolicy:       model.ForbidConcurrent,
				StartingDeadlineSeconds: new(int64(7200)),
			},
			Execution: model.ExecutionPolicy{
				BackoffLimit:            new(int32(0)),
				ActiveDeadlineSeconds:   new(int64(10800)),
				TTLSecondsAfterFinished: new(int32(604800)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "1", CPULimit: "2", MemoryRequest: "1Gi", MemoryLimit: "2Gi",
			},
			ServiceAccountName: "krow-job-quarterly-close",
			Network:            model.NetworkPolicySpec{EgressMode: model.EgressHTTPS},
		},
	}
	// everyHours 0 means no history: the "never run" row, which the definitions list
	// has to render without dividing by zero on the success rate.
	return blueprint{
		definition: d, everyHours: 0,
		image: goImage, digest: goDigest,
	}
}

// --- 11. git + catalog(ansible) -------------------------------------------
// The runtime krow borrows its vocabulary from, and the only one whose parameters reach the
// process as argv rather than as environment variables.
//
// It is in the seeded data because "Ansible is one runtime among many" is the kind of claim that
// should be visible on a screen rather than only in a README: this definition is authored,
// stored, emitted and archived by exactly the same code as the Python one above it. What it also
// covers that nothing else does is the galaxy dependency manager and a git source over ssh://.

func configureFleet() blueprint {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "configure-fleet", Namespace: jobsNamespace, Tags: []string{"fleet"}},
		Spec: model.DefinitionSpec{
			DisplayName: "Configure the edge fleet",
			Description: "Nightly convergence run against the edge inventory. The playbook and its " +
				"inventory both live in the repository; the SSH key is a credential.",
			Code: model.CodeSource{
				Kind: model.CodeSourceGit,
				Git: &model.GitSource{
					ProjectRef:        "fleet-playbooks",
					URL:               "ssh://git@github.com/example/fleet-playbooks.git",
					Revision:          "d4e5f60718293a4b5c6d7e8f9012345678a1b2c3",
					Entrypoint:        "site.yml",
					CredentialRef:     "git-fleet-playbooks",
					CredentialsSecret: model.CredentialSecretName("git-fleet-playbooks"),
					Depth:             1,
				},
			},
			Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "ansible-2.21"},
			// The library inventory this runs against — the one seeded definition with one. Seeded
			// beside it by demo.Inventories, on IP addresses rather than names on purpose: the demo
			// must not do DNS, and an edge fleet on static addresses is the realistic shape anyway.
			// Naming it is also what opens SSH (22) to its addresses in the emitted NetworkPolicy.
			InventoryRef: DemoInventoryName,
			// Extra vars. These become --extra-vars={"name": value}, typed, one argv element each, which is
			// the ParameterStyleArgs path — no other seeded definition exercises it.
			Parameters: []model.ParameterSpec{
				{Name: "target_env", Type: model.ParameterTypeChoice, Default: "staging",
					Options:     []string{"staging", "production"},
					Description: "Which inventory group to converge."},
				{Name: "serial", Type: model.ParameterTypeInt, Default: "5",
					Description: "How many hosts at a time."},
			},
			// The two credentials this play needs, bound to the wirings the runtime declares rather
			// than mounted at paths somebody chose.
			//
			// This is the seeded worked example of the difference. It used to be two SecretRefs at
			// /krow/secrets/fleet/id_ed25519 and /krow/secrets/vault/password — paths invented here,
			// which ansible-playbook was never told about, so the key was mounted and never offered
			// and the vault password was mounted and never read. The definition looked complete and
			// the run would have failed to authenticate against every host.
			//
			// Now the author picks a credential and the descriptor owns the rest: --private-key,
			// ANSIBLE_REMOTE_USER from a secretKeyRef, a UserKnownHostsFile that host key checking
			// can actually check against, and --vault-password-file.
			Credentials: []model.CredentialBinding{
				{Contribution: "machine-identity", CredentialRef: "fleet-hosts",
					SecretName: model.CredentialSecretName("fleet-hosts"),
					Keys:       []string{"username", "ssh-privatekey", "become-password"}},
				{Contribution: "vault-password", CredentialRef: "ansible-vault",
					SecretName: model.CredentialSecretName("ansible-vault"),
					Keys:       []string{model.VaultPasswordKey}},
			},
			// Runtime options, frozen into the CronJob. `check` is deliberately off and promptable:
			// the demo's point is that somebody can open the Run screen, tick it, and get one
			// dry-run occurrence without touching the definition or its spec hash.
			Options: []model.OptionValue{
				{Name: "forks", Value: "10"},
			},
			Dependencies: model.DependencySpec{
				Manager:      model.DependencyManagerGalaxy,
				Requirements: []string{"community.general:==8.6.0", "ansible.posix:==1.5.4"},
			},
			Schedule: &model.ScheduleSpec{
				Cron: "30 1 * * *", TimeZone: "Europe/Paris",
				// Two convergence runs at once would fight over the same hosts.
				ConcurrencyPolicy:       model.ForbidConcurrent,
				StartingDeadlineSeconds: new(int64(900)),
			},
			Execution: model.ExecutionPolicy{
				// A partially converged fleet is not improved by starting again from the top; the
				// operator decides.
				BackoffLimit:            new(int32(0)),
				ActiveDeadlineSeconds:   new(int64(3600)),
				TTLSecondsAfterFinished: new(int32(86400)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "250m", CPULimit: "1", MemoryRequest: "256Mi", MemoryLimit: "512Mi",
			},
			ServiceAccountName: "krow-job-default",
			// SSH to the fleet, so egress cannot be deny-all. The CIDR is the inventory's range:
			// NetworkPolicy cannot express hostnames, and the form says so rather than accepting
			// one and emitting a policy that does not match it.
			Network: model.NetworkPolicySpec{
				EgressMode: model.EgressDNSOnly,
				AllowCIDRs: []string{"10.42.0.0/16"},
				AllowPorts: []model.PortRange{{Protocol: "TCP", Port: 22}},
			},
			// The AWX case placement exists for: the runner must stay off the nodes it converges,
			// and keep going for a minute if its own node turns unreachable.
			Placement: model.PlacementSpec{
				NodeSelector: []model.NodeLabel{{Key: "kubernetes.io/os", Value: "linux"}},
				Tolerations: []model.Toleration{{Key: "node.kubernetes.io/unreachable",
					Operator: model.TolerationExists, Effect: model.TaintNoExecute, TolerationSeconds: new(int64(60))}},
				NodeAffinity: []model.NodeSelectorRequirement{{Key: "node-role.kubernetes.io/fleet",
					Operator: model.NodeDoesNotExist}},
			},
		},
	}
	return blueprint{
		definition: d, everyHours: 24, failureRate: 0.12,
		image: ansibleImage, digest: ansibleDigest,
		logLines: func(seq int, failed bool) []string {
			// The default callback's output, which the pipeline view cuts into one tile per play and a line
			// per task through the descriptor's TaskHint. Uncoloured, as Ansible prints it without a terminal: the run page's
			// sections show the log as captured, and escape codes there would read as noise.
			hosts := 12 + seq%5
			host := func(n int) string { return fmt.Sprintf("edge-%02d.fleet.internal", n) }
			out := []string{
				"",
				"PLAY [Converge edge fleet] " + strings.Repeat("*", 40),
				"",
				"TASK [Gathering Facts] " + strings.Repeat("*", 44),
			}
			for i := range 3 {
				out = append(out, "ok: ["+host(i+1)+"]")
			}
			out = append(out,
				"",
				"TASK [common : install base packages] "+strings.Repeat("*", 29),
				"changed: ["+host(1+seq%3)+"]",
				"ok: ["+host(2)+"]",
				"ok: ["+host(3)+"]",
				"",
				"TASK [common : enable unattended upgrades] "+strings.Repeat("*", 24),
				"skipping: ["+host(1)+"]",
				"skipping: ["+host(2)+"]",
				"skipping: ["+host(3)+"]",
				"",
				"TASK [telemetry : template agent config] "+strings.Repeat("*", 26),
			)
			if failed {
				return append(out,
					"ok: ["+host(1)+"]",
					"fatal: ["+host(3)+"]: UNREACHABLE! => {\"changed\": false, "+
						"\"msg\": \"Failed to connect to the host via ssh: Connection timed out\"}",
					"fatal: [edge-07.fleet.internal]: FAILED! => {\"changed\": false, "+
						"\"msg\": \"Destination directory /etc/telemetry does not exist\"}",
					"",
					"PLAY RECAP "+strings.Repeat("*", 56),
					"edge-03.fleet.internal      : ok=2    changed=0    unreachable=1    failed=0",
					"edge-07.fleet.internal      : ok=2    changed=1    unreachable=0    failed=1",
					fmt.Sprintf("localhost                   : ok=%d    changed=3    unreachable=0    failed=0", hosts),
				)
			}
			out = append(out,
				"changed: ["+host(1)+"]",
				"ok: ["+host(2)+"]",
				"ok: ["+host(3)+"]",
				"",
				"RUNNING HANDLER [telemetry : restart agent] "+strings.Repeat("*", 22),
				"changed: ["+host(1)+"]",
				"",
			)
			// A `serial: 1` play prints its header and every task again for each host: the pipeline view
			// merges the batches into one tile, and the include into nothing.
			for i := range 3 {
				out = append(out,
					"PLAY [Restart the agents, one host at a time] "+strings.Repeat("*", 21),
					"",
					"TASK [Drain] "+strings.Repeat("*", 54),
					"included: /work/code/roles/drain/tasks/main.yml for "+host(i+1),
					"",
					"TASK [drain : stop accepting work] "+strings.Repeat("*", 32),
					"changed: ["+host(i+1)+"]",
					"",
					"TASK [drain : wait for the queue to empty] "+strings.Repeat("*", 24),
					"ok: ["+host(i+1)+"]",
					"",
					"TASK [reboot when the kernel changed] "+strings.Repeat("*", 29),
					"skipping: ["+host(i+1)+"]",
					"",
				)
			}
			return append(out,
				"PLAY RECAP "+strings.Repeat("*", 56),
				fmt.Sprintf("edge-01.fleet.internal      : ok=%d    changed=3    unreachable=0    failed=0", hosts),
				fmt.Sprintf("edge-02.fleet.internal      : ok=%d    changed=0    unreachable=0    failed=0", hosts),
			)
		},
	}
}

// CacheClaims is the set of cache claims the seeded templates name, sorted and without repeats.
//
// Read from the blueprints rather than listed a second time: since SEC-43 a template's claim must exist
// and carry its organisation's label, and the composition root provisions exactly these in the fake
// cluster. A list kept by hand would drift the first time a blueprint gained a cache, and the demo would
// then log a refused apply at every start.
func CacheClaims() []string {
	var out []string
	for _, bp := range blueprints() {
		if c := bp.definition.Spec.Dependencies.CacheClaim; c != "" && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}
