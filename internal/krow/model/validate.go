package model

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// FieldError is one rejected field, named the way the form names it, so the UI can
// put the message next to the input the user got wrong rather than at the top of the
// page.
type FieldError struct {
	Field   string
	Message string
}

// ValidationError collects every problem in one pass.
//
// One pass rather than fail-fast: a form that reports the first error, then the
// second on resubmit, then the third, is a form people give up on.
type ValidationError struct {
	Errors []FieldError
	// Subject is the noun the message opens with — "credential", "repository" — and empty means
	// "definition", which is what every existing caller means and what keeps their wording unchanged.
	// It is not part of the comparison anywhere: two ValidationErrors are equal on their Errors.
	Subject string
}

func (e *ValidationError) Error() string {
	parts := make([]string, 0, len(e.Errors))
	for _, fe := range e.Errors {
		parts = append(parts, fe.Field+": "+fe.Message)
	}
	// Named, because this type validates three objects and said "definition" for all of them — a
	// credential refused with "invalid definition: …" sends the reader to look at a job. The default
	// keeps every existing message byte-identical.
	subject := e.Subject
	if subject == "" {
		subject = "definition"
	}
	return "invalid " + subject + ": " + strings.Join(parts, "; ")
}

// For returns the message for a field, or "" if that field is fine.
func (e *ValidationError) For(field string) string {
	if e == nil {
		return ""
	}
	for _, fe := range e.Errors {
		if fe.Field == field {
			return fe.Message
		}
	}
	return ""
}

func (e *ValidationError) add(field, format string, args ...any) {
	e.Errors = append(e.Errors, FieldError{Field: field, Message: fmt.Sprintf(format, args...)})
}

// orNil is the idiom every caller uses: build one, fill it, return nil when empty.
func (e *ValidationError) orNil() error {
	if len(e.Errors) == 0 {
		return nil
	}
	return e
}

// OrNilError is orNil for callers outside this package.
//
// Exported because the CRD reconciler assembles a ValidationError from the same sources the form
// does and needs the same "empty means fine" answer. Named differently from orNil so the unexported
// one stays the idiom inside the package and greps for it keep finding the rules rather than the
// boundary.
func (e *ValidationError) OrNilError() error { return e.orNil() }

// ProductServiceAccountName is the ServiceAccount krow itself runs as.
//
// It is named here so Validate can refuse it: a job running as the product's
// identity would inherit the product's RBAC, which includes creating Jobs. That is
// a privilege-escalation path out of a sandbox whose whole purpose is to run
// user-supplied code.
const ProductServiceAccountName = "krow"

// MaxDefinitionNameLength is set by the tightest of the three names derived from it,
// which is the CronJob's.
//
// The apiserver refuses a CronJob whose name exceeds 52 characters — a shorter limit than
// the usual 63, because the CronJob controller appends a "-<unix-minutes>" suffix to produce
// each occurrence's Job name, and a Job name has to fit in 63: it becomes the value of the
// job-name label on every pod the Job creates, and a label value is capped there. (The pods
// themselves are named as DNS subdomains and have 253 characters to play with, so they are
// never what binds.) krow prefixes every emitted name with "krow-", so:
//
//	CronJob    "krow-" + name                  <= 52  ->  name <= 47
//	Job        "krow-" + name + "-" + 8 chars  <= 63  ->  name <= 49
//
// 47 is therefore the binding constraint. It was 48 before, which produced a definition that
// saved cleanly and then failed at apply time with a message about a length limit nobody had
// heard of — the failure landing one step after the field that caused it.
const MaxDefinitionNameLength = 47

// MaxObjectNameLength is the RFC 1123 label budget every Kubernetes object name shares. Named here
// because the credential path derives one ("krow-cred-" + the credential's name) and needs to say
// the number out loud when it does not fit.
const MaxObjectNameLength = 63

// MaxCronJobNameLength is the apiserver's limit, named so the arithmetic above is
// checkable by a test rather than trusted.
const MaxCronJobNameLength = 52

// EmittedNamePrefix is prepended to every object the emitter names.
const EmittedNamePrefix = "krow-"

var (
	dns1123      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	envName      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	fullSHA      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	quantity     = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(m|k|Ki|M|Mi|G|Gi|T|Ti|P|Pi)?$`)
	filenameSafe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// Secret and ConfigMap keys: what the apiserver accepts for a data key.
	secretKeyName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// A login handle. Deliberately narrower than an email and narrower than DNS: it appears in
	// audit lines and in URLs, and a handle containing a slash, a space or a colon is a handle
	// that will one day be pasted somewhere it breaks. Must start alphanumeric so a name cannot
	// be mistaken for a flag.
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// Validate reports everything wrong with a definition, in one pass.
//
// What it deliberately does NOT check, and why:
//
//   - Whether the catalog entry in Runtime.Ref exists, and whether it declares the
//     package manager Dependencies.Manager asks for. Validate cannot see the
//     catalog; that coupling is checked by the caller, which can.
//   - Whether the cron expression parses. That needs the restricted robfig parser
//     (see internal/krow/cronspec) and this package stays dependency-free. Validate
//     checks the field count, which catches the common mistake of pasting a
//     six-field expression the CronJob controller will reject.
//   - Whether a referenced Secret exists. That is a cluster read, and it is checked
//     at save time by the caller with the metadata-only client.
//
// Quantities are checked syntactically here and parsed for real by the emitter. The
// regexp accepts everything resource.MustParse does in practice; the point is to
// reject "1 GB" and "500 m" at the form rather than panicking at apply time.
func (s *DefinitionSpec) Validate() error {
	v := &ValidationError{}

	s.validateCode(v)
	s.validateRuntime(v)
	s.validateParameters(v)
	s.validateEnvAndSecrets(v)
	s.validateDependencies(v)
	s.validateSchedule(v)
	s.validateExecution(v)
	s.validateResources(v)
	s.validateNetwork(v)
	s.validatePlacement(v)
	s.validateInventory(v)
	s.validateOptions(v)
	s.validateCredentials(v)

	if s.ServiceAccountName == "" {
		v.add("serviceAccountName", "required: jobs run under a dedicated identity, never the default one")
	} else if !dns1123.MatchString(s.ServiceAccountName) {
		v.add("serviceAccountName", "must be a lowercase DNS label")
	} else if s.ServiceAccountName == ProductServiceAccountName {
		v.add("serviceAccountName",
			"cannot be %q: that is krow's own identity, and a job holding it could create more jobs",
			ProductServiceAccountName)
	}
	// Validate cannot check that the notification target exists: which targets are configured is
	// instance configuration, which this package deliberately cannot see. The handler checks it
	// against the configured set, and the form offers a picker rather than a text field — the
	// same layering as the runtime catalog and the credential library.
	s.Notify.Validate(v)
	// The code source is passed in because the one cross-field rule needs it: a definition cannot
	// follow a delivery's ref without a repository to resolve it in. Everything else about a trigger
	// is decidable from the trigger alone.
	s.Trigger.Validate(s.Code, v)
	return v.orNil()
}

// ValidateName checks the metadata half. It is separate from Validate because the
// name is not part of the spec — renaming a definition must not change its spec hash.
func ValidateName(name, namespace string) error {
	v := &ValidationError{}
	switch {
	case name == "":
		v.add("name", "required")
	case len(name) > MaxDefinitionNameLength:
		v.add("name",
			"at most %d characters: this becomes the CronJob %s%s, and the apiserver caps a "+
				"CronJob name at %d so it can append the occurrence suffix. This name is %d characters",
			MaxDefinitionNameLength, EmittedNamePrefix, name, MaxCronJobNameLength, len(name))
	case !dns1123.MatchString(name):
		v.add("name", "lowercase letters, digits and dashes only, starting and ending with a letter or digit")
	}
	if namespace == "" {
		v.add("namespace", "required")
	} else if !dns1123.MatchString(namespace) {
		v.add("namespace", "must be a lowercase DNS label")
	}
	return v.orNil()
}

func (s *DefinitionSpec) validateCode(v *ValidationError) {
	switch s.Code.Kind {
	case CodeSourceSnippet:
		if s.Code.Git != nil {
			v.add("code.kind", "kind is snippet but a git source is also set")
		}
		if s.Code.Snippet == nil {
			v.add("code.snippet", "required when the source is a pasted script")
			return
		}
		sn := s.Code.Snippet
		switch {
		case sn.Filename == "":
			v.add("code.snippet.filename", "required: it becomes the ConfigMap key and the file the runtime executes")
		case !filenameSafe.MatchString(sn.Filename):
			v.add("code.snippet.filename",
				"must be a plain filename (letters, digits, dot, dash, underscore) with no directory part")
		}
		switch {
		case strings.TrimSpace(sn.Content) == "":
			v.add("code.snippet.content", "empty")
		case len(sn.Content) > MaxSnippetBytes:
			v.add("code.snippet.content",
				"%d bytes exceeds the %d-byte ConfigMap budget — use a git source instead of pasting this",
				len(sn.Content), MaxSnippetBytes)
		}

	case CodeSourceGit:
		if s.Code.Snippet != nil {
			v.add("code.kind", "kind is git but a snippet is also set")
		}
		if s.Code.Git == nil {
			v.add("code.git", "required when the source is a repository")
			return
		}
		g := s.Code.Git
		// One checker, shared with ProjectSpec.Validate — see CheckCloneURL for why there being two
		// copies of this rule was the actual defect rather than a duplication.
		if g.URL == "" {
			v.add("code.git.url", "required")
		} else if problem := CheckCloneURL(g.URL); problem != "" {
			v.add("code.git.url", "%s", problem)
		}
		if !g.RefKind.Valid() {
			v.add("code.git.refKind", "%q is not a kind of reference: use %q or %q",
				string(g.RefKind), string(GitRefCommit), string(GitRefBranch))
		}
		switch {
		case g.Revision == "" && g.RefKind.FollowsBranch():
			v.add("code.git.revision", "required: name the branch to follow")
		case g.Revision == "":
			v.add("code.git.revision", "required: pin a commit, or follow a branch with refKind")

		// Following a branch. The pinning rules below do not apply — that is the whole
		// difference — so what is left to check is that the name is one git will accept as a
		// ref. A name git refuses produces a clone container that fails on every occurrence,
		// which is a slow and confusing way to learn about a typo.
		case g.RefKind.FollowsBranch():
			if problem := CheckBranchName(g.Revision); problem != "" {
				v.add("code.git.revision", "%s", problem)
			}

		// Pinning. A pinned revision is the whole reason the spec hash means anything: with a
		// branch name, two runs of the same hash execute different code. Saying so is now a
		// suggestion rather than a dead end, because following the branch is a supported
		// choice — the error names it.
		case fullSHA.MatchString(g.Revision):
			// fine
		case looksLikeBranch(g.Revision):
			v.add("code.git.revision",
				"%q looks like a branch. Pin a full 40-character commit SHA or an annotated tag, "+
					"or set refKind to %q to follow it — which means the same definition runs "+
					"different code on different days, on purpose", g.Revision, string(GitRefBranch))
		case len(g.Revision) < 40 && isHex(g.Revision):
			v.add("code.git.revision", "abbreviated SHAs are ambiguous; use the full 40 characters")
		}
		if strings.HasPrefix(g.Path, "/") || strings.Contains(g.Path, "..") {
			v.add("code.git.path", "must be a relative path inside the repository")
		}
		if g.ProjectRef != "" && !dns1123.MatchString(g.ProjectRef) {
			v.add("code.git.projectRef", "must be the name of a repository in the library")
		}
		// The library-only rule, the git half. A clone may authenticate only with a
		// credential registered in the library, and the two fields must agree: a Secret
		// name with no credential behind it is exactly the case the rule exists to
		// refuse, and a credential that resolved to nothing is a save that would emit a
		// pod stuck in CreateContainerConfigError.
		switch {
		case g.CredentialRef == "" && g.CredentialsSecret != "":
			v.add("code.git.credentialRef",
				"a Secret name was given with no credential behind it. Register the credential "+
					"in the library and pick it here; krow will not mount a Secret it does not know")
		case g.CredentialRef != "" && !dns1123.MatchString(g.CredentialRef):
			v.add("code.git.credentialRef", "must be the name of a credential in the library")
		case g.CredentialRef != "" && g.CredentialsSecret == "":
			v.add("code.git.credentialRef",
				"credential %q did not resolve to a Secret, so nothing would be mounted", g.CredentialRef)
		case g.CredentialsSecret != "" && !dns1123.MatchString(g.CredentialsSecret):
			v.add("code.git.credentialsSecret", "must be a lowercase DNS label")
		}
		if g.Depth < 0 {
			v.add("code.git.depth", "cannot be negative")
		}

	case CodeSourceInImage:
		if s.Code.Snippet != nil || s.Code.Git != nil {
			v.add("code.kind", "kind is in-image but a snippet or git source is also set")
		}
		if len(s.Command) == 0 {
			// This layer cannot see the catalogue, so it demands a command from every in-image
			// definition — right for `python`, whose argsTemplate wants a code path that does not
			// exist here, and wrong for a runtime whose command is complete on its own. The layer
			// that can tell the difference drops this error: see ui.selfContainedRuntime.
			v.add("command", "required when the code is already in the image: there is no file to point the runtime at")
		}

	case "":
		v.add("code.kind", "required")
	default:
		v.add("code.kind", "unknown source %q", s.Code.Kind)
	}

	for i, tok := range s.Command {
		if tok == "" {
			v.add("command", "token %d is empty", i+1)
		}
	}
}

func (s *DefinitionSpec) validateRuntime(v *ValidationError) {
	switch s.Runtime.Kind {
	case RuntimeCatalog:
		if s.Runtime.Ref == "" {
			v.add("runtime.ref", "pick a runtime from the catalog")
		}
		if s.Runtime.Image != "" {
			v.add("runtime.image", "must be empty when the runtime comes from the catalog")
		}
	case RuntimeCustomImage:
		switch {
		case s.Runtime.Image == "":
			v.add("runtime.image", "required")
		case !strings.Contains(s.Runtime.Image, "@sha256:"):
			// A tag is a mutable pointer. Accepting one means the archive records a
			// digest nobody chose, and a rollback is not reproducible.
			v.add("runtime.image",
				"must be pinned by digest, e.g. registry/repo@sha256:… — a tag can move under you")
		}
		if s.Runtime.Ref != "" {
			v.add("runtime.ref", "must be empty when a custom image is given")
		}
	case "":
		v.add("runtime.kind", "required")
	default:
		v.add("runtime.kind", "unknown runtime kind %q", s.Runtime.Kind)
	}
}

func (s *DefinitionSpec) validateParameters(v *ValidationError) {
	seen := map[string]bool{}
	for i, p := range s.Parameters {
		field := fmt.Sprintf("parameters[%d]", i)
		switch {
		case p.Name == "":
			v.add(field+".name", "required")
		case !envName.MatchString(p.Name):
			v.add(field+".name", "must be a valid environment variable name")
		case seen[p.Name]:
			v.add(field+".name", "duplicate parameter %q", p.Name)
		}
		seen[p.Name] = true

		switch p.Type {
		case ParameterTypeString, ParameterTypeInt, ParameterTypeBool:
			if len(p.Options) > 0 {
				v.add(field+".options", "options are only meaningful for a choice parameter")
			}
			// A default is what every scheduled occurrence runs with, and a runtime that takes typed
			// input (ParameterJSON) passes a bool or an int as itself — so it has to be one.
			if p.Default != "" && !valueFitsType(p.Type, p.Default) {
				v.add(field+".default", "%q is not a %s", p.Default, typeNoun(p.Type))
			}
		case ParameterTypeChoice:
			if len(p.Options) == 0 {
				v.add(field+".options", "a choice parameter needs at least one option")
			}
			if p.Default != "" && !slicesContain(p.Options, p.Default) {
				v.add(field+".default", "%q is not one of the options", p.Default)
			}
		case "":
			v.add(field+".type", "required")
		default:
			v.add(field+".type", "unknown type %q", p.Type)
		}

		// A required parameter with a default is not required, it is defaulted. Saying
		// both leaves the launch form unable to decide whether to block submission.
		if p.Required && p.Default != "" {
			v.add(field+".default", "a required parameter cannot also have a default")
		}
		// Nobody is asked for a hidden one, so it cannot be required.
		if p.Hidden && p.Required {
			v.add(field+".required", "a fixed variable cannot be required")
		}
	}
}

func (s *DefinitionSpec) validateEnvAndSecrets(v *ValidationError) {
	// Everything that lands in the process environment shares one namespace:
	// literal env, secret-backed env, and parameters. A collision means one silently
	// wins, and which one wins depends on emission order.
	taken := map[string]string{}
	claim := func(name, owner, field string) {
		if name == "" {
			return
		}
		if prev, ok := taken[name]; ok {
			v.add(field, "%s collides with %s on the environment variable %s", owner, prev, name)
			return
		}
		taken[name] = owner
	}
	for _, p := range s.Parameters {
		claim(p.Name, "parameter "+p.Name, "parameters")
	}

	for i, e := range s.Env {
		field := fmt.Sprintf("env[%d]", i)
		switch {
		case e.Name == "":
			v.add(field+".name", "required")
		case !envName.MatchString(e.Name):
			v.add(field+".name", "must be a valid environment variable name")
		}
		claim(e.Name, "variable "+e.Name, field+".name")
	}

	mounts := map[string]bool{}
	names := map[string]bool{}
	for i, r := range s.SecretRefs {
		field := fmt.Sprintf("secretRefs[%d]", i)
		switch {
		case r.Name == "":
			v.add(field+".name", "required")
		case names[r.Name]:
			v.add(field+".name", "duplicate reference name %q", r.Name)
		}
		names[r.Name] = true

		// The library-only rule, half of it. A definition may only reference a
		// credential registered in the library, so CredentialRef is mandatory and
		// SecretName is derived from it rather than typed. Validate can check that a
		// reference is present and well-formed; it cannot check that it resolves,
		// because that needs the library and this package must not import a store —
		// the same split as the runtime catalog. The resolving half is
		// ui.LibraryResolver, and it runs on the same save.
		switch {
		case r.CredentialRef == "":
			v.add(field+".credentialRef",
				"required: pick a credential from the library. krow will not mount a Secret "+
					"that was not registered there")
		case !dns1123.MatchString(r.CredentialRef):
			v.add(field+".credentialRef", "must be the name of a credential in the library")
		case r.SecretName == "":
			// The credential did not resolve to a Secret, so there is nothing to mount.
			//
			// Reported on the same field as the resolver's own message rather than on
			// secretName, deliberately. The resolver knows *why* — no such credential,
			// wrong type, unknown key — and it runs first, so ValidationError.For returns
			// its message and this one never displaces it. What this adds is that the
			// refusal does not depend on the resolver having been run at all: Validate is
			// the last gate before the store, and a caller that skipped resolution must not
			// be able to persist a reference that mounts nothing.
			v.add(field+".credentialRef",
				"credential %q did not resolve to a Secret, so nothing would be mounted", r.CredentialRef)
		case !dns1123.MatchString(r.SecretName):
			v.add(field+".secretName", "must be a lowercase DNS label")
		}
		if r.Key == "" {
			v.add(field+".key", "required: which key inside the credential")
		} else if !secretKeyName.MatchString(r.Key) {
			v.add(field+".key", "%q is not a valid Secret key: letters, digits, '-', '_' and '.' only", r.Key)
		}

		switch r.Target {
		case SecretTargetEnv:
			if r.EnvName == "" {
				v.add(field+".envName", "required when the target is an environment variable")
			} else if !envName.MatchString(r.EnvName) {
				v.add(field+".envName", "must be a valid environment variable name")
			}
			claim(r.EnvName, "secret reference "+r.Name, field+".envName")
			if r.MountPath != "" {
				v.add(field+".mountPath", "must be empty when the target is an environment variable")
			}
		case SecretTargetFile:
			switch {
			case r.MountPath == "":
				v.add(field+".mountPath", "required when the target is a file")
			case !strings.HasPrefix(r.MountPath, "/"):
				v.add(field+".mountPath", "must be an absolute path")
			case r.MountPath == CodeMountPath || strings.HasPrefix(r.MountPath, CodeMountPath+"/"):
				v.add(field+".mountPath", "cannot be inside %s, which is where the code is mounted", CodeMountPath)
			case r.MountPath == CredentialMountDir || strings.HasPrefix(r.MountPath, CredentialMountDir+"/"):
				// The other derived tree. A secret mounted here would land in the directory a
				// credential binding projects into, and the two volumes would collide on one
				// mountPath — an apply refused for a path the author did not choose.
				v.add(field+".mountPath",
					"cannot be inside %s, which is where credentials bound to the runtime are projected",
					CredentialMountDir)
			case mounts[r.MountPath]:
				v.add(field+".mountPath", "two secrets cannot mount at the same path %s", r.MountPath)
			}
			mounts[r.MountPath] = true
			if r.EnvName != "" {
				v.add(field+".envName", "must be empty when the target is a file")
			}
		case "":
			v.add(field+".target", "required")
		default:
			v.add(field+".target", "unknown target %q", r.Target)
		}
	}
}

// CodeMountPath is where the emitter mounts the code, whatever its source. It is
// declared here rather than in the emitter because Validate has to reject secret
// mounts that would shadow it.
const CodeMountPath = "/krow/code"

// CredentialMountDir is the root of the tree a credential binding projects into: one directory per
// contribution, one file per key, mode 0400.
//
// Fixed and derived rather than configurable, which is the whole point of a binding — the author
// picks a credential and does not invent a path. Declared here for the same reason as CodeMountPath:
// Validate has to refuse a secret mount that would shadow it, and it cannot import the emitter.
const CredentialMountDir = "/krow/credentials"

func (s *DefinitionSpec) validateDependencies(v *ValidationError) {
	d := s.Dependencies
	switch d.Manager {
	case DependencyManagerNone:
		if len(d.Requirements) > 0 {
			v.add("dependencies.manager", "pick a package manager, or remove the requirements")
		}
		if d.CacheClaim != "" {
			v.add("dependencies.cacheClaim", "meaningless without a package manager")
		}
		return
	case DependencyManagerPip, DependencyManagerNpm, DependencyManagerGo, DependencyManagerGem,
		DependencyManagerGalaxy:
	default:
		v.add("dependencies.manager", "unknown package manager %q", d.Manager)
	}

	if len(d.Requirements) == 0 {
		v.add("dependencies.requirements", "a package manager was chosen but nothing was listed")
	}
	for i, req := range d.Requirements {
		field := fmt.Sprintf("dependencies.requirements[%d]", i)
		switch {
		case strings.TrimSpace(req) == "":
			v.add(field, "empty")
		case strings.HasPrefix(strings.TrimSpace(req), "-"):
			// Requirements go straight into argv. A leading dash is a flag, and flags
			// are how "install this package" becomes "install from this index".
			v.add(field, "%q starts with a dash: requirements are package names, not flags", req)
		case strings.ContainsAny(req, " \t"):
			v.add(field, "%q contains a space; list one requirement per line", req)
		case d.Manager == DependencyManagerGalaxy && !galaxyPin.MatchString(strings.TrimSpace(req)):
			v.add(field, "%s", unpinnedGalaxyMessage(req))
		}
	}
	if d.CacheClaim != "" && !dns1123.MatchString(d.CacheClaim) {
		v.add("dependencies.cacheClaim", "must be the name of an existing PersistentVolumeClaim")
	}
	// The ReadWriteMany requirement and the concurrency hazard are checked by the
	// caller, which can read the claim. See docs/step0/06-failure-modes.md #12.
}

func (s *DefinitionSpec) validateSchedule(v *ValidationError) {
	if s.Schedule == nil {
		return
	}
	sc := s.Schedule
	fields := strings.Fields(sc.Cron)
	switch {
	case sc.Cron == "":
		v.add("schedule.cron", "required when the definition runs on a schedule")
	case strings.HasPrefix(sc.Cron, "@"):
		if !slicesContain([]string{"@yearly", "@annually", "@monthly", "@weekly", "@daily", "@midnight", "@hourly"}, sc.Cron) {
			v.add("schedule.cron", "unknown descriptor %q", sc.Cron)
		}
	case len(fields) == 6:
		// robfig/cron parses an optional seconds field; the Kubernetes CronJob
		// controller does not. Accepting it here would preview a schedule the
		// apiserver rejects. See docs/step0/06-failure-modes.md #11.
		v.add("schedule.cron",
			"six fields given. Kubernetes cron has five (minute hour day-of-month month day-of-week) and no seconds field")
	case len(fields) != 5:
		v.add("schedule.cron", "expected five fields, got %d", len(fields))
	}

	if sc.ConcurrencyPolicy != "" {
		switch sc.ConcurrencyPolicy {
		case AllowConcurrent, ForbidConcurrent, ReplaceConcurrent:
		default:
			v.add("schedule.concurrencyPolicy", "unknown policy %q", sc.ConcurrencyPolicy)
		}
	}
	if sc.StartingDeadlineSeconds != nil && *sc.StartingDeadlineSeconds < 10 {
		v.add("schedule.startingDeadlineSeconds", "must be at least 10 seconds, or left unset")
	}
	if sc.SuccessfulJobsHistoryLimit != nil && *sc.SuccessfulJobsHistoryLimit < 0 {
		v.add("schedule.successfulJobsHistoryLimit", "cannot be negative")
	}
	if sc.FailedJobsHistoryLimit != nil && *sc.FailedJobsHistoryLimit < 0 {
		v.add("schedule.failedJobsHistoryLimit", "cannot be negative")
	}
}

func (s *DefinitionSpec) validateExecution(v *ValidationError) {
	e := s.Execution
	if e.BackoffLimit != nil && *e.BackoffLimit < 0 {
		v.add("execution.backoffLimit", "cannot be negative")
	}
	if e.ActiveDeadlineSeconds != nil && *e.ActiveDeadlineSeconds <= 0 {
		v.add("execution.activeDeadlineSeconds", "must be positive, or left unset for no deadline")
	}
	// The floor exists so the archive watcher can see the termination and stream the
	// logs before the TTL controller deletes the pod.
	if e.TTLSecondsAfterFinished != nil && *e.TTLSecondsAfterFinished < MinTTLSecondsAfterFinished {
		v.add("execution.ttlSecondsAfterFinished",
			"at least %ds: below that, the TTL controller regularly deletes the pod before its output is archived",
			MinTTLSecondsAfterFinished)
	}
}

func (s *DefinitionSpec) validateResources(v *ValidationError) {
	for field, val := range map[string]string{
		"resources.cpuRequest":    s.Resources.CPURequest,
		"resources.cpuLimit":      s.Resources.CPULimit,
		"resources.memoryRequest": s.Resources.MemoryRequest,
		"resources.memoryLimit":   s.Resources.MemoryLimit,
	} {
		switch {
		case val == "":
			// Not optional: a job with no limit is a job that can take down a node, and
			// the restricted Pod Security Standard will not save you from that.
			v.add(field, "required")
		case !quantity.MatchString(val):
			v.add(field, "%q is not a Kubernetes quantity (e.g. 100m, 1, 256Mi, 2Gi)", val)
		}
	}
}

func (s *DefinitionSpec) validateNetwork(v *ValidationError) {
	switch s.Network.EgressMode {
	case EgressDenyAll, EgressDNSOnly, EgressHTTPS, EgressAllow, "":
	default:
		v.add("network.egressMode", "unknown mode %q", s.Network.EgressMode)
	}
	for i, cidr := range s.Network.AllowCIDRs {
		if _, err := netip.ParsePrefix(cidr); err != nil {
			v.add(fmt.Sprintf("network.allowCIDRs[%d]", i),
				"%q is not a CIDR block. NetworkPolicy cannot express hostnames — resolve the range, "+
					"or use allow-all and accept what that means", cidr)
		}
	}
	for i, p := range s.Network.AllowPorts {
		field := fmt.Sprintf("network.allowPorts[%d]", i)
		if p.Protocol != "TCP" && p.Protocol != "UDP" && p.Protocol != "SCTP" {
			v.add(field+".protocol", "must be TCP, UDP or SCTP")
		}
		if p.Port < 1 || p.Port > 65535 {
			v.add(field+".port", "must be between 1 and 65535")
		}
		if p.EndPort != nil && *p.EndPort < p.Port {
			v.add(field+".endPort", "must be at least the start port")
		}
	}
}

// validateInventory checks the *reference* and nothing about the file.
//
// It used to check the pasted content — the size, the parse, the empty-but-declared case — and all
// of that moved to InventorySpec.Validate with the file itself. What is left here is the shape of
// the name, because this layer cannot see the library: whether the inventory exists is
// ui.LibraryResolver's answer, and which runtimes accept one at all is the catalog's, checked in
// the layer holding descriptors. Same three-way split as a credential and the cron grammar.
func (s *DefinitionSpec) validateInventory(v *ValidationError) {
	if s.InventoryRef != "" && !dns1123.MatchString(s.InventoryRef) {
		v.add("inventoryRef", "must be a DNS-1123 name")
	}
}

// validateOptions checks the structural half of the option values.
//
// What it deliberately cannot check: whether the selected runtime declares an option under that
// name, what type it is, and whether the value is one of its choices. All three need the catalog,
// which this package does not see — the same split as the cron grammar and the inventory's runtime
// support. ui.checkOptions is the other half and runs on the same save.
func (s *DefinitionSpec) validateOptions(v *ValidationError) {
	seen := map[string]bool{}
	for i, o := range s.Options {
		field := fmt.Sprintf("options[%d]", i)
		switch {
		case o.Name == "":
			v.add(field+".name", "required")
		case !dns1123.MatchString(o.Name):
			// The name is a descriptor key, and it appears in a form field name and in a pod
			// annotation. Narrow enough that neither can be surprised by it.
			v.add(field+".name", "must be a lowercase DNS label, matching a runtime option")
		case seen[o.Name]:
			v.add(field+".name", "duplicate option %q", o.Name)
		}
		seen[o.Name] = true
	}
}

// validateCredentials checks the structural half of the credential bindings.
//
// The library half — does that credential exist, is it the right type, which keys does it declare —
// is ui.LibraryResolver's, which runs first and fills SecretName and Keys. This is the last gate
// before the store, and it refuses a binding that resolved to nothing: the alternative is a pod
// referencing an empty secretName, which the apiserver rejects with a message about a field the
// author never saw.
func (s *DefinitionSpec) validateCredentials(v *ValidationError) {
	seen := map[string]bool{}
	for i, b := range s.Credentials {
		field := fmt.Sprintf("credentials[%d]", i)
		switch {
		case b.Contribution == "":
			v.add(field+".contribution", "required: which of the runtime's credentials this is")
		case !dns1123.MatchString(b.Contribution):
			v.add(field+".contribution", "must be a lowercase DNS label, matching a runtime credential")
		case seen[b.Contribution]:
			v.add(field+".contribution", "two credentials bound to %q; the runtime takes one", b.Contribution)
		}
		seen[b.Contribution] = true

		// The library-only rule again, third instance. CredentialRef is mandatory and SecretName is
		// derived from it by the resolver — never submitted.
		switch {
		case b.CredentialRef == "":
			v.add(field+".credentialRef",
				"required: pick a credential from the library. krow will not mount a Secret that "+
					"was not registered there")
		case !dns1123.MatchString(b.CredentialRef):
			v.add(field+".credentialRef", "must be the name of a credential in the library")
		case b.SecretName == "":
			v.add(field+".credentialRef",
				"credential %q did not resolve to a Secret, so nothing would be mounted", b.CredentialRef)
		case !dns1123.MatchString(b.SecretName):
			v.add(field+".secretName", "must be a lowercase DNS label")
		}
		for j, k := range b.Keys {
			if !secretKeyName.MatchString(k) {
				v.add(fmt.Sprintf("%s.keys[%d]", field, j),
					"%q is not a valid Secret key: letters, digits, '-', '_' and '.' only", k)
			}
		}
	}
}

// galaxyPin is `namespace.collection:==version`, and nothing looser.
//
// Why this manager and not the others yet. Every image krow emits is pinned by digest — an invariant
// with a test — and then an init container installs, at every run, whatever the author typed. For pip
// that is bad; for ansible-galaxy it is worse, and differently so:
//
//   - there is no cache. The descriptor says so out loud ("installing *is* the download"), so the
//     content of a run is decided afresh by galaxy.ansible.com every five minutes for a five-minute
//     cron, and the download dominates the run.
//   - the supply-chain work is next on the roadmap. Signing an image whose effective content is not
//     in the image is a signature that means less than it looks, and Ansible is the runtime that
//     work is about to cover.
//
// AWX solved exactly this with Execution Environments: build once, push, pin the digest. krow will
// not build images, so the pin has to be on the declaration instead.
//
// `==` and not a bare version or a range. ansible-galaxy accepts `:1.2.3`, `:>=1.2.3` and
// `:>=1.0,<2.0`; the first reads as a pin and is not documented as one, and the other two are the
// thing being refused. One exact version, written the way the tool spells exactness.
var galaxyPin = regexp.MustCompile(`^[a-z0-9_]+\.[a-z0-9_]+:==[A-Za-z0-9][A-Za-z0-9.+-]*$`)

// unpinnedGalaxyMessage says which of the three mistakes was made, because the fix differs.
func unpinnedGalaxyMessage(req string) string {
	req = strings.TrimSpace(req)
	name, version, hasVersion := strings.Cut(req, ":")
	switch {
	case !hasVersion:
		return fmt.Sprintf(
			"%q has no version, so every run installs whatever Galaxy serves that day — and the "+
				"image around it is pinned by digest. Write %s:==1.2.3.", req, name)
	case strings.ContainsAny(version, "<>,*"):
		return fmt.Sprintf(
			"%q is a range. A range resolves at run time, which makes two runs of the same "+
				"definition different code with the same spec hash. Pin one version: %s:==<version>.",
			req, name)
	case !strings.HasPrefix(version, "=="):
		return fmt.Sprintf(
			"%q is not an exact pin. ansible-galaxy reads a bare version as a minimum, not as a "+
				"pin — write %s:==%s.", req, name, version)
	default:
		return fmt.Sprintf(
			"%q is not a collection pinned to one version. The form is "+
				"namespace.collection:==1.2.3.", req)
	}
}

// scpStyle is the one non-URL clone form git accepts that krow does too: user@host:path.
// Anchored and character-restricted so that nothing shell-shaped can hide in it.
var scpStyle = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+:[A-Za-z0-9._~/-]+$`)

// CheckCloneURL is the clone-URL allowlist, exported so both doors go through it.
//
// It exists because there were two doors and only one of them had the allowlist. A definition's
// `code.git.url` has been checked this way since audit SEC-6 — an anchored form, because git's
// remote-helper syntax (`ext::`, `fd::`) *executes the rest of the string as a command in the clone
// container* and the old "contains an @" test accepted `ext::sh -c 'anything' x@y`. A library
// repository's URL kept that old test, and this commit made the library the *authoritative* source of
// the clone URL — so the weaker check had become the one that mattered.
//
// It also refuses userinfo, which the definition-side check never had to think about because a
// definition's URL is now copied rather than typed. `https://user:token@host/repo` is a shape people
// really do register — it is what a forge prints next to "clone with a token" — and krow cannot hold it
// safely: the URL is stored in SQLite, mirrored into a ConfigMap for the jobs namespace, and handed to
// the clone container as a plain environment variable, none of which is a Secret. Refusing it is the
// only answer that keeps "krow never stores a secret value" true; the credential library is where that
// token belongs, and the message says so.
//
// Returns an empty string when the URL is acceptable, and otherwise the sentence to show.
func CheckCloneURL(raw string) string {
	switch {
	case strings.HasPrefix(raw, "https://"), strings.HasPrefix(raw, "ssh://"):
		// A URL form, checked for userinfo below.
	case scpStyle.MatchString(raw):
		// scp-style user@host:path. The `user@` here is a *login*, not a secret — the regex forbids
		// the `:` a password would need — so there is nothing to strip.
		return ""
	default:
		return "must be an https:// or ssh:// URL, or scp-style user@host:path. Transport helpers " +
			"(ext::, fd::) are refused: they execute a command instead of cloning a repository"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "is not a URL krow can parse"
	}
	if u.Host == "" {
		return "names no host"
	}
	// Userinfo means different things either side of the scheme, so the rule is not "no userinfo".
	//
	// Over ssh it is a *login* — `ssh://git@github.com/…` is the form every forge prints, and the
	// secret is the key, which lives in a credential. Only a password is refused there.
	//
	// Over https any userinfo is a credential: `https://<token>@host/repo` is exactly what a forge shows
	// beside "clone with a personal access token", and there is no username-only https clone form worth
	// keeping. So both halves are refused.
	if u.User != nil {
		_, hasPassword := u.User.Password()
		if u.Scheme == "https" || hasPassword {
			return "must not carry a token or password. krow would store this URL in its database, " +
				"mirror it into a ConfigMap and hand it to the clone container as a plain environment " +
				"variable — none of which is a Secret, so the value would not be protected the way " +
				"krow protects a credential. Remove it from the URL, register it as a git-token " +
				"credential, and pick that credential for this repository"
		}
	}
	return ""
}

// Defaults fills the fields a form can reasonably leave blank.
//
// It is called before Validate, never instead of it: every value it sets is one
// Validate would otherwise reject, so the defaults and the rules cannot drift apart
// without a test failing.
func (s *DefinitionSpec) Defaults() {
	if s.ServiceAccountName == "" {
		s.ServiceAccountName = "krow-job-default"
	}
	// Blank and deny-all both become dns-only. Deny-all is the legacy value — see EgressMode for why
	// "not even DNS" stopped being a mode this product offers. Rewriting it here rather than only
	// mapping it in the emitter means a definition says what it does: the stored spec, the detail
	// page and the emitted policy all agree after the next save, instead of a screen reading
	// "deny-all" above a policy that admits port 53.
	if s.Network.EgressMode == "" || s.Network.EgressMode == EgressDenyAll {
		s.Network.EgressMode = EgressDNSOnly
	}
	if s.Execution.BackoffLimit == nil {
		s.Execution.BackoffLimit = new(int32(0))
	}
	if s.Execution.TTLSecondsAfterFinished == nil {
		s.Execution.TTLSecondsAfterFinished = new(int32(86400))
	}
	if s.Resources.CPURequest == "" {
		s.Resources.CPURequest = "100m"
	}
	if s.Resources.CPULimit == "" {
		s.Resources.CPULimit = "1"
	}
	if s.Resources.MemoryRequest == "" {
		s.Resources.MemoryRequest = "128Mi"
	}
	if s.Resources.MemoryLimit == "" {
		s.Resources.MemoryLimit = "512Mi"
	}
	if s.Schedule != nil {
		if s.Schedule.ConcurrencyPolicy == "" {
			// Forbid, not Allow: the common case is a report or an ETL, where two
			// copies racing is worse than one run being skipped.
			s.Schedule.ConcurrencyPolicy = ForbidConcurrent
		}
		// The CronJob controller defaults both to 3. They are set explicitly here so
		// a spec means the same thing before and after a round-trip through storage:
		// a field the store materialises on read but the caller left nil would make
		// SpecHash disagree with itself, and SpecHash is the drift signal.
		if s.Schedule.SuccessfulJobsHistoryLimit == nil {
			s.Schedule.SuccessfulJobsHistoryLimit = new(int32(3))
		}
		if s.Schedule.FailedJobsHistoryLimit == nil {
			s.Schedule.FailedJobsHistoryLimit = new(int32(3))
		}
	}
	// Kubernetes reads an empty toleration operator as Equal. Spelled out here so the stored spec, the
	// emitted pod and the hash all say Equal, and a form row left on its default does not hash
	// differently from one that chose Equal.
	for i := range s.Placement.Tolerations {
		if s.Placement.Tolerations[i].Operator == "" {
			s.Placement.Tolerations[i].Operator = TolerationEqual
		}
	}
	// Same reason: a pinned revision needs no history, and the storage layer records
	// 1 whether or not the caller said so.
	if s.Code.Kind == CodeSourceGit && s.Code.Git != nil && s.Code.Git.Depth == 0 {
		s.Code.Git.Depth = 1
	}
}

// IsCommitSHA reports whether rev is a full 40-hex commit SHA.
//
// Exported because the authoring layer has to ask the *same* question this validator asks, and
// asking it with a second regexp is how the two drift: ui uses it to decide whether a revision
// still needs looking up at a forge, and the answer must be exactly "the thing Validate accepts
// without argument".
//
// Deliberately narrower than "a revision Validate accepts": an annotated tag also passes
// validation, because git resolves one to a fixed commit. The strict answer is the one a caller
// wants, because both callers are deciding whether to *show* a value as a pin — and a tag is a
// name somebody can move, so presenting one as "the commit this job runs" would be a screen
// making a promise the tag does not keep.
func IsCommitSHA(rev string) bool { return fullSHA.MatchString(rev) }

// IsDNSLabel reports whether s passes the lowercase DNS label rule Validate applies to names. Exported
// so a layer above can skip a value Validate already refuses, instead of refusing it a second time
// with a message about something else.
func IsDNSLabel(s string) bool { return dns1123.MatchString(s) }

// looksLikeBranch is a heuristic for the error message only — the accept condition
// is "full SHA or tag", and this just makes the rejection say something useful.
func looksLikeBranch(rev string) bool {
	if fullSHA.MatchString(rev) {
		return false
	}
	for _, common := range []string{"main", "master", "develop", "trunk", "HEAD"} {
		if strings.EqualFold(rev, common) {
			return true
		}
	}
	return strings.Contains(rev, "/") && !strings.HasPrefix(rev, "v")
}

// CheckBranchName reports why git would refuse this as a ref name, or "".
//
// The rules are git's own (`git check-ref-format`), narrowed to the ones a person actually
// trips over. It is checked here rather than left to the clone container for the reason every
// other save-time check exists: a name git refuses fails at *every* occurrence, hours or days
// after the typo, as a clone container exiting non-zero — and "fatal: couldn't find remote ref"
// is a sentence about the remote, which sends somebody to look at the wrong thing.
//
// Deliberately not checked: whether the branch exists. That is a question about the forge, it
// needs a credential krow must never read, and the answer would be stale the moment it was
// stored. A branch that does not exist yet is also a legitimate thing to save.
func CheckBranchName(ref string) string {
	switch {
	case ref == "":
		return "required: name the branch to follow"
	case strings.HasPrefix(ref, "-"):
		return "a branch name cannot start with '-': git would read it as an option"
	case strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/"):
		return "a branch name cannot start or end with '/'"
	case strings.Contains(ref, "//"):
		return "a branch name cannot contain '//'"
	case strings.Contains(ref, ".."):
		return "a branch name cannot contain '..'"
	case strings.Contains(ref, "@{"):
		return "a branch name cannot contain '@{'"
	case ref == "@":
		return "'@' on its own is not a branch name"
	case strings.HasSuffix(ref, "."):
		return "a branch name cannot end with '.'"
	case strings.HasSuffix(ref, ".lock"):
		return "a branch name cannot end with '.lock'"
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f {
			return "a branch name cannot contain control characters"
		}
		if strings.ContainsRune(" ~^:?*[\\", r) {
			return fmt.Sprintf("a branch name cannot contain %q", string(r))
		}
	}
	return ""
}

func isHex(s string) bool {
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return s != ""
}

func slicesContain(haystack []string, needle string) bool {
	return slices.Contains(haystack, needle)
}

// valueFitsType reports whether a parameter value parses as its declared type. A string and a choice
// take anything here; a choice's options are checked where they are known.
func valueFitsType(t ParameterType, value string) bool {
	switch t {
	case ParameterTypeBool:
		_, err := strconv.ParseBool(strings.TrimSpace(value))
		return err == nil
	case ParameterTypeInt:
		_, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return err == nil
	}
	return true
}

// ValueFitsType is valueFitsType for the launch form, which validates what was typed for one run.
func ValueFitsType(t ParameterType, value string) bool { return valueFitsType(t, value) }

func typeNoun(t ParameterType) string {
	switch t {
	case ParameterTypeBool:
		return "boolean (true or false)"
	case ParameterTypeInt:
		return "whole number"
	}
	return string(t)
}
