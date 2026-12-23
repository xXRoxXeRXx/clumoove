package storage

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // Calendar conversion must not depend on the host's zone database.
)

// icsZone is a resolved time zone with the IANA name used as TZID.
type icsZone struct {
	name string
	loc  *time.Location
}

var icsZoneUTC = icsZone{name: "UTC", loc: time.UTC}

func (z icsZone) isUTC() bool { return z.loc == time.UTC }

// resolveICSZone maps a Windows or IANA zone name to a time zone.
func resolveICSZone(name string) (icsZone, bool) {
	name = strings.Trim(strings.TrimSpace(name), `"`)
	switch strings.ToLower(name) {
	case "utc", "gmt", "etc/utc", "etc/gmt", "tzone://microsoft/utc":
		return icsZoneUTC, true
	}
	if iana, ok := windowsTimeZoneMap[name]; ok {
		name = iana
	} else if !strings.Contains(name, "/") {
		return icsZone{}, false
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return icsZone{}, false
	}
	return icsZone{name: name, loc: loc}, true
}

// formatICSTimeProp renders a timed property in zone.
func formatICSTimeProp(propName string, t time.Time, zone icsZone) string {
	if zone.isUTC() {
		return propName + ":" + t.UTC().Format("20060102T150405Z")
	}
	return fmt.Sprintf("%s;TZID=%s:%s", propName, zone.name, t.In(zone.loc).Format("20060102T150405"))
}

// zoneTransition is one change of UTC offset. onset is the wall-clock time of
// the change in the offset that applied before it, stored as UTC.
type zoneTransition struct {
	onset      time.Time
	offsetFrom int
	offsetTo   int
	name       string
	isDST      bool
}

func (t zoneTransition) sameKind(o zoneTransition) bool {
	return t.offsetFrom == o.offsetFrom && t.offsetTo == o.offsetTo && t.name == o.name && t.isDST == o.isDST
}

// matchesYearlyRule reports whether t falls on the n-th (or last, for -1)
// weekday of the same month and at the same wall-clock time as ref.
func (t zoneTransition) matchesYearlyRule(ref zoneTransition, n int) bool {
	return t.sameKind(ref) &&
		t.onset.Month() == ref.onset.Month() &&
		t.onset.Weekday() == ref.onset.Weekday() &&
		t.onset.Format("150405") == ref.onset.Format("150405") &&
		slices.Contains(weekdayPositions(t.onset), n)
}

func weekdayPositions(t time.Time) []int {
	positions := []int{(t.Day()-1)/7 + 1}
	if t.AddDate(0, 0, 7).Month() != t.Month() {
		positions = append(positions, -1)
	}
	return positions
}

// zoneTransitions lists the offset in effect at from, followed by every offset
// change of loc up to horizon. It samples the zone instead of following
// time.ZoneBounds, whose end does not advance in projected leap years.
func zoneTransitions(loc *time.Location, from, horizon time.Time) []zoneTransition {
	// Shorter than any period between two offset changes in the zone database
	// (the closest are the suspensions of DST during Ramadan).
	const step = 14 * 24 * time.Hour
	observe := func(t time.Time) zoneTransition {
		local := t.In(loc)
		name, offset := local.Zone()
		return zoneTransition{offsetTo: offset, name: name, isDST: local.IsDST()}
	}

	from = from.Truncate(time.Second)
	current := observe(from)
	first := current
	first.offsetFrom = first.offsetTo
	first.onset = from.UTC().Add(time.Duration(first.offsetTo) * time.Second)
	out := []zoneTransition{first}
	for at := from; at.Before(horizon); at = at.Add(step) {
		next := observe(at.Add(step))
		if next == current {
			continue
		}
		seconds := sort.Search(int(step/time.Second), func(i int) bool {
			return observe(at.Add(time.Duration(i)*time.Second)) != current
		})
		change := next
		change.offsetFrom = current.offsetTo
		change.onset = at.UTC().Add(time.Duration(seconds+current.offsetTo) * time.Second)
		out = append(out, change)
		current = next
	}
	return out
}

// writeVTimezone appends the VTIMEZONE for zone covering events from "from" on.
// Offset changes that repeat every year up to the horizon are written as one
// yearly rule; all others are listed individually.
func writeVTimezone(sb *strings.Builder, zone icsZone, from time.Time) {
	const minYearlyRun = 3
	// Announced rule changes are contained in the zone database; past the
	// horizon it only repeats its final yearly rule.
	horizonYear := max(from.Year()+10, 2038)
	horizon := time.Date(horizonYear, time.January, 1, 0, 0, 0, 0, time.UTC)
	transitions := zoneTransitions(zone.loc, from.AddDate(-1, 0, 0), horizon)

	rules := make(map[int]string)
	covered := make(map[int]bool)
	for last := len(transitions) - 1; last >= 0; last-- {
		ref := transitions[last]
		if ref.onset.Year() < horizonYear-1 {
			break
		}
		var best []int
		bestPosition := 0
		for _, position := range weekdayPositions(ref.onset) {
			run := []int{last}
			year := ref.onset.Year()
			for i := last - 1; i >= 0; i-- {
				if transitions[i].onset.Year() == year-1 && transitions[i].matchesYearlyRule(ref, position) {
					run = append(run, i)
					year--
				}
			}
			if len(run) > len(best) {
				best, bestPosition = run, position
			}
		}
		if len(best) < minYearlyRun {
			continue
		}
		weekday := strings.ToUpper(ref.onset.Weekday().String()[:2])
		rules[best[len(best)-1]] = fmt.Sprintf("FREQ=YEARLY;BYMONTH=%d;BYDAY=%d%s", int(ref.onset.Month()), bestPosition, weekday)
		for _, i := range best {
			covered[i] = true
		}
	}

	sb.WriteString("BEGIN:VTIMEZONE\r\nTZID:" + zone.name + "\r\n")
	for i, tr := range transitions {
		rule, hasRule := rules[i]
		if covered[i] && !hasRule {
			continue
		}
		component := "STANDARD"
		if tr.isDST {
			component = "DAYLIGHT"
		}
		sb.WriteString("BEGIN:" + component + "\r\n")
		sb.WriteString("DTSTART:" + tr.onset.Format("20060102T150405") + "\r\n")
		sb.WriteString("TZOFFSETFROM:" + formatICSOffset(tr.offsetFrom) + "\r\n")
		sb.WriteString("TZOFFSETTO:" + formatICSOffset(tr.offsetTo) + "\r\n")
		sb.WriteString("TZNAME:" + tr.name + "\r\n")
		if hasRule {
			sb.WriteString("RRULE:" + rule + "\r\n")
		}
		sb.WriteString("END:" + component + "\r\n")
	}
	sb.WriteString("END:VTIMEZONE\r\n")
}

func formatICSOffset(seconds int) string {
	sign := '+'
	if seconds < 0 {
		sign, seconds = '-', -seconds
	}
	out := fmt.Sprintf("%c%02d%02d", sign, seconds/3600, seconds/60%60)
	if rest := seconds % 60; rest != 0 {
		out += fmt.Sprintf("%02d", rest)
	}
	return out
}

// windowsTimeZoneMap maps Windows zone names to the default (territory "001")
// IANA zone from the Unicode CLDR windowsZones table.
var windowsTimeZoneMap = map[string]string{
	"Dateline Standard Time":          "Etc/GMT+12",
	"UTC-11":                          "Etc/GMT+11",
	"Aleutian Standard Time":          "America/Adak",
	"Hawaiian Standard Time":          "Pacific/Honolulu",
	"Marquesas Standard Time":         "Pacific/Marquesas",
	"Alaskan Standard Time":           "America/Anchorage",
	"UTC-09":                          "Etc/GMT+9",
	"Pacific Standard Time (Mexico)":  "America/Tijuana",
	"UTC-08":                          "Etc/GMT+8",
	"Pacific Standard Time":           "America/Los_Angeles",
	"US Mountain Standard Time":       "America/Phoenix",
	"Mountain Standard Time (Mexico)": "America/Mazatlan",
	"Mountain Standard Time":          "America/Denver",
	"Yukon Standard Time":             "America/Whitehorse",
	"Central America Standard Time":   "America/Guatemala",
	"Central Standard Time":           "America/Chicago",
	"Easter Island Standard Time":     "Pacific/Easter",
	"Central Standard Time (Mexico)":  "America/Mexico_City",
	"Canada Central Standard Time":    "America/Regina",
	"SA Pacific Standard Time":        "America/Bogota",
	"Eastern Standard Time (Mexico)":  "America/Cancun",
	"Eastern Standard Time":           "America/New_York",
	"Haiti Standard Time":             "America/Port-au-Prince",
	"Cuba Standard Time":              "America/Havana",
	"US Eastern Standard Time":        "America/Indiana/Indianapolis",
	"Turks And Caicos Standard Time":  "America/Grand_Turk",
	"Paraguay Standard Time":          "America/Asuncion",
	"Atlantic Standard Time":          "America/Halifax",
	"Venezuela Standard Time":         "America/Caracas",
	"Central Brazilian Standard Time": "America/Cuiaba",
	"SA Western Standard Time":        "America/La_Paz",
	"Pacific SA Standard Time":        "America/Santiago",
	"Newfoundland Standard Time":      "America/St_Johns",
	"Tocantins Standard Time":         "America/Araguaina",
	"E. South America Standard Time":  "America/Sao_Paulo",
	"SA Eastern Standard Time":        "America/Cayenne",
	"Argentina Standard Time":         "America/Argentina/Buenos_Aires",
	"Greenland Standard Time":         "America/Godthab",
	"Montevideo Standard Time":        "America/Montevideo",
	"Magallanes Standard Time":        "America/Punta_Arenas",
	"Saint Pierre Standard Time":      "America/Miquelon",
	"Bahia Standard Time":             "America/Bahia",
	"UTC-02":                          "Etc/GMT+2",
	"Azores Standard Time":            "Atlantic/Azores",
	"Cape Verde Standard Time":        "Atlantic/Cape_Verde",
	"UTC":                             "UTC",
	"GMT Standard Time":               "Europe/London",
	"Greenwich Standard Time":         "Atlantic/Reykjavik",
	"Sao Tome Standard Time":          "Africa/Sao_Tome",
	"Morocco Standard Time":           "Africa/Casablanca",
	"W. Europe Standard Time":         "Europe/Berlin",
	"Central Europe Standard Time":    "Europe/Budapest",
	"Romance Standard Time":           "Europe/Paris",
	"Central European Standard Time":  "Europe/Warsaw",
	"W. Central Africa Standard Time": "Africa/Lagos",
	"Jordan Standard Time":            "Asia/Amman",
	"GTB Standard Time":               "Europe/Bucharest",
	"Middle East Standard Time":       "Asia/Beirut",
	"Egypt Standard Time":             "Africa/Cairo",
	"E. Europe Standard Time":         "Europe/Chisinau",
	"Syria Standard Time":             "Asia/Damascus",
	"West Bank Standard Time":         "Asia/Hebron",
	"South Africa Standard Time":      "Africa/Johannesburg",
	"FLE Standard Time":               "Europe/Kyiv",
	"Israel Standard Time":            "Asia/Jerusalem",
	"South Sudan Standard Time":       "Africa/Juba",
	"Kaliningrad Standard Time":       "Europe/Kaliningrad",
	"Sudan Standard Time":             "Africa/Khartoum",
	"Libya Standard Time":             "Africa/Tripoli",
	"Namibia Standard Time":           "Africa/Windhoek",
	"Arabic Standard Time":            "Asia/Baghdad",
	"Turkey Standard Time":            "Europe/Istanbul",
	"Arab Standard Time":              "Asia/Riyadh",
	"Belarus Standard Time":           "Europe/Minsk",
	"Russian Standard Time":           "Europe/Moscow",
	"E. Africa Standard Time":         "Africa/Nairobi",
	"Volgograd Standard Time":         "Europe/Volgograd",
	"Iran Standard Time":              "Asia/Tehran",
	"Arabian Standard Time":           "Asia/Dubai",
	"Astrakhan Standard Time":         "Europe/Astrakhan",
	"Azerbaijan Standard Time":        "Asia/Baku",
	"Russia Time Zone 3":              "Europe/Samara",
	"Mauritius Standard Time":         "Indian/Mauritius",
	"Saratov Standard Time":           "Europe/Saratov",
	"Georgian Standard Time":          "Asia/Tbilisi",
	"Caucasus Standard Time":          "Asia/Yerevan",
	"Afghanistan Standard Time":       "Asia/Kabul",
	"West Asia Standard Time":         "Asia/Tashkent",
	"Qyzylorda Standard Time":         "Asia/Qyzylorda",
	"Ekaterinburg Standard Time":      "Asia/Yekaterinburg",
	"Pakistan Standard Time":          "Asia/Karachi",
	"India Standard Time":             "Asia/Kolkata",
	"Sri Lanka Standard Time":         "Asia/Colombo",
	"Nepal Standard Time":             "Asia/Kathmandu",
	"Central Asia Standard Time":      "Asia/Bishkek",
	"Bangladesh Standard Time":        "Asia/Dhaka",
	"Omsk Standard Time":              "Asia/Omsk",
	"Myanmar Standard Time":           "Asia/Yangon",
	"SE Asia Standard Time":           "Asia/Bangkok",
	"Altai Standard Time":             "Asia/Barnaul",
	"W. Mongolia Standard Time":       "Asia/Hovd",
	"North Asia Standard Time":        "Asia/Krasnoyarsk",
	"N. Central Asia Standard Time":   "Asia/Novosibirsk",
	"Tomsk Standard Time":             "Asia/Tomsk",
	"China Standard Time":             "Asia/Shanghai",
	"North Asia East Standard Time":   "Asia/Irkutsk",
	"Singapore Standard Time":         "Asia/Singapore",
	"W. Australia Standard Time":      "Australia/Perth",
	"Taipei Standard Time":            "Asia/Taipei",
	"Ulaanbaatar Standard Time":       "Asia/Ulaanbaatar",
	"Aus Central W. Standard Time":    "Australia/Eucla",
	"Transbaikal Standard Time":       "Asia/Chita",
	"Tokyo Standard Time":             "Asia/Tokyo",
	"North Korea Standard Time":       "Asia/Pyongyang",
	"Korea Standard Time":             "Asia/Seoul",
	"Yakutsk Standard Time":           "Asia/Yakutsk",
	"Cen. Australia Standard Time":    "Australia/Adelaide",
	"AUS Central Standard Time":       "Australia/Darwin",
	"E. Australia Standard Time":      "Australia/Brisbane",
	"AUS Eastern Standard Time":       "Australia/Sydney",
	"West Pacific Standard Time":      "Pacific/Port_Moresby",
	"Tasmania Standard Time":          "Australia/Hobart",
	"Vladivostok Standard Time":       "Asia/Vladivostok",
	"Lord Howe Standard Time":         "Australia/Lord_Howe",
	"Bougainville Standard Time":      "Pacific/Bougainville",
	"Russia Time Zone 10":             "Asia/Srednekolymsk",
	"Magadan Standard Time":           "Asia/Magadan",
	"Norfolk Standard Time":           "Pacific/Norfolk",
	"Sakhalin Standard Time":          "Asia/Sakhalin",
	"Central Pacific Standard Time":   "Pacific/Guadalcanal",
	"Russia Time Zone 11":             "Asia/Kamchatka",
	"New Zealand Standard Time":       "Pacific/Auckland",
	"UTC+12":                          "Etc/GMT-12",
	"Fiji Standard Time":              "Pacific/Fiji",
	"Chatham Islands Standard Time":   "Pacific/Chatham",
	"UTC+13":                          "Etc/GMT-13",
	"Tonga Standard Time":             "Pacific/Tongatapu",
	"Samoa Standard Time":             "Pacific/Apia",
	"Line Islands Standard Time":      "Pacific/Kiritimati",
}
