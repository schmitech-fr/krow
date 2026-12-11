package model_test

import (
	"slices"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The SSH credential: a private key, for logging in to a host or for cloning over ssh://.
//
// It was two types until 2026-08-10 — `git-ssh` and `machine-ssh` — and the tests below are what is
// left of that split after it was overruled. Two of the three differences it was built on turned out
// to be worth a sentence rather than a type; the third, host key verification, is not a property of
// a credential at all and now belongs to model.Inventory.
//
// Every test here guards a way this could quietly become useless rather than broken: a credential
// that registers, validates, and then fails at the first run with an authentication error nobody
// can trace back to the form.

// TestOneSSHTypeServesBothPickers records the merge, and what survived it.
//
// The old split let each picker refuse a key registered for the other purpose. That filtering is
// gone and deliberately: it was refusing a key that would in fact have worked, at the cost of
// registering the same physical key twice. What the predicates still do is the part that mattered —
// keeping a database password and a vault password out of a picker that wanted something able to
// authenticate.
func TestOneSSHTypeServesBothPickers(t *testing.T) {
	if !model.CredentialSSH.UsableForGit() {
		t.Error("an SSH key is not offered in the repository picker; one key now serves both")
	}
	if !model.CredentialSSH.UsableForHosts() {
		t.Error("an SSH key is not offered as a host identity")
	}
	// Nothing else may claim either capability. Stated as a sweep over the closed set so a new type
	// cannot inherit a capability by accident.
	for _, ct := range model.CredentialTypes() {
		switch ct {
		case model.CredentialGitToken:
			if ct.UsableForHosts() {
				t.Errorf("%s claims to be a host identity; it authenticates to a forge over "+
					"HTTPS and means nothing to sshd", ct)
			}
		case model.CredentialGeneric, model.CredentialVaultPassword:
			if ct.UsableForGit() || ct.UsableForHosts() {
				t.Errorf("%s claims a capability; it is projected and never interpreted", ct)
			}
		}
	}
}

// TestTheSSHTypeNoLongerRequiresAUsername is the one thing the merge cost, and where it went.
//
// A machine credential required one, for a good reason: without it ssh connects as whoever the
// container runs as — uid 65532, which exists on no target host. A key registered to clone over
// ssh:// has no username to give, so requiring it of the merged type would refuse a legitimate
// credential. The requirement moved to where the intent is known: the runtime contribution that
// binds this credential as a host identity marks the key required, and Ansible's descriptor does.
func TestTheSSHTypeNoLongerRequiresAUsername(t *testing.T) {
	required := model.CredentialSSH.RequiredKeys()
	if !slices.Contains(required, "ssh-privatekey") {
		t.Errorf("required keys = %v, want the private key: kubernetes.io/ssh-auth demands it", required)
	}
	if slices.Contains(required, "username") {
		t.Errorf("required keys = %v: requiring a username here refuses a clone credential, "+
			"which has none. The check belongs to the contribution that wants one.", required)
	}

	spec := model.CredentialSpec{
		Type:       model.CredentialSSH,
		SecretName: "krow-cred-prod-hosts",
		Keys:       []string{"ssh-privatekey"},
	}
	if err := spec.Validate(); err != nil {
		t.Errorf("an SSH credential with only a key was refused: %v", err)
	}
	spec.Keys = []string{"username", "ssh-privatekey"}
	if err := spec.Validate(); err != nil {
		t.Errorf("a complete SSH credential was refused: %v", err)
	}
}

// TestAnSSHCredentialCarriesNoKnownHosts is the removal this whole change turns on.
//
// A host key file on a credential put it in a Secret krow can never read back, so a file keyed on
// the wrong name failed against every host and no screen could say why. Twice, from a real cluster.
// The field is gone from every type; the file belongs to model.Inventory, which knows the addresses
// a play connects to and can be read.
func TestAnSSHCredentialCarriesNoKnownHosts(t *testing.T) {
	for _, ct := range model.CredentialTypes() {
		if slices.Contains(ct.FieldKeys(), model.KnownHostsKey) {
			t.Errorf("%s still offers a known_hosts field. Host keys belong to the inventory: "+
				"a credential's value cannot be read back, so a mistake in one is invisible.", ct)
		}
	}
}

// TestTheOptionalKeysAreTheOnesPeopleActuallyNeed.
//
// These are offered by the form as extra fields rather than hidden, because the alternative is a user
// discovering at the first run that a value the runtime wanted had nowhere to go. become-password is
// the one that survives that test: Ansible reads it from a file, and the machine-identity
// contribution wires it when the credential carries it.
//
// The test also guards the bug this list caused: the form collected only DefaultKeys, so both
// optional fields were filled in by the user and silently dropped before the Secret was written.
func TestTheOptionalKeysAreTheOnesPeopleActuallyNeed(t *testing.T) {
	optional := model.CredentialSSH.OptionalKeys()
	for _, want := range []string{"become-password"} {
		if !slices.Contains(optional, want) {
			t.Errorf("optional keys = %v, want it to include %q", optional, want)
		}
	}
	// No overlap with the defaults, or a key would be offered twice on the form and collected
	// twice into the same map entry.
	for _, o := range optional {
		if slices.Contains(model.CredentialSSH.DefaultKeys(), o) {
			t.Errorf("%q is both a default and an optional key", o)
		}
	}
	// Every offered key must be a legal Secret key, or the apiserver refuses the whole Secret
	// after the values have been typed and lost.
	spec := model.CredentialSpec{
		Type:       model.CredentialSSH,
		SecretName: "krow-cred-prod-hosts",
		Keys:       append(model.CredentialSSH.DefaultKeys(), optional...),
	}
	if err := spec.Validate(); err != nil {
		t.Errorf("the full key set for a machine credential does not validate: %v", err)
	}
}

// TestNeitherSSHTypeOffersAPassphrase is the removal of a field that was typed and discarded.
//
// It was offered on both SSH types with a hint admitting the difficulty ("the passphrase has to travel
// with the key or the key cannot be used") — and travelling with the key turned out not to be enough.
// ansible-playbook has no option to supply one; git's clone container sets GIT_SSH_COMMAND and has no
// way to answer a prompt; OpenSSH reads a passphrase non-interactively only through ssh-agent or
// SSH_ASKPASS, and a job pod has neither. So the value was collected, written into the Secret, and
// read by nothing.
//
// A dead field is worse than an absent one: it looks like support. This asserts the absence, and
// CredentialType.Projection is where the *reason* is stated — on the screen, where somebody looking
// for the field will be.
//
// Reopening this means implementing SSH_ASKPASS: a generated executable, mounted into a
// read-only-root pod, printing a secret to its stdout. That is a lot of machinery for a key that
// should not have a passphrase — a key used by a batch job is a key no human types, so what protects
// it is the Secret's RBAC.
func TestNeitherSSHTypeOffersAPassphrase(t *testing.T) {
	for _, kind := range []model.CredentialType{model.CredentialSSH, model.CredentialSSH} {
		for _, key := range kind.FieldKeys() {
			if key == "passphrase" {
				t.Errorf("%s offers a passphrase field. Nothing can use it: there is no ssh-agent "+
					"and no terminal in a job pod, so the value would be typed and discarded.", kind)
			}
		}
	}
}

// TestAVaultCredentialCarriesExactlyOneKey: the credential *is* the password.
//
// Worth asserting because the temptation is to make it generic and let the author name the key. That
// is exactly what makes a generic credential unusable here — the descriptor has to know the key name
// to build the --vault-password-file path, and a key the author chose is a key the runtime cannot
// predict.
func TestAVaultCredentialCarriesExactlyOneKey(t *testing.T) {
	got := model.CredentialVaultPassword.FieldKeys()
	if len(got) != 1 || got[0] != model.VaultPasswordKey {
		t.Errorf("fields = %v, want exactly [%s]", got, model.VaultPasswordKey)
	}
	if req := model.CredentialVaultPassword.RequiredKeys(); len(req) != 1 || req[0] != model.VaultPasswordKey {
		t.Errorf("required = %v, want exactly [%s] — a vault credential with no password is nothing",
			req, model.VaultPasswordKey)
	}
	// Not usable where an identity is wanted, and not usable for a clone. Both pickers filter on
	// these, and a picker that offered it would produce a definition failing at its first run.
	if model.CredentialVaultPassword.UsableForGit() || model.CredentialVaultPassword.UsableForHosts() {
		t.Error("a vault password is neither a clone credential nor a host identity")
	}
	spec := model.CredentialSpec{
		Type:       model.CredentialVaultPassword,
		SecretName: model.CredentialSecretName("fleet-vault"),
		Keys:       []string{model.VaultPasswordKey},
	}
	if err := spec.Validate(); err != nil {
		t.Errorf("a vault credential does not validate: %v", err)
	}
}

// TestTheSecretTypeMakesTheApiserverCheckTheKey.
//
// machine-ssh maps to kubernetes.io/ssh-auth, which requires ssh-privatekey — so a credential
// missing its key is refused by Kubernetes itself, not only by krow. The extra keys ride along:
// the Secret type constrains what must be present, not what may be.
func TestTheSecretTypeMakesTheApiserverCheckTheKey(t *testing.T) {
	// Reached through the validation message, which is the only place model names the type — the
	// authoritative mapping is secretwrite.SecretTypeFor and model deliberately cannot import it.
	spec := model.CredentialSpec{
		Type:       model.CredentialSSH,
		SecretName: "krow-cred-x",
		Keys:       []string{"username"}, // no key at all
	}
	err := spec.Validate()
	if err == nil {
		t.Fatal("a machine credential with no private key was accepted")
	}
	if !strings.Contains(err.Error(), "ssh-auth") {
		t.Errorf("the refusal should name the Kubernetes Secret type that requires the key, got: %v", err)
	}
}

// TestEveryCredentialTypeIsInTheClosedSet: the enum is mirrored as a SQL CHECK, so a type the set
// omits is a type the store refuses to persist — after the form accepted it and the values were
// typed. The list and the switch in Validate have to agree.
func TestEveryCredentialTypeIsInTheClosedSet(t *testing.T) {
	for _, ct := range model.CredentialTypes() {
		spec := model.CredentialSpec{
			Type: ct, SecretName: "krow-cred-x",
			Keys: append(ct.DefaultKeys(), ct.OptionalKeys()...),
		}
		if err := spec.Validate(); err != nil {
			t.Errorf("type %q is offered by CredentialTypes() and fails its own default keys: %v", ct, err)
		}
		if ct.Describe() == string(ct) {
			t.Errorf("type %q has no description; the form shows it in a picker", ct)
		}
		if ct.Projection() == "" {
			t.Errorf("type %q does not say how it reaches a job", ct)
		}
	}
	// An unknown type is refused rather than defaulted.
	spec := model.CredentialSpec{Type: "vault-approle", SecretName: "x", Keys: []string{"value"}}
	if err := spec.Validate(); err == nil {
		t.Error("an unknown credential type was accepted; the SQL CHECK would then refuse the row")
	}
}
