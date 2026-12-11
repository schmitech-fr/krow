package model

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// This file holds the two things a user registers *before* authoring a job, so that
// authoring one is a matter of picking from lists rather than pasting URLs and
// secret names. They are AWX's Project and Credential, with AWX's subsystems left out.
//
// The rule that shapes both: a Project is configuration, a Credential is a pointer.
// Neither is on the critical path of an execution — by the time a job runs, whatever
// they contributed has been copied into the emitted manifest. Losing the entire
// library would not stop a single scheduled job.

// Project is a registered code source: a git repository, and optionally the
// credential needed to clone it.
//
// It exists so a developer picks "the ETL repo" instead of retyping a URL and
// remembering which Secret holds the deploy key — and since 2026-08-03 picking one
// is the *only* way to author a git-sourced job on the screen: there is no clone
// URL field, so a job cannot clone a repository nobody registered.
//
// It is still not an indirection the emitter resolves at run time. Choosing a
// project copies its values into the definition's spec, which keeps the spec
// self-contained and its hash meaningful. Since v0.3.2 krow re-copies them itself
// when the project changes, for every template that follows it (GitSource.Pinned
// false): a template tracks its repository, as in AWX, and pinning a commit is the
// per-template way out.
type Project struct {
	ObjectMeta `json:"metadata"`

	Spec ProjectSpec `json:"spec"`

	// HostKeysScannedAt is when the forge's host key was fetched, or nil for one pasted or never
	// scanned. Outside Spec for the same reason as an inventory's: Spec is what somebody declared
	// and is what reaches the ConfigMap, and this is a fact about how it got there.
	HostKeysScannedAt *time.Time `json:"hostKeysScannedAt,omitempty"`
}

// ProjectSpec is the non-secret half. All of it is safe to put in a ConfigMap, and
// that is exactly where the materialiser puts it.
type ProjectSpec struct {
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`

	// URL is the clone URL: https:// or ssh:// or scp-style.
	URL string `json:"url"`
	// DefaultRefKind says how DefaultRevision below is read, and it is the choice a person
	// makes on the repository screen: pin a commit, or follow a branch.
	//
	// Every template authored from this repository follows it unless it pins its own commit
	// (GitSource.Pinned): changing these two re-resolves those templates and re-applies their
	// CronJobs. Each still carries its own copy, so the emitter reads no library.
	DefaultRefKind GitRefKind `json:"defaultRefKind,omitempty"`
	// DefaultRevision is the commit or the branch, per DefaultRefKind.
	//
	// Leaving it blank means every job authored from this repository has to have its revision
	// typed by hand.
	DefaultRevision string `json:"defaultRevision,omitempty"`
	// DefaultPath and DefaultEntrypoint pre-fill the same way.
	DefaultPath       string `json:"defaultPath,omitempty"`
	DefaultEntrypoint string `json:"defaultEntrypoint,omitempty"`

	// CredentialRef names a Credential in the same library. Empty for a public
	// repository.
	CredentialRef string `json:"credentialRef,omitempty"`

	// KnownHosts is the forge's host key, for a clone over ssh. Empty and meaningless for an
	// https:// URL, which is verified by TLS against the certificate the forge presents.
	//
	// Here for the same reason the inventory's host keys are on the inventory: **the object that
	// knows the host carries the key for it**. A repository knows which forge it clones from; a
	// credential does not, which is why the file used to be pasted into one and keyed wrongly with
	// nothing able to say so. Public by construction — every client is handed a host key on
	// connect — so it lives in this ConfigMap-safe spec rather than in a Secret, and can therefore
	// be read back, shown, scanned and checked. See model.Inventory for the same reasoning at
	// length, and CloneHost for the string it has to be keyed on.
	//
	// Empty is a real and refused state for an ssh clone, not a permissive default: the clone runs
	// with StrictHostKeyChecking=yes, so no file means every clone fails. Validate says so.
	KnownHosts string `json:"knownHosts,omitempty"`
}

// maxLibraryTextBytes bounds what a library object *says about itself* — a display name, a
// description — on a repository and on an inventory alike.
//
// It is not about taste and it is not a UI concern. Both fields are mirrored into a ConfigMap, and
// the apiserver's own ceiling for one of those is 1 MiB — so without a bound here the first thing to
// complain is the apiserver, about the *object* rather than about the field, on a write that is
// best-effort and therefore **logged and swallowed**. The practical symptom is a repository whose
// cluster copy silently stops being updated, which is the same shape of failure the mirror's
// update-versus-patch bug already produced once for a month.
//
// One number for both fields rather than two, because the failure being prevented is identical and
// two numbers invite the question of why they differ. Generous next to any real use: a description
// is a sentence or two, and this is four thousand characters of one.
const maxLibraryTextBytes = 4 * 1024

// checkLibraryText adds the refusals for the two fields every library object carries.
//
// Shared by ProjectSpec.Validate and InventorySpec.Validate, so a cap added to one cannot be missing
// from the other — the drift this repository has recorded for every rule stated twice.
func checkLibraryText(v *ValidationError, displayName, description string) {
	if len(displayName) > maxLibraryTextBytes {
		v.add("displayName", "over %d KiB. It is a title for the lists, not a document",
			maxLibraryTextBytes/1024)
	}
	if len(description) > maxLibraryTextBytes {
		v.add("description", "over %d KiB. Anything this long belongs in the repository it "+
			"describes, not in the entry that points at it", maxLibraryTextBytes/1024)
	}
}

// CloneHost is the host an ssh clone connects to, or "" for a URL that needs no host key.
//
// The string this returns is exactly what ssh looks up in known_hosts, which is the whole point of
// deriving it rather than asking for it: an entry keyed on anything else is read by nobody, and
// that failure is invisible from the outside — it presents as "Host key verification failed"
// against a forge whose fingerprint is sitting in the file. The same trap as an inventory alias,
// one layer out.
//
// Empty for https, where there is no host key: TLS verifies the forge against its certificate and
// the system trust store, which the clone image already carries.
//
// The port is included when it is not 22, because that is how ssh keys such an entry —
// `[git.example.int]:2222`. Getting this wrong produces a file that looks right and matches nothing.
func CloneHost(raw string) string {
	switch {
	case strings.HasPrefix(raw, "https://"):
		return ""
	case strings.HasPrefix(raw, "ssh://"):
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return ""
		}
		if port := u.Port(); port != "" && port != "22" {
			return "[" + u.Hostname() + "]:" + port
		}
		return u.Hostname()
	case scpStyle.MatchString(raw):
		// user@host:path — the host is between the @ and the colon. scp-style has no port form,
		// which is why git has ssh:// at all.
		at := strings.Index(raw, "@")
		colon := strings.Index(raw[at:], ":")
		return raw[at+1 : at+colon]
	}
	return ""
}

// CredentialType is the closed set of credential shapes.
//
// Closed because each one implies which keys the Secret must carry, and a free-form
// type would mean the form could not tell the user what to fill in.
type CredentialType string

const (
	// CredentialGitToken is an HTTPS token — a PAT or deploy token.
	CredentialGitToken CredentialType = "git-token"
	// CredentialSSH is a private key: for cloning over ssh://, for logging in to a host, or for
	// both. Username and an optional become password beside it, nothing else.
	//
	// This used to be two types, `git-ssh` and `machine-ssh`, and the split was argued for at
	// length: a host identity needs a username where git over SSH always connects as `git`, only a
	// host identity has a become password, and one type per purpose let the repository picker
	// refuse a credential that could not clone. **Collapsed deliberately on 2026-08-10**, and the
	// reasoning that replaced it is shorter: the split was three differences between two things
	// that are one thing — an SSH private key — and it charged for them in the currency users
	// actually pay, which is registering the same physical key twice and picking the wrong one of
	// the two on the form. What is left of the old argument is a hint on `username` saying git
	// ignores it, which costs a sentence rather than a type.
	//
	// The third difference is the one that mattered and it has moved out entirely: verifying a
	// host key is now the inventory's job, not this credential's. See model.Inventory.
	CredentialSSH CredentialType = "ssh"
	// CredentialGeneric is anything else the job needs: a database password, an API
	// key. krow does not interpret it; it only projects it.
	CredentialGeneric CredentialType = "generic"
	// CredentialVaultPassword is the password that decrypts ansible-vault content — AWX's Vault
	// credential.
	//
	// A type of its own rather than a generic secret, for the reason every other type here is one:
	// the type is what lets the runtime wire it. A playbook repository with encrypted group_vars
	// does not "run badly" without --vault-password-file, it does not run, and a good half of real
	// playbook repositories have them. As a generic credential the author would have to invent a
	// mount path and set ANSIBLE_VAULT_PASSWORD_FILE by hand; as its own type the runtime's
	// descriptor knows both.
	//
	// Single-key deliberately. Multi-vault (`--vault-id label@file`) would put the label in the key
	// name and is a later change; shipping it first would mean a form field asking for a concept
	// most repositories do not use.
	CredentialVaultPassword CredentialType = "vault-password"
)

// VaultPasswordKey is the one key a vault credential carries. Named because the descriptor
// references it and the form pre-fills it, and a string spelled in two places is a string that
// drifts.
const VaultPasswordKey = "vault-password"

// KnownHostsKey is the file an SSH connection verifies host keys against.
//
// It used to be a key of a credential's Secret, and it was the wrong home for it — a host key is
// public by construction, so keeping it somewhere krow could never read back meant no screen could
// ever say a file was malformed or keyed on the wrong name, which is exactly how it failed twice.
// It is now a key of the inventory's **ConfigMap**: same file name, because that is what ssh's
// `UserKnownHostsFile` will point at, and one spelling shared by the inventory, the emitter and the
// runtime descriptor. See model.Inventory.
const KnownHostsKey = "known_hosts"

// LabelOrganisation marks which organisation an object krow wrote belongs to.
//
// It lives in model rather than in emit because three packages that must not import one another all
// write it: the emitter stamps it on every workload, secretwrite on every credential Secret, and
// library.Mirror on every project ConfigMap. One constant is what keeps those three from disagreeing
// about the spelling — a mirror labelled `krow.dev/org` and a CronJob labelled `krow.dev/organisation`
// would answer "what belongs to this team" with half the truth and no error anywhere.
//
// # What it is, and what it is not
//
// It answers ownership: `kubectl get all,secret,configmap -l krow.dev/organisation=platform` is the
// whole of one team's footprint, and it is what lets a screen say an object belongs to the caller's
// organisation before offering to delete it.
//
// **It is not an isolation boundary and nothing here should be written as though it were.** A label
// does not stop anybody with `kubectl` from touching the object; only RBAC and namespaces do that, and
// every object krow writes still lands in one jobs namespace shared by every organisation. Per-organisation
// namespaces are the change that would isolate, and they are not this. Saying so matters more than
// usual here, because a label that reads like a fence is exactly the "control that is sometimes
// theatre" this product refuses elsewhere — see the NetworkPolicy default.
const LabelOrganisation = "krow.dev/organisation"

// CredentialTypes is the closed set, in the order the form offers them.
//
// Mirrored as a SQL CHECK, so widening it means rebuilding the table — see
// schema/krow/0005_machine_credential.sql for what that costs and how to do it without
// cascade-deleting every credential's key list.
func CredentialTypes() []CredentialType {
	return []CredentialType{
		CredentialGitToken, CredentialSSH, CredentialVaultPassword, CredentialGeneric,
	}
}

// Credential is a *pointer to* material krow never reads.
//
// Like SecretRef, this type has no field capable of holding a value — the property
// that makes "krow never stores a secret" checkable rather than asserted. Keys lists
// the key *names* present in the Secret so the form can offer them; the values live
// only in the Kubernetes Secret, put there once by the API server and never read back.
//
// See docs/step0/README.md gray area 1 for what "never read back" costs and why the
// creation path is opt-in.
type Credential struct {
	ObjectMeta `json:"metadata"`

	Spec CredentialSpec `json:"spec"`
}

// CredentialSpec is metadata about a Secret, and nothing from inside it.
type CredentialSpec struct {
	DisplayName string         `json:"displayName,omitempty"`
	Description string         `json:"description,omitempty"`
	Type        CredentialType `json:"type"`

	// SecretName is the Kubernetes Secret holding the values. Always one krow created,
	// and always CredentialSecretName(the credential's name) — it is derived, never
	// supplied, so no request can point a credential at material krow did not write.
	SecretName string `json:"secretName"`
	// Keys are the key names present, never their values. They are the keys of the
	// values submitted when the credential was created.
	Keys []string `json:"keys,omitempty"`

	// HostPatterns used to record which hosts this credential's known_hosts vouched for, derived at
	// the boundary because krow could never read the value back. It is gone with the value: host
	// keys belong to the inventory now, where they sit in a ConfigMap that can simply be read. That
	// whole apparatus — derive the public facts at the one moment you can see them, then abstain
	// where you cannot be sure — was the right answer to a write-only value and the wrong question
	// to be asking. See model.Inventory.

	// Managed records that krow created the Secret. True for anything the product can
	// produce today; the field remains because rows written before that was required
	// can say otherwise, and a credential over material krow never wrote is worth
	// being able to see rather than silently treating as equivalent.
	Managed bool `json:"managed,omitempty"`
}

// CredentialField describes one value a credential type asks for.
//
// This is the single source of truth for "which values does this type have", and it exists because
// the form and the collector diverged once already: the form offered `passphrase` and
// `become-password` while the handler read only DefaultKeys, so both were typed by the user and
// silently dropped before the Secret was written. Deriving both sides from one list means they
// cannot disagree — and `TestTheFormAndTheCollectorAgree` fails the build if a future type adds a
// field to one and not the other.
//
// No value field, obviously. This describes the *shape* of the input; the values go straight to the
// API server through secretwrite and are never held here.
type CredentialField struct {
	// Key is the Secret key, and the form field name is "value." + Key.
	Key string
	// Label is what the form shows.
	Label string
	// Hint is the sentence under the field: what it is for, and what it costs to get wrong.
	Hint string
	// Required mirrors RequiredKeys, so the form can mark it and the user is not told after
	// submitting that something obvious was missing.
	Required bool
	// Multiline renders a textarea. True for a private key, which is the one value nobody types
	// and everybody pastes — into a single-line input it becomes an unreadable smear that hides
	// whether the BEGIN and END lines came along.
	Multiline bool
	// Plain renders a visible text input instead of a masked one.
	//
	// The zero value masks, and that ordering is the point: a key added to this table without a
	// thought is treated as confidential, so forgetting to classify one is safe. Only a field that
	// is *demonstrably* not a secret is marked, and today that is exactly one — a username.
	//
	// Masking a username was not a security measure, it was a copy-paste: every single-line field
	// rendered as type=password. The cost is real and one-sided. Nobody can check what they typed,
	// so a transposed character in a login name is discovered as "ssh connects as the wrong user"
	// hours later; the browser is invited to treat it as a password and offer to save it; and a
	// screen reader announces it as one. Against that there is nothing on the other side of the
	// ledger — a username is not confidential, and the account it names is usually printed in the
	// playbook that uses it.
	Plain bool
}

// credentialFieldSpecs is the per-key description, shared across types.
//
// Keyed by Secret key rather than by (type, key), because a key means the same thing wherever it
// appears: `username` is who to authenticate as, in a git credential and in a machine credential
// alike. A per-type table would let the same key be documented two different ways.
var credentialFieldSpecs = map[string]CredentialField{
	"username": {
		Key: "username", Label: "Username", Plain: true,
		// The "git ignores it" sentence is what is left of the old git-ssh / machine-ssh split:
		// one type now serves both purposes, so the one field whose meaning differed between them
		// says so here instead of costing a second type. See CredentialSSH.
		Hint: "For a git token, the account the token belongs to. For an SSH key, the login user on " +
			"the target host — without it, ssh connects as the container's own uid, which exists on " +
			"no host. Cloning over ssh:// ignores it, because git always connects as `git`.",
	},
	"password": {
		Key: "password", Label: "Token or password",
		Hint: "A personal access token or deploy token. Answered to git's credential helper from a " +
			"file, never placed in the environment where GIT_TRACE would print it.",
	},
	"ssh-privatekey": {
		Key: "ssh-privatekey", Label: "SSH private key", Multiline: true,
		Hint: "Paste the whole key, including the BEGIN and END lines. Projected as a file with " +
			"restrictive permissions: ssh will not read a key from an environment variable and " +
			"refuses one that is group- or world-readable.",
	},
	// No known_hosts entry, and its absence is the change of 2026-08-10. The field carried the
	// longest hint in this table — a warning that an entry has to be keyed on the address the play
	// connects to — because krow could never read the value back and so no screen could ever say it
	// was keyed wrongly. The inventory knows those addresses, so it produces the file instead of
	// warning somebody about it. A hint replaced by a mechanism is the good outcome.
	"vault-password": {
		Key: "vault-password", Label: "Vault password",
		Hint: "The password that decrypts ansible-vault content — the same string you would type at " +
			"the `--ask-vault-pass` prompt. Projected as a file and passed with " +
			"--vault-password-file; never placed in the environment, which is world-readable " +
			"inside the pod through /proc.",
	},
	"become-password": {
		Key: "become-password", Label: "Become password",
		Hint: "For sudo on the target host. A separate secret from the login password on any " +
			"properly configured host, which is why it is a separate field.",
	},
	"value": {
		Key: "value", Label: "Value",
		Hint: "Whatever the job needs at run time. krow does not interpret it; it only projects it.",
	},
}

// Valid reports whether t is one of the closed set.
//
// Used by the fragment handler to refuse a hand-made type name. Fail-closed is not needed here —
// there is nothing to leak — but an unknown value must not produce an empty form that looks like a
// credential type with no inputs.
func (t CredentialType) Valid() bool {
	return slices.Contains(CredentialTypes(), t)
}

// Fields returns the inputs this credential type asks for, required ones first.
//
// The order is deliberate: required fields at the top, so a form that is scrolled halfway is a form
// whose mandatory part has been seen. Everything else follows in the order the type declares it.
func (t CredentialType) Fields() []CredentialField {
	required := t.RequiredKeys()
	isRequired := func(k string) bool {
		return slices.Contains(required, k)
	}

	var out []CredentialField
	seen := map[string]bool{}
	add := func(key string) {
		if seen[key] {
			return
		}
		seen[key] = true
		spec, ok := credentialFieldSpecs[key]
		if !ok {
			// A key with no description is still offered, labelled by its own name. Better a
			// plain field than a silently missing one — and the fallback is visible enough that
			// somebody adds the description.
			spec = CredentialField{Key: key, Label: key}
		}
		spec.Required = isRequired(key)
		out = append(out, spec)
	}

	for _, k := range required {
		add(k)
	}
	for _, k := range t.DefaultKeys() {
		add(k)
	}
	for _, k := range t.OptionalKeys() {
		add(k)
	}
	return out
}

// FieldKeys is the set of keys a request may supply for this type.
//
// The allowlist the collector uses. An allowlist and never a scan of every `value.*` parameter,
// which is a security property rather than tidiness: reading arbitrary keys would let a crafted
// request put anything it liked into the Secret krow is about to create, including keys the
// credential's declared list will never mention — so nothing downstream would show them.
func (t CredentialType) FieldKeys() []string {
	fields := t.Fields()
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.Key)
	}
	return out
}

// CredentialSecretName is the name of the Secret backing a credential.
//
// Derived from the credential's name rather than chosen, which is what makes "krow only
// mounts Secrets it created" checkable: there is no input anywhere that reaches this, so
// the set of Secrets a credential can name is exactly the set krow writes. It also spares
// the user inventing a second name for one thing.
func CredentialSecretName(credential string) string { return "krow-cred-" + credential }

// DefaultKeys returns the key names a type conventionally uses. The form pre-fills
// them; nothing enforces them, because an existing Secret may use any names.
func (t CredentialType) DefaultKeys() []string {
	switch t {
	case CredentialGitToken:
		return []string{"username", "password"}
	case CredentialSSH:
		// username first, because it is the field people forget: an SSH key with no username is
		// a key Ansible will offer as whoever the container runs as, which is 65532 and never
		// what was meant. A clone over ssh:// ignores it, which the hint says.
		//
		// No known_hosts. Host verification still has to come from somewhere — the alternatives
		// are still trusting whatever answered the DNS lookup, or a key baked into an image
		// nobody rotates — and it now comes from the inventory, which is the only object that
		// knows the addresses the play will actually connect to.
		return []string{"username", "ssh-privatekey"}
	case CredentialVaultPassword:
		return []string{VaultPasswordKey}
	default:
		return []string{"value"}
	}
}

// OptionalKeys are the keys a type understands but does not require.
//
// Offered by the form as additional fields rather than hidden, because the alternative is a user
// discovering at the first run that a passphrase-protected key needs somewhere to put the
// passphrase. Empty for the types that have none.
func (t CredentialType) OptionalKeys() []string {
	switch t {
	case CredentialSSH:
		return []string{
			// Ansible's become password: sudo on the target host. Separate from the login
			// credential because they are separate secrets on a properly configured host. Wired
			// through ANSIBLE_BECOME_PASSWORD_FILE when the credential carries it.
			//
			// Optional and offered to every SSH credential now that there is one type, including
			// one registered to clone a repository, where it means nothing. That is the price of
			// the merge and it is the cheap direction: an ignorable field beats a second type.
			"become-password",
		}
	default:
		// `passphrase` used to be here, for both SSH types, and it was a field that was typed and
		// then discarded. Nothing could use it: ansible-playbook has no option to supply a key
		// passphrase, git's clone script sets GIT_SSH_COMMAND with no way to answer a prompt, and
		// OpenSSH reads one non-interactively only through ssh-agent or SSH_ASKPASS — neither of
		// which exists in a job pod. Its own hint admitted the problem ("the passphrase has to
		// travel with the key") and then travelling with the key turned out not to be enough.
		//
		// Removed rather than implemented, and rather than left in place. An SSH_ASKPASS helper
		// would mean krow generating an executable, mounting it into a read-only-root pod and
		// printing a secret to its stdout — a lot of machinery, in the one package that is meant
		// to have none, for a key that should not have a passphrase in the first place: a key used
		// by a batch job is a key no human types, so its protection is the Secret's RBAC and not a
		// second string stored beside it. CredentialType.Projection says so on the form, because a
		// field that is absent with no explanation is its own kind of dead end.
		return nil
	}
}

// Describe is the one-line explanation shown next to the type on the form.
func (t CredentialType) Describe() string {
	switch t {
	case CredentialGitToken:
		return "HTTPS username and token, for cloning a private repository"
	case CredentialSSH:
		return "An SSH private key: for logging in to a host, for cloning over ssh://, or both"
	case CredentialVaultPassword:
		return "The password that decrypts ansible-vault content in a playbook repository"
	case CredentialGeneric:
		return "Anything a job needs at run time: a password, an API key"
	default:
		return string(t)
	}
}

// Projection describes how a credential of this type reaches a job, for the form's (i).
//
// Worth stating on screen because it is the thing that surprises people: a machine credential is
// projected as *files*, not environment variables, since ssh refuses a private key it can read
// from the environment and requires one with 0600-ish permissions on disk.
func (t CredentialType) Projection() string {
	switch t {
	case CredentialSSH:
		return "Projected as files. ssh will not read a private key from an environment " +
			"variable, and it refuses a key file that is group- or world-readable — so krow " +
			"mounts these from a projected volume with restrictive modes. " +
			"The key must have no passphrase: a job pod has no ssh-agent and no terminal, so " +
			"nothing can answer the prompt. Generate a key for this purpose; what protects it " +
			"is the Secret's RBAC, not a second string stored next to it."
	case CredentialVaultPassword:
		return "Projected as a file and passed with --vault-password-file. Never as an " +
			"environment variable: every process in the pod can read another's environment " +
			"through /proc, and a vault password in `ps eww` output is a vault password in a log."
	case CredentialGitToken:
		return "Answered to git's credential helper from two files. Never placed in the " +
			"environment, where GIT_TRACE would print it."
	default:
		return "Projected as environment variables or as files, whichever the job asks for."
	}
}

// UsableForGit reports whether this credential can clone a repository. Used by the
// project form to filter the picker rather than let someone attach a database
// password to a git URL and find out at the first run.
//
// An SSH credential qualifies whatever it was registered for. It used to be two types precisely so
// this predicate could tell them apart, and the filtering that bought was worth less than the two
// pickers and the duplicate registrations it cost — a key is a key. What the predicate still does
// is the part that mattered: it keeps a database password and a vault password out of a picker
// that only ever wanted something that can authenticate to a git server.
func (t CredentialType) UsableForGit() bool {
	return t == CredentialGitToken || t == CredentialSSH
}

// UsableForHosts reports whether this credential can authenticate to a target machine.
//
// The counterpart to UsableForGit, and the reason both exist: a picker that offers every
// credential is a picker that produces definitions which fail at their first run. A git token is
// not on this side — it authenticates to a forge over HTTPS and means nothing to sshd.
func (t CredentialType) UsableForHosts() bool {
	return t == CredentialSSH
}

// Validate checks a project. Same one-pass, per-field shape as DefinitionSpec.
func (s *ProjectSpec) Validate() error {
	v := &ValidationError{Subject: "repository"}
	// The same checker a definition's clone URL goes through, and it has to be: since the repository
	// became the authoritative source of that URL, this is the door that decides what reaches a clone
	// container. It kept the pre-SEC-6 test — "contains an @" — for a month after the definition side was
	// fixed, which accepted `ext::sh -c 'anything' x@y`, and it accepted a URL carrying a token. See
	// model.CheckCloneURL.
	if s.URL == "" {
		v.add("url", "required")
	} else if problem := CheckCloneURL(s.URL); problem != "" {
		v.add("url", "%s", problem)
	}
	if !s.DefaultRefKind.Valid() {
		v.add("defaultRefKind", "%q is not a kind of reference: use %q or %q",
			string(s.DefaultRefKind), string(GitRefCommit), string(GitRefBranch))
	}
	// Checked only for a branch. A commit is not validated here and deliberately is not: this
	// field pre-fills a definition, and the definition's own Validate is where the pinning rules
	// are enforced — stating them twice is how the two spellings drift, which is the reasoning
	// CheckCloneURL's comment already sets out for the URL.
	if s.DefaultRefKind.FollowsBranch() && s.DefaultRevision != "" {
		if problem := CheckBranchName(s.DefaultRevision); problem != "" {
			v.add("defaultRevision", "%s", problem)
		}
	}
	if strings.HasPrefix(s.DefaultPath, "/") || strings.Contains(s.DefaultPath, "..") {
		v.add("defaultPath", "must be a relative path inside the repository")
	}
	if s.CredentialRef != "" && !dns1123.MatchString(s.CredentialRef) {
		v.add("credentialRef", "must be the name of a credential in the library")
	}
	checkLibraryText(v, s.DisplayName, s.Description)
	s.validateKnownHosts(v)
	return v.orNil()
}

// validateKnownHosts checks the forge's host key, and requires one for an ssh clone.
//
// Required rather than optional, and that is the decision worth recording. The clone container runs
// with StrictHostKeyChecking=yes — `accept-new` was considered and refused, because accepting an
// unverified key is how a clone silently trusts whatever answered the DNS lookup — so a repository
// with no host key is a repository whose every clone fails. Refusing at the form turns that into one
// sentence naming a button, instead of an init container failing at 3am against a forge that is up.
//
// The keying check is the one this could not do before the file was readable: it is not enough for
// the file to contain *a* host key, it has to contain one for the host in this URL. `ssh-keyscan
// github.com` pasted into a repository cloning from `git.example.int` is a file that is correct,
// complete, and read by nobody.
func (s *ProjectSpec) validateKnownHosts(v *ValidationError) {
	host := CloneHost(s.URL)
	if s.KnownHosts == "" {
		if host != "" {
			v.add("knownHosts", "required for a clone over ssh: the clone verifies the forge's host "+
				"key and fails against every repository without one. Press Scan hosts, or paste the "+
				"output of `ssh-keyscan %s`", host)
		}
		return
	}
	if host == "" {
		// Not an error. An https URL needs no host key, and refusing a file somebody pasted before
		// switching the URL to https would be refusing a save over a field that is merely unused.
		return
	}
	if len(s.KnownHosts) > maxKnownHostsBytes {
		v.add("knownHosts", "over %d KiB, which is more host keys than one forge can present",
			maxKnownHostsBytes/1024)
		return
	}
	if err := KnownHostsProblem([]byte(s.KnownHosts)); err != nil {
		v.add("knownHosts", "%s", err.Error())
		return
	}
	if missing, _ := HostsWithoutHostKey([]string{host}, KnownHostsPatterns([]byte(s.KnownHosts))); len(missing) > 0 {
		v.add("knownHosts", "has host keys, but none of them speaks for %s — which is the host this "+
			"clones from, so ssh would look up %s, find nothing, and fail. An entry has to be keyed "+
			"on the host in the URL", host, host)
	}
}

// Validate checks a credential's metadata. It cannot check the values, because it
// never sees them — which is the point.
func (s *CredentialSpec) Validate() error {
	v := &ValidationError{Subject: "credential"}
	switch s.Type {
	case CredentialGitToken, CredentialSSH, CredentialVaultPassword, CredentialGeneric:
	case "":
		v.add("type", "required")
	default:
		v.add("type", "unknown credential type %q", s.Type)
	}
	// Reported against `name`: SecretName is derived from it and no screen renders it, so its own
	// message was a second error for one mistake that nobody could act on. Kept rather than dropped
	// because it catches what the name check cannot — a valid 54-character name derives one over 63.
	if s.SecretName == "" {
		v.add("name", "required")
	} else if len(s.SecretName) > MaxObjectNameLength {
		v.add("name", "too long: krow derives the Secret name %q from it, and a Kubernetes object "+
			"name is at most %d characters — this one is %d",
			s.SecretName, MaxObjectNameLength, len(s.SecretName))
	}
	// Length only: the charset is the name's, checked by ValidateName, and checking it twice said one
	// mistake twice.
	if len(s.Keys) == 0 {
		v.add("keys", "at least one key is required, or nothing can be projected from this credential")
	}
	seen := map[string]bool{}
	for i, k := range s.Keys {
		field := fmt.Sprintf("keys[%d]", i)
		switch {
		case k == "":
			v.add(field, "empty")
		case !secretKeyName.MatchString(k):
			v.add(field, "%q is not a valid Secret key: letters, digits, '-', '_' and '.' only", k)
		case seen[k]:
			v.add(field, "duplicate key %q", k)
		}
		seen[k] = true
	}

	// The keys a Kubernetes Secret of this type is *required* to carry.
	//
	// Checked here rather than left to the apiserver because the apiserver's rejection
	// arrives from secretwrite, after the form has been submitted and the values typed
	// into it are gone — the user then retypes a whole credential to be told a key name
	// was missing. For an adopted Secret there is no apiserver check at all, and the
	// mistake surfaces at the first clone instead.
	for _, required := range s.Type.RequiredKeys() {
		if !seen[required] {
			v.add("keys",
				"a %s credential must carry the key %q: that is what the Kubernetes Secret type "+
					"%s requires, and git looks for it by that name",
				s.Type, required, secretTypeName(s.Type))
		}
	}
	return v.orNil()
}

// RequiredKeys is the closed set of keys a credential type cannot work without.
//
// A subset of DefaultKeys: known_hosts is conventional for SSH but optional (host
// verification can come from the image), while ssh-privatekey is the credential itself.
func (t CredentialType) RequiredKeys() []string {
	switch t {
	case CredentialGitToken:
		// kubernetes.io/basic-auth requires both, and git's credential helper needs both
		// to answer a challenge.
		return []string{"username", "password"}
	case CredentialSSH:
		// The key, because kubernetes.io/ssh-auth requires exactly that one.
		//
		// The username is *not* required, and that is the one place the merge cost something. It
		// was required of a machine credential, because without one the connection is attempted as
		// the container's own uid — 65532, which exists on no target host — and refusing it here
		// turned a first-run authentication failure into a form error naming the field. A key
		// registered to clone over ssh:// has no username to give, so requiring it of the merged
		// type would refuse a legitimate credential. The check moves to where the intent is known:
		// a runtime whose contribution binds this credential as a host identity asks for it.
		return []string{"ssh-privatekey"}
	case CredentialVaultPassword:
		// The credential *is* the password; there is nothing else it could carry.
		return []string{VaultPasswordKey}
	default:
		return nil
	}
}

// secretTypeName is the Kubernetes Secret type a credential type maps to, for error
// messages only. The authoritative mapping is secretwrite.SecretTypeFor; this repeats
// the two names that have required keys so a validation message can be specific
// without model importing corev1.
func secretTypeName(t CredentialType) string {
	switch t {
	case CredentialGitToken:
		return "kubernetes.io/basic-auth"
	case CredentialSSH:
		return "kubernetes.io/ssh-auth"
	default:
		return "Opaque"
	}
}

// SecretValues is the write-only payload of a credential creation.
//
// It exists as its own type, in this package, for one reason: to make the boundary
// visible. Nothing stores it, nothing logs it, nothing returns it, and the only
// consumer is the SecretWriter, which POSTs it to the API server and drops it. Grep
// for the type to find every place a secret value can be — there are two.
type SecretValues map[string][]byte

// Keys returns the key names, which are the only part of this that may be persisted.
func (v SecretValues) Keys() []string {
	out := make([]string, 0, len(v))
	for k := range v {
		out = append(out, k)
	}
	// Sorted: this list is stored with an ordinal and printed on two screens, and map order made the
	// same credential show a different order after every rotation. Same rule as the emitter's option
	// and binding lists.
	slices.Sort(out)
	return out
}
