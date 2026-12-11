package emit

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Three code deliveries, one per CodeSourceKind, selected here.
//
// A factory rather than a switch inside the emitter, because each one contributes a
// different *kind* of thing — an object, an init container, or nothing — and the
// emitter should not know which. Adding a fourth source (an OCI artifact, a
// pre-populated PVC) is a new type here and one line below.
func (b *Builder) deliveryFor(kind model.CodeSourceKind) port.CodeDelivery {
	switch kind {
	case model.CodeSourceSnippet:
		return snippetDelivery{}
	case model.CodeSourceGit:
		// The clone image is configuration, so it is injected rather than looked up:
		// an air-gapped cluster mirrors it, and a package-level default would be a
		// value nobody can override without editing code.
		return gitDelivery{image: b.gitImage()}
	default:
		return inImageDelivery{}
	}
}

// snippetDelivery materialises pasted code as an immutable, content-addressed
// ConfigMap.
//
// Content-addressed and immutable together are what make an edit safe: changing the
// script produces a *new* ConfigMap and a new CronJob revision, so a running
// occurrence can never have its file swapped underneath it. Immutability also lets
// the kubelet skip the watch, which matters when hundreds of pods mount it.
type snippetDelivery struct{}

func (snippetDelivery) Plan(_ context.Context, in port.CodePlanInput) (port.CodePlan, error) {
	sn := in.Definition.Spec.Code.Snippet
	if sn == nil {
		return port.CodePlan{}, fmt.Errorf(
			"plan code for %s: kind is snippet but no snippet is set", in.Definition.Name)
	}
	if len(sn.Content) > model.MaxSnippetBytes {
		// Rejected at save time too. Checked again here because the emitter is also
		// reachable from a re-apply of a definition stored before the limit existed,
		// and a silently truncated script runs and does the wrong thing.
		return port.CodePlan{}, fmt.Errorf(
			"plan code for %s: snippet is %d bytes, over the %d-byte ConfigMap budget",
			in.Definition.Name, len(sn.Content), model.MaxSnippetBytes)
	}

	filename := sn.Filename
	if !strings.Contains(filename, ".") && in.Runtime.Spec.FileExtension != "" {
		filename += in.Runtime.Spec.FileExtension
	}
	// The definition's name is part of it, as it is of the params and inventory maps. Named by content
	// alone, two templates with the same snippet shared one object, labelled with whichever applied
	// last, and deleting that one pruned a map the other's CronJob still mounted (BUG-37).
	name := "krow-code-" + in.Definition.Name + "-" + model.ContentHash(filename+"\x00"+sn.Content)

	mount := codeMount(in.Runtime)
	return port.CodePlan{
		Objects: []port.ConfigMapObject{{
			Name:      name,
			Data:      map[string]string{filename: sn.Content},
			Immutable: true,
			Labels:    withName(in.Labels, "krow-code"),
		}},
		Volumes: []corev1.Volume{{
			Name: volumeCode,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: name},
					DefaultMode:          new(modeCode),
				},
			},
		}},
		VolumeMounts: []corev1.VolumeMount{{
			Name: volumeCode, MountPath: mount, ReadOnly: true,
		}},
		CodePath: mount + "/" + filename,
	}, nil
}

// gitDelivery clones a pinned revision in an init container.
//
// Two things are load-bearing and easy to get wrong. The revision is fetched by
// explicit ref rather than cloned-then-checked-out, so a moved branch cannot change
// what runs. And the URL and revision are passed as argv to `git`, never interpolated
// into a shell command — a repository named `; rm -rf /` is then just a repository
// that does not exist.
type gitDelivery struct {
	image string
}

func (d gitDelivery) Plan(_ context.Context, in port.CodePlanInput) (port.CodePlan, error) {
	g := in.Definition.Spec.Code.Git
	if g == nil {
		return port.CodePlan{}, fmt.Errorf(
			"plan code for %s: kind is git but no git source is set", in.Definition.Name)
	}
	// The revision this build checks out: the delivery's, when a trigger with followRef supplied one,
	// and otherwise the definition's own. Resolved here rather than by rewriting the spec, because the
	// spec is what the hash is taken from — see port.CodePlanInput.Revision.
	//
	// The definition still has to carry a pinned revision either way. An override does not excuse an
	// unpinned git source: the definition has to be launchable on its own, or a scheduled occurrence
	// and a Run-now would have nothing to check out.
	revision := g.Revision
	if in.Revision != "" {
		revision = in.Revision
	}
	if g.URL == "" || g.Revision == "" {
		return port.CodePlan{}, fmt.Errorf(
			"plan code for %s: a git source needs both a URL and a pinned revision",
			in.Definition.Name)
	}

	mount := codeMount(in.Runtime)
	// The forge's host key, for a clone over ssh.
	//
	// Refused rather than emitted when it is missing, and this is the second line of that check —
	// ui.ProjectSpec.Validate is the first, on the form where the fix is one button. The emitter
	// refuses because it can be reached without the form: a `Definition` CR carrying a bare ssh URL,
	// or a row stored before this field existed. The alternative is a clone container that fails at
	// 3am against a forge that is up, with "Host key verification failed" and nothing on any screen.
	//
	// `accept-new` is not the escape hatch it looks like. It was considered and refused when this
	// code was written: accepting an unverified key is how a clone silently trusts whatever answered
	// the DNS lookup, which is precisely what a host key exists to prevent.
	if host := model.CloneHost(g.URL); host != "" && g.KnownHosts == "" {
		return port.CodePlan{}, fmt.Errorf(
			"the repository clones from %s over ssh and carries no host key, so the clone would "+
				"fail verification against every commit. Open the repository and press Scan hosts, "+
				"or run `ssh-keyscan %s`", host, host)
	}
	var hostKeys *corev1.ConfigMapVolumeSource
	var objects []port.ConfigMapObject
	if g.KnownHosts != "" {
		// A ConfigMap and not a Secret key, which is the whole point of moving this off the
		// credential: a host key is public by construction, so keeping it where krow can read it
		// back is what lets a screen say it is keyed on the wrong host. Content-addressed and
		// immutable like every other object here.
		name := fmt.Sprintf("krow-forge-hostkeys-%s-%s",
			in.Definition.Name, model.ContentHash(g.KnownHosts)[:8])
		objects = append(objects, port.ConfigMapObject{
			Name:      name,
			Data:      map[string]string{model.KnownHostsKey: g.KnownHosts},
			Immutable: true,
			Labels:    in.Labels,
		})
		hostKeys = &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: name},
		}
	}
	container, volumes := cloneContainer(d.image, cloneSpec{
		URL: g.URL, Revision: revision, Depth: g.Depth, Mount: mount,
		HostKeys: hostKeys, CredentialsSecret: g.CredentialsSecret,
	})

	workDir := mount
	if g.Path != "" {
		workDir = mount + "/" + strings.Trim(g.Path, "/")
	}
	codePath := ""
	if g.Entrypoint != "" {
		codePath = workDir + "/" + strings.TrimPrefix(g.Entrypoint, "/")
	}

	return port.CodePlan{
		Objects:        objects,
		InitContainers: []corev1.Container{container},
		Volumes:        volumes,
		VolumeMounts: []corev1.VolumeMount{
			// Read-only in the main container: the job runs the code, it does not edit
			// it, and a writable checkout invites a job that mutates itself between
			// retries.
			{Name: volumeCode, MountPath: mount, ReadOnly: true},
		},
		CodePath:   codePath,
		WorkingDir: workDir,
	}, nil
}

// inImageDelivery contributes nothing: the code is already in the image.
//
// It exists so the emitter has no special case. A nil CodeDelivery would mean an
// `if` in the caller, and the caller having to know which sources produce objects is
// exactly the coupling the interface removes.
type inImageDelivery struct{}

func (inImageDelivery) Plan(_ context.Context, in port.CodePlanInput) (port.CodePlan, error) {
	if len(in.Definition.Spec.Command) == 0 && len(in.Runtime.Spec.Command) == 0 {
		return port.CodePlan{}, fmt.Errorf(
			"plan code for %s: the code is in the image but no command was given, so there is nothing to run",
			in.Definition.Name)
	}
	return port.CodePlan{}, nil
}

// GitCredentialMount is where the clone container finds its credential files. Exported
// because the credential form explains it to the user, and a path documented in one
// place and emitted from another is a path that drifts.
const GitCredentialMount = "/krow/git-credentials"

// ForgeHostKeyMount is where the clone container finds the forge's host key.
//
// A directory of its own rather than a file beside the credential, because the two have different
// origins and different rules: the credential is a Secret krow wrote and cannot read, and this is a
// ConfigMap krow wrote and *can*. Mounting them together would have made that difference invisible
// at exactly the place somebody debugging a failed clone is looking.
const ForgeHostKeyMount = "/krow/forge-hostkeys"

// gitCredentialHelper answers git's credential protocol from the two files a
// kubernetes.io/basic-auth Secret projects.
//
// Kept as a named constant rather than built inline so it appears once and can be read
// as a shell script rather than as string concatenation. It is a `git config` value, so
// the leading `!` makes git run it as a shell command; the `get` guard means the helper
// stays silent for `store` and `erase`, which git also calls and whose output ends up in
// GIT_TRACE.
const gitCredentialHelper = `!f() { ` +
	`test "$1" = get || exit 0; ` +
	`test -r ` + GitCredentialMount + `/username && ` +
	`echo "username=$(cat ` + GitCredentialMount + `/username)"; ` +
	`test -r ` + GitCredentialMount + `/password && ` +
	`echo "password=$(cat ` + GitCredentialMount + `/password)"; ` +
	`}; f`

// codeMount is where code lands, whatever its source. The runtime may move it; the
// default matches model.CodeMountPath, which Validate uses to refuse secret mounts
// that would shadow it.
func codeMount(rt model.RuntimeDescriptor) string {
	if rt.Spec.CodeMountPath != "" {
		return strings.TrimSuffix(rt.Spec.CodeMountPath, "/")
	}
	return model.CodeMountPath
}

// DefaultGitImage is the clone init container, pinned by digest like every other
// image krow emits. Resolved from docker.io/alpine/git:latest on 2026-07-25.
//
// alpine/git rather than a full toolchain image: it is small, it is maintained, and
// the clone container's only job is to fetch one commit and exit. Override it with
// Builder.GitImage for an air-gapped mirror.
const DefaultGitImage = "docker.io/alpine/git@sha256:2306e2b05ee0ef99f5d25b0779f645b24ae9f91ba187107503592fcdfe78da3a"

func (b *Builder) gitImage() string {
	// Mirrored either way, and the default is the case that matters. An operator who sets a mirror and
	// leaves this at its default would otherwise still pull *this* image from Docker Hub — the one image
	// every git-sourced job needs — which is exactly the quota they were getting away from. Mirroring
	// only the explicitly-set value would have made the flag work for eleven images out of twelve.
	if b.GitImage != "" {
		return b.mirrored(b.GitImage)
	}
	return b.mirrored(DefaultGitImage)
}

// cloneSpec is what the clone container needs: shared by a job's git delivery and by the repository
// sync Job, so the two clone a repository the same way — same script, same host-key rule, same
// credential handling.
type cloneSpec struct {
	URL, Revision string
	Depth         int32
	Mount         string
	// HostKeys is the ConfigMap holding the forge's known_hosts, nil when the URL is https.
	HostKeys          *corev1.ConfigMapVolumeSource
	CredentialsSecret string
}

// cloneContainer is the clone init container and the volumes it needs: the code emptyDir, and the
// host keys and the credential when there are any.
func cloneContainer(image string, c cloneSpec) (corev1.Container, []corev1.Volume) {
	mount := c.Mount
	depth := c.Depth
	if depth == 0 {
		depth = 1
	}

	// The clone runs as a sequence of git invocations rather than `git clone`, because
	// clone cannot fetch an arbitrary commit SHA — only a branch or tag. init + fetch
	// of the exact object is the only way to pin to a commit, and pinning is the whole
	// point.
	//
	// This is the one place the emitter produces a shell script, and it is written to
	// be safe under it: every user-supplied value arrives as an environment variable,
	// never as text spliced into the script. `set -eu` makes a failed fetch fail the
	// pod instead of running the previous checkout.
	script := strings.Join([]string{
		"set -eu",
		"git init --quiet .",
		`git remote add origin "$KROW_GIT_URL"`,
		`git fetch --quiet --depth "$KROW_GIT_DEPTH" origin "$KROW_GIT_REVISION"`,
		"git checkout --quiet FETCH_HEAD",
		`echo "checked out $KROW_GIT_REVISION"`,
		// What was *actually* checked out, for the archive. Identical to the line above when
		// the revision is a pinned SHA, and the whole answer when it is a branch — see
		// MarkerRevision for why the pod has to be the one to say.
		`echo "` + MarkerRevision + `$(git rev-parse HEAD)"`,
	}, "\n")

	env := []corev1.EnvVar{
		{Name: "KROW_GIT_URL", Value: c.URL},
		{Name: "KROW_GIT_REVISION", Value: c.Revision},
		{Name: "KROW_GIT_DEPTH", Value: fmt.Sprintf("%d", depth)},
		// The clone target is read-write for this container only; the main container
		// mounts the same volume read-only.
		{Name: "GIT_TERMINAL_PROMPT", Value: "0"},
		// Without this, a repository with submodules or an unexpected prompt hangs
		// until activeDeadlineSeconds fires — a five-second failure becomes an
		// hour-long one.
		{Name: "GIT_ASKPASS", Value: "/bin/true"},
		{Name: "HOME", Value: "/tmp"},
	}

	container := corev1.Container{
		Name:            ContainerClone,
		Image:           image,
		Command:         []string{"/bin/sh", "-c", script},
		WorkingDir:      mount,
		Env:             env,
		SecurityContext: containerSecurityContext(),
		VolumeMounts: []corev1.VolumeMount{
			{Name: volumeCode, MountPath: mount},
			{Name: volumeTmp, MountPath: "/tmp"},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("50m"),
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		},
	}

	// Configuration git reads before it will look at the repository at all. Assembled as a
	// list because GIT_CONFIG_* is indexed and there is more than one entry once a
	// credential is attached — writing GIT_CONFIG_COUNT twice would leave the apiserver to
	// pick a winner, and the loser would be silently absent.
	gitConfig := [][2]string{
		// Without this every git clone fails, on every real cluster, with
		//     fatal: detected dubious ownership in repository at '/krow/code'
		// The code volume is an emptyDir: the kubelet creates it owned by *root*, and
		// fsGroup sets the group and never the owner. So the worktree belongs to uid 0
		// while the container runs as 65532, and git's ownership check covers the worktree
		// and not only .git — which is why the message names the mount rather than .git.
		//
		// Declared rather than repaired: chowning the directory needs root, which the pod
		// deliberately is not, and `git config --global` needs HOME to stay writable, which
		// is one runtime descriptor away from not being true. safe.directory is honoured
		// only from protected scopes — system, global and command line — and GIT_CONFIG_* is
		// the command-line scope, so this is `git -c` without splicing a path into a script.
		{"safe.directory", mount},
	}

	if c.HostKeys != nil {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: volumeForgeHostKeys, MountPath: ForgeHostKeyMount, ReadOnly: true,
		})
	}

	if c.CredentialsSecret != "" {
		// A reference. The kubelet mounts it and git reads the file; the value never
		// passes through krow, and there is no code path here that could read it.
		//
		// Both shapes are configured because the container cannot know which one it got
		// and git ignores the one that does not apply: GIT_SSH_COMMAND is inert over
		// https, and the credential helper is never consulted over ssh.
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: volumeGitCredentials, MountPath: GitCredentialMount, ReadOnly: true,
		})
		container.Env = append(container.Env,
			// StrictHostKeyChecking, not StrictHostKeyModes — the latter is not an ssh
			// option at all, and ssh treats an unknown option as a fatal configuration
			// error, so every ssh:// clone failed with "Bad configuration option" before
			// it ever reached the host key it was meant to be checking.
			//
			// yes rather than accept-new: an SSH credential without a known_hosts entry
			// should fail loudly, because accepting an unverified host key is how a clone
			// silently trusts whatever answered the DNS lookup. The credential form
			// offers known_hosts for exactly this reason.
			corev1.EnvVar{Name: "GIT_SSH_COMMAND",
				Value: "ssh -i " + GitCredentialMount + "/ssh-privatekey" +
					" -o StrictHostKeyChecking=yes" +
					" -o UserKnownHostsFile=" + ForgeHostKeyMount + "/" + model.KnownHostsKey +
					" -o IdentitiesOnly=yes"},
		)
		// A kubernetes.io/basic-auth Secret carries `username` and `password` as two
		// separate keys, so there is no .git-credentials file to cat — the previous
		// helper read a path that a Secret of this type can never contain, and every
		// https clone with a token fell back to prompting and then failing. The helper
		// answers git's protocol directly from the two files.
		//
		// Written as a `get` guard because git also calls the helper with `store` and
		// `erase`, and a helper that prints credentials for those is a helper that
		// prints them into git's own trace output.
		gitConfig = append(gitConfig, [2]string{"credential.helper", gitCredentialHelper})
	}

	container.Env = append(container.Env,
		corev1.EnvVar{Name: "GIT_CONFIG_COUNT", Value: fmt.Sprintf("%d", len(gitConfig))})
	for i, kv := range gitConfig {
		container.Env = append(container.Env,
			corev1.EnvVar{Name: fmt.Sprintf("GIT_CONFIG_KEY_%d", i), Value: kv[0]},
			corev1.EnvVar{Name: fmt.Sprintf("GIT_CONFIG_VALUE_%d", i), Value: kv[1]})
	}

	// An emptyDir the clone writes and the main container reads. Sized generously
	// relative to a snippet, still bounded: an unbounded emptyDir is node disk a
	// runaway clone can fill until the kubelet evicts other people's pods.
	volumes := []corev1.Volume{{
		Name: volumeCode,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: quantity("1Gi")},
		},
	}}
	if c.HostKeys != nil {
		volumes = append(volumes, corev1.Volume{
			Name: volumeForgeHostKeys,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: c.HostKeys,
			},
		})
	}
	if c.CredentialsSecret != "" {
		volumes = append(volumes, corev1.Volume{
			Name: volumeGitCredentials,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: c.CredentialsSecret,
					// The whole Secret, unlike a SecretRef's single projected key: the
					// clone container needs whichever of ssh-privatekey, known_hosts,
					// username and password the credential happens to carry, and krow
					// cannot read the Secret to find out which. Optional, so an SSH
					// credential with no known_hosts still mounts — ssh then fails on the
					// missing file, which is the correct failure and a legible one.
					DefaultMode: new(modeSecret),
					Optional:    new(false),
				},
			},
		})
	}

	return container, volumes
}
