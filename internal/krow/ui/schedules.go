package ui

import (
	"net/http"

	"krow/internal/krow/cronspec"
	"krow/internal/krow/model"
)

// The Schedules screen: every job that runs on a cron, with when it next fires.
//
// A view and not an object. A schedule is a field of a job — the CronJob's own spec — so there is nothing
// to create here and nothing stored for it: this is the Jobs list read through a different question, "what
// is going to run, and when". The next run is computed on every read for the reason the job page gives:
// nothing triggers on it, and a stored "next run" goes stale the moment the cron is edited anywhere else.

// ScheduleRow is one scheduled job.
type ScheduleRow struct {
	Name, DisplayName string
	Cron, TimeZone    string
	// Next is the next firing, or "—" when the cron does not parse (a git-declared job can carry one the
	// screens would have refused) or the job is suspended and will not fire.
	Next      string
	next      int64
	Suspended bool
	// Editable is false for a job git declares: suspending it here writes a row the next reconcile
	// restores, so the button is not offered — the same rule as on the job's own page.
	Editable bool
}

// SchedulesView is the screen.
type SchedulesView struct {
	Rows       []ScheduleRow
	Table      Table
	Notice     string
	NoticeKind string
}

var scheduleColumns = sortColumns{def: "next", columns: map[string]bool{"name": false, "next": false, "cron": false}}

func (s *Server) schedules(w http.ResponseWriter, r *http.Request) {
	defs, err := s.Defs.List(r.Context(), "", s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	now := s.Now()
	var rows []ScheduleRow
	for _, d := range defs {
		sc := d.Spec.Schedule
		if sc == nil {
			continue
		}
		row := ScheduleRow{
			Name: d.Name, DisplayName: firstNonEmpty(d.Spec.DisplayName, d.Name),
			Cron: sc.Cron, TimeZone: firstNonEmpty(sc.TimeZone, "UTC"),
			Next: "—", Suspended: d.Spec.Suspend,
		}
		row.Editable = true
		// A suspended job sorts after every one that will fire, by the largest key there is.
		row.next = 1<<63 - 1
		if !d.Spec.Suspend {
			if sched, err := cronspec.Parse(sc.Cron, sc.TimeZone); err == nil {
				if next := sched.Next(now, 1); len(next) == 1 {
					row.Next = next[0].Format("Mon 2 Jan 15:04 MST")
					row.next = next[0].UnixMilli()
				}
			}
		}
		rows = append(rows, row)
	}
	table := newTable("/schedules", r.URL.Query(), scheduleColumns)
	name := func(r ScheduleRow) string { return r.Name }
	switch table.Sort.Key {
	case "name":
		sortRows(rows, table.Sort.Desc, name, name)
	case "cron":
		sortRows(rows, table.Sort.Desc, func(r ScheduleRow) string { return r.Cron }, name)
	default:
		sortRows(rows, table.Sort.Desc, func(r ScheduleRow) int64 { return r.next }, name)
	}
	v := SchedulesView{Rows: rows, Table: table}
	v.Notice, v.NoticeKind = outcomeNotice(r.URL.Query())
	if job := r.URL.Query().Get("job"); job != "" && v.Notice != "" {
		v.Notice = job + ": " + v.Notice
	}
	s.render(w, r, NextSchedulesPage(s.nav(r, "Schedules", "schedules"), v))
}

// canSuspend is the role the suspend route requires, for the button.
func canSuspend(nav Nav) bool { return nav.Can(model.RoleOperator) }
