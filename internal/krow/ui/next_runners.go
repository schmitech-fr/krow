package ui

// runnerWindows is the time-window switch of the Runner pods screen; its links keep the filter.
func runnerWindows(v RunnersView) []segItem {
	out := make([]segItem, 0, len(v.Windows))
	for _, w := range v.Windows {
		out = append(out, segItem{Label: w.Label, Href: runnersHref(v.Filter, w.Key), Active: w.Key == v.Window.Key})
	}
	return out
}
