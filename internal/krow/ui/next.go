package ui

// The interface: a shell and a kit of templ components styled with Tailwind utilities (next_kit.templ),
// and one template per screen in next_*.templ. theme/theme.css holds the tokens; assets/next.css is
// generated from it by hack/css.sh and committed. Routes, form fields and the hooks live.js,
// confirm.js and editor.js look for are those the handlers and scripts have always used.

import (
	"strings"

	"github.com/a-h/templ"

	"krow/internal/krow/model"
)

// tone maps the classes the view models already carry ("ok", "fail", "warn", "muted"…) onto the
// kit's four colours, so no view model had to change for the port.
func tone(class string) string {
	switch {
	case strings.Contains(class, "ok"), strings.Contains(class, "succeeded"):
		return "ok"
	case strings.Contains(class, "fail"), strings.Contains(class, "err"):
		return "fail"
	case strings.Contains(class, "warn"), strings.Contains(class, "unknown"), strings.Contains(class, "running"), strings.Contains(class, "active"):
		return "warn"
	case strings.Contains(class, "info"):
		return "info"
	}
	return "muted"
}

// badgeClass is the pill for a tone. Written out in full: Tailwind finds classes by scanning the
// source, so a class assembled from pieces at runtime is a class that is never generated.
func badgeClass(t string) string {
	switch t {
	case "ok":
		return "bg-ok/10 text-ok ring-ok/20"
	case "fail":
		return "bg-fail/10 text-fail ring-fail/20"
	case "warn":
		return "bg-warn/10 text-warn ring-warn/25"
	case "info":
		return "bg-info/10 text-info ring-info/20"
	case "accent":
		return "bg-accent/10 text-accent ring-accent/20"
	}
	return "bg-sunken text-ink-2 ring-line"
}

func dotClass(t string) string {
	switch t {
	case "ok":
		return "bg-ok"
	case "fail":
		return "bg-fail"
	case "warn":
		return "bg-warn"
	case "info":
		return "bg-info"
	}
	return "bg-ink-3"
}

// icons are Lucide's outlines (ISC licence), inlined: no icon font, no request, no CDN.
var icons = map[string]string{
	"dashboard":  `<rect x="3" y="3" width="7" height="9" rx="1"/><rect x="14" y="3" width="7" height="5" rx="1"/><rect x="14" y="12" width="7" height="9" rx="1"/><rect x="3" y="16" width="7" height="5" rx="1"/>`,
	"jobs":       `<path d="M22 12h-4l-3 9L9 3l-3 9H2"/>`,
	"calendar":   `<rect x="3" y="4" width="18" height="18" rx="2"/><path d="M16 2v4M8 2v4M3 10h18"/>`,
	"stream":     `<path d="M3 12h4l3-9 4 18 3-9h4"/>`,
	"templates":  `<path d="M14.5 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7.5L14.5 2z"/><path d="M14 2v6h6M8 13h8M8 17h5"/>`,
	"sparkles":   `<path d="m12 3-1.9 5.8a2 2 0 0 1-1.3 1.3L3 12l5.8 1.9a2 2 0 0 1 1.3 1.3L12 21l1.9-5.8a2 2 0 0 1 1.3-1.3L21 12l-5.8-1.9a2 2 0 0 1-1.3-1.3Z"/>`,
	"git":        `<circle cx="6" cy="6" r="3"/><circle cx="6" cy="18" r="3"/><circle cx="18" cy="8" r="3"/><path d="M6 9v6M18 11c0 4-6 3-9 6"/>`,
	"key":        `<circle cx="7.5" cy="15.5" r="5.5"/><path d="m21 2-9.6 9.6M15.5 7.5l3 3L22 7l-3-3"/>`,
	"server":     `<rect x="2" y="2" width="20" height="8" rx="2"/><rect x="2" y="14" width="20" height="8" rx="2"/><path d="M6 6h.01M6 18h.01"/>`,
	"box":        `<path d="M21 8a2 2 0 0 0-1-1.7l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.7l7 4a2 2 0 0 0 2 0l7-4a2 2 0 0 0 1-1.7Z"/><path d="m3.3 7 8.7 5 8.7-5M12 22V12"/>`,
	"building":   `<rect x="4" y="2" width="16" height="20" rx="2"/><path d="M9 22v-4h6v4M8 6h.01M16 6h.01M12 6h.01M12 10h.01M12 14h.01M16 10h.01M16 14h.01M8 10h.01M8 14h.01"/>`,
	"contrast":   `<circle cx="12" cy="12" r="9"/><path d="M12 3a9 9 0 0 1 0 18z" fill="currentColor"/>`,
	"users":      `<path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2"/><circle cx="9" cy="7" r="4"/><path d="M22 21v-2a4 4 0 0 0-3-3.9M16 3.1a4 4 0 0 1 0 7.8"/>`,
	"search":     `<circle cx="11" cy="11" r="8"/><path d="m21 21-4.3-4.3"/>`,
	"rocket":     `<path d="M4.5 16.5c-1.5 1.3-2 5-2 5s3.7-.5 5-2c.7-.8.7-2.1-.1-2.9a2.2 2.2 0 0 0-2.9-.1z"/><path d="m12 15-3-3a22 22 0 0 1 2-3.9A12.9 12.9 0 0 1 22 2c0 2.7-.8 7.5-6 11a22.4 22.4 0 0 1-4 2z"/><path d="M9 12H4s.6-3 2-4c1.6-1.1 5 0 5 0M12 15v5s3-.6 4-2c1.1-1.6 0-5 0-5"/>`,
	"play":       `<path d="m6 3 14 9-14 9V3z"/>`,
	"stop":       `<rect x="5" y="5" width="14" height="14" rx="2"/>`,
	"check":      `<path d="M20 6 9 17l-5-5"/>`,
	"x":          `<path d="M18 6 6 18M6 6l12 12"/>`,
	"alert":      `<path d="m21.7 18-8-14a2 2 0 0 0-3.4 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.7-3Z"/><path d="M12 9v4M12 17h.01"/>`,
	"clock":      `<circle cx="12" cy="12" r="10"/><path d="M12 6v6l4 2"/>`,
	"menu":       `<path d="M4 6h16M4 12h16M4 18h16"/>`,
	"chevron":    `<path d="m9 18 6-6-6-6"/>`,
	"chevdown":   `<path d="m6 9 6 6 6-6"/>`,
	"chevup":     `<path d="m18 15-6-6-6 6"/>`,
	"copy":       `<rect x="9" y="9" width="13" height="13" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/>`,
	"rotate":     `<path d="M3 12a9 9 0 1 0 9-9 9.8 9.8 0 0 0-6.7 2.7L3 8"/><path d="M3 3v5h5"/>`,
	"pencil":     `<path d="M17 3a2.8 2.8 0 1 1 4 4L7.5 20.5 2 22l1.5-5.5Z"/>`,
	"more":       `<circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/><circle cx="5" cy="12" r="1"/>`,
	"terminal":   `<path d="m4 17 6-6-6-6M12 19h8"/>`,
	"plus":       `<path d="M12 5v14M5 12h14"/>`,
	"filter":     `<path d="M22 3H2l8 9.5V19l4 2v-8.5Z"/>`,
	"download":   `<path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4M7 10l5 5 5-5M12 15V3"/>`,
	"bell":       `<path d="M6 8a6 6 0 0 1 12 0c0 7 3 9 3 9H3s3-2 3-9M10.3 21a1.9 1.9 0 0 0 3.4 0"/>`,
	"code":       `<path d="m16 18 6-6-6-6M8 6l-6 6 6 6"/>`,
	"list":       `<path d="M8 6h13M8 12h13M8 18h13M3 6h.01M3 12h.01M3 18h.01"/>`,
	"zap":        `<path d="M13 2 3 14h9l-1 8 10-12h-9l1-8z"/>`,
	"pause":      `<rect x="6" y="4" width="4" height="16" rx="1"/><rect x="14" y="4" width="4" height="16" rx="1"/>`,
	"shield":     `<path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10"/>`,
	"external":   `<path d="M15 3h6v6M10 14 21 3M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/>`,
	"logout":     `<path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4M16 17l5-5-5-5M21 12H9"/>`,
	"hash":       `<path d="M4 9h16M4 15h16M10 3 8 21M16 3l-2 18"/>`,
	"layers":     `<path d="m12 2 10 5-10 5L2 7l10-5zM2 17l10 5 10-5M2 12l10 5 10-5"/>`,
	"info":       `<circle cx="12" cy="12" r="10"/><path d="M12 16v-4M12 8h.01"/>`,
	"trash":      `<path d="M3 6h18M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2M10 11v6M14 11v6"/>`,
	"arrowright": `<path d="M5 12h14M12 5l7 7-7 7"/>`,
	"skip":       `<circle cx="12" cy="12" r="9"/><path d="m5.6 5.6 12.8 12.8"/>`,
}

// icon renders one of the icons above at the size its class gives it.
func icon(name, class string) templ.Component {
	if class == "" {
		class = "size-4"
	}
	return templ.Raw(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" class="shrink-0 ` + class + `">` + icons[name] + `</svg>`)
}

// cronHuman says the common cron shapes in words. The expression is still shown beside it: this
// is a reading aid, never a replacement — the CronJob runs the expression, not the sentence.
func cronHuman(expr string) string {
	f := strings.Fields(expr)
	if len(f) < 5 {
		return ""
	}
	min, hour, dom, mon, dow := f[0], f[1], f[2], f[3], f[4]
	num := func(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }
	pad := func(s string) string {
		if len(s) == 1 {
			return "0" + s
		}
		return s
	}
	switch {
	case strings.HasPrefix(min, "*/") && hour == "*" && dom == "*" && mon == "*" && dow == "*":
		return "Every " + min[2:] + " minutes"
	case num(min) && hour == "*" && dom == "*" && mon == "*" && dow == "*":
		return "Hourly at :" + pad(min)
	case num(min) && num(hour) && dom == "*" && mon == "*" && dow == "*":
		return "Daily at " + pad(hour) + ":" + pad(min)
	case num(min) && num(hour) && dom == "*" && mon == "*" && dow == "1-5":
		return "Weekdays at " + pad(hour) + ":" + pad(min)
	case num(min) && num(hour) && dom == "*" && mon == "*" && num(dow):
		days := []string{"Sundays", "Mondays", "Tuesdays", "Wednesdays", "Thursdays", "Fridays", "Saturdays", "Sundays"}
		d := int(dow[0] - '0')
		if len(dow) == 1 && d < len(days) {
			return days[d] + " at " + pad(hour) + ":" + pad(min)
		}
	case num(min) && num(hour) && num(dom) && dow == "*":
		if mon == "*" {
			return "Monthly on day " + dom + " at " + pad(hour) + ":" + pad(min)
		}
		return "Day " + dom + " of months " + mon + " at " + pad(hour) + ":" + pad(min)
	}
	return ""
}

// initials is the avatar text for a name.
func initials(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "?"
	}
	parts := strings.Fields(s)
	if len(parts) >= 2 {
		return strings.ToUpper(string([]rune(parts[0])[:1]) + string([]rune(parts[1])[:1]))
	}
	r := []rune(s)
	if len(r) >= 2 {
		return strings.ToUpper(string(r[:2]))
	}
	return strings.ToUpper(s)
}

// chipStyle tints a runtime monogram with the catalog colour. The colour is strict hex, checked
// by the catalog loader before it can reach a style attribute.
func chipStyle(b Badge) string {
	if b.Color == "" {
		return "background: var(--k-sunken); color: var(--k-ink-2)"
	}
	return "background: color-mix(in srgb, " + b.Color + " 16%, transparent); color: color-mix(in srgb, " + b.Color + " 80%, var(--k-ink))"
}

func windowItems(v DashboardView) []segItem {
	out := make([]segItem, 0, len(v.Windows))
	for _, w := range v.Windows {
		out = append(out, segItem{Label: w.Label, Href: "/?window=" + w.Key, Active: w.Key == v.Window.Key})
	}
	return out
}

func meterTone(pct float64) string {
	switch {
	case pct >= 95:
		return "bg-ok"
	case pct >= 75:
		return "bg-warn"
	}
	return "bg-fail"
}

func valueTone(class string) string {
	switch tone(class) {
	case "fail":
		return "text-fail"
	case "warn":
		return "text-warn"
	}
	return "text-ink"
}

// btnClass is a button's look by weight. One height (h-9) for all three, so a row of mixed buttons
// lines up. Written out in full for the Tailwind scanner.
func btnClass(variant string) string {
	const base = "inline-flex h-9 shrink-0 items-center justify-center gap-2 whitespace-nowrap rounded-lg px-3.5 text-[13.5px] font-medium focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent "
	switch variant {
	case "primary":
		return base + "bg-accent text-on-accent shadow-sm hover:bg-accent-2"
	case "danger":
		return base + "border border-fail/30 bg-fail/10 text-fail hover:bg-fail/15"
	}
	return base + "border border-line bg-surface text-ink shadow-[0_1px_1px_rgb(0_0_0/0.03)] hover:bg-surface-2"
}

// rowAction is one entry of a row's ⋯ menu (and of its right-click menu, which is the same list).
// A Post entry is a form, so confirm.js and the server's own confirmation apply to it unchanged.
type rowAction struct {
	Label, Icon, Href string
	Post, Danger      bool
	// Divider draws a line above the entry: the destructive ones sit apart.
	Divider bool
	// Fields are the hidden inputs a Post entry submits, in order.
	Fields [][2]string
	// Launch makes the entry open the launch dialog instead of navigating; see launchAttrs.
	Launch bool
	// Dialog is the id of a formDialog on the page the entry opens instead of navigating.
	Dialog string
}

func menuItemClass(danger bool) string {
	if danger {
		return "flex w-full items-center gap-2.5 px-3 py-1.5 text-left text-[13px] text-fail hover:bg-fail/10"
	}
	return "flex w-full items-center gap-2.5 px-3 py-1.5 text-left text-[13px] text-ink hover:bg-sunken [&_svg]:text-ink-3"
}

func noticeTone(kind string) string {
	switch kind {
	case "error":
		return "border-fail/30 bg-fail/10 text-fail"
	case "ok":
		return "border-ok/30 bg-ok/10 text-ok"
	}
	return "border-warn/30 bg-warn/10 text-ink"
}

// nonSame is a unless it only repeats b: a display name equal to the technical name says nothing twice.
func nonSame(a, b string) string {
	if a == b {
		return ""
	}
	return a
}

// accountActions is an account row's ⋯ menu: edit and reset in a dialog, delete (by name) apart.
func accountActions(v AdminView, row AccountRow) []rowAction {
	out := []rowAction{
		{Label: "Edit", Icon: "pencil", Dialog: "acct-edit-" + row.Account.UID},
		{Label: "Reset password", Icon: "shield", Dialog: "acct-pw-" + row.Account.UID},
	}
	if row.Account.UID != v.SelfID {
		out = append(out, rowAction{Label: "Delete", Icon: "trash", Href: "/admin/accounts/" + row.Account.UID + "/delete", Post: true, Danger: true, Divider: true})
	}
	return out
}

// roleTone colours a role: admin stands out, the others stay quiet.
func roleTone(r model.Role) string {
	if r == model.RoleAdmin {
		return "accent"
	}
	return "muted"
}
