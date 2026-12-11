package ui

// The classes editor.js gives the line-number gutter it builds around a code field, written here in
// full because the Tailwind scanner reads the .go and .templ files and never the scripts:
//
//	codewrap flex overflow-hidden rounded-lg border border-line bg-surface focus-within:border-accent [&>textarea]:flex-1 [&>textarea]:rounded-none [&>textarea]:border-0 [&>textarea]:focus-visible:outline-0
//	gutter select-none overflow-hidden border-r border-line bg-surface-2 px-2 py-2 text-right font-mono text-[12.5px] leading-5 text-ink-3 [&>span]:block

// nfBack is where Cancel and Discard go: the list for a new template, the template otherwise.
func nfBack(f Form) string {
	if f.IsNew {
		return "/jobs"
	}
	return f.Action
}
