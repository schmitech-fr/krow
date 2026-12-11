package emit

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The tests READY_2_PROD asked for, plus the ones writing them turned up.
//
// The gap they close is a specific and instructive one: `machine_credential_test.go` guarded the
// *shape* of the credential — that the form and the collector agree on which fields exist — and
// nothing guarded its *arrival*. So the type could be registered, validated, and then fail at its
// first run with an authentication error nobody connected back to the form. A test on the form is not
// a test on the manifest.

// bindMachineCredential is the definition an author would produce: a playbook, an inventory, and one
// machine credential picked from the library.
func bindMachineCredential(keys ...string) func(*port.BuildInput) {
	if len(keys) == 0 {
		keys = []string{"username", "ssh-privatekey"}
	}
	return func(in *port.BuildInput) {
		ansiblePlaybook(in)
		in.Definition.Spec.SecretRefs = nil
		// The reference is in the spec; the file travels beside it, resolved by the applier. That
		// separation is the point: the emitter does no I/O, and an inventory's content must not
		// enter the spec hash — adding a host to a fleet would otherwise stamp every job that runs
		// against it with a hash matching no stored definition.
		in.Definition.Spec.InventoryRef = "edge-fleet"
		in.Inventory = &model.InventorySpec{
			Content:    "edge-01\n",
			KnownHosts: "edge-01 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGolden000000000000000000000001\n",
		}
		in.InventoryAddrs = []string{"10.42.7.11/32"}
		in.Definition.Spec.Credentials = []model.CredentialBinding{{
			Contribution:  "machine-identity",
			CredentialRef: "fleet-ssh",
			SecretName:    "krow-cred-fleet-ssh",
			Keys:          keys,
		}}
	}
}

// TestAMachineCredentialReachesThePod is the test §2 of READY_2_PROD names.
//
// Asserted by value rather than "the manifest mentions the credential somewhere": the four things
// below are each a separate failure with its own symptom, and a test that only checked one of them
// would have passed against the state this change replaced — where the credential reached nothing.
func TestAMachineCredentialReachesThePod(t *testing.T) {
	m := build(t, scenario{name: "machine-credential", mutate: bindMachineCredential()})
	main := mainContainerOf(t, m)
	dir := CredentialDir("machine-identity")

	// 1. The key is named in argv, at a path the author never chose.
	if !containsArg(main.Args, "--private-key="+dir+"/ssh-privatekey") {
		t.Errorf("argv does not point ansible at the private key.\nargv: %v", main.Args)
	}

	// 2. The login user arrives as a secretKeyRef — a pointer the kubelet resolves — and not as a
	// value. This is the one that has to stay true whatever else changes: krow reading a username out
	// of a Secret in order to put it in argv would break the guarantee the whole product stands on.
	user := envOf(main.Env, "ANSIBLE_REMOTE_USER")
	switch {
	case user == nil:
		t.Error("ANSIBLE_REMOTE_USER is not set, so ssh would connect as the container's own uid")
	case user.ValueFrom == nil || user.ValueFrom.SecretKeyRef == nil:
		t.Errorf("ANSIBLE_REMOTE_USER = %q as a literal value; it must be a secretKeyRef, or krow "+
			"has read something out of a Secret", user.Value)
	default:
		if got := user.ValueFrom.SecretKeyRef.Name; got != "krow-cred-fleet-ssh" {
			t.Errorf("ANSIBLE_REMOTE_USER reads Secret %q, want krow-cred-fleet-ssh", got)
		}
		if got := user.ValueFrom.SecretKeyRef.Key; got != "username" {
			t.Errorf("ANSIBLE_REMOTE_USER reads key %q, want username", got)
		}
	}

	// 3. The host keys are mounted and something points at them — from the *inventory* mount, not
	// from the credential's. §2a of READY_2_PROD asked for a UserKnownHostsFile at all, because the
	// descriptor sets ANSIBLE_HOST_KEY_CHECKING=True and nothing supplied one. Where it comes from
	// changed on 2026-08-10: a credential's value cannot be read back, so a file keyed on the wrong
	// name was invisible; the inventory knows the addresses a play connects to.
	common := envOf(main.Env, "ANSIBLE_SSH_COMMON_ARGS")
	if common == nil {
		t.Fatal("no ANSIBLE_SSH_COMMON_ARGS, so host key checking has nothing to check against")
	}
	if want := "UserKnownHostsFile=" + InventoryMountDir + "/known_hosts"; !strings.Contains(common.Value, want) {
		t.Errorf("ANSIBLE_SSH_COMMON_ARGS = %q, want %q", common.Value, want)
	}

	// 4. The files are there, mode 0400, one key per path — and only the keys that were wired.
	mount := mountOf(main.VolumeMounts, dir)
	if mount == nil {
		t.Fatalf("nothing is mounted at %s.\nmounts: %v", dir, main.VolumeMounts)
	}
	if !mount.ReadOnly {
		t.Error("the credential directory is writable; a job that can rewrite its own key is a job " +
			"whose next attempt runs with something else")
	}
	vol := volumeOf(m, mount.Name)
	if vol == nil || vol.Projected == nil {
		t.Fatalf("volume %s is not a projected volume", mount.Name)
	}
	if vol.Projected.DefaultMode == nil || *vol.Projected.DefaultMode != modeSecret {
		t.Errorf("mode = %v, want 0400 — ssh refuses a key file it can read as a group", vol.Projected.DefaultMode)
	}
	var projected []string
	for _, src := range vol.Projected.Sources {
		if src.Secret == nil {
			t.Fatalf("a non-Secret source in a credential volume: %+v", src)
		}
		for _, item := range src.Secret.Items {
			projected = append(projected, item.Key+"->"+item.Path)
		}
	}
	// No known_hosts here any more, and its absence is the assertion: the credential projects the
	// key it authenticates with and nothing else.
	want := []string{"ssh-privatekey->ssh-privatekey"}
	if strings.Join(projected, ",") != strings.Join(want, ",") {
		t.Errorf("projected %v, want %v — a Secret volume with no Items leaks every other key in it "+
			"into the job", projected, want)
	}
}

// TestAnAbsentOptionalKeyContributesNothing: a credential without a become password must not produce
// a variable pointing at a file that is not there.
//
// The failure it prevents is quiet. ANSIBLE_BECOME_PASSWORD_FILE naming a missing path makes ansible
// fail while reading its own configuration, before the first task, with a message about a file the
// author never mentioned.
func TestAnAbsentOptionalKeyContributesNothing(t *testing.T) {
	m := build(t, scenario{name: "no-become", mutate: bindMachineCredential()})
	main := mainContainerOf(t, m)

	if e := envOf(main.Env, "ANSIBLE_BECOME_PASSWORD_FILE"); e != nil {
		t.Errorf("ANSIBLE_BECOME_PASSWORD_FILE = %q for a credential with no become-password", e.Value)
	}

	with := build(t, scenario{name: "become", mutate: bindMachineCredential(
		"username", "ssh-privatekey", "become-password")})
	e := envOf(mainContainerOf(t, with).Env, "ANSIBLE_BECOME_PASSWORD_FILE")
	if e == nil {
		t.Fatal("a credential carrying become-password produced no ANSIBLE_BECOME_PASSWORD_FILE")
	}
	if want := CredentialDir("machine-identity") + "/become-password"; e.Value != want {
		t.Errorf("ANSIBLE_BECOME_PASSWORD_FILE = %q, want %q", e.Value, want)
	}
}

// TestAnUnscannedInventoryPointsSshAtNoFile is what replaced the old refusal.
//
// The emitter used to refuse a machine credential carrying no known_hosts, because host key
// checking was on and the file had to come from somewhere. The file comes from the inventory now,
// and an inventory that has never been scanned has none — so the descriptor must render **no**
// UserKnownHostsFile rather than one pointing at a path that does not exist. Both fail the play,
// and only one of them fails in a way anybody can act on: ssh reports a missing file as a
// configuration error, while an empty file reports every host as unverified.
//
// Where the operator is told is the screens: the inventory row says "no host keys", the picker
// label says it, and saving a definition against such an inventory reports it on the field.
func TestAnUnscannedInventoryPointsSshAtNoFile(t *testing.T) {
	in := buildInput()
	bindMachineCredential()(&in)
	in.Inventory = &model.InventorySpec{Content: "edge-01\n"} // scanned: never
	in.RunID = "abcd1234"

	m, err := New("docker.io/alpine/git@"+testDigest).BuildOnDemand(t.Context(), in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	main := m.Job.Spec.Template.Spec.Containers[0]
	if common := envOf(main.Env, "ANSIBLE_SSH_COMMON_ARGS"); common != nil &&
		strings.Contains(common.Value, "UserKnownHostsFile") {
		t.Errorf("ANSIBLE_SSH_COMMON_ARGS = %q: it names a host key file the ConfigMap does not "+
			"carry, which fails every host with a message about the wrong thing", common.Value)
	}
	// And the ConfigMap carries the host list alone, so nothing mounts a phantom second key.
	for _, cm := range m.ConfigMaps {
		if _, ok := cm.Data[model.KnownHostsKey]; ok {
			t.Errorf("ConfigMap %s carries a known_hosts for an inventory that has none", cm.Name)
		}
	}
}

// TestAVaultPasswordBecomesAFileAndAFlag is §3.
//
// Two properties, and the second matters more than it looks: the password must not be an environment
// variable. Every process in a pod can read another's environment through /proc, and a vault password
// in `ps eww` output is a vault password in whatever collects that output.
func TestAVaultPasswordBecomesAFileAndAFlag(t *testing.T) {
	m := build(t, scenario{name: "vault", mutate: func(in *port.BuildInput) {
		ansiblePlaybook(in)
		in.Definition.Spec.SecretRefs = nil
		in.Definition.Spec.Credentials = []model.CredentialBinding{{
			Contribution:  "vault-password",
			CredentialRef: "fleet-vault",
			SecretName:    "krow-cred-fleet-vault",
			Keys:          []string{model.VaultPasswordKey},
		}}
	}})
	main := mainContainerOf(t, m)
	path := CredentialDir("vault-password") + "/" + model.VaultPasswordKey

	if !containsArg(main.Args, "--vault-password-file="+path) {
		t.Errorf("no --vault-password-file in argv.\nargv: %v", main.Args)
	}
	for _, e := range main.Env {
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil &&
			e.ValueFrom.SecretKeyRef.Key == model.VaultPasswordKey {
			t.Errorf("the vault password is projected into %s. It must be a file: a pod's "+
				"environment is readable by every process in it", e.Name)
		}
	}
	if mountOf(main.VolumeMounts, CredentialDir("vault-password")) == nil {
		t.Errorf("the vault password is not mounted.\nmounts: %v", main.VolumeMounts)
	}
}

// TestOptionsReachArgvAndOnlyWhenSet is §4.
//
// A bool contributes its flag or nothing at all; a valued option renders its value. And an option
// that is off must leave *no* trace, because `--check` present-but-empty is not a thing and
// `--limit=` would restrict the play to nothing.
func TestOptionsReachArgvAndOnlyWhenSet(t *testing.T) {
	cases := []struct {
		name    string
		options map[string]string
		want    []string
		absent  []string
	}{
		{name: "both set", options: map[string]string{"check": "1", "limit": "edge-01,edge-02"},
			want: []string{"--check", "--limit=edge-01,edge-02"}},
		{name: "bool off", options: map[string]string{"check": "0"},
			absent: []string{"--check"}},
		{name: "value empty", options: map[string]string{"limit": ""},
			absent: []string{"--limit="}},
		{name: "nothing set", options: nil, absent: []string{"--check", "--limit="}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := build(t, scenario{name: "options", mutate: func(in *port.BuildInput) {
				ansiblePlaybook(in)
				in.Definition.Spec.SecretRefs = nil
				in.Options = tc.options
			}})
			args := mainContainerOf(t, m).Args
			for _, want := range tc.want {
				if !containsArg(args, want) {
					t.Errorf("argv is missing %q.\nargv: %v", want, args)
				}
			}
			for _, absent := range tc.absent {
				for _, a := range args {
					if strings.HasPrefix(a, absent) {
						t.Errorf("argv carries %q for an option that is not set.\nargv: %v", a, args)
					}
				}
			}
		})
	}
}

// TestALaunchOptionIsRecordedOnThePod: the archive has to be able to say what a run ran with.
//
// The watcher is independent and reads the pod alone — it does not consult krow's database and cannot
// resolve a ConfigMap that may already be gone. A run launched with --check against one host and one
// launched against the whole fleet are not the same event, and without this annotation the archive
// could not tell them apart.
func TestALaunchOptionIsRecordedOnThePod(t *testing.T) {
	m := build(t, scenario{name: "annotation", mutate: func(in *port.BuildInput) {
		ansiblePlaybook(in)
		in.Definition.Spec.SecretRefs = nil
		in.Options = map[string]string{"limit": "edge-01", "check": ""}
	}})
	got := m.CronJob.Spec.JobTemplate.Spec.Template.Annotations[AnnotationOptions]
	if !strings.Contains(got, `"limit":"edge-01"`) {
		t.Errorf("%s = %q, want the limit recorded", AnnotationOptions, got)
	}
	if strings.Contains(got, "check") {
		t.Errorf("%s = %q — an option that did not take effect must not be recorded as though it "+
			"had", AnnotationOptions, got)
	}
}

// TestAnOptionTheRuntimeDoesNotDeclareIsRefused: silence here would be a flag the author set and the
// job never received.
func TestAnOptionTheRuntimeDoesNotDeclareIsRefused(t *testing.T) {
	in := buildInput()
	ansiblePlaybook(&in)
	in.Definition.Spec.SecretRefs = nil
	in.Options = map[string]string{"become": "1"}
	in.RunID = "abcd1234"

	_, err := New("docker.io/alpine/git@"+testDigest).BuildOnDemand(t.Context(), in)
	if err == nil {
		t.Fatal("an option no contribution declares was accepted")
	}
	if !strings.Contains(err.Error(), "become") || !strings.Contains(err.Error(), "ansible-2.21") {
		t.Errorf("the refusal names neither the option nor the runtime: %v", err)
	}
}

// TestTheInventoryContributionIsTheDesugaredForm: one mechanism, not two.
//
// §9 of READY_2_PROD asked for inventoryArgs to *become* a special case rather than sit beside the
// general one. This is what makes that checkable: the same descriptor, read through the general
// accessor, produces the same flag in the same position.
func TestTheInventoryContributionIsTheDesugaredForm(t *testing.T) {
	// A descriptor that uses the shorthand. Ansible's own no longer does — it needs the host keys
	// beside the host list, which only the long form can express — so the sugar is tested on the
	// shape it exists for: a runtime that takes a file and nothing else.
	raw := ansibleDescriptor()
	raw.Spec.Contributions = nil
	raw.Spec.InventoryArgs = []string{"-i", "{{ .InventoryPath }}"}
	if _, ok := raw.Spec.InventoryContribution(); ok {
		t.Fatal("the fixture already declares an inventory contribution; the sugar is not being tested")
	}
	raw.Normalise()
	c, ok := raw.Spec.InventoryContribution()
	if !ok {
		t.Fatal("Normalise did not desugar inventoryArgs into a contribution")
	}
	if c.Name != model.InventoryContributionName {
		t.Errorf("contribution name = %q, want %q", c.Name, model.InventoryContributionName)
	}
	if strings.Join(c.Args, " ") != "-i {{ .InventoryPath }}" {
		t.Errorf("args = %v, want the declared inventoryArgs verbatim", c.Args)
	}
	// Idempotent: the loader is the only caller today, but a descriptor normalised twice must not
	// grow two -i flags.
	raw.Normalise()
	if n := len(raw.Spec.Contributions); n != 1 {
		t.Errorf("normalising twice produced %d contributions; it is meant to be idempotent", n)
	}
}

// ---------------------------------------------------------------------------

func containsArg(args []string, want string) bool {
	return slices.Contains(args, want)
}

func envOf(env []corev1.EnvVar, name string) *corev1.EnvVar {
	for i := range env {
		if env[i].Name == name {
			return &env[i]
		}
	}
	return nil
}

func mountOf(mounts []corev1.VolumeMount, path string) *corev1.VolumeMount {
	for i := range mounts {
		if mounts[i].MountPath == path {
			return &mounts[i]
		}
	}
	return nil
}

func volumeOf(m port.Manifests, name string) *corev1.VolumeSource {
	var pod *corev1.PodSpec
	switch {
	case m.Job != nil:
		pod = &m.Job.Spec.Template.Spec
	case m.CronJob != nil:
		pod = &m.CronJob.Spec.JobTemplate.Spec.Template.Spec
	default:
		return nil
	}
	for i := range pod.Volumes {
		if pod.Volumes[i].Name == name {
			return &pod.Volumes[i].VolumeSource
		}
	}
	return nil
}
