package ui

import (
	"net/url"
	"strings"
)

// A repository's clone URL, prepared for a page that wants it clickable.
//
// The decision lives in Go rather than in the template because it is a decision and not a
// formatting rule, and it has two halves that are easy to get wrong in markup.
//
// **Not every clone URL is a web address.** model.ProjectSpec accepts three forms —
// `https://`, `ssh://` and scp-style `git@host:owner/repo` — and only the first opens in a
// browser. An anchor around the other two is a link that goes nowhere, which is worse than
// plain text because it invites the click.
//
// **The URL is operator input, and an href is where operator input becomes an injection.**
// `javascript:` in a text field that reaches an `href` is the whole of that attack, so the
// scheme is checked here with an allowlist and the template's templ.URL sanitiser is the
// second layer rather than the only one. Same reasoning as the catalog colour validated
// before it reaches a style attribute — see langBadge.
//
// The `.git` suffix is stripped from the href and left in the text. Every forge worth naming
// serves the browse page at the path *without* it and behaves inconsistently with it — GitHub
// redirects, Gitea 404s on some versions — and the text has to stay exactly what was
// registered, because that is the string git is handed. So the two deliberately differ: what
// is displayed is the fact, what is linked is where a person wants to end up.
type BrowseLink struct {
	// Text is the URL exactly as registered. Always set when a URL exists at all.
	Text string
	// Href is where a browser can open it, and is empty when nothing can.
	Href string
	// Note says why there is no link. Never empty when Href is empty and Text is not — a URL
	// rendered as plain text with no explanation reads as a broken link.
	Note string
}

// Linked reports whether there is somewhere to send a browser.
func (l BrowseLink) Linked() bool { return l.Href != "" }

// browseLink turns a clone URL into a link, or explains why it is not one.
func browseLink(raw string) BrowseLink {
	text := strings.TrimSpace(raw)
	if text == "" {
		return BrowseLink{}
	}
	l := BrowseLink{Text: text}
	lower := strings.ToLower(text)
	switch {
	case strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "http://"):
		// The only two a browser can be sent to. Checked as a prefix on the lowercased
		// string rather than by parsing first, so nothing that fails the check is ever
		// reassembled into a URL.
	case strings.HasPrefix(lower, "ssh://"):
		l.Note = "ssh:// is a clone URL and not a web address, so there is nothing to open here"
		return l
	case !strings.Contains(text, "://") && strings.Contains(text, "@"):
		l.Note = "an scp-style clone URL has no web address, so there is nothing to open here"
		return l
	default:
		l.Note = "only http:// and https:// can be opened in a browser"
		return l
	}

	u, err := url.Parse(text)
	if err != nil || u.Host == "" {
		// A string that starts https:// and does not parse is a typo, and guessing at a link
		// for it would send somebody somewhere they did not ask for.
		l.Note = "this does not parse as a URL, so there is nothing to open here"
		return l
	}
	// Userinfo is dropped from the href, and only from the href.
	//
	// `https://user:token@host/repo.git` is a shape people really do register, and putting it
	// in an anchor puts the token in the browser's history and in whatever the far end logs.
	// The text still shows it, because the text is what was registered and hiding half of it
	// would be the screen editing the fact — but krow does not have to be the thing that
	// sends it anywhere.
	u.User = nil
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	l.Href = u.String()
	return l
}
