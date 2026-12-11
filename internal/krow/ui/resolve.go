package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"krow/internal/krow/follow"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// LibraryResolver turns the library references on a submitted spec into the values the
// emitter needs, and refuses every reference that does not resolve.
//
// It is the one place the product's central secrets rule is enforced:
//
//	a definition may only reference a credential registered in the library.
//
// Which is why the rule is a *resolution* rather than a check. The job form has no field
// for a Secret name at all — SecretRef.SecretName and GitSource.CredentialsSecret are
// filled in here, from the credential the user picked, or not filled in at all. A crafted
// POST naming a Secret directly has nowhere to put it: DecodeForm does not read such a
// field, and this function is the only writer of both. So "the UI does not offer it" and
// "krow will not do it" are the same statement rather than two that have to be kept in
// agreement.
//
// The copy-at-save-time shape is the same one Project already used, and for the same
// reason: the spec stays self-contained, its hash stays meaningful, and editing a
// credential cannot silently change what an existing job mounts. What is new is that the
// reference is also *retained* (CredentialRef), so the library can answer "which
// definitions use this credential" without matching on Secret names two credentials may
// share.
//
// Model validation and this resolution are deliberately separate, the same split as the
// runtime catalog: model.Validate knows the rules and cannot see the library, this knows
// the library and none of the rules.
type LibraryResolver struct {
	Library   port.LibraryReader
	Namespace string
	// Scope is the author's, and it is the load-bearing field here.
	//
	// This resolver turns a *name* into a Secret name and a set of keys, at save time. Resolving with
	// an unrestricted scope would mean an author could reference by name a credential they cannot see
	// — which would make the library filter cosmetic, because the interesting thing you can do with
	// somebody else's database password is mount it into a job rather than look at it on a screen.
	//
	// The zero value admits nothing, so a caller that forgets it gets "no such credential" on every
	// reference. Visibly broken beats quietly permissive.
	Scope model.Scope
}

// Resolve fills the derived fields of spec and returns one field error per reference it
// could not satisfy.
//
// It mutates spec, which is unusual enough to say out loud: the alternative is returning
// a second spec and leaving the caller to decide which one is authoritative, and there is
// only ever one answer to that. Every field it writes is one no form submits.
func (r LibraryResolver) Resolve(ctx context.Context, spec *model.DefinitionSpec) []model.FieldError {
	var out []model.FieldError
	out = append(out, r.resolveGit(ctx, spec)...)
	out = append(out, r.resolveSecretRefs(ctx, spec)...)
	out = append(out, r.resolveCredentialBindings(ctx, spec)...)
	return out
}

// resolveCredentialBindings resolves each runtime credential binding to a Secret and its key names.
//
// The third instance of the same rule, and the one where the copy-at-save-time shape earns its keep
// twice over. SecretName is what reaches the manifest; Keys is what tells the *emitter* which of the
// runtime's declared keys are actually present, since the emitter is pure and cannot see the library.
// Both are cleared first: whatever a request claimed, what is stored is what this lookup produced.
//
// What this deliberately does not check is whether the credential is the *type* the runtime asked
// for, or whether it carries the keys the runtime requires. Both need the catalog, which this type
// cannot see — the same split as everywhere else here. ui.checkCredentialBindings is that half.
func (r LibraryResolver) resolveCredentialBindings(ctx context.Context, spec *model.DefinitionSpec) []model.FieldError {
	var out []model.FieldError
	for i := range spec.Credentials {
		b := &spec.Credentials[i]
		field := fmt.Sprintf("credentials[%d]", i)

		b.SecretName = ""
		b.Keys = nil
		if b.CredentialRef == "" {
			continue // model.Validate reports the missing reference
		}
		cred, err := r.credential(ctx, b.CredentialRef)
		if err != nil {
			out = append(out, model.FieldError{Field: field + ".credentialRef", Message: err.Error()})
			continue
		}
		b.SecretName = cred.Spec.SecretName
		// Copied rather than referenced, and sorted nowhere: the order the credential declares is
		// the order it was registered with, and the emitter iterates the runtime's keys rather than
		// these, so the order here changes nothing that reaches a cluster.
		b.Keys = append([]string{}, cred.Spec.Keys...)
	}
	return out
}

// resolveGit resolves the repository and the credential a clone authenticates with.
func (r LibraryResolver) resolveGit(ctx context.Context, spec *model.DefinitionSpec) []model.FieldError {
	if spec.Code.Kind != model.CodeSourceGit || spec.Code.Git == nil {
		return nil
	}
	g := spec.Code.Git
	var out []model.FieldError

	// A repository picked from the library has its clone URL *read from the library here*, and
	// that reverses what this function used to do.
	//
	// It used to only check the project existed, because the form carried an editable URL field
	// and the pick had copied the value into it — so re-reading at save time would have
	// overwritten a URL the author had since adjusted by hand. That field is gone: the URL of a
	// job is now whatever the library row says, and there is no way to submit another one. Which
	// makes the copy the *only* way the field can be filled, and turns "the two disagree" from a
	// state the definition page had to report into a state that cannot be expressed.
	//
	// Still a copy and not a link: the value is written into the spec, so the emitter reads no
	// library and the spec hash names what runs. A template that follows its repository (the default)
	// is re-copied by package follow whenever the repository changes; a pinned one keeps its commit.
	//
	// A spec with no ProjectRef keeps whatever URL it arrived with, which is not a loophole in the
	// screen — the form has no URL field and ui.checkGitProject refuses a submission without a
	// repository. It is the `Definition` CR: a repository cannot be declared as a CR yet (roadmap
	// item 1), so a GitOps definition has nowhere but its own `url` to name one, and refusing that
	// here would break the only GitOps path there is.
	if g.ProjectRef != "" {
		p, err := r.Library.GetProjectByName(ctx, r.Namespace, g.ProjectRef, r.Scope)
		switch {
		case errors.Is(err, port.ErrNotFound):
			// The URL is left as it arrived rather than cleared. There is nothing to gain by
			// clearing it — this save is refused either way — and on the CR path it is the only
			// record of what the author meant, which the reported error should not destroy.
			out = append(out, model.FieldError{
				Field: "code.git.projectRef",
				Message: fmt.Sprintf(
					"no repository named %q in the library. Register it on the Repositories screen "+
						"and pick it here; krow clones only repositories registered there", g.ProjectRef),
			})
		case err != nil:
			out = append(out, model.FieldError{
				Field:   "code.git.projectRef",
				Message: fmt.Sprintf("could not read repository %q from the library: %v", g.ProjectRef, err),
			})
		default:
			g.URL = p.Spec.URL
			// The forge's host key travels with the URL it verifies. Copied here, from the same row,
			// in the same step: a definition holding one and not the other is a definition whose
			// clone verifies a host it does not connect to. See model.GitSource.KnownHosts.
			g.KnownHosts = p.Spec.KnownHosts
			// A following template takes the repository's revision here too, so a save on the form
			// and a repository save (package follow) write the same thing. A pinned one keeps the
			// commit it was given.
			if _, err := follow.Apply(g, p); err != nil {
				out = append(out, model.FieldError{Field: "code.git.pinned", Message: err.Error()})
			}
		}
	}

	// The credential. Always cleared first: whatever a request claimed, the Secret name
	// that reaches the manifest is the one this lookup produces or none at all.
	g.CredentialsSecret = ""
	if g.CredentialRef == "" {
		return out
	}
	cred, err := r.credential(ctx, g.CredentialRef)
	if err != nil {
		return append(out, model.FieldError{Field: "code.git.credentialRef", Message: err.Error()})
	}
	if !cred.Spec.Type.UsableForGit() {
		// A database password attached to a clone URL is a job that fails at its first
		// run for a reason nobody connects back to this field.
		return append(out, model.FieldError{
			Field: "code.git.credentialRef",
			Message: fmt.Sprintf(
				"credential %q is a %s credential, which cannot authenticate a git clone. "+
					"Pick a git-token or an ssh credential", cred.Name, cred.Spec.Type),
		})
	}
	g.CredentialsSecret = cred.Spec.SecretName
	return out
}

// resolveSecretRefs resolves each secret reference to a Secret name.
func (r LibraryResolver) resolveSecretRefs(ctx context.Context, spec *model.DefinitionSpec) []model.FieldError {
	var out []model.FieldError
	for i := range spec.SecretRefs {
		ref := &spec.SecretRefs[i]
		field := fmt.Sprintf("secretRefs[%d]", i)

		// Cleared before the lookup, for the same reason as the git credential: this
		// function is the only thing that may set it.
		ref.SecretName = ""
		if ref.CredentialRef == "" {
			continue // model.Validate reports the missing reference
		}
		cred, err := r.credential(ctx, ref.CredentialRef)
		if err != nil {
			out = append(out, model.FieldError{Field: field + ".credentialRef", Message: err.Error()})
			continue
		}
		ref.SecretName = cred.Spec.SecretName

		// The key has to be one the credential declares. krow cannot read the Secret to
		// confirm the key is really in it — that is the whole design — but it does know
		// which names were registered, and a key outside that list is a typo that would
		// otherwise surface as a pod stuck in CreateContainerConfigError.
		if ref.Key != "" && len(cred.Spec.Keys) > 0 && !slices.Contains(cred.Spec.Keys, ref.Key) {
			out = append(out, model.FieldError{
				Field: field + ".key",
				Message: fmt.Sprintf(
					"credential %q declares no key %q. It has: %s",
					cred.Name, ref.Key, strings.Join(cred.Spec.Keys, ", ")),
			})
		}
	}
	return out
}

// credential is the lookup both halves share, with the error the user reads.
func (r LibraryResolver) credential(ctx context.Context, name string) (model.Credential, error) {
	cred, err := r.Library.GetCredentialByName(ctx, r.Namespace, name, r.Scope)
	switch {
	case errors.Is(err, port.ErrNotFound):
		return model.Credential{}, fmt.Errorf(
			"no credential named %q in the library. krow only mounts Secrets that were "+
				"registered there — add it on the Credentials screen first", name)
	case err != nil:
		return model.Credential{}, fmt.Errorf("could not read credential %q from the library: %w", name, err)
	}
	if cred.Spec.SecretName == "" {
		// Not reachable through the UI (CredentialSpec.Validate requires it), so this is
		// a corrupted row rather than bad input. Reported rather than papered over: the
		// alternative is emitting a pod with an empty secretName, which the apiserver
		// rejects with a message about a field the user never saw.
		return model.Credential{}, fmt.Errorf(
			"credential %q names no Secret, so there is nothing to mount", name)
	}
	return cred, nil
}
