package emit

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Ansible is the runtime krow borrows its vocabulary from, and it is the only one that exercises
// two paths nothing else touches: parameters as argv rather than as environment variables, and a
// package manager whose "packages" are collections.
//
// Both were declared in the model from the start — ParameterMapping.ArgTemplate says
// "ansible-playbook -e, and friends" — and until this file neither had a test. A declared
// capability with no test is a capability that works by coincidence.

// ansibleRuntime mirrors catalog/ansible-2.21.yaml closely enough to be meaningful, without
// reading the file: the catalog is data an operator can change, and a test that loaded it would
// fail for edits rather than for regressions.
func ansibleRuntime() model.RuntimeDescriptor {
	d := ansibleDescriptor()
	// What the catalog loader does to every descriptor it reads, and the reason it is here rather
	// than absent: InventoryArgs is shorthand for a contribution, the emitter reads only
	// contributions, and a fixture that skipped this step would be testing a descriptor no
	// instance can produce.
	d.Normalise()
	return d
}

func ansibleDescriptor() model.RuntimeDescriptor {
	return model.RuntimeDescriptor{
		APIVersion: "krow.dev/v1alpha1",
		Kind:       "Runtime",
		Metadata: model.RuntimeMetadata{
			Name: "ansible-2.21", DisplayName: "Ansible 2.21",
			Language: "ansible", Version: "2.21",
		},
		Spec: model.RuntimeSpec{
			Image:         model.ImageRef{Repository: "docker.io/alpine/ansible", Tag: "2.21.0", Digest: testDigest},
			WorkingDir:    "/workspace",
			CodeMountPath: "/krow/code",
			FileExtension: ".yml",
			Command:       []string{"ansible-playbook"},
			ArgsTemplate:  []string{"{{ .CodePath }}"},
			// The inventory carries the host keys as well as the host list, so this is a full
			// contribution rather than the InventoryArgs shorthand — mirroring the catalog file.
			// The four wirings that used to be four emitter changes. Mirrored from the catalog file
			// closely enough to be meaningful — the same rule as the rest of this fixture.
			Contributions: []model.Contribution{
				{
					Name: "inventory", When: model.ContributionInventory,
					Args: []string{"-i", "{{ .InventoryPath }}"},
				},
				{
					Name: "inventory-host-keys", When: model.ContributionInventoryKeys,
					Env: []model.EnvVar{{Name: "ANSIBLE_SSH_COMMON_ARGS",
						Value: "-o UserKnownHostsFile={{ .KnownHostsPath }} -o IdentitiesOnly=yes"}},
				},
				{
					Name: "machine-identity", When: model.ContributionCredential,
					CredentialType: model.CredentialSSH, Label: "Machine credential",
					Keys: []model.ContributionKey{
						{Key: "ssh-privatekey", As: model.ContributionKeyFile, Required: true,
							Args: []string{"--private-key={{ .CredentialFile }}"}},
						{Key: "username", As: model.ContributionKeyEnv, Required: true,
							EnvName: "ANSIBLE_REMOTE_USER"},
						{Key: "become-password", As: model.ContributionKeyFile,
							Env: []model.EnvVar{{Name: "ANSIBLE_BECOME_PASSWORD_FILE",
								Value: "{{ .CredentialFile }}"}}},
					},
				},
				{
					Name: "vault-password", When: model.ContributionCredential,
					CredentialType: model.CredentialVaultPassword, Label: "Vault password",
					Keys: []model.ContributionKey{
						{Key: model.VaultPasswordKey, As: model.ContributionKeyFile, Required: true,
							Args: []string{"--vault-password-file={{ .CredentialFile }}"}},
					},
				},
				{
					Name: "limit", When: model.ContributionOption, Type: model.ParameterTypeString,
					Label: "Limit", PromptOnLaunch: true, Args: []string{"--limit={{ .Value }}"},
				},
				{
					Name: "check", When: model.ContributionOption, Type: model.ParameterTypeBool,
					Label: "Check mode", PromptOnLaunch: true, Args: []string{"--check"},
				},
			},
			Env: []model.EnvVar{
				{Name: "HOME", Value: "/tmp"},
				{Name: "ANSIBLE_HOST_KEY_CHECKING", Value: "True"},
			},
			Parameters: model.ParameterMapping{
				Style:       model.ParameterStyleArgs,
				ArgTemplate: "--extra-vars={{ .JSON }}",
			},
			Dependencies: model.DependencySupport{
				Manager:        model.DependencyManagerGalaxy,
				Image:          model.ImageRef{Repository: "docker.io/alpine/ansible", Digest: testDigest},
				InstallCommand: []string{"ansible-galaxy", "collection", "install", "--force", "-p", "{{ .DepsDir }}"},
				TargetDir:      "/collections",
				InjectEnv:      []model.EnvVar{{Name: "ANSIBLE_COLLECTIONS_PATH", Value: "/collections"}},
			},
			Security: model.SecurityDefaults{WritableDirs: []string{"/tmp"}},
		},
	}
}

// ansiblePlaybook is a definition a user would author: a playbook from a repository, two extra
// vars, one collection, and an SSH credential projected as a file.
func ansiblePlaybook(in *port.BuildInput) {
	in.Definition.Name = "configure-fleet"
	in.Runtime = ansibleRuntime()
	in.Definition.Spec.Code = model.CodeSource{
		Kind: model.CodeSourceGit,
		Git: &model.GitSource{
			ProjectRef: "fleet-playbooks",
			URL:        "https://github.com/example/fleet-playbooks.git",
			Revision:   "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
			Entrypoint: "site.yml",
		},
	}
	in.Definition.Spec.Parameters = []model.ParameterSpec{
		{Name: "target_env", Type: model.ParameterTypeChoice, Default: "staging",
			Options: []string{"staging", "production"}},
		{Name: "serial", Type: model.ParameterTypeInt, Default: "2"},
	}
	in.Parameters = map[string]string{"target_env": "staging", "serial": "2"}
	in.Definition.Spec.Dependencies = model.DependencySpec{
		Manager:      model.DependencyManagerGalaxy,
		Requirements: []string{"community.general:==8.6.0", "ansible.posix:==1.5.4"},
	}
	in.Definition.Spec.SecretRefs = []model.SecretRef{
		{Name: "fleet-ssh", CredentialRef: "fleet-ssh", SecretName: "fleet-ssh", Key: "ssh-privatekey",
			Target: model.SecretTargetFile, MountPath: "/krow/secrets/id_ed25519"},
	}
	in.Definition.Spec.Args = []string{"--inventory=inventory/production.ini"}
	in.DepsImage = port.ResolvedImage{
		Reference: "docker.io/alpine/ansible@" + testDigest, Digest: testDigest, Source: "catalog",
	}
	in.MainImage = port.ResolvedImage{
		Reference: "docker.io/alpine/ansible@" + testDigest, Digest: testDigest, Source: "catalog",
	}
}

// TestParametersReachAnsibleAsExtraVars is the path ParameterStyleArgs exists for.
//
// Each parameter must be one argv element. `-e name=value` split across two tokens would work
// too, but `--extra-vars={"name": value}` as a single element is what makes it impossible for a value
// containing a space to become two arguments — the same reason nothing here builds a shell string.
// And JSON, so the int parameter arrives as a number: AWX passes survey answers typed, and a playbook
// migrated from it tests them as such.
func TestParametersReachAnsibleAsExtraVars(t *testing.T) {
	m := build(t, scenario{name: "ansible-playbook", mutate: ansiblePlaybook})
	main := mainContainerOf(t, m)

	if got := strings.Join(main.Command, " "); got != "ansible-playbook" {
		t.Errorf("command = %q, want ansible-playbook", got)
	}

	var extraVars []string
	for _, arg := range main.Args {
		if strings.HasPrefix(arg, "--extra-vars=") {
			extraVars = append(extraVars, arg)
		}
	}
	if len(extraVars) != 2 {
		t.Fatalf("expected one --extra-vars element per parameter, got %v (all args: %v)",
			extraVars, main.Args)
	}
	// Sorted by parameter name, so the same definition emits byte-identical argv every time —
	// which is what keeps the spec hash and the goldens meaningful.
	if extraVars[0] != `--extra-vars={"serial":2}` || extraVars[1] != `--extra-vars={"target_env":"staging"}` {
		t.Errorf("extra vars = %v, want them sorted by name, the int typed and the choice a string", extraVars)
	}

	// The playbook itself, from the runtime's argsTemplate, and the definition's own args last.
	if main.Args[0] != "/krow/code/site.yml" {
		t.Errorf("first arg = %q, want the playbook path from argsTemplate", main.Args[0])
	}
	if last := main.Args[len(main.Args)-1]; last != "--inventory=inventory/production.ini" {
		t.Errorf("last arg = %q, want the definition's own argument", last)
	}
}

// TestAnsibleParametersAreNotAlsoEnvironmentVariables: a runtime declares one style, and getting
// both would put survey values in the process environment of a job that never asked for them.
func TestAnsibleParametersAreNotAlsoEnvironmentVariables(t *testing.T) {
	m := build(t, scenario{name: "ansible-playbook", mutate: ansiblePlaybook})

	for _, cm := range m.ConfigMaps {
		for key := range cm.Data {
			if strings.Contains(key, "TARGET_ENV") || strings.Contains(key, "SERIAL") {
				t.Errorf("ConfigMap %s carries %q; an args-style runtime must not also get "+
					"parameters as environment variables", cm.Name, key)
			}
		}
	}
	main := mainContainerOf(t, m)
	for _, env := range main.Env {
		if strings.Contains(env.Name, "TARGET_ENV") {
			t.Errorf("container env carries %q", env.Name)
		}
	}
}

// TestGalaxyCollectionsInstallAsSeparateArgvElements: a version specifier joined into a string is
// how `community.general:==8.6.0` becomes a shell token. Same rule as pip.
func TestGalaxyCollectionsInstallAsSeparateArgvElements(t *testing.T) {
	m := build(t, scenario{name: "ansible-playbook", mutate: ansiblePlaybook})
	pod := podSpecOf(t, m)

	var deps *corev1.Container
	for i := range pod.InitContainers {
		if pod.InitContainers[i].Name == ContainerDeps {
			deps = &pod.InitContainers[i]
		}
	}
	if deps == nil {
		t.Fatal("no dependency init container was emitted for a galaxy definition")
	}

	if got := strings.Join(deps.Command, " "); got != "ansible-galaxy collection install --force -p /collections" {
		t.Errorf("install command = %q", got)
	}
	if len(deps.Args) != 2 ||
		deps.Args[0] != "community.general:==8.6.0" || deps.Args[1] != "ansible.posix:==1.5.4" {
		t.Errorf("requirements = %v, want one argv element each, unjoined", deps.Args)
	}

	// And the main container must be told where they went, or the playbook cannot import them.
	var found bool
	for _, env := range mainContainerOf(t, m).Env {
		if env.Name == "ANSIBLE_COLLECTIONS_PATH" && env.Value == "/collections" {
			found = true
		}
	}
	if !found {
		t.Error("the main container has no ANSIBLE_COLLECTIONS_PATH, so installed collections " +
			"would be invisible to the playbook")
	}
}

// TestAnsibleKeepsTheSameGuaranteesAsEveryOtherRuntime: a new runtime must not be a way around
// the properties the emitter fixes for everything it produces.
func TestAnsibleKeepsTheSameGuaranteesAsEveryOtherRuntime(t *testing.T) {
	m := build(t, scenario{name: "ansible-playbook", mutate: ansiblePlaybook})
	pod := podSpecOf(t, m)

	if pod.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restartPolicy = %q", pod.RestartPolicy)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("automountServiceAccountToken must be false")
	}
	for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
		sc := c.SecurityContext
		if sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
			t.Errorf("container %s does not have a read-only root filesystem", c.Name)
		}
		if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
			t.Errorf("container %s may run as root", c.Name)
		}
		if !strings.Contains(c.Image, "@sha256:") {
			t.Errorf("container %s image %q is not digest-pinned", c.Name, c.Image)
		}
	}
	if m.NetworkPolicy == nil {
		t.Error("no NetworkPolicy was emitted")
	}

	// Host key checking must survive into the pod: an Ansible run that trusts any host key is a
	// run that will happily configure whatever answered the DNS lookup.
	var checking string
	for _, env := range mainContainerOf(t, m).Env {
		if env.Name == "ANSIBLE_HOST_KEY_CHECKING" {
			checking = env.Value
		}
	}
	if checking != "True" {
		t.Errorf("ANSIBLE_HOST_KEY_CHECKING = %q, want True", checking)
	}
}

// mainContainerOf returns the emitted main container.
func mainContainerOf(t *testing.T, m port.Manifests) corev1.Container {
	t.Helper()
	pod := podSpecOf(t, m)
	for _, c := range pod.Containers {
		if c.Name == ContainerMain {
			return c
		}
	}
	t.Fatal("no main container was emitted")
	return corev1.Container{}
}
