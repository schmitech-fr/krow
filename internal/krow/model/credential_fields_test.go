package model_test

import (
	"slices"
	"testing"

	"krow/internal/krow/model"
)

// The single source of truth for "which values does this credential type ask for".
//
// It exists because the form and the collector diverged once: the form offered `passphrase` and
// `become-password` while the handler read only DefaultKeys, so both were typed by the user and
// silently dropped before the Secret was written. Deriving both from one list is the fix; these
// tests are what stop it drifting apart again.

// TestEveryOfferedFieldIsCollectable is the regression test for that bug.
func TestEveryOfferedFieldIsCollectable(t *testing.T) {
	for _, ct := range model.CredentialTypes() {
		fields, keys := ct.Fields(), ct.FieldKeys()
		if len(fields) != len(keys) {
			t.Errorf("%s: %d fields offered, %d keys collectable — a field the collector ignores is "+
				"a value the user types and loses", ct, len(fields), len(keys))
		}
		for _, f := range fields {
			if !slices.Contains(keys, f.Key) {
				t.Errorf("%s offers %q and the collector does not read it", ct, f.Key)
			}
		}
		// And the reverse: nothing collectable is unreachable from the form, which would be a key
		// only a hand-made request could set.
		for _, k := range keys {
			found := false
			for _, f := range fields {
				if f.Key == k {
					found = true
				}
			}
			if !found {
				t.Errorf("%s collects %q with no field offering it", ct, k)
			}
		}
	}
}

// TestEveryTypeOffersItsRequiredKeysFirst. A form scrolled halfway is a form whose mandatory part
// has been seen — only if the mandatory part is at the top.
func TestEveryTypeOffersItsRequiredKeysFirst(t *testing.T) {
	for _, ct := range model.CredentialTypes() {
		required := ct.RequiredKeys()
		fields := ct.Fields()
		for i, key := range required {
			if i >= len(fields) || fields[i].Key != key {
				t.Errorf("%s: required key %q is not at position %d of the field list (%v)",
					ct, key, i, fieldKeys(fields))
			}
		}
		// Required fields must be marked, or the user is told after submitting that something
		// obvious was missing.
		for _, f := range fields {
			want := slices.Contains(required, f.Key)
			if f.Required != want {
				t.Errorf("%s: field %q Required = %v, want %v", ct, f.Key, f.Required, want)
			}
		}
	}
}

// TestEveryFieldExplainsItself. This is the screen where a wrong answer costs the most, and none of
// the labels explains itself: "Known hosts" means nothing until you know it is optional and what the
// alternatives cost.
func TestEveryFieldExplainsItself(t *testing.T) {
	for _, ct := range model.CredentialTypes() {
		for _, f := range ct.Fields() {
			if f.Label == "" {
				t.Errorf("%s: field %q has no label", ct, f.Key)
			}
			if f.Hint == "" {
				t.Errorf("%s: field %q has no hint. Every field on this form carries an (i), "+
					"because none of the labels explains itself.", ct, f.Key)
			}
		}
	}
}

// TestThePrivateKeyIsMultiline. It is the one value nobody types and everybody pastes; in a
// single-line input it becomes an unreadable smear that hides whether the BEGIN and END lines came
// along — which is the most common reason an SSH credential silently does not work.
func TestThePrivateKeyIsMultiline(t *testing.T) {
	for _, ct := range []model.CredentialType{model.CredentialSSH} {
		var found bool
		for _, f := range ct.Fields() {
			if f.Key == "ssh-privatekey" {
				found = true
				if !f.Multiline {
					t.Errorf("%s renders the private key as a single-line input", ct)
				}
			}
		}
		if !found {
			t.Errorf("%s offers no private key field", ct)
		}
	}
	// A short secret must NOT be a textarea: a password in a wrapping box is a password whose
	// length is visible over a shoulder.
	for _, f := range model.CredentialGitToken.Fields() {
		if f.Key == "password" && f.Multiline {
			t.Error("the token field is multiline; a short secret belongs in a masked single line")
		}
	}
}

// TestATypeOffersOnlyItsOwnFields is the point of the whole change: a machine credential must not
// ask for a git token, and a generic credential must not ask for a private key.
func TestATypeOffersOnlyItsOwnFields(t *testing.T) {
	for ct, forbidden := range map[model.CredentialType][]string{
		model.CredentialGitToken: {"ssh-privatekey", "become-password", "value"},
		// One SSH type now, so `become-password` is on this side: it is offered to every SSH
		// credential, including one registered to clone, where it means nothing. That is the price
		// of the merge and the cheap direction — an ignorable field beats a second type.
		model.CredentialSSH:     {"password", "value", "known_hosts"},
		model.CredentialGeneric: {"ssh-privatekey", "username", "become-password"},
	} {
		keys := ct.FieldKeys()
		for _, bad := range forbidden {
			if slices.Contains(keys, bad) {
				t.Errorf("%s offers %q, which belongs to another type. Showing every field for "+
					"every type is what this change removed.", ct, bad)
			}
		}
		if len(keys) == 0 {
			t.Errorf("%s offers no fields at all", ct)
		}
	}
}

func fieldKeys(fields []model.CredentialField) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.Key)
	}
	return out
}
