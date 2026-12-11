package ui

// scheduleActions is a schedule row's menu. Enable and Disable post to the same route, with the
// same fields, as the classic screen's buttons, and come back to this list.
func scheduleActions(nav Nav, r ScheduleRow) []rowAction {
	out := []rowAction{{Label: "Open template", Icon: "templates", Href: jobURL(r.Name)}}
	if nav.Can("operator") {
		out = append(out, rowAction{Label: "Launch", Icon: "rocket", Href: jobURL(r.Name, "launch")})
	}
	if r.Editable && canSuspend(nav) {
		a := rowAction{Icon: "pause", Href: jobURL(r.Name, "suspend"), Post: true, Divider: true,
			Fields: [][2]string{{"back", "schedules"}}}
		if r.Suspended {
			a.Label, a.Icon = "Enable", "play"
			a.Fields = append(a.Fields, [2]string{"suspend", "false"})
		} else {
			a.Label = "Disable"
			a.Fields = append(a.Fields, [2]string{"suspend", "true"})
		}
		out = append(out, a)
	}
	return out
}
