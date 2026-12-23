package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const outlookEventSelectFields = "id,iCalUId,subject,body,start,end,originalStartTimeZone,isAllDay,location,attendees,organizer,recurrence,isReminderOn,reminderMinutesBeforeStart,createdDateTime,lastModifiedDateTime,isCancelled,showAs,sensitivity,importance,categories,hasAttachments,isOnlineMeeting,onlineMeeting,onlineMeetingUrl,responseRequested,changeKey"

type outlookCalendar struct {
	ID                string             `json:"id"`
	Name              string             `json:"name"`
	IsDefaultCalendar bool               `json:"isDefaultCalendar"`
	ChangeKey         string             `json:"changeKey"`
	Owner             *graphEmailAddress `json:"owner"`
}

type outlookDateTimeTimeZone struct {
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

type outlookLocation struct {
	DisplayName string                `json:"displayName"`
	Address     *graphPhysicalAddress `json:"address"`
}

type outlookBody struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

type outlookAttendee struct {
	Type         string            `json:"type"`
	EmailAddress graphEmailAddress `json:"emailAddress"`
	Status       struct {
		Response string `json:"response"`
	} `json:"status"`
}

type outlookOrganizer struct {
	EmailAddress graphEmailAddress `json:"emailAddress"`
}

type outlookRecurrencePattern struct {
	Type           string   `json:"type"`
	Interval       int      `json:"interval"`
	Month          int      `json:"month"`
	DayOfMonth     int      `json:"dayOfMonth"`
	DaysOfWeek     []string `json:"daysOfWeek"`
	FirstDayOfWeek string   `json:"firstDayOfWeek"`
	Index          string   `json:"index"`
}

type outlookRecurrenceRange struct {
	Type                string `json:"type"`
	StartDate           string `json:"startDate"`
	EndDate             string `json:"endDate"`
	NumberOfOccurrences int    `json:"numberOfOccurrences"`
	RecurrenceTimeZone  string `json:"recurrenceTimeZone"`
}

type outlookRecurrence struct {
	Pattern *outlookRecurrencePattern `json:"pattern"`
	Range   *outlookRecurrenceRange   `json:"range"`
}

type outlookOnlineMeeting struct {
	JoinURL string `json:"joinUrl"`
}

type outlookEvent struct {
	ID                         string                   `json:"id"`
	ICalUID                    string                   `json:"iCalUId"`
	ChangeKey                  string                   `json:"changeKey"`
	Subject                    string                   `json:"subject"`
	Body                       *outlookBody             `json:"body"`
	Start                      *outlookDateTimeTimeZone `json:"start"`
	End                        *outlookDateTimeTimeZone `json:"end"`
	IsAllDay                   bool                     `json:"isAllDay"`
	Location                   *outlookLocation         `json:"location"`
	Attendees                  []outlookAttendee        `json:"attendees"`
	Organizer                  *outlookOrganizer        `json:"organizer"`
	Recurrence                 *outlookRecurrence       `json:"recurrence"`
	IsReminderOn               bool                     `json:"isReminderOn"`
	ReminderMinutesBeforeStart int                      `json:"reminderMinutesBeforeStart"`
	CreatedDateTime            string                   `json:"createdDateTime"`
	LastModifiedDateTime       string                   `json:"lastModifiedDateTime"`
	IsCancelled                bool                     `json:"isCancelled"`
	ShowAs                     string                   `json:"showAs"`
	Sensitivity                string                   `json:"sensitivity"`
	Importance                 string                   `json:"importance"`
	Categories                 []string                 `json:"categories"`
	HasAttachments             bool                     `json:"hasAttachments"`
	IsOnlineMeeting            bool                     `json:"isOnlineMeeting"`
	OnlineMeeting              *outlookOnlineMeeting    `json:"onlineMeeting"`
	OnlineMeetingURL           string                   `json:"onlineMeetingUrl"`
	ResponseRequested          *bool                    `json:"responseRequested"`
	OriginalStartTimeZone      string                   `json:"originalStartTimeZone"`
	// OriginalStart and OccurrenceID identify a changed occurrence of a series.
	OriginalStart string `json:"originalStart"`
	OccurrenceID  string `json:"occurrenceId"`

	// Filled for series masters by fetchOutlookSeriesExceptions.
	cancelledOccurrences  []string
	exceptionOccurrences  []outlookEvent
	exceptionsUnavailable bool
}

type conversionReadCloser struct {
	io.Reader
	warnings []string
}

func (c *conversionReadCloser) Close() error { return nil }

func (c *conversionReadCloser) ConversionWarnings() []string {
	if len(c.warnings) == 0 {
		return nil
	}
	out := make([]string, len(c.warnings))
	copy(out, c.warnings)
	return out
}

func (p *OneDriveProvider) resolveOwnerEmails(ctx context.Context) (map[string]struct{}, error) {
	p.ownerEmailsMu.Lock()
	if p.ownerEmails != nil {
		emails := p.ownerEmails
		p.ownerEmailsMu.Unlock()
		return emails, nil
	}
	p.ownerEmailsMu.Unlock()

	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodGet,
		url:       p.graphMeRoot() + "?$select=id,mail,userPrincipalName",
		authorize: true,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, oneDriveError("inspect signed-in user", resp.StatusCode)
	}
	var me struct {
		Mail              string `json:"mail"`
		UserPrincipalName string `json:"userPrincipalName"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&me); err != nil {
		return nil, fmt.Errorf("decode outlook user profile: %w", err)
	}
	emails := make(map[string]struct{}, 2)
	if addr := strings.ToLower(strings.TrimSpace(me.Mail)); addr != "" {
		emails[addr] = struct{}{}
	}
	if upn := strings.ToLower(strings.TrimSpace(me.UserPrincipalName)); upn != "" {
		emails[upn] = struct{}{}
	}

	p.ownerEmailsMu.Lock()
	p.ownerEmails = emails
	p.ownerEmailsMu.Unlock()
	return emails, nil
}

func isOwnOutlookCalendar(cal outlookCalendar, ownerEmails map[string]struct{}) bool {
	if cal.Owner != nil {
		if addr := strings.ToLower(strings.TrimSpace(cal.Owner.Address)); addr != "" {
			_, owned := ownerEmails[addr]
			return owned
		}
	}
	return cal.IsDefaultCalendar
}

func (p *OneDriveProvider) fetchOwnOutlookCalendar(ctx context.Context, calendarID string) (outlookCalendar, error) {
	ownerEmails, err := p.resolveOwnerEmails(ctx)
	if err != nil {
		return outlookCalendar{}, err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodGet,
		url:       p.graphMeRoot() + "/calendars/" + url.PathEscape(calendarID) + "?$select=id,name,owner,isDefaultCalendar,changeKey",
		authorize: true,
	})
	if err != nil {
		return outlookCalendar{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return outlookCalendar{}, oneDriveError("inspect calendar", resp.StatusCode)
	}
	var cal outlookCalendar
	if err := json.NewDecoder(resp.Body).Decode(&cal); err != nil {
		return outlookCalendar{}, fmt.Errorf("decode outlook calendar: %w", err)
	}
	if !isOwnOutlookCalendar(cal, ownerEmails) {
		return outlookCalendar{}, ErrNotFound
	}
	return cal, nil
}

func (p *OneDriveProvider) getOutlookCalendarListing(ctx context.Context, dirPath string) ([]CloudResource, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	clean, err := oneDrivePath(dirPath)
	if err != nil {
		return nil, err
	}
	if clean == "/" {
		return p.listOwnOutlookCalendars(ctx)
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) != 1 || parts[0] == "" {
		return nil, ErrNotFound
	}
	calendarID := parts[0]
	if _, err := p.fetchOwnOutlookCalendar(ctx, calendarID); err != nil {
		return nil, err
	}
	return p.listOutlookCalendarEvents(ctx, calendarID)
}

func (p *OneDriveProvider) listOwnOutlookCalendars(ctx context.Context) ([]CloudResource, error) {
	ownerEmails, err := p.resolveOwnerEmails(ctx)
	if err != nil {
		return nil, err
	}
	nextURL := p.graphMeRoot() + "/calendars?$select=id,name,owner,isDefaultCalendar,changeKey"
	var result []CloudResource
	for nextURL != "" {
		resp, err := p.doGraphRequest(ctx, graphRequestOptions{
			method:    http.MethodGet,
			url:       nextURL,
			authorize: true,
		})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, oneDriveError("list calendars", resp.StatusCode)
		}
		var page struct {
			Value    []outlookCalendar `json:"value"`
			NextLink string            `json:"@odata.nextLink"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("decode outlook calendars: %w", decodeErr)
		}
		for _, cal := range page.Value {
			if cal.ID == "" || !isOwnOutlookCalendar(cal, ownerEmails) {
				continue
			}
			name := strings.TrimSpace(cal.Name)
			if name == "" {
				name = cal.ID
			}
			result = append(result, CloudResource{
				Path:  "/" + cal.ID,
				Name:  name,
				Size:  0,
				IsDir: true,
				ETag:  cal.ChangeKey,
			})
		}
		if page.NextLink == "" {
			nextURL = ""
			continue
		}
		nextURL, err = p.validPaginationURL(page.NextLink)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (p *OneDriveProvider) listOutlookCalendarEvents(ctx context.Context, calendarID string) ([]CloudResource, error) {
	nextURL := p.graphMeRoot() + "/calendars/" + url.PathEscape(calendarID) + "/events?$select=" + outlookEventSelectFields
	var result []CloudResource
	for nextURL != "" {
		resp, err := p.doGraphRequest(ctx, graphRequestOptions{
			method:    http.MethodGet,
			url:       nextURL,
			authorize: true,
		})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, oneDriveError("list calendar events", resp.StatusCode)
		}
		var page struct {
			Value    []outlookEvent `json:"value"`
			NextLink string         `json:"@odata.nextLink"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("decode outlook calendar events: %w", decodeErr)
		}
		for _, ev := range page.Value {
			if ev.ID == "" {
				continue
			}
			result = append(result, outlookEventResource(calendarID, ev))
		}
		if page.NextLink == "" {
			nextURL = ""
			continue
		}
		nextURL, err = p.validPaginationURL(page.NextLink)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func outlookEventResource(calendarID string, ev outlookEvent) CloudResource {
	ics, warnings := formatOutlookEventToICS(ev)
	modTime, _ := time.Parse(time.RFC3339, ev.LastModifiedDateTime)
	name := strings.TrimSpace(ev.Subject)
	if name == "" {
		name = ev.ID
	}
	var customProps map[string]string
	if len(warnings) > 0 {
		customProps = map[string]string{
			outlookDroppedPropertiesPropKey: strings.Join(warnings, ","),
		}
	}
	return CloudResource{
		Path:         "/" + calendarID + "/" + ev.ID + ".ics",
		Name:         name + ".ics",
		Size:         int64(len(ics)),
		IsDir:        false,
		ETag:         ev.ChangeKey,
		LastModified: modTime,
		Metadata: FileMetadata{
			ModifiedTime: modTime,
			CustomProps:  customProps,
		},
	}
}

func (p *OneDriveProvider) inspectOutlookCalendarResource(ctx context.Context, filePath string) (CloudResource, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	clean, err := oneDrivePath(filePath)
	if err != nil {
		return CloudResource{}, err
	}
	if clean == "/" {
		return CloudResource{Path: "/", IsDir: true}, nil
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) == 1 {
		cal, err := p.fetchOwnOutlookCalendar(ctx, parts[0])
		if err != nil {
			return CloudResource{}, err
		}
		name := strings.TrimSpace(cal.Name)
		if name == "" {
			name = cal.ID
		}
		return CloudResource{Path: "/" + cal.ID, Name: name, IsDir: true, ETag: cal.ChangeKey}, nil
	}
	if len(parts) == 2 && strings.HasSuffix(parts[1], ".ics") {
		calendarID := parts[0]
		eventID := strings.TrimSuffix(parts[1], ".ics")
		ev, err := p.fetchOutlookEvent(ctx, calendarID, eventID)
		if err != nil {
			return CloudResource{}, err
		}
		return outlookEventResource(calendarID, ev), nil
	}
	return CloudResource{}, ErrNotFound
}

func (p *OneDriveProvider) fetchOutlookEvent(ctx context.Context, calendarID, eventID string) (outlookEvent, error) {
	if _, err := p.fetchOwnOutlookCalendar(ctx, calendarID); err != nil {
		return outlookEvent{}, err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodGet,
		url:       p.graphMeRoot() + "/calendars/" + url.PathEscape(calendarID) + "/events/" + url.PathEscape(eventID) + "?$select=" + outlookEventSelectFields,
		authorize: true,
	})
	if err != nil {
		return outlookEvent{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return outlookEvent{}, oneDriveError("download calendar event", resp.StatusCode)
	}
	var ev outlookEvent
	if err := json.NewDecoder(resp.Body).Decode(&ev); err != nil {
		return outlookEvent{}, fmt.Errorf("decode outlook calendar event: %w", err)
	}
	if ev.Recurrence != nil {
		if err := p.fetchOutlookSeriesExceptions(ctx, calendarID, &ev); err != nil {
			return outlookEvent{}, err
		}
	}
	return ev, nil
}

func (p *OneDriveProvider) downloadOutlookCalendarEvent(ctx context.Context, filePath string) (io.ReadCloser, error) {
	clean, err := oneDrivePath(filePath)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) != 2 || !strings.HasSuffix(parts[1], ".ics") {
		return nil, fmt.Errorf("invalid outlook calendar event path: %s", filePath)
	}
	ev, err := p.fetchOutlookEvent(ctx, parts[0], strings.TrimSuffix(parts[1], ".ics"))
	if err != nil {
		return nil, err
	}
	ics, warnings := formatOutlookEventToICS(ev)
	return &conversionReadCloser{
		Reader:   strings.NewReader(ics),
		warnings: warnings,
	}, nil
}

// formatOutlookEventToICS converts a Microsoft Graph calendar event into a
// deterministic RFC 5545 iCalendar document and returns any unmappable
// properties that were dropped or simplified. Changed occurrences of a series
// follow the master as separate VEVENTs with a RECURRENCE-ID.
func formatOutlookEventToICS(ev outlookEvent) (string, []string) {
	var warnings []string
	addWarnings := func(added ...string) {
		for _, warning := range added {
			if warning != "" && !slices.Contains(warnings, warning) {
				warnings = append(warnings, warning)
			}
		}
	}

	uid := strings.TrimSpace(ev.ICalUID)
	if uid == "" {
		uid = strings.TrimSpace(ev.ID)
	}
	component := outlookVEvent{uid: uid}
	var overrides []outlookEvent
	if ev.Recurrence != nil {
		if !ev.IsAllDay {
			zone, ok, warning := outlookSeriesZone(ev)
			addWarnings(warning)
			if ok {
				component.zone = &zone
			}
		}
		if ev.exceptionsUnavailable {
			addWarnings(warnSeriesExceptionsUnavailable)
		}
		overrides = ev.exceptionOccurrences
	}
	series, seriesOK := newOutlookSeries(ev, component.zone)
	for _, occurrenceID := range ev.cancelledOccurrences {
		date, ok := outlookOccurrenceDate(occurrenceID)
		if !ok || !seriesOK {
			addWarnings("cancelledOccurrences (a cancelled occurrence could not be mapped to a date)")
			continue
		}
		component.exdates = append(component.exdates, series.occurrenceProp("EXDATE", date))
	}

	var events strings.Builder
	addWarnings(writeOutlookVEvent(&events, ev, component)...)
	for _, override := range overrides {
		recurrenceID, ok := "", false
		if seriesOK {
			recurrenceID, ok = series.recurrenceID(override)
		}
		if !ok || override.Start == nil {
			addWarnings("exceptionOccurrences (a changed occurrence could not be mapped to the series)")
			continue
		}
		override.Recurrence = nil
		addWarnings(writeOutlookVEvent(&events, override, outlookVEvent{uid: uid, zone: component.zone, recurrenceID: recurrenceID})...)
	}

	var sb strings.Builder
	sb.WriteString("BEGIN:VCALENDAR\r\n")
	sb.WriteString("VERSION:2.0\r\n")
	sb.WriteString("PRODID:-//Clumoove//NONSGML v1.0//EN\r\n")
	if component.zone != nil && !component.zone.isUTC() {
		from := series.start
		for _, override := range overrides {
			if start, ok := outlookInstant(override.Start); ok && start.Before(from) {
				from = start
			}
		}
		writeVTimezone(&sb, *component.zone, from)
	}
	sb.WriteString(events.String())
	sb.WriteString("END:VCALENDAR\r\n")
	return sb.String(), warnings
}

// outlookVEvent holds the parts of a VEVENT that depend on the series an event
// belongs to.
type outlookVEvent struct {
	uid string
	// zone, when set, is the zone in which start and end are written.
	zone         *icsZone
	recurrenceID string
	exdates      []string
}

func writeOutlookVEvent(sb *strings.Builder, ev outlookEvent, component outlookVEvent) []string {
	var warnings []string
	sb.WriteString("BEGIN:VEVENT\r\n")
	sb.WriteString("UID:" + escapeICSValue(component.uid) + "\r\n")
	if component.recurrenceID != "" {
		sb.WriteString(component.recurrenceID + "\r\n")
	}

	dtstamp := formatOutlookTimestampUTC(ev.LastModifiedDateTime)
	if dtstamp == "" {
		dtstamp = formatOutlookTimestampUTC(ev.CreatedDateTime)
	}
	if dtstamp == "" {
		dtstamp = "19700101T000000Z"
	}
	sb.WriteString("DTSTAMP:" + dtstamp + "\r\n")

	if created := formatOutlookTimestampUTC(ev.CreatedDateTime); created != "" {
		sb.WriteString("CREATED:" + created + "\r\n")
	}
	if modified := formatOutlookTimestampUTC(ev.LastModifiedDateTime); modified != "" {
		sb.WriteString("LAST-MODIFIED:" + modified + "\r\n")
	}

	if ev.Start != nil {
		if prop, warn := formatOutlookDateTimeProp("DTSTART", *ev.Start, ev.IsAllDay, component.zone); prop != "" {
			sb.WriteString(prop + "\r\n")
			if warn != "" {
				warnings = append(warnings, warn)
			}
		}
	}
	if ev.End != nil {
		if prop, warn := formatOutlookDateTimeProp("DTEND", *ev.End, ev.IsAllDay, component.zone); prop != "" {
			sb.WriteString(prop + "\r\n")
			if warn != "" {
				warnings = append(warnings, warn)
			}
		}
	}

	if ev.Subject != "" {
		sb.WriteString("SUMMARY:" + escapeICSValue(ev.Subject) + "\r\n")
	}

	if ev.Body != nil && strings.TrimSpace(ev.Body.Content) != "" {
		desc := ev.Body.Content
		if strings.EqualFold(ev.Body.ContentType, "html") {
			desc = stripHTMLToPlainText(desc)
			warnings = append(warnings, "body.html (HTML formatting stripped to plain text)")
		}
		desc = strings.ReplaceAll(desc, "\r\n", "\n")
		desc = strings.ReplaceAll(desc, "\r", "\n")
		if strings.TrimSpace(desc) != "" {
			sb.WriteString("DESCRIPTION:" + escapeICSValue(desc) + "\r\n")
		}
	}

	if loc := formatOutlookLocation(ev.Location); loc != "" {
		sb.WriteString("LOCATION:" + escapeICSValue(loc) + "\r\n")
	}

	if ev.Recurrence != nil {
		if rrule, ok := formatOutlookRecurrence(ev.Recurrence, ev.IsAllDay, component.zone); ok {
			sb.WriteString("RRULE:" + rrule + "\r\n")
			for _, exdate := range component.exdates {
				sb.WriteString(exdate + "\r\n")
			}
		} else {
			warnings = append(warnings, "recurrence (unsupported Microsoft Graph recurrence pattern or range)")
		}
	}

	if ev.Organizer != nil && strings.TrimSpace(ev.Organizer.EmailAddress.Address) != "" {
		sb.WriteString(formatICSOrganizer(ev.Organizer.EmailAddress) + "\r\n")
	}

	for _, att := range ev.Attendees {
		if line := formatICSAttendee(att); line != "" {
			sb.WriteString(line + "\r\n")
		}
	}

	if ev.IsCancelled {
		sb.WriteString("STATUS:CANCELLED\r\n")
	} else {
		sb.WriteString("STATUS:CONFIRMED\r\n")
	}

	switch strings.ToLower(strings.TrimSpace(ev.ShowAs)) {
	case "":
	case "free":
		sb.WriteString("TRANSP:TRANSPARENT\r\n")
	case "busy", "tentative":
		sb.WriteString("TRANSP:OPAQUE\r\n")
	default:
		warnings = append(warnings, fmt.Sprintf("showAs=%s (Outlook-specific free/busy state not representable in RFC 5545 TRANSP)", ev.ShowAs))
	}

	switch strings.ToLower(strings.TrimSpace(ev.Sensitivity)) {
	case "normal":
		sb.WriteString("CLASS:PUBLIC\r\n")
	case "personal", "private":
		sb.WriteString("CLASS:PRIVATE\r\n")
	case "confidential":
		sb.WriteString("CLASS:CONFIDENTIAL\r\n")
	}

	switch strings.ToLower(strings.TrimSpace(ev.Importance)) {
	case "high":
		sb.WriteString("PRIORITY:1\r\n")
	case "normal":
		sb.WriteString("PRIORITY:5\r\n")
	case "low":
		sb.WriteString("PRIORITY:9\r\n")
	}

	if len(ev.Categories) > 0 {
		escapedCats := make([]string, 0, len(ev.Categories))
		for _, cat := range ev.Categories {
			if trimmed := strings.TrimSpace(cat); trimmed != "" {
				escapedCats = append(escapedCats, escapeICSValue(trimmed))
			}
		}
		if len(escapedCats) > 0 {
			sb.WriteString("CATEGORIES:" + strings.Join(escapedCats, ",") + "\r\n")
		}
	}

	if ev.IsReminderOn {
		mins := ev.ReminderMinutesBeforeStart
		if mins < 0 {
			mins = 0
		}
		sb.WriteString("BEGIN:VALARM\r\n")
		sb.WriteString("ACTION:DISPLAY\r\n")
		sb.WriteString(fmt.Sprintf("TRIGGER:-PT%dM\r\n", mins))
		sb.WriteString("DESCRIPTION:Reminder\r\n")
		sb.WriteString("END:VALARM\r\n")
	}

	if ev.IsOnlineMeeting || ev.OnlineMeetingURL != "" || (ev.OnlineMeeting != nil && ev.OnlineMeeting.JoinURL != "") {
		warnings = append(warnings, "onlineMeeting (Microsoft Teams/Skype meeting metadata has no standard iCalendar property)")
	}
	if ev.HasAttachments {
		warnings = append(warnings, "attachments (Outlook event attachments cannot be migrated via iCalendar)")
	}
	if ev.ResponseRequested != nil && !*ev.ResponseRequested {
		warnings = append(warnings, "responseRequested=false (no standard iCalendar VEVENT equivalent)")
	}

	sb.WriteString("END:VEVENT\r\n")
	return warnings
}

func formatOutlookTimestampUTC(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			return ""
		}
	}
	return t.UTC().Format("20060102T150405Z")
}

func parseOutlookDateTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.9999999",
		"2006-01-02T15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func formatOutlookDateTimeProp(propName string, dt outlookDateTimeTimeZone, isAllDay bool, zone *icsZone) (string, string) {
	parsed, ok := parseOutlookDateTime(dt.DateTime)
	if !ok {
		return "", ""
	}
	if isAllDay {
		return fmt.Sprintf("%s;VALUE=DATE:%s", propName, parsed.Format("20060102")), ""
	}
	if zone != nil {
		if instant, ok := outlookInstant(&dt); ok {
			return formatICSTimeProp(propName, instant, *zone), ""
		}
	}
	tz := strings.TrimSpace(dt.TimeZone)
	if tz == "" {
		return fmt.Sprintf("%s:%s", propName, parsed.Format("20060102T150405")), ""
	}
	if instant, ok := outlookInstant(&dt); ok {
		// A single event is a fixed instant, so UTC needs no VTIMEZONE.
		return formatICSTimeProp(propName, instant, icsZoneUTC), ""
	}
	return fmt.Sprintf("%s:%s", propName, parsed.Format("20060102T150405")), fmt.Sprintf("timeZone=%s (unrecognized Windows timezone dropped to floating time)", tz)
}

func formatOutlookLocation(loc *outlookLocation) string {
	if loc == nil {
		return ""
	}
	var parts []string
	display := strings.TrimSpace(loc.DisplayName)
	if display != "" {
		parts = append(parts, display)
	}
	if loc.Address != nil {
		addrParts := []string{
			strings.TrimSpace(loc.Address.Street),
			strings.TrimSpace(loc.Address.City),
			strings.TrimSpace(loc.Address.State),
			strings.TrimSpace(loc.Address.PostalCode),
			strings.TrimSpace(loc.Address.CountryOrRegion),
		}
		for _, p := range addrParts {
			if p != "" && !strings.Contains(display, p) {
				parts = append(parts, p)
			}
		}
	}
	return strings.Join(parts, ", ")
}

func formatOutlookRecurrence(rec *outlookRecurrence, isAllDay bool, zone *icsZone) (string, bool) {
	if rec == nil || rec.Pattern == nil {
		return "", false
	}
	p := rec.Pattern
	var parts []string

	switch p.Type {
	case "daily":
		parts = append(parts, "FREQ=DAILY")
	case "weekly":
		parts = append(parts, "FREQ=WEEKLY")
	case "absoluteMonthly":
		parts = append(parts, "FREQ=MONTHLY")
		if p.DayOfMonth > 0 {
			parts = append(parts, fmt.Sprintf("BYMONTHDAY=%d", p.DayOfMonth))
		}
	case "relativeMonthly":
		parts = append(parts, "FREQ=MONTHLY")
	case "absoluteYearly":
		parts = append(parts, "FREQ=YEARLY")
		if p.Month > 0 {
			parts = append(parts, fmt.Sprintf("BYMONTH=%d", p.Month))
		}
		if p.DayOfMonth > 0 {
			parts = append(parts, fmt.Sprintf("BYMONTHDAY=%d", p.DayOfMonth))
		}
	case "relativeYearly":
		parts = append(parts, "FREQ=YEARLY")
		if p.Month > 0 {
			parts = append(parts, fmt.Sprintf("BYMONTH=%d", p.Month))
		}
	default:
		return "", false
	}

	if p.Interval > 1 {
		parts = append(parts, fmt.Sprintf("INTERVAL=%d", p.Interval))
	}

	if len(p.DaysOfWeek) > 0 {
		prefix := ""
		if p.Type == "relativeMonthly" || p.Type == "relativeYearly" {
			pos, ok := outlookWeekIndex(p.Index)
			if !ok {
				return "", false
			}
			prefix = pos
		}
		days := make([]string, 0, len(p.DaysOfWeek))
		for _, d := range p.DaysOfWeek {
			code, ok := outlookWeekdayCode(d)
			if !ok {
				return "", false
			}
			days = append(days, prefix+code)
		}
		parts = append(parts, "BYDAY="+strings.Join(days, ","))
	}

	if p.FirstDayOfWeek != "" {
		if wkst, ok := outlookWeekdayCode(p.FirstDayOfWeek); ok {
			parts = append(parts, "WKST="+wkst)
		}
	}

	if rec.Range != nil {
		switch rec.Range.Type {
		case "", "noEnd":
		case "numbered":
			if rec.Range.NumberOfOccurrences > 0 {
				parts = append(parts, fmt.Sprintf("COUNT=%d", rec.Range.NumberOfOccurrences))
			}
		case "endDate":
			t, err := time.Parse("2006-01-02", strings.TrimSpace(rec.Range.EndDate))
			if err != nil {
				return "", false
			}
			if isAllDay {
				parts = append(parts, "UNTIL="+t.Format("20060102"))
			} else {
				// endDate is the last day in the series' own zone; RFC 5545
				// requires UNTIL in UTC.
				loc := time.UTC
				if zone != nil {
					loc = zone.loc
				}
				endOfDay := time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 0, loc)
				parts = append(parts, "UNTIL="+endOfDay.UTC().Format("20060102T150405Z"))
			}
		default:
			return "", false
		}
	}

	return strings.Join(parts, ";"), true
}

func outlookWeekdayCode(day string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(day)) {
	case "sunday":
		return "SU", true
	case "monday":
		return "MO", true
	case "tuesday":
		return "TU", true
	case "wednesday":
		return "WE", true
	case "thursday":
		return "TH", true
	case "friday":
		return "FR", true
	case "saturday":
		return "SA", true
	default:
		return "", false
	}
}

func outlookWeekIndex(index string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(index)) {
	case "first":
		return "1", true
	case "second":
		return "2", true
	case "third":
		return "3", true
	case "fourth":
		return "4", true
	case "last":
		return "-1", true
	default:
		return "", false
	}
}

func escapeICSParamValue(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, `"`, "'")
	return s
}

func formatICSOrganizer(addr graphEmailAddress) string {
	email := strings.TrimSpace(addr.Address)
	name := strings.TrimSpace(addr.Name)
	if name != "" {
		return fmt.Sprintf(`ORGANIZER;CN="%s":mailto:%s`, escapeICSParamValue(name), email)
	}
	return "ORGANIZER:mailto:" + email
}

func formatICSAttendee(att outlookAttendee) string {
	email := strings.TrimSpace(att.EmailAddress.Address)
	if email == "" {
		return ""
	}
	var params []string
	if name := strings.TrimSpace(att.EmailAddress.Name); name != "" {
		params = append(params, fmt.Sprintf(`CN="%s"`, escapeICSParamValue(name)))
	}
	switch strings.ToLower(strings.TrimSpace(att.Type)) {
	case "optional":
		params = append(params, "ROLE=OPT-PARTICIPANT")
	case "resource":
		params = append(params, "CUTYPE=RESOURCE", "ROLE=NON-PARTICIPANT")
	default:
		params = append(params, "ROLE=REQ-PARTICIPANT")
	}
	switch strings.ToLower(strings.TrimSpace(att.Status.Response)) {
	case "accepted":
		params = append(params, "PARTSTAT=ACCEPTED")
	case "declined":
		params = append(params, "PARTSTAT=DECLINED")
	case "tentativelyaccepted":
		params = append(params, "PARTSTAT=TENTATIVE")
	default:
		params = append(params, "PARTSTAT=NEEDS-ACTION")
	}
	return "ATTENDEE;" + strings.Join(params, ";") + ":mailto:" + email
}

// stripHTMLToPlainText converts simple Outlook HTML event bodies into readable
// plain text without external dependencies.
func stripHTMLToPlainText(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	// Convert common block/line-break tags to newlines before stripping tags.
	replacer := strings.NewReplacer(
		"<br>", "\n", "<br/>", "\n", "<br />", "\n",
		"<BR>", "\n", "<BR/>", "\n", "<BR />", "\n",
		"</p>", "\n", "</P>", "\n",
		"</div>", "\n", "</DIV>", "\n",
		"</li>", "\n", "</LI>", "\n",
	)
	s = replacer.Replace(s)

	var out strings.Builder
	inTag := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			inTag = true
		case '>':
			inTag = false
		default:
			if !inTag {
				out.WriteByte(s[i])
			}
		}
	}
	decoded := html.UnescapeString(out.String())
	lines := strings.Split(decoded, "\n")
	trimmed := make([]string, 0, len(lines))
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t != "" {
			trimmed = append(trimmed, t)
		}
	}
	return strings.Join(trimmed, "\n")
}
