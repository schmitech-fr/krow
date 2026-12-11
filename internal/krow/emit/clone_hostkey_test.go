package emit

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The forge's host key on the clone path.
//
// This is the second half of the change that took known_hosts off credentials. The first half moved
// a *play's* host keys to the inventory, which knows the addresses it connects to. A clone verifies
// a host key too, and the object that knows which host is the repository — so the file lives there,
// travels into the definition beside the URL it verifies, and reaches the pod as a ConfigMap.
//
// The ConfigMap is the part worth keeping. A host key is public by construction: every client is
// handed one on connect. Keeping it somewhere krow could never read back is what made a file keyed
// on the wrong host an unexplainable failure, twice, from a real cluster.

func sshCloneInput(t *testing.T, knownHosts string) port.BuildInput {
	t.Helper()
	in := buildInput()
	in.RunID = "abcd1234"
	in.Definition.Spec.Code = model.CodeSource{
		Kind: model.CodeSourceGit,
		Git: &model.GitSource{
			ProjectRef:        "playbooks",
			URL:               "ssh://git@git.example.int/ops/playbooks.git",
			Revision:          "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13",
			Entrypoint:        "site.yml",
			CredentialRef:     "forge-key",
			CredentialsSecret: "krow-cred-forge-key",
			KnownHosts:        knownHosts,
			Depth:             1,
		},
	}
	return in
}

const forgeHostKey = "git.example.int ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleForgeHostKey00001\n"

// TestAnSSHCloneWithNoHostKeyIsRefused.
//
// The clone runs with StrictHostKeyChecking=yes — `accept-new` was considered and refused when this
// code was written, because accepting an unverified key is how a clone silently trusts whatever
// answered the DNS lookup. So a repository with no host key is one whose every clone fails, and the
// emitter says so rather than shipping it.
//
// This is the second line. ProjectSpec.Validate refuses it on the form, where the fix is one button;
// the emitter refuses because it can be reached without the form — a Definition CR carrying a bare
// ssh URL, or a row stored before the field existed.
func TestAnSSHCloneWithNoHostKeyIsRefused(t *testing.T) {
	in := sshCloneInput(t, "")

	_, err := New("docker.io/alpine/git@"+testDigest).BuildOnDemand(t.Context(), in)
	if err == nil {
		t.Fatal("an ssh clone with no host key was emitted; every clone would fail verification " +
			"against a forge that is up, with nothing on any screen to explain it")
	}
	for _, want := range []string{"git.example.int", "ssh-keyscan", "Scan hosts"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q: %v", want, err)
		}
	}
}

// TestAnHTTPSCloneNeedsNoHostKey: TLS verifies the forge against its certificate and the system
// trust store, which the clone image carries. Requiring a host key there would refuse every
// repository on GitHub over https for no gain.
func TestAnHTTPSCloneNeedsNoHostKey(t *testing.T) {
	in := sshCloneInput(t, "")
	in.Definition.Spec.Code.Git.URL = "https://github.com/example/playbooks.git"

	m, err := New("docker.io/alpine/git@"+testDigest).BuildOnDemand(t.Context(), in)
	if err != nil {
		t.Fatalf("an https clone was refused for having no host key: %v", err)
	}
	for _, cm := range m.ConfigMaps {
		if strings.Contains(cm.Name, "forge-hostkeys") {
			t.Errorf("ConfigMap %s was emitted for an https clone, which verifies with TLS", cm.Name)
		}
	}
}

// TestTheForgeHostKeyReachesTheCloneAsAConfigMap asserts the three halves together, because each is
// useless without the others: a mounted file nothing reads, an ssh option pointing at nothing, or a
// clone that verifies against a file that is not there.
func TestTheForgeHostKeyReachesTheCloneAsAConfigMap(t *testing.T) {
	m, err := New("docker.io/alpine/git@"+testDigest).BuildOnDemand(t.Context(), sshCloneInput(t, forgeHostKey))
	if err != nil {
		t.Fatalf("build: %v", err)
	}

	// 1. A ConfigMap — not a Secret — carrying the file under the name ssh will open.
	var cm *port.ConfigMapObject
	for i := range m.ConfigMaps {
		if strings.Contains(m.ConfigMaps[i].Name, "forge-hostkeys") {
			cm = &m.ConfigMaps[i]
		}
	}
	if cm == nil {
		t.Fatalf("no forge host key ConfigMap was emitted.\nconfigmaps: %v", m.ConfigMaps)
	}
	if got := cm.Data[model.KnownHostsKey]; got != forgeHostKey {
		t.Errorf("known_hosts = %q, want the repository's value byte-for-byte", got)
	}
	if !cm.Immutable {
		t.Error("the ConfigMap is mutable; it is content-addressed, so mutation is meaningless")
	}

	// 2. The clone container mounts it read-only, from a directory of its own — separate from the
	// credential mount, because one is a Secret krow cannot read and the other is not.
	pod := m.Job.Spec.Template.Spec
	var clone *corev1.Container
	for i := range pod.InitContainers {
		if pod.InitContainers[i].Name == ContainerClone {
			clone = &pod.InitContainers[i]
		}
	}
	if clone == nil {
		t.Fatal("no clone init container")
	}
	var mounted bool
	for _, mnt := range clone.VolumeMounts {
		if mnt.MountPath == ForgeHostKeyMount {
			mounted = true
			if !mnt.ReadOnly {
				t.Error("the host key mount is writable")
			}
		}
	}
	if !mounted {
		t.Errorf("nothing is mounted at %s.\nmounts: %v", ForgeHostKeyMount, clone.VolumeMounts)
	}
	// Fed by the ConfigMap and by nothing else: a Secret source here would put the file back where
	// it cannot be read, which is the whole thing this change undoes.
	var fed bool
	for _, v := range pod.Volumes {
		if v.Name == volumeForgeHostKeys {
			if v.ConfigMap == nil || v.ConfigMap.Name != cm.Name {
				t.Errorf("volume %s is not fed by the emitted ConfigMap: %+v", v.Name, v.VolumeSource)
			}
			fed = true
		}
	}
	if !fed {
		t.Error("no volume for the forge host key")
	}

	// 3. ssh is pointed at it, and still refuses an unknown host.
	var cmd string
	for _, e := range clone.Env {
		if e.Name == "GIT_SSH_COMMAND" {
			cmd = e.Value
		}
	}
	if !strings.Contains(cmd, "UserKnownHostsFile="+ForgeHostKeyMount+"/"+model.KnownHostsKey) {
		t.Errorf("GIT_SSH_COMMAND = %q; it does not read the mounted host key", cmd)
	}
	if !strings.Contains(cmd, "StrictHostKeyChecking=yes") {
		t.Errorf("GIT_SSH_COMMAND = %q: anything but `yes` trusts whatever answered the lookup", cmd)
	}
}

// TestTheHostKeyConfigMapIsContentAddressed: two repositories with different keys produce different
// objects, and the same key twice produces the same one. Immutable objects cannot be updated, so a
// name that did not follow the content would make rotating a forge's host key unappliable.
func TestTheHostKeyConfigMapIsContentAddressed(t *testing.T) {
	name := func(knownHosts string) string {
		t.Helper()
		m, err := New("docker.io/alpine/git@"+testDigest).BuildOnDemand(t.Context(), sshCloneInput(t, knownHosts))
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		for _, cm := range m.ConfigMaps {
			if strings.Contains(cm.Name, "forge-hostkeys") {
				return cm.Name
			}
		}
		t.Fatal("no forge host key ConfigMap")
		return ""
	}
	if a, b := name(forgeHostKey), name(forgeHostKey); a != b {
		t.Errorf("the same host key produced %s and %s; the name must follow the content", a, b)
	}
	rotated := "git.example.int ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIRotatedForgeKey00002\n"
	if a, b := name(forgeHostKey), name(rotated); a == b {
		t.Errorf("a rotated host key reused the name %s, which is immutable and would be refused", a)
	}
}

// TestCloneHostIsWhatSshLooksUp pins the derivation, which is what makes a scanned entry correctly
// keyed by construction. Deriving it instead of asking for it is the whole mechanism: nobody types
// the host twice, so nobody can type it differently the second time.
func TestCloneHostIsWhatSshLooksUp(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"ssh://git@git.example.int/ops/playbooks.git", "git.example.int"},
		// A non-default port is part of the key, in ssh's bracket spelling. An entry keyed on the
		// bare name is looked up by nobody on such a host.
		{"ssh://git@git.example.int:2222/ops/playbooks.git", "[git.example.int]:2222"},
		{"git@github.com:example/playbooks.git", "github.com"},
		// https needs none: TLS verifies the forge against its certificate.
		{"https://github.com/example/playbooks.git", ""},
	} {
		if got := model.CloneHost(tc.url); got != tc.want {
			t.Errorf("CloneHost(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}
