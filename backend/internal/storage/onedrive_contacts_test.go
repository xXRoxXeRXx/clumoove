package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestOutlookContactsProvider(t *testing.T, handler http.HandlerFunc) (*OneDriveProvider, *httptest.Server) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	p := newOneDriveProvider("test-token", server.URL+"/v1.0/me/drive", server.Client())
	p.retryConfig.baseBackoff = time.Millisecond
	p.retryConfig.maxBackoff = 5 * time.Millisecond
	p.retryConfig.maxTotalWait = 50 * time.Millisecond
	p.retryConfig.jitter = func(d time.Duration) time.Duration { return d }
	return p, server
}

func TestOneDriveOutlookContactsListOwnFoldersAndContacts(t *testing.T) {
	var requestedPaths []string
	var folderAttempts atomic.Int32

	var server *httptest.Server
	p, server := newTestOutlookContactsProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		requestedPaths = append(requestedPaths, r.URL.Path)

		switch {
		case r.URL.Path == "/v1.0/me/contactFolders" && r.URL.Query().Get("page") == "":
			// Verify central retry (429 -> 200) is active on Outlook contact folder listing.
			if folderAttempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": "folder-work", "displayName": "Work"},
				},
				"@odata.nextLink": server.URL + "/v1.0/me/contactFolders?page=2",
			})
		case r.URL.Path == "/v1.0/me/contactFolders" && r.URL.Query().Get("page") == "2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": "folder-family", "displayName": "Family"},
				},
			})
		case r.URL.Path == "/v1.0/me/contacts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":                   "contact-default-1",
						"displayName":          "Alice Default",
						"givenName":            "Alice",
						"surname":              "Default",
						"lastModifiedDateTime": "2026-04-01T10:00:00Z",
						"changeKey":            "ck-1",
					},
				},
			})
		case r.URL.Path == "/v1.0/me/contactFolders/folder-work/contacts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":          "contact-work-1",
						"displayName": "Bob Work",
						"givenName":   "Bob",
						"surname":     "Work",
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ctx := context.Background()

	// 1. Root listing returns default Contacts + paginated custom folders.
	folders, err := p.GetDirectoryListing(ctx, "contacts", "/")
	if err != nil {
		t.Fatalf("list contact folders: %v", err)
	}
	if len(folders) != 3 {
		t.Fatalf("got %d contact folders, want 3: %+v", len(folders), folders)
	}
	if folders[0].Path != "/default" || folders[0].Name != "Contacts" || !folders[0].IsDir {
		t.Errorf("folder[0] = %+v, want /default Contacts dir", folders[0])
	}
	if folders[1].Path != "/folder-work" || folders[1].Name != "Work" || !folders[1].IsDir {
		t.Errorf("folder[1] = %+v, want /folder-work Work dir", folders[1])
	}
	if folders[2].Path != "/folder-family" || folders[2].Name != "Family" || !folders[2].IsDir {
		t.Errorf("folder[2] = %+v, want /folder-family Family dir", folders[2])
	}

	// 2. Default folder listing returns contacts from /v1.0/me/contacts.
	defaultContacts, err := p.GetDirectoryListing(ctx, "contacts", "/default")
	if err != nil {
		t.Fatalf("list default contacts: %v", err)
	}
	if len(defaultContacts) != 1 {
		t.Fatalf("got %d default contacts, want 1", len(defaultContacts))
	}
	if defaultContacts[0].Path != "/default/contact-default-1.vcf" || defaultContacts[0].Name != "Alice Default.vcf" || defaultContacts[0].IsDir {
		t.Errorf("default contact = %+v", defaultContacts[0])
	}
	if defaultContacts[0].Size <= 0 {
		t.Errorf("expected positive vCard byte size on listed contact, got %d", defaultContacts[0].Size)
	}

	// 3. Custom folder listing returns contacts from /v1.0/me/contactFolders/{id}/contacts.
	workContacts, err := p.GetDirectoryListing(ctx, "contacts", "/folder-work")
	if err != nil {
		t.Fatalf("list work contacts: %v", err)
	}
	if len(workContacts) != 1 || workContacts[0].Path != "/folder-work/contact-work-1.vcf" {
		t.Errorf("work contacts = %+v", workContacts)
	}

	// 4. Strictly own mailbox only: never /users/ paths.
	for _, reqPath := range requestedPaths {
		if !strings.HasPrefix(reqPath, "/v1.0/me/") {
			t.Errorf("expected own-mailbox /v1.0/me/ path, got %q", reqPath)
		}
		if strings.Contains(reqPath, "/users/") {
			t.Errorf("must never query shared mailbox /users/ path, got %q", reqPath)
		}
	}
}

func TestOneDriveOutlookContactsSourceOnlyWriteRejection(t *testing.T) {
	p, _ := newTestOutlookContactsProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request for rejected contacts write: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	ctx := context.Background()

	if err := p.StreamUpload(ctx, "contacts", "/default/a.vcf", strings.NewReader("BEGIN:VCARD\r\nEND:VCARD\r\n"), 24); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("StreamUpload contacts err = %v, want ErrUnsupportedResourceType", err)
	}
	if err := p.DeleteFile(ctx, "contacts", "/default/a.vcf"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("DeleteFile contacts err = %v, want ErrUnsupportedResourceType", err)
	}
	if err := p.CreateDirectory(ctx, "contacts", "/work"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("CreateDirectory contacts err = %v, want ErrUnsupportedResourceType", err)
	}
	if err := p.CreateParentDirectories(ctx, "contacts", "/work/a.vcf"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("CreateParentDirectories contacts err = %v, want ErrUnsupportedResourceType", err)
	}
	if err := p.RenameFile(ctx, "contacts", "/default/a.vcf", "/default/b.vcf"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("RenameFile contacts err = %v, want ErrUnsupportedResourceType", err)
	}
	if err := p.ApplyMetadata(ctx, "contacts", "/default/a.vcf", FileMetadata{ModifiedTime: time.Now()}); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("ApplyMetadata contacts err = %v, want ErrUnsupportedResourceType", err)
	}
	if _, _, err := p.FileExists(ctx, "contacts", "/default/a.vcf"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("FileExists contacts err = %v, want ErrUnsupportedResourceType", err)
	}
	if _, err := p.GetFileHash(ctx, "contacts", "/default/a.vcf"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("GetFileHash contacts err = %v, want ErrUnsupportedResourceType", err)
	}
	if _, err := p.StreamDownloadRange(ctx, "contacts", "/default/a.vcf", 0, 10); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Errorf("StreamDownloadRange contacts err = %v, want ErrUnsupportedResourceType", err)
	}
}

// TestOneDriveOutlookContactsFieldByFieldMapping drives every mapped Graph
// contact field through the StorageProvider interface against the Graph fake
// and asserts the resulting RFC 2426 vCard 3.0 output field by field.
func TestOneDriveOutlookContactsFieldByFieldMapping(t *testing.T) {
	fullContact := map[string]any{
		"id":                   "c-full-1",
		"changeKey":            "etag-full-1",
		"lastModifiedDateTime": "2026-05-10T14:30:00Z",
		"displayName":          "Dr. Ada, Lovelace; Jr.",
		"givenName":            "Ada",
		"middleName":           "Augusta",
		"surname":              "Lovelace",
		"title":                "Dr.",
		"generation":           "Jr.",
		"nickName":             "Countess",
		"emailAddresses": []map[string]any{
			{"name": "Ada Work", "address": "ada@example.org"},
			{"name": "Ada Home", "address": "ada.home@example.net"},
		},
		"mobilePhone":    "+44 7700 900123",
		"homePhones":     []string{"+44 20 7946 0001"},
		"businessPhones": []string{"+44 20 7946 0002", "+44 20 7946 0003"},
		"homeAddress": map[string]any{
			"street":          "10 St. James's Square",
			"city":            "London",
			"state":           "Greater London",
			"postalCode":      "SW1Y 4LE",
			"countryOrRegion": "UK",
		},
		"businessAddress": map[string]any{
			"street":          "1 Analytical Engine Way; Floor 2",
			"city":            "London",
			"state":           "England",
			"postalCode":      "EC1A 1BB",
			"countryOrRegion": "United Kingdom",
		},
		"otherAddress": map[string]any{
			"street":          "Ockham Park",
			"city":            "Surrey",
			"state":           "",
			"postalCode":      "GU23 6PL",
			"countryOrRegion": "UK",
		},
		"companyName":      "Analytical Engines, Ltd.",
		"department":       "Algorithms; Research",
		"jobTitle":         "Chief Mathematician",
		"birthday":         "1815-12-10T00:00:00Z",
		"businessHomePage": "https://example.org/ada",
		"categories":       []string{"VIP", "Science, Math"},
		"personalNotes":    "Line 1\nLine 2; with, punctuation\\slash",
	}

	fallbackContact := map[string]any{
		"id":        "c-fallback-1",
		"givenName": "Grace",
		"surname":   "Hopper",
	}

	p, _ := newTestOutlookContactsProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/contactFolders/folder-1/contacts":
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{fullContact, fallbackContact}})
		case "/v1.0/me/contactFolders/folder-1/contacts/c-full-1":
			_ = json.NewEncoder(w).Encode(fullContact)
		case "/v1.0/me/contactFolders/folder-1/contacts/c-fallback-1":
			_ = json.NewEncoder(w).Encode(fallbackContact)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	var sp StorageProvider = p
	ctx := context.Background()

	listed, err := sp.GetDirectoryListing(ctx, "contacts", "/folder-1")
	if err != nil {
		t.Fatalf("list contacts: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("got %d contacts, want 2", len(listed))
	}

	inspected, err := sp.InspectResource(ctx, "contacts", "/folder-1/c-full-1.vcf")
	if err != nil {
		t.Fatalf("inspect contact: %v", err)
	}

	rc, err := sp.StreamDownload(ctx, "contacts", "/folder-1/c-full-1.vcf")
	if err != nil {
		t.Fatalf("download contact: %v", err)
	}
	rawBytes, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("read vcard: %v", err)
	}
	vcf := string(rawBytes)

	if listed[0].Size != int64(len(rawBytes)) {
		t.Errorf("listed size = %d, want exact vCard length %d", listed[0].Size, len(rawBytes))
	}
	if inspected.Size != int64(len(rawBytes)) {
		t.Errorf("inspected size = %d, want exact vCard length %d", inspected.Size, len(rawBytes))
	}

	if !strings.HasPrefix(vcf, "BEGIN:VCARD\r\nVERSION:3.0\r\n") {
		t.Errorf("missing vCard 3.0 header: %q", vcf)
	}
	if !strings.HasSuffix(vcf, "END:VCARD\r\n") {
		t.Errorf("missing vCard footer: %q", vcf)
	}

	wantLines := []string{
		"UID:c-full-1",
		`FN:Dr. Ada\, Lovelace\; Jr.`,
		"N:Lovelace;Ada;Augusta;Dr.;Jr.",
		"NICKNAME:Countess",
		"EMAIL;TYPE=INTERNET:ada@example.org",
		"EMAIL;TYPE=INTERNET:ada.home@example.net",
		"TEL;TYPE=CELL:+44 7700 900123",
		"TEL;TYPE=HOME,VOICE:+44 20 7946 0001",
		"TEL;TYPE=WORK,VOICE:+44 20 7946 0002",
		"TEL;TYPE=WORK,VOICE:+44 20 7946 0003",
		"ADR;TYPE=HOME:;;10 St. James's Square;London;Greater London;SW1Y 4LE;UK",
		`ADR;TYPE=WORK:;;1 Analytical Engine Way\; Floor 2;London;England;EC1A 1BB;United Kingdom`,
		"ADR;TYPE=OTHER:;;Ockham Park;Surrey;;GU23 6PL;UK",
		`ORG:Analytical Engines\, Ltd.;Algorithms\; Research`,
		"TITLE:Chief Mathematician",
		"BDAY:1815-12-10",
		"URL:https://example.org/ada",
		`CATEGORIES:VIP,Science\, Math`,
		`NOTE:Line 1\nLine 2\; with\, punctuation\\slash`,
		"REV:20260510T143000Z",
	}
	gotLines := strings.Split(strings.TrimSuffix(vcf, "\r\n"), "\r\n")
	lineSet := make(map[string]bool, len(gotLines))
	for _, l := range gotLines {
		lineSet[l] = true
	}
	for _, want := range wantLines {
		if !lineSet[want] {
			t.Errorf("missing expected vCard line %q\nfull vCard:\n%s", want, vcf)
		}
	}

	// Verify display-name fallback when displayName is omitted.
	rc2, err := sp.StreamDownload(ctx, "contacts", "/folder-1/c-fallback-1.vcf")
	if err != nil {
		t.Fatalf("download fallback contact: %v", err)
	}
	raw2, err := io.ReadAll(rc2)
	rc2.Close()
	if err != nil {
		t.Fatalf("read fallback vcard: %v", err)
	}
	if !strings.Contains(string(raw2), "FN:Grace Hopper\r\n") {
		t.Errorf("expected FN fallback 'Grace Hopper', got:\n%s", string(raw2))
	}
}

func TestOneDriveOutlookContactsUnmappablePropertiesDroppedAndLogged(t *testing.T) {
	contactWithUnmappable := map[string]any{
		"id":              "c-unmap-1",
		"displayName":     "Carol Example",
		"givenName":       "Carol",
		"surname":         "Example",
		"imAddresses":     []string{"sip:carol@example.com"},
		"manager":         "Alice Boss",
		"assistantName":   "Dave Helper",
		"spouseName":      "Eve Partner",
		"children":        []string{"Kid One"},
		"officeLocation":  "Building 4, Desk 12",
		"profession":      "Engineer",
		"yomiGivenName":   "キャロル",
		"yomiSurname":     "エグザンプル",
		"yomiCompanyName": "カンパニー",
		"initials":        "C.E.",
		"fileAs":          "Example, Carol",
	}
	cleanContact := map[string]any{
		"id":          "c-clean-1",
		"displayName": "Clean User",
	}

	p, _ := newTestOutlookContactsProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/contacts":
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{contactWithUnmappable, cleanContact}})
		case "/v1.0/me/contacts/c-unmap-1":
			_ = json.NewEncoder(w).Encode(contactWithUnmappable)
		case "/v1.0/me/contacts/c-clean-1":
			_ = json.NewEncoder(w).Encode(cleanContact)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	var sp StorageProvider = p
	ctx := context.Background()

	listed, err := sp.GetDirectoryListing(ctx, "contacts", "/default")
	if err != nil {
		t.Fatalf("list default contacts: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("got %d contacts, want 2", len(listed))
	}

	wantDropped := []string{
		"imAddresses", "manager", "assistantName", "spouseName",
		"children", "officeLocation", "profession",
		"yomiGivenName", "yomiSurname", "yomiCompanyName",
		"initials", "fileAs",
	}
	gotDropped := listed[0].DroppedProperties()
	if strings.Join(gotDropped, ",") != strings.Join(wantDropped, ",") {
		t.Errorf("listed dropped properties = %v, want %v", gotDropped, wantDropped)
	}
	note, ok := listed[0].DroppedPropertiesNote()
	if !ok || !strings.Contains(note, "imAddresses") || !strings.Contains(note, "manager") {
		t.Errorf("DroppedPropertiesNote() = (%q, %v), want note listing dropped fields", note, ok)
	}
	if len(listed[1].DroppedProperties()) != 0 {
		t.Errorf("clean contact should have no dropped properties, got %v", listed[1].DroppedProperties())
	}

	// Download contact with unmappable fields: values must be dropped, not silently altered into vCard.
	rc, err := sp.StreamDownload(ctx, "contacts", "/default/c-unmap-1.vcf")
	if err != nil {
		t.Fatalf("download contact: %v", err)
	}
	raw, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("read vcard: %v", err)
	}
	vcf := string(raw)
	for _, forbidden := range []string{"sip:carol@example.com", "Alice Boss", "Dave Helper", "Eve Partner", "Kid One", "Building 4", "Engineer", "C.E."} {
		if strings.Contains(vcf, forbidden) {
			t.Errorf("unmappable value %q leaked into vCard:\n%s", forbidden, vcf)
		}
	}

	// Structured debug entry must have been logged for the dropped properties (never above DEBUG since it includes path).
	logOutput := logBuf.String()
	if !strings.Contains(logOutput, `"level":"DEBUG"`) {
		t.Errorf("expected DEBUG level log entry so contact path is not logged above DEBUG, got: %s", logOutput)
	}
	if !strings.Contains(logOutput, "outlook_contact_properties_dropped") {
		t.Errorf("expected outlook_contact_properties_dropped log entry, got: %s", logOutput)
	}
	for _, prop := range wantDropped {
		if !strings.Contains(logOutput, prop) {
			t.Errorf("expected dropped property %q in log output: %s", prop, logOutput)
		}
	}

	// Clean contact must not emit any warning log.
	logBuf.Reset()
	rcClean, err := sp.StreamDownload(ctx, "contacts", "/default/c-clean-1.vcf")
	if err != nil {
		t.Fatalf("download clean contact: %v", err)
	}
	_, _ = io.ReadAll(rcClean)
	rcClean.Close()
	if logBuf.Len() != 0 {
		t.Errorf("expected no warning log for clean contact, got: %s", logBuf.String())
	}
}
