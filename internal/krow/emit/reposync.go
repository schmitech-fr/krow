package emit

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/krow/model"
)

// The repository sync Job: AWX's project update, the Kubernetes way.
//
// A Job, run by Kubernetes, clones a library repository with the same clone container every git job
// uses, then runs krow's own image in `-repo-vars` mode over the checkout: it reads host_vars and
// group_vars and writes them into one ConfigMap (repovars.Publish). krow reads that ConfigMap and
// nothing else. The split is the point — krow never makes a request to a forge and never reads the
// clone credential, because the pod does both, as it does for every job.
//
// Two departures from every other pod this package emits, each the price of that split and each
// bounded:
//   - The pod has a ServiceAccount token. Writing the ConfigMap is its whole output, and the chart's
//     krow-repo-sync account may only create, get and patch ConfigMaps in the jobs namespace.
//   - Its main image is krow's own, the one the Deployment runs, passed by the chart rather than
//     chosen by an author: the collector is krow code, and a second image would be a second thing
//     to keep pinned.
//
// It is not on any job's path. Nothing a template runs reads the ConfigMap; switched off, every job
// still runs, and the screens only lose a view of the repository's variables.

// Labels on the sync Job and its pod. There is no definition-id label, so the archiving watcher —
// which keeps pods carrying one — leaves it out of the history.
const (
	LabelKind         = "krow.dev/kind"
	KindRepoSync      = "repo-sync"
	LabelProject      = "krow.dev/project"
	ContainerRepoVars = "repo-vars"
)

// RepoSync is what a sync Job is built from.
type RepoSync struct {
	Project model.Project
	// CredentialsSecret is the Secret the library resolved from the repository's credential, or ""
	// for a public https repository. Mounted by name; krow never reads it.
	CredentialsSecret string
	// Image is krow's own image, which runs the collector.
	Image string
	// ServiceAccount may write the repository's variables ConfigMap and nothing else.
	ServiceAccount string
	// InventoryPaths are the files of the repository that inventories take their hosts from
	// (model.InventorySource): the collector reads them beside host_vars and group_vars.
	InventoryPaths []string
	Now            time.Time
}

// RepoSyncCodeMount is where both containers of the sync Job see the checkout. Not model.CodeMountPath
// (/krow/code): in krow's own image /krow is the binary, a file, so the runtime cannot create a
// directory under it and the collector failed to start (runc: "openat2 /krow/code: not a directory").
// /work does not exist in either image; the runtime creates the mountpoint before it makes the root
// filesystem read-only, as it does for /krow/code in a runtime image.
const RepoSyncCodeMount = "/work/code"

// repoSyncUser is the uid both containers run as: distroless's nonroot, and a uid alpine/git runs fine
// as with HOME on the tmp volume.
const repoSyncUser int64 = 65532

// RepoSyncJob builds the sync Job for one repository.
//
// The clone takes the repository's revision as it is now — a branch is fetched at its tip — and the
// host keys from the repository's mirror ConfigMap (library.Mirror), so a sync needs no object of its
// own besides itself. It is deleted an hour after it finishes by Kubernetes (ttlSecondsAfterFinished),
// which is the only cleanup there is.
func (b *Builder) RepoSyncJob(s RepoSync) (*batchv1.Job, error) {
	p := s.Project
	switch {
	case s.Image == "":
		return nil, fmt.Errorf("sync repository %s: no image to run the collector in. Set --repo-sync-image "+
			"(chart: krow's own image, which it passes by default)", p.Name)
	case p.Spec.URL == "" || p.Spec.DefaultRevision == "":
		return nil, fmt.Errorf("sync repository %s: it needs a URL and a revision", p.Name)
	}
	if host := model.CloneHost(p.Spec.URL); host != "" && p.Spec.KnownHosts == "" {
		return nil, fmt.Errorf("sync repository %s: it clones from %s over ssh and carries no host key. "+
			"Open the repository and press Scan hosts", p.Name, host)
	}
	var hostKeys *corev1.ConfigMapVolumeSource
	if p.Spec.KnownHosts != "" {
		hostKeys = &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "krow-project-" + p.Name},
			Items:                []corev1.KeyToPath{{Key: "knownHosts", Path: model.KnownHostsKey}},
		}
	}
	mount := RepoSyncCodeMount
	clone, volumes := cloneContainer(b.gitImage(), cloneSpec{
		URL: p.Spec.URL, Revision: p.Spec.DefaultRevision, Depth: 1, Mount: mount,
		HostKeys: hostKeys, CredentialsSecret: s.CredentialsSecret,
	})
	volumes = append(volumes, corev1.Volume{
		Name: volumeTmp,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: quantity("64Mi")},
		},
	})

	collector := corev1.Container{
		Name:  ContainerRepoVars,
		Image: b.mirrored(s.Image),
		// Argv, never a shell: the URL and the revision are an author's text.
		Args: []string{
			"-repo-vars",
			"-repo-vars-dir=" + mount,
			"-repo-vars-namespace=" + p.Namespace,
			"-repo-vars-project=" + p.Name,
			"-repo-vars-url=" + p.Spec.URL,
			"-repo-vars-revision=" + p.Spec.DefaultRevision,
		},
		SecurityContext: containerSecurityContext(),
		VolumeMounts: []corev1.VolumeMount{
			{Name: volumeCode, MountPath: mount, ReadOnly: true},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("20m"),
				corev1.ResourceMemory: resource.MustParse("32Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		},
	}

	for _, path := range s.InventoryPaths {
		// One argument each, never joined: a path is an author's text, and argv keeps it one token.
		collector.Args = append(collector.Args, "-repo-vars-inventory="+path)
	}

	labels := map[string]string{
		LabelManagedBy: ManagedByValue,
		LabelKind:      KindRepoSync,
		LabelProject:   p.Name,
	}
	if p.Organisation != "" {
		labels[model.LabelOrganisation] = p.Organisation
	}
	uid := repoSyncUser
	return &batchv1.Job{
		TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      RepoSyncJobName(p.Name, s.Now),
			Namespace: p.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				AnnotationArgoCompare: "IgnoreExtraneous",
				"krow.dev/revision":   p.Spec.DefaultRevision,
				"krow.dev/repository": p.Spec.URL,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32(0)),
			ActiveDeadlineSeconds:   new(int64(600)),
			TTLSecondsAfterFinished: new(int32(3600)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: s.ServiceAccount,
					// The one emitted pod with a token: see the comment at the top of this file.
					AutomountServiceAccountToken: new(true),
					// The registry credential the jobs use: krow's own image may sit in the same private registry.
					ImagePullSecrets: b.pullSecretRefs(),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   new(true),
						RunAsUser:      &uid,
						RunAsGroup:     &uid,
						FSGroup:        &uid,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: []corev1.Container{clone},
					Containers:     []corev1.Container{collector},
					Volumes:        volumes,
				},
			},
		},
	}, nil
}

// RepoSyncJobName names one sync of project: the project, cut so the name stays a valid label value,
// and the second it was started, so two syncs never collide and the newest sorts last.
func RepoSyncJobName(project string, now time.Time) string {
	const prefix = "krow-repo-sync-"
	suffix := "-" + strconv.FormatInt(now.Unix(), 36)
	room := 63 - len(prefix) - len(suffix)
	if len(project) > room {
		project = strings.TrimRight(project[:room], "-.")
	}
	return prefix + project + suffix
}
