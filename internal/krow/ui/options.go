package ui

import (
	"context"
	"krow/internal/krow/model"
	"strings"

	"krow/internal/krow/emit"
	"krow/internal/krow/port"
)

// The pickers the authoring form is built from.
//
// A job used to be authored by typing a clone URL, a Secret name and a key name into
// three free-text fields, all three of which had to match something in a cluster the
// author could not see. These types are what replaces that: the form offers what the
// library holds, and the library is the only source it offers. That is the same statement
// as the secrets rule in README.md, seen from the screen rather than from the store.

// ProjectOption is one registered repository in the repository picker.
//
// It carries the defaults as well as the identity because picking a repository pre-fills
// the git fields — server-side, through the /form/git-source fragment, so the pre-fill is
// the same values the save path would see and not a JavaScript approximation of them.
type ProjectOption struct {
	Name        string
	Label       string
	Description string
	URL         string
	// RefKind travels with Revision below and is not decoration: the same string is a commit
	// under one and a branch under the other, and a definition that copied the value without the
	// kind would be validated against the wrong rule.
	RefKind    model.GitRefKind
	Revision   string
	Path       string
	Entrypoint string
	// CredentialRef is pre-selected in the credential picker when this repository is
	// chosen. It is a starting point: the author may pick a different credential, and the
	// definition records whichever one they saved.
	CredentialRef string
}

// CredentialOption is one registered credential in a credential picker.
//
// Keys are the key *names* the credential declares — never values. They populate the key
// picker next to it, which is the reason this list exists at all: a key name typed by hand
// is a typo that surfaces as a pod stuck in CreateContainerConfigError.
type CredentialOption struct {
	Name        string
	Label       string
	Description string
	Type        string
	Keys        []string
	// SecretName is shown next to a chosen credential so the author can see which Secret
	// will actually be mounted. A name, never a value — the same name the Credentials screen
	// already prints. It is display only: the save path resolves it again from the library
	// rather than trusting anything submitted.
	SecretName string
	// UsableForGit filters the git credential picker, so a database password cannot be
	// attached to a clone URL.
	UsableForGit bool
	// Managed says krow created the Secret. Shown in the picker because it changes what
	// the credential's lifecycle is, not because the job cares.
	Managed bool
}

// KeysLabel is the one-line summary shown under a credential in a picker.
func (c CredentialOption) KeysLabel() string {
	if len(c.Keys) == 0 {
		return "no keys declared"
	}
	return strings.Join(c.Keys, ", ")
}

// LibraryOptions is both pickers, loaded together because every screen that needs one
// needs the other: a repository points at a credential.
type LibraryOptions struct {
	Projects    []ProjectOption
	Credentials []CredentialOption
}

// Credential returns the option with this name.
func (o LibraryOptions) Credential(name string) (CredentialOption, bool) {
	for _, c := range o.Credentials {
		if c.Name == name {
			return c, true
		}
	}
	return CredentialOption{}, false
}

// Project returns the option with this name.
func (o LibraryOptions) Project(name string) (ProjectOption, bool) {
	for _, p := range o.Projects {
		if p.Name == name {
			return p, true
		}
	}
	return ProjectOption{}, false
}

// GitCredentials is the subset a clone can authenticate with.
func (o LibraryOptions) GitCredentials() []CredentialOption {
	out := make([]CredentialOption, 0, len(o.Credentials))
	for _, c := range o.Credentials {
		if c.UsableForGit {
			out = append(out, c)
		}
	}
	return out
}

// CredentialsOfType is the subset a runtime credential binding may choose from.
//
// The counterpart to GitCredentials, generalised: the runtime says which type it needs and the picker
// offers exactly that. Same rule, same reason — a picker that offers credentials it knows cannot do
// the job produces definitions that fail at their first run.
func (o LibraryOptions) CredentialsOfType(credentialType string) []CredentialOption {
	out := make([]CredentialOption, 0, len(o.Credentials))
	for _, c := range o.Credentials {
		if c.Type == credentialType {
			out = append(out, c)
		}
	}
	return out
}

// KeysOf returns the key names a credential declares, for the key picker.
func (o LibraryOptions) KeysOf(name string) []string {
	if c, ok := o.Credential(name); ok {
		return c.Keys
	}
	return nil
}

// libraryOptions loads both pickers for the configured namespace.
//
// Errors are returned rather than swallowed: a form rendered with an empty picker because
// a query failed looks exactly like a form rendered with an empty picker because the
// library is empty, and the two need different actions from the user.
// The scope is the author's: these are the pickers the authoring form offers, so offering a credential
// the author cannot reference would be offering a choice the save would then refuse.
func libraryOptions(ctx context.Context, lib port.LibraryReader, namespace string, scope model.Scope) (LibraryOptions, error) {
	var out LibraryOptions

	creds, err := lib.ListCredentials(ctx, namespace, scope)
	if err != nil {
		return LibraryOptions{}, err
	}
	for _, c := range creds {
		out.Credentials = append(out.Credentials, CredentialOption{
			Name:         c.Name,
			Label:        firstNonEmpty(c.Spec.DisplayName, c.Name),
			Description:  c.Spec.Description,
			Type:         string(c.Spec.Type),
			Keys:         c.Spec.Keys,
			SecretName:   c.Spec.SecretName,
			UsableForGit: c.Spec.Type.UsableForGit(),
			Managed:      c.Spec.Managed,
		})
	}

	projects, err := lib.ListProjects(ctx, namespace, scope)
	if err != nil {
		return LibraryOptions{}, err
	}
	for _, p := range projects {
		out.Projects = append(out.Projects, ProjectOption{
			Name:          p.Name,
			Label:         firstNonEmpty(p.Spec.DisplayName, p.Name),
			Description:   p.Spec.Description,
			URL:           p.Spec.URL,
			RefKind:       p.Spec.DefaultRefKind,
			Revision:      p.Spec.DefaultRevision,
			Path:          p.Spec.DefaultPath,
			Entrypoint:    p.Spec.DefaultEntrypoint,
			CredentialRef: p.Spec.CredentialRef,
		})
	}
	return out, nil
}

// gitCredentialMountPath is where the clone container finds the credential files, quoted
// in the form so the author can see what the job will see. It comes from the emitter so
// the sentence cannot describe a path the manifest does not use.
func gitCredentialMountPath() string { return emit.GitCredentialMount }

// gitCredentialHint is the sentence shown under the git credential picker. It changes
// with what the library holds, because "pick one" is unhelpful advice when there is
// nothing to pick.
func gitCredentialHint(o LibraryOptions) string {
	if len(o.GitCredentials()) == 0 {
		return "Nothing to pick yet: register a git credential on the Credentials screen first. " +
			"A public repository needs none."
	}
	return "Only credentials registered in the library are offered, and only those krow " +
		"will mount. Leave it empty for a public repository."
}
