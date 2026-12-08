package storage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOneDriveCalendarsListsOwnCalendarsOnly(t *testing.T) {
	var serverURL string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                "user-1",
				"mail":              "ada@contoso.test",
				"userPrincipalName": "ada@contoso.onmicrosoft.com",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/calendars" && r.URL.Query().Get("page") == "":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":                "cal-primary",
						"name":              "Calendar",
						"isDefaultCalendar": true,
						"changeKey":         "ck-1",
						"owner":             map[string]string{"name": "Ada", "address": "ada@contoso.test"},
					},
					{
						"id":                "cal-shared",
						"name":              "Bob's Calendar",
						"isDefaultCalendar": false,
						"canEdit":           true,
						"owner":             map[string]string{"name": "Bob", "address": "bob@contoso.test"},
					},
					{
						"id":                "cal-group",
						"name":              "Engineering Group",
						"isDefaultCalendar": false,
						"owner":             map[string]string{"name": "Engineering", "address": "engineering@contoso.test"},
					},
				},
				"@odata.nextLink": serverURL + "/v1.0/me/calendars?page=2",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/calendars" && r.URL.Query().Get("page") == "2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":                "cal-secondary",
						"name":              "Personal Projects",
						"isDefaultCalendar": false,
						"changeKey":         "ck-2",
						"owner":             map[string]string{"name": "Ada", "address": "ADA@CONTOSO.ONMICROSOFT.COM"},
					},
					{
						"id":                "cal-room",
						"name":              "Conference Room A",
						"isDefaultCalendar": false,
						"owner":             map[string]string{"name": "Room A", "address": "room-a@contoso.test"},
					},
					{
						"id":                "cal-unknown-owner",
						"name":              "Mystery Shared Calendar",
						"isDefaultCalendar": false,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	serverURL = server.URL

	provider, err := NewOneDriveTestProvider("test-token", server.URL+"/v1.0/me/drive", server.Client())
	if err != nil {
		t.Fatalf("NewOneDriveTestProvider: %v", err)
	}

	cals, err := provider.GetDirectoryListing(context.Background(), "calendars", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing calendars root: %v", err)
	}
	if len(cals) != 2 {
		t.Fatalf("got %d calendars, want 2: %+v", len(cals), cals)
	}
	if cals[0].Path != "/cal-primary" || cals[0].Name != "Calendar" || !cals[0].IsDir || cals[0].ETag != "ck-1" {
		t.Errorf("unexpected first calendar: %+v", cals[0])
	}
	if cals[1].Path != "/cal-secondary" || cals[1].Name != "Personal Projects" || !cals[1].IsDir || cals[1].ETag != "ck-2" {
		t.Errorf("unexpected second calendar: %+v", cals[1])
	}

	// Source-only: write operations on calendars must be rejected.
	if err := provider.StreamUpload(context.Background(), "calendars", "/cal-primary/evt.ics", strings.NewReader("BEGIN:VCALENDAR"), 15); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("StreamUpload calendars err = %v, want ErrUnsupportedResourceType", err)
	}
	if err := provider.DeleteFile(context.Background(), "calendars", "/cal-primary/evt.ics"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("DeleteFile calendars err = %v, want ErrUnsupportedResourceType", err)
	}
	if err := provider.CreateDirectory(context.Background(), "calendars", "/new-cal"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("CreateDirectory calendars err = %v, want ErrUnsupportedResourceType", err)
	}
	if err := provider.RenameFile(context.Background(), "calendars", "/cal-primary/a.ics", "/cal-primary/b.ics"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("RenameFile calendars err = %v, want ErrUnsupportedResourceType", err)
	}
}

func TestOneDriveCalendarsEventMappingAndWarnings(t *testing.T) {
	fullEvent := map[string]any{
		"id":                   "evt-full",
		"iCalUId":              "040000008200E00074C5B7101A82E00800000000",
		"changeKey":            "ev-ck-1",
		"subject":              "Sprint Review; Q2, Team \\ Core",
		"body":                 map[string]string{"contentType": "text", "content": "Line 1\nLine 2; details, here"},
		"start":                map[string]string{"dateTime": "2026-05-11T09:30:00.0000000", "timeZone": "W. Europe Standard Time"},
		"end":                  map[string]string{"dateTime": "2026-05-11T10:30:00.0000000", "timeZone": "W. Europe Standard Time"},
		"isAllDay":             false,
		"isCancelled":          false,
		"createdDateTime":      "2026-05-01T08:00:00Z",
		"lastModifiedDateTime": "2026-05-02T12:15:30Z",
		"location": map[string]any{
			"displayName": "HQ Room 42",
			"address": map[string]string{
				"street":          "Main St 1",
				"city":            "Berlin",
				"postalCode":      "10115",
				"countryOrRegion": "Germany",
			},
		},
		"isReminderOn":               true,
		"reminderMinutesBeforeStart": 15,
		"organizer": map[string]any{
			"emailAddress": map[string]string{"name": "Ada Lovelace", "address": "ada@contoso.test"},
		},
		"attendees": []map[string]any{
			{
				"type":         "required",
				"emailAddress": map[string]string{"name": "Grace Hopper", "address": "grace@contoso.test"},
				"status":       map[string]string{"response": "accepted"},
			},
			{
				"type":         "optional",
				"emailAddress": map[string]string{"name": "Alan Turing", "address": "alan@contoso.test"},
				"status":       map[string]string{"response": "tentativelyAccepted"},
			},
			{
				"type":         "resource",
				"emailAddress": map[string]string{"name": "Room 42", "address": "room42@contoso.test"},
				"status":       map[string]string{"response": "declined"},
			},
			{
				"type":         "required",
				"emailAddress": map[string]string{"name": "", "address": "newbie@contoso.test"},
				"status":       map[string]string{"response": "notResponded"},
			},
		},
		"recurrence": map[string]any{
			"pattern": map[string]any{
				"type":           "weekly",
				"interval":       2,
				"daysOfWeek":     []string{"monday", "wednesday"},
				"firstDayOfWeek": "monday",
			},
			"range": map[string]any{
				"type":      "endDate",
				"startDate": "2026-05-11",
				"endDate":   "2026-12-31",
			},
		},
		"sensitivity":       "private",
		"importance":        "high",
		"showAs":            "free",
		"categories":        []string{"Work", "Q2, Planning"},
		"responseRequested": true,
	}

	allDayEvent := map[string]any{
		"id":                   "evt-allday",
		"iCalUId":              "allday-uid-1",
		"subject":              "Company Holiday",
		"start":                map[string]string{"dateTime": "2026-07-04T00:00:00.0000000", "timeZone": "UTC"},
		"end":                  map[string]string{"dateTime": "2026-07-05T00:00:00.0000000", "timeZone": "UTC"},
		"isAllDay":             true,
		"isCancelled":          true,
		"isReminderOn":         false,
		"lastModifiedDateTime": "2026-05-02T12:15:30Z",
		"responseRequested":    true,
	}

	unmappableEvent := map[string]any{
		"id":                   "evt-unmappable",
		"subject":              "Teams Sync",
		"body":                 map[string]string{"contentType": "html", "content": "<p>Agenda:<br/>1. Intro &amp; Goals</p>"},
		"start":                map[string]string{"dateTime": "2026-06-01T14:00:00.0000000", "timeZone": "UTC"},
		"end":                  map[string]string{"dateTime": "2026-06-01T15:00:00.0000000", "timeZone": "UTC"},
		"isAllDay":             false,
		"isOnlineMeeting":      true,
		"onlineMeeting":        map[string]string{"joinUrl": "https://teams.microsoft.com/l/meetup-join/abc"},
		"hasAttachments":       true,
		"responseRequested":    false,
		"showAs":               "oof",
		"lastModifiedDateTime": "2026-05-03T09:00:00Z",
	}

	recurrenceEvents := map[string]map[string]any{
		"evt-daily": {
			"id":                   "evt-daily",
			"subject":              "Standup",
			"start":                map[string]string{"dateTime": "2026-05-11T09:00:00.0000000", "timeZone": "UTC"},
			"end":                  map[string]string{"dateTime": "2026-05-11T09:15:00.0000000", "timeZone": "UTC"},
			"lastModifiedDateTime": "2026-05-03T09:00:00Z",
			"responseRequested":    true,
			"recurrence": map[string]any{
				"pattern": map[string]any{"type": "daily", "interval": 1},
				"range":   map[string]any{"type": "numbered", "numberOfOccurrences": 10},
			},
		},
		"evt-rel-monthly": {
			"id":                   "evt-rel-monthly",
			"subject":              "Last Friday Demo",
			"start":                map[string]string{"dateTime": "2026-05-29T16:00:00.0000000", "timeZone": "UTC"},
			"end":                  map[string]string{"dateTime": "2026-05-29T17:00:00.0000000", "timeZone": "UTC"},
			"lastModifiedDateTime": "2026-05-03T09:00:00Z",
			"responseRequested":    true,
			"recurrence": map[string]any{
				"pattern": map[string]any{"type": "relativeMonthly", "interval": 1, "daysOfWeek": []string{"friday"}, "index": "last"},
				"range":   map[string]any{"type": "noEnd"},
			},
		},
		"evt-abs-yearly": {
			"id":                   "evt-abs-yearly",
			"subject":              "Anniversary",
			"start":                map[string]string{"dateTime": "2026-09-15T00:00:00.0000000", "timeZone": "UTC"},
			"end":                  map[string]string{"dateTime": "2026-09-16T00:00:00.0000000", "timeZone": "UTC"},
			"isAllDay":             true,
			"lastModifiedDateTime": "2026-05-03T09:00:00Z",
			"responseRequested":    true,
			"recurrence": map[string]any{
				"pattern": map[string]any{"type": "absoluteYearly", "interval": 1, "month": 9, "dayOfMonth": 15},
				"range":   map[string]any{"type": "noEnd"},
			},
		},
		"evt-rel-yearly": {
			"id":                   "evt-rel-yearly",
			"subject":              "Labor Day",
			"start":                map[string]string{"dateTime": "2026-09-07T00:00:00.0000000", "timeZone": "UTC"},
			"end":                  map[string]string{"dateTime": "2026-09-08T00:00:00.0000000", "timeZone": "UTC"},
			"isAllDay":             true,
			"lastModifiedDateTime": "2026-05-03T09:00:00Z",
			"responseRequested":    true,
			"recurrence": map[string]any{
				"pattern": map[string]any{"type": "relativeYearly", "interval": 1, "month": 9, "daysOfWeek": []string{"monday"}, "index": "first"},
				"range":   map[string]any{"type": "noEnd"},
			},
		},
	}

	eventsByID := map[string]map[string]any{
		"evt-full":       fullEvent,
		"evt-allday":     allDayEvent,
		"evt-unmappable": unmappableEvent,
	}
	for k, v := range recurrenceEvents {
		eventsByID[k] = v
	}

	var throttledOnce atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "mail": "ada@contoso.test"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/calendars/cal-primary":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cal-primary", "name": "Calendar", "isDefaultCalendar": true,
				"owner": map[string]string{"name": "Ada", "address": "ada@contoso.test"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/calendars/cal-shared":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cal-shared", "name": "Bob", "isDefaultCalendar": false,
				"owner": map[string]string{"name": "Bob", "address": "bob@contoso.test"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/calendars/cal-primary/events":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{fullEvent, allDayEvent, unmappableEvent},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1.0/me/calendars/cal-primary/events/"):
			eventID := strings.TrimPrefix(r.URL.Path, "/v1.0/me/calendars/cal-primary/events/")
			if eventID == "evt-full" && throttledOnce.CompareAndSwap(false, true) {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			ev, ok := eventsByID[eventID]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(ev)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	provider, err := NewOneDriveTestProvider("test-token", server.URL+"/v1.0/me/drive", server.Client())
	if err != nil {
		t.Fatalf("NewOneDriveTestProvider: %v", err)
	}

	// Non-owned calendar must not be accessible directly.
	if _, err := provider.GetDirectoryListing(context.Background(), "calendars", "/cal-shared"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("shared calendar listing err = %v, want ErrNotFound", err)
	}

	// List events in own calendar.
	items, err := provider.GetDirectoryListing(context.Background(), "calendars", "/cal-primary")
	if err != nil {
		t.Fatalf("GetDirectoryListing events: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("got %d events, want 3", len(items))
	}
	if items[0].Path != "/cal-primary/evt-full.ics" || items[0].Name != "Sprint Review; Q2, Team \\ Core.ics" || items[0].IsDir {
		t.Errorf("unexpected listed event[0]: %+v", items[0])
	}
	if items[0].Size <= 0 {
		t.Errorf("expected deterministic positive ICS size in listing, got %d", items[0].Size)
	}
	if dropped := items[0].DroppedProperties(); len(dropped) != 0 {
		t.Errorf("expected no dropped properties for evt-full, got %v", dropped)
	}
	unmapNote, hasDropped := items[2].DroppedPropertiesNote()
	if !hasDropped {
		t.Errorf("expected evt-unmappable to expose DroppedPropertiesNote during listing")
	}
	for _, wantProp := range []string{"body.html", "onlineMeeting", "attachments", "responseRequested", "showAs"} {
		if !strings.Contains(unmapNote, wantProp) {
			t.Errorf("expected DroppedPropertiesNote to contain %q, got %q", wantProp, unmapNote)
		}
	}

	// Download full event (also verifies 429 retry via doGraphRequest).
	stream, err := provider.StreamDownload(context.Background(), "calendars", "/cal-primary/evt-full.ics")
	if err != nil {
		t.Fatalf("StreamDownload evt-full: %v", err)
	}
	rawBytes, err := io.ReadAll(stream)
	stream.Close()
	if err != nil {
		t.Fatalf("read evt-full stream: %v", err)
	}
	ics := string(rawBytes)
	if int64(len(rawBytes)) != items[0].Size {
		t.Errorf("downloaded ICS byte length %d != listed size %d", len(rawBytes), items[0].Size)
	}
	if wp, ok := stream.(ConversionWarningProvider); ok {
		if warnings := wp.ConversionWarnings(); len(warnings) != 0 {
			t.Errorf("expected no conversion warnings for evt-full, got %v", warnings)
		}
	}

	wantLines := []string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:040000008200E00074C5B7101A82E00800000000",
		"DTSTAMP:20260502T121530Z",
		"CREATED:20260501T080000Z",
		"LAST-MODIFIED:20260502T121530Z",
		"DTSTART;TZID=Europe/Berlin:20260511T093000",
		"DTEND;TZID=Europe/Berlin:20260511T103000",
		`SUMMARY:Sprint Review\; Q2\, Team \\ Core`,
		`DESCRIPTION:Line 1\nLine 2\; details\, here`,
		`LOCATION:HQ Room 42\, Main St 1\, Berlin\, 10115\, Germany`,
		"RRULE:FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE;WKST=MO;UNTIL=20261231T235959Z",
		"ORGANIZER;CN=\"Ada Lovelace\":mailto:ada@contoso.test",
		"ATTENDEE;CN=\"Grace Hopper\";ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:grace@contoso.test",
		"ATTENDEE;CN=\"Alan Turing\";ROLE=OPT-PARTICIPANT;PARTSTAT=TENTATIVE:mailto:alan@contoso.test",
		"ATTENDEE;CN=\"Room 42\";CUTYPE=RESOURCE;ROLE=NON-PARTICIPANT;PARTSTAT=DECLINED:mailto:room42@contoso.test",
		"ATTENDEE;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:newbie@contoso.test",
		"STATUS:CONFIRMED",
		"TRANSP:TRANSPARENT",
		"CLASS:PRIVATE",
		"PRIORITY:1",
		`CATEGORIES:Work,Q2\, Planning`,
		"BEGIN:VALARM",
		"ACTION:DISPLAY",
		"TRIGGER:-PT15M",
		"DESCRIPTION:Reminder",
		"END:VALARM",
		"END:VEVENT",
		"END:VCALENDAR",
	}
	for _, want := range wantLines {
		if !strings.Contains(ics, want+"\r\n") {
			t.Errorf("evt-full ICS missing line %q\nFull ICS:\n%s", want, ics)
		}
	}

	// All-day & cancelled event.
	allDayStream, err := provider.StreamDownload(context.Background(), "calendars", "/cal-primary/evt-allday.ics")
	if err != nil {
		t.Fatalf("StreamDownload evt-allday: %v", err)
	}
	allDayBytes, _ := io.ReadAll(allDayStream)
	allDayStream.Close()
	allDayICS := string(allDayBytes)
	for _, want := range []string{
		"UID:allday-uid-1",
		"DTSTART;VALUE=DATE:20260704",
		"DTEND;VALUE=DATE:20260705",
		"STATUS:CANCELLED",
	} {
		if !strings.Contains(allDayICS, want+"\r\n") {
			t.Errorf("evt-allday ICS missing %q\n%s", want, allDayICS)
		}
	}
	if strings.Contains(allDayICS, "BEGIN:VALARM") {
		t.Errorf("evt-allday should not emit VALARM when isReminderOn is false")
	}

	// Unmappable properties must be dropped and reported via ConversionWarningProvider.
	unmapStream, err := provider.StreamDownload(context.Background(), "calendars", "/cal-primary/evt-unmappable.ics")
	if err != nil {
		t.Fatalf("StreamDownload evt-unmappable: %v", err)
	}
	unmapBytes, _ := io.ReadAll(unmapStream)
	unmapStream.Close()
	unmapICS := string(unmapBytes)
	if !strings.Contains(unmapICS, "UID:evt-unmappable\r\n") {
		t.Errorf("expected fallback UID to event id, got:\n%s", unmapICS)
	}
	if !strings.Contains(unmapICS, `DESCRIPTION:Agenda:\n1. Intro & Goals`+"\r\n") {
		t.Errorf("expected stripped plain-text HTML body, got:\n%s", unmapICS)
	}
	wp, ok := unmapStream.(ConversionWarningProvider)
	if !ok {
		t.Fatalf("expected StreamDownload for calendar event to implement ConversionWarningProvider")
	}
	warnings := strings.Join(wp.ConversionWarnings(), ", ")
	for _, wantProp := range []string{"body.html", "onlineMeeting", "attachments", "responseRequested", "showAs"} {
		if !strings.Contains(warnings, wantProp) {
			t.Errorf("expected warning for %q, got warnings: %q", wantProp, warnings)
		}
	}

	// Recurrence pattern coverage.
	recurCases := map[string]string{
		"evt-daily":       "RRULE:FREQ=DAILY;COUNT=10",
		"evt-rel-monthly": "RRULE:FREQ=MONTHLY;BYDAY=-1FR",
		"evt-abs-yearly":  "RRULE:FREQ=YEARLY;BYMONTH=9;BYMONTHDAY=15",
		"evt-rel-yearly":  "RRULE:FREQ=YEARLY;BYMONTH=9;BYDAY=1MO",
	}
	for id, wantRule := range recurCases {
		rs, err := provider.StreamDownload(context.Background(), "calendars", "/cal-primary/"+id+".ics")
		if err != nil {
			t.Fatalf("StreamDownload %s: %v", id, err)
		}
		b, _ := io.ReadAll(rs)
		rs.Close()
		if !strings.Contains(string(b), wantRule+"\r\n") {
			t.Errorf("%s: expected %q in ICS:\n%s", id, wantRule, string(b))
		}
	}
}
