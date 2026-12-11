package ui

import (
	"strings"
	"testing"
)

// TestOnlyABrowsableCloneURLBecomesALink.
//
// The repository detail page shows a clone URL and the URL is operator input, so this is the
// one place on that screen where getting it wrong is a security bug rather than a cosmetic
// one. Three properties, and the third is the one a reviewer should look for:
//
//  1. https:// and http:// link, with `.git` stripped so the link lands on the browse page;
//  2. ssh:// and scp-style are plain text with a sentence saying why, because a dead anchor
//     invites the click that a plain string does not;
//  3. anything else — `javascript:` above all — produces **no href at all**.
func TestOnlyABrowsableCloneURLBecomesALink(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		href string // "" means: must not be a link
	}{
		{
			name: "https with .git",
			in:   "https://github.com/acme/data-pipelines.git",
			href: "https://github.com/acme/data-pipelines",
		},
		{
			name: "https without .git",
			in:   "https://github.com/acme/data-pipelines",
			href: "https://github.com/acme/data-pipelines",
		},
		{
			// A trailing slash is the other half of the same strip: `.../repo.git/` is a URL
			// people paste out of a clone command they edited by hand.
			name: "https with a trailing slash",
			in:   "https://gitea.example.int/ops/infra.git/",
			href: "https://gitea.example.int/ops/infra",
		},
		{
			name: "plain http",
			in:   "http://git.example.int/ops/infra.git",
			href: "http://git.example.int/ops/infra",
		},
		{
			// The token is left in the text and taken out of the href: an anchor is what puts
			// it in browser history and in the far end's logs.
			name: "https carrying a token",
			in:   "https://ci:glpat-xxxx@gitlab.example.int/ops/infra.git",
			href: "https://gitlab.example.int/ops/infra",
		},
		{name: "ssh scheme", in: "ssh://git@github.com/acme/infra.git"},
		{name: "scp style", in: "git@github.com:acme/infra.git"},
		{name: "javascript", in: "javascript:alert(document.cookie)"},
		{name: "javascript with mixed case", in: "JavaScript:alert(1)"},
		{name: "data url", in: "data:text/html,<script>alert(1)</script>"},
		{name: "https that does not parse", in: "https://exa mple.int/\x7f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := browseLink(tc.in)
			if got.Text != tc.in {
				t.Errorf("Text = %q, want the URL exactly as registered %q", got.Text, tc.in)
			}
			if got.Href != tc.href {
				t.Errorf("Href = %q, want %q", got.Href, tc.href)
			}
			if tc.href == "" {
				if got.Linked() {
					t.Error("this reports itself as linked with no href")
				}
				if got.Note == "" {
					t.Error("a URL that is not a link must say why; a bare string reads as a " +
						"link that broke")
				}
				return
			}
			if !got.Linked() {
				t.Error("a browsable URL does not report itself as linked")
			}
			if got.Note != "" {
				t.Errorf("a linked URL carries an explanation it does not need: %q", got.Note)
			}
			if strings.HasSuffix(got.Href, ".git") {
				t.Errorf("Href = %q still ends in .git; the browse page is at the path without it",
					got.Href)
			}
		})
	}
}

// TestAnEmptyCloneURLIsNothingAtAll.
//
// A project cannot be saved without a URL, so this is the defensive case rather than a
// reachable one — and the answer has to be "render nothing", not an empty anchor and not a
// note explaining an absence the page never shows.
func TestAnEmptyCloneURLIsNothingAtAll(t *testing.T) {
	for _, in := range []string{"", "   "} {
		got := browseLink(in)
		if got.Text != "" || got.Href != "" || got.Note != "" {
			t.Errorf("browseLink(%q) = %+v, want the zero value", in, got)
		}
		if got.Linked() {
			t.Errorf("browseLink(%q) reports itself as linked", in)
		}
	}
}
