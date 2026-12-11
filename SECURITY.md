# Security policy

## Reporting a vulnerability

**Do not open a public issue.** Use GitHub's private vulnerability reporting on this
repository (Security → Report a vulnerability), which creates a channel visible only to the
maintainers.

Include what you did, what happened, and what you expected. A proof of concept against
`--demo` is ideal: it needs no cluster and no credentials of yours.

Expect an acknowledgement within a few working days. We will tell you whether it is in
scope, what the fix looks like, and when it ships. Credit in the release notes unless you
would rather not be named.

## What krow is, in threat-model terms

**Reaching the krow UI is equivalent to running code in the cluster.** That is not a
weakness to report — it is what the product does. It emits workloads that execute
user-supplied code, so anyone who can author a job can run code in the jobs namespace.

krow has its own accounts, four cumulative roles (viewer, operator, author, admin),
organisations and OpenID Connect single sign-on — `--auth`, chart value `auth.enabled`.
**Authentication is off by default**, for upgrade compatibility: with it off, anyone who
reaches the UI can author a job, the binary says so at startup, and the Helm chart refuses
to render an Ingress unless authentication is on, an authentication middleware is attached,
or you state that it is handled elsewhere.

So the interesting boundary is not "can a user run code" — they can — but **what that code
and that user can reach beyond their own job.** Findings against these are in scope and
valuable:

### In scope

- **Getting past authentication or a role.** With authentication on: a mutation reached
  without a session, an action above the account's role, a session that outlives its idle
  or absolute limit, a sign-in that binds to the wrong account. With it off: a cross-site
  request that a browser can make on a krow user's behalf.
- **Crossing organisations on the screens or the API.** Every read takes the reader's
  organisation scope; reading, launching, editing or deleting another organisation's
  objects through krow is in scope. Organisations share one jobs namespace, so they are
  not a boundary for what a running job's own code can reach in the cluster.
- **Reading a secret value through krow.** krow holds references, never values. Typed
  `Secret` handling exists in exactly one package, `internal/krow/secretwrite`, whose only
  operation is a write, and a test fails the build if that changes. A path by which a
  secret value reaches SQLite, a log line, an error message, a rendered page, an annotation
  or a ConfigMap is a vulnerability.
- **Mounting a Secret that was not registered in the library.** A job may reference only a
  credential a user registered through the UI. `SecretRef.SecretName` and
  `GitSource.CredentialsSecret` are written solely by `ui.LibraryResolver`; a crafted
  request that gets an arbitrary Secret name into an emitted manifest is a vulnerability.
- **Escaping the emitted pod's restrictions.** Emitted pods are non-root, read-only root
  filesystem, all capabilities dropped, seccomp `RuntimeDefault`,
  `automountServiceAccountToken: false`. A NetworkPolicy per job is emitted only when the
  instance enables it (`--job-network-policies`, chart value `jobs.networkPolicies`, **off
  by default**); with it off, a job's egress mode is recorded and not enforced. Anything
  that relaxes one of those through the form, the catalog or a crafted request is in scope.
- **Privilege escalation out of a job.** The job ServiceAccount has no RoleBinding, and
  krow holds no verbs on `rbac.authorization.k8s.io` — so it cannot grant an account it
  creates anything. A job runs only under `krow-job-default` or an account the operator
  lists in `jobs.serviceAccounts`; the repository sync's account is refused even when listed.
  A path around that is in scope, including `serviceAccountName: krow` (refused by
  validation), an account outside the list, or reaching the product's own token.
- **Writing outside the jobs namespace.** The namespace is stamped by the operator via
  `--jobs-namespace` and never read from a request body. A submitted namespace that is
  honoured is a vulnerability.
- **Shell or argv injection.** Every command is exec-form argv; the one generated script
  (the git clone) takes user values through the environment. A parameter, filename, URL or
  revision that becomes a shell token is in scope.
- **Injection into the UI.** Including through operator-supplied catalog data — a badge
  colour or icon that escapes its attribute, for instance.
- **SSRF from `allow-all` egress.** That mode excludes RFC1918 and link-local ranges
  specifically so "allow the internet" does not also mean the cloud metadata endpoint. A
  way around the exclusion is in scope.
- **Supply chain.** A path by which krow runs an image that is not the digest the catalog
  pinned.

### Out of scope

- **That an authenticated user can run arbitrary code.** That is the product.
- **That authentication is off by default.** Documented; turn on `auth.enabled` or put a
  middleware in front. The chart will not render an Ingress until you have done one of
  them. A way past authentication once it is on is in scope.
- **That `--allow-secret-creation` lets the UI create a Secret.** Off by default, and the
  guarantee it weakens is stated precisely in the README and in `port.SecretWriter`. In
  demo mode it is forced on and the values reach an in-process fake apiserver only.
- **Anything requiring `kubectl` access to the namespace already.** Someone who can read
  Secrets directly does not need krow to do it.
- **The in-process fake cluster in demo mode.** It performs no validation by design and
  holds nothing real.
- **Missing hardening on the demo's placeholder data.** The seeded Secrets contain the
  string `demo-not-a-real-secret`.
- Denial of service by authoring an expensive job. Resource limits are mandatory on every
  definition; capacity is the cluster's problem.

## Supported versions

Pre-1.0. Releases are tagged (`v0.3.2` onwards), each with an image tagged the same and a
chart whose `appVersion` names it. Fixes land on `main` and ship in the next release; only
the latest release is supported, and there are no maintained release branches.

## What we will not do

Silently fix a security bug. A fix ships with a note saying what was wrong and what it
could have been used for, because an operator has to be able to decide whether they were
affected.
