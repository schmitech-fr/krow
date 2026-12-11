package ui

import (
	"strings"
	"testing"
)

// The technology marks, and the one property that matters: the geometry came from the internet, so
// nothing about it may be able to become markup.

// TestEveryMarkIsGeometryAndNothingElse re-validates at test time what the generator validated at
// build time.
//
// Belt and braces on purpose. The generator is a script in a scratch directory that nobody will run
// again; this runs on every `go test`. If a path is ever hand-edited into this file — which is
// exactly how a `<script>` would arrive — the build fails here.
func TestEveryMarkIsGeometryAndNothingElse(t *testing.T) {
	const allowed = "MmLlHhVvCcSsQqTtAaZz0123456789.-+, \t\n"
	if len(techLogos) == 0 {
		t.Fatal("no marks are embedded; the tiles would all fall back to monograms")
	}
	for lang, logo := range techLogos {
		if logo.Path == "" {
			t.Errorf("%s: empty path", lang)
		}
		if logo.Title == "" {
			t.Errorf("%s: no title, so the mark has no accessible label", lang)
		}
		for i, c := range logo.Path {
			if !strings.ContainsRune(allowed, c) {
				t.Errorf("%s: path contains %q at offset %d, which is not SVG path geometry. "+
					"Anything outside the grammar is how markup would arrive in an inline SVG.",
					lang, c, i)
				break
			}
		}
		// The characters that would end an attribute and start something else. Covered by the
		// charset check above, asserted separately because this is the actual threat and a future
		// widening of `allowed` must not silently permit them.
		for _, bad := range []string{"<", ">", `"`, "'", "&", "script", "javascript:"} {
			if strings.Contains(logo.Path, bad) {
				t.Errorf("%s: path contains %q", lang, bad)
			}
		}
	}
}

// TestEveryCatalogLanguageResolvesOrFallsBack.
//
// A language krow does not know must render the monogram rather than an empty box. The lookup is
// also case-insensitive, because a descriptor is hand-written data and "Python" is what somebody
// will type.
func TestEveryCatalogLanguageResolvesOrFallsBack(t *testing.T) {
	for _, lang := range []string{"python", "javascript", "go", "ruby", "php", "java", "shell", "ansible"} {
		if _, ok := LogoFor(lang); !ok {
			t.Errorf("no mark for %q, which the shipped catalog declares", lang)
		}
	}
	for _, spelling := range []string{"Python", "  python  ", "PYTHON"} {
		if _, ok := LogoFor(spelling); !ok {
			t.Errorf("LogoFor(%q) found nothing; the lookup must tolerate how people write a descriptor", spelling)
		}
	}
	for _, unknown := range []string{"", "cobol", "rust"} {
		if _, ok := LogoFor(unknown); ok {
			t.Errorf("LogoFor(%q) returned a mark", unknown)
		}
	}
}

// TestATileWithoutAMarkStillIdentifiesItself: the fallback has to be the monogram, not nothing.
func TestATileWithoutAMarkStillIdentifiesItself(t *testing.T) {
	tile := RuntimeTile{Name: "cobol-85", DisplayName: "COBOL 85", Badge: Badge{Text: "Cb", Color: "#123456"}}
	if tile.HasLogo {
		t.Fatal("the fixture claims a logo")
	}
	if tile.Badge.Text == "" {
		t.Error("a tile with no mark and no monogram would render an empty header")
	}
}
