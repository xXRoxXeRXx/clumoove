package storage

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/api/calendar/v3"
)

const (
	googleMaxReminders       = 5
	googleMaxReminderMinutes = 40320 // four weeks
)

// parsedICS is an iCalendar object converted to Google Calendar resources: the
// event or series master with its individually changed occurrences. Without a
// master, as in invitations to single dates of a series, event is nil and the
// overrides stand on their own.
type parsedICS struct {
	event     *calendar.Event
	overrides []parsedICSEvent
}

type parsedICSEvent struct {
	event *calendar.Event
	// recurrenceID is nil for masters. rawRecurrenceID keeps its original text.
	recurrenceID    *calendar.EventDateTime
	rawRecurrenceID string
	cancelled       bool
}

// UploadRecord implements RecordUploader.
func (p *GoogleProvider) UploadRecord(ctx context.Context, resourceType, filePath string, stream io.Reader) ([]string, error) {
	if resourceType == "calendars" {
		return p.uploadCalendarRecord(ctx, filePath, stream)
	}
	return nil, p.StreamUpload(ctx, resourceType, filePath, stream, -1)
}

func (p *GoogleProvider) uploadCalendarRecord(ctx context.Context, filePath string, stream io.Reader) ([]string, error) {
	parts := strings.Split(strings.TrimPrefix(filePath, "/"), "/")
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid calendar event path: %s", filePath)
	}
	ics, err := parseICS(stream)
	if err != nil {
		return nil, fmt.Errorf("failed to parse ICS: %w", err)
	}
	return p.uploadCalendarObject(ctx, parts[0], ics)
}

// uploadCalendarObject creates or replaces the events described by ics and
// returns the occurrences it could not store.
func (p *GoogleProvider) uploadCalendarObject(ctx context.Context, calendarID string, ics parsedICS) ([]string, error) {
	var warnings []string
	if ics.event == nil {
		for _, occurrence := range ics.overrides {
			if occurrence.cancelled {
				warnings = append(warnings, fmt.Sprintf("occurrence %s (cancelled and without a series)", occurrence.rawRecurrenceID))
				continue
			}
			// All occurrences share the UID of the missing series, so each needs
			// its own identity to exist next to the others.
			if occurrence.event.ICalUID != "" {
				occurrence.event.ICalUID += "-" + occurrence.rawRecurrenceID
			}
			if _, err := p.storeCalendarEvent(ctx, calendarID, occurrence.event); err != nil {
				return warnings, err
			}
		}
		return warnings, nil
	}

	stored, err := p.storeCalendarEvent(ctx, calendarID, ics.event)
	if err != nil {
		return nil, err
	}
	for _, override := range ics.overrides {
		applied, err := p.applyCalendarOverride(ctx, calendarID, stored.Id, ics.event, override)
		if err != nil {
			return warnings, err
		}
		if !applied {
			warnings = append(warnings, fmt.Sprintf("changed occurrence %s (does not match an occurrence of the series)", override.rawRecurrenceID))
		}
	}
	return warnings, nil
}

// storeCalendarEvent creates the event or replaces the one with the same UID. No
// call may notify guests: a migration must not send invitations again.
func (p *GoogleProvider) storeCalendarEvent(ctx context.Context, calendarID string, event *calendar.Event) (*calendar.Event, error) {
	if event.ICalUID == "" {
		stored, err := p.calendarService.Events.Insert(calendarID, event).SendUpdates("none").Context(ctx).Do()
		return stored, wrapGoogleError("google calendar insert", err)
	}

	existing, err := p.calendarService.Events.List(calendarID).ICalUID(event.ICalUID).Context(ctx).Do()
	if err != nil {
		return nil, wrapGoogleError("google calendar event lookup", err)
	}
	for _, item := range existing.Items {
		// Changed occurrences share the UID of their series.
		if item.RecurringEventId == "" {
			stored, err := p.calendarService.Events.Update(calendarID, item.Id, event).SendUpdates("none").Context(ctx).Do()
			return stored, wrapGoogleError("google calendar update", err)
		}
	}
	// Import adds a private copy; Insert would also place the event in the
	// calendars of its guests.
	stored, err := p.calendarService.Events.Import(calendarID, event).Context(ctx).Do()
	return stored, wrapGoogleError("google calendar import", err)
}

// applyCalendarOverride changes or cancels one occurrence of a stored series. It
// reports false when the series has no such occurrence.
func (p *GoogleProvider) applyCalendarOverride(ctx context.Context, calendarID, seriesID string, master *calendar.Event, override parsedICSEvent) (bool, error) {
	original := override.recurrenceID
	originalStart := original.DateTime + original.Date // exactly one is set
	if originalStart == "" || master.Start == nil || (original.Date != "") != (master.Start.Date != "") {
		return false, nil
	}
	instances, err := p.calendarService.Events.Instances(calendarID, seriesID).OriginalStart(originalStart).ShowDeleted(true).Context(ctx).Do()
	if err != nil {
		return false, wrapGoogleError("google calendar occurrence lookup", err)
	}
	index := slices.IndexFunc(instances.Items, func(item *calendar.Event) bool {
		return sameEventTime(item.OriginalStartTime, original)
	})
	if index < 0 {
		return false, nil
	}
	instance := instances.Items[index]
	if override.cancelled {
		instance.Status = "cancelled"
	} else {
		instance.Status = "confirmed"
		instance.Summary = override.event.Summary
		instance.Description = override.event.Description
		instance.Location = override.event.Location
		instance.Attendees = override.event.Attendees
		instance.Reminders = override.event.Reminders
		if override.event.Start != nil && override.event.End != nil {
			instance.Start, instance.End = override.event.Start, override.event.End
		}
	}
	_, err = p.calendarService.Events.Update(calendarID, instance.Id, instance).SendUpdates("none").Context(ctx).Do()
	return err == nil, wrapGoogleError("google calendar occurrence update", err)
}

func sameEventTime(a, b *calendar.EventDateTime) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Date != "" || b.Date != "" {
		return a.Date == b.Date
	}
	at, errA := time.Parse(time.RFC3339, a.DateTime)
	bt, errB := time.Parse(time.RFC3339, b.DateTime)
	return errA == nil && errB == nil && at.Equal(bt)
}

// icsLine is one unfolded content line: NAME;PARAM=VALUE:VALUE.
type icsLine struct {
	name   string
	params map[string]string
	value  string
}

func parseICSLine(line string) (icsLine, bool) {
	var fields []string
	quoted := false
	start := 0
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == ';':
			fields = append(fields, line[start:i])
			start = i + 1
		case c == ':':
			fields = append(fields, line[start:i])
			parsed := icsLine{name: strings.ToUpper(fields[0]), params: make(map[string]string), value: line[i+1:]}
			for _, field := range fields[1:] {
				if key, value, ok := strings.Cut(field, "="); ok {
					parsed.params[strings.ToUpper(key)] = strings.Trim(value, `"`)
				}
			}
			return parsed, true
		}
	}
	return icsLine{}, false
}

func parseICS(r io.Reader) (parsedICS, error) {
	lines, err := unfoldLines(r)
	if err != nil {
		return parsedICS{}, err
	}
	var (
		out     parsedICS
		found   bool
		current []icsLine
		inEvent bool
	)
	for _, raw := range lines {
		raw = strings.TrimSpace(raw)
		switch raw {
		case "BEGIN:VEVENT":
			inEvent, current = true, nil
			continue
		case "END:VEVENT":
			inEvent = false
			parsed := parseICSEvent(current)
			switch {
			case parsed.recurrenceID != nil:
				out.overrides = append(out.overrides, parsed)
			case !found:
				out.event, found = parsed.event, true
			}
			continue
		}
		if !inEvent {
			continue
		}
		if line, ok := parseICSLine(raw); ok {
			current = append(current, line)
		}
	}
	if !found && len(out.overrides) == 0 {
		out.event = &calendar.Event{}
	}
	return out, nil
}

func parseICSEvent(lines []icsLine) parsedICSEvent {
	event := &calendar.Event{}
	parsed := parsedICSEvent{event: event}
	var recurrence []icsLine
	var reminders []*calendar.EventReminder
	inAlarm := false
	for _, line := range lines {
		if line.value == "VALARM" && (line.name == "BEGIN" || line.name == "END") {
			inAlarm = line.name == "BEGIN"
			continue
		}
		if inAlarm {
			if line.name == "TRIGGER" && len(reminders) < googleMaxReminders {
				if minutes, ok := parseICSReminder(line); ok {
					reminders = append(reminders, &calendar.EventReminder{Method: "popup", Minutes: minutes, ForceSendFields: []string{"Minutes"}})
				}
			}
			continue
		}
		switch line.name {
		case "UID":
			event.ICalUID = unescapeICSValue(line.value)
		case "SUMMARY":
			event.Summary = unescapeICSValue(line.value)
		case "DESCRIPTION":
			event.Description = unescapeICSValue(line.value)
		case "LOCATION":
			event.Location = unescapeICSValue(line.value)
		case "DTSTART":
			event.Start = parseICSTime(line)
		case "DTEND":
			event.End = parseICSTime(line)
		case "RECURRENCE-ID":
			parsed.recurrenceID = parseICSTime(line)
			parsed.rawRecurrenceID = line.value
		case "STATUS":
			parsed.cancelled = strings.EqualFold(line.value, "CANCELLED")
		case "RRULE", "EXRULE", "RDATE", "EXDATE":
			recurrence = append(recurrence, line)
		case "ATTENDEE":
			if attendee := parseICSAttendee(line); attendee != nil {
				event.Attendees = append(event.Attendees, attendee)
			}
		}
	}
	if len(reminders) > 0 {
		event.Reminders = &calendar.EventReminders{Overrides: reminders, ForceSendFields: []string{"UseDefault"}}
	}
	if len(recurrence) > 0 && parsed.recurrenceID == nil {
		for _, line := range recurrence {
			event.Recurrence = append(event.Recurrence, formatGoogleRecurrence(line, event.Start))
		}
		// Google needs a zone to expand a timed series.
		for _, edt := range []*calendar.EventDateTime{event.Start, event.End} {
			if edt != nil && edt.DateTime != "" && edt.TimeZone == "" {
				edt.TimeZone = "UTC"
			}
		}
	}
	return parsed
}

func parseICSTime(line icsLine) *calendar.EventDateTime {
	edt := &calendar.EventDateTime{}
	value := strings.TrimSpace(line.value)
	if line.params["VALUE"] == "DATE" || len(value) == 8 {
		if len(value) >= 8 {
			edt.Date = value[0:4] + "-" + value[4:6] + "-" + value[6:8]
		}
		return edt
	}
	if t, err := time.Parse("20060102T150405Z", value); err == nil {
		edt.DateTime = t.Format(time.RFC3339)
		return edt
	}
	if len(value) < 15 {
		return edt
	}
	// Floating times and unknown zones are read as UTC.
	loc := time.UTC
	if zone, ok := resolveICSZone(line.params["TZID"]); ok {
		loc = zone.loc
		edt.TimeZone = zone.name
	}
	if t, err := time.ParseInLocation("20060102T150405", value[:15], loc); err == nil {
		edt.DateTime = t.Format(time.RFC3339)
	}
	return edt
}

// formatGoogleRecurrence rebuilds a recurrence line in the form Google accepts:
// IANA zone names only, and UNTIL with the same value type as the event start.
func formatGoogleRecurrence(line icsLine, start *calendar.EventDateTime) string {
	if line.name == "RRULE" || line.name == "EXRULE" {
		parts := strings.Split(line.value, ";")
		for i, part := range parts {
			if key, until, ok := strings.Cut(part, "="); ok && strings.EqualFold(key, "UNTIL") {
				parts[i] = "UNTIL=" + normalizeICSUntil(until, start)
			}
		}
		return line.name + ":" + strings.Join(parts, ";")
	}
	if value := line.params["VALUE"]; value == "DATE" || value == "PERIOD" {
		return line.name + ";VALUE=" + value + ":" + line.value
	}
	if zone, ok := resolveICSZone(line.params["TZID"]); ok && !zone.isUTC() {
		return line.name + ";TZID=" + zone.name + ":" + line.value
	}
	return line.name + ":" + line.value
}

func normalizeICSUntil(until string, start *calendar.EventDateTime) string {
	if start == nil || len(until) < 8 {
		return until
	}
	if start.Date != "" {
		return until[:8]
	}
	if strings.HasSuffix(until, "Z") {
		return until
	}
	loc := time.UTC
	if zone, ok := resolveICSZone(start.TimeZone); ok {
		loc = zone.loc
	}
	if len(until) == 8 {
		until += "T235959"
	}
	t, err := time.ParseInLocation("20060102T150405", until, loc)
	if err != nil {
		return until
	}
	return t.UTC().Format("20060102T150405Z")
}

func parseICSAttendee(line icsLine) *calendar.EventAttendee {
	const scheme = "mailto:"
	if len(line.value) <= len(scheme) || !strings.EqualFold(line.value[:len(scheme)], scheme) {
		return nil
	}
	email := strings.TrimSpace(line.value[len(scheme):])
	if !strings.Contains(email, "@") {
		return nil
	}
	attendee := &calendar.EventAttendee{
		Email:          email,
		DisplayName:    line.params["CN"],
		Optional:       strings.EqualFold(line.params["ROLE"], "OPT-PARTICIPANT"),
		ResponseStatus: "needsAction",
	}
	switch strings.ToUpper(line.params["CUTYPE"]) {
	case "RESOURCE", "ROOM":
		attendee.Resource = true
	}
	switch strings.ToUpper(line.params["PARTSTAT"]) {
	case "ACCEPTED":
		attendee.ResponseStatus = "accepted"
	case "DECLINED":
		attendee.ResponseStatus = "declined"
	case "TENTATIVE":
		attendee.ResponseStatus = "tentative"
	}
	return attendee
}

var icsDurationPattern = regexp.MustCompile(`^([+-]?)P(?:(\d+)W)?(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?)?$`)

// parseICSReminder converts an alarm trigger to minutes before the event start.
// Google cannot represent absolute triggers or alarms after the start.
func parseICSReminder(line icsLine) (int64, bool) {
	if strings.EqualFold(line.params["RELATED"], "END") {
		return 0, false
	}
	match := icsDurationPattern.FindStringSubmatch(strings.TrimSpace(line.value))
	if match == nil {
		return 0, false
	}
	seconds := int64(0)
	for i, unit := range []int64{7 * 24 * 3600, 24 * 3600, 3600, 60, 1} {
		if match[i+2] == "" {
			continue
		}
		n, err := strconv.ParseInt(match[i+2], 10, 32)
		if err != nil {
			return 0, false
		}
		seconds += n * unit
	}
	if match[1] != "-" && seconds != 0 {
		return 0, false
	}
	return min(seconds/60, googleMaxReminderMinutes), true
}
