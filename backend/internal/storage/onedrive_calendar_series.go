package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const warnSeriesExceptionsUnavailable = "recurrence exceptions (Microsoft Graph did not return cancelled or changed occurrences)"

// fetchOutlookSeriesExceptions adds the cancelled and changed occurrences to a
// series master. Graph returns them only for a request naming the master, never
// in event listings.
func (p *OneDriveProvider) fetchOutlookSeriesExceptions(ctx context.Context, calendarID string, master *outlookEvent) error {
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method: http.MethodGet,
		url: p.graphMeRoot() + "/calendars/" + url.PathEscape(calendarID) + "/events/" + url.PathEscape(master.ID) +
			"?$select=" + outlookEventSelectFields + ",originalStart,occurrenceId,cancelledOccurrences,exceptionOccurrences&$expand=exceptionOccurrences",
		authorize: true,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotImplemented {
		// The mailbox does not support the query. Migrate the plain series and
		// report the loss instead of failing the whole event.
		master.exceptionsUnavailable = true
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return oneDriveError("download calendar series exceptions", resp.StatusCode)
	}
	var series struct {
		CancelledOccurrences []string       `json:"cancelledOccurrences"`
		ExceptionOccurrences []outlookEvent `json:"exceptionOccurrences"`
		NextLink             string         `json:"exceptionOccurrences@odata.nextLink"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&series); err != nil {
		return fmt.Errorf("decode outlook series exceptions: %w", err)
	}
	master.cancelledOccurrences = series.CancelledOccurrences
	master.exceptionOccurrences = series.ExceptionOccurrences
	for nextLink := series.NextLink; nextLink != ""; {
		var page []outlookEvent
		if page, nextLink, err = p.fetchOutlookEventPage(ctx, nextLink); err != nil {
			return err
		}
		master.exceptionOccurrences = append(master.exceptionOccurrences, page...)
	}
	return nil
}

func (p *OneDriveProvider) fetchOutlookEventPage(ctx context.Context, link string) ([]outlookEvent, string, error) {
	pageURL, err := p.validPaginationURL(link)
	if err != nil {
		return nil, "", err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{method: http.MethodGet, url: pageURL, authorize: true})
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", oneDriveError("list calendar series exceptions", resp.StatusCode)
	}
	var page struct {
		Value    []outlookEvent `json:"value"`
		NextLink string         `json:"@odata.nextLink"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, "", fmt.Errorf("decode outlook series exceptions: %w", err)
	}
	return page.Value, page.NextLink, nil
}

// outlookSeriesZone selects the zone in which a timed series repeats, so that
// occurrences keep their local time across daylight saving changes. Graph
// reports start and end in UTC, which must not be used for the rule itself.
func outlookSeriesZone(ev outlookEvent) (icsZone, bool, string) {
	var candidates []string
	if ev.Recurrence.Range != nil {
		candidates = append(candidates, ev.Recurrence.Range.RecurrenceTimeZone)
	}
	candidates = append(candidates, ev.OriginalStartTimeZone)
	unrecognized := ""
	for _, name := range candidates {
		if strings.TrimSpace(name) == "" {
			continue
		}
		if zone, ok := resolveICSZone(name); ok {
			return zone, true, ""
		}
		unrecognized = name
	}
	if ev.Start == nil {
		return icsZone{}, false, ""
	}
	zone, ok := resolveICSZone(ev.Start.TimeZone)
	if !ok || unrecognized == "" {
		return zone, ok, ""
	}
	return zone, true, fmt.Sprintf("timeZone=%s (unrecognized time zone; the series repeats in %s and may shift with daylight saving)", unrecognized, zone.name)
}

// outlookInstant returns the absolute time of a Graph date-time value.
func outlookInstant(dt *outlookDateTimeTimeZone) (time.Time, bool) {
	if dt == nil {
		return time.Time{}, false
	}
	zone, ok := resolveICSZone(dt.TimeZone)
	if !ok {
		return time.Time{}, false
	}
	parsed, ok := parseOutlookDateTime(dt.DateTime)
	if !ok {
		return time.Time{}, false
	}
	return time.Date(parsed.Year(), parsed.Month(), parsed.Day(), parsed.Hour(), parsed.Minute(), parsed.Second(), 0, zone.loc), true
}

// outlookOccurrenceDate extracts the date from an occurrence ID in the form
// "OID.<master id>.<yyyy-mm-dd>".
func outlookOccurrenceDate(occurrenceID string) (time.Time, bool) {
	idx := strings.LastIndex(occurrenceID, ".")
	if idx < 0 {
		return time.Time{}, false
	}
	date, err := time.Parse("2006-01-02", occurrenceID[idx+1:])
	return date, err == nil
}

// outlookSeries renders references to single occurrences of a series master.
type outlookSeries struct {
	allDay bool
	zone   icsZone
	start  time.Time
}

func newOutlookSeries(master outlookEvent, zone *icsZone) (outlookSeries, bool) {
	if master.IsAllDay {
		return outlookSeries{allDay: true}, true
	}
	start, ok := outlookInstant(master.Start)
	if !ok || zone == nil {
		return outlookSeries{}, false
	}
	return outlookSeries{zone: *zone, start: start.In(zone.loc)}, true
}

// occurrenceProp renders propName for the occurrence originally on date.
func (s outlookSeries) occurrenceProp(propName string, date time.Time) string {
	if s.allDay {
		return propName + ";VALUE=DATE:" + date.Format("20060102")
	}
	at := time.Date(date.Year(), date.Month(), date.Day(), s.start.Hour(), s.start.Minute(), s.start.Second(), 0, s.zone.loc)
	return formatICSTimeProp(propName, at, s.zone)
}

// recurrenceID renders the RECURRENCE-ID of a changed occurrence.
func (s outlookSeries) recurrenceID(ev outlookEvent) (string, bool) {
	if !s.allDay {
		if original, ok := parseOutlookDateTime(ev.OriginalStart); ok {
			return formatICSTimeProp("RECURRENCE-ID", original, s.zone), true
		}
	}
	if date, ok := outlookOccurrenceDate(ev.OccurrenceID); ok {
		return s.occurrenceProp("RECURRENCE-ID", date), true
	}
	if original, ok := parseOutlookDateTime(ev.OriginalStart); ok {
		return s.occurrenceProp("RECURRENCE-ID", original), true
	}
	return "", false
}
