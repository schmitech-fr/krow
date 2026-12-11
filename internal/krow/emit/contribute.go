package emit

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// This file renders model.Contribution — the conditional half of a command line.
//
// Everything here is driven by the descriptor. There is no `switch runtime.Name`, no knowledge that
// Ansible exists, and no path that reads a secret value: a credential's material reaches the process
// either as a projected file whose path the emitter derives, or through a secretKeyRef the kubelet
// resolves. Those are the same two mechanisms SecretRef already used; what is new is that the
// *decision* about which one and where lives in the catalog instead of in the author's head.
//
// Read alongside internal/krow/model/contribution.go, which says why this is one mechanism rather
// than four fields.

// volumeCredential prefixes the projected volume of one credential contribution. One volume per
// contribution rather than per key, for the same reason secretFileMounts groups by directory: a
// second volumeMount on the same mountPath is an object the apiserver refuses.
const volumeCredential = "cred-"

// contributed is what the descriptor's conditional declarations add to the pod.
//
// Returned as one value rather than applied through a pointer, so the assembly order stays visible
// at the call sites in emit.go — argv position and env order are golden-file surface.
type contributed struct {
	Args    []string
	Env     []corev1.EnvVar
	Volumes []corev1.Volume
	Mounts  []corev1.VolumeMount
}

// contribute walks the descriptor's contributions in declaration order and renders the ones whose
// condition holds.
//
// Declaration order and nothing else: it is the order an operator reads in the file, and it is
// stable across builds, which is what keeps the emitted argv byte-identical for an unchanged
// definition. Sorting by name would have been just as deterministic and would have made
// `-i inventory` land wherever the alphabet put it.
func (b *Builder) contribute(in port.BuildInput, invPath, knownHostsPath string) (contributed, error) {
	var out contributed
	spec := in.Definition.Spec

	for _, c := range in.Runtime.Spec.Contributions {
		vars := model.TemplateVars{
			CodePath:      "",
			CodeDir:       in.Runtime.Spec.CodeMountPath,
			WorkingDir:    in.Runtime.Spec.WorkingDir,
			DepsDir:       in.Runtime.Spec.Dependencies.TargetDir,
			CacheDir:      in.Runtime.Spec.Dependencies.CacheDir,
			InventoryPath: invPath,
			// Empty when the inventory carries no host keys, which is a state the descriptor has to
			// be able to see: Ansible's inventory contribution renders -o UserKnownHostsFile only
			// when there is a file to point at. Pointing it at a path that does not exist would
			// fail every host with "Host key verification failed" — the exact failure this whole
			// change exists to make impossible.
			KnownHostsPath: knownHostsPath,
		}

		switch c.When {
		case model.ContributionAlways:
			if err := out.render(c.Name, c.Args, c.Env, vars); err != nil {
				return contributed{}, err
			}

		case model.ContributionInventory:
			if spec.InventoryRef == "" {
				continue
			}
			if err := out.render(c.Name, c.Args, c.Env, vars); err != nil {
				return contributed{}, err
			}

		case model.ContributionInventoryKeys:
			// The resolved inventory and not the reference: whether host keys exist is a fact about
			// the file, which travels beside the spec. An inventory registered but never scanned
			// takes this branch and renders nothing.
			if spec.InventoryRef == "" || in.Inventory == nil || in.Inventory.KnownHosts == "" {
				continue
			}
			if err := out.render(c.Name, c.Args, c.Env, vars); err != nil {
				return contributed{}, err
			}

		case model.ContributionCredential:
			binding, bound := bindingFor(spec, c.Name)
			if !bound {
				continue
			}
			if err := b.renderCredential(&out, c, binding, vars); err != nil {
				return contributed{}, err
			}

		case model.ContributionOption:
			value, set := in.Options[c.Name]
			if !set || !model.OptionEnabled(c.Type, value) {
				continue
			}
			vars.Name, vars.Value = c.Name, value
			if err := out.render(c.Name, c.Args, c.Env, vars); err != nil {
				return contributed{}, err
			}
		}
	}
	return out, nil
}

// renderCredential projects one bound credential: a directory of files, the environment variables
// that point at them, and the argv elements that name them.
func (b *Builder) renderCredential(out *contributed, c model.Contribution,
	binding model.CredentialBinding, vars model.TemplateVars) error {

	dir := CredentialDir(c.Name)
	vars.CredentialDir = dir

	// The contribution's own args and env, rendered before any key's: they are the unconditional
	// part, and a reader of the golden sees the general flag before the per-key ones.
	if err := out.render(c.Name, c.Args, c.Env, vars); err != nil {
		return err
	}

	var projections []corev1.VolumeProjection
	for _, k := range c.Keys {
		if !binding.HasKey(k.Key) {
			// Absent keys contribute nothing. Whether that is acceptable was decided at authoring:
			// a key the runtime cannot work without carries required: true, and check() refuses the
			// binding by name long before here.
			continue
		}
		keyVars := vars
		keyVars.CredentialFile = dir + "/" + k.Key

		switch k.As {
		case model.ContributionKeyFile:
			projections = append(projections, corev1.VolumeProjection{
				Secret: &corev1.SecretProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: binding.SecretName},
					// Exactly this key at exactly this path. Without Items the whole Secret lands
					// in the directory, which leaks every other key in it into the job.
					Items: []corev1.KeyToPath{{Key: k.Key, Path: k.Key}},
				},
			})
		case model.ContributionKeyEnv:
			// krow writes the pointer; the kubelet resolves it. This is how a username reaches
			// ansible without the value ever passing through the product — which is why a machine
			// credential's remote user is a variable and not an argv element.
			out.Env = append(out.Env, corev1.EnvVar{
				Name: k.EnvName,
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: binding.SecretName},
						Key:                  k.Key,
					},
				},
			})
		}

		if err := out.render(c.Name+"."+k.Key, k.Args, k.Env, keyVars); err != nil {
			return err
		}
	}

	if len(projections) > 0 {
		out.Volumes = append(out.Volumes, corev1.Volume{
			Name: CredentialVolumeName(c.Name),
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					// 0400. ssh refuses a private key that is group- or world-readable, and this is
					// exactly the detail whose absence makes a first SSH run fail with a message
					// about permissions rather than about the credential.
					DefaultMode: new(modeSecret),
					Sources:     projections,
				},
			},
		})
		out.Mounts = append(out.Mounts, corev1.VolumeMount{
			Name: CredentialVolumeName(c.Name), MountPath: dir, ReadOnly: true,
		})
	}
	return nil
}

func (out *contributed) render(where string, args []string, env []model.EnvVar, vars model.TemplateVars) error {
	rendered, err := renderAll(args, vars)
	if err != nil {
		return fmt.Errorf("render contribution %s: %w", where, err)
	}
	out.Args = append(out.Args, rendered...)
	for _, e := range env {
		value, err := render(e.Value, vars)
		if err != nil {
			return fmt.Errorf("render contribution %s env %s: %w", where, e.Name, err)
		}
		out.Env = append(out.Env, corev1.EnvVar{Name: e.Name, Value: value})
	}
	return nil
}

// CredentialDir is where a contribution's credential files land: one directory per contribution,
// under the fixed root.
//
// Exported because the authoring form tells the author what the path will be. A path documented in
// one place and emitted from another is a path that drifts — the same reason InventoryMountDir and
// GitCredentialMount are exported.
func CredentialDir(contribution string) string {
	return model.CredentialMountDir + "/" + contribution
}

// CredentialVolumeName is the projected volume for one contribution. Readable rather than hashed:
// contribution names are short lowercase labels capped by the catalog loader, so there is no budget
// problem to solve and a legible name is worth more in kubectl output.
func CredentialVolumeName(contribution string) string {
	return volumeCredential + contribution
}

func bindingFor(spec model.DefinitionSpec, contribution string) (model.CredentialBinding, bool) {
	for _, b := range spec.Credentials {
		if b.Contribution == contribution {
			return b, true
		}
	}
	return model.CredentialBinding{}, false
}

// checkContributions is the emitter's second line on the descriptor/definition pairing.
//
// The UI refuses all of this with the catalog and the library in hand, so anything caught here is a
// caller bug — a re-apply of a definition stored before a descriptor changed, or a path that skipped
// validation. Each message names the object and the fix, because the alternative is a manifest that
// applies cleanly and authenticates against nothing.
func checkContributions(in port.BuildInput) error {
	spec := in.Definition.Spec
	rt := in.Runtime.Spec

	for _, b := range spec.Credentials {
		c, ok := rt.Contribution(b.Contribution)
		switch {
		case !ok:
			return fmt.Errorf("build manifests for %s: credential %q is bound to %q, which runtime %s "+
				"does not declare. Re-save the definition against the current catalog",
				in.Definition.Name, b.CredentialRef, b.Contribution, in.Runtime.Metadata.Name)
		case c.When != model.ContributionCredential:
			return fmt.Errorf("build manifests for %s: %q is a %s contribution of runtime %s, not a "+
				"credential one", in.Definition.Name, b.Contribution, c.When, in.Runtime.Metadata.Name)
		}
		for _, k := range c.Keys {
			if k.Required && !b.HasKey(k.Key) {
				return fmt.Errorf("build manifests for %s: credential %q carries no %q, which %s "+
					"needs for %s. Register the credential again with that value",
					in.Definition.Name, b.CredentialRef, k.Key, in.Runtime.Metadata.Name, b.Contribution)
			}
		}
	}

	for name := range in.Options {
		c, ok := rt.Contribution(name)
		switch {
		case !ok:
			return fmt.Errorf("build manifests for %s: option %q is set but runtime %s declares none",
				in.Definition.Name, name, in.Runtime.Metadata.Name)
		case c.When != model.ContributionOption:
			return fmt.Errorf("build manifests for %s: %q is a %s contribution of runtime %s, not an "+
				"option", in.Definition.Name, name, c.When, in.Runtime.Metadata.Name)
		}
	}
	return nil
}

// optionAnnotation is the effective option values, for the pod.
//
// Recorded next to the parameters and for the same reason: the archiving watcher is independent and
// must be able to say what an occurrence ran with by reading the pod alone. A run launched with
// --check against three hosts and one launched against the whole fleet are not the same event, and
// without this the archive could not tell them apart.
func optionAnnotation(options map[string]string) map[string]string {
	if len(options) == 0 {
		return nil
	}
	out := make(map[string]string, len(options))
	for k, v := range options {
		if strings.TrimSpace(v) == "" {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
