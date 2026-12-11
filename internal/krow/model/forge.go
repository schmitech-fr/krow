package model

// What is left of "the forge" in the model, after the subsystem that used to own the word.
//
// There was a `ForgeConnection`: an API root, a list of repository hosts it answered for, the name
// of the environment variable holding its token, and a poll interval. It existed so krow could ask
// a forge's API what a branch pointed at. That question is now answered by `git fetch` inside the
// clone container, with the credential the repository already carries — no API, no token, no
// registry of hosts — so the connection, its screen, its table and its three API clients are gone.
//
// One thing outlived it, and it is here because something still needs it rather than out of
// sentiment: ForgeEngine, because the three webhook routes are named after it and the per-engine
// HMAC secret is derived from it. It is a closed enum used to label three fixed URLs; it never
// spoke to an API even when there was one to speak to.

import "slices"

// ForgeEngine is which forge a webhook delivery came from.
//
// A closed set. An unknown engine is a delivery krow cannot verify the signature of, and accepting
// one would mean accepting an unsigned request — which is the silent failure this product refuses.
type ForgeEngine string

const (
	ForgeGitHub    ForgeEngine = "github"
	ForgeGitLab    ForgeEngine = "gitlab"
	ForgeBitbucket ForgeEngine = "bitbucket"
)

// forgeEngines is the whole set. Adding one means a webhook verification scheme in ui.serveSigned
// and a route beside the other three; there is no API client to write any more.
var forgeEngines = []ForgeEngine{ForgeGitHub, ForgeGitLab, ForgeBitbucket}

// ForgeEngines returns the accepted engines, for the form's picker.
func ForgeEngines() []ForgeEngine { return append([]ForgeEngine{}, forgeEngines...) }

func (e ForgeEngine) Valid() bool {
	return slices.Contains(forgeEngines, e)
}

// Label is the engine's own spelling, for a sentence on a screen.
func (e ForgeEngine) Label() string {
	switch e {
	case ForgeGitHub:
		return "GitHub"
	case ForgeGitLab:
		return "GitLab"
	case ForgeBitbucket:
		return "Bitbucket"
	}
	return string(e)
}
