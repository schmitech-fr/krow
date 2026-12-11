package emit

import (
	"strings"
	"testing"
	"time"

	"krow/internal/krow/model"
)

func syncProject(url string) model.Project {
	p := model.Project{
		ObjectMeta: model.ObjectMeta{Name: "fleet-playbooks", Namespace: "krow-jobs", Organisation: "ops"},
		Spec:       model.ProjectSpec{URL: url, DefaultRefKind: model.GitRefBranch, DefaultRevision: "main"},
	}
	return p
}

// The sync Job clones the way a job does, then runs krow's collector with a token — and nothing it
// carries would make the archiving watcher take it for a run.
func TestTheRepoSyncJobClonesThenRunsTheCollector(t *testing.T) {
	p := syncProject("ssh://git@github.com/example/playbooks.git")
	p.Spec.KnownHosts = "github.com ssh-ed25519 AAAA\n"
	now := time.Unix(1_800_000_000, 0)
	job, err := New("").RepoSyncJob(RepoSync{
		Project: p, CredentialsSecret: "krow-cred-github", Image: "ghcr.io/schmitech-fr/krow:v0.3.3@sha256:abc",
		ServiceAccount: "krow-repo-sync", Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.Name != RepoSyncJobName(p.Name, now) || job.Namespace != "krow-jobs" {
		t.Errorf("job %s/%s", job.Namespace, job.Name)
	}
	pod := job.Spec.Template.Spec
	if _, ok := job.Spec.Template.Labels[LabelDefinitionID]; ok {
		t.Error("a sync pod carries a definition id: the watcher would archive it as a run")
	}
	if job.Spec.Template.Labels[LabelKind] != KindRepoSync || job.Spec.Template.Labels[model.LabelOrganisation] != "ops" {
		t.Errorf("labels = %v", job.Spec.Template.Labels)
	}
	if pod.ServiceAccountName != "krow-repo-sync" || pod.AutomountServiceAccountToken == nil || !*pod.AutomountServiceAccountToken {
		t.Error("the collector needs its token to write the ConfigMap")
	}
	if *job.Spec.BackoffLimit != 0 || job.Spec.TTLSecondsAfterFinished == nil {
		t.Error("a sync is tried once and cleaned up by Kubernetes")
	}
	if len(pod.InitContainers) != 1 || pod.InitContainers[0].Name != ContainerClone {
		t.Fatalf("init containers = %v", pod.InitContainers)
	}
	clone := pod.InitContainers[0]
	env := map[string]string{}
	for _, e := range clone.Env {
		env[e.Name] = e.Value
	}
	if env["KROW_GIT_URL"] != p.Spec.URL || env["KROW_GIT_REVISION"] != "main" {
		t.Errorf("clone env = %v", env)
	}
	if !strings.Contains(env["GIT_SSH_COMMAND"], "StrictHostKeyChecking=yes") {
		t.Error("the sync clone does not verify the host key")
	}
	var hostKeys, cred bool
	for _, v := range pod.Volumes {
		if v.ConfigMap != nil && v.ConfigMap.Name == "krow-project-fleet-playbooks" &&
			len(v.ConfigMap.Items) == 1 && v.ConfigMap.Items[0].Key == "knownHosts" {
			hostKeys = true
		}
		if v.Secret != nil && v.Secret.SecretName == "krow-cred-github" {
			cred = true
		}
	}
	if !hostKeys || !cred {
		t.Errorf("volumes: host keys from the repository mirror %v, credential %v", hostKeys, cred)
	}
	main := pod.Containers[0]
	if main.Image != "ghcr.io/schmitech-fr/krow:v0.3.3@sha256:abc" || main.Command != nil {
		t.Errorf("collector image %s command %v", main.Image, main.Command)
	}
	args := strings.Join(main.Args, " ")
	for _, want := range []string{"-repo-vars ", "-repo-vars-project=fleet-playbooks", "-repo-vars-revision=main",
		"-repo-vars-namespace=krow-jobs", "-repo-vars-url=" + p.Spec.URL} {
		if !strings.Contains(args+" ", want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
	if len(main.VolumeMounts) != 1 || !main.VolumeMounts[0].ReadOnly {
		t.Error("the collector reads the checkout read-only, and mounts nothing else")
	}
	for _, c := range append(pod.InitContainers, pod.Containers...) {
		if sc := c.SecurityContext; sc == nil || *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem {
			t.Errorf("container %s is laxer than every other emitted container", c.Name)
		}
	} // Both containers see the same checkout.
	if clone.VolumeMounts[0].MountPath != main.VolumeMounts[0].MountPath || main.VolumeMounts[0].Name != volumeCode {
		t.Errorf("clone writes %s, the collector reads %s", clone.VolumeMounts[0].MountPath, main.VolumeMounts[0].MountPath)
	}
}

// krowImageFiles are the paths that are regular files in krow's own image (see the Dockerfile). Nothing
// can be mounted at or under one: v0.3.3 mounted the checkout at /krow/code, /krow is the binary, and
// the collector never started.
var krowImageFiles = []string{"/krow"}

func TestNoRepoSyncMountSitsUnderAFileOfKrowsImage(t *testing.T) {
	job, err := New("").RepoSyncJob(RepoSync{
		Project: syncProject("https://github.com/x/y.git"), Image: "krow", ServiceAccount: "sa", Now: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range job.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			for _, f := range krowImageFiles {
				if m.MountPath == f || strings.HasPrefix(m.MountPath, f+"/") {
					t.Errorf("container %s mounts %s at %s, under the file %s of krow's image", c.Name, m.Name, m.MountPath, f)
				}
			}
		}
		for _, a := range c.Args {
			if strings.HasPrefix(a, "-repo-vars-dir=") && a != "-repo-vars-dir="+RepoSyncCodeMount {
				t.Errorf("collector reads %s, the checkout is at %s", a, RepoSyncCodeMount)
			}
		}
	}
}

func TestTheRepoSyncJobRefusesWhatCouldNotClone(t *testing.T) {
	b := New("")
	ok := RepoSync{Project: syncProject("https://github.com/x/y.git"), Image: "krow", ServiceAccount: "sa", Now: time.Now()}
	if _, err := b.RepoSyncJob(ok); err != nil {
		t.Fatalf("a public https repository: %v", err)
	}
	for name, s := range map[string]RepoSync{
		"no image":    {Project: ok.Project, ServiceAccount: "sa"},
		"no revision": {Project: syncProject("https://github.com/x/y.git"), Image: "krow"},
		"ssh, no key": {Project: syncProject("git@github.com:x/y.git"), Image: "krow"},
	} {
		if name == "no revision" {
			s.Project.Spec.DefaultRevision = ""
		}
		if _, err := b.RepoSyncJob(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestARepoSyncJobNameIsAValidLabel(t *testing.T) {
	n := RepoSyncJobName(strings.Repeat("a-very-long-repository-name", 4), time.Unix(1_800_000_000, 0))
	if len(n) > 63 || !strings.HasPrefix(n, "krow-repo-sync-a-very-long") {
		t.Errorf("%q (%d)", n, len(n))
	}
}

// Each inventory file a repository's inventories read is one argument of the collector, never joined.
func TestTheRepoSyncJobAsksForEveryInventoryFile(t *testing.T) {
	job, err := New("").RepoSyncJob(RepoSync{
		Project: syncProject("https://github.com/x/y.git"), Image: "krow", ServiceAccount: "sa", Now: time.Now(),
		InventoryPaths: []string{"inventory/inventory.ini", "inventory/docker hosts.yml"},
	})
	if err != nil {
		t.Fatal(err)
	}
	args := job.Spec.Template.Spec.Containers[0].Args
	want := map[string]bool{"-repo-vars-inventory=inventory/inventory.ini": false, "-repo-vars-inventory=inventory/docker hosts.yml": false}
	for _, a := range args {
		if _, ok := want[a]; ok {
			want[a] = true
		}
	}
	for a, seen := range want {
		if !seen {
			t.Errorf("args %v lack %q", args, a)
		}
	}
}
