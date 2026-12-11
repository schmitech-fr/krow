package demo

import (
	"slices"
	"testing"

	"krow/internal/krow/model"
)

// TestSeededLibraryCoversEveryBlueprintReference is what keeps the generated data internally
// consistent.
//
// A definition may only reference a credential registered in the library. The blueprints and
// the seeded library are two hand-written lists, so nothing but a test stops them drifting —
// and the symptom of drift is not a crash but a demo where a seeded job cannot be opened in
// the editor and saved, because the credential it names is not there. That is a bug a reader
// would reasonably attribute to the product rather than to the fixtures.
func TestSeededLibraryCoversEveryBlueprintReference(t *testing.T) {
	credentials := map[string]model.CredentialType{}
	secrets := map[string]string{} // credential name -> Secret name
	keys := map[string][]string{}  // credential name -> declared key names
	for _, c := range seededCredentials() {
		credentials[c.name] = c.kind
		secrets[c.name] = model.CredentialSecretName(c.name)
		keys[c.name] = c.keys
	}

	for _, bp := range blueprints() {
		d := bp.definition
		for _, ref := range d.Spec.SecretRefs {
			if ref.CredentialRef == "" {
				t.Errorf("%s: secret reference %q names no credential, which the rule forbids",
					d.Name, ref.Name)
				continue
			}
			kind, ok := credentials[ref.CredentialRef]
			if !ok {
				t.Errorf("%s: secret reference %q names credential %q, which the seeded library does not have",
					d.Name, ref.Name, ref.CredentialRef)
				continue
			}
			_ = kind
			// The Secret the reference carries must be the one the credential resolves to,
			// or the seeded definition disagrees with the seeded library about what is
			// mounted.
			if want := secrets[ref.CredentialRef]; ref.SecretName != want {
				t.Errorf("%s: reference %q mounts Secret %q but credential %q resolves to %q",
					d.Name, ref.Name, ref.SecretName, ref.CredentialRef, want)
			}
		}

		// Credential bindings, the third reference kind. Two things drift independently here: the
		// Secret, as above, and the *key list* — which the resolver copies from the library at save
		// time and which the emitter then uses to decide whether a conditional wiring renders at
		// all. A binding claiming a key the credential does not carry would emit a volume projecting
		// a key that is not there, and the pod would sit in CreateContainerConfigError.
		for _, b := range d.Spec.Credentials {
			if _, ok := credentials[b.CredentialRef]; !ok {
				t.Errorf("%s: binds %q to credential %q, which the seeded library does not have",
					d.Name, b.Contribution, b.CredentialRef)
				continue
			}
			if want := secrets[b.CredentialRef]; b.SecretName != want {
				t.Errorf("%s: binding %q mounts Secret %q but credential %q resolves to %q",
					d.Name, b.Contribution, b.SecretName, b.CredentialRef, want)
			}
			for _, k := range b.Keys {
				if !slices.Contains(keys[b.CredentialRef], k) {
					t.Errorf("%s: binding %q claims key %q, which credential %q does not declare: %v",
						d.Name, b.Contribution, k, b.CredentialRef, keys[b.CredentialRef])
				}
			}
		}

		g := d.Spec.Code.Git
		if g == nil {
			continue
		}
		switch {
		case g.CredentialRef == "" && g.CredentialsSecret != "":
			t.Errorf("%s: clones with Secret %q behind no credential, which the rule forbids",
				d.Name, g.CredentialsSecret)
		case g.CredentialRef == "":
			// A public repository. Valid, and worth having in the fixtures.
		default:
			kind, ok := credentials[g.CredentialRef]
			if !ok {
				t.Errorf("%s: clones with credential %q, which the seeded library does not have",
					d.Name, g.CredentialRef)
				continue
			}
			if !kind.UsableForGit() {
				t.Errorf("%s: clones with credential %q, which is a %s credential",
					d.Name, g.CredentialRef, kind)
			}
			if want := secrets[g.CredentialRef]; g.CredentialsSecret != want {
				t.Errorf("%s: clone mounts %q but credential %q resolves to %q",
					d.Name, g.CredentialsSecret, g.CredentialRef, want)
			}
		}
	}
}

// TestEverySeededDefinitionValidates: the seeder writes through the store, which does not
// validate, so nothing else would notice a generated definition the UI would refuse.
//
// It is the fixtures' equivalent of the rule that demo data goes through the real store: data
// that could not have been authored through the product is data that teaches the wrong thing.
func TestEverySeededDefinitionValidates(t *testing.T) {
	for _, bp := range blueprints() {
		d := bp.definition
		spec := d.Spec
		spec.Defaults()
		if err := model.ValidateName(d.Name, d.Namespace); err != nil {
			t.Errorf("%s: invalid metadata: %v", d.Name, err)
		}
		if err := spec.Validate(); err != nil {
			t.Errorf("%s: the seeded definition would be refused by the form: %v", d.Name, err)
		}
	}
}

// TestSeededLibraryValidates covers the other direction: the credentials and projects have to
// be ones the Credentials screen would have accepted, including the required-keys rule the
// apiserver would otherwise enforce far too late.
func TestSeededLibraryValidates(t *testing.T) {
	names := map[string]bool{}
	for _, c := range seededCredentials() {
		cred := model.CredentialSpec{
			Type: c.kind, SecretName: model.CredentialSecretName(c.name), Keys: c.keys,
		}
		if err := cred.Validate(); err != nil {
			t.Errorf("credential %s: %v", c.name, err)
		}
		if names[c.name] {
			t.Errorf("credential %s is seeded twice", c.name)
		}
		names[c.name] = true
	}

	for _, p := range seededProjects() {
		if err := p.Spec.Validate(); err != nil {
			t.Errorf("project %s: %v", p.Name, err)
		}
		if ref := p.Spec.CredentialRef; ref != "" && !names[ref] {
			t.Errorf("project %s points at credential %q, which is not seeded", p.Name, ref)
		}
	}
}

// TestPlaceholderValuesAreObviouslyPlaceholders: the seeded Secrets exist so references
// resolve, and anyone who finds one in a cluster has to be able to tell at a glance that it
// grants nothing.
func TestPlaceholderValuesAreObviouslyPlaceholders(t *testing.T) {
	// Keys whose shape matters to a consumer are exempt from carrying the marker in full,
	// but must still be recognisable.
	shaped := []string{"ssh-privatekey", "known_hosts", "username"}

	for _, c := range seededCredentials() {
		for _, key := range c.keys {
			v := placeholderValue(key)
			if v == "" {
				t.Errorf("credential %s key %s has an empty placeholder", c.name, key)
			}
			if slices.Contains(shaped, key) {
				continue
			}
			if !contains(v, "demo") {
				t.Errorf("placeholder for %s is %q, which does not announce itself as demo data",
					key, v)
			}
		}
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle ||
		len(needle) == 0 || indexOf(haystack, needle) >= 0)
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
