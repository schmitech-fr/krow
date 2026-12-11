package model

import "slices"

import "strings"

// Contributions are how a runtime descriptor declares the *rest* of its command line.
//
// The rule in docs/DESIGN.md says: if the emitter would need to know which runtime it is rendering, a
// field is missing from the descriptor schema. `inventoryArgs` was that field, added for one
// runtime, and it worked. Then four more arrived at once — where an SSH key mounts, which variable
// carries the remote user, `--vault-password-file`, `--limit`/`--tags`/`--check` — and four more
// Ansible-shaped fields would have made the descriptor schema an Ansible schema that the other
// runtimes tolerate.
//
// So this is the generic shape, decided before the fourth field was written. A contribution is:
//
//	a name, a condition, and the argv elements plus environment variables it adds when that
//	condition holds.
//
// Three conditions cover everything the four cases needed:
//
//   - `inventory` — the definition declares a host list. `inventoryArgs` is desugared into exactly
//     this by the catalog loader, so it is now a special case of the mechanism rather than a
//     parallel one.
//   - `credential` — the definition binds a library credential of a declared type. The keys inside
//     it are wired one by one, because which keys a credential carries is known and each one is a
//     separate piece of wiring: a key that is absent contributes nothing, and a key the runtime
//     cannot work without refuses the binding by name.
//   - `option` — the author supplied a value, or the person launching did. This is AWX's
//     prompt-on-launch, and it falls out for every runtime rather than for Ansible alone.
//
// What a contribution deliberately cannot do: read a secret value, choose a mount path, or run a
// shell. Every path it produces is derived (see CredentialMountDir), every element is one argv
// element rendered on its own, and a value that lives inside a Secret reaches the process through
// `secretKeyRef` — never through krow.
type Contribution struct {
	// Name identifies the contribution. It is what a definition references — a binding names it,
	// an option value names it — so it is a stable key and not a label.
	Name string `json:"name"`

	// When is the condition. Closed set; see ContributionWhen.
	When ContributionWhen `json:"when"`

	// Label and Description are what the authoring form shows. They live in the descriptor for
	// the same reason the runtime's icon does: adding a runtime must be a YAML file, and a lookup
	// table in Go keyed by contribution name would be a second place that has to learn about
	// every one of them.
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`

	// Args are argv elements, one template each, appended in declaration order. Rendered with
	// TemplateVars — one element at a time, never joined and split, because an argument containing
	// a space has to survive as one argument.
	Args []string `json:"args,omitempty"`
	// Env are environment variables with templated values, added to the main container.
	//
	// Never a secret value: a template has nothing to interpolate one from. What goes here is a
	// *path* ("-o UserKnownHostsFile=/krow/credentials/…") or a constant.
	Env []EnvVar `json:"env,omitempty"`

	// CredentialType is which kind of credential fills this, when When is ContributionCredential.
	// The authoring form filters its picker to that type, so a database password cannot be offered
	// where an SSH identity is wanted.
	CredentialType CredentialType `json:"credentialType,omitempty"`
	// Keys is the per-key wiring, when When is ContributionCredential.
	Keys []ContributionKey `json:"keys,omitempty"`

	// Type is the widget, when When is ContributionOption. Reuses ParameterType so the launch form
	// and the authoring form render an option with the same code that renders a parameter.
	Type ParameterType `json:"type,omitempty"`
	// Options is the choice list, meaningful only for ParameterTypeChoice.
	Options []string `json:"options,omitempty"`
	// PromptOnLaunch allows the value to be asked for at launch instead of frozen in the
	// definition. This is the field AWX exposes on every job template and the one thing operating
	// Ansible is hardest without: "replay this play on those three hosts, in check mode".
	//
	// A value supplied at launch must not enter the spec hash — same rule as the inventory's
	// resolved addresses. See port.LaunchRequest.
	PromptOnLaunch bool `json:"promptOnLaunch,omitempty"`
}

// ContributionWhen is the closed set of conditions. Closed because each one is a branch in the
// emitter and a shape in the form, and a free-form condition would be a rule nothing implements.
type ContributionWhen string

const (
	// ContributionAlways renders unconditionally. It exists so a descriptor can express a flag
	// that is not negotiable without inventing a constant option nobody may change.
	ContributionAlways ContributionWhen = "always"
	// ContributionInventory renders when the definition declares an inventory. Declaring one of
	// these is also how a runtime says it takes a host list at all.
	ContributionInventory ContributionWhen = "inventory"
	// ContributionInventoryKeys renders when that inventory also carries host keys.
	//
	// A separate condition rather than a flag on the one above, because the two are separately true
	// and the difference is a failure mode. `-i <file>` is right whenever there is an inventory;
	// `-o UserKnownHostsFile=<file>` is right only when that file exists, and pointing ssh at a
	// path that is not there fails every host with "Host key verification failed" — the exact
	// failure the inventory object was created to end, arriving by a new route.
	//
	// Rendering the env var with an empty value is not the alternative it looks like: ssh reads
	// `UserKnownHostsFile=` as the empty path and verifies against nothing, which is the same
	// failure with a worse message. So the condition is real, and a descriptor states it.
	ContributionInventoryKeys ContributionWhen = "inventory-host-keys"
	// ContributionCredential renders when the definition binds a credential of CredentialType.
	ContributionCredential ContributionWhen = "credential"
	// ContributionOption renders when a value was supplied, by the author or at launch.
	ContributionOption ContributionWhen = "option"
)

// ContributionKey is one key inside a bound credential, and how it reaches the process.
//
// Per key rather than per credential because presence is per key. A machine credential always
// carries a private key and a username; it may or may not carry a become password. Wiring the
// credential as a whole would mean either mounting keys that are not there — a pod stuck in
// CreateContainerConfigError — or guessing, which is what the descriptor schema exists to avoid.
type ContributionKey struct {
	// Key is the Secret key, e.g. "ssh-privatekey".
	Key string `json:"key"`
	// As is how the value reaches the process: as a file, or as an environment variable.
	As ContributionKeyTarget `json:"as"`
	// Required refuses the binding when the credential does not declare this key, with a message
	// naming the credential. That refusal is the difference between a form error and a play that
	// fails against every host with "Host key verification failed" and no issue visible from the UI.
	Required bool `json:"required,omitempty"`
	// EnvName is the variable the value is projected into when As is ContributionKeyEnv. The
	// projection is a secretKeyRef: the kubelet resolves it and the value never passes through krow.
	EnvName string `json:"envName,omitempty"`

	// Args and Env render only when the credential declares this key. {{ .CredentialFile }} is this
	// key's path, {{ .CredentialDir }} the directory holding the contribution's files.
	Args []string `json:"args,omitempty"`
	Env  []EnvVar `json:"env,omitempty"`
}

// ContributionKeyTarget is file or env, and the distinction is not cosmetic.
//
// ssh refuses to read a private key from the environment and refuses a key file that is group- or
// world-readable, so an identity has to be a file with a restrictive mode. A username is the
// opposite: it is not a path, and writing it to a file only to have a config option read it back
// would be machinery for nothing.
type ContributionKeyTarget string

const (
	ContributionKeyFile ContributionKeyTarget = "file"
	ContributionKeyEnv  ContributionKeyTarget = "env"
)

// OptionValue is one option value frozen into a definition.
//
// In the spec, therefore in the spec hash, therefore in the emitted CronJob: a scheduled occurrence
// has nobody to prompt, so what is frozen at save time is what runs. A value supplied at launch
// overrides this one for that run alone and is recorded as a pod annotation — never stored, never
// hashed.
type OptionValue struct {
	Name string `json:"name"`
	// Value is always a string, like a parameter's: the destination is argv or an environment, and
	// neither has another type. A bool option carries "1" or "".
	Value string `json:"value,omitempty"`
}

// CredentialBinding attaches a library credential to a wiring the runtime declares.
//
// This is the answer to "the author must not choose a mount path". Before it existed, using a
// machine credential meant adding a SecretRef in file mode, inventing a MountPath, and then setting
// ANSIBLE_PRIVATE_KEY_FILE and ANSIBLE_REMOTE_USER by hand — four decisions the runtime already
// knows the answer to, each one a first-run authentication failure when guessed wrong. Here the
// author picks a credential and nothing else.
//
// SecretName and Keys are derived at save time by ui.LibraryResolver and are not submittable, which
// is the same rule that governs SecretRef.SecretName: the set of Secrets a job can mount is exactly
// the set krow wrote.
type CredentialBinding struct {
	// Contribution is the name of the runtime contribution this fills, e.g. "machine-identity".
	Contribution string `json:"contribution"`
	// CredentialRef is the library credential the author picked.
	CredentialRef string `json:"credentialRef"`

	// SecretName is the Secret behind that credential. Derived, never typed.
	SecretName string `json:"secretName,omitempty"`
	// Keys are the key names the credential declared, at save time.
	//
	// Copied into the spec rather than read from the library at emit time, for the reason every
	// other library value is copied: the spec stays self-contained and its hash stays meaningful,
	// and adding a key to a credential does not silently change what an existing job mounts. The
	// emitter is pure and cannot see the library, so this is also the only way it can know which
	// of a contribution's keys are actually present.
	Keys []string `json:"keys,omitempty"`
}

// HasKey reports whether the bound credential declared key.
func (b CredentialBinding) HasKey(key string) bool {
	return slices.Contains(b.Keys, key)
}

// OptionEnabled reports whether an option value means "render this contribution".
//
// One function so the form, the emitter and the launch prompt agree. A boolean is a flag that is
// either present or absent, and the encodings a form or a stored row can produce for "off" are
// several — absent, "", "0", "false" — so they are all spelled out here rather than in three places
// that would eventually disagree about "0".
func OptionEnabled(t ParameterType, value string) bool {
	value = strings.TrimSpace(value)
	if t != ParameterTypeBool {
		return value != ""
	}
	switch strings.ToLower(value) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// EffectiveOptions merges the definition's frozen option values with the ones supplied at launch.
//
// An override is accepted only for an option the runtime marks promptOnLaunch. That is the whole
// security content of prompt-on-launch: without the filter, a crafted POST could set any option on
// any run, and the interesting one to set is the one that decides which hosts a play touches.
//
// Silently ignored rather than rejected here, because this is the last layer and it has no way to
// report a field error. ui.LaunchOptions refuses the same override with a message; this makes the
// refusal true even for a caller that skipped it.
func EffectiveOptions(spec DefinitionSpec, rt RuntimeSpec, launch map[string]string) map[string]string {
	out := make(map[string]string, len(spec.Options)+len(launch))
	for _, o := range spec.Options {
		out[o.Name] = o.Value
	}
	for name, value := range launch {
		c, ok := rt.Contribution(name)
		if !ok || c.When != ContributionOption || !c.PromptOnLaunch {
			continue
		}
		out[name] = value
	}
	// An option whose effective value does not render is dropped rather than carried as an empty
	// string: it keeps the pod annotation to what actually took effect, which is what the archive
	// is for.
	for name, value := range out {
		c, ok := rt.Contribution(name)
		if !ok || !OptionEnabled(c.Type, value) {
			delete(out, name)
		}
	}
	return out
}

// Contribution returns the descriptor's contribution under name, and whether it exists.
func (s RuntimeSpec) Contribution(name string) (Contribution, bool) {
	for _, c := range s.Contributions {
		if c.Name == name {
			return c, true
		}
	}
	return Contribution{}, false
}

// InventoryContribution returns the contribution that renders when an inventory is declared.
//
// Declaring one is how a runtime says it takes a host list; a definition carrying an inventory on a
// runtime without one is refused at authoring. python has no flag to pass a host list to, and
// mounting one silently would be configuration that does nothing.
func (s RuntimeSpec) InventoryContribution() (Contribution, bool) {
	for _, c := range s.Contributions {
		if c.When == ContributionInventory {
			return c, true
		}
	}
	return Contribution{}, false
}

// VerifiesHostKeys reports whether this runtime checks the host keys of the machines it connects to.
//
// Declared, not assumed: a runtime says so by carrying a `when: inventory-host-keys` contribution,
// which is the thing that puts a UserKnownHostsFile in front of ssh. Asked by the authoring layer so
// an inventory with no host keys is refused *for the runtimes that would fail on it* and nowhere
// else — refusing it everywhere would be inventing a rule on behalf of a runtime that never checks.
func (s RuntimeSpec) VerifiesHostKeys() bool {
	for _, c := range s.Contributions {
		if c.When == ContributionInventoryKeys {
			return true
		}
	}
	return false
}

// SupportsInventory is the question the authoring form asks. Named rather than inlined because the
// form, the emitter's check and the save-time validation all have to be asking the same thing.
func (s RuntimeSpec) SupportsInventory() bool {
	_, ok := s.InventoryContribution()
	return ok
}

// CredentialContributions returns the credential wirings, in declaration order.
func (s RuntimeSpec) CredentialContributions() []Contribution {
	var out []Contribution
	for _, c := range s.Contributions {
		if c.When == ContributionCredential {
			out = append(out, c)
		}
	}
	return out
}

// OptionContributions returns the option contributions, in declaration order.
func (s RuntimeSpec) OptionContributions() []Contribution {
	var out []Contribution
	for _, c := range s.Contributions {
		if c.When == ContributionOption {
			out = append(out, c)
		}
	}
	return out
}
