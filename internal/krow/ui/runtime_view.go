package ui

import (
	"fmt"
	"strings"

	"krow/internal/krow/model"
)

// The runtimes screen, as tiles.
//
// It used to be one full-width card per runtime with a definition list inside: accurate, and
// nobody read it. Eleven of those is a page you scroll past to find the one you want, and the
// question a developer actually arrives with is "which of these do I pick, and what will it do
// with my code" — which a `<dl>` of repository and digest does not answer.
//
// So each tile leads with the sentence and keeps the identifiers underneath. Three per row,
// because that is the width at which a display name plus a one-line explanation stays on two
// lines instead of five.

// RuntimeTile is one runtime, explained.
type RuntimeTile struct {
	Badge       Badge
	Name        string
	DisplayName string
	Language    string
	Version     string

	// Summary is the sentence: what this runs and how the code reaches it. Composed from the
	// descriptor rather than written per runtime, so a new catalog file gets one for free — the
	// alternative is a `description` field every contributor leaves empty.
	// Logo is the technology mark, when krow ships one for this language. HasLogo is false for a
	// language it does not know, and the tile falls back to the monogram badge from the descriptor —
	// which is the pre-existing behaviour and is why an unknown language needs no special case.
	Logo    TechLogo
	HasLogo bool

	Summary string
	// Facts are the short label/value pairs shown as a compact list: entrypoint, dependency
	// manager, cache. Deliberately not the digest, which is long, unreadable and belongs in the
	// footer.
	Facts []RuntimeFact
	// Image is the short repository name, Digest the full pinned digest. Separate because the
	// tile shows the first and reveals the second.
	Image  string
	Tag    string
	Digest string
	// Detection is why krow might pre-select this runtime. Phrased as user-facing reasons, not
	// as the pattern and weight — those are catalog-author concerns.
	Detection  []string
	Deprecated bool
	// Deps is empty when the runtime supports no dependency installation, which is a real
	// state worth saying rather than an omission.
	Deps string
}

// RuntimeFact is one label/value line inside a tile.
type RuntimeFact struct {
	Label string
	Value string
	// Hint is the (i) explanation. Present on the facts whose meaning is not obvious from the
	// label — which is most of them, and the reason this field exists at all.
	Hint string
}

// RuntimesView is the whole screen.
type RuntimesView struct {
	Tiles []RuntimeTile
	Table Table
	// CatalogDir answers "I edited a file and nothing happened" — it names the directory the entries
	// below were read from, which is the first thing to check when a new one does not appear.
	//
	// The load *time* used to sit beside it in the header and is gone: on a screen whose whole content is
	// the catalog, "last read 3m ago" competed with the thing it described for no benefit, since a stale
	// catalog shows up as a missing runtime rather than as a timestamp somebody is watching. The loader
	// still records it and the startup log still reports each entry, so the fact is not lost.
	CatalogDir string
	// CanAuthor gates the custom-runtime tile: it leads to the authoring form, so showing it to
	// a viewer would be an invitation to a 403.
	CanAuthor bool
}

// NewRuntimeTile builds one tile from a catalog descriptor.
//
// Everything here is derived. There is no per-runtime prose in the catalog files and there
// deliberately is not going to be: a `description` field is a field that is written once for the
// first three runtimes and left empty for every one after, and then the screen is inconsistent
// in a way nobody notices until a user asks why Ruby has no explanation.
func NewRuntimeTile(rt model.RuntimeDescriptor) RuntimeTile {
	t := RuntimeTile{
		Badge:       Badge{Text: rt.Metadata.Icon, Color: rt.Metadata.Color},
		Name:        rt.Metadata.Name,
		DisplayName: firstNonEmpty(rt.Metadata.DisplayName, rt.Metadata.Name),
		Language:    rt.Metadata.Language,
		Version:     rt.Metadata.Version,
		Image:       shortRepo(rt.Spec.Image.Repository),
		Tag:         rt.Spec.Image.Tag,
		Digest:      rt.Spec.Image.Digest,
		Deprecated:  rt.Metadata.Deprecated,
	}

	t.Logo, t.HasLogo = LogoFor(rt.Metadata.Language)
	t.Summary = runtimeSummary(rt)

	// The entrypoint, as the command a person would recognise.
	if cmd := strings.Join(rt.Spec.Command, " "); cmd != "" {
		t.Facts = append(t.Facts, RuntimeFact{
			Label: "Runs", Value: cmd,
			Hint: "The command inside the container. Your code is passed to it as an argument — " +
				"exec-form argv, never a shell string, so a parameter value can never become a " +
				"shell token.",
		})
	}
	if rt.Spec.FileExtension != "" {
		t.Facts = append(t.Facts, RuntimeFact{
			Label: "Snippet file", Value: "*" + rt.Spec.FileExtension,
			Hint: "A snippet is written to a ConfigMap with this extension and mounted read-only. " +
				"For a git source the extension is whatever your repository already uses.",
		})
	}

	if rt.Spec.Dependencies.Manager != model.DependencyManagerNone {
		t.Deps = string(rt.Spec.Dependencies.Manager)
		t.Facts = append(t.Facts, RuntimeFact{
			Label: "Dependencies", Value: string(rt.Spec.Dependencies.Manager),
			Hint: "Installed by an init container before your code runs, into " +
				rt.Spec.Dependencies.TargetDir + ". The install happens on every run unless you " +
				"attach a cache.",
		})
		switch rt.Spec.Dependencies.CacheDir {
		case "":
			t.Facts = append(t.Facts, RuntimeFact{
				Label: "Cache", Value: "not possible",
				Hint: "This manager has no cache directory to reuse — for some, installing *is* " +
					"the download. Claiming a cache volume for it would provision storage that " +
					"buys nothing, so krow refuses it at the form.",
			})
		default:
			t.Facts = append(t.Facts, RuntimeFact{
				Label: "Cache", Value: rt.Spec.Dependencies.CacheDir,
				Hint: "Attach a PersistentVolumeClaim here and repeat runs skip the download. " +
					"Optional: without one, every run installs from scratch.",
			})
		}
	} else {
		t.Facts = append(t.Facts, RuntimeFact{
			Label: "Dependencies", Value: "none",
			Hint: "This runtime installs nothing. Whatever your code needs has to be in the " +
				"image already — which is what a custom runtime is for.",
		})
	}

	// Detection, as reasons rather than as patterns and weights. The weight is a catalog-author
	// concern and putting it on screen invites arguments about numbers instead of about whether
	// the reason is right.
	for _, sig := range rt.Spec.Detection {
		t.Detection = append(t.Detection, sig.Reason)
	}
	return t
}

// runtimeSummary composes the sentence at the top of a tile.
func runtimeSummary(rt model.RuntimeDescriptor) string {
	lang := firstNonEmpty(rt.Metadata.Language, rt.Metadata.Name)
	version := rt.Metadata.Version

	var b strings.Builder
	if version != "" {
		fmt.Fprintf(&b, "Runs %s %s code", lang, version)
	} else {
		fmt.Fprintf(&b, "Runs %s code", lang)
	}

	switch {
	case rt.Spec.Dependencies.Manager != model.DependencyManagerNone:
		fmt.Fprintf(&b, ", with %s packages installed before it starts",
			rt.Spec.Dependencies.Manager)
	default:
		b.WriteString(", using only what the image already contains")
	}
	b.WriteString(". ")

	// The one thing a reader most needs and is least likely to guess: the image is pinned, so
	// the same definition runs the same bytes next month.
	b.WriteString("Pinned to one image digest, so a run six months from now executes the same " +
		"bytes as today.")
	if rt.Metadata.Deprecated {
		b.WriteString(" This entry is deprecated: it still works, and it will stop being " +
			"updated — prefer a newer version for anything new.")
	}
	return b.String()
}

// shortRepo drops the registry and namespace, keeping the name a person recognises.
//
// "docker.io/library/python" becomes "python". The full reference is still on the tile, in the
// footer, because "which registry" matters exactly when something is wrong with the pull.
func shortRepo(repo string) string {
	if i := strings.LastIndex(repo, "/"); i >= 0 {
		return repo[i+1:]
	}
	return repo
}

// imageRef is an image and its tag as one would type them, with no tag when there is none.
func imageRef(image, tag string) string {
	if tag == "" {
		return image
	}
	return image + ":" + tag
}
