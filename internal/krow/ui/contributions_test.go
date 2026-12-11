package ui

import (
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/krow/catalog"
	"krow/internal/krow/model"
)

// The authoring and launching half of READY_2_PROD §2, §3 and §4.
//
// The emitter's tests say what reaches the pod once a definition is correct. These say what happens
// when it is not, which is the half a user meets: a credential of the wrong kind, a credential
// missing the one key the runtime cannot work without, an option left over from a different runtime,
// and a launch request reaching for an option the descriptor never marked promptable.

const contributionCatalog = `
apiVersion: krow.dev/v1alpha1
kind: Runtime
metadata:
  name: ansible-2.21
spec:
  image:
    repository: docker.io/alpine/ansible
    digest: sha256:0000000000000000000000000000000000000000000000000000000000000001
  command: ["ansible-playbook"]
  codeMountPath: /krow/code
  argsTemplate: ["{{ .CodePath }}"]
  contributions:
    - name: inventory
      when: inventory
      args: ["-i", "{{ .InventoryPath }}"]
    - name: inventory-host-keys
      when: inventory-host-keys
      env:
        - name: ANSIBLE_SSH_COMMON_ARGS
          value: "-o UserKnownHostsFile={{ .KnownHostsPath }}"
    - name: machine-identity
      when: credential
      credentialType: ssh
      label: Machine credential
      keys:
        - key: ssh-privatekey
          as: file
          required: true
          args: ["--private-key={{ .CredentialFile }}"]
        - key: username
          as: env
          required: true
          envName: ANSIBLE_REMOTE_USER
    - name: vault-password
      when: credential
      credentialType: vault-password
      keys:
        - key: vault-password
          as: file
          required: true
          args: ["--vault-password-file={{ .CredentialFile }}"]
    - name: limit
      when: option
      type: string
      promptOnLaunch: true
      args: ["--limit={{ .Value }}"]
    - name: check
      when: option
      type: bool
      promptOnLaunch: true
      args: ["--check"]
    - name: forks
      when: option
      type: int
      args: ["--forks={{ .Value }}"]
`

// contributionServer is a Server with the descriptor above and a library holding one credential of
// each kind the descriptor asks for, plus one of the wrong kind.
func contributionServer(t *testing.T) (*Server, stubLibrary) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ansible.yaml"), []byte(contributionCatalog), 0o600); err != nil {
		t.Fatalf("write the test catalog: %v", err)
	}
	loader := catalog.NewLoader(dir)
	if _, err := loader.Reload(); err != nil {
		t.Fatalf("load the test catalog: %v", err)
	}

	lib := newStubLibrary()
	lib.addCredential("fleet-hosts", model.CredentialSSH, "krow-cred-fleet-hosts",
		"username", "ssh-privatekey")
	// A key with no username: the one required key a host identity can still be missing, now that
	// known_hosts is not a credential's business.
	lib.addCredential("bare-hosts", model.CredentialSSH, "krow-cred-bare-hosts",
		"ssh-privatekey")
	lib.addCredential("fleet-vault", model.CredentialVaultPassword, "krow-cred-fleet-vault",
		model.VaultPasswordKey)

	return &Server{
		Logger:           slog.New(slog.DiscardHandler),
		Catalog:          loader,
		DefaultNamespace: testNamespace,
	}, lib
}

func ansibleSpec() model.DefinitionSpec {
	sp := model.DefinitionSpec{
		Code: model.CodeSource{
			Kind:    model.CodeSourceSnippet,
			Snippet: &model.SnippetSource{Filename: "site.yml", Content: "- hosts: all\n"},
		},
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "ansible-2.21"},
	}
	sp.Defaults()
	return sp
}

// TestABindingOfTheWrongKindIsRefused: a picker that offers everything produces definitions that fail
// at their first run, so the type is checked at the form.
func TestABindingOfTheWrongKindIsRefused(t *testing.T) {
	s, lib := contributionServer(t)
	sp := ansibleSpec()
	sp.Credentials = []model.CredentialBinding{{
		Contribution:  "machine-identity",
		CredentialRef: "fleet-vault",
		SecretName:    "krow-cred-fleet-vault",
		Keys:          []string{model.VaultPasswordKey},
	}}

	errs := s.checkCredentialBindings(t.Context(), lib, sp, model.AllOrganisations())
	if len(errs) == 0 {
		t.Fatal("a vault password was accepted as a machine identity")
	}
	msg := errs[0].Message
	for _, want := range []string{"vault-password", "ssh"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal does not mention %q: %s", want, msg)
		}
	}
}

// TestAMissingRequiredKeyIsRefusedAtAuthoring is §2a seen from the form.
//
// The message has to carry the fix, because the fix is on another screen and is not obvious: a
// credential's values cannot be edited — krow never reads them back — so the answer is to register
// it again. The key it is about is the *username* now; known_hosts left the credential in 2026-08,
// and the missing-host-key case is checkInventoryCoverage's, on a file that can be read.
func TestAMissingRequiredKeyIsRefusedAtAuthoring(t *testing.T) {
	s, lib := contributionServer(t)
	sp := ansibleSpec()
	sp.Credentials = []model.CredentialBinding{{
		Contribution:  "machine-identity",
		CredentialRef: "bare-hosts",
		SecretName:    "krow-cred-bare-hosts",
		Keys:          []string{"ssh-privatekey"},
	}}

	errs := s.checkCredentialBindings(t.Context(), lib, sp, model.AllOrganisations())
	if len(errs) == 0 {
		t.Fatal("a host identity with no username was accepted; ssh would connect as the " +
			"container's own uid, which exists on no target host")
	}
	msg := errs[0].Message
	for _, want := range []string{"bare-hosts", "username"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal does not mention %q: %s", want, msg)
		}
	}
}

// The host key coverage tests, rewritten on 2026-08-10 when the file moved from a credential's
// Secret to an inventory's ConfigMap.
//
// They used to run against *patterns recorded at the boundary*, because krow could never read the
// value back — which forced a third answer, "cannot tell", on every credential registered before the
// recording existed. There is no third answer now: both files are readable, so the check either
// names the uncovered hosts or passes.

// TestAKnownHostsKeyedOnTheInventoryAliasIsRefused is the failure that started all of this.
//
// Reported twice from a real cluster: every fingerprint in the file is right and the play still
// fails against every host, because `ssh-keyscan edge-01` records the alias and ssh looks up
// whatever `ansible_host=` says. Note what this test can now assert that its predecessor could not —
// it reads the actual file, not a record of what the file was said to contain.
func TestAKnownHostsKeyedOnTheInventoryAliasIsRefused(t *testing.T) {
	inv := model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "edge-fleet"},
		Spec: model.InventorySpec{
			Content: "[edge]\nedge-01 ansible_host=10.42.7.11\nedge-02 ansible_host=10.42.7.12\n",
			KnownHosts: "edge-01 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample000000000000000000000001\n" +
				"edge-02 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample000000000000000000000002\n",
		},
	}
	err := checkInventoryCoverage(inv, true)
	if err == nil {
		t.Fatal("a known_hosts keyed on the inventory aliases was accepted; ssh looks up the " +
			"ansible_host addresses and would fail on every host")
	}
	for _, want := range []string{"10.42.7.11", "10.42.7.12", "Scan hosts"} {
		if !strings.Contains(err.Message, want) {
			t.Errorf("the refusal does not mention %q: %s", want, err.Message)
		}
	}
}

// TestAKnownHostsThatCoversTheInventoryIsAccepted.
func TestAKnownHostsThatCoversTheInventoryIsAccepted(t *testing.T) {
	inv := model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "edge-fleet"},
		Spec: model.InventorySpec{
			Content: "[edge]\nedge-01 ansible_host=10.42.7.11\nedge-02 ansible_host=10.42.7.12\n",
			KnownHosts: "10.42.7.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample000000000000000000000001\n" +
				"10.42.7.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample000000000000000000000002\n",
		},
	}
	if err := checkInventoryCoverage(inv, true); err != nil {
		t.Errorf("a correctly keyed known_hosts was refused: %s", err.Message)
	}
}

// TestAnInventoryWithNoHostKeysIsRefusedAndSaysWhichButtonToPress.
//
// The old code *abstained* here, because an empty pattern set meant "krow cannot tell" and refusing
// it would have broken every credential registered before the recording existed. Nothing is unknown
// any more: an inventory with no host keys has none, and a runtime that verifies them fails against
// every host. So it refuses, and names the control that fixes it.
func TestAnInventoryWithNoHostKeysIsRefusedAndSaysWhichButtonToPress(t *testing.T) {
	inv := model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "edge-fleet"},
		Spec:       model.InventorySpec{Content: "edge-01 ansible_host=10.42.7.11\n"},
	}
	err := checkInventoryCoverage(inv, true)
	if err == nil {
		t.Fatal("an inventory with no host keys was accepted for a runtime that verifies them")
	}
	if !strings.Contains(err.Message, "Scan hosts") {
		t.Errorf("the refusal does not name the control that fixes it: %s", err.Message)
	}
}

// TestARuntimeThatDoesNotVerifyHasNoCoverageToCheck: the condition is declared by the descriptor,
// not assumed. A runtime that checks no host keys is not failed for having none.
func TestARuntimeThatDoesNotVerifyHasNoCoverageToCheck(t *testing.T) {
	inv := model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "edge-fleet"},
		Spec:       model.InventorySpec{Content: "edge-01\n"},
	}
	if err := checkInventoryCoverage(inv, false); err != nil {
		t.Errorf("refused an inventory for a runtime that verifies nothing: %s", err.Message)
	}
}

// TestACompleteBindingIsAccepted: the negative tests above are worth nothing without this one.
func TestACompleteBindingIsAccepted(t *testing.T) {
	s, lib := contributionServer(t)
	sp := ansibleSpec()
	sp.Credentials = []model.CredentialBinding{
		{Contribution: "machine-identity", CredentialRef: "fleet-hosts",
			SecretName: "krow-cred-fleet-hosts",
			Keys:       []string{"username", "ssh-privatekey", "known_hosts"}},
		{Contribution: "vault-password", CredentialRef: "fleet-vault",
			SecretName: "krow-cred-fleet-vault", Keys: []string{model.VaultPasswordKey}},
	}
	if errs := s.checkCredentialBindings(t.Context(), lib, sp, model.AllOrganisations()); len(errs) > 0 {
		t.Fatalf("a correct pair of bindings was refused: %v", errs)
	}
	if err := sp.Validate(); err != nil {
		t.Fatalf("a correct pair of bindings does not validate: %v", err)
	}
}

// TestAnOptionFromAnotherRuntimeIsRefusedRatherThanDropped.
//
// Dropping it silently is the failure this exists to prevent: the author sets --limit, switches
// runtime, saves, and gets a play against the whole fleet with nothing on any screen to say why.
func TestAnOptionFromAnotherRuntimeIsRefusedRatherThanDropped(t *testing.T) {
	s, _ := contributionServer(t)
	sp := ansibleSpec()
	sp.Options = []model.OptionValue{{Name: "become", Value: "1"}}

	errs := s.checkOptions(sp)
	if len(errs) == 0 {
		t.Fatal("an option the runtime does not declare was accepted")
	}
	if !strings.Contains(errs[0].Message, "become") {
		t.Errorf("the refusal does not name the option: %s", errs[0].Message)
	}
}

// TestAnOptionValueIsCheckedAgainstItsDeclaredType.
func TestAnOptionValueIsCheckedAgainstItsDeclaredType(t *testing.T) {
	s, _ := contributionServer(t)
	sp := ansibleSpec()
	sp.Options = []model.OptionValue{{Name: "forks", Value: "lots"}}

	errs := s.checkOptions(sp)
	if len(errs) == 0 {
		t.Fatal(`forks="lots" was accepted; ansible-playbook would refuse it at startup`)
	}

	sp.Options = []model.OptionValue{{Name: "forks", Value: "20"}}
	if errs := s.checkOptions(sp); len(errs) > 0 {
		t.Fatalf(`forks="20" was refused: %v`, errs)
	}
}

// TestTheFormRoundTripsOptionsAndBindings: what is submitted is what is stored, in a deterministic
// order.
//
// The order matters more than it looks. Both lists are in the spec and therefore in the spec hash, so
// a map iteration order that varied would make an unchanged definition look edited on every save and
// re-emit its CronJob.
func TestTheFormRoundTripsOptionsAndBindings(t *testing.T) {
	v := url.Values{
		"name":                        {"patch-fleet"},
		"codeKind":                    {"snippet"},
		"runtimeKind":                 {"catalog"},
		"runtimeRef":                  {"ansible-2.21"},
		"option.limit":                {"edge-01"},
		"option.check":                {"1"},
		"option.forks":                {""},
		"credential.machine-identity": {"fleet-hosts"},
		"credential.vault-password":   {""},
	}
	f := DecodeForm(v, "/jobs", true, nil, LibraryOptions{})
	sp, verr := f.Spec()
	if verr != nil {
		t.Fatalf("form did not parse: %v", verr)
	}

	var got []string
	for _, o := range sp.Options {
		got = append(got, o.Name+"="+o.Value)
	}
	if want := "check=1,limit=edge-01"; strings.Join(got, ",") != want {
		t.Errorf("options = %v, want %s — sorted by name, and an empty value dropped", got, want)
	}
	if len(sp.Credentials) != 1 || sp.Credentials[0].Contribution != "machine-identity" {
		t.Fatalf("credentials = %+v, want only the one that was chosen", sp.Credentials)
	}
	// The Secret is the resolver's to fill in, and nothing else may. A form that could supply one
	// would be a form that can mount a Secret nobody registered.
	if sp.Credentials[0].SecretName != "" {
		t.Errorf("the form produced SecretName %q; only LibraryResolver may set it",
			sp.Credentials[0].SecretName)
	}

	// And back again: editing a stored definition must re-render what was saved.
	back := FormOf(model.Definition{Spec: sp}, nil, LibraryOptions{})
	if back.OptionValues["limit"] != "edge-01" || back.BindingValues["machine-identity"] != "fleet-hosts" {
		t.Errorf("the edit form lost values: options=%v bindings=%v",
			back.OptionValues, back.BindingValues)
	}
}

// TestTheResolverFillsABindingFromTheLibrary: the Secret and the key list are derived, and a
// reference that does not resolve carries neither.
func TestTheResolverFillsABindingFromTheLibrary(t *testing.T) {
	lib := newStubLibrary()
	lib.addCredential("fleet-hosts", model.CredentialSSH, "krow-cred-fleet-hosts",
		"username", "ssh-privatekey", "known_hosts")
	r := LibraryResolver{Library: lib, Namespace: testNamespace, Scope: model.AllOrganisations()}

	sp := ansibleSpec()
	sp.Credentials = []model.CredentialBinding{
		// A crafted request claiming both derived fields. Both must be overwritten.
		{Contribution: "machine-identity", CredentialRef: "fleet-hosts",
			SecretName: "kube-system-token", Keys: []string{"anything"}},
		{Contribution: "vault-password", CredentialRef: "does-not-exist"},
	}
	errs := r.Resolve(t.Context(), &sp)

	got := sp.Credentials[0]
	if got.SecretName != "krow-cred-fleet-hosts" {
		t.Errorf("SecretName = %q; the submitted value survived resolution", got.SecretName)
	}
	if strings.Join(got.Keys, ",") != "username,ssh-privatekey,known_hosts" {
		t.Errorf("keys = %v, want the credential's own list", got.Keys)
	}
	if missing := sp.Credentials[1]; missing.SecretName != "" || missing.Keys != nil {
		t.Errorf("an unresolved binding kept %+v; it must carry nothing", missing)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Message, "does-not-exist") {
		t.Errorf("errors = %v, want one naming the missing credential", errs)
	}
}

// TestOnlyPromptableOptionsMayBeOverriddenAtLaunch is the security content of prompt-on-launch.
//
// A run is the one thing a viewer-adjacent request can trigger, and the interesting option to tamper
// with is the one that decides which hosts a play touches. Two filters, tested here at both ends: the
// launch view offers only promptable options, and model.EffectiveOptions ignores an override for
// anything else even if the view is bypassed.
func TestOnlyPromptableOptionsMayBeOverriddenAtLaunch(t *testing.T) {
	s, _ := contributionServer(t)
	rt, _ := s.Catalog.Get("ansible-2.21")

	sp := ansibleSpec()
	sp.Options = []model.OptionValue{{Name: "forks", Value: "10"}, {Name: "limit", Value: "edge-01"}}
	d := model.Definition{ObjectMeta: model.ObjectMeta{Name: "patch-fleet"}, Spec: sp}

	l := NewLaunchView(d, rt.Spec.Contributions)
	var offered []string
	for _, o := range l.Options {
		offered = append(offered, o.Name)
	}
	if strings.Join(offered, ",") != "limit,check" {
		t.Errorf("the launch screen offers %v; forks is not promptOnLaunch and must not appear", offered)
	}
	// Pre-filled with what the definition carries, so somebody launching sees what it would do.
	if l.Options[0].Value != "edge-01" {
		t.Errorf("limit was offered as %q, want the definition's frozen value", l.Options[0].Value)
	}

	// The bottom filter, with the view bypassed entirely.
	effective := model.EffectiveOptions(sp, rt.Spec, map[string]string{
		"limit": "everything",
		"forks": "500",
	})
	if effective["limit"] != "everything" {
		t.Errorf("a promptable override was ignored: %v", effective)
	}
	if effective["forks"] != "10" {
		t.Errorf("forks = %q; a frozen option must not be overridable from a launch request",
			effective["forks"])
	}
}

// TestABoolOptionIsOffWhenAbsentFromTheSubmission.
//
// An unchecked checkbox is simply absent from a POST body. That is safe here — the field is named
// after the contribution rather than positioned in a table — and this is what says so.
func TestABoolOptionIsOffWhenAbsentFromTheSubmission(t *testing.T) {
	s, _ := contributionServer(t)
	rt, _ := s.Catalog.Get("ansible-2.21")
	sp := ansibleSpec()
	sp.Options = []model.OptionValue{{Name: "check", Value: "1"}}
	l := NewLaunchView(model.Definition{Spec: sp}, rt.Spec.Contributions)

	got, ok := l.LaunchOptions(url.Values{})
	if !ok {
		t.Fatal("an empty submission was rejected")
	}
	if got["check"] != "" {
		t.Errorf("check = %q for an absent checkbox, want off", got["check"])
	}
	if !model.OptionEnabled(model.ParameterTypeBool, "1") ||
		model.OptionEnabled(model.ParameterTypeBool, "false") {
		t.Error("OptionEnabled disagrees with the encodings a form and a stored row produce")
	}
}
