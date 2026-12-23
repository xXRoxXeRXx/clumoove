package storage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/api/calendar/v3"
)

const recurringICS = "BEGIN:VCALENDAR\r\n" +
	"BEGIN:VTIMEZONE\r\nTZID:Europe/Berlin\r\nBEGIN:STANDARD\r\nDTSTART:20231029T030000\r\nRRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
	"BEGIN:VEVENT\r\nUID:series\r\nSUMMARY:Stand-up\r\n" +
	"DTSTART;TZID=W. Europe Standard Time:20240108T090000\r\nDTEND;TZID=Europe/Berlin:20240108T093000\r\n" +
	"RRULE:FREQ=WEEKLY;COUNT=52\r\nEXDATE;TZID=W. Europe Standard Time:20240115T090000\r\n" +
	"ATTENDEE;CN=\"Hopper: Grace; Dr.\";ROLE=OPT-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:grace@contoso.test\r\n" +
	"BEGIN:VALARM\r\nACTION:DISPLAY\r\nTRIGGER:-PT15M\r\nDESCRIPTION:Reminder\r\nEND:VALARM\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:series\r\nRECURRENCE-ID;TZID=Europe/Berlin:20240122T090000\r\nSUMMARY:Moved\r\n" +
	"DTSTART;TZID=Europe/Berlin:20240125T090000\r\nDTEND;TZID=Europe/Berlin:20240125T093000\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func TestParseICSKeepsSeriesDetails(t *testing.T) {
	ics, err := parseICS(strings.NewReader(recurringICS))
	if err != nil {
		t.Fatal(err)
	}
	ev := ics.event
	if ev.Summary != "Stand-up" || ev.Description != "" {
		t.Errorf("summary = %q, description = %q", ev.Summary, ev.Description)
	}
	if ev.Start.DateTime != "2024-01-08T09:00:00+01:00" || ev.Start.TimeZone != "Europe/Berlin" || ev.End.DateTime != "2024-01-08T09:30:00+01:00" {
		t.Errorf("start = %+v, end = %+v", ev.Start, ev.End)
	}
	if want := []string{"RRULE:FREQ=WEEKLY;COUNT=52", "EXDATE;TZID=Europe/Berlin:20240115T090000"}; !reflect.DeepEqual(ev.Recurrence, want) {
		t.Errorf("recurrence = %q, want %q", ev.Recurrence, want)
	}
	if len(ev.Attendees) != 1 || ev.Attendees[0].Email != "grace@contoso.test" || ev.Attendees[0].DisplayName != "Hopper: Grace; Dr." ||
		!ev.Attendees[0].Optional || ev.Attendees[0].ResponseStatus != "accepted" {
		t.Errorf("attendees = %+v", ev.Attendees)
	}
	if ev.Reminders == nil || len(ev.Reminders.Overrides) != 1 || ev.Reminders.Overrides[0].Minutes != 15 {
		t.Errorf("reminders = %+v", ev.Reminders)
	}
	if len(ics.overrides) != 1 || ics.overrides[0].recurrenceID.DateTime != "2024-01-22T09:00:00+01:00" || ics.overrides[0].event.Summary != "Moved" {
		t.Errorf("overrides = %+v", ics.overrides)
	}
}

func TestNormalizeICSUntil(t *testing.T) {
	berlin := &calendar.EventDateTime{DateTime: "x", TimeZone: "Europe/Berlin"}
	for _, tc := range []struct {
		until string
		start *calendar.EventDateTime
		want  string
	}{
		{"20240630T215959Z", berlin, "20240630T215959Z"},
		{"20240630T235959", berlin, "20240630T215959Z"},
		{"20240630", berlin, "20240630T215959Z"},
		{"20240630T235959Z", &calendar.EventDateTime{Date: "2024-01-01"}, "20240630"},
	} {
		if got := normalizeICSUntil(tc.until, tc.start); got != tc.want {
			t.Errorf("normalizeICSUntil(%s) = %s, want %s", tc.until, got, tc.want)
		}
	}
}

func TestParseICSReminder(t *testing.T) {
	for value, want := range map[string]int64{"-PT15M": 15, "-P1DT2H": 1560, "PT0S": 0, "-P9W": googleMaxReminderMinutes, "PT5M": -1, "20240101T000000Z": -1} {
		got, ok := parseICSReminder(icsLine{value: value})
		if !ok {
			got = -1
		}
		if got != want {
			t.Errorf("parseICSReminder(%s) = %d, want %d", value, got, want)
		}
	}
}

func TestGoogleCalendarUploadWritesSeriesWithoutNotifyingGuests(t *testing.T) {
	for _, exists := range []bool{false, true} {
		var calls []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			path := r.URL.Path[strings.Index(r.URL.Path, "/events")+len("/events"):]
			if r.Method != http.MethodGet {
				calls = append(calls, r.Method+" "+path)
				if path != "/import" && r.URL.Query().Get("sendUpdates") != "none" {
					t.Errorf("%s %s may notify guests", r.Method, path)
				}
			}
			switch {
			case r.Method == http.MethodGet && path == "" && exists:
				_, _ = w.Write([]byte(`{"items":[{"id":"stored_1","recurringEventId":"stored"},{"id":"stored"}]}`))
			case r.Method == http.MethodGet && path == "":
				_, _ = w.Write([]byte(`{"items":[]}`))
			case r.Method == http.MethodGet && path == "/stored/instances":
				if got := r.URL.Query().Get("originalStart"); got != "2024-01-22T09:00:00+01:00" {
					t.Errorf("originalStart = %q", got)
				}
				_, _ = w.Write([]byte(`{"items":[{"id":"stored_0","originalStartTime":{"dateTime":"2024-01-08T09:00:00+01:00"}},{"id":"stored_1","recurringEventId":"stored","originalStartTime":{"dateTime":"2024-01-22T08:00:00Z"}}]}`))
			case path == "/stored_1":
				var ev calendar.Event
				_ = json.NewDecoder(r.Body).Decode(&ev)
				if ev.Summary != "Moved" || ev.Start.DateTime != "2024-01-25T09:00:00+01:00" {
					t.Errorf("occurrence update = %+v", ev)
				}
				_, _ = w.Write([]byte(`{"id":"stored_1"}`))
			default:
				_, _ = w.Write([]byte(`{"id":"stored"}`))
			}
		}))
		p := newGoogleTestProvider(t, server.URL+"/")
		err := p.StreamUpload(context.Background(), "calendars", "/cal/series.ics", strings.NewReader(recurringICS), 0)
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"POST /import", "PUT /stored_1"}
		if exists {
			want = []string{"PUT /stored", "PUT /stored_1"}
		}
		if !reflect.DeepEqual(calls, want) {
			t.Errorf("exists=%v: calls = %q, want %q", exists, calls, want)
		}
	}
}

func uploadTestICS(t *testing.T, events string, instances string) (warnings []string, writes []calendar.Event) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method != http.MethodGet:
			var ev calendar.Event
			_ = json.NewDecoder(r.Body).Decode(&ev)
			writes = append(writes, ev)
			_, _ = w.Write([]byte(`{"id":"stored"}`))
		case strings.HasSuffix(r.URL.Path, "/instances"):
			_, _ = w.Write([]byte(instances))
		default:
			_, _ = w.Write([]byte(`{"items":[]}`))
		}
	}))
	defer server.Close()
	p := newGoogleTestProvider(t, server.URL+"/")
	warnings, err := p.UploadRecord(context.Background(), "calendars", "/cal/e.ics", strings.NewReader("BEGIN:VCALENDAR\r\n"+events+"END:VCALENDAR\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	return warnings, writes
}

func TestGoogleCalendarUploadKeepsAllOccurrencesWithoutSeries(t *testing.T) {
	occurrence := func(id, extra string) string {
		return "BEGIN:VEVENT\r\nUID:u\r\nRECURRENCE-ID:" + id + "\r\nDTSTART:" + id + "\r\nDTEND:" + id + "\r\n" + extra + "END:VEVENT\r\n"
	}
	warnings, writes := uploadTestICS(t, occurrence("20240108T080000Z", "")+occurrence("20240122T080000Z", "")+occurrence("20240129T080000Z", "STATUS:CANCELLED\r\n"), "")
	if len(writes) != 2 || writes[0].ICalUID != "u-20240108T080000Z" || writes[1].ICalUID != "u-20240122T080000Z" {
		t.Errorf("writes = %+v, want both dates with their own UID", writes)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "20240129T080000Z") {
		t.Errorf("warnings = %q", warnings)
	}
}

func TestGoogleCalendarUploadReportsUnmatchedOccurrences(t *testing.T) {
	const master = "BEGIN:VEVENT\r\nUID:u\r\nDTSTART:20240108T080000Z\r\nDTEND:20240108T090000Z\r\nRRULE:FREQ=WEEKLY\r\nEND:VEVENT\r\n"
	const first = `{"items":[{"id":"stored_0","originalStartTime":{"dateTime":"2024-01-08T08:00:00Z"}}]}`
	for id, instances := range map[string]string{
		"20240122T0900":    first, // malformed
		"20240122":         first, // date in a timed series
		"20240122T080000Z": first, // different occurrence returned
		"20250101T080000Z": `{"items":[]}`,
	} {
		warnings, writes := uploadTestICS(t, master+"BEGIN:VEVENT\r\nUID:u\r\nRECURRENCE-ID:"+id+"\r\nSTATUS:CANCELLED\r\nEND:VEVENT\r\n", instances)
		if len(writes) != 1 {
			t.Errorf("%s: %d writes, want only the series", id, len(writes))
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], id) {
			t.Errorf("%s: warnings = %q", id, warnings)
		}
	}
}
