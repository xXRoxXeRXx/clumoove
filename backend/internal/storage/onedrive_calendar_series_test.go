package storage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func seriesEvent(startUTC, endUTC, zone string, rng outlookRecurrenceRange) outlookEvent {
	return outlookEvent{
		ID:                    "series-1",
		ICalUID:               "uid-1",
		Subject:               "Standup",
		Start:                 &outlookDateTimeTimeZone{DateTime: startUTC, TimeZone: "UTC"},
		End:                   &outlookDateTimeTimeZone{DateTime: endUTC, TimeZone: "UTC"},
		OriginalStartTimeZone: zone,
		Recurrence:            &outlookRecurrence{Pattern: &outlookRecurrencePattern{Type: "daily", Interval: 1}, Range: &rng},
	}
}

func requireICSLines(t *testing.T, ics string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains(ics, line+"\r\n") {
			t.Errorf("ICS is missing %q\n%s", line, ics)
		}
	}
}

func TestOutlookSeriesKeepsLocalTime(t *testing.T) {
	ev := seriesEvent("2024-01-08T08:00:00.0000000", "2024-01-08T09:00:00.0000000", "W. Europe Standard Time", outlookRecurrenceRange{Type: "noEnd"})
	ics, warnings := formatOutlookEventToICS(ev)
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	requireICSLines(t, ics,
		"DTSTART;TZID=Europe/Berlin:20240108T090000",
		"DTEND;TZID=Europe/Berlin:20240108T100000",
		"BEGIN:VTIMEZONE", "TZID:Europe/Berlin",
		"RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU",
		"RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU",
	)

	ev.OriginalStartTimeZone = "tzone://Microsoft/Custom"
	ics, warnings = formatOutlookEventToICS(ev)
	requireICSLines(t, ics, "DTSTART:20240108T080000Z")
	if len(warnings) != 1 || !strings.Contains(warnings[0], "tzone://Microsoft/Custom") {
		t.Fatalf("warnings = %v, want the unrecognized zone reported", warnings)
	}
}

func TestOutlookSeriesUntilUsesSeriesZone(t *testing.T) {
	for _, tc := range []struct {
		name, start, zone, until string
	}{
		{"west of UTC keeps last occurrence", "2024-06-01T01:00:00", "Pacific Standard Time", "20240701T065959Z"},
		{"east of UTC adds no occurrence", "2024-05-31T22:00:00", "E. Australia Standard Time", "20240630T135959Z"},
		{"UTC", "2024-06-01T08:00:00", "UTC", "20240630T235959Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ics, _ := formatOutlookEventToICS(seriesEvent(tc.start, tc.start, tc.zone, outlookRecurrenceRange{Type: "endDate", EndDate: "2024-06-30"}))
			requireICSLines(t, ics, "RRULE:FREQ=DAILY;UNTIL="+tc.until)
		})
	}
}

func TestOutlookSeriesExceptionsAreDownloaded(t *testing.T) {
	master := map[string]any{
		"id": "series-1", "iCalUId": "uid-1", "subject": "Team", "originalStartTimeZone": "Pacific Standard Time",
		"start":      map[string]string{"dateTime": "2024-06-04T01:00:00.0000000", "timeZone": "UTC"},
		"end":        map[string]string{"dateTime": "2024-06-04T02:00:00.0000000", "timeZone": "UTC"},
		"recurrence": map[string]any{"pattern": map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []string{"monday"}}, "range": map[string]any{"type": "noEnd"}},
	}
	exception := func(id, occurrence, originalStart, start, end string) map[string]any {
		return map[string]any{
			"id": id, "iCalUId": "other-uid", "subject": "Team " + id, "occurrenceId": "OID.series-1." + occurrence, "originalStart": originalStart,
			"start": map[string]string{"dateTime": start, "timeZone": "UTC"},
			"end":   map[string]string{"dateTime": end, "timeZone": "UTC"},
		}
	}
	unsupported := false
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1.0/me":
			_, _ = io.WriteString(w, `{"mail":"ada@contoso.test"}`)
		case r.URL.Path == "/v1.0/me/calendars/cal":
			_, _ = io.WriteString(w, `{"id":"cal","isDefaultCalendar":true}`)
		case r.URL.Path == "/v1.0/me/more":
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				exception("paged", "2024-06-24", "", "2024-06-25T03:00:00", "2024-06-25T04:00:00"),
			}})
		case r.URL.Path == "/v1.0/me/calendars/cal/events/series-1" && r.URL.Query().Get("$expand") == "":
			_ = json.NewEncoder(w).Encode(master)
		case r.URL.Path == "/v1.0/me/calendars/cal/events/series-1" && unsupported:
			w.WriteHeader(http.StatusBadRequest)
		case r.URL.Path == "/v1.0/me/calendars/cal/events/series-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                                  "series-1",
				"cancelledOccurrences":                []string{"OID.series-1.2024-06-10"},
				"exceptionOccurrences":                []any{exception("moved", "2024-06-17", "2024-06-18T01:00:00Z", "2024-06-21T01:00:00", "2024-06-21T02:00:00")},
				"exceptionOccurrences@odata.nextLink": server.URL + "/v1.0/me/more",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	provider := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	download := func() (string, []string) {
		t.Helper()
		stream, err := provider.StreamDownload(context.Background(), "calendars", "/cal/series-1.ics")
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		body, _ := io.ReadAll(stream)
		return string(body), stream.(ConversionWarningProvider).ConversionWarnings()
	}

	ics, warnings := download()
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	requireICSLines(t, ics,
		"DTSTART;TZID=America/Los_Angeles:20240603T180000",
		"EXDATE;TZID=America/Los_Angeles:20240610T180000",
		"RECURRENCE-ID;TZID=America/Los_Angeles:20240617T180000",
		"DTSTART;TZID=America/Los_Angeles:20240620T180000",
		"RECURRENCE-ID;TZID=America/Los_Angeles:20240624T180000",
	)
	if strings.Count(ics, "UID:uid-1\r\n") != 3 || strings.Contains(ics, "other-uid") {
		t.Errorf("all components must share the series UID:\n%s", ics)
	}

	unsupported = true
	if _, warnings = download(); len(warnings) != 1 || warnings[0] != warnSeriesExceptionsUnavailable {
		t.Errorf("warnings = %v, want the missing exceptions reported", warnings)
	}
}

func TestOutlookAllDaySeriesExceptions(t *testing.T) {
	ev := seriesEvent("2024-06-03T00:00:00", "2024-06-04T00:00:00", "W. Europe Standard Time", outlookRecurrenceRange{Type: "noEnd"})
	ev.IsAllDay = true
	ev.cancelledOccurrences = []string{"OID.series-1.2024-06-05"}
	changed := ev
	changed.Recurrence, changed.cancelledOccurrences = nil, nil
	changed.OccurrenceID, changed.OriginalStart = "OID.series-1.2024-06-06", "2024-06-05T22:00:00Z"
	ev.exceptionOccurrences = []outlookEvent{changed}
	ics, _ := formatOutlookEventToICS(ev)
	requireICSLines(t, ics, "DTSTART;VALUE=DATE:20240603", "EXDATE;VALUE=DATE:20240605", "RECURRENCE-ID;VALUE=DATE:20240606")
	if strings.Contains(ics, "VTIMEZONE") {
		t.Error("all-day series must not carry a VTIMEZONE")
	}
}

func TestWindowsTimeZonesResolve(t *testing.T) {
	for windows, iana := range windowsTimeZoneMap {
		if _, err := time.LoadLocation(iana); err != nil {
			t.Errorf("%s: %v", windows, err)
		}
	}
}

// Expands each generated VTIMEZONE and compares it with the zone database.
func TestVTimezoneMatchesZoneDatabase(t *testing.T) {
	type observance struct {
		start  time.Time
		offset int
		rule   string
	}
	parseOffset := func(s string) int {
		d, _ := time.Parse("-0700", s)
		_, offset := d.Zone()
		return offset
	}
	for _, name := range []string{"Europe/Berlin", "America/New_York", "Australia/Sydney", "Asia/Jerusalem", "Asia/Kolkata", "Africa/Casablanca", "America/Santiago", "Australia/Lord_Howe"} {
		t.Run(name, func(t *testing.T) {
			zone, ok := resolveICSZone(name)
			if !ok {
				t.Fatal("zone not found")
			}
			from := time.Date(2005, 5, 1, 0, 0, 0, 0, time.UTC)
			var sb strings.Builder
			writeVTimezone(&sb, zone, from)

			var observances []observance
			var cur observance
			var offsetFrom int
			for _, line := range strings.Split(sb.String(), "\r\n") {
				key, value, _ := strings.Cut(line, ":")
				switch key {
				case "DTSTART":
					cur = observance{}
					cur.start, _ = time.Parse("20060102T150405", value)
				case "TZOFFSETFROM":
					offsetFrom = parseOffset(value)
				case "TZOFFSETTO":
					cur.offset = parseOffset(value)
				case "RRULE":
					cur.rule = value
				case "END":
					if value == "VTIMEZONE" {
						continue
					}
					first := cur
					first.start = cur.start.Add(-time.Duration(offsetFrom) * time.Second)
					observances = append(observances, first)
					if cur.rule == "" {
						continue
					}
					last := strings.Contains(cur.rule, "BYDAY=-1")
					for year := cur.start.Year() + 1; year <= 2037; year++ {
						for day := 1; day <= 31; day++ {
							at := time.Date(year, cur.start.Month(), day, cur.start.Hour(), cur.start.Minute(), cur.start.Second(), 0, time.UTC)
							position := (day-1)/7 + 1
							isLast := at.AddDate(0, 0, 7).Month() != at.Month()
							if at.Month() != cur.start.Month() || at.Weekday() != cur.start.Weekday() {
								continue
							}
							if (last && isLast) || (!last && strings.Contains(cur.rule, "BYDAY="+string(rune('0'+position)))) {
								observances = append(observances, observance{start: at.Add(-time.Duration(offsetFrom) * time.Second), offset: cur.offset})
							}
						}
					}
				}
			}
			for at := from; at.Year() < 2037; at = at.Add(37 * time.Hour) {
				var active observance
				for _, o := range observances {
					if !o.start.After(at) && !o.start.Before(active.start) {
						active = o
					}
				}
				if _, want := at.In(zone.loc).Zone(); active.offset != want {
					t.Fatalf("offset at %s = %d, want %d\n%s", at, active.offset, want, sb.String())
				}
			}
		})
	}
}
