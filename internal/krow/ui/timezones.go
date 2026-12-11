package ui

import "slices"

// The time-zone picker's choices.
//
// A curated list rather than the full IANA database, and a list at all rather than the free-text
// field this replaces. Free text collected exactly the mistakes the hint warned against — offsets,
// "CET", "Paris" — each one refused only at save time, by a validator whose error had to teach the
// IANA naming scheme in one sentence. A picker cannot spell a zone wrong, and the validator stays
// where it was for anything that arrives by hand-made POST.
//
// Curated, because the full database is ~430 entries of which most installs use five, and a select
// with 430 rows is a search box pretending to be a list. What is here covers every zone the demo
// data, the docs and an ordinary deployment reach for; a zone outside the list still round-trips —
// see timeZoneSelect, which pins the saved value at the top rather than silently moving the job to
// the nearest offered one.
type timeZoneGroup struct {
	Label string
	Zones []string
}

func timeZoneGroups() []timeZoneGroup {
	return []timeZoneGroup{
		{"Universal", []string{"UTC"}},
		{"Europe", []string{
			"Europe/Paris", "Europe/London", "Europe/Berlin", "Europe/Madrid", "Europe/Rome",
			"Europe/Brussels", "Europe/Amsterdam", "Europe/Zurich", "Europe/Lisbon", "Europe/Dublin",
			"Europe/Stockholm", "Europe/Oslo", "Europe/Copenhagen", "Europe/Warsaw", "Europe/Prague",
			"Europe/Vienna", "Europe/Athens", "Europe/Helsinki", "Europe/Bucharest", "Europe/Istanbul",
			"Europe/Moscow",
		}},
		{"America", []string{
			"America/New_York", "America/Chicago", "America/Denver", "America/Los_Angeles",
			"America/Toronto", "America/Vancouver", "America/Mexico_City", "America/Bogota",
			"America/Lima", "America/Santiago", "America/Sao_Paulo", "America/Argentina/Buenos_Aires",
		}},
		{"Africa & Middle East", []string{
			"Africa/Casablanca", "Africa/Lagos", "Africa/Cairo", "Africa/Johannesburg",
			"Africa/Nairobi", "Asia/Jerusalem", "Asia/Dubai", "Asia/Riyadh",
		}},
		{"Asia", []string{
			"Asia/Karachi", "Asia/Kolkata", "Asia/Dhaka", "Asia/Bangkok", "Asia/Jakarta",
			"Asia/Singapore", "Asia/Hong_Kong", "Asia/Shanghai", "Asia/Taipei", "Asia/Seoul",
			"Asia/Tokyo",
		}},
		{"Oceania", []string{
			"Australia/Perth", "Australia/Brisbane", "Australia/Sydney", "Australia/Melbourne",
			"Pacific/Auckland",
		}},
		// The DOM-TOM as their own group: a deployment scheduling work for La Réunion should not
		// have to know that the IANA files it under "Indian".
		{"France d'outre-mer", []string{
			"America/Guadeloupe", "America/Martinique", "America/Cayenne",
			"Indian/Reunion", "Indian/Mayotte", "Pacific/Noumea", "Pacific/Tahiti",
		}},
	}
}

// knownTimeZone reports whether the picker offers this value, so the select can pin a saved value
// it does not know instead of silently selecting something else — browsers resolve a <select> whose
// current value is absent from its options by picking the first one, which here would quietly move
// a job to UTC on the next save.
func knownTimeZone(zone string) bool {
	for _, g := range timeZoneGroups() {
		if slices.Contains(g.Zones, zone) {
			return true
		}
	}
	return false
}
